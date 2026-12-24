package main

// Tests for the snapshot a member is sent: one that does not list the member
// is held back, and a new one is taken for it.

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

// snapshotNodeStub records the snapshots reported as failed, and passes the
// reports on to rn, if there is one.
type snapshotNodeStub struct {
	raft.Node
	rn     *raft.RawNode
	failed []uint64
}

func (n *snapshotNodeStub) ReportUnreachable(uint64) {}

func (n *snapshotNodeStub) ReportSnapshot(id uint64, status raft.SnapshotStatus) {
	if status == raft.SnapshotFailure {
		n.failed = append(n.failed, id)
	}
	if n.rn != nil {
		n.rn.ReportSnapshot(id, status)
	}
}

// snapshotFixture gives a test a log with a snapshot at index 5 that lists
// the voters, and the entries 6 to 12, all applied.
func snapshotFixture(t *testing.T, voters ...uint64) (*PersistentStorage, *snapshotNodeStub) {
	t.Helper()
	oldNode, oldConfig, oldStorage := raftNode, raftConfig, raftStorage
	oldConf, oldApplied := getConfState(), atomic.LoadUint64(&appliedIndex)
	oldLast, oldReplay := snapshotLastIndex, replayEnd
	oldRequest, oldRequestConf, oldRequestTime := snapshotRequestIndex, snapshotRequestConf, snapshotRequestTime
	oldWanted := snapshotWanted

	ps := mustOpen(t, t.TempDir())
	t.Cleanup(func() {
		raftNode, raftConfig, raftStorage = oldNode, oldConfig, oldStorage
		setConfState(oldConf)
		atomic.StoreUint64(&appliedIndex, oldApplied)
		snapshotLastIndex, replayEnd = oldLast, oldReplay
		snapshotRequestIndex, snapshotRequestConf, snapshotRequestTime = oldRequest, oldRequestConf, oldRequestTime
		snapshotWanted = oldWanted
		ps.Close()
	})

	cs := raftpb.ConfState{Voters: voters}
	snap := raftpb.Snapshot{Data: []byte("old"), Metadata: raftpb.SnapshotMetadata{
		Index: 5, Term: 1, ConfState: cs,
	}}
	if err := ps.SaveReady(snap, testEntries(6, 12, 1), raftpb.HardState{Term: 1, Commit: 12}); err != nil {
		t.Fatal(err)
	}

	stub := &snapshotNodeStub{}
	raftNode, raftConfig, raftStorage = stub, &raft.Config{ID: 1}, ps
	setConfState(cs)
	atomic.StoreUint64(&appliedIndex, 12)
	snapshotLastIndex, replayEnd = 5, 0
	snapshotRequestIndex, snapshotRequestConf, snapshotRequestTime = 0, raftpb.ConfState{}, time.Time{}
	snapshotWanted = nil
	return ps, stub
}

func TestInConfState(t *testing.T) {
	// Member 3 is on its way from voter to learner.
	cs := raftpb.ConfState{
		Voters:         []uint64{1, 2},
		VotersOutgoing: []uint64{1, 2, 3},
		Learners:       []uint64{4},
		LearnersNext:   []uint64{3},
	}
	for id, want := range map[uint64]bool{1: true, 2: true, 3: true, 4: true, 5: false} {
		if got := inConfState(cs, id); got != want {
			t.Errorf("member %d: got %v, want %v", id, got, want)
		}
	}
}

func TestMemberSnapshotDue(t *testing.T) {
	snapshotFixture(t, 1, 2, 3)
	voter := raftpb.ConfState{Voters: []uint64{1, 2, 3, 4}}
	learner := raftpb.ConfState{Voters: []uint64{1, 2, 3}, Learners: []uint64{4}}
	joint := raftpb.ConfState{
		Voters: []uint64{1, 2, 4}, VotersOutgoing: []uint64{1, 2, 3}, AutoLeave: true,
	}
	both := raftpb.ConfState{Voters: []uint64{1, 2, 3, 4}, Learners: []uint64{5}}
	old := raftpb.ConfState{Voters: []uint64{1, 2, 3}}
	now := time.Now()

	for _, c := range []struct {
		name      string
		members   []uint64
		current   raftpb.ConfState
		applied   uint64
		replayEnd uint64
		request   uint64
		conf      raftpb.ConfState
		asked     time.Time
		want      bool
	}{
		{name: "nobody", current: voter, applied: 12},
		{name: "new voter", members: []uint64{4}, current: voter, applied: 12, want: true},
		{name: "new learner", members: []uint64{4}, current: learner, applied: 12, want: true},
		{name: "joint configuration", members: []uint64{4}, current: joint, applied: 12, want: true},
		{name: "listed already", members: []uint64{3}, current: voter, applied: 12},
		{name: "removed again", members: []uint64{4}, current: old, applied: 12},
		{name: "store ahead of the entries", members: []uint64{4}, current: voter, applied: 12, replayEnd: 13},
		{name: "nothing since the snapshot", members: []uint64{4}, current: voter, applied: 5},
		{name: "asked for", members: []uint64{4}, current: voter, applied: 12,
			request: 11, conf: voter, asked: now},
		{name: "asked for before it was added", members: []uint64{4}, current: voter, applied: 12,
			request: 11, conf: old, asked: now, want: true},
		{name: "asked for one of two", members: []uint64{4, 5}, current: both, applied: 12,
			request: 11, conf: voter, asked: now, want: true},
		{name: "not answered", members: []uint64{4}, current: voter, applied: 12,
			request: 12, conf: voter, asked: now.Add(-2 * snapshotRequestTimeout), want: true},
	} {
		setConfState(c.current)
		replayEnd = c.replayEnd
		snapshotRequestIndex, snapshotRequestConf, snapshotRequestTime = c.request, c.conf, c.asked
		if got := memberSnapshotDue(c.members, c.applied); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// A snapshot that lists its member is sent as before, here without success.
func TestSnapshotOfMemberIsSent(t *testing.T) {
	ps, stub := snapshotFixture(t, 1, 99)
	snap, err := ps.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	deliverMessage(raftpb.Message{Type: raftpb.MsgSnap, From: 1, To: 99, Snapshot: &snap})
	if fmt.Sprint(stub.failed) != "[99]" {
		t.Errorf("reported as failed: %v, want [99]", stub.failed)
	}
	if len(snapshotWanted) != 0 {
		t.Errorf("a new snapshot is wanted for %v", snapshotWanted)
	}
}

// A leader whose snapshot is older than the change that added a member brings
// the member up to date without any further write.
func TestNewMemberGetsNewSnapshot(t *testing.T) {
	for _, kind := range []raftpb.ConfChangeType{
		raftpb.ConfChangeAddNode, raftpb.ConfChangeAddLearnerNode,
	} {
		t.Run(kind.String(), func(t *testing.T) { newMemberGetsNewSnapshot(t, kind) })
	}
}

func newMemberGetsNewSnapshot(t *testing.T, kind raftpb.ConfChangeType) {
	ps, stub := snapshotFixture(t, 1)
	start := func(id, applied uint64, st raft.Storage) *raft.RawNode {
		rn, err := raft.NewRawNode(&raft.Config{
			ID: id, ElectionTick: 10, HeartbeatTick: 1, Storage: st, Applied: applied,
			MaxInflightMsgs: 256, MaxSizePerMsg: 1024 * 1024,
		})
		if err != nil {
			t.Fatal(err)
		}
		return rn
	}
	leader := start(1, 12, ps)
	joinerLog := raft.NewMemoryStorage()
	joiner := start(2, 0, joinerLog)
	stub.rn = leader

	var restored []string
	exchange := func() {
		for leader.HasReady() || joiner.HasReady() {
			if leader.HasReady() {
				rd := leader.Ready()
				if err := ps.SaveReady(rd.Snapshot, rd.Entries, rd.HardState); err != nil {
					t.Fatal(err)
				}
				for _, m := range rd.Messages {
					if m.Type == raftpb.MsgSnap && !inConfState(m.Snapshot.Metadata.ConfState, m.To) {
						deliverMessage(m)
						continue
					}
					joiner.Step(m)
					if m.Type == raftpb.MsgSnap {
						leader.ReportSnapshot(m.To, raft.SnapshotFinish)
					}
				}
				for _, e := range rd.CommittedEntries {
					if e.Type == raftpb.EntryConfChange {
						var cc raftpb.ConfChange
						if err := cc.Unmarshal(e.Data); err != nil {
							t.Fatal(err)
						}
						setConfState(*leader.ApplyConfChange(cc))
					}
					atomic.StoreUint64(&appliedIndex, e.Index)
				}
				leader.Advance(rd)
			}
			if joiner.HasReady() {
				rd := joiner.Ready()
				if !raft.IsEmptySnap(rd.Snapshot) {
					restored = append(restored, string(rd.Snapshot.Data))
					if err := joinerLog.ApplySnapshot(rd.Snapshot); err != nil {
						t.Fatal(err)
					}
				}
				if err := joinerLog.Append(rd.Entries); err != nil {
					t.Fatal(err)
				}
				if !raft.IsEmptyHardState(rd.HardState) {
					joinerLog.SetHardState(rd.HardState)
				}
				for _, m := range rd.Messages {
					leader.Step(m)
				}
				joiner.Advance(rd)
			}
		}
	}

	// A voter that has nothing yet is needed for a majority of two, but not
	// for its own addition.
	if err := leader.Campaign(); err != nil {
		t.Fatal(err)
	}
	exchange()
	if err := leader.ProposeConfChange(raftpb.ConfChange{Type: kind, NodeID: 2}); err != nil {
		t.Fatal(err)
	}
	exchange()

	applied := atomic.LoadUint64(&appliedIndex)
	if len(stub.failed) == 0 || len(snapshotWanted) == 0 || len(restored) != 0 {
		t.Fatalf("held back %v, wanted for %v, restored %q", stub.failed, snapshotWanted, restored)
	}
	if !memberSnapshotDue(snapshotWanted, applied) {
		t.Fatal("no new snapshot is due")
	}

	// What the worker's image turns into.
	cs := getConfState()
	if _, err := ps.CreateSnapshot(applied, &cs, []byte("new")); err != nil {
		t.Fatal(err)
	}
	snapshotLastIndex = applied
	snapshotWanted = nil

	// raft tries again by itself, at the next heartbeat.
	leader.Tick()
	exchange()
	if fmt.Sprint(restored) != "[new]" {
		t.Errorf("the new member restored %q, want the new snapshot", restored)
	}
	if len(snapshotWanted) != 0 {
		t.Errorf("another snapshot is wanted for %v", snapshotWanted)
	}
	if commit := joiner.BasicStatus().Commit; commit != applied {
		t.Errorf("the new member is at commit %d, want %d", commit, applied)
	}
}
