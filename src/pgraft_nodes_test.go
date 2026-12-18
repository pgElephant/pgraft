//go:build pgraft_test

// Run from src/: go test pgraft_go.go pgraft_test_callbacks.go pgraft_nodes_test.go
package main

import (
	"bytes"
	"fmt"
	"log"
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/tracker"
)

type nodeListStatusStub struct {
	raft.Node
	status raft.Status
}

func (n nodeListStatusStub) Status() raft.Status { return n.status }

func testFollowerStatus() raft.Status {
	return raft.Status{BasicStatus: raft.BasicStatus{
		ID: 2, SoftState: raft.SoftState{Lead: 1, RaftState: raft.StateFollower},
	}}
}

func TestNodeListJSON(t *testing.T) {
	oldNode, oldMembers := raftNode, initialClusterMembers
	t.Cleanup(func() { raftNode, initialClusterMembers = oldNode, oldMembers })

	initialClusterMembers = nil
	if got := testNodeListJSON(); got != "[]" {
		t.Fatalf("empty membership: got %s", got)
	}
	initialClusterMembers = []clusterMember{{"a<&\n", "x:2380"}, {"b", "y:2380"}, {"c", "z:2380"}}
	leader := raft.Status{
		BasicStatus: raft.BasicStatus{ID: 1, SoftState: raft.SoftState{Lead: 1, RaftState: raft.StateLeader}},
		Progress:    map[uint64]tracker.Progress{1: {}, 2: {}},
	}
	const rows = `[{"active":%s,"address":"x:2380","id":1,"name":"a\u003c\u0026\n"},` +
		`{"active":%s,"address":"y:2380","id":2,"name":"b"},` +
		`{"active":%s,"address":"z:2380","id":3,"name":"c"}]`
	for _, tc := range []struct {
		name    string
		node    raft.Node
		a, b, c string
	}{
		{"not started", nil, "null", "null", "null"},
		{"leader", nodeListStatusStub{status: leader}, "true", "false", "false"},
		{"follower", nodeListStatusStub{status: testFollowerStatus()}, "false", "true", "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raftNode = tc.node
			if got, want := testNodeListJSON(), fmt.Sprintf(rows, tc.a, tc.b, tc.c); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}

func BenchmarkNodeListPoll(b *testing.B) {
	// Exercise the normal Go logger, without including the cost of disk I/O.
	var logs bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logs)
	b.Cleanup(func() { log.SetOutput(oldWriter) })
	oldNode, oldMembers := raftNode, initialClusterMembers
	b.Cleanup(func() { raftNode, initialClusterMembers = oldNode, oldMembers })
	raftNode = nodeListStatusStub{status: testFollowerStatus()}

	for _, n := range []int{3, 10} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			initialClusterMembers = nil
			for i := 1; i <= n; i++ {
				initialClusterMembers = append(initialClusterMembers, clusterMember{
					name: fmt.Sprintf("node-%d", i), addr: fmt.Sprintf("node-%d.example:2380", i),
				})
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				pgraft_go_free_string(pgraft_go_get_nodes())
				logs.Reset()
			}
		})
	}
}
