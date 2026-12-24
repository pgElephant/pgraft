package main

// Leases: how much of each is left, and when one has expired.
//
// A lease and the keys attached to it are part of the key/value store, and
// granting, revoking and expiring one are raft entries, so every node has the
// same leases and removes the same keys at the same place in the log.  What
// this file adds is time, which only the leader keeps:
//
//   - Time is measured with the leader's monotonic clock and is never sent to
//     another node.  Clocks that differ, or that are set, do not matter.
//   - A new leader does not know when a lease was last kept alive, so it gives
//     every lease its full time to live again, from when it began to lead,
//     and an election timeout on top for clients to find it.
//   - A keepalive is not a raft entry.  The leader answers it once a majority
//     has confirmed, after the request came in, that it still leads.  A leader
//     elected later therefore started its count after the request, and the
//     lease lasts at least its time to live from when the request was made.
//     An old leader gets no confirmation, and so cannot promise anything.
//   - A lease is found expired only by a leader that a majority has confirmed
//     after the lease ran out, and expires when the entry saying so has been
//     committed.  Without a majority nothing expires.
//   - Such an entry names the term it was decided in and the raft index the
//     lease was granted at.  Every node ignores it if it was appended to the
//     log in another term, or if the ID belongs to a later lease by now.
//     Once a lease has been found expired it can no longer be kept alive.
//
// Nothing here calls C or raft, so all of it can be tested with a clock and a
// raft of the test's own.  lease_export.go has the connections.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

const (
	// leaseCheckInterval is how often a leader looks for leases that ran out.
	leaseCheckInterval = 100 * time.Millisecond

	// leaseConfirmTimeout bounds the wait for a majority before expiring.
	leaseConfirmTimeout = 5 * time.Second

	// leaseRetryInterval is when an entry that expires a lease is proposed
	// again if the lease is still there.  A second entry does no harm.
	leaseRetryInterval = 5 * time.Second

	// leasesPerEntry keeps an entry that expires leases below the smallest
	// pgraft.max_request_bytes (1024).
	leasesPerEntry = 16
)

var (
	errLeaseNotLeader   = errors.New("this node is not the leader")
	errLeaseUnconfirmed = errors.New("no majority confirmed the leader in time")
)

// leaseInfo describes a lease as the store has it.
type leaseInfo struct {
	id         int64
	ttl        int64 // seconds, at most 9000000000, so that it fits a Duration
	grantIndex uint64
}

type lease struct {
	leaseInfo

	// Meaningful only while this node leads.
	expiry   time.Duration // by the lessor's clock
	renewing int           // keepalives being confirmed; it must not expire meanwhile
	ending   bool          // found expired: the entry is being, or was, proposed
	retryAt  time.Duration // when to propose that again
}

func (l *lease) timeToLive() time.Duration {
	return time.Duration(l.ttl) * time.Second
}

// lessor knows all leases of this node's store and, while the node leads,
// their time.
type lessor struct {
	clock   func() time.Duration        // monotonic, from any starting point
	confirm func(context.Context) error // see linearizableRead
	leading func() uint64               // term this node leads in now, or 0

	mu     sync.Mutex
	leases map[int64]*lease
	term   uint64 // term the expiry times belong to; 0 if this node does not lead

	// changing is set while the worker is applying an entry that changes the
	// leases, when the store and this table may differ.
	changing bool
	wake     chan struct{} // closed at every change that somebody may wait for
}

func newLessor(clock func() time.Duration, confirm func(context.Context) error,
	leading func() uint64) *lessor {
	return &lessor{
		clock:   clock,
		confirm: confirm,
		leading: leading,
		leases:  make(map[int64]*lease),
		wake:    make(chan struct{}),
	}
}

func (ls *lessor) wakeLocked() {
	close(ls.wake)
	ls.wake = make(chan struct{})
}

// beginChange says that the store's leases are about to change, and endChange
// that the change is complete here too.
func (ls *lessor) beginChange() {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.changing = true
}

func (ls *lessor) endChange() {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.changing = false
	ls.wakeLocked()
}

// granted adds a lease.
func (ls *lessor) granted(info leaseInfo) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.addLocked(info, 0)
}

func (ls *lessor) addLocked(info leaseInfo, extend time.Duration) {
	l := &lease{leaseInfo: info}
	l.expiry = ls.clock() + l.timeToLive() + extend
	ls.leases[info.id] = l
}

// removed drops a lease.  grantIndex says which one is meant, or is 0 for
// whichever has the ID.
func (ls *lessor) removed(id int64, grantIndex uint64) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if l := ls.leases[id]; l != nil && (grantIndex == 0 || grantIndex == l.grantIndex) {
		delete(ls.leases, id)
	}
}

// load replaces all leases by those of a store read from disk or received as
// a snapshot.
func (ls *lessor) load(all []leaseInfo) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.leases = make(map[int64]*lease, len(all))
	for _, info := range all {
		ls.addLocked(info, 0)
	}
}

// observe takes note of the term this node leads in, 0 for none.  The node
// cannot lead twice in the same term, so the term tells one leadership from
// the next.  With a new one every lease gets its full time again, and extend
// on top.
func (ls *lessor) observe(term uint64, extend time.Duration) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if term == ls.term {
		return
	}
	ls.term = term
	now := ls.clock()
	for _, l := range ls.leases {
		l.expiry = now + l.timeToLive() + extend
		l.ending = false
	}
	ls.wakeLocked()
}

// keepAlive starts the lease's time to live again and returns it in seconds,
// or 0 if there is no such lease.  With an error nothing was promised, though
// the lease may have been extended.
//
// A request that could not be confirmed extends the lease as well.  That is
// always safe, as it can only make the lease last longer, and the reason may
// be this node: its store can lag behind the log for a while.  The client that
// asked in time must not lose the lease for that.
func (ls *lessor) keepAlive(ctx context.Context, id int64) (ttl int64, err error) {
	ls.mu.Lock()
	term := ls.term
	l := ls.leases[id]
	if l != nil {
		// The request arrived in time if the lease is still there, so it
		// must not expire while the request is being confirmed.
		l.renewing++
	}
	ls.mu.Unlock()
	if l != nil {
		defer func() {
			ls.mu.Lock()
			l.renewing--
			if errors.Is(err, errLeaseUnconfirmed) && ls.term == term && !l.ending {
				l.expiry = ls.clock() + l.timeToLive()
			}
			ls.mu.Unlock()
		}()
	}

	// The confirmation proves that some node led at that moment.  It was this
	// one, in this term, only if it led before and after.
	if term == 0 || ls.leading() != term {
		return 0, errLeaseNotLeader
	}
	if err := ls.confirm(ctx); err != nil {
		return 0, fmt.Errorf("%w: %v", errLeaseUnconfirmed, err)
	}
	if ls.leading() != term {
		return 0, errLeaseNotLeader
	}

	// By now the store, too, reflects every entry committed before the
	// request, one that ended the lease included.
	for {
		ls.mu.Lock()
		if ls.term != term {
			ls.mu.Unlock()
			return 0, errLeaseNotLeader
		}
		if !ls.changing {
			l := ls.leases[id]
			if l == nil {
				ls.mu.Unlock()
				return 0, nil
			}
			if !l.ending {
				l.expiry = ls.clock() + l.timeToLive()
				ls.mu.Unlock()
				return l.ttl, nil
			}
			// Too late, but do not say so before it is certain: with a
			// change of leader the lease could survive.
		}
		wake := ls.wake
		ls.mu.Unlock()

		select {
		case <-wake:
		case <-ctx.Done():
			return 0, fmt.Errorf("%w: %v", errLeaseUnconfirmed, ctx.Err())
		}
	}
}

// confirmedRemaining is remaining for a client.  A lease that was granted
// before the call is found, though this node may have yet to apply the grant
// when the call comes in.
func (ls *lessor) confirmedRemaining(ctx context.Context, id int64) (int64, error) {
	term := ls.leading()
	if term == 0 {
		return 0, errLeaseNotLeader
	}
	err := ls.confirm(ctx)
	if ls.leading() != term {
		return 0, errLeaseNotLeader
	}
	if err != nil {
		return 0, fmt.Errorf("%w: %v", errLeaseUnconfirmed, err)
	}
	for {
		ls.mu.Lock()
		changing, wake := ls.changing, ls.wake
		ls.mu.Unlock()
		if !changing {
			return ls.remaining(id)
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return 0, fmt.Errorf("%w: %v", errLeaseUnconfirmed, ctx.Err())
		}
	}
}

// remaining returns the whole seconds left of a lease, or -1 if there is no
// such lease.  It is what this node believes, not confirmed by a majority.
func (ls *lessor) remaining(id int64) (int64, error) {
	term := ls.leading()

	ls.mu.Lock()
	defer ls.mu.Unlock()
	if term == 0 || ls.term != term {
		return 0, errLeaseNotLeader
	}
	l := ls.leases[id]
	if l == nil {
		return -1, nil
	}
	left := max(l.expiry-ls.clock(), 0)
	return min(int64(left/time.Second), l.ttl), nil
}

// dueLocked returns the leases that had run out at asOf and are to be ended.
func (ls *lessor) dueLocked(asOf time.Duration) []*lease {
	var due []*lease
	for _, l := range ls.leases {
		if l.expiry > asOf || l.renewing > 0 || (l.ending && l.retryAt > asOf) {
			continue
		}
		due = append(due, l)
	}
	return due
}

// leaseExpiryEntry is the raft entry that expires leases.  pgraft_json.c reads
// it.
type leaseExpiryEntry struct {
	Type   string      `json:"type"`
	Term   uint64      `json:"term"`
	Leases [][2]uint64 `json:"leases"` // ID and grant index
}

// expireDue has the leases that have run out removed from the store of every
// node.
func (ls *lessor) expireDue(ctx context.Context, propose func([]byte) error) error {
	ls.mu.Lock()
	term, asOf := ls.term, ls.clock()
	found := term != 0 && len(ls.dueLocked(asOf)) > 0
	ls.mu.Unlock()
	if !found {
		return nil
	}

	// The majority has to be there after the leases ran out, or they would
	// expire because of a time in which nobody could keep them alive.
	if ls.leading() != term {
		return errLeaseNotLeader
	}
	if err := ls.confirm(ctx); err != nil {
		return err
	}
	if ls.leading() != term {
		return errLeaseNotLeader
	}

	// A keepalive may have come in meanwhile, so look again.
	ls.mu.Lock()
	if ls.term != term {
		ls.mu.Unlock()
		return errLeaseNotLeader
	}
	due := ls.dueLocked(asOf)
	slices.SortFunc(due, func(a, b *lease) int {
		return cmp.Or(cmp.Compare(a.expiry, b.expiry), cmp.Compare(a.id, b.id))
	})
	var ending [][2]uint64
	for _, l := range due {
		l.ending = true
		l.retryAt = asOf + leaseRetryInterval
		ending = append(ending, [2]uint64{uint64(l.id), l.grantIndex})
	}
	ls.mu.Unlock()

	for batch := range slices.Chunk(ending, leasesPerEntry) {
		data, err := json.Marshal(leaseExpiryEntry{
			Type: "lease_expire", Term: term, Leases: batch})
		if err != nil {
			return err
		}
		if err := propose(data); err != nil {
			return fmt.Errorf("could not expire %d leases: %w", len(batch), err)
		}
	}
	return nil
}

// run expires leases until ctx ends.
func (ls *lessor) run(ctx context.Context, propose func([]byte) error) {
	ticker := time.NewTicker(leaseCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		attempt, cancel := context.WithTimeout(ctx, leaseConfirmTimeout)
		if err := ls.expireDue(attempt, propose); err != nil {
			debugLog("leases that ran out are still there: %v", err)
		}
		cancel()
	}
}
