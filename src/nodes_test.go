package main

import (
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
	"go.etcd.io/raft/v3/tracker"
)

type nodeListStatusStub struct {
	raft.Node
	status raft.Status
}

func (n nodeListStatusStub) Status() raft.Status { return n.status }

func isolateNodeListFixture(t testing.TB) {
	oldNode, oldRunning := raftNode, atomic.LoadInt32(&running)
	oldInitial, oldNodes, oldConfig := initialClusterMembers, nodes, getConfState()
	oldPeerLastHeard := peerLastHeard
	t.Cleanup(func() {
		raftNode = oldNode
		atomic.StoreInt32(&running, oldRunning)
		initialClusterMembers, nodes = oldInitial, oldNodes
		peerLastHeard = oldPeerLastHeard
		setConfState(oldConfig)
	})
	raftNode = nil
	atomic.StoreInt32(&running, 0)
	initialClusterMembers, nodes = nil, nil
	peerLastHeard = nil
	setConfState(raftpb.ConfState{})
}

func readNodeListFixture() string {
	p := pgraft_go_get_nodes()
	defer pgraft_go_free_string(p)
	// The bridge returns a NUL-terminated C string owned by the caller.
	data := unsafe.Pointer(p)
	n := 0
	for *(*byte)(unsafe.Add(data, n)) != 0 {
		n++
	}
	return string(unsafe.Slice((*byte)(data), n))
}

func TestNodeListJSON(t *testing.T) {
	isolateNodeListFixture(t)
	check := func(want string) {
		t.Helper()
		if got := readNodeListFixture(); got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}

	check("[]")
	initialClusterMembers = []clusterMember{{name: "one<&\n"}, {name: "two"}}
	nodes = map[uint64]string{1: "one.example:2380", 2: "two.example:2380", 7: "seven.example:2380"}
	check(`[{"active":null,"address":"one.example:2380","id":1,"name":"one\u003c\u0026\n"},` +
		`{"active":null,"address":"two.example:2380","id":2,"name":"two"}]`)

	// Configuration membership takes precedence over the startup list.
	// New members have no name, and output stays sorted by ID.
	setConfState(raftpb.ConfState{Voters: []uint64{7, 2}})
	atomic.StoreInt32(&running, 1)
	raftNode = nodeListStatusStub{status: raft.Status{
		BasicStatus: raft.BasicStatus{ID: 7, SoftState: raft.SoftState{Lead: 7, RaftState: raft.StateLeader}},
		Progress:    map[uint64]tracker.Progress{2: {}, 7: {}},
	}}
	check(`[{"active":false,"address":"two.example:2380","id":2,"name":"two"},` +
		`{"active":true,"address":"seven.example:2380","id":7,"name":""}]`)

	raftNode = nodeListStatusStub{status: raft.Status{BasicStatus: raft.BasicStatus{
		ID: 7, SoftState: raft.SoftState{Lead: 2, RaftState: raft.StateFollower},
	}}}
	check(`[{"active":false,"address":"two.example:2380","id":2,"name":"two"},` +
		`{"active":true,"address":"seven.example:2380","id":7,"name":""}]`)

	raftNode = nodeListStatusStub{status: raft.Status{BasicStatus: raft.BasicStatus{
		ID: 7, SoftState: raft.SoftState{RaftState: raft.StateFollower},
	}}}
	check(`[{"active":null,"address":"two.example:2380","id":2,"name":"two"},` +
		`{"active":true,"address":"seven.example:2380","id":7,"name":""}]`)
}

func BenchmarkNodeListPoll(b *testing.B) {
	isolateNodeListFixture(b)
	atomic.StoreInt32(&running, 1)
	raftNode = nodeListStatusStub{status: raft.Status{BasicStatus: raft.BasicStatus{
		ID: 2, SoftState: raft.SoftState{Lead: 1, RaftState: raft.StateFollower},
	}}}
	for _, n := range []int{3, 10} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			initialClusterMembers = make([]clusterMember, n)
			nodes = make(map[uint64]string, n)
			voters := make([]uint64, n)
			for i := 0; i < n; i++ {
				id := uint64(i + 1)
				initialClusterMembers[i].name = fmt.Sprintf("node-%d", id)
				nodes[id] = fmt.Sprintf("node-%d.example:2380", id)
				voters[i] = id
			}
			setConfState(raftpb.ConfState{Voters: voters})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				pgraft_go_free_string(pgraft_go_get_nodes())
			}
		})
	}
}

// A snapshot's membership replaces the one the node had: members it drops
// lose their address and connection record, members it adds get the address
// initial_cluster gives them, and the saved member list follows.
func TestAdoptSnapshotMembership(t *testing.T) {
	isolateNodeListFixture(t)
	oldStorage, oldConfig, oldConns := raftStorage, raftConfig, connections
	t.Cleanup(func() {
		raftStorage, raftConfig, connections = oldStorage, oldConfig, oldConns
	})

	ps, err := NewPersistentStorage(1, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	raftStorage = ps
	raftConfig = &raft.Config{ID: 1}
	connections = map[uint64]*ManagedConnection{3: {}}
	peerLastHeard = map[uint64]time.Time{3: time.Now()}

	initialClusterMembers = []clusterMember{
		{name: "a", addr: "127.0.0.1:7001"},
		{name: "b", addr: "127.0.0.1:7002"},
		{name: "c", addr: "127.0.0.1:7003"},
		{name: "d", addr: "127.0.0.1:7004"},
	}
	nodes = map[uint64]string{
		1: "127.0.0.1:7001",
		2: "127.0.0.1:7002",
		3: "127.0.0.1:7003",
	}
	prev := raftpb.ConfState{Voters: []uint64{1, 2, 3}}
	setConfState(prev)

	// The snapshot covers the removal of member 3 and the addition of
	// members 4 and 9; only 4 is in initial_cluster.
	cur := raftpb.ConfState{Voters: []uint64{1, 2, 4, 9}}
	setConfState(cur)
	adoptSnapshotMembership(prev, cur)

	want := map[uint64]string{
		1: "127.0.0.1:7001",
		2: "127.0.0.1:7002",
		4: "127.0.0.1:7004",
	}
	if fmt.Sprint(nodes) != fmt.Sprint(want) {
		t.Fatalf("addresses are %v, want %v", nodes, want)
	}
	if _, ok := connections[3]; ok {
		t.Fatal("the connection to the removed member was kept")
	}
	if _, ok := peerLastHeard[3]; ok {
		t.Fatal("the activity record of the removed member was kept")
	}

	saved, err := loadMembers()
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(saved) != fmt.Sprint(want) {
		t.Fatalf("saved members are %v, want %v", saved, want)
	}

	got := readNodeListFixture()
	for _, id := range []string{`"id":1`, `"id":2`, `"id":4`, `"id":9`} {
		if !strings.Contains(got, id) {
			t.Fatalf("member list %s lacks %s", got, id)
		}
	}
	if strings.Contains(got, `"id":3`) {
		t.Fatalf("member list %s still has the removed member", got)
	}
}

func TestPassedOn(t *testing.T) {
	for _, c := range []struct {
		msg  raftpb.Message
		want bool
	}{
		{raftpb.Message{Type: raftpb.MsgProp, From: 1, To: 2}, false},
		{raftpb.Message{Type: raftpb.MsgProp, From: 3, To: 2}, true},
		{raftpb.Message{Type: raftpb.MsgApp, From: 1, To: 2}, false},
	} {
		if got := passedOn(c.msg, 1); got != c.want {
			t.Errorf("passedOn(%s from %d) = %v, want %v", c.msg.Type, c.msg.From, got, c.want)
		}
	}
}

func TestJoinHostPort(t *testing.T) {
	for _, c := range []struct{ host, want string }{
		{"10.0.0.1", "10.0.0.1:7001"},
		{"node1.example", "node1.example:7001"},
		{"::1", "[::1]:7001"},
		{"[::1]", "[::1]:7001"},
		{"fe80::1%eth0", "[fe80::1%eth0]:7001"},
	} {
		got := joinHostPort(c.host, 7001)
		if got != c.want {
			t.Errorf("joinHostPort(%q) = %q, want %q", c.host, got, c.want)
		}
		if _, _, err := net.SplitHostPort(got); err != nil {
			t.Errorf("joinHostPort(%q): %v", c.host, err)
		}
	}
}

// Every message sent to a peer is counted, and heartbeats are counted apart.
// One that cannot be sent is not.
func TestSentMessagesAreCounted(t *testing.T) {
	isolateNodeListFixture(t)
	oldConfig, oldConns := raftConfig, connections
	t.Cleanup(func() { raftConfig, connections = oldConfig, oldConns })

	ours, theirs := net.Pipe()
	defer ours.Close()
	defer theirs.Close()
	go io.Copy(io.Discard, theirs)

	raftConfig = &raft.Config{ID: 1}
	nodes = map[uint64]string{2: "127.0.0.1:7002"}
	connections = map[uint64]*ManagedConnection{2: {Conn: ours}}

	messages, heartbeats := atomic.LoadInt64(&messagesProcessed), atomic.LoadInt64(&heartbeatsSent)
	for _, c := range []struct {
		to   uint64
		kind raftpb.MessageType
		sent bool
	}{
		{2, raftpb.MsgHeartbeat, true},
		{2, raftpb.MsgApp, true},
		{3, raftpb.MsgHeartbeat, false},
	} {
		if err := sendMessage(raftpb.Message{Type: c.kind, From: 1, To: c.to}); (err == nil) != c.sent {
			t.Fatalf("sending %s to node %d: %v", c.kind, c.to, err)
		}
	}
	if n := atomic.LoadInt64(&messagesProcessed) - messages; n != 2 {
		t.Errorf("%d messages counted, want 2", n)
	}
	if n := atomic.LoadInt64(&heartbeatsSent) - heartbeats; n != 1 {
		t.Errorf("%d heartbeats counted, want 1", n)
	}
}

// A vote for itself in a new term is an election; one that was already
// known, or a vote for another node, is not.
func TestCountElection(t *testing.T) {
	oldTerm, oldCount := campaignTerm, atomic.LoadInt64(&electionsTriggered)
	t.Cleanup(func() {
		campaignTerm = oldTerm
		atomic.StoreInt64(&electionsTriggered, oldCount)
	})

	campaignTerm = 5
	atomic.StoreInt64(&electionsTriggered, 0)
	for _, c := range []struct {
		hs   raftpb.HardState
		want int64
	}{
		{raftpb.HardState{}, 0},
		{raftpb.HardState{Term: 5, Vote: 1, Commit: 9}, 0},
		{raftpb.HardState{Term: 6, Vote: 2}, 0},
		{raftpb.HardState{Term: 7, Vote: 1}, 1},
		{raftpb.HardState{Term: 7, Vote: 1, Commit: 10}, 1},
		{raftpb.HardState{Term: 8, Vote: 1}, 2},
	} {
		countElection(c.hs, 1)
		if n := atomic.LoadInt64(&electionsTriggered); n != c.want {
			t.Errorf("%d elections after %+v, want %d", n, c.hs, c.want)
		}
	}
}
