package main

import (
	"fmt"
	"sync/atomic"
	"testing"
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
