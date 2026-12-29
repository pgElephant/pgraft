package main

// Tests for starting a new cluster from a snapshot file (restore.go).

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

func setOrigin(t *testing.T, origin string) {
	t.Helper()
	old := nodeOrigin
	nodeOrigin = origin
	t.Cleanup(func() { nodeOrigin = old })
}

func TestStartFromSnapshot(t *testing.T) {
	setOrigin(t, "")
	dir := t.TempDir()
	image := bytes.Repeat([]byte("store"), 1000)
	r := restoreRequest{path: "/backup/a", digest: "d1", index: 500, image: image}
	members := []clusterMember{{name: "b", id: 9}, {name: "a", id: 2}, {name: "c", id: 5}}

	if ok, err := checkRestore(dir, r, false, false, 0); !ok || err != nil {
		t.Fatalf("an empty directory is refused: %v, %v", ok, err)
	}
	ps := mustOpen(t, dir)
	if err := startOrigin(ps, members, r, true, false); err != nil {
		t.Fatal(err)
	}
	if nodeOrigin != originRestored+"d1" {
		t.Errorf("the origin is %q", nodeOrigin)
	}
	ps.Close()

	// What the next start finds.
	nodeOrigin = ""
	ps = mustOpen(t, dir)
	hs, conf, err := ps.InitialState()
	if err != nil {
		t.Fatal(err)
	}
	if hs.Term != 1 || hs.Commit != 500 || hs.Vote != 0 {
		t.Errorf("the hard state is %v", hs)
	}
	if want := []uint64{2, 5, 9}; !reflect.DeepEqual(conf.Voters, want) || len(conf.Learners) > 0 {
		t.Errorf("the configuration is %v, not the voters %v", conf, want)
	}
	snap, err := ps.Snapshot()
	if err != nil || snap.Metadata.Index != 500 || snap.Metadata.Term != 1 || !bytes.Equal(snap.Data, image) {
		t.Errorf("the snapshot is at %d, term %d (%v)", snap.Metadata.Index, snap.Metadata.Term, err)
	}
	if err := startOrigin(ps, members, restoreRequest{}, false, false); err != nil || nodeOrigin != originRestored+"d1" {
		t.Errorf("after a restart the origin is %q (%v)", nodeOrigin, err)
	}
	// raft accepts it.
	node, err := startRaftNode(&raft.Config{ID: 2, ElectionTick: 10, HeartbeatTick: 1, Storage: ps,
		Applied: 500, MaxInflightMsgs: 256, MaxSizePerMsg: 1 << 20}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	node.Stop()

	// The setting is still on, and the file is gone.
	r.failed = "could not open file"
	if ok, err := checkRestore(dir, r, false, false, 500); ok || err != nil {
		t.Errorf("a restart with the setting still on: %v, %v", ok, err)
	}
	r = restoreRequest{path: "/backup/b", digest: "d2"}
	if _, err := checkRestore(dir, r, false, false, 500); err == nil || !strings.Contains(err.Error(), "already has raft state") {
		t.Errorf("another file on a node with state: %v", err)
	}
	if err := seedSnapshot(ps, conf, 600, image); err == nil {
		t.Error("the state of a node was replaced")
	}
	ps.Close()
}

func TestCheckRestoreRefuses(t *testing.T) {
	r := restoreRequest{path: "/backup/a"}
	dir := t.TempDir()
	// An early failure leaves an empty log, which does not count.
	if err := os.WriteFile(filepath.Join(dir, "node_1.wal"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := checkRestore(dir, r, false, false, 0); !ok || err != nil {
		t.Errorf("an empty log is refused: %v, %v", ok, err)
	}
	bad := r
	bad.failed = "checksum mismatch"
	for _, c := range []struct {
		r              restoreRequest
		joining, force bool
		storeIndex     uint64
		want           string
	}{
		{r, true, false, 0, "'existing'"},
		{r, false, true, 0, "force_new_cluster"},
		{r, false, false, 7, "key/value store"},
		{bad, false, false, 0, "checksum mismatch"},
	} {
		if ok, err := checkRestore(dir, c.r, c.joining, c.force, c.storeIndex); ok || err == nil ||
			!strings.Contains(err.Error(), c.want) {
			t.Errorf("want an error with %q, got %v, %v", c.want, ok, err)
		}
	}
	// State of any kind, also from another member.
	if err := os.WriteFile(filepath.Join(dir, "node_3_state.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := checkRestore(dir, r, false, false, 0); err == nil || !strings.Contains(err.Error(), "node_3_state.json") {
		t.Errorf("old raft state: %v", err)
	}
}

func TestOriginGate(t *testing.T) {
	setOrigin(t, "")
	describe := func(origin string) raftpb.Message {
		data, err := json.Marshal(memberInfo{Origin: origin})
		if err != nil {
			t.Fatal(err)
		}
		return raftpb.Message{Type: peerClientMessage, Context: append([]byte{peerMember}, data...)}
	}
	vote := raftpb.Message{Type: raftpb.MsgVote}
	a, b := originRestored+"a", originRestored+"b"

	for _, c := range []struct {
		self, peer    string
		before, after bool
	}{
		{"", "", true, true},
		{"", originJoined, true, true},
		{originJoined, "", true, true},
		{originJoined, a, true, true},
		{"", a, true, false},
		{a, a, false, true},
		{a, originJoined, false, true},
		{a, b, false, false},
		{a, "", false, false},
	} {
		nodeOrigin = c.self
		g := &originGate{judged: make(map[uint64]originVerdict)}
		conn, other := net.Pipe()
		defer conn.Close()
		defer other.Close()
		if got := g.receive(2, conn, vote); got != c.before {
			t.Errorf("%q hears %q before it has said anything: %v", c.self, c.peer, got)
		}
		g.receive(2, conn, describe(c.peer))
		if got := g.receive(2, conn, vote); got != c.after {
			t.Errorf("%q hears %q: %v", c.self, c.peer, got)
		}
		// A new connection starts over.
		if got := g.admits(2, other); got != c.before {
			t.Errorf("%q hears %q on a new connection: %v", c.self, c.peer, got)
		}
	}
}
