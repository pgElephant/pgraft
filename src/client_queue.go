package main

// The queue between the client server and the background worker.
//
// The goroutines that serve HTTP requests run on threads PostgreSQL does not
// know, so they cannot touch the key/value store: that takes LWLocks, palloc
// and elog.  They put a request in this queue instead and wait.  The worker
// takes requests out on its own thread, does the work and hands the answer
// back, both through the functions in client_export.go that it calls.  C is
// never called from here, and this file and the other client_*.go files
// except client_export.go do not import "C"; a test checks that.
//
// The worker sleeps in WaitLatchOrSocket.  SetLatch is not an option to wake
// it: it is written for the threads and signal handlers of PostgreSQL itself.
// So the worker also waits for a pipe to become readable, which gets a byte
// when a request or an entry that one waits for arrives.  The worker empties
// the pipe first, then applies the entries it has and then takes requests, so
// that whatever arrives meanwhile wakes it again.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"syscall"
)

// errServerStopped answers whatever is waiting when the server stops.
var errServerStopped = &apiError{code: codeUnavailable, message: "etcdserver: server stopped"}

// workerError is an outcome other than PGRAFT_CLIENT_OK.
type workerError struct {
	status  int
	message string
}

func (e *workerError) Error() string {
	return fmt.Sprintf("the background worker could not serve the request (status %d): %s",
		e.status, e.message)
}

type workerRequest struct {
	id      uint64
	kind    int
	payload []byte
	after   uint64
	done    chan workerReply // has room for the one reply
}

type workerReply struct {
	data []byte
	err  error
}

// workerQueue holds the requests the worker has not taken (waiting) and those
// it is working on (taken).
type workerQueue struct {
	mu        sync.Mutex
	waiting   []*workerRequest
	taken     map[uint64]*workerRequest
	lastID    uint64
	lastEntry uint64 // last raft entry handed to the apply queue
	closed    bool

	pipe      *wakePipe // nil until the server starts
	signalled bool      // the pipe holds a byte
}

func newWorkerQueue() *workerQueue {
	return &workerQueue{taken: make(map[uint64]*workerRequest)}
}

// clientQueue is the queue the worker serves.
var clientQueue = newWorkerQueue()

// do hands a request to the worker and waits for the answer.
//
// The worker takes the request only once the store reflects the raft log up
// to index "after"; 0 means at once.  For a linearizable read pass the index
// from readIndexes.readIndex(), and to see the outcome of a write what
// lastQueuedEntry() returns after proposeAndWait().  The worker is woken when
// the entry arrives, and is not held up meanwhile.
//
// When ctx ends first the request is withdrawn, or, if the worker already has
// it, its answer is dropped.
func (q *workerQueue) do(ctx context.Context, kind int, payload []byte, after uint64) ([]byte, error) {
	req := &workerRequest{kind: kind, payload: payload, after: after, done: make(chan workerReply, 1)}

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil, errServerStopped
	}
	q.lastID++
	req.id = q.lastID
	q.waiting = append(q.waiting, req)
	q.wakeLocked()
	q.mu.Unlock()

	select {
	case reply := <-req.done:
		return reply.data, reply.err
	case <-ctx.Done():
		q.withdraw(req)
		return nil, contextError(ctx)
	}
}

func (q *workerQueue) withdraw(req *workerRequest) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.taken, req.id)
	for i, w := range q.waiting {
		if w == req {
			q.waiting = append(q.waiting[:i], q.waiting[i+1:]...)
			return
		}
	}
}

// next returns the oldest request that can be served by a store that reflects
// the raft log up to "applied", or nil.
func (q *workerQueue) next(applied uint64) *workerRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, req := range q.waiting {
		if req.after <= applied {
			q.waiting = append(q.waiting[:i], q.waiting[i+1:]...)
			q.taken[req.id] = req
			return req
		}
	}
	return nil
}

// awake empties the pipe: the worker is about to look at everything there is.
func (q *workerQueue) awake() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.signalled {
		q.pipe.clear()
		q.signalled = false
	}
}

// complete delivers the worker's answer.  The request may have been given up
// meanwhile, and is then not found.
func (q *workerQueue) complete(id uint64, data []byte, err error) {
	q.mu.Lock()
	req := q.taken[id]
	delete(q.taken, id)
	q.mu.Unlock()
	if req != nil {
		req.done <- workerReply{data: data, err: err}
	}
}

// entryQueued notes that raft entry index was handed to the C apply queue,
// and wakes the worker if a request may be waiting for it to be applied.
func (q *workerQueue) entryQueued(index uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if index > q.lastEntry {
		q.lastEntry = index
	}
	if len(q.waiting) > 0 {
		q.wakeLocked()
	}
}

// wake wakes the worker, which applies the entries it has been given and then
// looks for requests.
func (q *workerQueue) wake() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.wakeLocked()
}

// lastQueuedEntry returns the last raft entry handed to the apply queue.
func (q *workerQueue) lastQueuedEntry() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.lastEntry
}

// attach gives the queue the pipe that wakes the worker.
func (q *workerQueue) attach(p *wakePipe) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pipe = p
}

// close answers everything outstanding, and every later request, with
// errServerStopped.
func (q *workerQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	for _, req := range q.waiting {
		req.done <- workerReply{err: errServerStopped}
	}
	for _, req := range q.taken {
		req.done <- workerReply{err: errServerStopped}
	}
	q.waiting = nil
	q.taken = make(map[uint64]*workerRequest)
}

func (q *workerQueue) wakeLocked() {
	if q.pipe != nil && !q.signalled {
		q.pipe.signal()
		q.signalled = true
	}
}

// contextError says why a context ended, as an answer for the client.
func contextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errRequestTimeout
	}
	return errServerStopped
}

// wakePipe is a pipe whose read end the worker waits on.  Both ends are
// non-blocking, and it never holds more than one byte.  It stays open for the
// life of the process, because the worker may be waiting on it.
type wakePipe struct {
	r, w int
}

func newWakePipe() (*wakePipe, error) {
	var fds [2]int
	syscall.ForkLock.RLock()
	err := syscall.Pipe(fds[:])
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, fmt.Errorf("cannot create a pipe: %w", err)
	}
	for _, fd := range fds {
		if err := syscall.SetNonblock(fd, true); err != nil {
			syscall.Close(fds[0])
			syscall.Close(fds[1])
			return nil, fmt.Errorf("cannot make a pipe non-blocking: %w", err)
		}
	}
	return &wakePipe{r: fds[0], w: fds[1]}, nil
}

func (p *wakePipe) signal() {
	for {
		if _, err := syscall.Write(p.w, []byte{1}); err != syscall.EINTR {
			return
		}
	}
}

func (p *wakePipe) clear() {
	var buf [8]byte
	for {
		if _, err := syscall.Read(p.r, buf[:]); err != syscall.EINTR {
			return
		}
	}
}
