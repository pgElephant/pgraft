package main

// Tests for the raft write-ahead log in pgraft_go.go.  Run with
// "go test" in this directory; the extension's build compiles only
// pgraft_go.go and does not need this file.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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

// The longest snapshot record that is written can be read back, and a longer
// one never replaces or extends the log.
func TestWALRecordLimit(t *testing.T) {
	// PGRAFT_KV_IMAGE_BYTES_MAX, and room for the rest of the record.
	if largest := math.MaxInt32 - 32<<20 + 1<<20; walMaxRecordSize < largest {
		t.Errorf("a record has at most %d bytes, but a snapshot can need %d", walMaxRecordSize, largest)
	}

	saved := walMaxRecordSize
	defer func() { walMaxRecordSize = saved }()

	dir := t.TempDir()
	cs := raftpb.ConfState{Voters: []uint64{1, 2, 3}}
	hs := raftpb.HardState{Term: 2, Vote: 1, Commit: 20}
	image := bytes.Repeat([]byte("x"), 5000)
	ps := mustOpen(t, dir)
	if err := ps.SaveReady(raftpb.Snapshot{}, testEntries(1, 20, 2), hs); err != nil {
		t.Fatal(err)
	}

	// The limit is just that of the record for this image.
	walMaxRecordSize = 1 + 16 + (&raftpb.Snapshot{Data: image, Metadata: raftpb.SnapshotMetadata{
		Index: 15, Term: 1<<64 - 1, ConfState: cs}}).Size()
	if _, err := ps.CreateSnapshot(15, &cs, image); err != nil {
		t.Fatalf("a snapshot of the largest size: %v", err)
	}
	if err := ps.Compact(10); err != nil {
		t.Fatal(err)
	}
	ps.Close()
	ps = mustOpen(t, dir)
	checkLog(t, ps, 11, 20)

	before, err := os.ReadFile(ps.walPath())
	if err != nil {
		t.Fatal(err)
	}
	larger := append(slices.Clone(image), make([]byte, 100)...)
	if _, err := ps.CreateSnapshot(18, &cs, larger); err == nil {
		t.Error("a snapshot that is too large was taken")
	}
	if err := ps.ApplySnapshot(raftpb.Snapshot{Data: larger, Metadata: raftpb.SnapshotMetadata{
		Index: 30, Term: 2, ConfState: cs}}); err == nil {
		t.Error("a snapshot that is too large was stored")
	}
	if err := ps.Append([]raftpb.Entry{{Index: 21, Term: 2, Data: larger}}); err == nil {
		t.Error("an entry that is too large was stored")
	}
	if after, err := os.ReadFile(ps.walPath()); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the log has changed (%v)", err)
	}

	// The refusal leaves the storage usable.
	if err := ps.Append(testEntries(21, 21, 2)); err != nil {
		t.Fatal(err)
	}
	ps.Close()
	ps = mustOpen(t, dir)
	defer ps.Close()
	checkLog(t, ps, 11, 21)
	if snap, _ := ps.Snapshot(); snap.Metadata.Index != 15 || !bytes.Equal(snap.Data, image) {
		t.Errorf("snapshot at %d with %d bytes", snap.Metadata.Index, len(snap.Data))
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

// testMembers builds a member list as parsed from pgraft.initial_cluster:
// "name" or "name:id", each at its own address.
func testMembers(specs ...string) []clusterMember {
	var members []clusterMember
	for _, spec := range specs {
		m := clusterMember{name: spec}
		if i := strings.IndexByte(spec, ':'); i >= 0 {
			m.name = spec[:i]
			fmt.Sscan(spec[i+1:], &m.id)
		}
		m.addr = m.name + ".example:7001"
		members = append(members, m)
	}
	return members
}

// memberIDs maps the names of resolved members to their IDs.
func memberIDs(members []clusterMember) map[string]uint64 {
	ids := make(map[string]uint64)
	for _, m := range members {
		ids[m.name] = m.id
	}
	return ids
}

// startIdentity resolves the identity as startup does, and writes the
// record if there is one to write.
func startIdentity(t *testing.T, dir, token, name string, members []clusterMember) ([]clusterMember, uint64, error) {
	t.Helper()
	resolved, id, record, err := resolveIdentity(dir, token, name, members)
	if err != nil {
		return nil, 0, err
	}
	if record != nil {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := recordIdentity(dir, record); err != nil {
			t.Fatal(err)
		}
	}
	return resolved, id, nil
}

func TestDerivedMemberID(t *testing.T) {
	// pgraft.member_id() must return the same values; the regression tests
	// check these against it.
	for name, want := range map[string]uint64{
		"node1": 1755333169,
		"node2": 2080752519,
		"node3": 1319157203,
		"pg-1":  1545206174,
	} {
		if got := derivedMemberID(name); got != want {
			t.Errorf("%s: got %d, want %d", name, got, want)
		}
	}
	for i := 0; i < 1000; i++ {
		id := derivedMemberID(fmt.Sprintf("member-%d", i))
		if id < derivedIDBase || id > maxMemberID {
			t.Fatalf("member-%d: ID %d is out of range", i, id)
		}
	}
}

func TestIdentityDoesNotDependOnListOrder(t *testing.T) {
	orders := [][]string{
		{"a", "b", "c"},
		{"c", "a", "b"},
		{"b", "c", "a"},
	}
	want := map[string]uint64{
		"a": derivedMemberID("a"),
		"b": derivedMemberID("b"),
		"c": derivedMemberID("c"),
	}

	var first []raft.Peer
	for i, order := range orders {
		// Each node has its own data directory and its own order.
		name := order[0]
		dir := filepath.Join(t.TempDir(), "raft")
		resolved, id, err := startIdentity(t, dir, "tok", name, testMembers(order...))
		if err != nil {
			t.Fatalf("%v: %v", order, err)
		}
		if id != want[name] {
			t.Errorf("%v: %s is member %d, want %d", order, name, id, want[name])
		}
		if got := memberIDs(resolved); !reflect.DeepEqual(got, want) {
			t.Errorf("%v: got %v, want %v", order, got, want)
		}

		// Every node must bootstrap the same log.
		peers := bootstrapPeers(resolved)
		if i == 0 {
			first = peers
		} else if !reflect.DeepEqual(peers, first) {
			t.Errorf("%v: bootstrap peers %v differ from %v", order, peers, first)
		}

		// A restart with yet another order changes nothing.
		again, id2, record, err := resolveIdentity(dir, "tok", name, testMembers("c", "b", "a"))
		if err != nil || id2 != id || record != nil {
			t.Fatalf("%v: restart: id %d, record %v, %v", order, id2, record, err)
		}
		if got := memberIDs(again); !reflect.DeepEqual(got, want) {
			t.Errorf("%v: restart: got %v, want %v", order, got, want)
		}
	}
}

func TestIdentityExplicitIDs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "raft")
	resolved, id, err := startIdentity(t, dir, "tok", "b", testMembers("a:7", "b:9", "c"))
	if err != nil || id != 9 {
		t.Fatalf("id %d, %v", id, err)
	}
	want := map[string]uint64{"a": 7, "b": 9, "c": derivedMemberID("c")}
	if got := memberIDs(resolved); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	// The ID stays, in any order.
	if _, id, err := startIdentity(t, dir, "tok", "b", testMembers("c", "b:9", "a:7")); err != nil || id != 9 {
		t.Fatalf("reordered: id %d, %v", id, err)
	}

	for _, c := range []struct {
		members []string
		want    string
	}{
		{[]string{"a:7", "b:8", "c"}, "now gives it the member ID 8"},
		{[]string{"a:7", "b", "c"}, "write it as b:9"},
		{[]string{"a:9", "b:9", "c"}, "the same ID, 9"},
		{[]string{"a", "b:9", "a"}, `lists the member "a" twice`},
		{[]string{"a", "c"}, "is not in pgraft.initial_cluster"},
	} {
		_, _, err := startIdentity(t, dir, "tok", "b", testMembers(c.members...))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: got %v", c.members, err)
		}
	}
}

func TestIdentityRecordedAndChecked(t *testing.T) {
	dir := t.TempDir()
	members := testMembers("a", "b")
	a := derivedMemberID("a")

	// A directory that does not exist yet has nothing to check, and
	// resolving does not create it.
	missing := filepath.Join(dir, "none")
	if _, id, record, err := resolveIdentity(missing, "tok", "a", members); err != nil || id != a || record == nil {
		t.Fatalf("missing directory: %d, %v, %v", id, record, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing directory was created: %v", err)
	}

	if _, id, err := startIdentity(t, dir, "tok", "a", members); err != nil || id != a {
		t.Fatalf("empty directory: %d, %v", id, err)
	}
	recorded, _, err := readIdentity(dir)
	if err != nil || recorded == nil || recorded.MemberID != a || recorded.Scheme != schemeName ||
		recorded.Members != nil {
		t.Fatalf("record: %+v, %v", recorded, err)
	}

	for _, c := range []struct {
		token string
		name  string
		want  string
	}{
		{"other", "a", "different pgraft.initial_cluster_token"},
		{"tok", "b", fmt.Sprintf("belongs to member %d", a)},
	} {
		_, _, _, err := resolveIdentity(dir, c.token, c.name, members)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: got %v", c, err)
		}
	}

	if err := os.WriteFile(filepath.Join(dir, identityFile), []byte(`{"cluster":"x","member_id":1,"name":"a","scheme":"new"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := resolveIdentity(dir, "tok", "a", members); err == nil ||
		!strings.Contains(err.Error(), "does not know") {
		t.Errorf("unknown scheme: got %v", err)
	}
}

func TestIdentityRefusesAnotherMembersState(t *testing.T) {
	dir := t.TempDir()

	// State of member 1 with no record, as 2.0 leaves it.
	mustOpen(t, dir).Close()

	// Seen by the node in position 2, as after a copy, it is refused.
	_, _, _, err := resolveIdentity(dir, "tok", "b", testMembers("a", "b"))
	if err == nil || !strings.Contains(err.Error(), "holds raft state of member 1") {
		t.Fatalf("other member's state: %v", err)
	}

	// So is state of a second member next to the node's own.
	other, err := NewPersistentStorage(2, dir)
	if err != nil {
		t.Fatal(err)
	}
	other.Close()
	_, _, _, err = resolveIdentity(dir, "tok", "a", testMembers("a", "b"))
	if err == nil || !strings.Contains(err.Error(), "holds raft state of member 2") {
		t.Fatalf("two members' state: %v", err)
	}
}

// The upgrade path: a cluster created by 2.0 numbered its members by their
// position in the list, and must keep those IDs.
func TestIdentityKeepsPositionIDsOfAnOlderCluster(t *testing.T) {
	want := map[string]uint64{"a": 1, "b": 2, "c": 3}

	for _, withRecord := range []bool{false, true} {
		dir := t.TempDir()

		// Node "b" was member 2.  2.0 with the identity check left a record
		// with no scheme; before that there are only the state files.
		ps, err := NewPersistentStorage(2, dir)
		if err != nil {
			t.Fatal(err)
		}
		ps.Close()
		if withRecord {
			old := fmt.Sprintf(`{"cluster":%q,"member_id":2,"name":"b"}`, clusterFingerprint("tok"))
			if err := os.WriteFile(filepath.Join(dir, identityFile), []byte(old), 0600); err != nil {
				t.Fatal(err)
			}
		}

		// A reordered list on the first start is refused: the positions
		// are all there is to tell the other members' IDs by.
		_, _, _, err = resolveIdentity(dir, "tok", "b", testMembers("b", "a", "c"))
		if err == nil || !(strings.Contains(err.Error(), "position 1") ||
			strings.Contains(err.Error(), "holds raft state of member 2")) {
			t.Fatalf("record %v: reordered first start: %v", withRecord, err)
		}

		// With every ID spelled out the order is free even then.
		resolved, id, _, err := resolveIdentity(dir, "tok", "b", testMembers("b:2", "a:1", "c:3"))
		if err != nil || id != 2 || !reflect.DeepEqual(memberIDs(resolved), want) {
			t.Fatalf("record %v: explicit first start: %d, %v, %v", withRecord, id, memberIDs(resolved), err)
		}

		// The first start in the old order keeps the IDs and stores them.
		resolved, id, err = startIdentity(t, dir, "tok", "b", testMembers("a", "b", "c"))
		if err != nil || id != 2 || !reflect.DeepEqual(memberIDs(resolved), want) {
			t.Fatalf("record %v: first start: %d, %v, %v", withRecord, id, memberIDs(resolved), err)
		}
		recorded, _, err := readIdentity(dir)
		if err != nil || recorded.Scheme != schemePosition || !reflect.DeepEqual(recorded.Members, want) {
			t.Fatalf("record %v: stored %+v, %v", withRecord, recorded, err)
		}

		// From then on the order does not matter, and a member added to
		// the list later is numbered by its name.
		resolved, id, record, err := resolveIdentity(dir, "tok", "b", testMembers("d", "c", "b", "a"))
		if err != nil || id != 2 || record != nil {
			t.Fatalf("record %v: reordered restart: %d, %v, %v", withRecord, id, record, err)
		}
		got := memberIDs(resolved)
		if got["a"] != 1 || got["c"] != 3 || got["d"] != derivedMemberID("d") {
			t.Fatalf("record %v: reordered restart: %v", withRecord, got)
		}

		// An explicit ID that contradicts the state is refused by name.
		_, _, _, err = resolveIdentity(dir, "tok", "b", testMembers("a", "b:5", "c"))
		if err == nil || !strings.Contains(err.Error(), "write it as b:2") {
			t.Fatalf("record %v: contradicting ID: %v", withRecord, err)
		}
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
