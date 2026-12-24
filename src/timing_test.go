package main

// Tests for the timing settings in pgraft_go.go: how they are checked, and
// how a running node is given a new election timeout and heartbeat interval.

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

func TestCheckRaftTiming(t *testing.T) {
	ms := time.Millisecond
	good := []struct {
		tick, election, heartbeat int
		want                      raftTiming
	}{
		{100, 1000, 100, raftTiming{100 * ms, 10, 1}},
		{100, 5000, 500, raftTiming{100 * ms, 50, 5}},
		{50, 1000, 50, raftTiming{50 * ms, 20, 1}},
		{10, 100, 10, raftTiming{10 * ms, 10, 1}},
		{100, 3000, 200, raftTiming{100 * ms, 30, 2}},
	}
	for _, c := range good {
		got, err := checkRaftTiming(c.tick, c.election, c.heartbeat)
		if err != nil {
			t.Errorf("tick %d, election %d, heartbeat %d: %v", c.tick, c.election, c.heartbeat, err)
			continue
		}
		if got != c.want {
			t.Errorf("tick %d, election %d, heartbeat %d: got %+v, want %+v",
				c.tick, c.election, c.heartbeat, got, c.want)
		}
		if got.electionTimeout() != time.Duration(c.election)*ms ||
			got.heartbeatInterval() != time.Duration(c.heartbeat)*ms {
			t.Errorf("tick %d: timeouts are %v and %v, want %d ms and %d ms", c.tick,
				got.electionTimeout(), got.heartbeatInterval(), c.election, c.heartbeat)
		}
	}

	bad := []struct {
		tick, election, heartbeat int
		text                      string
	}{
		{0, 1000, 100, "pgraft.tick_interval"},
		{100, 1000, 50, "pgraft.heartbeat_interval (50 ms) must be a multiple"},
		{100, 1050, 100, "pgraft.election_timeout (1050 ms) must be a multiple"},
		{100, 900, 100, "at least 10 times"},
		{100, 1000, 200, "at least 10 times"},
		{100, 1000, 1000, "at least 10 times"},
		{100, 1000, 0, "pgraft.heartbeat_interval"},
	}
	for _, c := range bad {
		_, err := checkRaftTiming(c.tick, c.election, c.heartbeat)
		if err == nil || !strings.Contains(err.Error(), c.text) {
			t.Errorf("tick %d, election %d, heartbeat %d: got %v, want an error with %q",
				c.tick, c.election, c.heartbeat, err, c.text)
		}
	}
}

// stepNodeStub records the messages stepped into it.  Its Propose replaces
// itself in the handle, if one is given, and then fails as a stopped node
// does.
type stepNodeStub struct {
	raft.Node
	stepped  []raftpb.Message
	proposed int
	handle   *nodeHandle
	next     raft.Node
}

func (n *stepNodeStub) Step(_ context.Context, m raftpb.Message) error {
	n.stepped = append(n.stepped, m)
	return nil
}

func (n *stepNodeStub) Propose(context.Context, []byte) error {
	n.proposed++
	if n.handle != nil {
		n.handle.replace(n.next, time.Time{})
		return raft.ErrStopped
	}
	return nil
}

// A node that has just been replaced grants no vote until the election
// timeout it had promised its leader is over, except on the leader's own
// instruction.
func TestNodeHandleHoldsVotes(t *testing.T) {
	stub := &stepNodeStub{}
	h := &nodeHandle{n: stub}
	ctx := context.Background()

	h.replace(stub, time.Now().Add(time.Minute))
	msgs := []raftpb.Message{
		{Type: raftpb.MsgVote, From: 2, Term: 5},
		{Type: raftpb.MsgPreVote, From: 3, Term: 5},
		{Type: raftpb.MsgVote, From: 2, Term: 5, Context: []byte(campaignTransferContext)},
		{Type: raftpb.MsgHeartbeat, From: 2, Term: 4},
		{Type: raftpb.MsgApp, From: 2, Term: 4},
	}
	for _, m := range msgs {
		if err := h.Step(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if len(stub.stepped) != 3 {
		t.Fatalf("%d messages reached the node, want 3: %v", len(stub.stepped), stub.stepped)
	}
	if stub.stepped[0].Type != raftpb.MsgVote || string(stub.stepped[0].Context) != campaignTransferContext ||
		stub.stepped[1].Type != raftpb.MsgHeartbeat || stub.stepped[2].Type != raftpb.MsgApp {
		t.Fatalf("wrong messages reached the node: %v", stub.stepped)
	}

	// Once the time is up, votes are asked for as usual.
	stub.stepped = nil
	h.replace(stub, time.Now().Add(-time.Second))
	for _, m := range msgs {
		if err := h.Step(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if len(stub.stepped) != len(msgs) {
		t.Fatalf("%d messages reached the node, want %d", len(stub.stepped), len(msgs))
	}
}

// A call that was waiting on a node when it was replaced is made again on
// the new node; a node that was stopped for good reports that.
func TestNodeHandleRetriesOnReplacedNode(t *testing.T) {
	second := &stepNodeStub{}
	first := &stepNodeStub{next: second}
	h := &nodeHandle{n: first}
	first.handle = h

	if err := h.Propose(context.Background(), []byte("x")); err != nil {
		t.Fatalf("propose across a replacement: %v", err)
	}
	if first.proposed != 1 || second.proposed != 1 {
		t.Fatalf("proposed %d and %d times, want 1 and 1", first.proposed, second.proposed)
	}

	stopped := &stepNodeStub{}
	stopped.handle = &nodeHandle{n: stopped}
	stopped.next = stopped
	if err := stopped.handle.Propose(context.Background(), []byte("x")); err != raft.ErrStopped {
		t.Fatalf("propose on a stopped node: got %v, want ErrStopped", err)
	}
}

// timedNodeDriver does for a node what the Ready loop does, without a state
// machine: it makes each Ready durable, applies configuration changes and
// advances.
type timedNodeDriver struct {
	t         *testing.T
	ps        *PersistentStorage
	applied   uint64
	conf      raftpb.ConfState
	delivered []uint64
}

// settle processes Readys until none has arrived for a moment.
func (d *timedNodeDriver) settle(node raft.Node) {
	d.t.Helper()
	for {
		select {
		case rd := <-node.Ready():
			if err := d.ps.SaveReady(rd.Snapshot, rd.Entries, rd.HardState); err != nil {
				d.t.Fatal(err)
			}
			for _, e := range rd.CommittedEntries {
				if e.Type == raftpb.EntryConfChange {
					var cc raftpb.ConfChange
					if err := cc.Unmarshal(e.Data); err != nil {
						d.t.Fatal(err)
					}
					d.conf = *node.ApplyConfChange(cc)
				}
				d.applied = e.Index
				d.delivered = append(d.delivered, e.Index)
			}
			node.Advance()
		case <-time.After(50 * time.Millisecond):
			return
		}
	}
}

// campaigns says whether the node starts an election within the limit.
func (d *timedNodeDriver) campaigns(node raft.Node, limit time.Duration) bool {
	d.t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		d.settle(node)
		if node.Status().RaftState != raft.StateFollower {
			return true
		}
	}
	return false
}

func tickTimes(node raft.Node, n int) {
	for i := 0; i < n; i++ {
		node.Tick()
	}
}

// A node is replaced by one with a longer election timeout.  The new node
// has the term, the log and the membership of the old one, is not handed
// entries that were already applied, and waits the new timeout before it
// starts an election.
func TestNewTimedNodeKeepsStateAndUsesNewTimeout(t *testing.T) {
	ps := mustOpen(t, t.TempDir())
	defer ps.Close()
	d := &timedNodeDriver{t: t, ps: ps}

	cfg := &raft.Config{
		ID:              1,
		ElectionTick:    10,
		HeartbeatTick:   1,
		Storage:         ps,
		MaxSizePerMsg:   1 << 20,
		MaxInflightMsgs: 256,
		PreVote:         true,
		CheckQuorum:     true,
	}
	// Members 2 and 3 never answer, so node 1 can ask for votes but not win.
	node, err := startRaftNode(cfg, false, []raft.Peer{{ID: 1}, {ID: 2}, {ID: 3}})
	if err != nil {
		t.Fatal(err)
	}
	d.settle(node)
	if d.applied != 3 || len(d.conf.Voters) != 3 {
		t.Fatalf("after the bootstrap: applied=%d, voters=%v", d.applied, d.conf.Voters)
	}

	// Storage knows the membership only from a snapshot, and there is none.
	if _, cs, err := ps.InitialState(); err != nil || len(cs.Voters) != 0 {
		t.Fatalf("storage reports voters %v (error %v), want none", cs.Voters, err)
	}

	// With an election timeout of 10 ticks an election starts within 20.
	tickTimes(node, 20)
	if !d.campaigns(node, 5*time.Second) {
		t.Fatal("no election within twice the old election timeout")
	}

	hsBefore, _, err := ps.InitialState()
	if err != nil {
		t.Fatal(err)
	}
	lastBefore, err := ps.LastIndex()
	if err != nil {
		t.Fatal(err)
	}
	appliedBefore := d.applied
	d.delivered = nil

	timing, err := checkRaftTiming(100, 3000, 300)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := newTimedNode(cfg, ps, d.conf, d.applied, timing)
	if err != nil {
		t.Fatal(err)
	}
	node.Stop()
	defer replacement.Stop()
	d.settle(replacement)

	st := replacement.Status()
	if st.RaftState != raft.StateFollower {
		t.Fatalf("the new node starts as %s, want follower", st.RaftState)
	}
	if st.Term != hsBefore.Term || st.Vote != hsBefore.Vote {
		t.Fatalf("term and vote are %d and %d, want %d and %d",
			st.Term, st.Vote, hsBefore.Term, hsBefore.Vote)
	}
	if st.Applied != appliedBefore {
		t.Fatalf("the new node resumes at applied index %d, want %d", st.Applied, appliedBefore)
	}
	if voters := st.Config.Voters.IDs(); len(voters) != 3 {
		t.Fatalf("voters are %v, want 1, 2 and 3", voters)
	}
	if last, err := ps.LastIndex(); err != nil || last != lastBefore {
		t.Fatalf("last log index is %d (error %v), want %d", last, err, lastBefore)
	}

	// 29 ticks are past any timeout the old setting allowed (10 to 19), and
	// short of the 30 the new one requires.
	tickTimes(replacement, 29)
	if d.campaigns(replacement, 500*time.Millisecond) {
		t.Fatal("an election started before the new election timeout")
	}
	// Twice the new timeout is past any timeout it allows (30 to 59).
	tickTimes(replacement, 31)
	if !d.campaigns(replacement, 5*time.Second) {
		t.Fatal("no election within twice the new election timeout")
	}

	for _, index := range d.delivered {
		if index <= appliedBefore {
			t.Fatalf("entry %d was handed out again after the replacement", index)
		}
	}
}

func isolateTimingFixture(t *testing.T, inForce raftTiming) {
	raftTimingMu.Lock()
	oldInForce, oldWanted := raftTimingInForce, raftTimingWanted
	oldPending := raftTimingPending.Load()
	raftTimingInForce = inForce
	raftTimingPending.Store(false)
	raftTimingMu.Unlock()
	oldNode, oldTick := raftNode, raftTickNanos.Load()
	oldBootstrap := bootstrapPending
	bootstrapPending = false

	t.Cleanup(func() {
		raftTimingMu.Lock()
		raftTimingInForce, raftTimingWanted = oldInForce, oldWanted
		raftTimingPending.Store(oldPending)
		raftTimingMu.Unlock()
		raftNode = oldNode
		raftTickNanos.Store(oldTick)
		bootstrapPending = oldBootstrap
		select {
		case <-retimeWake:
		default:
		}
	})
}

// A change of the tick that leaves both timeouts at the same number of
// ticks needs no new node.
func TestRetimerChangesTickInPlace(t *testing.T) {
	isolateTransferFixture(t)
	old, _ := checkRaftTiming(100, 1000, 100)
	isolateTimingFixture(t, old)

	want, _ := checkRaftTiming(50, 500, 50)
	requestRaftTiming(want)

	var rt retimer
	if !rt.step(time.Now()) {
		t.Fatal("the change is still pending")
	}
	if raftTimingPending.Load() {
		t.Fatal("the request was not settled")
	}
	if got := currentRaftTiming(); got != want {
		t.Fatalf("timing in force is %+v, want %+v", got, want)
	}
	if got := time.Duration(raftTickNanos.Load()); got != 50*time.Millisecond {
		t.Fatalf("tick is %v, want 50ms", got)
	}
	if got := activityWindow(); got != 500*time.Millisecond {
		t.Fatalf("a peer counts as heard from for %v, want 500ms", got)
	}
}

// A leader hands leadership to the most up to date follower it can reach,
// and waits for that, before its node is replaced.
func TestRetimerHandsLeadershipOverFirst(t *testing.T) {
	isolateTransferFixture(t, 2, 3)
	old, _ := checkRaftTiming(100, 1000, 100)
	isolateTimingFixture(t, old)

	base := transferStatus(map[uint64]uint64{1: 10, 2: 8, 3: 10, 4: 10})
	stub := &transferNodeStub{before: base, after: []raft.Status{transferring(base, 3)}}
	raftNode = stub

	want, _ := checkRaftTiming(100, 3000, 300)
	requestRaftTiming(want)

	var rt retimer
	now := time.Now()
	if rt.step(now) {
		t.Fatal("the node was replaced without a hand-over")
	}
	if stub.requested != 3 {
		t.Fatalf("leadership was offered to node %d, want 3", stub.requested)
	}
	if rt.step(now.Add(retimePollInterval)) {
		t.Fatal("the node was replaced while the hand-over was in progress")
	}
	if got := currentRaftTiming(); got != old {
		t.Fatalf("timing in force is %+v before the node is replaced, want %+v", got, old)
	}
}

// The observer does not count hearing from the same leader again after the
// node was replaced as a change of leader.
func TestObserverNodeReplaced(t *testing.T) {
	var o readyObserver
	o.start(raftpb.HardState{})
	base := readStats()
	now := time.Now()

	heard := raft.Ready{SoftState: &raft.SoftState{Lead: 2, RaftState: raft.StateFollower}}
	o.observe(heard, 1, now)
	o.restarted()
	o.observe(heard, 1, now)

	if got := readStats().since(base); got.leaderChanges != 1 {
		t.Fatalf("leaderChanges=%d, want 1", got.leaderChanges)
	}
}
