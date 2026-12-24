package main

import (
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/quorum"
	"go.etcd.io/raft/v3/raftpb"
	"go.etcd.io/raft/v3/tracker"
)

func TestMemberRole(t *testing.T) {
	cfg := tracker.Config{
		Voters: quorum.JointConfig{
			quorum.MajorityConfig{1: {}, 2: {}},
			quorum.MajorityConfig{4: {}},
		},
		Learners:     map[uint64]struct{}{3: {}},
		LearnersNext: map[uint64]struct{}{5: {}},
	}
	for id, want := range map[uint64]string{
		1: roleVoter, 2: roleVoter, 4: roleVoter,
		3: roleLearner, 5: roleLearner, 9: "",
	} {
		if got := memberRole(cfg, id); got != want {
			t.Errorf("memberRole(%d) = %q, want %q", id, got, want)
		}
	}

	cs := raftpb.ConfState{
		Voters:         []uint64{1, 2},
		Learners:       []uint64{3},
		VotersOutgoing: []uint64{1, 2, 5},
		LearnersNext:   []uint64{5},
	}
	for id, want := range map[uint64]string{
		1: roleVoter, 2: roleVoter, 3: roleLearner, 5: roleVoter,
	} {
		if got := confStateRole(cs, id); got != want {
			t.Errorf("confStateRole(%d) = %q, want %q", id, got, want)
		}
	}
}

func TestLearnerCaughtUp(t *testing.T) {
	const last = 1000
	for _, c := range []struct {
		name  string
		pr    tracker.Progress
		heard bool
		want  bool
	}{
		{"level", tracker.Progress{Match: last, State: tracker.StateReplicate}, true, true},
		{"within the allowance", tracker.Progress{Match: last - learnerPromoteMaxLag, State: tracker.StateReplicate}, true, true},
		{"behind", tracker.Progress{Match: last - learnerPromoteMaxLag - 1, State: tracker.StateReplicate}, true, false},
		{"empty", tracker.Progress{State: tracker.StateReplicate}, true, false},
		{"probing", tracker.Progress{Match: last, State: tracker.StateProbe}, true, false},
		{"receiving a snapshot", tracker.Progress{Match: last, State: tracker.StateSnapshot}, true, false},
		{"silent", tracker.Progress{Match: last, State: tracker.StateReplicate}, false, false},
	} {
		if got := learnerCaughtUp(c.pr, last, c.heard); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// A learner is reported with its role, and the leader reports how far each
// member has got.
func TestNodeListRoles(t *testing.T) {
	isolateNodeListFixture(t)
	nodes = map[uint64]string{1: "one.example:2380", 2: "two.example:2380"}
	setConfState(raftpb.ConfState{Voters: []uint64{1}, Learners: []uint64{2}})
	atomic.StoreInt32(&running, 1)
	raftNode = nodeListStatusStub{status: raft.Status{
		BasicStatus: raft.BasicStatus{ID: 1, SoftState: raft.SoftState{Lead: 1, RaftState: raft.StateLeader}},
		Progress:    map[uint64]tracker.Progress{1: {Match: 12}, 2: {Match: 7, IsLearner: true}},
	}}
	want := `[{"active":true,"address":"one.example:2380","id":1,"match":12,"name":"","role":"voter"},` +
		`{"active":false,"address":"two.example:2380","id":2,"match":7,"name":"","role":"learner"}]`
	if got := readNodeListFixture(); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// Membership changes that would change a member's role behind the caller's
// back, or promote a learner that is behind, are refused before anything is
// proposed.  The stub node cannot propose, so reaching a proposal fails the
// test with a different code.
func TestLearnerChangesRefused(t *testing.T) {
	isolateNodeListFixture(t)
	oldWindow := peerActivityWindow
	t.Cleanup(func() { peerActivityWindow = oldWindow })
	peerActivityWindow = time.Minute
	peerLastHeard = map[uint64]time.Time{3: time.Now(), 4: time.Now()}
	nodes = map[uint64]string{}

	atomic.StoreInt32(&running, 1)
	raftNode = nodeListStatusStub{status: raft.Status{
		BasicStatus: raft.BasicStatus{ID: 1, SoftState: raft.SoftState{Lead: 1, RaftState: raft.StateLeader}},
		Config: tracker.Config{
			Voters:   quorum.JointConfig{quorum.MajorityConfig{1: {}, 2: {}}, nil},
			Learners: map[uint64]struct{}{3: {}, 4: {}},
		},
		Progress: map[uint64]tracker.Progress{
			1: {Match: 500, State: tracker.StateReplicate},
			2: {Match: 500, State: tracker.StateReplicate},
			3: {Match: 100, State: tracker.StateReplicate, IsLearner: true},
			4: {Match: 500, State: tracker.StateProbe, IsLearner: true},
		},
	}}

	if rc := pgraft_go_promote_learner(3); rc != proposeNotCaughtUp {
		t.Errorf("promoting a learner that is behind returned %d", rc)
	}
	if rc := pgraft_go_promote_learner(4); rc != proposeNotCaughtUp {
		t.Errorf("promoting a learner that is being probed returned %d", rc)
	}
	if rc := pgraft_go_promote_learner(9); rc != proposeWrongRole {
		t.Errorf("promoting a node that is not a member returned %d", rc)
	}
	if rc := pgraft_go_promote_learner(2); rc != 0 {
		t.Errorf("promoting a voter returned %d", rc)
	}

	if rc := addMember(2, "two.example", 2380, true); rc != proposeWrongRole {
		t.Errorf("adding a voter as a learner returned %d", rc)
	}
	if rc := addMember(3, "three.example", 2380, false); rc != proposeWrongRole {
		t.Errorf("adding a learner as a voter returned %d", rc)
	}
	if rc := addMember(3, "three.example", 2380, true); rc != 0 {
		t.Errorf("adding a learner again returned %d", rc)
	}
	if rc := addMember(2, "two.example", 2380, false); rc != 0 {
		t.Errorf("adding a voter again returned %d", rc)
	}
}

// learnerCluster is three raft nodes in one process: voters 1 and 2 and
// learner 3.  Messages to and from the nodes in cut are dropped.
type learnerCluster struct {
	t       *testing.T
	nodes   map[uint64]*raft.RawNode
	storage map[uint64]*raft.MemoryStorage
	cut     map[uint64]bool
}

func newLearnerCluster(t *testing.T) *learnerCluster {
	c := &learnerCluster{
		t:       t,
		nodes:   make(map[uint64]*raft.RawNode),
		storage: make(map[uint64]*raft.MemoryStorage),
		cut:     make(map[uint64]bool),
	}
	for id := uint64(1); id <= 3; id++ {
		st := raft.NewMemoryStorage()
		err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{
			Index:     1,
			Term:      1,
			ConfState: raftpb.ConfState{Voters: []uint64{1, 2}, Learners: []uint64{3}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		rn, err := raft.NewRawNode(&raft.Config{
			ID:              id,
			ElectionTick:    10,
			HeartbeatTick:   1,
			Storage:         st,
			MaxSizePerMsg:   1024 * 1024,
			MaxInflightMsgs: 256,
		})
		if err != nil {
			t.Fatal(err)
		}
		c.nodes[id], c.storage[id] = rn, st
	}
	return c
}

// run handles every node's Ready and delivers the messages until the
// cluster is quiet.
func (c *learnerCluster) run() {
	c.t.Helper()
	for round := 0; round < 1000; round++ {
		var msgs []raftpb.Message
		for id := uint64(1); id <= 3; id++ {
			rn := c.nodes[id]
			for rn.HasReady() {
				rd := rn.Ready()
				if !raft.IsEmptyHardState(rd.HardState) {
					if err := c.storage[id].SetHardState(rd.HardState); err != nil {
						c.t.Fatal(err)
					}
				}
				if err := c.storage[id].Append(rd.Entries); err != nil {
					c.t.Fatal(err)
				}
				msgs = append(msgs, rd.Messages...)
				rn.Advance(rd)
			}
		}
		if len(msgs) == 0 {
			return
		}
		for _, m := range msgs {
			if c.cut[m.From] || c.cut[m.To] {
				continue
			}
			// A node may refuse a message, for example one from an
			// earlier term; that is not an error here.
			_ = c.nodes[m.To].Step(m)
		}
	}
	c.t.Fatal("the cluster did not become quiet")
}

// With two voters and a learner, an entry held by the leader and the
// learner is on two of three members but only one of two voters, and must
// not commit.
func TestLearnerDoesNotCountTowardsCommit(t *testing.T) {
	c := newLearnerCluster(t)
	leader := c.nodes[1]

	if err := leader.Campaign(); err != nil {
		t.Fatal(err)
	}
	c.run()
	if state := leader.Status().RaftState; state != raft.StateLeader {
		t.Fatalf("node 1 is %s, not the leader", state)
	}
	if state := c.nodes[3].Status().RaftState; state != raft.StateFollower {
		t.Fatalf("the learner is %s", state)
	}

	// A learner does not stand for election either.
	if err := c.nodes[3].Campaign(); err != nil {
		t.Fatal(err)
	}
	c.run()
	if lead := c.nodes[3].Status().Lead; lead != 1 {
		t.Fatalf("the learner follows node %d after campaigning", lead)
	}

	before := leader.Status().Commit
	c.cut[2] = true
	if err := leader.Propose([]byte("held by the leader and the learner")); err != nil {
		t.Fatal(err)
	}
	c.run()

	status := leader.Status()
	if !status.Progress[3].IsLearner {
		t.Fatal("node 3 is not tracked as a learner")
	}
	if status.Progress[3].Match <= before {
		t.Fatalf("the learner did not receive the entry (match %d, commit %d)",
			status.Progress[3].Match, before)
	}
	if status.Commit != before {
		t.Fatalf("commit moved from %d to %d with only the leader and the learner",
			before, status.Commit)
	}
	if learnerCommit := c.nodes[3].Status().Commit; learnerCommit > before {
		t.Fatalf("the learner committed up to %d, beyond %d", learnerCommit, before)
	}

	// The second voter returns, and the entry commits.
	c.cut[2] = false
	for i := 0; i < 50 && leader.Status().Commit == before; i++ {
		leader.Tick()
		c.run()
	}
	if leader.Status().Commit <= before {
		t.Fatal("the entry did not commit once both voters held it")
	}

	// Promoting the learner makes it count: with three voters, the leader
	// and the former learner are a majority without node 2.
	cc := raftpb.ConfChange{Type: raftpb.ConfChangeAddNode, NodeID: 3}
	if err := leader.ProposeConfChange(cc); err != nil {
		t.Fatal(err)
	}
	c.run()
	for id := uint64(1); id <= 3; id++ {
		c.nodes[id].ApplyConfChange(cc)
	}
	c.run()
	if memberRole(leader.Status().Config, 3) != roleVoter {
		t.Fatal("node 3 is not a voter after the promotion")
	}

	before = leader.Status().Commit
	c.cut[2] = true
	if err := leader.Propose([]byte("held by two of three voters")); err != nil {
		t.Fatal(err)
	}
	c.run()
	if leader.Status().Commit <= before {
		t.Fatal("the entry did not commit with two of three voters")
	}
}
