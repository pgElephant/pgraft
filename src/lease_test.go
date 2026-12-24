package main

// Tests for leases (lease.go).  The first half drives one lessor with a clock
// and a raft made up by the test.  The second half runs lessors on a raft
// cluster inside the test process, each with a clock of its own, against a
// small model of the store that applies the lease entries by the rules of
// pgraft_apply.c.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
)

// leaseRig is a lessor whose clock, leadership and majority the test sets.
type leaseRig struct {
	*lessor
	t    *testing.T
	now  atomic.Int64  // time.Duration
	lead atomic.Uint64 // term this node leads in, as raft would say

	mu        sync.Mutex
	onConfirm func(context.Context) error // nil: a majority answers at once
	proposed  []leaseExpiryEntry
	sizes     []int
}

func newLeaseRig(t *testing.T) *leaseRig {
	r := &leaseRig{t: t}
	r.lessor = newLessor(
		func() time.Duration { return time.Duration(r.now.Load()) },
		func(ctx context.Context) error {
			r.mu.Lock()
			f := r.onConfirm
			r.mu.Unlock()
			if f != nil {
				return f(ctx)
			}
			return nil
		},
		r.lead.Load)
	return r
}

// leads makes the node leader in term, as raft and the Ready loop would.
func (r *leaseRig) leads(term uint64, extend time.Duration) {
	r.lead.Store(term)
	r.observe(term, extend)
}

func (r *leaseRig) advance(d time.Duration) { r.now.Add(int64(d)) }

func (r *leaseRig) confirmWith(f func(context.Context) error) {
	r.mu.Lock()
	r.onConfirm = f
	r.mu.Unlock()
}

// check looks for expired leases once and returns the entries proposed.
func (r *leaseRig) check() []leaseExpiryEntry {
	r.t.Helper()
	r.proposed = nil
	ctx, cancel := shortly()
	defer cancel()
	err := r.expireDue(ctx, func(data []byte) error {
		var e leaseExpiryEntry
		if err := json.Unmarshal(data, &e); err != nil {
			r.t.Fatalf("not JSON: %s", data)
		}
		r.proposed = append(r.proposed, e)
		r.sizes = append(r.sizes, len(data))
		return nil
	})
	if err != nil {
		r.t.Logf("expireDue: %v", err)
	}
	return r.proposed
}

func (r *leaseRig) wantNone(when string) {
	r.t.Helper()
	if got := r.check(); len(got) != 0 {
		r.t.Fatalf("%s: proposed to expire %v", when, got)
	}
}

func (r *leaseRig) wantExpired(term uint64, leases ...[2]uint64) {
	r.t.Helper()
	want := []leaseExpiryEntry{{Type: "lease_expire", Term: term, Leases: leases}}
	if got := r.check(); !reflect.DeepEqual(got, want) {
		r.t.Fatalf("proposed %v, want %v", got, want)
	}
}

func (r *leaseRig) wantKept(id, ttl int64) {
	r.t.Helper()
	ctx, cancel := shortly()
	defer cancel()
	if got, err := r.keepAlive(ctx, id); err != nil || got != ttl {
		r.t.Fatalf("keepalive of lease %d returned %d, %v; want %d", id, got, err, ttl)
	}
}

func (r *leaseRig) wantRemaining(id, want int64) {
	r.t.Helper()
	if got, err := r.remaining(id); err != nil || got != want {
		r.t.Fatalf("lease %d has %d s left, %v; want %d", id, got, err, want)
	}
}

func brieflyExpired() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 50*time.Millisecond)
}

func TestLeaseExpiresWhenItsTimeIsOver(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(3, 0)
	r.granted(leaseInfo{id: 7, ttl: 10, grantIndex: 100})
	r.wantRemaining(7, 10)

	r.advance(10*time.Second - 1)
	r.wantRemaining(7, 0)
	r.wantNone("just before the time is over")
	r.advance(1)
	r.wantExpired(3, [2]uint64{7, 100})
	r.wantNone("while the entry is under way")

	// The entry was lost, or the worker is slow.
	r.advance(leaseRetryInterval)
	r.wantExpired(3, [2]uint64{7, 100})

	r.removed(7, 100)
	r.advance(time.Hour)
	r.wantNone("once the lease is gone")
	r.wantKept(7, 0)
	r.wantRemaining(7, -1)
}

func TestKeepAliveStartsTheTimeAgain(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(1, 0)
	r.granted(leaseInfo{id: 1, ttl: 5, grantIndex: 10})
	for i := 0; i < 20; i++ {
		r.advance(4 * time.Second)
		r.wantNone("although kept alive in time")
		r.wantKept(1, 5)
		r.wantRemaining(1, 5)
	}
	r.advance(5 * time.Second)
	r.wantExpired(1, [2]uint64{1, 10})
}

// A keepalive that arrived while the lease was there, but whose confirmation
// takes until after its end, still counts.
func TestDelayedKeepAliveHoldsTheLease(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(1, 0)
	r.granted(leaseInfo{id: 1, ttl: 5, grantIndex: 10})
	r.advance(4 * time.Second)

	begun, release := make(chan struct{}), make(chan struct{})
	r.confirmWith(func(context.Context) error {
		close(begun)
		<-release
		return nil
	})
	result := make(chan int64, 1)
	go func() {
		ctx, cancel := shortly()
		defer cancel()
		ttl, _ := r.keepAlive(ctx, 1)
		result <- ttl
	}()
	<-begun
	r.confirmWith(nil)

	r.advance(3 * time.Second)
	r.wantNone("while a keepalive is being confirmed")
	close(release)
	if ttl := <-result; ttl != 5 {
		t.Fatalf("the delayed keepalive returned %d, want 5", ttl)
	}
	r.wantRemaining(1, 5)
	r.wantNone("after the delayed keepalive")
}

// Once a lease has been found expired a keepalive must not bring it back,
// because the entry that removes it can no longer be stopped.
func TestKeepAliveAfterTheLeaseWasFoundExpired(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(1, 0)
	r.granted(leaseInfo{id: 1, ttl: 5, grantIndex: 10})
	r.advance(5 * time.Second)
	r.wantExpired(1, [2]uint64{1, 10})

	// Nothing certain can be said while the entry is not committed.
	ctx, cancel := brieflyExpired()
	defer cancel()
	if ttl, err := r.keepAlive(ctx, 1); !errors.Is(err, errLeaseUnconfirmed) {
		t.Fatalf("the keepalive returned %d, %v; want errLeaseUnconfirmed", ttl, err)
	}

	result := make(chan int64, 1)
	go func() {
		ctx, cancel := shortly()
		defer cancel()
		ttl, err := r.keepAlive(ctx, 1)
		if err != nil {
			ttl = -1
		}
		result <- ttl
	}()
	time.Sleep(20 * time.Millisecond)
	r.beginChange()
	r.removed(1, 10)
	r.endChange()
	if ttl := <-result; ttl != 0 {
		t.Fatalf("the keepalive returned %d, want 0", ttl)
	}
}

func TestKeepAliveNeedsTheLeader(t *testing.T) {
	r := newLeaseRig(t)
	r.granted(leaseInfo{id: 1, ttl: 5, grantIndex: 10})
	notLeader := func(when string) {
		t.Helper()
		ctx, cancel := shortly()
		defer cancel()
		if ttl, err := r.keepAlive(ctx, 1); !errors.Is(err, errLeaseNotLeader) {
			t.Fatalf("%s: returned %d, %v; want errLeaseNotLeader", when, ttl, err)
		}
	}

	notLeader("on a follower")
	r.leads(4, 0)
	r.advance(2 * time.Second)

	// raft already follows another node, and the Ready loop has not said so.
	r.lead.Store(0)
	notLeader("after losing the leadership")

	// The confirmation proves the leadership of whoever leads by then.
	r.lead.Store(4)
	r.confirmWith(func(context.Context) error { r.lead.Store(0); return nil })
	notLeader("losing the leadership meanwhile")

	r.lead.Store(4)
	r.confirmWith(func(context.Context) error { r.leads(6, 0); return nil })
	notLeader("leading again in another term")

	// An old leader that gets no answer does not promise anything either.
	r.leads(7, 0)
	r.advance(2 * time.Second)
	r.confirmWith(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	ctx, cancel := brieflyExpired()
	defer cancel()
	if ttl, err := r.keepAlive(ctx, 1); !errors.Is(err, errLeaseUnconfirmed) {
		t.Fatalf("without a majority: returned %d, %v; want errLeaseUnconfirmed", ttl, err)
	}
}

// The worker can be busy for longer than a keepalive waits, while the store
// lags behind the log and nothing can be confirmed.  A client that asked in
// time all along must still have its lease when that is over.
func TestUnconfirmedKeepAlivesHoldTheLease(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(1, 0)
	r.granted(leaseInfo{id: 1, ttl: 5, grantIndex: 10})
	r.granted(leaseInfo{id: 2, ttl: 5, grantIndex: 11}) // nobody asks for it
	r.confirmWith(func(context.Context) error { return errReadNotApplied })
	for i := 0; i < 5; i++ {
		r.advance(3 * time.Second)
		ctx, cancel := shortly()
		if ttl, err := r.keepAlive(ctx, 1); !errors.Is(err, errLeaseUnconfirmed) {
			t.Fatalf("returned %d, %v; want errLeaseUnconfirmed", ttl, err)
		}
		cancel()
		r.wantNone("while nothing can be confirmed")
	}

	r.confirmWith(nil)
	r.wantExpired(1, [2]uint64{2, 11})
	r.wantRemaining(1, 5)
	r.advance(5 * time.Second)
	r.wantExpired(1, [2]uint64{2, 11}, [2]uint64{1, 10}) // the first of them again
}

func TestNothingExpiresWithoutAMajority(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(1, 0)
	r.granted(leaseInfo{id: 1, ttl: 5, grantIndex: 10})
	r.confirmWith(func(context.Context) error { return errReadNotConfirmed })
	for i := 0; i < 100; i++ {
		r.advance(time.Minute)
		r.wantNone("without a majority")
	}

	// The majority is back and has elected this node again.
	r.confirmWith(nil)
	r.leads(5, time.Second)
	r.wantNone("right after the election")
	r.wantRemaining(1, 5)
	r.advance(6*time.Second - 1)
	r.wantNone("before the full time since the election is over")
	r.advance(1)
	r.wantExpired(5, [2]uint64{1, 10})
}

// The majority must have been there after the lease ran out: one that runs out
// during the confirmation has to wait for the next.
func TestExpiryIsConfirmedAfterTheEnd(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(1, 0)
	r.granted(leaseInfo{id: 1, ttl: 5, grantIndex: 10})
	r.granted(leaseInfo{id: 2, ttl: 6, grantIndex: 11})
	r.advance(5 * time.Second)
	r.confirmWith(func(context.Context) error { r.advance(2 * time.Second); return nil })
	r.wantExpired(1, [2]uint64{1, 10})
	r.confirmWith(nil)
	r.wantExpired(1, [2]uint64{2, 11})

	// Nor may the leadership change meanwhile.
	r.granted(leaseInfo{id: 3, ttl: 5, grantIndex: 12})
	r.advance(5 * time.Second)
	r.confirmWith(func(context.Context) error { r.leads(2, 0); return nil })
	r.wantNone("with a change of leader during the confirmation")
}

func TestNewLeaderGivesTheFullTime(t *testing.T) {
	r := newLeaseRig(t)
	r.load([]leaseInfo{{id: 1, ttl: 5, grantIndex: 10}, {id: 2, ttl: 60, grantIndex: 11}})
	r.advance(24 * time.Hour) // as a follower, time means nothing
	r.leads(2, time.Second)
	r.wantRemaining(1, 5)
	r.wantRemaining(2, 60)

	// The same term again is not a new leadership.
	r.advance(6 * time.Second)
	r.leads(2, time.Second)
	r.wantExpired(2, [2]uint64{1, 10})

	// The next leader does not know that lease 1 had been found expired.
	r.leads(0, 0)
	r.wantNone("on a follower")
	r.leads(9, time.Second)
	r.wantNone("under the next leader")
	r.wantKept(1, 5)
}

// While the worker is changing the store, a keepalive could see a lease that
// the store no longer has, or miss one that it already has.
func TestKeepAliveWaitsForTheStore(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(1, 0)
	r.beginChange()

	result := make(chan int64, 1)
	go func() {
		ctx, cancel := shortly()
		defer cancel()
		ttl, _ := r.keepAlive(ctx, 1)
		result <- ttl
	}()
	select {
	case ttl := <-result:
		t.Fatalf("answered %d during the change", ttl)
	case <-time.After(50 * time.Millisecond):
	}
	r.granted(leaseInfo{id: 1, ttl: 5, grantIndex: 10})
	r.endChange()
	if ttl := <-result; ttl != 5 {
		t.Fatalf("the keepalive returned %d, want 5", ttl)
	}
}

// Removing a lease by its grant leaves a later one with the same ID alone.
// A question about a lease whose grant is committed, but not applied yet.
func TestRemainingTimeWaitsForTheGrant(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(3, 0)
	ask := func() (int64, error) {
		ctx, cancel := brieflyExpired()
		defer cancel()
		return r.confirmedRemaining(ctx, 7)
	}
	if left, err := ask(); left != -1 || err != nil {
		t.Errorf("no such lease: %d, %v", left, err)
	}

	// The read the answer waits for has the grant applied, first in the
	// store and a moment later here.
	r.confirmWith(func(context.Context) error {
		r.beginChange()
		time.AfterFunc(5*time.Millisecond, func() {
			r.granted(leaseInfo{id: 7, ttl: 10, grantIndex: 100})
			r.endChange()
		})
		return nil
	})
	if left, err := ask(); left != 10 || err != nil {
		t.Errorf("a lease granted before the question: %d, %v", left, err)
	}

	r.confirmWith(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if _, err := ask(); !errors.Is(err, errLeaseUnconfirmed) {
		t.Errorf("without a majority: %v", err)
	}
	r.confirmWith(func(context.Context) error {
		r.leads(0, 0)
		return errors.New("lost")
	})
	if _, err := ask(); !errors.Is(err, errLeaseNotLeader) {
		t.Errorf("a node that stops leading: %v", err)
	}
	if _, err := ask(); !errors.Is(err, errLeaseNotLeader) {
		t.Errorf("a node that does not lead: %v", err)
	}
}

func TestRemovedNamesTheGrant(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(1, 0)
	r.granted(leaseInfo{id: 1, ttl: 5, grantIndex: 20})
	r.removed(1, 10)
	r.wantRemaining(1, 5)
	r.removed(1, 0)
	r.wantRemaining(1, -1)
}

func TestExpiryEntriesFitTheSmallestLimit(t *testing.T) {
	r := newLeaseRig(t)
	r.leads(math.MaxInt64, 0)
	const n = 100
	for i := int64(0); i < n; i++ {
		r.granted(leaseInfo{id: math.MaxInt64 - i, ttl: 5, grantIndex: math.MaxInt64 - uint64(i)})
	}
	r.advance(5 * time.Second)
	seen := make(map[uint64]bool)
	for _, e := range r.check() {
		for _, l := range e.Leases {
			seen[l[0]] = true
		}
	}
	if len(seen) != n {
		t.Errorf("%d of %d leases were expired", len(seen), n)
	}
	for _, size := range r.sizes {
		if size > 1024 {
			t.Errorf("an entry has %d bytes", size)
		}
	}
}

// The longest time to live must not overflow, whatever the clock says.
func TestLongestTimeToLive(t *testing.T) {
	const longest = 9000000000
	r := newLeaseRig(t)
	r.advance(5 * 365 * 24 * time.Hour)
	r.leads(1, 5*time.Minute)
	r.granted(leaseInfo{id: 1, ttl: longest, grantIndex: 1})
	r.wantNone("with the longest time to live")
	r.wantRemaining(1, longest)
	r.leads(2, 5*time.Minute)
	r.wantNone("under a new leader")
}

// Setting the system's clock must not touch the leases.
func TestLeaseClockIsMonotonic(t *testing.T) {
	if !strings.Contains(leaseClockStart.String(), " m=") {
		t.Fatal("the clock of the leases starts from a time without a monotonic reading")
	}
	before := leases.clock()
	time.Sleep(2 * time.Millisecond)
	if after := leases.clock(); after-before < 2*time.Millisecond {
		t.Fatalf("the clock went from %v to %v in 2ms", before, after)
	}
}

// leaseEntry is what the cluster tests put in the log besides expiries: a
// grant, a revoke, or an attempt to take the one key for a lease if nobody
// has it.
type leaseEntry struct {
	Type    string      `json:"type"`
	Seq     int64       `json:"seq,omitempty"` // makes every entry different
	LeaseID int64       `json:"lease_id,omitempty"`
	TTL     int64       `json:"ttl,omitempty"`
	Term    uint64      `json:"term,omitempty"`
	Leases  [][2]uint64 `json:"leases,omitempty"`
}

// leaseStore is one node's model of the store.
type leaseStore struct {
	mu       sync.Mutex
	leases   map[int64]leaseInfo
	owner    int64    // lease that holds the key, or 0
	taken    []int64  // leases that got the key, in order
	removals []string // every lease removed, with the raft index
	position atomic.Uint64
}

type leaseCluster struct {
	*readCluster
	stores  map[uint64]*leaseStore
	lessors map[uint64]*lessor
	seq     atomic.Int64
	onTaken func(lease int64) // when any node first sees the key change hands

	takenMu sync.Mutex
	ntaken  int
	elected map[uint64]time.Time // when each term's leader was first seen
}

const leaseClusterElection = 100 * time.Millisecond // 10 ticks of 10 ms

func newLeaseCluster(t *testing.T, onTaken func(int64)) *leaseCluster {
	c := &leaseCluster{
		stores:  make(map[uint64]*leaseStore),
		lessors: make(map[uint64]*lessor),
		onTaken: onTaken,
		elected: make(map[uint64]time.Time),
	}
	ready := make(chan struct{})
	for id := uint64(1); id <= 4; id++ {
		id := id
		c.stores[id] = &leaseStore{leases: make(map[int64]leaseInfo)}

		// The clocks of the nodes are years apart.
		start := time.Now()
		offset := time.Duration(id*id) * 10000 * time.Hour
		c.lessors[id] = newLessor(
			func() time.Duration { return offset + time.Since(start) },
			func(ctx context.Context) error {
				index, err := c.nodes[id].ri.readIndex(ctx)
				if err != nil {
					return err
				}
				return waitForPosition(ctx, index, c.stores[id].position.Load)
			},
			func() uint64 {
				if st := c.nodes[id].node.Status(); st.RaftState == raft.StateLeader {
					return st.Term
				}
				return 0
			})
	}
	c.readCluster = newReadClusterWith(t,
		func(id uint64, st raft.Status) { <-ready; c.observe(id, st) },
		func(id uint64, e raftpb.Entry) { <-ready; c.apply(id, e) })
	close(ready)

	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	for id := uint64(1); id <= 3; id++ {
		id := id
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.lessors[id].run(ctx, func(data []byte) error {
				step, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				return c.nodes[id].node.Propose(step, data)
			})
		}()
	}
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	return c
}

func (c *leaseCluster) observe(id uint64, st raft.Status) {
	if st.RaftState != raft.StateLeader {
		c.lessors[id].observe(0, 0)
		return
	}
	c.takenMu.Lock()
	if _, ok := c.elected[st.Term]; !ok {
		c.elected[st.Term] = time.Now()
	}
	c.takenMu.Unlock()
	c.lessors[id].observe(st.Term, leaseClusterElection)
}

// apply follows pgraft_apply_lease_entry() in pgraft_apply.c.
func (c *leaseCluster) apply(id uint64, raw raftpb.Entry) {
	s, ls := c.stores[id], c.lessors[id]
	var e leaseEntry
	if len(raw.Data) > 0 && raw.Type == raftpb.EntryNormal {
		if err := json.Unmarshal(raw.Data, &e); err != nil {
			e = leaseEntry{}
		}
	}

	s.mu.Lock()
	remove := func(lease int64) {
		delete(s.leases, lease)
		if s.owner == lease {
			s.owner = 0
		}
		s.removals = append(s.removals, fmt.Sprintf("%d@%d", lease, raw.Index))
	}
	ntaken := 0
	ls.beginChange()
	switch e.Type {
	case "lease_grant":
		if _, ok := s.leases[e.LeaseID]; !ok {
			info := leaseInfo{id: e.LeaseID, ttl: e.TTL, grantIndex: raw.Index}
			s.leases[e.LeaseID] = info
			ls.granted(info)
		}
	case "lease_revoke":
		if _, ok := s.leases[e.LeaseID]; ok {
			remove(e.LeaseID)
			ls.removed(e.LeaseID, 0)
		}
	case "lease_expire":
		if e.Term != raw.Term {
			break
		}
		for _, l := range e.Leases {
			if info, ok := s.leases[int64(l[0])]; ok && info.grantIndex == l[1] {
				remove(info.id)
			}
			ls.removed(int64(l[0]), l[1])
		}
	case "take":
		if _, ok := s.leases[e.LeaseID]; ok && s.owner == 0 {
			s.owner = e.LeaseID
			s.taken = append(s.taken, e.LeaseID)
			ntaken = len(s.taken)
		}
	}
	s.position.Store(raw.Index)
	ls.endChange()
	s.mu.Unlock()

	if ntaken > 0 && c.onTaken != nil {
		c.takenMu.Lock()
		first := ntaken > c.ntaken
		c.ntaken = max(c.ntaken, ntaken)
		if first {
			c.onTaken(e.LeaseID)
		}
		c.takenMu.Unlock()
	}
}

// submit commits an entry through whichever node leads.  It returns false if
// that did not work out in a second; the entry may still be committed later.
func (c *leaseCluster) submit(e leaseEntry) bool {
	e.Seq = c.seq.Add(1)
	data, err := json.Marshal(e)
	if err != nil {
		c.t.Error(err)
		return false
	}
	ctx, cancel := context.WithTimeout(c.ctx, time.Second)
	defer cancel()
	for id := uint64(1); id <= 3; id++ {
		n := c.nodes[id]
		if n.node.Status().RaftState != raft.StateLeader {
			continue
		}
		if n.node.Propose(ctx, data) != nil {
			continue
		}
		for ctx.Err() == nil {
			n.mu.Lock()
			index, ok := n.applied[string(data)]
			n.mu.Unlock()
			if ok && c.stores[id].position.Load() >= index {
				return true
			}
			time.Sleep(time.Millisecond)
		}
	}
	return false
}

// keep sends a keepalive to every node in turn, as a client does that does
// not know who leads.
func (c *leaseCluster) keep(lease int64) (int64, error) {
	err := errLeaseNotLeader
	for id := uint64(1); id <= 3; id++ {
		ctx, cancel := context.WithTimeout(c.ctx, 300*time.Millisecond)
		ttl, nodeErr := c.lessors[id].keepAlive(ctx, lease)
		cancel()
		if nodeErr == nil {
			return ttl, nil
		}
		err = nodeErr
	}
	return 0, err
}

func (c *leaseCluster) hasLease(id uint64, lease int64) bool {
	s := c.stores[id]
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.leases[lease]
	return ok
}

// waitGone waits until the lease is gone from every node.
func (c *leaseCluster) waitGone(lease int64) {
	c.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for id := uint64(1); id <= 4; id++ {
		for c.hasLease(id, lease) {
			if time.Now().After(deadline) {
				c.t.Fatalf("lease %d is still on node %d", lease, id)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// sameRemovals checks that every node removed the same leases at the same
// place in the log.
func (c *leaseCluster) sameRemovals() {
	c.t.Helper()
	removals := func(id uint64) []string {
		s := c.stores[id]
		s.mu.Lock()
		defer s.mu.Unlock()
		return append([]string(nil), s.removals...)
	}
	deadline := time.Now().Add(20 * time.Second)
	for id := uint64(2); id <= 4; id++ {
		for !reflect.DeepEqual(removals(id), removals(1)) {
			if time.Now().After(deadline) {
				c.t.Fatalf("node %d removed %v, node 1 %v", id, removals(id), removals(1))
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func (c *leaseCluster) electedAt(id uint64) time.Time {
	term := c.nodes[id].node.Status().Term
	c.takenMu.Lock()
	defer c.takenMu.Unlock()
	return c.elected[term]
}

// A lease granted under one leader lasts, under the next one, its full time
// from the election, and then disappears from every node.
func TestLeaseAcrossALeaderChange(t *testing.T) {
	c := newLeaseCluster(t, nil)
	old := c.leader(1, 2, 3)
	if !c.submit(leaseEntry{Type: "lease_grant", LeaseID: 5, TTL: 2}) {
		t.Fatal("the lease was not granted")
	}
	time.Sleep(time.Second)
	c.isolate(old, true)

	var rest []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != old {
			rest = append(rest, id)
		}
	}
	leader := c.leader(rest...)
	c.isolate(old, false)

	// The old leader must not answer, or answer truthfully once it follows.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	if ttl, err := c.lessors[old].keepAlive(ctx, 5); err == nil && c.lessors[old].leading() == 0 {
		t.Errorf("the old leader answered a keepalive with %d", ttl)
	}
	cancel()

	for c.hasLease(leader, 5) {
		time.Sleep(time.Millisecond)
	}
	gone := time.Now()
	elected := c.electedAt(leader)
	if elected.IsZero() {
		t.Fatal("no election was seen")
	}
	if lasted := gone.Sub(elected); lasted < 2*time.Second {
		t.Errorf("the lease lasted %v from the election, want at least 2s", lasted)
	}
	c.waitGone(5)
	c.sameRemovals()
}

// Without a majority nothing expires, and afterwards the time counts from the
// election.
func TestLeaseWithoutAMajority(t *testing.T) {
	c := newLeaseCluster(t, nil)
	leader := c.leader(1, 2, 3)
	if !c.submit(leaseEntry{Type: "lease_grant", LeaseID: 5, TTL: 2}) {
		t.Fatal("the lease was not granted")
	}
	for id := uint64(1); id <= 3; id++ {
		c.isolate(id, true)
	}
	time.Sleep(4 * time.Second)
	if !c.hasLease(leader, 5) {
		t.Fatal("the lease expired without a majority")
	}
	if _, err := c.keep(5); err == nil {
		t.Error("a keepalive was confirmed without a majority")
	}

	for id := uint64(1); id <= 3; id++ {
		c.isolate(id, false)
	}
	leader = c.leader(1, 2, 3)
	for c.hasLease(leader, 5) {
		time.Sleep(time.Millisecond)
	}
	gone := time.Now()
	if lasted := gone.Sub(c.electedAt(leader)); lasted < 2*time.Second {
		t.Errorf("the lease lasted %v from the election, want at least 2s", lasted)
	}
	c.waitGone(5)
	c.sameRemovals()
}

// Three clients compete for one key, each holding it with a lease that it
// keeps alive, while leaders are cut off again and again.  A client may rely
// on the key until its time to live after it sent its last successful request,
// and nobody else may get the key before then.
func TestKeyNeverHasTwoOwners(t *testing.T) {
	const ttl = 2

	var mu sync.Mutex
	validUntil := make(map[int64]time.Time) // by lease
	var last int64                          // lease that took the key last
	var lastAt time.Time
	handovers := 0

	c := newLeaseCluster(t, func(lease int64) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		for other, until := range validUntil {
			if other != lease && now.Before(until) {
				t.Errorf("lease %d got the key %v before lease %d had to give it up",
					lease, until.Sub(now), other)
			}
		}
		last, lastAt = lease, now
		handovers++
	})
	c.leader(1, 2, 3)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var lost atomic.Int64
	for client := int64(1); client <= 3; client++ {
		client := client
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := int64(1); ctx.Err() == nil; round++ {
				lease := client*1000 + round
				sent := time.Now()
				if !c.submit(leaseEntry{Type: "lease_grant", LeaseID: lease, TTL: ttl}) {
					continue
				}
				// Keep the lease and try to take the key; once it has held
				// it for a while, give up without a word.
				until := sent.Add(ttl * time.Second)
				keeps := 0
				for ctx.Err() == nil && keeps < 6 {
					mu.Lock()
					holds := last == lease
					if holds {
						keeps++
						if until.After(validUntil[lease]) {
							validUntil[lease] = until
						}
					} else if !lastAt.IsZero() && validUntil[lease] != (time.Time{}) &&
						lastAt.Before(validUntil[lease]) {
						t.Errorf("lease %d took the key from lease %d", last, lease)
					}
					mu.Unlock()
					if !holds {
						c.submit(leaseEntry{Type: "take", LeaseID: lease})
					}

					time.Sleep(100 * time.Millisecond)
					sent := time.Now()
					got, err := c.keep(lease)
					if err != nil {
						continue
					}
					if got == 0 {
						if sent.Before(until) {
							t.Errorf("lease %d was gone %v before its end", lease, until.Sub(sent))
						}
						lost.Add(1)
						break
					}
					until = sent.Add(ttl * time.Second)
				}
			}
		}()
	}

	// Cut off the leader for longer than an election takes, over and over.
	// A new leader gives every lease its full time again, so the next change
	// has to wait now and then until the key has moved on.
	deadline := time.Now().Add(60 * time.Second)
	for changes := 0; time.Now().Before(deadline); changes++ {
		mu.Lock()
		before := handovers
		done := handovers >= 4 && changes >= 8
		mu.Unlock()
		if done || t.Failed() {
			break
		}
		leader := c.leader(1, 2, 3)
		c.isolate(leader, true)
		time.Sleep(600 * time.Millisecond)
		c.isolate(leader, false)
		time.Sleep(600 * time.Millisecond)
		if changes%2 == 0 {
			continue
		}
		for end := time.Now().Add(3 * ttl * time.Second); time.Now().Before(end); {
			mu.Lock()
			moved := handovers > before
			mu.Unlock()
			if moved {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	cancel()
	wg.Wait()

	mu.Lock()
	n := handovers
	mu.Unlock()
	if n < 4 {
		t.Errorf("the key changed hands only %d times", n)
	}
	t.Logf("the key changed hands %d times, %d leases expired while in use", n, lost.Load())
	c.sameRemovals()
}
