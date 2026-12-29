package main

// The gRPC services of etcd, KV, Watch, Lease, Cluster, Maintenance and Auth.
//
// Each call turns its message into the same request the JSON API makes of its
// own, has the same function answer it and turns the answer into a message.
// What a service lacks here is answered by the Unimplemented server embedded
// in it, with the code Unimplemented.

import (
	"context"
	"errors"

	"go.etcd.io/etcd/api/v3/authpb"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protowire"
)

// grpcMethod says what a call may do without.  The zero value, which stands
// for every call not listed, needs authentication and the store.
type grpcMethod struct {
	public  bool // answered without authentication
	anytime bool // answered before the store has caught up
}

var grpcMethods = map[string]grpcMethod{
	"/etcdserverpb.Auth/Authenticate":  {public: true, anytime: true},
	"/etcdserverpb.Auth/AuthStatus":    {anytime: true},
	"/etcdserverpb.Cluster/MemberList": {anytime: true},
	"/etcdserverpb.Maintenance/Status": {anytime: true},
}

func (s *clientServer) registerGRPC(server *grpc.Server) {
	etcdserverpb.RegisterKVServer(server, &grpcKV{s: s})
	etcdserverpb.RegisterWatchServer(server, &grpcWatch{s: s})
	etcdserverpb.RegisterLeaseServer(server, &grpcLease{s: s})
	etcdserverpb.RegisterClusterServer(server, &grpcCluster{s: s})
	etcdserverpb.RegisterMaintenanceServer(server, &grpcMaintenance{s: s})
	etcdserverpb.RegisterAuthServer(server, &grpcAuth{s: s})
}

// grpcUser returns the name of the client that made a call.
func grpcUser(ctx context.Context) string {
	return ctx.Value(grpcCallKey{}).(*grpcCall).login.user
}

// Requests.

func spanOf(key, end []byte) keySpan { return keySpan{key: key, end: end} }

var errInvalidSort = invalid("etcdserver: invalid sort option")

func rangeOf(m *etcdserverpb.RangeRequest) (*rangeRequest, error) {
	r := &rangeRequest{
		keySpan:      spanOf(m.GetKey(), m.GetRangeEnd()),
		limit:        m.GetLimit(),
		revision:     m.GetRevision(),
		sortOrder:    int(m.GetSortOrder()),
		sortTarget:   int(m.GetSortTarget()),
		serializable: m.GetSerializable(),
		keysOnly:     m.GetKeysOnly(),
		countOnly:    m.GetCountOnly(),
		minMod:       m.GetMinModRevision(),
		maxMod:       m.GetMaxModRevision(),
		minCreate:    m.GetMinCreateRevision(),
		maxCreate:    m.GetMaxCreateRevision(),
	}
	if r.sortOrder < sortNone || r.sortOrder > sortDescend || r.sortTarget < sortByKey || r.sortTarget > sortByValue {
		return nil, errInvalidSort
	}
	return r, nil
}

func putOf(m *etcdserverpb.PutRequest) *putRequest {
	return &putRequest{key: m.GetKey(), value: m.GetValue(), lease: m.GetLease(), prevKV: m.GetPrevKv(),
		ignoreValue: m.GetIgnoreValue(), ignoreLease: m.GetIgnoreLease()}
}

func deleteOf(m *etcdserverpb.DeleteRangeRequest) *deleteRequest {
	return &deleteRequest{keySpan: spanOf(m.GetKey(), m.GetRangeEnd()), prevKV: m.GetPrevKv()}
}

func compareOf(m *etcdserverpb.Compare) (compareRequest, error) {
	c := compareRequest{keySpan: spanOf(m.GetKey(), m.GetRangeEnd()), target: int(m.GetTarget()), result: int(m.GetResult())}
	if _, ok := etcdserverpb.Compare_CompareResult_name[int32(c.result)]; !ok {
		return c, invalid("pgraft: the result of a compare is not known")
	}
	// A value for another target counts as none, as in the JSON API.
	switch c.target {
	case compareVersion:
		c.number = m.GetVersion()
	case compareCreate:
		c.number = m.GetCreateRevision()
	case compareMod:
		c.number = m.GetModRevision()
	case compareLease:
		c.number = m.GetLease()
	case compareValue:
		c.value = m.GetValue()
	default:
		return c, invalid("pgraft: the target of a compare is not known")
	}
	return c, nil
}

func txnOf(m *etcdserverpb.TxnRequest, depth int) (*txnRequest, error) {
	// The limit on operations is checked later, but none may be read for
	// nothing.
	if depth > maxTxnDepth || max(len(m.GetCompare()), len(m.GetSuccess()), len(m.GetFailure())) > maxTxnOps {
		return nil, errTooManyOps
	}
	r := &txnRequest{}
	for _, c := range m.GetCompare() {
		compare, err := compareOf(c)
		if err != nil {
			return nil, err
		}
		r.compare = append(r.compare, compare)
	}
	branch := func(ops []*etcdserverpb.RequestOp) (out []txnOperation, err error) {
		for _, m := range ops {
			var op txnOperation
			switch m := m.GetRequest().(type) {
			case *etcdserverpb.RequestOp_RequestRange:
				op.read, err = rangeOf(m.RequestRange)
			case *etcdserverpb.RequestOp_RequestPut:
				op.put = putOf(m.RequestPut)
			case *etcdserverpb.RequestOp_RequestDeleteRange:
				op.delete = deleteOf(m.RequestDeleteRange)
			case *etcdserverpb.RequestOp_RequestTxn:
				op.txn, err = txnOf(m.RequestTxn, depth+1)
			}
			if err != nil {
				return nil, err
			}
			out = append(out, op)
		}
		return out, nil
	}
	var err error
	if r.success, err = branch(m.GetSuccess()); err == nil {
		r.failure, err = branch(m.GetFailure())
	}
	return r, err
}

// maxDecodedDepth is how deep transactions may be nested to be decoded at all.
// txnOf refuses fewer, but the generated code calls itself for each level and
// would exhaust the stack, which ends the process.
const maxDecodedDepth = 10 * maxTxnDepth

var errNestedTooDeep = errors.New("transactions are nested too deep")

// checkNesting refuses an encoded message with too many levels of nesting.
// Only a transaction can have more than a few.
func checkNesting(message any, data []byte) error {
	if _, ok := message.(*etcdserverpb.TxnRequest); ok && nestedDeeper(data, maxDecodedDepth) {
		return errNestedTooDeep
	}
	return nil
}

func nestedDeeper(txn []byte, most int) bool {
	if most == 0 {
		return true
	}
	// success and failure of a TxnRequest hold RequestOps, whose request_txn
	// is a TxnRequest again.
	return anyField(txn, func(n protowire.Number, op []byte) bool {
		return (n == 2 || n == 3) && anyField(op, func(n protowire.Number, nested []byte) bool {
			return n == 4 && nestedDeeper(nested, most-1)
		})
	})
}

// anyField says whether is() holds for a field of an encoded message that is
// itself a message or a string.  What is not valid is left to the decoder.
func anyField(data []byte, is func(protowire.Number, []byte) bool) bool {
	for len(data) > 0 {
		number, kind, n := protowire.ConsumeTag(data)
		if n < 0 {
			return false
		}
		data = data[n:]
		if kind == protowire.BytesType {
			value, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return false
			}
			if is(number, value) {
				return true
			}
			data = data[n:]
			continue
		}
		if n = protowire.ConsumeFieldValue(number, kind, data); n < 0 {
			return false
		}
		data = data[n:]
	}
	return false
}

// Answers.

func (h *responseHeader) message() *etcdserverpb.ResponseHeader {
	m := &etcdserverpb.ResponseHeader{ClusterId: h.ClusterID, MemberId: h.MemberID, RaftTerm: h.RaftTerm}
	if h.Revision != nil {
		m.Revision = *h.Revision
	}
	return m
}

func (kv *keyValue) message() *mvccpb.KeyValue {
	if kv == nil {
		return nil
	}
	return &mvccpb.KeyValue{Key: kv.Key, CreateRevision: kv.CreateRevision, ModRevision: kv.ModRevision,
		Version: kv.Version, Value: kv.Value, Lease: kv.Lease}
}

func keyValueMessages(kvs []keyValue) []*mvccpb.KeyValue {
	out := make([]*mvccpb.KeyValue, len(kvs))
	for i := range kvs {
		out[i] = kvs[i].message()
	}
	return out
}

func (r *rangeResponse) message() *etcdserverpb.RangeResponse {
	return &etcdserverpb.RangeResponse{Header: r.Header.message(), Kvs: keyValueMessages(r.KVs), More: r.More, Count: r.Count}
}

func (r *putResponse) message() *etcdserverpb.PutResponse {
	return &etcdserverpb.PutResponse{Header: r.Header.message(), PrevKv: r.PrevKV.message()}
}

func (r *deleteResponse) message() *etcdserverpb.DeleteRangeResponse {
	return &etcdserverpb.DeleteRangeResponse{Header: r.Header.message(), Deleted: r.Deleted, PrevKvs: keyValueMessages(r.PrevKVs)}
}

func (r *txnResponse) message() *etcdserverpb.TxnResponse {
	m := &etcdserverpb.TxnResponse{Header: r.Header.message(), Succeeded: r.Succeeded}
	for i := range r.Responses {
		op, out := &r.Responses[i], &etcdserverpb.ResponseOp{}
		switch {
		case op.Range != nil:
			out.Response = &etcdserverpb.ResponseOp_ResponseRange{ResponseRange: op.Range.message()}
		case op.Put != nil:
			out.Response = &etcdserverpb.ResponseOp_ResponsePut{ResponsePut: op.Put.message()}
		case op.Delete != nil:
			out.Response = &etcdserverpb.ResponseOp_ResponseDeleteRange{ResponseDeleteRange: op.Delete.message()}
		case op.Txn != nil:
			out.Response = &etcdserverpb.ResponseOp_ResponseTxn{ResponseTxn: op.Txn.message()}
		}
		m.Responses = append(m.Responses, out)
	}
	return m
}

func (r *watchResponse) message() *etcdserverpb.WatchResponse {
	m := &etcdserverpb.WatchResponse{Header: r.Header.message(), WatchId: r.WatchID, Created: r.Created,
		Canceled: r.Canceled, CompactRevision: r.CompactRevision, CancelReason: r.CancelReason}
	for i := range r.Events {
		e := &r.Events[i]
		out := &mvccpb.Event{Kv: e.KV.message(), PrevKv: e.PrevKV.message()}
		if e.Type == "DELETE" {
			out.Type = mvccpb.DELETE
		}
		m.Events = append(m.Events, out)
	}
	return m
}

// answered turns the answer of a function of the JSON API into a message.
func answered[R interface{ message() M }, M any](r R, err error) (M, error) {
	if err != nil {
		var none M
		return none, err
	}
	return r.message(), nil
}

// The services.

type grpcKV struct {
	etcdserverpb.UnimplementedKVServer
	s *clientServer
}

func (g *grpcKV) Range(ctx context.Context, m *etcdserverpb.RangeRequest) (*etcdserverpb.RangeResponse, error) {
	r, err := rangeOf(m)
	if err != nil {
		return nil, err
	}
	return answered(g.s.readRange(ctx, grpcUser(ctx), r))
}

func (g *grpcKV) Put(ctx context.Context, m *etcdserverpb.PutRequest) (*etcdserverpb.PutResponse, error) {
	return answered(g.s.put(ctx, grpcUser(ctx), putOf(m)))
}

func (g *grpcKV) DeleteRange(ctx context.Context, m *etcdserverpb.DeleteRangeRequest) (*etcdserverpb.DeleteRangeResponse, error) {
	return answered(g.s.deleteRange(ctx, grpcUser(ctx), deleteOf(m)))
}

func (g *grpcKV) Txn(ctx context.Context, m *etcdserverpb.TxnRequest) (*etcdserverpb.TxnResponse, error) {
	r, err := txnOf(m, 1)
	if err != nil {
		return nil, err
	}
	return answered(g.s.txn(ctx, grpcUser(ctx), r))
}

type grpcWatch struct {
	etcdserverpb.UnimplementedWatchServer
	s *clientServer
}

func (g *grpcWatch) Watch(stream etcdserverpb.Watch_WatchServer) error {
	ctx := stream.Context()
	messages := receiveAll(ctx, stream.Recv)
	return serveWatches(ctx, g.s, grpcUser(ctx), messages, watchMessageOf, func(r *watchResponse) error {
		return stream.Send(r.message())
	})
}

func watchMessageOf(m *etcdserverpb.WatchRequest) (watchMessage, error) {
	var out watchMessage
	switch m := m.GetRequestUnion().(type) {
	case *etcdserverpb.WatchRequest_CreateRequest:
		r := m.CreateRequest
		out.create = &watchCreate{span: spanOf(r.GetKey(), r.GetRangeEnd()), id: r.GetWatchId(),
			start: r.GetStartRevision(), prevKV: r.GetPrevKv(), progress: r.GetProgressNotify()}
		for _, filter := range r.GetFilters() {
			switch filter {
			case etcdserverpb.WatchCreateRequest_NOPUT:
				out.create.noPut = true
			case etcdserverpb.WatchCreateRequest_NODELETE:
				out.create.noDelete = true
			}
		}
	case *etcdserverpb.WatchRequest_CancelRequest:
		out.cancel, out.id = true, m.CancelRequest.GetWatchId()
	case *etcdserverpb.WatchRequest_ProgressRequest:
		out.progress = true
	}
	return out, nil
}

type grpcLease struct {
	etcdserverpb.UnimplementedLeaseServer
	s *clientServer
}

func (r *leaseGrantResponse) message() *etcdserverpb.LeaseGrantResponse {
	return &etcdserverpb.LeaseGrantResponse{Header: r.Header.message(), ID: r.ID, TTL: r.TTL}
}

func (r *leaseRevokeResponse) message() *etcdserverpb.LeaseRevokeResponse {
	return &etcdserverpb.LeaseRevokeResponse{Header: r.Header.message()}
}

func (r *leaseTimeToLiveResponse) message() *etcdserverpb.LeaseTimeToLiveResponse {
	return &etcdserverpb.LeaseTimeToLiveResponse{Header: r.Header.message(), ID: r.ID, TTL: r.TTL,
		GrantedTTL: r.Granted, Keys: r.Keys}
}

func (r *leasesResponse) message() *etcdserverpb.LeaseLeasesResponse {
	m := &etcdserverpb.LeaseLeasesResponse{Header: r.Header.message()}
	for _, l := range r.Leases {
		m.Leases = append(m.Leases, &etcdserverpb.LeaseStatus{ID: l.ID})
	}
	return m
}

func (g *grpcLease) LeaseGrant(ctx context.Context, m *etcdserverpb.LeaseGrantRequest) (*etcdserverpb.LeaseGrantResponse, error) {
	return answered(g.s.grantLease(ctx, grpcUser(ctx), m.GetID(), m.GetTTL()))
}

func (g *grpcLease) LeaseRevoke(ctx context.Context, m *etcdserverpb.LeaseRevokeRequest) (*etcdserverpb.LeaseRevokeResponse, error) {
	return answered(g.s.revokeLease(ctx, grpcUser(ctx), m.GetID()))
}

func (g *grpcLease) LeaseTimeToLive(ctx context.Context, m *etcdserverpb.LeaseTimeToLiveRequest) (*etcdserverpb.LeaseTimeToLiveResponse, error) {
	return answered(g.s.leaseTimeToLive(ctx, grpcUser(ctx), m.GetID(), m.GetKeys()))
}

func (g *grpcLease) LeaseLeases(ctx context.Context, _ *etcdserverpb.LeaseLeasesRequest) (*etcdserverpb.LeaseLeasesResponse, error) {
	return answered(g.s.listLeases(ctx, grpcUser(ctx)))
}

func (g *grpcLease) LeaseKeepAlive(stream etcdserverpb.Lease_LeaseKeepAliveServer) error {
	ctx := stream.Context()
	messages := receiveAll(ctx, stream.Recv)
	for {
		select {
		case m, open := <-messages:
			if !open {
				// After an error ctx has ended.
				return ctx.Err()
			}
			ttl, err := g.s.keepAlive(ctx, grpcUser(ctx), m.GetID())
			if err != nil {
				return err
			}
			if err := stream.Send(&etcdserverpb.LeaseKeepAliveResponse{Header: g.s.currentHeader().message(),
				ID: m.GetID(), TTL: ttl}); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type grpcCluster struct {
	etcdserverpb.UnimplementedClusterServer
	s *clientServer
}

func (r *memberListResponse) message() *etcdserverpb.MemberListResponse {
	m := &etcdserverpb.MemberListResponse{Header: r.Header.message()}
	for _, v := range r.Members {
		m.Members = append(m.Members, &etcdserverpb.Member{ID: v.ID, Name: v.Name, PeerURLs: v.PeerURLs,
			ClientURLs: v.ClientURLs, IsLearner: v.IsLearner})
	}
	return m
}

func (g *grpcCluster) MemberList(ctx context.Context, m *etcdserverpb.MemberListRequest) (*etcdserverpb.MemberListResponse, error) {
	return answered(g.s.memberList(ctx, m.GetLinearizable()))
}

type grpcMaintenance struct {
	etcdserverpb.UnimplementedMaintenanceServer
	s *clientServer
}

func (r *statusResponse) message() *etcdserverpb.StatusResponse {
	return &etcdserverpb.StatusResponse{Header: r.Header.message(), Version: r.Version, DbSize: r.DBSize,
		Leader: r.Leader, RaftIndex: r.RaftIndex, RaftTerm: r.RaftTerm, RaftAppliedIndex: r.Applied,
		Errors: r.Errors, DbSizeInUse: r.DBInUse, IsLearner: r.IsLearner}
}

func (g *grpcMaintenance) Status(ctx context.Context, _ *etcdserverpb.StatusRequest) (*etcdserverpb.StatusResponse, error) {
	return answered(g.s.memberStatus(ctx))
}

// grpcAuth has the calls to log in and to manage the users and roles.
type grpcAuth struct {
	etcdserverpb.UnimplementedAuthServer
	s *clientServer
}

func (r *loginResponse) message() *etcdserverpb.AuthenticateResponse {
	return &etcdserverpb.AuthenticateResponse{Header: r.Header.message(), Token: r.Token}
}

func (r *authStatusResponse) message() *etcdserverpb.AuthStatusResponse {
	return &etcdserverpb.AuthStatusResponse{Header: r.Header.message(), Enabled: r.Enabled, AuthRevision: uint64(r.Revision)}
}

func (g *grpcAuth) Authenticate(ctx context.Context, m *etcdserverpb.AuthenticateRequest) (*etcdserverpb.AuthenticateResponse, error) {
	return answered(g.s.login(ctx, m.GetName(), m.GetPassword()))
}

func (g *grpcAuth) AuthStatus(context.Context, *etcdserverpb.AuthStatusRequest) (*etcdserverpb.AuthStatusResponse, error) {
	return g.s.authStatus().message(), nil
}

// changed answers a change with a message that make puts the header into.
func changed[M any](s *clientServer, err error, make func(*etcdserverpb.ResponseHeader) *M) (*M, error) {
	if err != nil {
		return nil, err
	}
	return make(s.currentHeader().message()), nil
}

func (g *grpcAuth) AuthEnable(ctx context.Context, _ *etcdserverpb.AuthEnableRequest) (*etcdserverpb.AuthEnableResponse, error) {
	err := g.s.authEnable(ctx, grpcUser(ctx))
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthEnableResponse {
		return &etcdserverpb.AuthEnableResponse{Header: h}
	})
}

func (g *grpcAuth) AuthDisable(ctx context.Context, _ *etcdserverpb.AuthDisableRequest) (*etcdserverpb.AuthDisableResponse, error) {
	err := g.s.authDisable(ctx, grpcUser(ctx))
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthDisableResponse {
		return &etcdserverpb.AuthDisableResponse{Header: h}
	})
}

func (g *grpcAuth) UserAdd(ctx context.Context, m *etcdserverpb.AuthUserAddRequest) (*etcdserverpb.AuthUserAddResponse, error) {
	options := m.GetOptions()
	err := g.s.authUserAdd(ctx, grpcUser(ctx), m.GetName(), m.GetPassword(), options != nil && options.NoPassword)
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthUserAddResponse {
		return &etcdserverpb.AuthUserAddResponse{Header: h}
	})
}

func (g *grpcAuth) UserDelete(ctx context.Context, m *etcdserverpb.AuthUserDeleteRequest) (*etcdserverpb.AuthUserDeleteResponse, error) {
	err := g.s.authUserDelete(ctx, grpcUser(ctx), m.GetName())
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthUserDeleteResponse {
		return &etcdserverpb.AuthUserDeleteResponse{Header: h}
	})
}

func (g *grpcAuth) UserChangePassword(ctx context.Context, m *etcdserverpb.AuthUserChangePasswordRequest) (*etcdserverpb.AuthUserChangePasswordResponse, error) {
	err := g.s.authUserChangePassword(ctx, grpcUser(ctx), m.GetName(), m.GetPassword())
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthUserChangePasswordResponse {
		return &etcdserverpb.AuthUserChangePasswordResponse{Header: h}
	})
}

func (g *grpcAuth) UserGrantRole(ctx context.Context, m *etcdserverpb.AuthUserGrantRoleRequest) (*etcdserverpb.AuthUserGrantRoleResponse, error) {
	err := g.s.authUserGrantRole(ctx, grpcUser(ctx), m.GetUser(), m.GetRole())
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthUserGrantRoleResponse {
		return &etcdserverpb.AuthUserGrantRoleResponse{Header: h}
	})
}

func (g *grpcAuth) UserRevokeRole(ctx context.Context, m *etcdserverpb.AuthUserRevokeRoleRequest) (*etcdserverpb.AuthUserRevokeRoleResponse, error) {
	err := g.s.authUserRevokeRole(ctx, grpcUser(ctx), m.GetName(), m.GetRole())
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthUserRevokeRoleResponse {
		return &etcdserverpb.AuthUserRevokeRoleResponse{Header: h}
	})
}

func (g *grpcAuth) RoleAdd(ctx context.Context, m *etcdserverpb.AuthRoleAddRequest) (*etcdserverpb.AuthRoleAddResponse, error) {
	err := g.s.authRoleAdd(ctx, grpcUser(ctx), m.GetName())
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthRoleAddResponse {
		return &etcdserverpb.AuthRoleAddResponse{Header: h}
	})
}

func (g *grpcAuth) RoleDelete(ctx context.Context, m *etcdserverpb.AuthRoleDeleteRequest) (*etcdserverpb.AuthRoleDeleteResponse, error) {
	err := g.s.authRoleDelete(ctx, grpcUser(ctx), m.GetRole())
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthRoleDeleteResponse {
		return &etcdserverpb.AuthRoleDeleteResponse{Header: h}
	})
}

func (g *grpcAuth) RoleGrantPermission(ctx context.Context, m *etcdserverpb.AuthRoleGrantPermissionRequest) (*etcdserverpb.AuthRoleGrantPermissionResponse, error) {
	perm := m.GetPerm()
	if perm == nil {
		return nil, errPermNotGiven
	}
	err := g.s.authRoleGrantPermission(ctx, grpcUser(ctx), m.GetName(),
		authPermission{kind: int(perm.PermType), keySpan: spanOf(perm.Key, perm.RangeEnd)})
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthRoleGrantPermissionResponse {
		return &etcdserverpb.AuthRoleGrantPermissionResponse{Header: h}
	})
}

func (g *grpcAuth) RoleRevokePermission(ctx context.Context, m *etcdserverpb.AuthRoleRevokePermissionRequest) (*etcdserverpb.AuthRoleRevokePermissionResponse, error) {
	err := g.s.authRoleRevokePermission(ctx, grpcUser(ctx), m.GetRole(), spanOf(m.GetKey(), m.GetRangeEnd()))
	return changed(g.s, err, func(h *etcdserverpb.ResponseHeader) *etcdserverpb.AuthRoleRevokePermissionResponse {
		return &etcdserverpb.AuthRoleRevokePermissionResponse{Header: h}
	})
}

func (g *grpcAuth) UserGet(ctx context.Context, m *etcdserverpb.AuthUserGetRequest) (*etcdserverpb.AuthUserGetResponse, error) {
	names, err := g.s.authUserGet(ctx, grpcUser(ctx), m.GetName())
	if err != nil {
		return nil, err
	}
	return &etcdserverpb.AuthUserGetResponse{Header: g.s.currentHeader().message(), Roles: names}, nil
}

func (g *grpcAuth) UserList(ctx context.Context, _ *etcdserverpb.AuthUserListRequest) (*etcdserverpb.AuthUserListResponse, error) {
	names, err := g.s.authUserList(ctx, grpcUser(ctx))
	if err != nil {
		return nil, err
	}
	return &etcdserverpb.AuthUserListResponse{Header: g.s.currentHeader().message(), Users: names}, nil
}

func (g *grpcAuth) RoleList(ctx context.Context, _ *etcdserverpb.AuthRoleListRequest) (*etcdserverpb.AuthRoleListResponse, error) {
	names, err := g.s.authRoleList(ctx, grpcUser(ctx))
	if err != nil {
		return nil, err
	}
	return &etcdserverpb.AuthRoleListResponse{Header: g.s.currentHeader().message(), Roles: names}, nil
}

func (g *grpcAuth) RoleGet(ctx context.Context, m *etcdserverpb.AuthRoleGetRequest) (*etcdserverpb.AuthRoleGetResponse, error) {
	perms, err := g.s.authRoleGet(ctx, grpcUser(ctx), m.GetRole())
	if err != nil {
		return nil, err
	}
	out := &etcdserverpb.AuthRoleGetResponse{Header: g.s.currentHeader().message()}
	for _, p := range perms {
		out.Perm = append(out.Perm, &authpb.Permission{PermType: authpb.Permission_Type(p.kind), Key: p.key, RangeEnd: p.end})
	}
	return out, nil
}
