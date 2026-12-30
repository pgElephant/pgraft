package main

// Tests for the goroutine that hands the messages of other members to raft.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

// startReceiver runs messageReceiver with a node that is one of three voters
// and knows no leader, and returns the node and the proposals it has taken.
func startReceiver(t *testing.T) (raft.Node, <-chan string) {
	t.Helper()
	st := raft.NewMemoryStorage()
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{
		Index: 5, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}}}}); err != nil {
		t.Fatal(err)
	}
	st.SetHardState(raftpb.HardState{Term: 1, Commit: 5})
	n := raft.RestartNode(&raft.Config{ID: 1, ElectionTick: 10, HeartbeatTick: 1, Storage: st,
		Applied: 5, MaxInflightMsgs: 256, MaxSizePerMsg: 1 << 20, PreVote: true, CheckQuorum: true})

	savedNode, savedCtx, savedCancel := raftNode, raftCtx, raftCancel
	savedStop, savedMessages, savedRunning := stopChan, messageChan, atomic.LoadInt32(&running)
	raftNode = &nodeHandle{n: n}
	raftCtx, raftCancel = context.WithCancel(context.Background())
	stopChan = make(chan struct{})
	messageChan = make(chan raftpb.Message, 4096)
	atomic.StoreInt32(&running, 1)

	passedOn := make(chan string, 1000)
	runGoroutine(func() {
		for {
			select {
			case <-raftCtx.Done():
				return
			case rd := <-n.Ready():
				st.Append(rd.Entries)
				if !raft.IsEmptyHardState(rd.HardState) {
					st.SetHardState(rd.HardState)
				}
				for _, m := range rd.Messages {
					if m.Type == raftpb.MsgProp {
						passedOn <- string(m.Entries[0].Data)
					}
				}
				n.Advance()
			}
		}
	})
	runGoroutine(messageReceiver)

	t.Cleanup(func() {
		raftCancel()
		close(stopChan)
		raftGoroutines.Wait()
		n.Stop()
		atomic.StoreInt32(&running, savedRunning)
		raftNode, raftCtx, raftCancel = savedNode, savedCtx, savedCancel
		stopChan, messageChan = savedStop, savedMessages
	})
	return n, passedOn
}

func proposalFrom(id uint64, data string) raftpb.Message {
	return raftpb.Message{Type: raftpb.MsgProp, From: id, To: 1,
		Entries: []raftpb.Entry{{Data: []byte(data)}}}
}

// raft holds on to a proposal while it knows no leader.  The heartbeats that
// arrive after it must still tell the node who leads.
func TestProposalDoesNotHoldUpMessages(t *testing.T) {
	n, taken := startReceiver(t)

	// More than can wait.
	for i := 0; i < 2*maxWaitingProposals; i++ {
		messageChan <- proposalFrom(2, "early")
	}
	deadline := time.Now().Add(10 * time.Second)
	for n.Status().Lead != 3 {
		if time.Now().After(deadline) {
			t.Fatalf("the node has not found the leader; %d messages are unread", len(messageChan))
		}
		messageChan <- raftpb.Message{Type: raftpb.MsgHeartbeat, From: 3, To: 1, Term: 2}
		time.Sleep(10 * time.Millisecond)
	}

	// With a leader a proposal gets through.
	for {
		if time.Now().After(deadline) {
			t.Fatal("no proposal reached raft")
		}
		messageChan <- proposalFrom(2, "late")
		select {
		case data := <-taken:
			if data == "late" {
				return
			}
		case <-time.After(10 * time.Millisecond):
		}
	}
}
