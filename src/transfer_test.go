package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/quorum"
	"go.etcd.io/raft/v3/tracker"
)

// transferStatus builds the status of leader 1 in a cluster whose voters
// are 1, 2 and 3 and whose learner is 4, with the given match indexes.
func transferStatus(match map[uint64]uint64) raft.Status {
	st := raft.Status{
		Config: tracker.Config{
			Voters: quorum.JointConfig{
				quorum.MajorityConfig{1: {}, 2: {}, 3: {}},
				nil,
			},
			Learners: map[uint64]struct{}{4: {}},
		},
		Progress: make(map[uint64]tracker.Progress),
	}
	st.ID = 1
	st.Lead = 1
	st.RaftState = raft.StateLeader
	for id, m := range match {
		st.Progress[id] = tracker.Progress{Match: m}
	}
	return st
}

func heardFrom(ids ...uint64) func(uint64) bool {
	return func(id uint64) bool {
		for _, h := range ids {
			if h == id {
				return true
			}
		}
		return false
	}
}

func TestCheckTransferTarget(t *testing.T) {
	st := transferStatus(map[uint64]uint64{1: 10, 2: 10, 3: 10, 4: 10})
	heard := heardFrom(2, 4)

	if err := checkTransferTarget(st, 2, heard); err != nil {
		t.Errorf("reachable voter refused: %v", err)
	}
	if err := checkTransferTarget(st, 1, heard); err != nil {
		t.Errorf("the leader itself refused: %v", err)
	}
	if err := checkTransferTarget(st, 3, heard); !errors.Is(err, errTransferUnreachable) {
		t.Errorf("silent voter: got %v, want errTransferUnreachable", err)
	}
	if err := checkTransferTarget(st, 4, heard); !errors.Is(err, errTransferNotVoter) {
		t.Errorf("learner: got %v, want errTransferNotVoter", err)
	}
	if err := checkTransferTarget(st, 9, heard); !errors.Is(err, errTransferNotVoter) {
		t.Errorf("unknown node: got %v, want errTransferNotVoter", err)
	}
}

func TestPickTransferTarget(t *testing.T) {
	cases := []struct {
		name  string
		match map[uint64]uint64
		heard []uint64
		want  uint64
	}{
		{"most up to date", map[uint64]uint64{1: 10, 2: 7, 3: 9, 4: 10}, []uint64{2, 3, 4}, 3},
		{"lowest ID when level", map[uint64]uint64{1: 10, 2: 9, 3: 9}, []uint64{2, 3}, 2},
		{"silent follower skipped", map[uint64]uint64{1: 10, 2: 10, 3: 4}, []uint64{3}, 3},
		{"learner never picked", map[uint64]uint64{1: 10, 4: 10}, []uint64{4}, 0},
		{"nobody reachable", map[uint64]uint64{1: 10, 2: 10, 3: 10}, nil, 0},
	}
	for _, c := range cases {
		got, err := pickTransferTarget(transferStatus(c.match), heardFrom(c.heard...))
		if c.want == 0 {
			if !errors.Is(err, errTransferNoTarget) {
				t.Errorf("%s: got node %d, %v; want errTransferNoTarget", c.name, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got node %d, %v; want node %d", c.name, got, err, c.want)
		}
	}
}

func TestTransferErrorCode(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{errTransferNotLeader, transferNotLeader},
		{errTransferNotVoter, transferNotVoter},
		{errTransferUnreachable, transferUnreachable},
		{errTransferNoTarget, transferNoTarget},
		{errTransferFailed, transferFailed},
		{errStopped, proposeStopped},
	}
	for _, c := range cases {
		if got := int(transferErrorCode(c.err)); got != c.want {
			t.Errorf("%v: got %d, want %d", c.err, got, c.want)
		}
	}
}

// transferNodeStub plays the leader in a transfer: after the request it
// reports each status in turn, then the last one for good.
type transferNodeStub struct {
	raft.Node
	mu        sync.Mutex
	before    raft.Status
	after     []raft.Status
	requested uint64
}

func (n *transferNodeStub) Status() raft.Status {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.requested == 0 {
		return n.before
	}
	st := n.after[0]
	if len(n.after) > 1 {
		n.after = n.after[1:]
	}
	return st
}

func (n *transferNodeStub) TransferLeadership(_ context.Context, _, transferee uint64) {
	n.mu.Lock()
	n.requested = transferee
	n.mu.Unlock()
}

func isolateTransferFixture(t *testing.T, heard ...uint64) {
	oldCtx, oldStop := raftCtx, stopChan
	oldHeard, oldWindow := peerLastHeard, peerActivityWindow
	t.Cleanup(func() {
		raftCtx, stopChan = oldCtx, oldStop
		peerLastHeardMutex.Lock()
		peerLastHeard, peerActivityWindow = oldHeard, oldWindow
		peerLastHeardMutex.Unlock()
	})
	raftCtx = context.Background()
	stopChan = make(chan struct{})
	peerLastHeardMutex.Lock()
	peerLastHeard = make(map[uint64]time.Time)
	peerActivityWindow = time.Minute
	peerLastHeardMutex.Unlock()
	for _, id := range heard {
		notePeerHeard(id)
	}
}

// transferring and following are the states the old leader goes through:
// the transfer pending, then following lead (0 while no leader is known).
func transferring(st raft.Status, target uint64) raft.Status {
	st.LeadTransferee = target
	return st
}

func following(st raft.Status, lead uint64) raft.Status {
	st.RaftState = raft.StateFollower
	st.Lead = lead
	st.LeadTransferee = 0
	return st
}

func TestTransferLeadership(t *testing.T) {
	base := transferStatus(map[uint64]uint64{1: 10, 2: 8, 3: 10, 4: 10})

	t.Run("named target", func(t *testing.T) {
		isolateTransferFixture(t, 2, 3)
		node := &transferNodeStub{before: base, after: []raft.Status{
			transferring(base, 2), following(base, 0), following(base, 2),
		}}
		got, err := transferLeadership(node, 2, 5*time.Second)
		if err != nil || got != 2 {
			t.Fatalf("got node %d, %v; want node 2", got, err)
		}
		if node.requested != 2 {
			t.Errorf("asked raft for node %d, want 2", node.requested)
		}
	})

	t.Run("most up to date follower", func(t *testing.T) {
		isolateTransferFixture(t, 2, 3)
		node := &transferNodeStub{before: base, after: []raft.Status{
			transferring(base, 3), following(base, 3),
		}}
		got, err := transferLeadership(node, 0, 5*time.Second)
		if err != nil || got != 3 {
			t.Fatalf("got node %d, %v; want node 3", got, err)
		}
	})

	t.Run("already the leader", func(t *testing.T) {
		isolateTransferFixture(t, 2, 3)
		node := &transferNodeStub{before: base}
		got, err := transferLeadership(node, 1, 5*time.Second)
		if err != nil || got != 1 {
			t.Fatalf("got node %d, %v; want node 1", got, err)
		}
		if node.requested != 0 {
			t.Errorf("raft was asked to transfer to node %d", node.requested)
		}
	})

	t.Run("refusals ask raft for nothing", func(t *testing.T) {
		isolateTransferFixture(t, 2, 4)
		cases := []struct {
			name   string
			before raft.Status
			target uint64
			want   error
		}{
			{"on a follower", following(base, 2), 3, errTransferNotLeader},
			{"learner", base, 4, errTransferNotVoter},
			{"not a member", base, 9, errTransferNotVoter},
			{"unreachable", base, 3, errTransferUnreachable},
		}
		for _, c := range cases {
			node := &transferNodeStub{before: c.before}
			_, err := transferLeadership(node, c.target, 5*time.Second)
			if !errors.Is(err, c.want) {
				t.Errorf("%s: got %v, want %v", c.name, err, c.want)
			}
			if node.requested != 0 {
				t.Errorf("%s: raft was asked to transfer to node %d", c.name, node.requested)
			}
		}
	})

	t.Run("no follower reachable", func(t *testing.T) {
		isolateTransferFixture(t)
		node := &transferNodeStub{before: base}
		if _, err := transferLeadership(node, 0, 5*time.Second); !errors.Is(err, errTransferNoTarget) {
			t.Fatalf("got %v, want errTransferNoTarget", err)
		}
	})

	t.Run("abandoned by raft", func(t *testing.T) {
		isolateTransferFixture(t, 2, 3)
		node := &transferNodeStub{before: base, after: []raft.Status{
			transferring(base, 2), transferring(base, 2), base,
		}}
		if _, err := transferLeadership(node, 2, 5*time.Second); !errors.Is(err, errTransferFailed) {
			t.Fatalf("got %v, want errTransferFailed", err)
		}
	})

	t.Run("another node wins", func(t *testing.T) {
		isolateTransferFixture(t, 2, 3)
		node := &transferNodeStub{before: base, after: []raft.Status{
			transferring(base, 2), following(base, 0), following(base, 3),
		}}
		if _, err := transferLeadership(node, 2, 5*time.Second); !errors.Is(err, errTransferFailed) {
			t.Fatalf("got %v, want errTransferFailed", err)
		}
	})

	t.Run("no outcome", func(t *testing.T) {
		isolateTransferFixture(t, 2, 3)
		node := &transferNodeStub{before: base, after: []raft.Status{transferring(base, 2)}}
		if _, err := transferLeadership(node, 2, 100*time.Millisecond); !errors.Is(err, errTransferFailed) {
			t.Fatalf("got %v, want errTransferFailed", err)
		}
	})

	t.Run("shutdown while waiting", func(t *testing.T) {
		isolateTransferFixture(t, 2, 3)
		node := &transferNodeStub{before: base, after: []raft.Status{transferring(base, 2)}}
		close(stopChan)
		if _, err := transferLeadership(node, 2, 5*time.Second); !errors.Is(err, errStopped) {
			t.Fatalf("got %v, want errStopped", err)
		}
	})
}
