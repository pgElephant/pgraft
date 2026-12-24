package main

// The connections of the lessor (lease.go): what the background worker tells
// it about the store, what backends ask it through shared memory, and raft.

/*
#cgo CFLAGS: -I../include
#include "pgraft_lease_go.h"

// See pgraft_lease.h.
extern unsigned long long pgraft_lease_requested_from_go(void);
extern int pgraft_lease_take_from_go(pgraft_lease_request *req);
extern void pgraft_lease_answer_from_go(int slot, int status, long long value);
*/
import "C"

import (
	"context"
	"errors"
	"time"
	"unsafe"

	"go.etcd.io/raft/v3"
)

// leaseClockStart is where the clock of the leases starts.  time.Since uses
// the monotonic reading that time.Now includes.
var leaseClockStart = time.Now()

var leases = newLessor(
	func() time.Duration { return time.Since(leaseClockStart) },
	func(ctx context.Context) error {
		_, err := linearizableRead(ctx)
		return err
	},
	leadingTerm)

// leadingTerm returns the term in which this node is the leader now, or 0.
func leadingTerm() uint64 {
	node, ok := liveNode()
	if !ok {
		return 0
	}
	if st := node.Status(); st.RaftState == raft.StateLeader {
		return st.Term
	}
	return 0
}

// proposeLeaseExpiry proposes the entry that expires leases and waits until it
// has been committed.
func proposeLeaseExpiry(data []byte) error {
	node, ok := liveNode()
	if !ok {
		return errStopped
	}
	return proposeAndWait(node, data)
}

func goLeaseInfo(l *C.pgraft_go_lease) leaseInfo {
	return leaseInfo{id: int64(l.lease_id), ttl: int64(l.ttl), grantIndex: uint64(l.grant_index)}
}

//export pgraft_go_lease_changing
func pgraft_go_lease_changing() {
	leases.beginChange()
}

//export pgraft_go_lease_changed
func pgraft_go_lease_changed() {
	leases.endChange()
}

//export pgraft_go_lease_granted
func pgraft_go_lease_granted(l *C.pgraft_go_lease) {
	leases.granted(goLeaseInfo(l))
}

//export pgraft_go_lease_removed
func pgraft_go_lease_removed(id C.longlong, grantIndex C.ulonglong) {
	leases.removed(int64(id), uint64(grantIndex))
}

//export pgraft_go_lease_load
func pgraft_go_lease_load(list *C.pgraft_go_lease, n C.ulong) {
	all := make([]leaseInfo, 0, int(n))
	for i := range unsafe.Slice(list, int(n)) {
		all = append(all, goLeaseInfo(&unsafe.Slice(list, int(n))[i]))
	}
	leases.load(all)
}

// serveLeaseRequests answers the backends until ctx ends.  They cannot wake a
// goroutine, so it polls, like the read indexer.
func serveLeaseRequests(ctx context.Context) {
	var seen uint64
	var last time.Time
	timer := time.NewTimer(readPollIdle)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		// The count first: a request made after it is seen next time.
		if n := uint64(C.pgraft_lease_requested_from_go()); n != seen {
			seen = n
			last = time.Now()
			var req C.pgraft_lease_request
			for C.pgraft_lease_take_from_go(&req) != 0 {
				r := req
				runGoroutine(func() { serveLeaseRequest(ctx, r) })
			}
		}

		if time.Since(last) < readBusyAfter {
			timer.Reset(readPollBusy)
		} else {
			timer.Reset(readPollIdle)
		}
	}
}

func serveLeaseRequest(ctx context.Context, req C.pgraft_lease_request) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(req.timeout_ms)*time.Millisecond)
	defer cancel()

	var value int64
	var err error
	if req.op == C.PGRAFT_LEASE_KEEPALIVE {
		value, err = leases.keepAlive(ctx, int64(req.lease_id))
	} else {
		value, err = leases.remaining(int64(req.lease_id))
	}

	status := C.int(C.PGRAFT_LEASE_OK)
	switch {
	case errors.Is(err, errLeaseNotLeader):
		status = C.PGRAFT_LEASE_NOT_LEADER
	case err != nil:
		debugLog("lease %d: %v", int64(req.lease_id), err)
		status = C.PGRAFT_LEASE_UNCONFIRMED
	}
	C.pgraft_lease_answer_from_go(req.slot, status, C.longlong(value))
}
