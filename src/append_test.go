package main

// Tests for the outcome of a proposed entry in pgraft_go.go.

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

// Only an entry that is certainly not in the log may be reported as failed.
func TestProposeErrorCode(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{errApplyTimeout, proposeTimedOut},
		{context.DeadlineExceeded, proposeTimedOut},
		{errPassedOver, proposeTimedOut},
		{errReplaced, proposeFailed},
		{errStopped, proposeStopped},
		{raft.ErrStopped, proposeStopped},
		{context.Canceled, proposeStopped},
		{raft.ErrProposalDropped, proposeFailed},
		{errors.New("anything else"), proposeFailed},
	}
	for _, c := range cases {
		wrapped := fmt.Errorf("proposal not accepted: %w", c.err)
		if got := int(proposeErrorCode(wrapped)); got != c.want {
			t.Errorf("%v: got %d, want %d", c.err, got, c.want)
		}
	}
}

func TestPollAppend(t *testing.T) {
	for _, c := range []struct {
		err  error
		want int
	}{
		{nil, 0},
		{errApplyTimeout, proposeTimedOut},
		{raft.ErrProposalDropped, proposeFailed},
	} {
		release := make(chan struct{})
		startAppend(func() error {
			<-release
			return c.err
		})
		if got := int(pollAppend(10 * time.Millisecond)); got != proposePending {
			t.Errorf("%v: got %d while waiting, want %d", c.err, got, proposePending)
		}
		close(release)
		if got := int(pollAppend(10 * time.Second)); got != c.want {
			t.Errorf("%v: got %d, want %d", c.err, got, c.want)
		}
	}
}

// An entry that was given up on must not be taken for the next one.
func TestPollAppendIgnoresEarlierResult(t *testing.T) {
	release := make(chan struct{})
	startAppend(func() error {
		<-release
		return errApplyTimeout
	})
	startAppend(func() error { return nil })
	close(release)
	if got := int(pollAppend(10 * time.Second)); got != 0 {
		t.Errorf("got %d, want 0", got)
	}
}

// proposeStub gives up on every proposal like raft does when its context ends.
type proposeStub struct {
	raft.Node
}

func (proposeStub) Propose(ctx context.Context, data []byte) error {
	<-ctx.Done()
	return ctx.Err()
}

func (proposeStub) ProposeConfChange(ctx context.Context, cc raftpb.ConfChangeI) error {
	<-ctx.Done()
	return ctx.Err()
}

// raft may have taken the proposal just before the shutdown.
func TestProposalAtShutdownIsUnknown(t *testing.T) {
	savedCtx, savedCancel, savedStop := raftCtx, raftCancel, stopChan
	defer func() { raftCtx, raftCancel, stopChan = savedCtx, savedCancel, savedStop }()
	raftCtx, raftCancel = context.WithCancel(context.Background())
	stopChan = make(chan struct{})
	raftCancel()

	err := proposeAndWait(proposeStub{}, []byte("entry"))
	if got := int(proposeErrorCode(err)); got != proposeStopped {
		t.Errorf("got %d (%v), want %d", got, err, proposeStopped)
	}
}

// Raft keeps a proposal waiting when the leader is lost.  An announcement must
// not make the worker wait with it, nor take the result of a write.
func TestAnnounceDoesNotWait(t *testing.T) {
	savedCtx, savedCancel, savedStop := raftCtx, raftCancel, stopChan
	defer func() { raftCtx, raftCancel, stopChan = savedCtx, savedCancel, savedStop }()
	raftCtx, raftCancel = context.WithCancel(context.Background())
	stopChan = make(chan struct{})

	begin := time.Now()
	startAnnounce(proposeStub{}, []byte("announcement"))
	startAppend(func() error { return nil })
	if got := int(pollAnnounce()); got != proposePending {
		t.Errorf("got %d while raft holds the proposal, want %d", got, proposePending)
	}
	if took := time.Since(begin); took > time.Second {
		t.Errorf("the worker waited %v", took)
	}
	if got := int(pollAppend(10 * time.Second)); got != 0 {
		t.Errorf("the write got %d, want 0", got)
	}

	raftCancel()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got := int(pollAnnounce()); got != proposePending {
			if got != proposeStopped {
				t.Errorf("got %d after the shutdown, want %d", got, proposeStopped)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Error("no result after the shutdown")
}

// The wait for an entry ends as soon as another one has taken its place, and
// only then.
func TestWaitEndsWhenEntryIsReplaced(t *testing.T) {
	const term, index = 3, 10
	open := errors.New("still waiting")

	for _, c := range []struct {
		name string
		end  func()
		want error
	}{
		{"earlier entry", func() { failReplaced(term, index-1) }, open},
		{"earlier entry of an earlier term", func() { failReplaced(term-1, index-1) }, open},
		{"the entry itself", func() { failReplaced(term, index) }, open},
		{"another entry at its index", func() { failReplaced(term-1, index) }, errReplaced},
		{"later term before its index", func() { failReplaced(term+1, index-5) }, errReplaced},
		{"later term at its index", func() { failReplaced(term+1, index) }, errReplaced},
		{"earlier snapshot", func() { snapshotReplaced(term, index-1) }, open},
		{"earlier snapshot of a later term", func() { snapshotReplaced(term+1, index-1) }, errReplaced},
		{"snapshot that covers it", func() { snapshotReplaced(term+1, index+5) }, errPassedOver},
	} {
		t.Run(c.name, func(t *testing.T) {
			ch := addWaiter(dataWaiters, "entry")
			unsent := addWaiter(dataWaiters, "not in the log")
			defer dropWaiter(dataWaiters, "entry", ch)
			defer dropWaiter(dataWaiters, "not in the log", unsent)
			noteAppended([]raftpb.Entry{{Term: term, Index: index, Data: []byte("entry")}})

			c.end()
			got := open
			select {
			case got = <-ch:
			default:
			}
			if got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
			select {
			case err := <-unsent:
				t.Errorf("the wait for an entry not in the log ended with %v", err)
			default:
			}
		})
	}
	if n := atomic.LoadInt32(&applyWaiterRefs); n != 0 || len(waiterEntries) != 0 {
		t.Errorf("%d waiters and %d positions left", n, len(waiterEntries))
	}
}

// Of two entries with the same payload, the one that was replaced fails and
// the other one succeeds.
func TestWaitForRepeatedPayload(t *testing.T) {
	first := addWaiter(dataWaiters, "same")
	second := addWaiter(dataWaiters, "same")
	noteAppended([]raftpb.Entry{{Term: 1, Index: 5, Data: []byte("same")}})
	noteAppended([]raftpb.Entry{{Term: 2, Index: 5, Data: []byte("same")}})

	failReplaced(2, 5)
	notifyWaiter(dataWaiters, "same", nil)
	if err := <-first; err != errReplaced {
		t.Errorf("first: got %v, want %v", err, errReplaced)
	}
	if err := <-second; err != nil {
		t.Errorf("second: got %v", err)
	}
}
