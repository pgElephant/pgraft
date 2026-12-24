package main

// Tests for the disaster recovery in pgraft_go.go, which turns a surviving
// node into a single-member cluster.

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

func confEntry(t *testing.T, index, term uint64, typ raftpb.ConfChangeType, id uint64) raftpb.Entry {
	t.Helper()
	cc := raftpb.ConfChange{Type: typ, NodeID: id}
	data, err := cc.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return raftpb.Entry{Type: raftpb.EntryConfChange, Index: index, Term: term, Data: data}
}

// threeMemberLog writes what a member of a three-node cluster holds: the
// three bootstrap changes, then entries 4..10, of which 4..8 are known to be
// committed.
func threeMemberLog(t *testing.T, ps *PersistentStorage) {
	t.Helper()
	var ents []raftpb.Entry
	for id := uint64(1); id <= 3; id++ {
		ents = append(ents, confEntry(t, id, 1, raftpb.ConfChangeAddNode, id))
	}
	ents = append(ents, testEntries(4, 10, 2)...)
	hs := raftpb.HardState{Term: 2, Vote: 2, Commit: 8}
	if err := ps.SaveReady(raftpb.Snapshot{}, ents, hs); err != nil {
		t.Fatal(err)
	}
}

func finalVoters(t *testing.T, ps *PersistentStorage) []uint64 {
	t.Helper()
	_, final, err := confStateOfLog(ps)
	if err != nil {
		t.Fatal(err)
	}
	return final.Voters
}

func TestForceSingleMember(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	threeMemberLog(t, ps)

	if got := finalVoters(t, ps); !reflect.DeepEqual(got, []uint64{1, 2, 3}) {
		t.Fatalf("voters before recovery are %v", got)
	}

	removed, hs, err := forceSingleMember(ps, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(removed, []uint64{2, 3}) {
		t.Fatalf("removed %v, want [2 3]", removed)
	}
	if hs.Commit != 12 || hs.Term != 2 || hs.Vote != 2 {
		t.Fatalf("HardState %+v", hs)
	}
	ps.Close()

	// The result must be what a restart finds on disk.
	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 1, 12)
	got, _, _ := ps.InitialState()
	if got.Commit != 12 || got.Term != 2 {
		t.Fatalf("HardState after reopening is %+v", got)
	}
	// Entries beyond the old commit index are kept: the lost leader may
	// have committed them.
	ents, err := ps.Entries(9, 11, 1<<20)
	if err != nil || len(ents) != 2 || ents[0].Data[0] != 9 || ents[1].Data[0] != 10 {
		t.Fatalf("entries 9 and 10 were not kept: %v %v", ents, err)
	}
	if got := finalVoters(t, ps); !reflect.DeepEqual(got, []uint64{1}) {
		t.Fatalf("voters after recovery are %v", got)
	}

	// A second run finds nothing left to do.
	removed, _, err = forceSingleMember(ps, 1)
	if err != nil || len(removed) != 0 {
		t.Fatalf("second run removed %v, error %v", removed, err)
	}
	checkLog(t, ps, 1, 12)
}

// The rewritten log must let raft elect the node with nobody else around.
func TestForceSingleMemberElectsItself(t *testing.T) {
	ps := mustOpen(t, t.TempDir())
	defer ps.Close()
	threeMemberLog(t, ps)
	if _, _, err := forceSingleMember(ps, 1); err != nil {
		t.Fatal(err)
	}

	rn, err := raft.NewRawNode(&raft.Config{
		ID:              1,
		ElectionTick:    10,
		HeartbeatTick:   1,
		Storage:         ps,
		MaxSizePerMsg:   1 << 20,
		MaxInflightMsgs: 256,
		PreVote:         true,
		CheckQuorum:     true,
	})
	if err != nil {
		t.Fatal(err)
	}

	applied := uint64(0)
	for i := 0; i < 500 && rn.Status().RaftState != raft.StateLeader; i++ {
		rn.Tick()
		for rn.HasReady() {
			rd := rn.Ready()
			if err := ps.SaveReady(rd.Snapshot, rd.Entries, rd.HardState); err != nil {
				t.Fatal(err)
			}
			for _, e := range rd.CommittedEntries {
				if e.Type == raftpb.EntryConfChange {
					var cc raftpb.ConfChange
					if err := cc.Unmarshal(e.Data); err != nil {
						t.Fatal(err)
					}
					rn.ApplyConfChange(cc)
				}
				applied = e.Index
			}
			rn.Advance(rd)
		}
	}

	st := rn.Status()
	if st.RaftState != raft.StateLeader {
		t.Fatalf("node is %s, not leader", st.RaftState)
	}
	if applied < 12 {
		t.Fatalf("applied only up to %d, want at least 12", applied)
	}
	voters := st.Config.Voters.IDs()
	if _, ok := voters[1]; !ok || len(voters) != 1 {
		t.Fatalf("voters are %v, want only 1", voters)
	}
}

func TestForceSingleMemberAfterSnapshot(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	threeMemberLog(t, ps)
	cs := raftpb.ConfState{Voters: []uint64{1, 2, 3}}
	if _, err := ps.CreateSnapshot(8, &cs, []byte("state")); err != nil {
		t.Fatal(err)
	}
	if err := ps.Compact(6); err != nil {
		t.Fatal(err)
	}

	removed, hs, err := forceSingleMember(ps, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(removed, []uint64{1, 2}) || hs.Commit != 12 {
		t.Fatalf("removed %v, commit %d", removed, hs.Commit)
	}
	ps.Close()

	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 7, 12)
	if got := finalVoters(t, ps); !reflect.DeepEqual(got, []uint64{3}) {
		t.Fatalf("voters after recovery are %v", got)
	}
}

func TestForceSingleMemberRefusals(t *testing.T) {
	// No raft state at all.
	ps := mustOpen(t, t.TempDir())
	if _, _, err := forceSingleMember(ps, 1); err == nil {
		t.Fatal("recovery from an empty log was accepted")
	}
	checkLog(t, ps, 1, 0)
	ps.Close()

	// A node that its own log does not list as a voter.
	ps = mustOpen(t, t.TempDir())
	defer ps.Close()
	threeMemberLog(t, ps)
	if err := ps.Append([]raftpb.Entry{confEntry(t, 11, 2, raftpb.ConfChangeRemoveNode, 1)}); err != nil {
		t.Fatal(err)
	}
	_, _, err := forceSingleMember(ps, 1)
	if err == nil || !strings.Contains(err.Error(), "not a voting member") {
		t.Fatalf("recovery from a removed member: %v", err)
	}
	checkLog(t, ps, 1, 11)
}

func TestRecoverClusterOnce(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	defer ps.Close()
	threeMemberLog(t, ps)
	record := filepath.Join(dir, recoveryFile)

	// Another member that still answers stops the recovery.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	others := map[string]string{l.Addr().String(): "member 2"}
	err = recoverCluster(ps, 1, true, others)
	if err == nil || !strings.Contains(err.Error(), "still answers") {
		t.Fatalf("recovery with a member alive: %v", err)
	}
	checkLog(t, ps, 1, 10)
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("a refused recovery left a record: %v", err)
	}

	// Without the setting nothing happens, whoever answers.
	if err := recoverCluster(ps, 1, false, others); err != nil {
		t.Fatal(err)
	}
	checkLog(t, ps, 1, 10)

	// With every other member gone it goes ahead.
	l.Close()
	if err := recoverCluster(ps, 1, true, others); err != nil {
		t.Fatal(err)
	}
	checkLog(t, ps, 1, 12)
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("no record of the recovery: %v", err)
	}

	// Members are added back; the setting, left on, must not remove them.
	if err := ps.Append([]raftpb.Entry{confEntry(t, 13, 2, raftpb.ConfChangeAddNode, 2)}); err != nil {
		t.Fatal(err)
	}
	if err := recoverCluster(ps, 1, true, others); err != nil {
		t.Fatal(err)
	}
	checkLog(t, ps, 1, 13)
	if got := finalVoters(t, ps); !reflect.DeepEqual(got, []uint64{1, 2}) {
		t.Fatalf("voters are %v, want [1 2]", got)
	}

	// Turning the setting off removes the record, so it can be used again.
	if err := recoverCluster(ps, 1, false, others); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("the record is still there: %v", err)
	}
	if err := recoverCluster(ps, 1, true, others); err != nil {
		t.Fatal(err)
	}
	checkLog(t, ps, 1, 14)
	if got := finalVoters(t, ps); !reflect.DeepEqual(got, []uint64{1}) {
		t.Fatalf("voters are %v, want [1]", got)
	}
}

func TestOtherMemberAddresses(t *testing.T) {
	nodesMutex.Lock()
	saved := nodes
	nodes = map[uint64]string{1: "10.0.0.1:7001", 2: "10.0.0.2:7001", 4: "10.0.0.4:7001"}
	nodesMutex.Unlock()
	defer func() {
		nodesMutex.Lock()
		nodes = saved
		nodesMutex.Unlock()
	}()

	members := []clusterMember{
		{name: "node1", addr: "10.0.0.1:7001", id: 1},
		{name: "node2", addr: "10.0.0.2:7001", id: 2},
		{name: "node3", addr: "10.0.0.3:7001", id: 3},
	}
	got := otherMemberAddresses(1, members)
	want := map[string]string{
		"10.0.0.2:7001": "member 2",
		"10.0.0.3:7001": `"node3"`,
		"10.0.0.4:7001": "member 4",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// The changes the recovery appends are applied on top of a change that the
// store is already past, not on the snapshot's configuration alone.  Here
// the survivor became a voter only after the snapshot: without that change,
// removing the others would leave raft with no voter.
func TestForceSingleMemberAfterLaterChange(t *testing.T) {
	ps := mustOpen(t, t.TempDir())
	defer ps.Close()
	snap := raftpb.Snapshot{Data: []byte("state"), Metadata: raftpb.SnapshotMetadata{
		Index: 5, Term: 1,
		ConfState: raftpb.ConfState{Voters: []uint64{2, 3}, Learners: []uint64{1}},
	}}
	ents := testEntries(6, 12, 1)
	ents[2] = confEntry(t, 8, 1, raftpb.ConfChangeAddNode, 1)
	if err := ps.SaveReady(snap, ents, raftpb.HardState{Term: 1, Commit: 12}); err != nil {
		t.Fatal(err)
	}

	removed, hs, err := forceSingleMember(ps, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(removed, []uint64{2, 3}) || hs.Commit != 14 {
		t.Fatalf("removed %v, commit %d", removed, hs.Commit)
	}

	delivered, cs := replayFrom(t, ps, 12)
	if !reflect.DeepEqual(delivered, []uint64{8, 9, 10, 11, 12, 13, 14}) {
		t.Errorf("raft delivered %v, want 8 to 14", delivered)
	}
	if !reflect.DeepEqual(cs.Voters, []uint64{1}) || len(cs.Learners) != 0 {
		t.Errorf("configuration is %v, want member 1 alone", cs)
	}
}

// A removal of the only voter that an earlier release let into the log is
// passed over when the log is rewritten too.
func TestForceSingleMemberPassesOverRemovalOfLastVoter(t *testing.T) {
	ps := mustOpen(t, t.TempDir())
	defer ps.Close()
	ents := []raftpb.Entry{
		confEntry(t, 1, 1, raftpb.ConfChangeAddNode, 1),
		confEntry(t, 2, 1, raftpb.ConfChangeAddLearnerNode, 2),
		confEntry(t, 3, 1, raftpb.ConfChangeRemoveNode, 1),
	}
	if err := ps.SaveReady(raftpb.Snapshot{}, ents, raftpb.HardState{Term: 1, Vote: 1, Commit: 3}); err != nil {
		t.Fatal(err)
	}
	removed, _, err := forceSingleMember(ps, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(removed, []uint64{2}) {
		t.Fatalf("removed %v, want [2]", removed)
	}
	if got := finalVoters(t, ps); !reflect.DeepEqual(got, []uint64{1}) {
		t.Fatalf("voters after recovery are %v", got)
	}
}
