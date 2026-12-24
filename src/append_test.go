package main

// Tests for the outcome of a proposed entry in pgraft_go.go.

import (
	"context"
	"errors"
	"fmt"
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
