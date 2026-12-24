package main

// Tests for the raft write-ahead log in pgraft_go.go.  Run with
// "go test" in this directory; the extension's build compiles only
// pgraft_go.go and does not need this file.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.etcd.io/raft/v3"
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

// walOffsets returns where each record of a log starts.
func walOffsets(t *testing.T, data []byte) []int {
	t.Helper()
	var offsets []int
	for off := 0; off < len(data); {
		offsets = append(offsets, off)
		off += walHeaderSize + int(binary.BigEndian.Uint32(data[off:]))
	}
	return offsets
}

func walWithEntries(t *testing.T, n uint64) []byte {
	t.Helper()
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	if err := ps.SaveReady(raftpb.Snapshot{}, testEntries(1, n, 1), raftpb.HardState{Term: 1, Commit: n}); err != nil {
		t.Fatal(err)
	}
	ps.Close()
	data, err := os.ReadFile(ps.walPath())
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A length that is damaged so that the record seems to run to the end of the
// file, or past it, must not pass for a torn record: what follows would be
// lost.
func TestWALDamagedLengthIsAnError(t *testing.T) {
	good := walWithEntries(t, 5)
	offsets := walOffsets(t, good)

	for i, off := range offsets[:len(offsets)-1] {
		rest := len(good) - off - walHeaderSize
		for _, length := range []int{rest, rest + 1, walMaxRecordSize, 1<<32 - 1} {
			data := bytes.Clone(good)
			binary.BigEndian.PutUint32(data[off:], uint32(length))

			dir := t.TempDir()
			path := filepath.Join(dir, "node_1.wal")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			_, err := NewPersistentStorage(1, dir)
			if err == nil {
				t.Errorf("record %d with length %d: opened", i, length)
			} else if want := fmt.Sprintf("a valid record follows at offset %d", offsets[i+1]); !strings.Contains(err.Error(), want) {
				t.Errorf("record %d with length %d: error %q does not say %q", i, length, err, want)
			}
			if after, _ := os.ReadFile(path); !bytes.Equal(after, data) {
				t.Errorf("record %d with length %d: the file was changed", i, length)
			}
		}
	}
}

// What a crash can leave behind the last complete record is cut off.
func TestWALTornTails(t *testing.T) {
	good := walWithEntries(t, 5)
	offsets := walOffsets(t, good)
	last := good[offsets[len(offsets)-1]:]

	garbage := make([]byte, 300)
	for i := range garbage {
		garbage[i] = byte(i*7 + 129) // the first four bytes are a huge length
	}
	header := func(length uint32) []byte {
		return binary.BigEndian.AppendUint32(nil, length)
	}
	tails := map[string][]byte{
		"part of the length":   {0, 0},
		"length only":          header(50),
		"garbage":              garbage,
		"length and garbage":   append(header(5000), garbage...),
		"zeros":                make([]byte, 4096),
		"length, then zeros":   append(header(5000), make([]byte, 1000)...),
		"full length, no data": append(header(100), make([]byte, 104)...),
	}
	for n := 1; n < len(last); n++ {
		tails[fmt.Sprintf("%d bytes of a record", n)] = last[:n]
	}
	for name, tail := range tails {
		records, valid, err := readWAL(append(bytes.Clone(good), tail...))
		if err != nil || valid != int64(len(good)) || len(records) != len(offsets) {
			t.Errorf("%s: %d records in %d bytes, error %v; want %d in %d",
				name, len(records), valid, err, len(offsets), len(good))
		}
	}
}

// Looking for a record must not take time that grows with the square of the
// size, whatever the data looks like.
func TestFindWALRecordIsBounded(t *testing.T) {
	const size = 4 << 20
	data := make([]byte, size)
	for off := 0; off+walHeaderSize < size; off += 16 {
		binary.BigEndian.PutUint32(data[off:], size/2)
		data[off+walHeaderSize] = walEntry
	}
	if off, err := findWALRecord(data, 0); err == nil {
		t.Errorf("found %d without an error", off)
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

func confEntry(t *testing.T, index, term uint64, typ raftpb.ConfChangeType, id uint64) raftpb.Entry {
	t.Helper()
	cc := raftpb.ConfChange{Type: typ, NodeID: id}
	data, err := cc.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return raftpb.Entry{Type: raftpb.EntryConfChange, Index: index, Term: term, Data: data}
}

// snapshotThenEntries stores a snapshot at index 5 with voters 1, 2 and 3,
// and the entries 6..12 after it, all committed.  The entries in changes
// replace the plain ones at their index.
func snapshotThenEntries(t *testing.T, ps *PersistentStorage, changes ...raftpb.Entry) {
	t.Helper()
	snap := raftpb.Snapshot{Data: []byte("state"), Metadata: raftpb.SnapshotMetadata{
		Index: 5, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}},
	}}
	ents := testEntries(6, 12, 1)
	for _, e := range changes {
		ents[e.Index-6] = e
	}
	if err := ps.SaveReady(snap, ents, raftpb.HardState{Term: 1, Commit: 12}); err != nil {
		t.Fatal(err)
	}
}

func TestResumeIndex(t *testing.T) {
	remove := func(index uint64) raftpb.Entry {
		return confEntry(t, index, 1, raftpb.ConfChangeRemoveNode, 3)
	}
	v2 := raftpb.Entry{Type: raftpb.EntryConfChangeV2, Index: 9, Term: 1}

	for _, c := range []struct {
		name    string
		changes []raftpb.Entry
		applied uint64
		want    uint64
	}{
		{"no change", nil, 12, 12},
		{"before the store's index", []raftpb.Entry{remove(8)}, 12, 7},
		{"the first of two", []raftpb.Entry{remove(8), remove(10)}, 12, 7},
		{"at the store's index", []raftpb.Entry{remove(8)}, 8, 7},
		{"after the store's index", []raftpb.Entry{remove(8)}, 7, 7},
		{"right after the snapshot", []raftpb.Entry{remove(6)}, 12, 5},
		{"version 2", []raftpb.Entry{v2}, 12, 8},
		{"store at the snapshot", []raftpb.Entry{remove(6)}, 5, 5},
		{"store before the snapshot", []raftpb.Entry{remove(6)}, 3, 3},
		{"empty store", []raftpb.Entry{remove(6)}, 0, 0},
	} {
		ps := mustOpen(t, t.TempDir())
		snapshotThenEntries(t, ps, c.changes...)
		got, err := resumeIndex(ps, 5, c.applied)
		if err != nil || got != c.want {
			t.Errorf("%s: got %d, %v, want %d", c.name, got, err, c.want)
		}
		ps.Close()
	}

	// Entries that are gone from the log may have changed the membership.
	ps := mustOpen(t, t.TempDir())
	defer ps.Close()
	snapshotThenEntries(t, ps)
	if got, err := resumeIndex(ps, 3, 12); err == nil {
		t.Errorf("resuming at %d although entries 4 and 5 are missing", got)
	}
}

// replayFrom restarts raft on ps with the store at applied, as the extension
// does, and returns the index of every entry raft delivers and the
// configuration it ends up with.
func replayFrom(t *testing.T, ps *PersistentStorage, applied uint64) ([]uint64, raftpb.ConfState) {
	t.Helper()
	snap, err := ps.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	resume, err := resumeIndex(ps, snap.Metadata.Index, applied)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := raft.NewRawNode(&raft.Config{
		ID: 1, ElectionTick: 10, HeartbeatTick: 1, Storage: ps, Applied: resume,
		MaxInflightMsgs: 256, MaxSizePerMsg: 1024 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}

	var delivered []uint64
	cs := snap.Metadata.ConfState
	for rn.HasReady() {
		rd := rn.Ready()
		for _, e := range rd.CommittedEntries {
			delivered = append(delivered, e.Index)
			if e.Type == raftpb.EntryConfChange {
				var cc raftpb.ConfChange
				if err := cc.Unmarshal(e.Data); err != nil {
					t.Fatal(err)
				}
				cs = *rn.ApplyConfChange(cc)
			}
		}
		rn.Advance(rd)
	}
	return delivered, cs
}

// A member removed and one added after the snapshot are known after a
// restart, although the store is past both changes.
func TestReplayRestoresMembership(t *testing.T) {
	dir := t.TempDir()
	ps := mustOpen(t, dir)
	snapshotThenEntries(t, ps,
		confEntry(t, 8, 1, raftpb.ConfChangeRemoveNode, 3),
		confEntry(t, 10, 1, raftpb.ConfChangeAddNode, 4))
	ps.Close()

	ps = mustOpen(t, dir)
	defer ps.Close()
	delivered, cs := replayFrom(t, ps, 12)
	if fmt.Sprint(delivered) != "[8 9 10 11 12]" {
		t.Errorf("raft delivered %v, want 8 to 12", delivered)
	}
	if fmt.Sprint(cs.Voters) != "[1 2 4]" {
		t.Errorf("voters are %v, want [1 2 4]", cs.Voters)
	}
}

// No snapshot is taken while the store is ahead of the entries delivered.
func TestSnapshotDue(t *testing.T) {
	for _, c := range []struct {
		applied, last, threshold, replayEnd uint64
		want                                bool
	}{
		{150, 100, 100, 0, false},
		{200, 100, 100, 0, true},
		{200, 100, 100, 201, false},
		{201, 100, 100, 201, true},
		{200, 100, 0, 0, false},
	} {
		if got := snapshotDue(c.applied, c.last, c.threshold, c.replayEnd); got != c.want {
			t.Errorf("snapshotDue(%d, %d, %d, %d) = %v", c.applied, c.last, c.threshold,
				c.replayEnd, got)
		}
	}
}
