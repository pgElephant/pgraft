package main

// The functions through which the background worker runs the client server
// and serves its requests.  Everything here is called by the worker, on its
// own thread.  This is the only client_*.go file that uses cgo.

/*
#cgo CFLAGS: -I../include
#include <stdlib.h>
#include "pgraft_client_go.h"
*/
import "C"

import (
	"sync"
	"time"
	"unsafe"
)

// Kinds of request, for the files that do not import "C".
const (
	workerReqHealth = C.PGRAFT_CLIENT_REQ_HEALTH
	workerReqRange  = C.PGRAFT_CLIENT_REQ_RANGE
	workerReqStatus = C.PGRAFT_CLIENT_REQ_STATUS
	workerReqCheck  = C.PGRAFT_CLIENT_REQ_CHECK
	workerReqEvents = C.PGRAFT_CLIENT_REQ_EVENTS
	workerReqLease  = C.PGRAFT_CLIENT_REQ_LEASE
	workerReqLeases = C.PGRAFT_CLIENT_REQ_LEASES
)

// Outcomes of a request, for the same files.
const (
	workerOK          = C.PGRAFT_CLIENT_OK
	workerCompacted   = C.PGRAFT_CLIENT_COMPACTED
	workerFuture      = C.PGRAFT_CLIENT_FUTURE
	workerNoSpace     = C.PGRAFT_CLIENT_NO_SPACE
	workerNoAnswer    = C.PGRAFT_CLIENT_NO_ANSWER
	workerNoLease     = C.PGRAFT_CLIENT_NO_LEASE
	workerLeaseExists = C.PGRAFT_CLIENT_LEASE_EXISTS
	workerDenied      = C.PGRAFT_CLIENT_DENIED
	workerLongKey     = C.PGRAFT_CLIENT_LONG_KEY
	workerTooLarge    = C.PGRAFT_CLIENT_TOO_LARGE
	workerAuth        = C.PGRAFT_CLIENT_AUTH // plus one of the reasons below
)

// Why a change of the users and roles, or a write under them, was refused.
const (
	authChanged      = C.PGRAFT_AUTH_CHANGED
	authUserExists   = C.PGRAFT_AUTH_USER_EXISTS
	authNoUser       = C.PGRAFT_AUTH_NO_USER
	authRoleExists   = C.PGRAFT_AUTH_ROLE_EXISTS
	authNoRole       = C.PGRAFT_AUTH_NO_ROLE
	authNotGranted   = C.PGRAFT_AUTH_NOT_GRANTED
	authNoPermission = C.PGRAFT_AUTH_NO_PERMISSION
	authNoRootUser   = C.PGRAFT_AUTH_NO_ROOT_USER
	authNoRootRole   = C.PGRAFT_AUTH_NO_ROOT_ROLE
	authInvalid      = C.PGRAFT_AUTH_INVALID
	authTooLarge     = C.PGRAFT_AUTH_TOO_LARGE
)

// Results of pgraft_go_client_start.
const (
	clientStarted       = 0
	clientNotConfigured = 1
	clientStartFailed   = -1
)

var (
	clientMutex       sync.Mutex
	clientConfigured  *clientConfig // set by pgraft_go_init_config
	runningClientPort *clientServer
)

// pgraft_go_client_start opens the client port, once raft runs.  It returns
// 0, 1 if no client port is configured, or -1 and the reason; the worker then
// tries again.  wakeFD is set to the descriptor that is readable while
// requests wait, also without a port: other members may forward writes to this
// node.
//
//export pgraft_go_client_start
func pgraft_go_client_start(wakeFD *C.int, reason *C.char, reasonSize C.ulong) (rc C.int) {
	fail := func(text string) C.int {
		if reasonSize > 0 {
			buf := unsafe.Slice((*byte)(unsafe.Pointer(reason)), int(reasonSize))
			buf[copy(buf[:len(buf)-1], text)] = 0
		}
		return clientStartFailed
	}
	defer func() {
		if r := recover(); r != nil {
			logError("panic in pgraft_go_client_start: %v", r)
			rc = fail("internal error")
		}
	}()

	clientMutex.Lock()
	defer clientMutex.Unlock()
	if clientQueue.pipe == nil {
		pipe, err := newWakePipe()
		if err != nil {
			return fail(err.Error())
		}
		clientQueue.attach(pipe)
	}
	*wakeFD = C.int(clientQueue.pipe.r)
	if clientConfigured == nil {
		return clientNotConfigured
	}
	if runningClientPort == nil {
		s := newClientServer(clientConfigured, clientQueue, currentLeader, clientMaxBody)
		if err := s.start(); err != nil {
			return fail(err.Error())
		}
		runningClientPort = s
		go s.hub.run(s)
		go s.catchUp()
	}
	return clientStarted
}

// pgraft_go_client_wake is called with 0 when the worker has been woken by the
// descriptor, before it applies entries and takes requests, and with 1 to be
// woken again at once because it has left some.
//
//export pgraft_go_client_wake
func pgraft_go_client_wake(again C.int) {
	if again != 0 {
		clientQueue.wake()
	} else {
		clientQueue.awake()
	}
}

// pgraft_go_client_next takes the next request the worker can serve, given
// the index up to which the store reflects the raft log.  Returns 1, or 0 if
// there is none.
//
//export pgraft_go_client_next
func pgraft_go_client_next(applied C.ulonglong, out *C.pgraft_client_request) C.int {
	req := clientQueue.next(uint64(applied))
	if req == nil {
		return 0
	}
	out.id = C.ulonglong(req.id)
	out.kind = C.int(req.kind)
	out.data = (*C.char)(cEntryCopy(req.payload))
	out.data_len = C.ulong(len(req.payload))
	return 1
}

// pgraft_go_client_complete delivers the answer to a request.  The data is
// copied.
//
//export pgraft_go_client_complete
func pgraft_go_client_complete(id C.ulonglong, status C.int, data *C.char, dataLen C.ulong) {
	answer := C.GoBytes(unsafe.Pointer(data), C.int(dataLen))
	if status != C.PGRAFT_CLIENT_OK {
		clientQueue.complete(uint64(id), nil, &workerError{status: int(status), message: string(answer)})
		return
	}
	clientQueue.complete(uint64(id), answer, nil)
}

// pgraft_go_client_awaits returns 1 if a client of this node waits for the
// outcome of the raft entry with this client ID.
//
//export pgraft_go_client_awaits
func pgraft_go_client_awaits(clientID *C.char) C.int {
	if clientWriter.awaits(C.GoString(clientID)) {
		return 1
	}
	return 0
}

// pgraft_go_client_outcome delivers what such an entry did, once it has been
// applied.  The data is copied.
//
//export pgraft_go_client_outcome
func pgraft_go_client_outcome(clientID *C.char, status C.int, data *C.char, dataLen C.ulong) {
	clientWriter.applied(C.GoString(clientID), int(status), C.GoBytes(unsafe.Pointer(data), C.int(dataLen)))
}

// pgraft_go_client_report takes the figures of the store that only the worker
// can read, for GET /metrics.
//
//export pgraft_go_client_report
func pgraft_go_client_report(r *C.pgraft_client_store_report) {
	lastStoreReport.Store(&storeReport{
		at:             time.Now(),
		sizeBytes:      int64(r.size_bytes),
		quotaBytes:     int64(r.quota_bytes),
		keys:           int64(r.keys),
		leases:         int64(r.leases),
		historyEvents:  int64(r.history_events),
		historyBytes:   int64(r.history_bytes),
		oldestRevision: int64(r.oldest_revision),
		entriesApplied: uint64(r.entries_applied),
		applyTimeUs:    uint64(r.apply_time_us),
	})
}

// pgraft_go_auth_load replaces the users and roles that clients are checked
// against with those the store has now.  The data is copied.
//
//export pgraft_go_auth_load
func pgraft_go_auth_load(data *C.char, dataLen C.ulong) {
	clientAuthStore.load(C.GoBytes(unsafe.Pointer(data), C.int(dataLen)))
}

// stopClientPort closes the client port for good.
func stopClientPort() {
	clientMutex.Lock()
	defer clientMutex.Unlock()
	clientConfigured = nil
	if runningClientPort != nil {
		runningClientPort.stop()
		runningClientPort = nil
	}
}

// currentLeader returns the ID of the raft leader, or 0.
func currentLeader() uint64 {
	node, ok := liveNode()
	if !ok {
		return 0
	}
	return node.Status().Lead
}

// clientMaxBody is the most a client may send in one message.  It has to
// admit an entry of pgraft.max_request_bytes in base64, and what surrounds it.
func clientMaxBody() int64 {
	return int64(maxProposalBytes())/3*4 + 512<<10
}
