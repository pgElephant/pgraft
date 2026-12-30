package main

// The endpoints of etcd's JSON gateway.  Each reads its message and leaves the
// work to a function that the gRPC service (client_grpc_etcd.go) calls too.
//
// Reads are linearizable unless the client asks for a serializable one: raft
// says how far the store has to be, and the worker reads once it is.  Every
// write, and every transaction, is a raft entry (client_write.go).

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sort"
	"time"
)

// etcdAPIVersion is the etcd release whose gateway this is.  Clients pick the
// path prefix and what they use by it.
const etcdAPIVersion = "3.5.0"

// apiPrefixes are the prefixes every endpoint is served under.
var apiPrefixes = []string{"/v3", "/v3beta", "/v3alpha"}

// raftSide is what the server needs of raft and of the cluster.
type raftSide interface {
	status() (self, leader, term uint64)
	progress() (commit, applied uint64)
	readIndex(ctx context.Context) (uint64, error)
	write(ctx context.Context, members []byte) ([]byte, error)
	askLease(ctx context.Context, id int64, keepAlive bool) (int64, error)
	members() []clusterMemberView
	revision() int64
}

type liveRaft struct{}

func (liveRaft) status() (self, leader, term uint64) { return raftLeadership() }

func (liveRaft) progress() (commit, applied uint64) {
	if node, ok := liveNode(); ok {
		commit = node.Status().Commit
	}
	return commit, storePosition()
}

func (liveRaft) readIndex(ctx context.Context) (uint64, error) {
	if _, ok := liveNode(); !ok {
		return 0, errStopped
	}
	return readIndexes.readIndex(ctx)
}

func (liveRaft) write(ctx context.Context, members []byte) ([]byte, error) {
	return clientWriter.do(ctx, members)
}

func (liveRaft) askLease(ctx context.Context, id int64, keepAlive bool) (int64, error) {
	return clientLeases.ask(ctx, id, keepAlive)
}

func (liveRaft) members() []clusterMemberView { return currentMembers() }

func (liveRaft) revision() int64 { return storeRevision() }

var (
	errAuthNotEnabled = &apiError{code: codeFailedPrecondition, message: "etcdserver: authentication is not enabled"}
	// Unavailable, so that clients turn to another member.
	errNotCaughtUp = &apiError{code: codeUnavailable, message: "pgraft: this member has not caught up with the cluster since its start"}
	errAuthFailed  = invalid("etcdserver: authentication failed, invalid user ID or password")
)

func (s *clientServer) etcdRoutes() []clientRoute {
	routes := []clientRoute{{method: http.MethodGet, path: "/version", public: true, handle: s.serveVersion}}
	for _, prefix := range apiPrefixes {
		post := func(path string, handle clientHandler) {
			routes = append(routes, clientRoute{method: http.MethodPost, path: prefix + path, handle: handle, usesStore: true})
		}
		post("/kv/range", s.serveRange)
		post("/kv/put", s.servePut)
		post("/kv/deleterange", s.serveDeleteRange)
		post("/kv/txn", s.serveTxn)
		post("/lease/grant", s.serveLeaseGrant)
		for _, lease := range []string{"/lease", "/kv/lease"} {
			post(lease+"/revoke", s.serveLeaseRevoke)
			post(lease+"/timetolive", s.serveLeaseTimeToLive)
			post(lease+"/leases", s.serveLeases)
		}
		routes = append(routes,
			clientRoute{method: http.MethodPost, path: prefix + "/cluster/member/list", handle: s.serveMemberList},
			clientRoute{method: http.MethodPost, path: prefix + "/maintenance/status", handle: s.serveStatus},
			clientRoute{method: http.MethodPost, path: prefix + "/auth/authenticate", public: true, handle: s.serveAuthenticate},
			clientRoute{method: http.MethodPost, path: prefix + "/auth/status", handle: s.serveAuthStatus},
			clientRoute{method: http.MethodPost, path: prefix + "/lease/keepalive", stream: s.serveLeaseKeepAlive, usesStore: true},
			clientRoute{method: http.MethodPost, path: prefix + "/watch", stream: s.serveWatch, usesStore: true})
	}
	return routes
}

func (s *clientServer) serveVersion(context.Context, *clientRequest) (any, error) {
	return struct {
		Server  string `json:"etcdserver"`
		Cluster string `json:"etcdcluster"`
	}{etcdAPIVersion, etcdAPIVersion}, nil
}

func (s *clientServer) serveAuthenticate(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	name, password := m.string("name"), m.string("password")
	if *m.err != nil {
		return nil, *m.err
	}
	return s.login(ctx, name, password)
}

type loginResponse struct {
	Header *responseHeader `json:"header"`
	Token  string          `json:"token"`
}

func (s *clientServer) login(ctx context.Context, name, password string) (*loginResponse, error) {
	token, err := s.authenticateUser(ctx, name, password)
	if err != nil {
		return nil, err
	}
	return &loginResponse{s.header(nil), token}, nil
}

type authStatusResponse struct {
	Header   *responseHeader `json:"header"`
	Enabled  bool            `json:"enabled,omitempty"`
	Revision int64           `json:"authRevision,string,omitempty"`
}

// authStatus says whether clients can log in, be it as users of a file or of
// the store, and how often the users and roles of the store have changed.  It
// is what this member knows, without asking the others.
func (s *clientServer) authStatus() *authStatusResponse {
	return &authStatusResponse{s.header(nil), s.cfg.auth.passwords(), s.cfg.auth.storeState().revision}
}

func (s *clientServer) serveAuthStatus(context.Context, *clientRequest) (any, error) {
	return s.authStatus(), nil
}

// header fills in the header of an answer.  revision is nil in the answers
// that etcd gives without one.
func (s *clientServer) header(revision *int64) *responseHeader {
	self, _, term := s.raft.status()
	return &responseHeader{ClusterID: s.clusterID.Load(), MemberID: self, Revision: revision, RaftTerm: term}
}

// catchUpRetryDelay is the pause between two attempts to catch up.
const catchUpRetryDelay = 100 * time.Millisecond

// catchUp opens the store to clients once it has reached a raft index that
// the leader has confirmed since this start, and this node knows the cluster
// ID.  Until then the store is as the last run left it, or empty, and a
// serializable read would show that.  Later on such reads may lag behind, as
// in etcd, but do not go back in time.
func (s *clientServer) catchUp() {
	for {
		// This waits for a leader if there is none.
		index, err := s.raft.readIndex(s.ctx)
		for err == nil {
			// The worker answers when it has applied that index.
			var st storeStatus
			if st, err = s.storeStatus(s.ctx, index); err == nil && st.clusterID != 0 {
				s.clusterID.Store(uint64(st.clusterID))
				s.caughtUp.Store(true)
				logInfo("the client port serves the store, which has reached raft index %d", index)
				return
			}
			if !pause(s.ctx, catchUpRetryDelay) {
				return
			}
		}
		if !pause(s.ctx, catchUpRetryDelay) {
			return
		}
	}
}

// readPoint returns the raft index the store has to reach for a read.
func (s *clientServer) readPoint(ctx context.Context, serializable bool) (uint64, error) {
	if serializable {
		return 0, nil
	}
	index, err := s.raft.readIndex(ctx)
	if err == nil {
		return index, nil
	}
	if ctx.Err() != nil {
		err = noLeaderOr(s.raft.status, contextError(ctx))
	} else if errors.Is(err, errStopped) {
		err = errServerStopped
	}
	return 0, err
}

// storeError turns an error of the worker into the client's.
func storeError(err error) error {
	var e *workerError
	if errors.As(err, &e) {
		switch e.status {
		case workerCompacted:
			return errCompacted
		case workerFuture:
			return errFutureRevision
		case workerNoSpace:
			return errNoSpace
		case workerNoLease:
			return errLeaseNotFound
		case workerLeaseExists:
			return errLeaseExists
		case workerDenied:
			return errPermissionDenied
		case workerTooLarge:
			// The message says whether a write was carried out.
			return &apiError{code: codeResourceExhausted, message: "pgraft: " + e.message}
		}
		if refused := authErrors[e.status-workerAuth]; refused != nil {
			return refused
		}
	}
	return err
}

// processed says whether the answer has to be worked out here from all the
// entries of the range, because the store cannot sort or filter.
func (r *rangeRequest) processed() bool {
	return r.sortOrder != sortNone || r.sortTarget != sortByKey ||
		r.minMod != 0 || r.maxMod != 0 || r.minCreate != 0 || r.maxCreate != 0
}

// storeLimits returns the limit and keys_only to read the store with.
func (r *rangeRequest) storeLimits() (limit int64, keysOnly bool) {
	if !r.processed() {
		limit = max(r.limit, 0)
	}
	return limit, r.keysOnly && r.sortTarget != sortByValue
}

// finish filters, sorts and limits what the store returned, as etcd does.
func (r *rangeRequest) finish(e storeEntries) *rangeResponse {
	resp := &rangeResponse{KVs: e.kvs, More: e.more, Count: e.count}
	if !r.processed() || r.countOnly {
		return resp
	}
	kvs := make([]keyValue, 0, len(e.kvs))
	for _, kv := range e.kvs {
		if (r.minMod != 0 && kv.ModRevision < r.minMod) || (r.maxMod != 0 && kv.ModRevision > r.maxMod) ||
			(r.minCreate != 0 && kv.CreateRevision < r.minCreate) || (r.maxCreate != 0 && kv.CreateRevision > r.maxCreate) {
			continue
		}
		kvs = append(kvs, kv)
	}

	less := func(a, b *keyValue) bool {
		switch r.sortTarget {
		case sortByVersion:
			return a.Version < b.Version
		case sortByCreate:
			return a.CreateRevision < b.CreateRevision
		case sortByMod:
			return a.ModRevision < b.ModRevision
		case sortByValue:
			return bytes.Compare(a.Value, b.Value) < 0
		}
		return bytes.Compare(a.Key, b.Key) < 0
	}
	// By another target than the key, no order means ascending.
	sort.SliceStable(kvs, func(i, j int) bool {
		if r.sortOrder == sortDescend {
			return less(&kvs[j], &kvs[i])
		}
		return less(&kvs[i], &kvs[j])
	})
	if r.limit > 0 && int64(len(kvs)) > r.limit {
		kvs, resp.More = kvs[:r.limit], true
	}
	if r.keysOnly {
		for i := range kvs {
			kvs[i].Value = nil
		}
	}
	resp.KVs = kvs
	return resp
}

func (s *clientServer) serveRange(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	r := m.rangeRequest()
	if *m.err != nil {
		return nil, *m.err
	}
	return s.readRange(ctx, req.user, r)
}

func (s *clientServer) readRange(ctx context.Context, user string, r *rangeRequest) (*rangeResponse, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	access := s.cfg.auth.accessOf(user)
	if err := access.checkRead(r.keySpan); err != nil {
		return nil, err
	}

	after, err := s.readPoint(ctx, r.serializable)
	if err != nil {
		return nil, err
	}
	limit, keysOnly := r.storeLimits()
	payload := appendInt(nil, limit)
	payload = appendInt(payload, max(r.revision, 0))
	payload = appendBool(payload, keysOnly)
	payload = appendBool(payload, r.countOnly)
	data, err := s.queue.do(ctx, workerReqRange, appendSpan(payload, r.keySpan), after)
	if err != nil {
		return nil, storeError(err)
	}
	err = s.stillAllowed(ctx, access, func(now clientAccess) error { return now.checkRead(r.keySpan) })
	if err != nil {
		return nil, err
	}
	answer := answerReader{data: data}
	revision := answer.int()
	resp := r.finish(answer.entries())
	if answer.err != nil {
		return nil, answer.err
	}
	resp.Header = s.header(&revision)
	return resp, nil
}

// carryOut puts a transaction through raft and returns what it did.  access is
// what the client may do.  Its leases are checked against it on the way.
func (s *clientServer) carryOut(ctx context.Context, access clientAccess, r *txnRequest) (*storeOutcome, error) {
	data, err := s.writeAs(ctx, access, func(access clientAccess) ([]byte, error) {
		if err := access.checkTxn(r); err != nil {
			return nil, err
		}
		if err := checkLongKeys(r.longestKey(), access, membersLacking); err != nil {
			return nil, err
		}
		return encodeTxn(r, access)
	})
	if err != nil {
		return nil, err
	}
	return parseOutcome(data)
}

// single carries out one operation as a transaction and returns its response.
func (s *clientServer) single(ctx context.Context, access clientAccess, op txnOperation) (*opResponse, *responseHeader, error) {
	r := &txnRequest{success: []txnOperation{op}}
	out, err := s.carryOut(ctx, access, r)
	if err != nil {
		return nil, nil, err
	}
	responses, err := buildResponses(r, out)
	if err != nil {
		return nil, nil, err
	}
	return &responses[0], s.header(&out.revision), nil
}

func (s *clientServer) servePut(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	r := m.putRequest()
	if *m.err != nil {
		return nil, *m.err
	}
	return s.put(ctx, req.user, r)
}

func (s *clientServer) put(ctx context.Context, user string, r *putRequest) (*putResponse, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	access := s.cfg.auth.accessOf(user)
	if err := access.checkPut(r); err != nil {
		return nil, err
	}
	resp, header, err := s.single(ctx, access, txnOperation{put: r})
	if err != nil {
		return nil, err
	}
	resp.Put.Header = header
	return resp.Put, nil
}

func (s *clientServer) serveDeleteRange(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	r := m.deleteRequest()
	if *m.err != nil {
		return nil, *m.err
	}
	return s.deleteRange(ctx, req.user, r)
}

func (s *clientServer) deleteRange(ctx context.Context, user string, r *deleteRequest) (*deleteResponse, error) {
	op := txnOperation{delete: r}
	if err := op.check(maxTxnOps); err != nil {
		return nil, err
	}
	access := s.cfg.auth.accessOf(user)
	if err := access.checkDelete(r); err != nil {
		return nil, err
	}
	resp, header, err := s.single(ctx, access, op)
	if err != nil {
		return nil, err
	}
	resp.Delete.Header = header
	return resp.Delete, nil
}

func (s *clientServer) serveTxn(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	r := m.txnRequest(1, maxTxnOps)
	if *m.err != nil {
		return nil, *m.err
	}
	return s.txn(ctx, req.user, r)
}

func (s *clientServer) txn(ctx context.Context, user string, r *txnRequest) (*txnResponse, error) {
	if err := r.check(maxTxnOps); err != nil {
		return nil, err
	}
	for _, branch := range [][]txnOperation{r.success, r.failure} {
		if _, _, err := checkDuplicates(branch); err != nil {
			return nil, err
		}
	}
	access := s.cfg.auth.accessOf(user)
	if err := access.checkTxn(r); err != nil {
		return nil, err
	}
	out, err := s.carryOut(ctx, access, r)
	if err != nil {
		return nil, err
	}
	responses, err := buildResponses(r, out)
	if err != nil {
		return nil, err
	}
	return &txnResponse{Header: s.header(&out.revision), Succeeded: out.succeeded, Responses: responses}, nil
}

var errOutcomeMismatch = errors.New("the outcome of a transaction does not fit the transaction")

// buildResponses gives the outcome of a transaction the form of its answer.
func buildResponses(r *txnRequest, out *storeOutcome) ([]opResponse, error) {
	rest := out.responses
	responses, err := buildBranch(r, out.succeeded, out.revision, &rest)
	if err == nil && len(rest) > 0 {
		err = errOutcomeMismatch
	}
	return responses, err
}

func buildBranch(r *txnRequest, succeeded bool, revision int64, rest *[]storeResponse) ([]opResponse, error) {
	ops := r.failure
	if succeeded {
		ops = r.success
	}
	header := func() *responseHeader { return &responseHeader{Revision: &revision} }
	var out []opResponse
	for _, op := range ops {
		if len(*rest) == 0 {
			return nil, errOutcomeMismatch
		}
		got := (*rest)[0]
		*rest = (*rest)[1:]
		var resp opResponse
		switch {
		case op.read != nil && got.kind == storeRange:
			resp.Range = op.read.finish(got.entries)
			resp.Range.Header = header()
		case op.put != nil && got.kind == storePut:
			resp.Put = &putResponse{Header: header()}
			if op.put.prevKV && len(got.entries.kvs) > 0 {
				resp.Put.PrevKV = &got.entries.kvs[0]
			}
		case op.delete != nil && got.kind == storeDelete:
			resp.Delete = &deleteResponse{Header: header(), Deleted: got.deleted}
			if op.delete.prevKV {
				resp.Delete.PrevKVs = got.entries.kvs
			}
		case op.txn != nil && got.kind == storeTxn:
			nested, err := buildBranch(op.txn, got.succeeded, revision, rest)
			if err != nil {
				return nil, err
			}
			resp.Txn = &txnResponse{Header: &responseHeader{}, Succeeded: got.succeeded, Responses: nested}
		default:
			return nil, errOutcomeMismatch
		}
		out = append(out, resp)
	}
	return out, nil
}

func (s *clientServer) serveMemberList(ctx context.Context, req *clientRequest) (any, error) {
	m, err := decodeMessage(req.body)
	if err != nil {
		return nil, err
	}
	linearizable := m.bool("linearizable")
	if *m.err != nil {
		return nil, *m.err
	}
	return s.memberList(ctx, linearizable)
}

type memberResponse struct {
	ID         uint64   `json:"ID,string,omitempty"`
	Name       string   `json:"name,omitempty"`
	PeerURLs   []string `json:"peerURLs,omitempty"`
	ClientURLs []string `json:"clientURLs,omitempty"`
	IsLearner  bool     `json:"isLearner,omitempty"`
}

type memberListResponse struct {
	Header  *responseHeader  `json:"header"`
	Members []memberResponse `json:"members,omitempty"`
}

func (s *clientServer) memberList(ctx context.Context, linearizable bool) (*memberListResponse, error) {
	if linearizable {
		// The configuration changes as entries are applied, so an answer
		// after this one has every change confirmed before the request.
		after, err := s.readPoint(ctx, false)
		if err != nil {
			return nil, err
		}
		if _, err := s.queue.do(ctx, workerReqHealth, nil, after); err != nil {
			return nil, storeError(err)
		}
	}

	resp := &memberListResponse{Header: s.header(nil)}
	for _, v := range s.raft.members() {
		e := memberResponse{ID: v.id, Name: v.name, ClientURLs: v.clientURLs, IsLearner: v.learner}
		if v.peerURL != "" {
			e.PeerURLs = []string{v.peerURL}
		}
		resp.Members = append(resp.Members, e)
	}
	return resp, nil
}

// storeStatus is what the worker says about a store that has reached a raft
// index.
type storeStatus struct {
	revision, clusterID, totalBytes int64
}

func (s *clientServer) storeStatus(ctx context.Context, after uint64) (storeStatus, error) {
	data, err := s.queue.do(ctx, workerReqStatus, nil, after)
	if err != nil {
		return storeStatus{}, err
	}
	r := answerReader{data: data}
	st := storeStatus{revision: r.int(), clusterID: r.int(), totalBytes: r.int()}
	return st, r.err
}

func (s *clientServer) serveStatus(ctx context.Context, _ *clientRequest) (any, error) {
	return s.memberStatus(ctx)
}

type statusResponse struct {
	Header    *responseHeader `json:"header"`
	Version   string          `json:"version"`
	DBSize    int64           `json:"dbSize,string,omitempty"`
	Leader    uint64          `json:"leader,string,omitempty"`
	RaftIndex uint64          `json:"raftIndex,string,omitempty"`
	RaftTerm  uint64          `json:"raftTerm,string,omitempty"`
	Applied   uint64          `json:"raftAppliedIndex,string,omitempty"`
	Errors    []string        `json:"errors,omitempty"`
	DBInUse   int64           `json:"dbSizeInUse,string,omitempty"`
	IsLearner bool            `json:"isLearner,omitempty"`
}

func (s *clientServer) memberStatus(ctx context.Context) (*statusResponse, error) {
	st, err := s.storeStatus(ctx, 0)
	if err != nil {
		return nil, err
	}
	self, leader, term := s.raft.status()
	commit, applied := s.raft.progress()
	resp := &statusResponse{Header: s.header(&st.revision), Version: etcdAPIVersion, DBSize: st.totalBytes, Leader: leader,
		RaftIndex: commit, RaftTerm: term, Applied: applied, DBInUse: st.totalBytes}
	if leader == 0 {
		resp.Errors = []string{errNoLeader.message}
	}
	for _, m := range s.raft.members() {
		if m.id == self {
			resp.IsLearner = m.learner
		}
	}
	return resp, nil
}
