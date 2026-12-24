package main

// Tests for the raft write-ahead log in pgraft_go.go.  Run with
// "go test" in this directory; the extension's build compiles only
// pgraft_go.go and does not need this file.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.etcd.io/raft/v3/raftpb"
)

func testEntries(from, to, term uint64) []raftpb.Entry {
	var ents []raftpb.Entry
	for i := from; i <= to; i++ {
		ents = append(ents, raftpb.Entry{Index: i, Term: term, Data: []byte{byte(i)}})
	}
	return ents
}

func mustOpen(t *testing.T, dir string) *PersistentStorage {
	t.Helper()
	ps, err := NewPersistentStorage(1, dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return ps
}

func checkLog(t *testing.T, ps *PersistentStorage, first, last uint64) {
	t.Helper()
	f, _ := ps.FirstIndex()
	l, _ := ps.LastIndex()
	if f != first || l != last {
		t.Fatalf("log spans %d..%d, want %d..%d", f, l, first, last)
	}
}

func TestWALRoundTrip(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	hs := raftpb.HardState{Term: 3, Vote: 2, Commit: 5}
	if err := ps.SaveReady(raftpb.Snapshot{}, testEntries(1, 10, 3), hs); err != nil {
		t.Fatal(err)
	}
	// Overwrite a conflicting suffix, as raft does after a leader change.
	if err := ps.Append(testEntries(8, 9, 4)); err != nil {
		t.Fatal(err)
	}
	ps.Close()

	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 1, 9)
	if term, _ := ps.Term(9); term != 4 {
		t.Fatalf("term of entry 9 is %d, want 4", term)
	}
	got, _, _ := ps.InitialState()
	if got.Term != 3 || got.Vote != 2 || got.Commit != 5 {
		t.Fatalf("HardState %+v", got)
	}
}

func TestWALCheckpointKeepsTailAndSnapshot(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	cs := raftpb.ConfState{Voters: []uint64{1, 2, 3}}
	if err := ps.SaveReady(raftpb.Snapshot{}, testEntries(1, 20, 2), raftpb.HardState{Term: 2, Commit: 20}); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.CreateSnapshot(15, &cs, []byte("state")); err != nil {
		t.Fatal(err)
	}
	if err := ps.Compact(10); err != nil {
		t.Fatal(err)
	}
	if err := ps.Append(testEntries(21, 22, 2)); err != nil {
		t.Fatal(err)
	}
	ps.Close()

	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 11, 22)
	snap, _ := ps.Snapshot()
	if snap.Metadata.Index != 15 || string(snap.Data) != "state" {
		t.Fatalf("snapshot %d %q", snap.Metadata.Index, snap.Data)
	}
	_, gotCS, _ := ps.InitialState()
	if len(gotCS.Voters) != 3 {
		t.Fatalf("conf state %+v", gotCS)
	}
}

func TestWALLeaderSnapshot(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	if err := ps.Append(testEntries(1, 5, 1)); err != nil {
		t.Fatal(err)
	}
	snap := raftpb.Snapshot{Data: []byte("x"), Metadata: raftpb.SnapshotMetadata{
		Index: 50, Term: 4, ConfState: raftpb.ConfState{Voters: []uint64{1, 2}}}}
	if err := ps.SaveReady(snap, testEntries(51, 52, 4), raftpb.HardState{Term: 4, Commit: 52}); err != nil {
		t.Fatal(err)
	}
	ps.Close()

	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 51, 52)
	got, _ := ps.Snapshot()
	if got.Metadata.Index != 50 || string(got.Data) != "x" {
		t.Fatalf("snapshot %+v", got.Metadata)
	}
}

func TestWALTornTailIsTruncated(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	if err := ps.Append(testEntries(1, 3, 1)); err != nil {
		t.Fatal(err)
	}
	path := ps.walPath()
	ps.Close()

	good, _ := os.ReadFile(path)
	// A partial record, as left by a crash during an append.
	torn, _ := walEntryRecords(nil, testEntries(4, 4, 1))
	os.WriteFile(path, append(append([]byte(nil), good...), torn[:len(torn)-2]...), 0600)

	ps = mustOpen(t, dir)
	checkLog(t, ps, 1, 3)
	if err := ps.Append(testEntries(4, 4, 1)); err != nil {
		t.Fatal(err)
	}
	ps.Close()

	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 1, 4)
}

func TestWALCorruptFinalRecordIsTruncated(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	ps.Append(testEntries(1, 3, 1))
	path := ps.walPath()
	ps.Close()

	data, _ := os.ReadFile(path)
	data[len(data)-1] ^= 0xff
	os.WriteFile(path, data, 0600)

	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 1, 2)
}

func TestWALCorruptRecordIsAnError(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	ps.Append(testEntries(1, 3, 1))
	path := ps.walPath()
	ps.Close()

	data, _ := os.ReadFile(path)
	data[walHeaderSize+2] ^= 0xff // inside the first record
	os.WriteFile(path, data, 0600)

	if _, err := NewPersistentStorage(1, dir); err == nil {
		t.Fatal("a damaged record in the middle of the log was accepted")
	}
}

func TestWALMigratesJSONState(t *testing.T) {
	dir := t.TempDir()
	state := StorageState{
		HardState: raftpb.HardState{Term: 7, Vote: 1, Commit: 3},
		Entries:   testEntries(1, 3, 7),
	}
	data, _ := json.Marshal(state)
	legacy := filepath.Join(dir, "node_1_state.json")
	os.WriteFile(legacy, data, 0600)

	ps := mustOpen(t, dir)
	checkLog(t, ps, 1, 3)
	ps.Close()

	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("JSON state file was not retired")
	}
	ps = mustOpen(t, dir)
	defer ps.Close()
	hs, _, _ := ps.InitialState()
	if hs.Term != 7 || hs.Vote != 1 {
		t.Fatalf("HardState %+v after migration", hs)
	}
}

func TestCorruptJSONStateIsAnError(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "node_1_state.json"), []byte("{\"hard_state\":"), 0600)
	if _, err := NewPersistentStorage(1, dir); err == nil {
		t.Fatal("a corrupt JSON state file was accepted")
	}
}

func TestWALEntryBytesMatchMarshal(t *testing.T) {
	prefix, err := walHardStateRecord(nil, raftpb.HardState{Term: 25, Commit: 3})
	if err != nil {
		t.Fatal(err)
	}
	entries := []raftpb.Entry{
		{Index: 1, Term: 25},
		{Index: 130, Term: 25, Data: []byte{}},
		{Index: 16383, Term: 25, Type: raftpb.EntryConfChange, Data: bytes.Repeat([]byte("kv"), 256)},
	}
	want := append([]byte(nil), prefix...)
	for i := range entries {
		payload, err := entries[i].Marshal()
		if err != nil {
			t.Fatal(err)
		}
		want = appendWALRecord(want, walEntry, payload)
	}
	for _, spare := range []int{0, len(want)} {
		buf := make([]byte, len(prefix), len(prefix)+spare)
		copy(buf, prefix)
		got, err := walEntryRecords(buf, entries)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("entry encoding differs from Marshal (spare capacity %d)", spare)
		}
	}
}

var benchmarkWALBytes []byte

func BenchmarkWALEntryEncoding(b *testing.B) {
	for _, count := range []int{1, 64, 1024} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			entries := testEntries(1, uint64(count), 3)
			for i := range entries {
				entries[i].Data = bytes.Repeat([]byte("kv"), 128)
			}
			b.ReportAllocs()
			b.SetBytes(int64(count * 256))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var err error
				benchmarkWALBytes, err = walEntryRecords(nil, entries)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestIdentityRecordedAndChecked(t *testing.T) {
	dir := t.TempDir()

	// A directory that does not exist yet has nothing to check.
	if id, err := checkIdentity(filepath.Join(dir, "none"), "tok", 1, "a"); err != nil || id != nil {
		t.Fatalf("missing directory: %v, %v", id, err)
	}

	if id, err := checkIdentity(dir, "tok", 1, "a"); err != nil || id != nil {
		t.Fatalf("empty directory: %v, %v", id, err)
	}
	if err := recordIdentity(dir, "tok", 1, "a"); err != nil {
		t.Fatal(err)
	}
	if id, err := checkIdentity(dir, "tok", 1, "a"); err != nil || id == nil || id.MemberID != 1 {
		t.Fatalf("own identity: %v, %v", id, err)
	}

	for _, c := range []struct {
		token string
		id    uint64
		name  string
		want  string
	}{
		{"other", 1, "a", "different pgraft.initial_cluster_token"},
		{"tok", 2, "a", "now makes it member 2"},
		{"tok", 2, "b", "belongs to member 1"},
	} {
		_, err := checkIdentity(dir, c.token, c.id, c.name)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: got %v", c, err)
		}
	}
}

func TestIdentityRefusesAnotherMembersState(t *testing.T) {
	dir := t.TempDir()

	// Unstamped state of this member's own is accepted.
	mustOpen(t, dir).Close()
	if _, err := checkIdentity(dir, "tok", 1, "a"); err != nil {
		t.Fatalf("own unstamped state: %v", err)
	}

	// The same files seen by member 2, as after a copy or a reordered
	// initial_cluster, are refused.
	_, err := checkIdentity(dir, "tok", 2, "b")
	if err == nil || !strings.Contains(err.Error(), "holds raft state of member 1") {
		t.Fatalf("other member's state: %v", err)
	}
}

func TestStateFileOwner(t *testing.T) {
	for name, want := range map[string]uint64{
		"node_3.wal":                 3,
		"node_12_state.json":         12,
		"node_2_state.json.migrated": 2,
		"node_4_members.json":        4,
		"node_4_members.json.tmp":    0,
		"node_x.wal":                 0,
		"node_0.wal":                 0,
		"kv_store.dat":               0,
		"pgraft_identity.json":       0,
	} {
		got, ok := stateFileOwner(name)
		if got != want || ok != (want != 0) {
			t.Errorf("%s: got %d, %v", name, got, ok)
		}
	}
}

// An unset or relative data directory is refused: there is no fallback, and
// a relative path would land in the PostgreSQL data directory.
func TestDataDirPathMustBeAbsolute(t *testing.T) {
	for _, dir := range []string{"", "(null)", "default.etcd", "./raft", "../raft"} {
		if err := checkDataDirPath(dir); err == nil {
			t.Errorf("data directory %q was accepted", dir)
		}
	}
	if err := checkDataDirPath(t.TempDir()); err != nil {
		t.Errorf("an absolute data directory was refused: %v", err)
	}
}
