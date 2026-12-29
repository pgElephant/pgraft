package main

// The lease endpoints.
//
// Granting and revoking a lease are raft entries like any write.  Only the
// leader knows how much of a lease is left (lease.go), so keepalives, and
// questions about the time left, go to it; asking twice does no harm, so
// what gets no answer is asked again.

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

const (
	// maxLeaseTTL is PGRAFT_KV_MAX_LEASE_TTL, which is etcd's limit.
	maxLeaseTTL = 9000000000

	// leaseAskInterval is how long the leader has to answer before it is
	// asked again.
	leaseAskInterval = time.Second
)

var (
	errLeaseTTLTooLarge = &apiError{code: codeOutOfRange, message: "etcdserver: too large lease TTL"}
	errLeaseExists      = &apiError{code: codeFailedPrecondition, message: "etcdserver: lease already exists"}
)

// leaseQuestion is a keepalive of a lease or a question about its time left,
// as sent to the leader, and leaseAnswer what comes back.
type leaseQuestion struct {
	ID        uint64 `json:"id"`
	Lease     int64  `json:"lease"`
	KeepAlive bool   `json:"keep_alive,omitempty"`
}

type leaseAnswer struct {
	ID          uint64 `json:"id"`
	Seconds     int64  `json:"seconds,omitempty"`
	NotLeader   bool   `json:"not_leader,omitempty"`
	Unconfirmed bool   `json:"unconfirmed,omitempty"`
}

func (a leaseAnswer) result() (int64, error) {
	switch {
	case a.NotLeader:
		return 0, errLeaseNotLeader
	case a.Unconfirmed:
		return 0, errLeaseUnconfirmed
	}
	return a.Seconds, nil
}

// answerLease answers a question on the leader.
func answerLease(ctx context.Context, q leaseQuestion) leaseAnswer {
	var err error
	a := leaseAnswer{ID: q.ID}
	if q.KeepAlive {
		a.Seconds, err = leases.keepAlive(ctx, q.Lease)
	} else {
		a.Seconds, err = leases.confirmedRemaining(ctx, q.Lease)
	}
	a.NotLeader = errors.Is(err, errLeaseNotLeader)
	a.Unconfirmed = err != nil && !a.NotLeader
	return a
}

// leaseAsker holds the questions this node has asked the leader.
type leaseAsker struct {
	mu      sync.Mutex
	lastID  uint64
	waiting map[uint64]chan leaseAnswer // each has room for the one answer

	// The other nodes, replaced in tests.
	status func() (self, leader, term uint64)
	local  func(context.Context, leaseQuestion) leaseAnswer
	send   func(leader uint64, q leaseQuestion) error
}

func newLeaseAsker() *leaseAsker {
	return &leaseAsker{waiting: make(map[uint64]chan leaseAnswer),
		status: raftLeadership, local: answerLease, send: sendLeaseQuestion}
}

var clientLeases = newLeaseAsker()

// ask has the leader, wherever it is, answer a question.
func (l *leaseAsker) ask(ctx context.Context, lease int64, keepAlive bool) (int64, error) {
	for {
		self, leader, _ := l.status()
		q := leaseQuestion{Lease: lease, KeepAlive: keepAlive}
		value, err := int64(0), errLeaseNotLeader
		if leader == self && leader != 0 {
			value, err = l.local(ctx, q).result()
		} else if leader != 0 {
			value, err = l.askPeer(ctx, leader, q)
		}
		if err == nil {
			return value, nil
		}
		// Without a confirmation it is not known whether the lease lives on.
		if errors.Is(err, errLeaseUnconfirmed) || !pause(ctx, writeRetryDelay) {
			return 0, noLeaderOr(l.status, errRequestTimeout)
		}
	}
}

func (l *leaseAsker) askPeer(ctx context.Context, leader uint64, q leaseQuestion) (int64, error) {
	answer := make(chan leaseAnswer, 1)
	l.mu.Lock()
	l.lastID++
	q.ID = l.lastID
	l.waiting[q.ID] = answer
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.waiting, q.ID)
		l.mu.Unlock()
	}()

	if l.send(leader, q) != nil {
		return 0, errLeaseNotLeader
	}
	ctx, cancel := context.WithTimeout(ctx, leaseAskInterval)
	defer cancel()
	select {
	case a := <-answer:
		return a.result()
	case <-ctx.Done():
		return 0, errLeaseNotLeader // ask again, perhaps another node
	}
}

func (l *leaseAsker) answered(a leaseAnswer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if answer := l.waiting[a.ID]; answer != nil {
		answer <- a
		delete(l.waiting, a.ID)
	}
}

// The entries of a grant and a revoke, which pgraft_json.c reads.
type leaseChange struct {
	Type         string  `json:"type"`
	LeaseID      int64   `json:"lease_id"`
	TTL          int64   `json:"ttl,omitempty"`
	KeyPrefix    *string `json:"key_prefix,omitempty"`
	KeyPrefixB64 []byte  `json:"key_prefix_b64,omitempty"`
	entryAuth
}

// changeLease puts a grant or a revoke through raft for a client.
func (s *clientServer) changeLease(ctx context.Context, access clientAccess, e leaseChange) error {
	_, err := s.writeAs(ctx, access, func(access clientAccess) ([]byte, error) {
		if access.readOnly {
			return nil, errPermissionDenied
		}
		// The prefix of the client goes into the entry.
		if err := checkLongKeys(0, access, membersLacking); err != nil {
			return nil, err
		}
		e.KeyPrefix, e.KeyPrefixB64 = access.entryPrefix()
		e.entryAuth = access.entryAuth()
		return json.Marshal(e)
	})
	return err
}

// randomID draws an ID for a lease: positive, and hard to guess.
func randomID() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return int64(binary.BigEndian.Uint64(b[:])>>1) | 1
}

func (s *clientServer) currentHeader() *responseHeader {
	revision := s.raft.revision()
	return s.header(&revision)
}

func (s *clientServer) serveLeaseGrant(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	id, ttl := m.int("ID"), m.int("TTL")
	if *m.err != nil {
		return nil, *m.err
	}
	return s.grantLease(ctx, req.user, id, ttl)
}

type leaseGrantResponse struct {
	Header *responseHeader `json:"header"`
	ID     int64           `json:"ID,string"`
	TTL    int64           `json:"TTL,string"`
}

func (s *clientServer) grantLease(ctx context.Context, user string, id, ttl int64) (*leaseGrantResponse, error) {
	access := s.cfg.auth.accessOf(user)
	switch {
	case access.readOnly:
		return nil, errPermissionDenied
	case ttl > maxLeaseTTL:
		return nil, errLeaseTTLTooLarge
	case id < 0:
		return nil, invalid("pgraft: a lease ID must be positive")
	}
	ttl = max(ttl, 1) // etcd, too, raises a time to live that is too short
	drawn := id == 0
	for {
		if drawn {
			id = randomID()
		}
		err := s.changeLease(ctx, access, leaseChange{Type: "lease_grant", LeaseID: id, TTL: ttl})
		if drawn && err == errLeaseExists {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &leaseGrantResponse{s.currentHeader(), id, ttl}, nil
	}
}

func (s *clientServer) serveLeaseRevoke(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	id := m.int("ID")
	if *m.err != nil {
		return nil, *m.err
	}
	return s.revokeLease(ctx, req.user, id)
}

type leaseRevokeResponse struct {
	Header *responseHeader `json:"header"`
}

// revokeLease revokes a lease, which deletes its keys.  Whether the client may
// delete them is decided where the entry is applied, as keys may still be
// attached until then.
func (s *clientServer) revokeLease(ctx context.Context, user string, id int64) (*leaseRevokeResponse, error) {
	access := s.cfg.auth.accessOf(user)
	if access.readOnly {
		return nil, errPermissionDenied
	}
	if id <= 0 {
		return nil, errLeaseNotFound
	}
	if err := s.changeLease(ctx, access, leaseChange{Type: "lease_revoke", LeaseID: id}); err != nil {
		return nil, err
	}
	return &leaseRevokeResponse{s.currentHeader()}, nil
}

// storedLease is a lease as the store has it.
type storedLease struct {
	revision int64
	granted  int64
	prefix   []byte // of the client it was granted for
	keys     [][]byte
}

// readLease reads a lease from a store that has reached a raft index, or
// returns nil if there is no such lease.
func (s *clientServer) readLease(ctx context.Context, id int64, after uint64) (*storedLease, error) {
	data, err := s.queue.do(ctx, workerReqLease, appendInt(nil, id), after)
	if err = storeError(err); err == errLeaseNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r := answerReader{data: data}
	l := &storedLease{revision: r.int(), granted: r.int()}
	l.prefix = r.take(r.count())
	for n := r.count(); n > 0 && r.err == nil; n-- {
		l.keys = append(l.keys, r.take(r.count()))
	}
	return l, r.err
}

// coversKeys says whether the client may see every key of a lease.
func (a clientAccess) coversKeys(l *storedLease) bool {
	for _, key := range l.keys {
		if a.checkRead(keySpan{key: key}) != nil {
			return false
		}
	}
	return true
}

func (s *clientServer) serveLeaseTimeToLive(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	id, keys := m.int("ID"), m.bool("keys")
	if *m.err != nil {
		return nil, *m.err
	}
	return s.leaseTimeToLive(ctx, req.user, id, keys)
}

type leaseTimeToLiveResponse struct {
	Header  *responseHeader `json:"header"`
	ID      int64           `json:"ID,string,omitempty"`
	TTL     int64           `json:"TTL,string,omitempty"`
	Granted int64           `json:"grantedTTL,string,omitempty"`
	Keys    [][]byte        `json:"keys,omitempty"`
}

// leaseTimeToLive tells how much of a lease is left, -1 for a lease that does
// not exist.
func (s *clientServer) leaseTimeToLive(ctx context.Context, user string, id int64, keys bool) (*leaseTimeToLiveResponse, error) {
	resp := &leaseTimeToLiveResponse{ID: id, TTL: -1}

	// The time first: it must not be that of a lease granted later under the
	// same ID.
	left, err := s.raft.askLease(ctx, id, false)
	if err != nil {
		return nil, err
	}
	after, err := s.readPoint(ctx, false)
	if err != nil {
		return nil, err
	}
	l, err := s.readLease(ctx, id, after)
	if err != nil {
		return nil, err
	}
	access := s.cfg.auth.accessOf(user)
	if err := checkLogin(ctx, access); err != nil {
		return nil, err
	}
	if l != nil && !access.mayUse(l) {
		return nil, errPermissionDenied
	}
	if l != nil && left >= 0 {
		if keys {
			if !access.coversKeys(l) {
				return nil, errPermissionDenied
			}
			resp.Keys = l.keys
		}
		resp.TTL, resp.Granted = left, l.granted
	}
	resp.Header = s.currentHeader()
	return resp, nil
}

func (s *clientServer) serveLeases(ctx context.Context, req *clientRequest) (any, error) {
	return s.listLeases(ctx, req.user)
}

type leaseID struct {
	ID int64 `json:"ID,string"`
}

type leasesResponse struct {
	Header *responseHeader `json:"header"`
	Leases []leaseID       `json:"leases,omitempty"`
}

// listLeases lists the leases the client may use.
func (s *clientServer) listLeases(ctx context.Context, user string) (*leasesResponse, error) {
	after, err := s.readPoint(ctx, false)
	if err != nil {
		return nil, err
	}
	access := s.cfg.auth.accessOf(user)
	payload := appendString(nil, access.prefix)
	if user := access.entryAuth().User; user != "" {
		payload = appendString(payload, []byte(user))
	}
	data, err := s.queue.do(ctx, workerReqLeases, payload, after)
	if err != nil {
		return nil, storeError(err)
	}
	// The worker went by the roles as they are now, but not by the kind of
	// client this has become.
	err = s.stillAllowed(ctx, access, func(now clientAccess) error {
		if now.entryAuth().User != access.entryAuth().User || string(now.prefix) != string(access.prefix) {
			return errPermissionDenied
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	r := answerReader{data: data}
	revision := r.int()
	resp := &leasesResponse{Header: s.header(&revision)}
	for n := r.count(); n > 0 && r.err == nil; n-- {
		resp.Leases = append(resp.Leases, leaseID{r.int()})
	}
	return resp, r.err
}

// serveLeaseKeepAlive answers each message of the request with one of its own.
// The time to live is absent in the answer about a lease that is gone, as in
// etcd.
func (s *clientServer) serveLeaseKeepAlive(ctx context.Context, st *clientStream) error {
	for msg := range st.messages {
		m, err := decodeMessage(msg)
		if err != nil {
			return err
		}
		id := m.int("ID")
		if *m.err != nil {
			return *m.err
		}
		ttl, err := s.keepAlive(ctx, st.user, id)
		if err != nil {
			return err
		}
		type answer struct {
			Header *responseHeader `json:"header"`
			ID     int64           `json:"ID,string,omitempty"`
			TTL    int64           `json:"TTL,string,omitempty"`
		}
		if err := st.send(struct {
			Result answer `json:"result"`
		}{answer{s.currentHeader(), id, ttl}}); err != nil {
			return err
		}
	}
	return nil
}

func (s *clientServer) keepAlive(ctx context.Context, user string, id int64) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.requestTimeout)
	defer cancel()

	// Keeping a lease alive keeps its keys, so it counts as a write.  Keys
	// of others do not matter here: a client with a shorter prefix that
	// attached some must not be able to take the lease from its owner.
	access := s.cfg.auth.accessOf(user)
	if err := checkLogin(ctx, access); err != nil {
		return 0, err
	}
	if access.readOnly {
		return 0, errPermissionDenied
	}
	if len(access.prefix) > 0 || (access.rights != nil && !access.rights.all) {
		after, err := s.readPoint(ctx, false)
		if err != nil {
			return 0, err
		}
		l, err := s.readLease(ctx, id, after)
		if err != nil {
			return 0, err
		}
		if l != nil && !access.mayUse(l) {
			return 0, errPermissionDenied
		}
	}
	return s.raft.askLease(ctx, id, true)
}
