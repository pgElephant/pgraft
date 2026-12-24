package main

import (
	"fmt"
	"io"
	"net"
	"regexp"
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
	initialClusterMembers = []clusterMember{{name: "one<&\n", id: 1}, {name: "two", id: 2}}
	nodes = map[uint64]string{1: "one.example:2380", 2: "two.example:2380", 7: "seven.example:2380"}
	check(`[{"active":null,"address":"one.example:2380","id":1,"match":null,"name":"one\u003c\u0026\n","role":"voter"},` +
		`{"active":null,"address":"two.example:2380","id":2,"match":null,"name":"two","role":"voter"}]`)

	// Configuration membership takes precedence over the startup list.
	// New members have no name, and output stays sorted by ID.
	setConfState(raftpb.ConfState{Voters: []uint64{7, 2}})
	atomic.StoreInt32(&running, 1)
	raftNode = nodeListStatusStub{status: raft.Status{
		BasicStatus: raft.BasicStatus{ID: 7, SoftState: raft.SoftState{Lead: 7, RaftState: raft.StateLeader}},
		Progress:    map[uint64]tracker.Progress{2: {}, 7: {}},
	}}
	check(`[{"active":false,"address":"two.example:2380","id":2,"match":0,"name":"two","role":"voter"},` +
		`{"active":true,"address":"seven.example:2380","id":7,"match":0,"name":"","role":"voter"}]`)

	raftNode = nodeListStatusStub{status: raft.Status{BasicStatus: raft.BasicStatus{
		ID: 7, SoftState: raft.SoftState{Lead: 2, RaftState: raft.StateFollower},
	}}}
	check(`[{"active":false,"address":"two.example:2380","id":2,"match":null,"name":"two","role":"voter"},` +
		`{"active":true,"address":"seven.example:2380","id":7,"match":null,"name":"","role":"voter"}]`)

	raftNode = nodeListStatusStub{status: raft.Status{BasicStatus: raft.BasicStatus{
		ID: 7, SoftState: raft.SoftState{RaftState: raft.StateFollower},
	}}}
	check(`[{"active":null,"address":"two.example:2380","id":2,"match":null,"name":"two","role":"voter"},` +
		`{"active":true,"address":"seven.example:2380","id":7,"match":null,"name":"","role":"voter"}]`)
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
				initialClusterMembers[i].id = id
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
	connections = map[uint64]*ManagedConnection{3: {}, 6: {}}
	peerLastHeard = map[uint64]time.Time{3: time.Now(), 6: time.Now()}

	// The list is not in ID order: an address is found by member ID, not
	// by position.
	initialClusterMembers = []clusterMember{
		{name: "e", addr: "127.0.0.1:7005", id: 5},
		{name: "a", addr: "127.0.0.1:7001", id: 1},
		{name: "d", addr: "127.0.0.1:7004", id: 4},
		{name: "c", addr: "127.0.0.1:7003", id: 3},
		{name: "b", addr: "127.0.0.1:7002", id: 2},
	}
	nodes = map[uint64]string{
		1: "127.0.0.1:7001",
		2: "127.0.0.1:7002",
		3: "127.0.0.1:7003",
		6: "127.0.0.1:7006",
		7: "127.0.0.1:7007",
	}
	prev := raftpb.ConfState{Voters: []uint64{1, 2, 3}, Learners: []uint64{6, 7}}
	setConfState(prev)

	// The snapshot covers the removal of voter 3 and learner 6, the
	// promotion of learner 7, and the addition of voters 4 and 9 and of
	// learner 5; 9 is not in initial_cluster.
	cur := raftpb.ConfState{Voters: []uint64{1, 2, 4, 7, 9}, Learners: []uint64{5}}
	setConfState(cur)
	adoptSnapshotMembership(prev, cur)

	want := map[uint64]string{
		1: "127.0.0.1:7001",
		2: "127.0.0.1:7002",
		4: "127.0.0.1:7004",
		5: "127.0.0.1:7005",
		7: "127.0.0.1:7007",
	}
	if fmt.Sprint(nodes) != fmt.Sprint(want) {
		t.Fatalf("addresses are %v, want %v", nodes, want)
	}
	if len(connections) != 0 {
		t.Fatalf("connections to removed members were kept: %v", connections)
	}
	if len(peerLastHeard) != 0 {
		t.Fatalf("activity records of removed members were kept: %v", peerLastHeard)
	}

	saved, err := loadMembers()
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(saved) != fmt.Sprint(want) {
		t.Fatalf("saved members are %v, want %v", saved, want)
	}

	got := readNodeListFixture()
	for id, role := range map[int]string{
		1: roleVoter, 2: roleVoter, 4: roleVoter, 5: roleLearner, 7: roleVoter, 9: roleVoter,
	} {
		member := regexp.MustCompile(fmt.Sprintf(`"id":%d,[^}]*"role":"%s"`, id, role))
		if !member.MatchString(got) {
			t.Errorf("member list %s lacks member %d as a %s", got, id, role)
		}
	}
	for _, id := range []string{`"id":3,`, `"id":6,`} {
		if strings.Contains(got, id) {
			t.Errorf("member list %s still has a removed member (%s)", got, id)
		}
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
