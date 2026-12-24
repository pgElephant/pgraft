package main

// Tests for the changes that would leave a cluster without a voter: refusing
// them, and starting from a log that already holds one.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/quorum"
	"go.etcd.io/raft/v3/raftpb"
	"go.etcd.io/raft/v3/tracker"
)

func votersAndLearners(voters, learners []uint64) tracker.Config {
	cfg := tracker.Config{Voters: quorum.JointConfig{quorum.MajorityConfig{}, nil}}
	for _, id := range voters {
		cfg.Voters[0][id] = struct{}{}
	}
	for _, id := range learners {
		if cfg.Learners == nil {
			cfg.Learners = make(map[uint64]struct{})
		}
		cfg.Learners[id] = struct{}{}
	}
	return cfg
}

func TestAcceptConfChange(t *testing.T) {
	const (
		add     = raftpb.ConfChangeAddNode
		learner = raftpb.ConfChangeAddLearnerNode
		remove  = raftpb.ConfChangeRemoveNode
	)
	for _, c := range []struct {
		name     string
		voters   []uint64
		learners []uint64
		typ      raftpb.ConfChangeType
		id       uint64
		want     error
	}{
		{"the only member", []uint64{1}, nil, remove, 1, errLastVoter},
		{"the only voter, with a learner", []uint64{1}, []uint64{2}, remove, 1, errLastVoter},
		{"the only voter to a learner", []uint64{1}, nil, learner, 1, errLastVoter},
		{"the learner", []uint64{1}, []uint64{2}, remove, 2, nil},
		{"one of two voters", []uint64{1, 2}, nil, remove, 1, nil},
		{"a node that is not a member", []uint64{1}, nil, remove, 9, nil},
		{"promotion", []uint64{1}, []uint64{2}, add, 2, nil},
		{"the first member", nil, nil, add, 1, nil},
	} {
		cc := raftpb.ConfChange{Type: c.typ, NodeID: c.id}
		if err := acceptConfChange(votersAndLearners(c.voters, c.learners), cc.AsV2()); err != c.want {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}

	// Anything else raft would panic on is an error too.
	if err := acceptConfChange(votersAndLearners([]uint64{1}, nil), raftpb.ConfChangeV2{}); err == nil {
		t.Error("leaving a joint configuration that was never entered was accepted")
	}
}

// isolateProposals gives a test its own context and stop channel, which a
// proposal needs.
func isolateProposals(t *testing.T) {
	isolateNodeListFixture(t)
	oldCtx, oldCancel, oldStop, oldIndex := raftCtx, raftCancel, stopChan, lastConfIndex.Load()
	raftCtx, raftCancel = context.WithCancel(context.Background())
	stopChan = make(chan struct{})
	lastConfIndex.Store(0)
	cancel := raftCancel
	t.Cleanup(func() {
		cancel()
		raftCtx, raftCancel, stopChan = oldCtx, oldCancel, oldStop
		lastConfIndex.Store(oldIndex)
	})
}

// The stub node cannot propose, so a removal that is not refused before the
// proposal ends in a panic, which is reported as -1.
func TestRemoveLastVoterRefused(t *testing.T) {
	isolateProposals(t)
	atomic.StoreInt32(&running, 1)

	for _, learners := range [][]uint64{nil, {2}} {
		raftNode = nodeListStatusStub{status: raft.Status{
			BasicStatus: raft.BasicStatus{ID: 1, SoftState: raft.SoftState{Lead: 1, RaftState: raft.StateLeader}},
			Config:      votersAndLearners([]uint64{1}, learners),
		}}
		if rc := pgraft_go_remove_peer(1); rc != proposeLastVoter {
			t.Errorf("removing the only voter with learners %v returned %d", learners, rc)
		}
		if rc := pgraft_go_remove_peer(9); rc != 0 {
			t.Errorf("removing a node that is not a member returned %d", rc)
		}
	}
	if n := atomic.LoadInt32(&applyWaiterRefs); n != 0 {
		t.Errorf("%d waiters are left", n)
	}
}

func testRaftConfig(ps *PersistentStorage, applied uint64) *raft.Config {
	return &raft.Config{
		ID: 1, ElectionTick: 10, HeartbeatTick: 1, Storage: ps, Applied: applied,
		MaxInflightMsgs: 256, MaxSizePerMsg: math.MaxUint64,
		PreVote: true, CheckQuorum: true,
	}
}

// runNode does the part of the Ready loop that a test can do without the C
// side, until done returns true.  It returns the index of every configuration
// change that was passed over.
func runNode(t *testing.T, ps *PersistentStorage, done func() bool) []uint64 {
	t.Helper()
	var skipped []uint64
	deadline := time.After(10 * time.Second)
	for !done() {
		select {
		case <-deadline:
			t.Fatal("the node did not get there in time")
		case <-time.After(time.Millisecond):
			// Once it leads there is nothing left to wait for, and a
			// member that never answers would make it step down.
			if raftNode.Status().Lead == raft.None {
				raftNode.Tick()
			}
		case rd := <-raftNode.Ready():
			if err := ps.SaveReady(rd.Snapshot, rd.Entries, rd.HardState); err != nil {
				t.Fatal(err)
			}
			if confChangeIgnored(ps, rd.Entries) {
				failConfWaiters(errConfChangePending)
			}
			for _, e := range rd.CommittedEntries {
				if e.Type == raftpb.EntryConfChange {
					var cc raftpb.ConfChange
					if err := cc.Unmarshal(e.Data); err != nil {
						t.Fatal(err)
					}
					err := applyConfChange(e.Index, cc)
					if err != nil {
						skipped = append(skipped, e.Index)
					}
					lastConfIndex.Store(e.Index)
					notifyWaiter(confWaiters, confWaitKey(cc.Type, cc.NodeID), err)
				}
			}
			raftNode.Advance()
		}
	}
	return skipped
}

// useStorage makes ps the storage of the node under test, and the node the
// one with ID 1.
func useStorage(t *testing.T, ps *PersistentStorage) {
	oldStorage, oldConfig := raftStorage, raftConfig
	t.Cleanup(func() { raftStorage, raftConfig = oldStorage, oldConfig })
	raftStorage, raftConfig = ps, &raft.Config{ID: 1}
	nodes = map[uint64]string{1: "127.0.0.1:7001"}
}

// A log written by a release that let the last voter be removed.  The node
// has to start, pass over the entry, lead and take the next change, and to
// come to the same membership when it starts once more.
func TestLogWithLastVoterRemoved(t *testing.T) {
	isolateProposals(t)
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	useStorage(t, ps)

	ents := []raftpb.Entry{confEntry(t, 1, 1, raftpb.ConfChangeAddNode, 1)}
	ents = append(ents, testEntries(2, 2, 2)...)
	ents = append(ents, confEntry(t, 3, 2, raftpb.ConfChangeRemoveNode, 1))
	if err := ps.SaveReady(raftpb.Snapshot{}, ents, raftpb.HardState{Term: 2, Vote: 1, Commit: 3}); err != nil {
		t.Fatal(err)
	}

	raftNode = raft.RestartNode(testRaftConfig(ps, 0))
	skipped := runNode(t, ps, func() bool {
		st := raftNode.Status()
		return st.RaftState == raft.StateLeader && st.Applied == st.Commit && st.Commit > 3
	})
	if fmt.Sprint(skipped) != "[3]" {
		t.Errorf("passed over %v, want [3]", skipped)
	}
	if cs := getConfState(); fmt.Sprint(cs.Voters) != "[1]" {
		t.Errorf("voters are %v, want [1]", cs.Voters)
	}
	if saved, err := loadMembers(); err != nil || saved[1] == "" {
		t.Errorf("saved members are %v, error %v", saved, err)
	}

	cc := raftpb.ConfChange{Type: raftpb.ConfChangeAddLearnerNode, NodeID: 2, Context: []byte("127.0.0.1:7002")}
	if err := raftNode.ProposeConfChange(raftCtx, cc); err != nil {
		t.Fatal(err)
	}
	runNode(t, ps, func() bool { return len(getConfState().Learners) == 1 })
	raftNode.Stop()
	hs, _, _ := ps.InitialState()
	ps.Close()

	ps = mustOpen(t, dir)
	defer ps.Close()
	raftStorage = ps
	setConfState(raftpb.ConfState{})
	raftNode = raft.RestartNode(testRaftConfig(ps, 0))
	defer raftNode.Stop()
	skipped = runNode(t, ps, func() bool { return raftNode.Status().Applied >= hs.Commit })
	if fmt.Sprint(skipped) != "[3]" {
		t.Errorf("passed over %v at the second start, want [3]", skipped)
	}
	if cs := getConfState(); fmt.Sprint(cs.Voters, cs.Learners) != "[1] [2]" {
		t.Errorf("voters %v and learners %v at the second start, want [1] and [2]", cs.Voters, cs.Learners)
	}
}

// A change proposed while an earlier one is not committed is turned into an
// empty entry by raft, and its caller is told.
func TestSecondConfChangeWhilePending(t *testing.T) {
	isolateProposals(t)
	ps := mustOpen(t, t.TempDir())
	defer ps.Close()
	useStorage(t, ps)

	raftNode = raft.StartNode(testRaftConfig(ps, 0), []raft.Peer{{ID: 1}})
	defer raftNode.Stop()
	runNode(t, ps, func() bool {
		st := raftNode.Status()
		return st.RaftState == raft.StateLeader && st.Applied == st.Commit && st.Commit > 1
	})

	propose := func(typ raftpb.ConfChangeType, id uint64) chan error {
		result := make(chan error, 1)
		go func() {
			result <- proposeConfChangeAndWait(raftNode, raftpb.ConfChange{Type: typ, NodeID: id})
		}()
		return result
	}
	ended := func(c chan error, err *error) func() bool {
		return func() bool {
			select {
			case *err = <-c:
				return true
			default:
				return false
			}
		}
	}

	// Member 2 never answers, so once it is a voter nothing is committed.
	var err error
	runNode(t, ps, ended(propose(raftpb.ConfChangeAddNode, 2), &err))
	if err != nil {
		t.Fatalf("adding member 2: %v", err)
	}
	runNode(t, ps, func() bool { return raftNode.Status().Applied >= lastConfIndex.Load() })
	if err := raftNode.ProposeConfChange(raftCtx,
		raftpb.ConfChange{Type: raftpb.ConfChangeRemoveNode, NodeID: 2}); err != nil {
		t.Fatal(err)
	}

	runNode(t, ps, ended(propose(raftpb.ConfChangeRemoveNode, 1), &err))
	if !errors.Is(err, errConfChangePending) {
		t.Fatalf("a second removal ended with %v", err)
	}
	if proposeErrorCode(err) != proposeChangePending {
		t.Errorf("it is reported as %d", proposeErrorCode(err))
	}
	if n := atomic.LoadInt32(&applyWaiterRefs); n != 0 {
		t.Errorf("%d waiters are left", n)
	}
}

func TestConfChangeIgnored(t *testing.T) {
	ps := mustOpen(t, t.TempDir())
	defer ps.Close()
	if err := ps.Append(testEntries(1, 3, 1)); err != nil {
		t.Fatal(err)
	}
	empty := func(index, term uint64) raftpb.Entry { return raftpb.Entry{Index: index, Term: term} }
	change := confEntry(t, 4, 1, raftpb.ConfChangeRemoveNode, 2)

	for _, c := range []struct {
		name    string
		entries []raftpb.Entry
		want    bool
	}{
		{"nothing", nil, false},
		{"a write", testEntries(4, 4, 1), false},
		{"a new term", []raftpb.Entry{empty(4, 2)}, false},
		{"a change", []raftpb.Entry{change}, false},
		{"an ignored change", []raftpb.Entry{empty(4, 1)}, true},
		{"an ignored change after one", []raftpb.Entry{change, empty(5, 1)}, true},
		{"a new term after a change", []raftpb.Entry{change, empty(5, 2)}, false},
	} {
		if got := confChangeIgnored(ps, c.entries); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
