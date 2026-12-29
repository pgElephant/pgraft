package main

// Tests for the gRPC side of the client port, with the stand-ins for raft and
// the store of client_etcd_test.go.  What the calls do in a cluster is tested
// with the official client, in test/etcd/client.

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func dialGRPC(t *testing.T, url string, creds credentials.TransportCredentials) *grpc.ClientConn {
	t.Helper()
	_, addr, _ := strings.Cut(url, "://")
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func grpcContext(t *testing.T, pairs ...string) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return metadata.AppendToOutgoingContext(ctx, pairs...)
}

func wantCode(t *testing.T, what string, err error, code codes.Code, message string) {
	t.Helper()
	if status.Code(err) != code || !strings.Contains(status.Convert(err).Message(), message) {
		t.Errorf("%s: %v, want %v %q", what, err, code, message)
	}
}

// emptyRange answers a range with nothing.
func emptyRange(kind int, payload []byte) ([]byte, error) {
	if kind == workerReqRange {
		return appendCount(appendBool(appendInt(appendInt(nil, 5), 0), false), 0), nil
	}
	return noStore(kind, payload)
}

// Clients know an error of etcd by its text, together with its code.
func TestGRPCErrorsAreThoseOfEtcd(t *testing.T) {
	known := make(map[string]codes.Code)
	for _, err := range []error{
		rpctypes.ErrGRPCEmptyKey, rpctypes.ErrGRPCKeyNotFound, rpctypes.ErrGRPCValueProvided, rpctypes.ErrGRPCLeaseProvided,
		rpctypes.ErrGRPCTooManyOps, rpctypes.ErrGRPCDuplicateKey, rpctypes.ErrGRPCCompacted, rpctypes.ErrGRPCFutureRev,
		rpctypes.ErrGRPCNoSpace, rpctypes.ErrGRPCLeaseNotFound, rpctypes.ErrGRPCLeaseExist, rpctypes.ErrGRPCLeaseTTLTooLarge,
		rpctypes.ErrGRPCRequestTooLarge, rpctypes.ErrGRPCRequestTooManyRequests, rpctypes.ErrGRPCAuthFailed,
		rpctypes.ErrGRPCPermissionDenied, rpctypes.ErrGRPCAuthNotEnabled, rpctypes.ErrGRPCInvalidAuthToken,
		rpctypes.ErrGRPCUserEmpty, rpctypes.ErrGRPCRoleEmpty, rpctypes.ErrGRPCPermissionNotGiven, rpctypes.ErrGRPCInvalidAuthMgmt,
		rpctypes.ErrGRPCUserNotFound, rpctypes.ErrGRPCRoleNotFound, rpctypes.ErrGRPCUserAlreadyExist, rpctypes.ErrGRPCRoleAlreadyExist,
		rpctypes.ErrGRPCRoleNotGranted, rpctypes.ErrGRPCPermissionNotGranted, rpctypes.ErrGRPCRootUserNotExist, rpctypes.ErrGRPCRootRoleNotExist,
		rpctypes.ErrGRPCNoLeader, rpctypes.ErrGRPCStopped, rpctypes.ErrGRPCTimeout, rpctypes.ErrGRPCTimeoutDueToLeaderFail,
	} {
		known[status.Convert(err).Message()] = status.Code(err)
	}
	s := &clientServer{}
	for _, e := range []*apiError{
		errEmptyKey, errNoOperation, errValueProvided, errLeaseProvided, errTooManyOps, errDuplicateKey, errCompacted,
		errFutureRevision, errNoSpace, errLeaseNotFound, errLeaseExists, errLeaseTTLTooLarge, errRequestTooLarge,
		errEntryTooLarge, errTooManyRequests, errAuthFailed, errPermissionDenied, errAuthNotEnabled, errBadToken,
		errNoLeader, errServerStopped, errRequestTimeout, errOutcomeLost, errUserEmpty, errRoleEmpty, errPermNotGiven,
		authErrors[authUserExists], authErrors[authNoUser], authErrors[authRoleExists], authErrors[authNoRole],
		authErrors[authNotGranted], authErrors[authNoPermission], authErrors[authNoRootUser], authErrors[authNoRootRole],
		authErrors[authInvalid],
	} {
		err := s.grpcError(e)
		if code, ok := known[status.Convert(err).Message()]; !ok || code != status.Code(err) {
			t.Errorf("%v is not an error of etcd", err)
		}
	}
}

func TestGRPCCalls(t *testing.T) {
	f := startEtcd(t, clientSettings{}, func(kind int, payload []byte) ([]byte, error) {
		if kind == workerReqRange {
			b := appendCount(appendBool(appendInt(appendInt(nil, 5), 2), false), 2)
			return appendEntry(appendEntry(b, "a", "1", 2, 4, 2, 0), "b", "2", 3, 3, 1, 42), nil
		}
		return noStore(kind, payload)
	})
	conn := dialGRPC(t, f.url, insecure.NewCredentials())
	kv := etcdserverpb.NewKVClient(conn)
	ctx := grpcContext(t)
	header := &etcdserverpb.ResponseHeader{ClusterId: 14841639068965178418, MemberId: 7, Revision: 5, RaftTerm: 3}

	got, err := kv.Range(ctx, &etcdserverpb.RangeRequest{Key: []byte("a"), RangeEnd: []byte("c"),
		SortOrder: etcdserverpb.RangeRequest_DESCEND, Limit: 1})
	want := &etcdserverpb.RangeResponse{Header: header, More: true, Count: 2,
		Kvs: []*mvccpb.KeyValue{{Key: []byte("b"), CreateRevision: 3, ModRevision: 3, Version: 1, Value: []byte("2"), Lease: 42}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("range: %v, %v\nwant %v", got, err, want)
	}

	put := &etcdserverpb.RequestOp{Request: &etcdserverpb.RequestOp_RequestPut{
		RequestPut: &etcdserverpb.PutRequest{Key: []byte("k"), Value: []byte("v"), Lease: 42, PrevKv: true}}}
	del := &etcdserverpb.RequestOp{Request: &etcdserverpb.RequestOp_RequestDeleteRange{
		RequestDeleteRange: &etcdserverpb.DeleteRangeRequest{Key: []byte("d")}}}
	nested := &etcdserverpb.RequestOp{Request: &etcdserverpb.RequestOp_RequestTxn{
		RequestTxn: &etcdserverpb.TxnRequest{Success: []*etcdserverpb.RequestOp{del}}}}
	f.raft.outcome = outcome(5, true, response(storePut, 0, false, 0, 1, appendEntry(nil, "k", "old", 1, 2, 1, 0)),
		response(storeTxn, 0, true, 1, 0), response(storeDelete, 1, false, 0, 0))
	txn, err := kv.Txn(ctx, &etcdserverpb.TxnRequest{
		Compare: []*etcdserverpb.Compare{{Key: []byte("k"), Target: etcdserverpb.Compare_MOD, Result: etcdserverpb.Compare_LESS,
			TargetUnion: &etcdserverpb.Compare_ModRevision{ModRevision: 9}}},
		Success: []*etcdserverpb.RequestOp{put, nested}})
	if err != nil || !txn.Succeeded || len(txn.Responses) != 2 ||
		string(txn.Responses[0].GetResponsePut().GetPrevKv().Value) != "old" ||
		txn.Responses[1].GetResponseTxn().GetResponses()[0].GetResponseDeleteRange().GetDeleted() != 1 {
		t.Errorf("transaction: %v, %v", txn, err)
	}
	if want := `{"type":"kv_txn","compare":[{"key":"k","target":"mod_revision","cmp":"\u003c","value":9}],` +
		`"success":[{"op":"put","key":"k","value":"v","lease":42,"prev_kv":true},` +
		`{"op":"txn","compare":[],"success":[{"op":"delete","key":"d"}],"failure":[]}],"failure":[]}`; f.raft.lastEntry() != want {
		t.Errorf("transaction: entry %s\nwant %s", f.raft.lastEntry(), want)
	}

	members, err := etcdserverpb.NewClusterClient(conn).MemberList(ctx, &etcdserverpb.MemberListRequest{})
	if err != nil || len(members.Members) != 2 || members.Members[0].Name != "a" || !members.Members[1].IsLearner {
		t.Errorf("members: %v, %v", members, err)
	}
	auth := etcdserverpb.NewAuthClient(conn)
	if st, err := auth.AuthStatus(ctx, &etcdserverpb.AuthStatusRequest{}); err != nil || st.Enabled {
		t.Errorf("status of the authentication: %v, %v", st, err)
	}

	_, err = auth.Authenticate(ctx, &etcdserverpb.AuthenticateRequest{Name: "a", Password: "b"})
	wantCode(t, "authentication that is not enabled", err, codes.FailedPrecondition, errAuthNotEnabled.message)
	_, err = kv.Compact(ctx, &etcdserverpb.CompactionRequest{Revision: 1})
	wantCode(t, "compaction", err, codes.Unimplemented, "")
	_, err = kv.Range(ctx, &etcdserverpb.RangeRequest{})
	wantCode(t, "range without a key", err, codes.InvalidArgument, errEmptyKey.message)
	_, err = kv.Range(ctx, &etcdserverpb.RangeRequest{Key: []byte("a"), SortTarget: 99})
	wantCode(t, "range with an unknown order", err, codes.InvalidArgument, errInvalidSort.message)
	_, err = kv.Txn(ctx, &etcdserverpb.TxnRequest{Compare: []*etcdserverpb.Compare{{Key: []byte("k"), Target: 99}}})
	wantCode(t, "compare with an unknown target", err, codes.InvalidArgument, "target")
	_, err = kv.Put(ctx, &etcdserverpb.PutRequest{Key: []byte("k"), Value: make([]byte, testMaxBody)})
	wantCode(t, "message too large", err, codes.ResourceExhausted, "")

	deep := func(levels int) *etcdserverpb.TxnRequest {
		txn := &etcdserverpb.TxnRequest{}
		for ; levels > 1; levels-- {
			txn = &etcdserverpb.TxnRequest{Success: []*etcdserverpb.RequestOp{{
				Request: &etcdserverpb.RequestOp_RequestTxn{RequestTxn: txn}}}}
		}
		return txn
	}
	_, err = kv.Txn(ctx, deep(maxTxnDepth+1))
	wantCode(t, "deep transaction", err, codes.InvalidArgument, errTooManyOps.message)
	_, err = kv.Txn(ctx, deep(maxDecodedDepth+1))
	wantCode(t, "very deep transaction", err, codes.Internal, errNestedTooDeep.Error())

	f.leader = 0
	_, err = kv.Range(metadata.AppendToOutgoingContext(ctx, "hasleader", "true"), &etcdserverpb.RangeRequest{Key: []byte("a")})
	wantCode(t, "a leader is required", err, codes.Unavailable, errNoLeader.message)
	f.leader = 1
	f.server.caughtUp.Store(false)
	_, err = kv.Range(ctx, &etcdserverpb.RangeRequest{Key: []byte("a"), Serializable: true})
	wantCode(t, "a member that has not caught up", err, codes.Unavailable, errNotCaughtUp.message)
}

func TestGRPCAuthentication(t *testing.T) {
	f := startEtcd(t, clientSettings{passwordFile: writePasswords(t, "app:x\n"),
		accessFile: writePasswords(t, "app:full:app/\n")}, emptyRange)
	conn := dialGRPC(t, f.url, insecure.NewCredentials())
	kv, auth := etcdserverpb.NewKVClient(conn), etcdserverpb.NewAuthClient(conn)

	out := captureLog(t, logLevelWarn, func() {
		_, err := kv.Range(grpcContext(t), &etcdserverpb.RangeRequest{Key: []byte("app/a")})
		wantCode(t, "no token", err, codes.Unauthenticated, errBadToken.message)
		_, err = kv.Range(grpcContext(t, "token", "x.y.z"), &etcdserverpb.RangeRequest{Key: []byte("app/a")})
		wantCode(t, "bad token", err, codes.Unauthenticated, errBadToken.message)
		_, err = auth.Authenticate(grpcContext(t), &etcdserverpb.AuthenticateRequest{Name: "app", Password: "y"})
		wantCode(t, "wrong password", err, codes.InvalidArgument, errAuthFailed.message)
	})
	if !strings.Contains(out, "refused a client request") {
		t.Errorf("no refusal was logged: %s", out)
	}
	if n := f.server.strangers.Load(); n != 1 {
		t.Errorf("%d connections count as not authenticated, want 1", n)
	}

	login, err := auth.Authenticate(grpcContext(t), &etcdserverpb.AuthenticateRequest{Name: "app", Password: "x"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := grpcContext(t, "token", login.Token)
	if _, err := kv.Range(ctx, &etcdserverpb.RangeRequest{Key: []byte("app/a")}); err != nil {
		t.Errorf("with a token: %v", err)
	}
	if n := f.server.strangers.Load(); n != 0 {
		t.Errorf("%d connections count as not authenticated, want 0", n)
	}
	_, err = kv.Range(ctx, &etcdserverpb.RangeRequest{Key: []byte("secret")})
	wantCode(t, "a key outside the limit", err, codes.PermissionDenied, errPermissionDenied.message)
	_, err = kv.Range(metadata.AppendToOutgoingContext(ctx, "origin", "http://web.example"), &etcdserverpb.RangeRequest{Key: []byte("app/a")})
	wantCode(t, "a web page", err, codes.PermissionDenied, errWebPage.message)
}

// A connection carries both protocols, one at a time: with TLS the client
// says which.
func TestGRPCWithTLS(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, dir, "clients")
	cert, key := ca.issue(t, dir, "server")
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	f := startEtcd(t, clientSettings{listenURLs: "https://" + freeAddr(t), certFile: cert, keyFile: key,
		caFile: ca.file, certAuth: true, passwordFile: writePasswords(t, "a:b\n")}, emptyRange)

	clientCert, clientKey := ca.issue(t, dir, "client")
	pair, err := tls.LoadX509KeyPair(clientCert, clientKey)
	if err != nil {
		t.Fatal(err)
	}
	with := &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{pair}}
	without := &tls.Config{RootCAs: pool}

	conn := dialGRPC(t, f.url, credentials.NewTLS(with))
	if _, err := etcdserverpb.NewKVClient(conn).Range(grpcContext(t), &etcdserverpb.RangeRequest{Key: []byte("a")}); err != nil {
		t.Errorf("with a certificate: %v", err)
	}
	captureLog(t, logLevelWarn, func() {
		conn = dialGRPC(t, f.url, credentials.NewTLS(without))
		_, err = etcdserverpb.NewKVClient(conn).Range(grpcContext(t), &etcdserverpb.RangeRequest{Key: []byte("a")})
		wantCode(t, "without a certificate", err, codes.Unauthenticated, errBadToken.message)
	})

	both := with.Clone()
	both.NextProtos = []string{"h2", "http/1.1"}
	resp, err := httpClient(t, both).Get(f.url + "/version")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 1 {
		t.Errorf("a client that offers both protocols gets status %d with %s", resp.StatusCode, resp.Proto)
	}
}

func TestGRPCStreams(t *testing.T) {
	const timeout = 300 * time.Millisecond
	f := startEtcd(t, clientSettings{requestTimeout: timeout, maxConnections: 4}, func(kind int, payload []byte) ([]byte, error) {
		if kind == workerReqStatus {
			return appendInt(appendInt(appendInt(nil, 5), 1), 0), nil
		}
		return emptyRange(kind, payload)
	})
	f.raft.left = 9
	before := runtime.NumGoroutine()
	conn := dialGRPC(t, f.url, insecure.NewCredentials())
	ctx := grpcContext(t)

	alive, err := etcdserverpb.NewLeaseClient(conn).LeaseKeepAlive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 3; n++ {
		if n > 0 {
			time.Sleep(2 * timeout) // the stream outlives the limit on requests
		}
		alive.Send(&etcdserverpb.LeaseKeepAliveRequest{ID: 42})
		if m, err := alive.Recv(); err != nil || m.ID != 42 || m.TTL != 9 {
			t.Fatalf("keepalive %d: %v, %v", n, m, err)
		}
	}

	var watches []etcdserverpb.Watch_WatchClient
	open := func() (etcdserverpb.Watch_WatchClient, error) {
		w, err := etcdserverpb.NewWatchClient(conn).Watch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		w.Send(&etcdserverpb.WatchRequest{RequestUnion: &etcdserverpb.WatchRequest_CreateRequest{
			CreateRequest: &etcdserverpb.WatchCreateRequest{Key: []byte("k")}}})
		m, err := w.Recv()
		if err == nil && (!m.Created || m.Header.Revision != 5) {
			t.Errorf("watch: %v", m)
		}
		return w, err
	}
	for i := 0; i < 3; i++ {
		w, err := open()
		if err != nil {
			t.Fatal(err)
		}
		watches = append(watches, w)
	}

	// Another connection does not get around the limit on calls.
	other := dialGRPC(t, f.url, insecure.NewCredentials())
	captureLog(t, logLevelWarn, func() {
		_, err = etcdserverpb.NewKVClient(other).Range(ctx, &etcdserverpb.RangeRequest{Key: []byte("a")})
		wantCode(t, "a call beyond the limit", err, codes.ResourceExhausted, errTooManyRequests.message)
	})
	watches[0].CloseSend() // which does not end the watch

	// Stopping ends the streams with etcd's error and leaves nothing behind.
	start := time.Now()
	f.server.stop()
	if took := time.Since(start); took > 2*clientStopTimeout {
		t.Errorf("stopping took %v with streams open", took)
	}
	for _, w := range watches {
		_, err := w.Recv()
		wantCode(t, "watch at shutdown", err, codes.Unavailable, errServerStopped.message)
	}
	_, err = alive.Recv()
	wantCode(t, "keepalive at shutdown", err, codes.Unavailable, errServerStopped.message)
	if n := f.server.grpc.calls.Load(); n != 0 {
		t.Errorf("%d calls are still counted", n)
	}
	conn.Close()
	other.Close()
	for i := 0; runtime.NumGoroutine() > before; i++ {
		if i == 500 {
			stacks := make([]byte, 1<<16)
			t.Fatalf("goroutines are left:\n%s", stacks[:runtime.Stack(stacks, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Clients that do not behave: one that goes silent, one that floods the
// server before it has authenticated, and ones that ignore a shutdown.
func TestGRPCBadClients(t *testing.T) {
	const greeting = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	const settings = "\x00\x00\x00\x04\x00\x00\x00\x00\x00"
	const ping = "\x00\x00\x08\x06\x00\x00\x00\x00\x0012345678"
	f := startClientServer(t, clientSettings{requestTimeout: 300 * time.Millisecond,
		passwordFile: writePasswords(t, "a:b\n")}, false)
	dial := func(first string) net.Conn {
		conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(conn, first)
		return conn
	}
	closed := func(what string, conn net.Conn) {
		var timeout net.Error
		if _, err := io.Copy(io.Discard, conn); errors.As(err, &timeout) && timeout.Timeout() {
			t.Errorf("%s: the connection was not closed", what)
		}
	}
	closed("half a preface", dial("PRI * HTTP/2.0\r\n"))
	closed("no settings", dial(greeting))

	flood := dial(greeting + settings)
	go io.Copy(flood, strings.NewReader(strings.Repeat(ping, 2*strangerMaxBytes/len(ping))))
	closed("a flood", flood)

	dial(greeting + settings)
	dial(greeting)
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	f.server.stop()
	if took := time.Since(start); took > 2*clientStopTimeout {
		t.Errorf("stopping took %v", took)
	}
	if n := f.server.conns.Load(); n != 0 {
		t.Errorf("%d connections are still open", n)
	}
}

func TestGRPCPanic(t *testing.T) {
	f := startEtcd(t, clientSettings{}, func(int, []byte) ([]byte, error) { return nil, errors.New("private detail") })
	f.server.hub = nil // for the watch to fail over
	conn := dialGRPC(t, f.url, insecure.NewCredentials())
	out := captureLog(t, logLevelWarn, func() {
		_, err := etcdserverpb.NewKVClient(conn).Range(grpcContext(t), &etcdserverpb.RangeRequest{Key: []byte("a")})
		wantCode(t, "a failure", err, codes.Internal, errInternal.message)
		w, err := etcdserverpb.NewWatchClient(conn).Watch(grpcContext(t))
		if err != nil {
			t.Fatal(err)
		}
		w.Send(&etcdserverpb.WatchRequest{})
		_, err = w.Recv()
		wantCode(t, "a panic", err, codes.Internal, errInternal.message)
	})
	if !strings.Contains(out, "private detail") || !strings.Contains(out, "panic serving") {
		t.Errorf("the failures are not in the log:\n%s", out)
	}
}

// The calls are in the metrics, next to the requests of the JSON API.
func TestGRPCMetrics(t *testing.T) {
	setStoreReport(t, nil)
	f := startEtcd(t, clientSettings{metrics: metricsPublic}, emptyRange)
	conn := dialGRPC(t, f.url, insecure.NewCredentials())
	kv := etcdserverpb.NewKVClient(conn)
	kv.Range(grpcContext(t), &etcdserverpb.RangeRequest{Key: []byte("a")})
	kv.Range(grpcContext(t), &etcdserverpb.RangeRequest{Key: []byte("a")})
	kv.Range(grpcContext(t), &etcdserverpb.RangeRequest{})
	kv.Compact(grpcContext(t), &etcdserverpb.CompactionRequest{Revision: 1})

	metrics := func() map[string]string {
		_, body := f.call("GET", "/metrics", "", "")
		samples, _ := parseMetrics(t, body)
		return samples
	}
	ctx, cancel := context.WithCancel(grpcContext(t))
	defer cancel()
	alive, err := etcdserverpb.NewLeaseClient(conn).LeaseKeepAlive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	alive.Send(&etcdserverpb.LeaseKeepAliveRequest{ID: 42})
	if _, err := alive.Recv(); err != nil {
		t.Fatal(err)
	}
	wantSamples(t, metrics(), map[string]string{"pgraft_client_streams": "1"})
	cancel()
	const ended = `pgraft_client_requests_total{endpoint="/etcdserverpb.Lease/LeaseKeepAlive",code="200"}`
	for deadline := time.Now().Add(5 * time.Second); metrics()[ended] != "1"; {
		if time.Now().After(deadline) {
			t.Fatal("the stream is not counted")
		}
		time.Sleep(10 * time.Millisecond)
	}

	samples := metrics()
	wantSamples(t, samples, map[string]string{
		`pgraft_client_requests_total{endpoint="/etcdserverpb.KV/Range",code="200"}`:      "2",
		`pgraft_client_requests_total{endpoint="/etcdserverpb.KV/Range",code="400"}`:      "1",
		`pgraft_client_requests_total{endpoint="/etcdserverpb.KV/Compact",code="501"}`:    "1",
		`pgraft_client_request_duration_seconds_count{endpoint="/etcdserverpb.KV/Range"}`: "3",
		"pgraft_client_streams": "0",
	})
	if _, ok := samples[`pgraft_client_request_duration_seconds_count{endpoint="/etcdserverpb.Lease/LeaseKeepAlive"}`]; ok {
		t.Error("the duration of a stream is counted")
	}
}

func TestGRPCNesting(t *testing.T) {
	for _, data := range [][]byte{nil, {0xff}, {0x12, 0x05, 0x22}, bytes.Repeat([]byte{0x12}, 1000)} {
		if nestedDeeper(data, 3) {
			t.Errorf("%v is said to be nested", data)
		}
	}
}
