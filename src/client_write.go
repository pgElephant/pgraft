package main

// Writes of the client port.
//
// A write is a raft entry that only the leader may propose, because the
// limits on what is stored are checked where an entry is proposed.  A member
// that is not the leader sends the entry to the leader (client_peer.go).
// Either way every node applies the entry and works out what it did, and the
// member that has the client's request waits for its own store to do so.
// What it answers is therefore exactly what the entry did, and the write can
// be read on that member as soon as the client has the answer.
//
// The leader may change while a write is under way, and raft does not say
// what becomes of a proposal.  A write must not be carried out twice, so it
// may be proposed again only if the first proposal is certain to have no
// effect.  That is what the term in an entry is for: it is the term of the
// leader the entry was meant for, and an entry that ends up in the log under
// another term is skipped, by every node alike.  Terms only grow along the
// log, so once an entry of a later term has been committed, an entry that has
// not been seen by then never will be, and it is safe to try again.
//
// If that does not become clear in time the outcome is not known, and the
// client is told so with the error etcd has for this, a timeout.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"go.etcd.io/raft/v3"
)

const (
	// clientEntryPrefix begins every raft entry made here, and no other.
	clientEntryPrefix = `{"client_id":"api-`

	// writeRetryDelay is how long to wait before trying again to find a
	// leader that takes the write.
	writeRetryDelay = 50 * time.Millisecond

	// forwardedTimeout bounds the work of the leader on a write that another
	// member has sent.
	forwardedTimeout = 5 * time.Second
)

var (
	errNoLeader      = &apiError{code: codeUnavailable, message: "etcdserver: no leader"}
	errEntryTooLarge = &apiError{code: codeInvalidArgument, message: "etcdserver: request is too large"}
	errNoSpace       = &apiError{code: codeResourceExhausted, message: "etcdserver: mvcc: database space exceeded"}
	errMembersLack   = &apiError{code: codeUnavailable, message: "pgraft: not every member is known to support this API"}
	errOutcomeLost   = &apiError{code: codeUnavailable,
		message: "etcdserver: request timed out, possibly due to previous leader failure"}

	// errNotProposed says that an entry has certainly not been proposed, or
	// will certainly not be carried out, and that another attempt may go
	// better.
	errNotProposed = errors.New("the entry was not proposed")
)

// clientEntry puts the identity of a write in front of the members of an
// entry, which are given as a JSON object that is not empty.
func clientEntry(id string, term uint64, members []byte) []byte {
	entry := make([]byte, 0, len(members)+len(id)+48)
	entry = append(entry, `{"client_id":"`...)
	entry = append(entry, id...)
	entry = append(entry, `","term":`...)
	entry = strconv.AppendUint(entry, term, 10)
	entry = append(entry, ',')
	return append(entry, members[1:]...)
}

// parseClientEntry returns the identity in an entry made by clientEntry, and
// false for any other entry.  Every node has to come to the same result for
// the same entry.
func parseClientEntry(data []byte) (id string, term uint64, ok bool) {
	if !bytes.HasPrefix(data, []byte(clientEntryPrefix)) {
		return "", 0, false
	}
	idBytes, rest, found := bytes.Cut(data[len(`{"client_id":"`):], []byte(`","term":`))
	if !found || bytes.IndexByte(idBytes, '"') >= 0 {
		return "", 0, false
	}
	number, _, found := bytes.Cut(rest, []byte(","))
	if !found {
		return "", 0, false
	}
	term, err := strconv.ParseUint(string(number), 10, 64)
	if err != nil {
		return "", 0, false
	}
	return string(idBytes), term, true
}

// clientWrite is one attempt at a write.
type clientWrite struct {
	term      uint64
	committed bool             // the entry is in the log and will be applied
	done      chan writeResult // has room for the one result
}

// writeResult is how an attempt ended.
type writeResult struct {
	data []byte
	err  error
}

type clientWrites struct {
	mu       sync.Mutex
	waiting  map[string]*clientWrite
	lastTerm uint64 // of the last entry committed
	seq      uint64
	nonce    string // sets the IDs apart from those of other processes

	// The raft side, replaced in tests.  status returns this node, the
	// leader or 0, and the term.  propose and forward return nil if the entry
	// may be carried out, and otherwise an error that says why it will not.
	status  func() (self, leader, term uint64)
	propose func(ctx context.Context, entry []byte) error
	forward func(leader uint64, entry []byte) error
}

func newClientWrites() *clientWrites {
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	return &clientWrites{waiting: make(map[string]*clientWrite), nonce: hex.EncodeToString(nonce),
		status: raftLeadership, propose: proposeAsLeader, forward: forwardToLeader}
}

// clientWriter holds the writes this node waits for.
var clientWriter = newClientWrites()

// do carries out the entry whose members are given as a JSON object, and
// returns its outcome as the worker reported it.
func (w *clientWrites) do(ctx context.Context, members []byte) ([]byte, error) {
	for {
		self, leader, term := w.status()
		var id string
		var attempt *clientWrite
		if leader != 0 {
			id, attempt = w.register(term)
		}
		if attempt == nil {
			// No leader, or one this node does not know of yet.
			if !pause(ctx, writeRetryDelay) {
				return nil, w.notSent(ctx)
			}
			continue
		}

		var result writeResult
		entry := clientEntry(id, term, members)
		if leader == self {
			result.err = w.propose(ctx, entry)
		} else {
			result.err = w.forward(leader, entry)
		}
		if result.err == nil {
			result = attempt.wait(ctx)
		}
		w.forget(id)

		if !errors.Is(result.err, errNotProposed) {
			return result.data, result.err
		}
		debugLog("client write %s had no effect in term %d: %v", id, term, result.err)
		if !pause(ctx, writeRetryDelay) {
			return nil, w.notSent(ctx)
		}
	}
}

// wait waits for the result of a write that may be carried out.  When ctx ends
// first, whatever the reason, the outcome is not known.
func (a *clientWrite) wait(ctx context.Context) writeResult {
	select {
	case r := <-a.done:
		return r
	case <-ctx.Done():
	}
	select {
	case r := <-a.done:
		return r
	default:
		return writeResult{err: errRequestTimeout}
	}
}

// notSent says why a write that was certainly not carried out has failed.
func (w *clientWrites) notSent(ctx context.Context) error {
	return noLeaderOr(w.status, contextError(ctx))
}

// noLeaderOr returns errNoLeader in place of a timeout if there is no leader.
func noLeaderOr(status func() (self, leader, term uint64), err error) error {
	if _, leader, _ := status(); leader == 0 && errors.Is(err, errRequestTimeout) {
		return errNoLeader
	}
	return err
}

// pause waits for d and returns false if ctx ends first.
func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// register makes an attempt in a term, or returns nil if the log has gone past
// that term.
func (w *clientWrites) register(term uint64) (string, *clientWrite) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if term < w.lastTerm {
		return "", nil
	}
	w.seq++
	id := fmt.Sprintf("api-%s-%d", w.nonce, w.seq)
	a := &clientWrite{term: term, done: make(chan writeResult, 1)}
	w.waiting[id] = a
	return id, a
}

func (w *clientWrites) forget(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.waiting, id)
}

// finish delivers a result, of which an attempt takes the first.
func (a *clientWrite) finish(r writeResult) {
	select {
	case a.done <- r:
	default:
	}
}

// finishID does so for the attempt with an ID, if it is still waited for.
func (w *clientWrites) finishID(id string, r writeResult) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.waiting[id]; a != nil {
		a.finish(r)
	}
}

// committed is told of every entry that is about to be applied, in order.  It
// returns whether the entry must be skipped, and whether a client of this
// node waits for it.
func (w *clientWrites) committed(term uint64, data []byte) (skip, awaited bool) {
	id, meant, isWrite := parseClientEntry(data)
	skip = isWrite && meant != term

	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.waiting[id]; isWrite && !skip && a != nil {
		a.committed, awaited = true, true
	}
	if term > w.lastTerm {
		w.lastTerm = term
		for _, a := range w.waiting {
			if !a.committed && a.term < term {
				a.finish(writeResult{err: errNotProposed})
			}
		}
	}
	return skip, awaited
}

// snapshotInstalled is told when a snapshot takes the place of entries this
// node has not seen.  Writes among them may have been carried out.
func (w *clientWrites) snapshotInstalled(term uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if term > w.lastTerm {
		w.lastTerm = term
	}
	for _, a := range w.waiting {
		if !a.committed {
			a.finish(writeResult{err: errOutcomeLost})
		}
	}
}

// awaits says whether a client of this node waits for an entry.
func (w *clientWrites) awaits(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.waiting[id] != nil
}

// applied is told by the worker what an entry did.
func (w *clientWrites) applied(id string, status int, data []byte) {
	r := writeResult{data: data}
	switch status {
	case workerOK:
	case workerNoAnswer:
		// It has been carried out, but how is not known.
		logWarning("there was no memory for the outcome of a client's write")
		r = writeResult{err: errRequestTimeout}
	default:
		r = writeResult{err: &workerError{status: status, message: string(data)}}
	}
	w.finishID(id, r)
}

// raftLeadership returns this node's ID, the leader's or 0, and the term.
func raftLeadership() (self, leader, term uint64) {
	node, ok := liveNode()
	if !ok {
		return 0, 0, 0
	}
	st := node.Status()
	return st.ID, st.Lead, st.Term
}

// proposeAsLeader checks an entry against the limits and proposes it, for a
// client of this node or of another one.  It returns errNotProposed, or an
// apiError for the client, if the entry will not be carried out.  nil means
// that it may be; whether it is shows when it is applied.
func proposeAsLeader(ctx context.Context, entry []byte) error {
	_, term, ok := parseClientEntry(entry)
	if !ok {
		return errInternal
	}
	if len(entry) > maxProposalBytes() {
		return errEntryTooLarge
	}
	if err := checkMembersSupport(clientMembers, getConfState(), raftConfig.ID); err != nil {
		return err
	}
	if needsAuthStore(entry) {
		if ids := membersLacking(featureAuthStore); len(ids) > 0 {
			refusedForMembers.log("refused a write of the client port: nodes %v do not support the "+
				"client users and roles of the store; upgrade them, or remove them from the cluster", ids)
			return errMembersLack
		}
	}
	if _, err := clientQueue.do(ctx, workerReqCheck, entry, 0); err != nil {
		var refused *workerError
		if !errors.As(err, &refused) {
			return fmt.Errorf("%w: %v", errNotProposed, err)
		}
		switch refused.status {
		case workerNoSpace:
			return errNoSpace
		case workerLongKey:
			return refuseLongKey(membersLacking(featureLongKeys))
		}
		logError("cannot check a client's write: %v", err)
		return errInternal
	}

	node, ok := liveNode()
	if !ok {
		return errNotProposed
	}
	if st := node.Status(); st.Lead != st.ID || st.Term != term {
		return fmt.Errorf("%w: this node is not the leader of term %d", errNotProposed, term)
	}
	err := node.Propose(ctx, entry)
	countProposal(err)
	if errors.Is(err, raft.ErrProposalDropped) {
		return fmt.Errorf("%w: %v", errNotProposed, err)
	}
	// Any other error leaves open whether raft has the entry.
	if err != nil {
		debugLog("the proposal of a client's write ended with: %v", err)
	}
	return nil
}
