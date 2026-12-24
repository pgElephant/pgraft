package main

// Tests for consistent reads in pgraft_go.go: how requests share a round,
// what happens to a request that gets no answer, and read indexes from a raft
// cluster inside the test process.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

// readNodeStub is a node that knows leader lead and passes each read index
// request to onRead, with the number of the request, counting from 1.
type readNodeStub struct {
	raft.Node
	mu     sync.Mutex
	lead   uint64
	ids    [][]byte
	onRead func(n int, id []byte)
}

func (s *readNodeStub) Status() raft.Status {
	s.mu.Lock()
	defer s.mu.Unlock()

	var st raft.Status
	st.ID = 1
	st.Lead = s.lead
	return st
}

func (s *readNodeStub) ReadIndex(_ context.Context, id []byte) error {
	s.mu.Lock()
	s.ids = append(s.ids, id)
	n := len(s.ids)
	s.mu.Unlock()

	if s.onRead != nil {
		s.onRead(n, id)
	}
	return nil
}

func (s *readNodeStub) requests() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.ids...)
}

func noTickets() uint64           { return 0 }
func ignoreServed(uint64, uint64) {}
func shortly() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}

// startReads runs ri on node until the test ends.
func startReads(t *testing.T, ri *readIndexer, node raft.Node,
	requested func() uint64, served func(uint64, uint64)) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ri.run(node, ctx, nil, requested, served)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

// Everybody who asks while a round is under way is answered by the next one,
// and by that one alone: not by the round under way, whose index may be too
// old for them, and not by one round each.
func TestReadersShareARound(t *testing.T) {
	ri := newReadIndexer()
	begun := make(chan struct{})
	release := make(chan struct{})
	stub := &readNodeStub{lead: 2}
	stub.onRead = func(n int, id []byte) {
		if n == 1 {
			close(begun)
			<-release
		}
		ri.answered(raft.ReadState{Index: uint64(100 * n), RequestCtx: id})
	}
	startReads(t, ri, stub, noTickets, ignoreServed)

	ctx, cancel := shortly()
	defer cancel()
	first := make(chan uint64, 1)
	go func() {
		index, _ := ri.readIndex(ctx)
		first <- index
	}()
	<-begun

	const readers = 50
	results := make(chan uint64, readers)
	for i := 0; i < readers; i++ {
		go func() {
			index, _ := ri.readIndex(ctx)
			results <- index
		}()
	}
	// Let all of them join before the first round ends.
	time.Sleep(200 * time.Millisecond)
	close(release)

	if got := <-first; got != 100 {
		t.Errorf("the first reader got index %d, want 100", got)
	}
	for i := 0; i < readers; i++ {
		if got := <-results; got != 200 {
			t.Fatalf("a reader that came during the first round got index %d, want 200", got)
		}
	}
	if n := len(stub.requests()); n != 2 {
		t.Errorf("%d requests were made for %d readers, want 2", n, readers+1)
	}
}

// Requests from backends are numbered.  A round answers the numbers handed
// out before it began.
func TestTicketsAreServed(t *testing.T) {
	ri := newReadIndexer()
	var requested atomic.Uint64
	type outcome struct{ ticket, index uint64 }
	served := make(chan outcome, 10)

	stub := &readNodeStub{lead: 2}
	stub.onRead = func(n int, id []byte) {
		if n == 1 {
			// Arrives while the round is under way.
			requested.Add(2)
		}
		ri.answered(raft.ReadState{Index: uint64(100 * n), RequestCtx: id})
	}
	requested.Store(3)
	startReads(t, ri, stub, requested.Load,
		func(ticket, index uint64) { served <- outcome{ticket, index} })

	for _, want := range []outcome{{3, 100}, {5, 200}} {
		select {
		case got := <-served:
			if got != want {
				t.Fatalf("served %+v, want %+v", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("nothing served, want %+v", want)
		}
	}
	select {
	case got := <-served:
		t.Fatalf("served %+v with no request open", got)
	case <-time.After(50 * time.Millisecond):
	}
}

// A request that is lost is made again, and only an answer to it counts.
func TestReadRequestIsRepeated(t *testing.T) {
	ri := newReadIndexer()
	stub := &readNodeStub{lead: 2}
	stub.onRead = func(n int, id []byte) {
		switch n {
		case 1:
			// Lost.
		case 2:
			ri.answered(raft.ReadState{Index: 7, RequestCtx: []byte("another request")})
		default:
			ri.answered(raft.ReadState{Index: 42, RequestCtx: id})
		}
	}
	startReads(t, ri, stub, noTickets, ignoreServed)

	ctx, cancel := shortly()
	defer cancel()
	index, err := ri.readIndex(ctx)
	if err != nil || index != 42 {
		t.Fatalf("got index %d, %v; want 42", index, err)
	}
	ids := stub.requests()
	if len(ids) != 3 || string(ids[0]) != string(ids[2]) {
		t.Fatalf("made %d requests, want the same one three times: %x", len(ids), ids)
	}

	// The next round makes another request, so a late answer to the first
	// one cannot be taken for its own.
	if _, err := ri.readIndex(ctx); err != nil {
		t.Fatal(err)
	}
	ids = stub.requests()
	if string(ids[0]) == string(ids[len(ids)-1]) {
		t.Fatal("two rounds made the same request")
	}
}

// With no leader nothing is asked, and the reader gets an error when its time
// is over.  Once there is a leader the read goes through.
func TestReadWithoutLeader(t *testing.T) {
	ri := newReadIndexer()
	stub := &readNodeStub{}
	stub.onRead = func(_ int, id []byte) {
		ri.answered(raft.ReadState{Index: 9, RequestCtx: id})
	}
	startReads(t, ri, stub, noTickets, ignoreServed)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := ri.readIndex(ctx); !errors.Is(err, errReadNotConfirmed) {
		t.Fatalf("got %v, want errReadNotConfirmed", err)
	}
	if n := len(stub.requests()); n != 0 {
		t.Fatalf("%d requests were made with no leader", n)
	}

	stub.mu.Lock()
	stub.lead = 3
	stub.mu.Unlock()
	ctx2, cancel2 := shortly()
	defer cancel2()
	if index, err := ri.readIndex(ctx2); err != nil || index != 9 {
		t.Fatalf("got index %d, %v; want 9", index, err)
	}
}

// Readers do not outlive raft.
func TestReadersFailWhenRaftStops(t *testing.T) {
	ri := newReadIndexer()
	begun := make(chan struct{}, 1)
	stub := &readNodeStub{lead: 2, onRead: func(int, []byte) {
		select {
		case begun <- struct{}{}:
		default:
		}
	}}
	stop := startReads(t, ri, stub, noTickets, ignoreServed)

	ctx, cancel := shortly()
	defer cancel()
	errs := make(chan error, 2)
	read := func() {
		_, err := ri.readIndex(ctx)
		errs <- err
	}
	go read() // in the round under way
	<-begun
	go read() // waiting for the next one
	time.Sleep(50 * time.Millisecond)
	stop()

	for i := 0; i < 2; i++ {
		if err := <-errs; !errors.Is(err, errStopped) {
			t.Errorf("got %v, want errStopped", err)
		}
	}
	if _, err := ri.readIndex(ctx); !errors.Is(err, errStopped) {
		t.Errorf("after the stop: got %v, want errStopped", err)
	}
}

func TestWaitForPosition(t *testing.T) {
	var position atomic.Uint64
	position.Store(4)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := waitForPosition(ctx, 4, position.Load); err != nil {
		t.Errorf("position reached: %v", err)
	}
	if err := waitForPosition(ctx, 5, position.Load); !errors.Is(err, errReadNotApplied) {
		t.Errorf("position not reached: got %v, want errReadNotApplied", err)
	}

	ctx2, cancel2 := shortly()
	defer cancel2()
	go func() {
		time.Sleep(20 * time.Millisecond)
		position.Store(6)
	}()
	if err := waitForPosition(ctx2, 5, position.Load); err != nil {
		t.Errorf("position reached later: %v", err)
	}
}

// A read index counts only if it is that of an entry of the leader's term,
// and only this node's own requests are sent.
func TestReadMessagesWithheld(t *testing.T) {
	st := raft.NewMemoryStorage()
	if err := st.Append([]raftpb.Entry{{Index: 1, Term: 1}, {Index: 2, Term: 3}}); err != nil {
		t.Fatal(err)
	}

	if !readIndexUsable(st, 2, 3) {
		t.Error("an index of the current term was refused")
	}
	if readIndexUsable(st, 1, 3) {
		t.Error("an index of an earlier term was accepted")
	}
	if !readIndexUsable(st, 5, 3) {
		t.Error("an index this follower does not have yet was refused")
	}

	cases := []struct {
		name string
		msg  raftpb.Message
		want bool
	}{
		{"own request", raftpb.Message{Type: raftpb.MsgReadIndex, From: 1, To: 2}, false},
		{"request passed on", raftpb.Message{Type: raftpb.MsgReadIndex, From: 3, To: 2}, true},
		{"good answer", raftpb.Message{Type: raftpb.MsgReadIndexResp, From: 1, To: 2, Term: 3, Index: 2}, false},
		{"answer too old", raftpb.Message{Type: raftpb.MsgReadIndexResp, From: 1, To: 2, Term: 3, Index: 1}, true},
		{"answer unknown", raftpb.Message{Type: raftpb.MsgReadIndexResp, From: 1, To: 2, Term: 3, Index: 5}, true},
		{"heartbeat", raftpb.Message{Type: raftpb.MsgHeartbeat, From: 1, To: 2, Term: 3}, false},
	}
	for _, c := range cases {
		if got := withholdReadMessage(c.msg, 1, st); got != c.want {
			t.Errorf("%s: withheld is %v, want %v", c.name, got, c.want)
		}
	}
}

// A node announces the cluster ID only as the leader, and only once its store
// has applied an entry of its own term.
func TestSettledTerm(t *testing.T) {
	st := raft.NewMemoryStorage()
	if err := st.Append([]raftpb.Entry{{Index: 1, Term: 1}, {Index: 2, Term: 3}}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		leads    bool
		position uint64
		want     uint64
	}{
		{"follower", false, 2, 0},
		{"store behind", true, 1, 0},
		{"nothing applied", true, 0, 0},
		{"store ahead of the log", true, 5, 0},
		{"settled", true, 2, 3},
	}
	for _, c := range cases {
		if got := settledTerm(c.leads, 3, c.position, st); got != c.want {
			t.Errorf("%s: got term %d, want %d", c.name, got, c.want)
		}
	}
}

// readCluster is a raft cluster inside the test: voters 1, 2 and 3 and
// learner 4, each with a readIndexer, joined by a network that can be cut.
type readCluster struct {
	t     *testing.T
	ctx   context.Context
	nodes map[uint64]*readClusterNode

	mu       sync.Mutex
	isolated map[uint64]bool

	// For tests that need more than read indexes: called from a node's Ready
	// loop for its status after each Ready, and for each committed entry.
	onStatus func(id uint64, st raft.Status)
	onEntry  func(id uint64, e raftpb.Entry)
}

type readClusterNode struct {
	id   uint64
	node raft.Node
	st   *raft.MemoryStorage
	ri   *readIndexer

	mu      sync.Mutex
	applied map[string]uint64 // index of each value applied
}

func newReadCluster(t *testing.T) *readCluster {
	return newReadClusterWith(t, nil, nil)
}

func newReadClusterWith(t *testing.T, onStatus func(uint64, raft.Status),
	onEntry func(uint64, raftpb.Entry)) *readCluster {
	ctx, cancel := context.WithCancel(context.Background())
	c := &readCluster{
		t:        t,
		ctx:      ctx,
		nodes:    make(map[uint64]*readClusterNode),
		isolated: make(map[uint64]bool),
		onStatus: onStatus,
		onEntry:  onEntry,
	}

	for id := uint64(1); id <= 4; id++ {
		st := raft.NewMemoryStorage()
		if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{
			Index: 1,
			Term:  1,
			ConfState: raftpb.ConfState{
				Voters:   []uint64{1, 2, 3},
				Learners: []uint64{4},
			},
		}}); err != nil {
			t.Fatal(err)
		}
		if err := st.SetHardState(raftpb.HardState{Term: 1, Commit: 1}); err != nil {
			t.Fatal(err)
		}
		node, err := startRaftNode(&raft.Config{
			ID:              id,
			ElectionTick:    10,
			HeartbeatTick:   1,
			Storage:         st,
			Applied:         1,
			MaxSizePerMsg:   1 << 20,
			MaxInflightMsgs: 256,
			PreVote:         true,
			CheckQuorum:     true,
			ReadOnlyOption:  raft.ReadOnlySafe,
			Logger:          raftLogger{},
		}, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.nodes[id] = &readClusterNode{id: id, node: node, st: st,
			ri: newReadIndexer(), applied: make(map[string]uint64)}
	}

	var wg sync.WaitGroup
	for _, n := range c.nodes {
		n := n
		wg.Add(2)
		go func() {
			defer wg.Done()
			c.drive(n)
		}()
		go func() {
			defer wg.Done()
			n.ri.run(n.node, ctx, nil, noTickets, ignoreServed)
		}()
	}
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		for _, n := range c.nodes {
			n.node.Stop()
		}
	})
	return c
}

// drive is the node's Ready loop.
func (c *readCluster) drive(n *readClusterNode) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			n.node.Tick()
		case rd := <-n.node.Ready():
			status := n.node.Status()
			if err := n.st.Append(rd.Entries); err != nil {
				c.t.Error(err)
				return
			}
			if !raft.IsEmptyHardState(rd.HardState) {
				n.st.SetHardState(rd.HardState)
			}
			for _, rs := range rd.ReadStates {
				if readIndexUsable(n.st, rs.Index, status.Term) {
					n.ri.answered(rs)
				}
			}
			for _, m := range rd.Messages {
				if !withholdReadMessage(m, n.id, n.st) {
					c.send(m)
				}
			}
			n.mu.Lock()
			for _, e := range rd.CommittedEntries {
				n.applied[string(e.Data)] = e.Index
			}
			n.mu.Unlock()
			if c.onEntry != nil {
				for _, e := range rd.CommittedEntries {
					c.onEntry(n.id, e)
				}
			}
			n.node.Advance()
			if c.onStatus != nil {
				c.onStatus(n.id, n.node.Status())
			}
		}
	}
}

func (c *readCluster) send(m raftpb.Message) {
	c.mu.Lock()
	cut := c.isolated[m.From] || c.isolated[m.To]
	c.mu.Unlock()
	if to := c.nodes[m.To]; to != nil && !cut {
		to.node.Step(c.ctx, m)
	}
}

func (c *readCluster) isolate(id uint64, cut bool) {
	c.mu.Lock()
	c.isolated[id] = cut
	c.mu.Unlock()
}

// leader waits until one of ids leads.
func (c *readCluster) leader(ids ...uint64) uint64 {
	c.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		for _, id := range ids {
			if c.nodes[id].node.Status().RaftState == raft.StateLeader {
				return id
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.t.Fatalf("no leader among nodes %v", ids)
	return 0
}

// write commits value through the leader and returns its index.
func (c *readCluster) write(leader uint64, value string) uint64 {
	c.t.Helper()
	ctx, cancel := shortly()
	defer cancel()
	n := c.nodes[leader]
	if err := n.node.Propose(ctx, []byte(value)); err != nil {
		c.t.Fatalf("propose on node %d: %v", leader, err)
	}
	for ctx.Err() == nil {
		n.mu.Lock()
		index, ok := n.applied[value]
		n.mu.Unlock()
		if ok {
			return index
		}
		time.Sleep(time.Millisecond)
	}
	c.t.Fatalf("%q was not committed", value)
	return 0
}

// Every member, the learner included, gets a read index that covers the last
// committed write, however far it has applied the log itself.
func TestReadIndexOnEveryMember(t *testing.T) {
	c := newReadCluster(t)
	leader := c.leader(1, 2, 3)

	for _, value := range []string{"a", "b", "c"} {
		written := c.write(leader, value)
		for id, n := range c.nodes {
			ctx, cancel := shortly()
			index, err := n.ri.readIndex(ctx)
			cancel()
			if err != nil {
				t.Fatalf("node %d: %v", id, err)
			}
			if index < written {
				t.Fatalf("node %d got read index %d, before the write at %d", id, index, written)
			}
		}
	}
}

// A leader cut off from the others gets no read index, not even while it
// still believes that it leads.  The read works again, and sees the writes
// made meanwhile, once it is back.
func TestReadIndexOnIsolatedLeader(t *testing.T) {
	c := newReadCluster(t)
	old := c.leader(1, 2, 3)
	c.write(old, "before")
	c.isolate(old, true)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if index, err := c.nodes[old].ri.readIndex(ctx); !errors.Is(err, errReadNotConfirmed) {
		t.Fatalf("the isolated leader got index %d, %v; want errReadNotConfirmed", index, err)
	}

	var rest []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != old {
			rest = append(rest, id)
		}
	}
	written := c.write(c.leader(rest...), "meanwhile")

	c.isolate(old, false)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel2()
	index, err := c.nodes[old].ri.readIndex(ctx2)
	if err != nil {
		t.Fatalf("after the partition: %v", err)
	}
	if index < written {
		t.Fatalf("after the partition: read index %d, before the write at %d", index, written)
	}
}
