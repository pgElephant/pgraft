package main

// Tests for the etcd API of the client port.  Raft and the store are stand-ins
// here: what is tested is how requests are read and checked, what is asked of
// the store, and the form of the answers.  The bodies are those that Patroni
// sends and that etcd's gateway answers with.  test/t/040_etcd_api.pl tests
// the whole.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"go.etcd.io/raft/v3/raftpb"
)

// fakeRaft is a member of a cluster that has a leader and no store.
type fakeRaft struct {
	mu       sync.Mutex
	entries  []string // members of the entries written
	outcome  []byte
	writeErr error
	readErr  error
	left     int64 // of every lease
	leaseErr func() error
	rev      int64
}

func (f *fakeRaft) status() (self, leader, term uint64) { return 7, 8, 3 }
func (f *fakeRaft) progress() (commit, applied uint64)  { return 21, 20 }

func (f *fakeRaft) readIndex(ctx context.Context) (uint64, error) { return 0, f.readErr }

func (f *fakeRaft) write(ctx context.Context, members []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, string(members))
	return f.outcome, f.writeErr
}

func (f *fakeRaft) askLease(ctx context.Context, id int64, keepAlive bool) (int64, error) {
	if f.leaseErr != nil {
		return f.left, f.leaseErr()
	}
	return f.left, nil
}

func (f *fakeRaft) members() []clusterMemberView {
	return []clusterMemberView{
		{id: 7, name: "a", peerURL: "http://192.0.2.1:2380", clientURLs: []string{"http://192.0.2.1:2379"}},
		{id: 8, name: "b", peerURL: "http://192.0.2.2:2380", learner: true},
	}
}

func (f *fakeRaft) revision() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rev
}

func (f *fakeRaft) lastEntry() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.entries) == 0 {
		return ""
	}
	return f.entries[len(f.entries)-1]
}

// etcdFixture is a client server on top of a fakeRaft, whose store is a
// function.
type etcdFixture struct {
	*clientFixture
	raft *fakeRaft
}

func startEtcd(t *testing.T, s clientSettings, store func(kind int, payload []byte) ([]byte, error)) *etcdFixture {
	t.Helper()
	f := &etcdFixture{clientFixture: startClientServer(t, s, false), raft: &fakeRaft{rev: 5}}
	// Before the first request, so nothing has used it yet.
	f.server.raft = f.raft
	f.server.clusterID.Store(14841639068965178418)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			for req := f.queue.next(1 << 60); req != nil; req = f.queue.next(1 << 60) {
				data, err := store(req.kind, req.payload)
				f.queue.complete(req.id, data, err)
			}
		}
	}()
	return f
}

func noStore(int, []byte) ([]byte, error) { return nil, &workerError{status: 1, message: "no store"} }

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func appendEntry(b []byte, key, value string, create, mod, version, lease int64) []byte {
	b = appendString(appendString(b, []byte(key)), []byte(value))
	return appendInt(appendInt(appendInt(appendInt(b, create), mod), version), lease)
}

func appendCount(b []byte, n int) []byte { return append(b, 0, 0, byte(n>>8), byte(n)) }

// response encodes one response of an outcome, with the entries given.
func response(kind byte, deleted int64, succeeded bool, nested, count int, entries ...[]byte) []byte {
	b := appendInt([]byte{kind}, deleted)
	b = appendCount(appendBool(b, succeeded), nested)
	b = appendCount(appendBool(appendInt(b, int64(count)), false), len(entries))
	return append(b, bytes.Join(entries, nil)...)
}

func outcome(revision int64, succeeded bool, responses ...[]byte) []byte {
	b := appendCount(appendBool(appendInt(nil, revision), succeeded), len(responses))
	return append(b, bytes.Join(responses, nil)...)
}

const testHeader = `"header":{"cluster_id":"14841639068965178418","member_id":"7","revision":"%d","raft_term":"3"}`

func wantBody(t *testing.T, what string, status int, got, want string) {
	t.Helper()
	if status != http.StatusOK || got != want {
		t.Errorf("%s: status %d\n got %s\nwant %s", what, status, got, want)
	}
}

func TestEtcdVersionAndPrefixes(t *testing.T) {
	f := startEtcd(t, clientSettings{passwordFile: writePasswords(t, "patroni:secret\n")}, noStore)
	status, body := f.call("GET", "/version", "", "")
	wantBody(t, "version", status, body, `{"etcdserver":"3.5.0","etcdcluster":"3.5.0"}`)

	for _, prefix := range []string{"/v3", "/v3beta", "/v3alpha"} {
		status, body = f.call("POST", prefix+"/auth/authenticate", `{"name":"patroni","password":"secret"}`, "")
		var answer struct{ Token string }
		if json.Unmarshal([]byte(body), &answer); status != http.StatusOK || answer.Token == "" {
			t.Fatalf("%s: authenticate: status %d, %s", prefix, status, body)
		}
		status, body = f.call("POST", prefix+"/cluster/member/list", "{}", answer.Token)
		wantBody(t, prefix+" member list", status, body, `{"header":{"cluster_id":"14841639068965178418",`+
			`"member_id":"7","raft_term":"3"},"members":[{"ID":"7","name":"a","peerURLs":["http://192.0.2.1:2380"],`+
			`"clientURLs":["http://192.0.2.1:2379"]},{"ID":"8","name":"b","peerURLs":["http://192.0.2.2:2380"],"isLearner":true}]}`)
		status, body = f.call("POST", prefix+"/auth/status", "{}", answer.Token)
		wantBody(t, prefix+" authentication status", status, body,
			`{"header":{"cluster_id":"14841639068965178418","member_id":"7","raft_term":"3"},"enabled":true}`)
		status, _ = f.call("POST", prefix+"/cluster/member/list", "{}", "")
		wantStatus(t, "no token", status, "", http.StatusUnauthorized)
	}
	status, body = f.call("POST", "/v3/auth/authenticate", `{"name":"patroni","password":"wrong"}`, "")
	wantStatus(t, "wrong password", status, body, http.StatusBadRequest)
	if !strings.Contains(body, "etcdserver: authentication failed, invalid user ID or password") {
		t.Errorf("wrong password: %s", body)
	}

	open := startEtcd(t, clientSettings{}, noStore)
	status, body = open.call("POST", "/v3/auth/authenticate", `{"name":"patroni","password":"secret"}`, "")
	wantStatus(t, "authentication that is not enabled", status, body, http.StatusBadRequest)
	if want := `{"error":"etcdserver: authentication is not enabled","code":9,"message":"etcdserver: authentication is not enabled"}`; body != want {
		t.Errorf("authentication that is not enabled: %s", body)
	}
}

func TestEtcdMessageDecoding(t *testing.T) {
	want := &rangeRequest{keySpan: keySpan{key: []byte("a"), end: []byte("b")}, limit: 5, revision: 7,
		sortOrder: sortDescend, sortTarget: sortByMod, keysOnly: true, minMod: 3}
	for _, body := range []string{
		`{"key":"YQ==","range_end":"Yg==","limit":5,"revision":"7","sort_order":"DESCEND","sort_target":"MOD","keys_only":true,"min_mod_revision":"3"}`,
		`{"key":"YQ==","rangeEnd":"Yg==","limit":"5","revision":7,"sortOrder":2,"sortTarget":3,"keysOnly":true,"minModRevision":3}`,
		`{"key":"YQ==","rangeEnd":"Yg==","limit":"5","revision":7,"sortOrder":2,"sortTarget":3,"keysOnly":true,"minModRevision":3,"count_only":null,"unknown":{"x":[1]}}`,
	} {
		m, err := decodeMessage([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if got := m.rangeRequest(); *m.err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v", body, got, *m.err)
		}
	}
	for _, body := range []string{
		`{"key":"not base64!"}`, `{"key":1}`, `{"limit":"x"}`, `{"limit":1.5}`, `{"limit":true}`,
		`{"sort_order":"UP"}`, `{"sort_order":9}`, `{"keys_only":"yes"}`,
	} {
		m, err := decodeMessage([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if m.rangeRequest(); *m.err == nil {
			t.Errorf("%s was accepted", body)
		}
	}
	for _, body := range []string{"", "{}", "null"} {
		if m, err := decodeMessage([]byte(body)); err != nil || m.field("key") != nil {
			t.Errorf("%q: %v", body, err)
		}
	}
	for _, body := range []string{"{", "[]", `"x"`} {
		if _, err := decodeMessage([]byte(body)); err == nil {
			t.Errorf("%q was accepted", body)
		}
	}
}

func TestEtcdRange(t *testing.T) {
	var payload []byte
	f := startEtcd(t, clientSettings{}, func(kind int, p []byte) ([]byte, error) {
		if kind != workerReqRange {
			t.Errorf("request %d", kind)
		}
		payload = append([]byte(nil), p...)
		b := appendInt(nil, 9)                    // store revision
		b = appendBool(appendInt(b, 3), true)     // count, more
		b = appendCount(b, 2)                     // entries
		b = appendEntry(b, "/a", "1", 2, 4, 3, 0) // key ... lease
		return appendEntry(b, "/b", "\x00\xff", 5, 5, 1, 77), nil
	})
	status, body := f.call("POST", "/v3/kv/range", `{"key":"`+b64("/")+`","range_end":"`+b64("0")+`","limit":"2","serializable":true}`, "")
	wantBody(t, "range", status, body, `{`+fmt.Sprintf(testHeader, 9)+`,"kvs":[`+
		`{"key":"L2E=","create_revision":"2","mod_revision":"4","version":"3","value":"MQ=="},`+
		`{"key":"L2I=","create_revision":"5","mod_revision":"5","version":"1","value":"AP8=","lease":"77"}],"more":true,"count":"3"}`)
	want := appendBool(appendBool(appendInt(appendInt(nil, 2), 0), false), false)
	want = appendString(appendBool(appendString(want, []byte("/")), true), []byte("0"))
	if !bytes.Equal(payload, want) {
		t.Errorf("asked the store %x, want %x", payload, want)
	}

	// Sorted here, so without a limit for the store.
	status, body = f.call("POST", "/v3/kv/range", `{"key":"AA==","range_end":"AA==","limit":1,"sort_order":"DESCEND","sort_target":"MOD","keys_only":true}`, "")
	wantBody(t, "sorted range", status, body, `{`+fmt.Sprintf(testHeader, 9)+
		`,"kvs":[{"key":"L2I=","create_revision":"5","mod_revision":"5","version":"1","lease":"77"}],"more":true,"count":"3"}`)
	if limit := payload[:8]; !bytes.Equal(limit, make([]byte, 8)) {
		t.Errorf("a sorted range has a limit of %x for the store", limit)
	}
	if payload[16] != 1 {
		t.Error("a sorted range of keys reads the values")
	}

	status, body = f.call("POST", "/v3/kv/range", `{}`, "")
	wantStatus(t, "no key", status, body, http.StatusBadRequest)
	if want := `{"error":"etcdserver: key is not provided","code":3,"message":"etcdserver: key is not provided"}`; body != want {
		t.Errorf("no key: %s", body)
	}
}

func TestEtcdStoreErrors(t *testing.T) {
	status := 0
	f := startEtcd(t, clientSettings{}, func(int, []byte) ([]byte, error) {
		return nil, &workerError{status: status, message: "x"}
	})
	for _, c := range []struct {
		status, http, code int
		message            string
	}{
		{workerCompacted, 400, 11, "etcdserver: mvcc: required revision has been compacted"},
		{workerFuture, 400, 11, "etcdserver: mvcc: required revision is a future revision"},
		{workerNoSpace, 429, 8, "etcdserver: mvcc: database space exceeded"},
		{workerNoLease, 404, 5, "etcdserver: requested lease not found"},
		{workerLeaseExists, 400, 9, "etcdserver: lease already exists"},
		{workerDenied, 403, 7, "etcdserver: permission denied"},
	} {
		status = c.status
		got, body := f.call("POST", "/v3/kv/range", `{"key":"YQ=="}`, "")
		if want := fmt.Sprintf(`{"error":%q,"code":%d,"message":%q}`, c.message, c.code, c.message); got != c.http || body != want {
			t.Errorf("worker status %d: %d %s, want %d %s", c.status, got, body, c.http, want)
		}
	}
}

func TestEtcdPutAndDelete(t *testing.T) {
	f := startEtcd(t, clientSettings{}, noStore)

	f.raft.outcome = outcome(6, true, response(storePut, 0, false, 0, 0))
	status, body := f.call("POST", "/v3/kv/put", `{"key":"`+b64("k")+`","value":"`+b64("v")+`","lease":"42"}`, "")
	wantBody(t, "put", status, body, `{`+fmt.Sprintf(testHeader, 6)+`}`)
	if want := `{"type":"kv_txn","compare":[],"success":[{"op":"put","key":"k","value":"v","lease":42}],"failure":[]}`; f.raft.lastEntry() != want {
		t.Errorf("put: entry %s, want %s", f.raft.lastEntry(), want)
	}

	// Bytes that are not text, and the entry there was before.
	f.raft.outcome = outcome(7, true, response(storePut, 0, false, 0, 1, appendEntry(nil, "k", "v", 6, 6, 1, 42)))
	status, body = f.call("POST", "/v3/kv/put", `{"key":"`+b64("a\x00")+`","value":"`+b64("\xff")+`","prev_kv":true}`, "")
	wantBody(t, "put with prev_kv", status, body, `{`+fmt.Sprintf(testHeader, 7)+
		`,"prev_kv":{"key":"aw==","create_revision":"6","mod_revision":"6","version":"1","value":"dg==","lease":"42"}}`)
	if want := `{"type":"kv_txn","compare":[],"success":[{"op":"put","key_b64":"YQA=","value_b64":"/w==","prev_kv":true}],"failure":[]}`; f.raft.lastEntry() != want {
		t.Errorf("binary put: entry %s, want %s", f.raft.lastEntry(), want)
	}

	// <, > and & take one byte each, as the limit is on the size of the entry.
	f.raft.outcome = outcome(7, true, response(storePut, 0, false, 0, 0))
	markup := "<a>&</a>"
	status, _ = f.call("POST", "/v3/kv/put", `{"key":"`+b64("<k>")+`","value":"`+b64(markup)+`"}`, "")
	if want := `{"type":"kv_txn","compare":[],"success":[{"op":"put","key":"<k>","value":"` + markup + `"}],"failure":[]}`; status != 200 || f.raft.lastEntry() != want {
		t.Errorf("put of markup: status %d, entry %s, want %s", status, f.raft.lastEntry(), want)
	}

	f.raft.outcome = outcome(8, true, response(storeDelete, 2, false, 0, 0))
	status, body = f.call("POST", "/v3/kv/deleterange", `{"key":"`+b64("a")+`","range_end":"`+b64("b")+`"}`, "")
	wantBody(t, "delete", status, body, `{`+fmt.Sprintf(testHeader, 8)+`,"deleted":"2"}`)
	if want := `{"type":"kv_txn","compare":[],"success":[{"op":"delete","key":"a","range_end":"b"}],"failure":[]}`; f.raft.lastEntry() != want {
		t.Errorf("delete: entry %s, want %s", f.raft.lastEntry(), want)
	}

	for body, want := range map[string]string{
		`{"value":"dg=="}`: "key is not provided",
		`{"key":"aw==","value":"dg==","ignore_value":true}`: "value is provided",
		`{"key":"aw==","lease":"1","ignore_lease":true}`:    "lease is provided",
	} {
		status, got := f.call("POST", "/v3/kv/put", body, "")
		wantStatus(t, body, status, got, http.StatusBadRequest)
		if !strings.Contains(got, want) {
			t.Errorf("%s: %s, want %q", body, got, want)
		}
	}
	f.raft.writeErr = errRequestTimeout
	status, body = f.call("POST", "/v3/kv/put", `{"key":"aw=="}`, "")
	wantStatus(t, "a write whose outcome is not known", status, body, http.StatusServiceUnavailable)
}

// The transaction with which Patroni writes the leader key: put it if it is
// still ours, and otherwise, in a nested transaction, if nobody has it.
func TestEtcdPatroniLeaderTxn(t *testing.T) {
	key, name := b64("/service/demo/leader"), b64("node1")
	put := `{"request_put":{"key":"` + key + `","value":"` + name + `","lease":"99"}}`
	request := `{"compare":[{"key":"` + key + `","target":"VALUE","value":"` + name + `"}],"success":[` + put + `],` +
		`"failure":[{"request_txn":{"compare":[{"key":"` + key + `","target":"CREATE","create_revision":"0"}],` +
		`"success":[` + put + `],"failure":[]}}]}`
	f := startEtcd(t, clientSettings{}, noStore)

	f.raft.outcome = outcome(12, false, response(storeTxn, 0, true, 1, 0), response(storePut, 0, false, 0, 0))
	status, body := f.call("POST", "/v3/kv/txn", request, "")
	wantBody(t, "txn", status, body, `{`+fmt.Sprintf(testHeader, 12)+`,"responses":[{"response_txn":{"header":{},`+
		`"succeeded":true,"responses":[{"response_put":{"header":{"revision":"12"}}}]}}]}`)

	entryPut := `{"op":"put","key":"/service/demo/leader","value":"node1","lease":99}`
	want := `{"type":"kv_txn","compare":[{"key":"/service/demo/leader","target":"value","cmp":"=","value":"node1"}],` +
		`"success":[` + entryPut + `],"failure":[{"op":"txn","compare":[{"key":"/service/demo/leader",` +
		`"target":"create_revision","cmp":"=","value":0}],"success":[` + entryPut + `],"failure":[]}]}`
	if f.raft.lastEntry() != want {
		t.Errorf("entry\n%s\nwant\n%s", f.raft.lastEntry(), want)
	}

	// An outcome that is not one of this transaction must not be passed on.
	f.raft.outcome = outcome(12, true, response(storeDelete, 1, false, 0, 0))
	status, body = f.call("POST", "/v3/kv/txn", request, "")
	wantStatus(t, "outcome of something else", status, body, http.StatusInternalServerError)
}

func TestEtcdTxnChecks(t *testing.T) {
	put := func(key string) string { return `{"request_put":{"key":"` + b64(key) + `"}}` }
	del := func(key, end string) string {
		return `{"request_delete_range":{"key":"` + b64(key) + `","range_end":"` + b64(end) + `"}}`
	}
	nested := func(success, failure string) string {
		return `{"request_txn":{"success":[` + success + `],"failure":[` + failure + `]}}`
	}
	deep := put("a")
	for i := 0; i < maxTxnDepth; i++ {
		deep = nested(deep, "")
	}
	for name, c := range map[string]struct {
		success string
		want    error
	}{
		"empty":                       {"", nil},
		"two keys":                    {put("a") + "," + put("b"), nil},
		"a key twice":                 {put("a") + "," + put("a"), errDuplicateKey},
		"put and delete":              {put("b") + "," + del("a", "c"), errDuplicateKey},
		"put beside delete":           {put("c") + "," + del("a", "c"), nil},
		"delete from a key on":        {put("z") + "," + del("a", "\x00"), errDuplicateKey},
		"put in both nested branches": {nested(put("a"), put("a")), nil},
		"put again in a nested txn":   {put("a") + "," + nested("", put("a")), errDuplicateKey},
		"deleted in a nested txn":     {put("a") + "," + nested(del("a", ""), ""), errDuplicateKey},
		"in two nested txns":          {nested(put("a"), "") + "," + nested(put("a"), ""), errDuplicateKey},
		"no operation":                {"{}", errNoOperation},
		"no key":                      {`{"request_range":{}}`, errEmptyKey},
		"too many":                    {strings.TrimSuffix(strings.Repeat(`{"request_range":{"key":"YQ=="}},`, maxTxnOps+1), ","), errTooManyOps},
		"as many as allowed":          {strings.TrimSuffix(strings.Repeat(`{"request_range":{"key":"YQ=="}},`, maxTxnOps), ","), nil},
		"nested too deep":             {deep, errTooManyOps},
		"too many with a nested txn": {strings.Repeat(`{"request_range":{"key":"YQ=="}},`, maxTxnOps-2) +
			nested(put("a")+","+put("b"), ""), errTooManyOps},
		"as many as allowed with one": {strings.Repeat(`{"request_range":{"key":"YQ=="}},`, maxTxnOps-2) +
			nested(put("a"), ""), nil},
	} {
		m, err := decodeMessage([]byte(`{"success":[` + c.success + `]}`))
		if err != nil {
			t.Fatal(err)
		}
		r := m.txnRequest(1, maxTxnOps)
		if err = *m.err; err == nil {
			err = r.check(maxTxnOps)
		}
		if err == nil {
			_, _, err = checkDuplicates(r.success)
		}
		if err != c.want {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

// Elements beyond the limit are not decoded, whichever array they are in.
func TestEtcdTxnElementsAreCountedFirst(t *testing.T) {
	for _, field := range []string{"compare", "success", "failure"} {
		body := `{"` + field + `":[{}` + strings.Repeat(",{}", 100000) + `]}`
		m, err := decodeMessage([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		r := m.txnRequest(1, maxTxnOps)
		if *m.err != errTooManyOps || len(r.compare)+len(r.success)+len(r.failure) != 0 {
			t.Errorf("%s: %v, and %d elements were read", field, *m.err,
				len(r.compare)+len(r.success)+len(r.failure))
		}
		if items := m.items(field, 10, errTooManyOps); items != nil {
			t.Errorf("%s: %d elements were returned", field, len(items))
		}
	}
	for _, body := range []string{`{"success":{}}`, `{"success":1}`, `{"success":[1]}`, `{"success":"x"}`} {
		m, err := decodeMessage([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if m.txnRequest(1, maxTxnOps); *m.err == nil {
			t.Errorf("%s was accepted", body)
		}
	}
}

func TestEtcdStatusAndHealth(t *testing.T) {
	f := startEtcd(t, clientSettings{}, func(kind int, _ []byte) ([]byte, error) {
		return appendInt(appendInt(appendInt(nil, 5), 77), 4096), nil
	})
	status, body := f.call("POST", "/v3/maintenance/status", "", "")
	wantBody(t, "status", status, body, `{`+fmt.Sprintf(testHeader, 5)+`,"version":"3.5.0","dbSize":"4096","leader":"8",`+
		`"raftIndex":"21","raftTerm":"3","raftAppliedIndex":"20","dbSizeInUse":"4096"}`)

	f.leader = 0
	status, _ = f.call("GET", "/health", "", "")
	wantStatus(t, "health without a leader", status, "", http.StatusServiceUnavailable)
	status, body = f.call("GET", "/health?serializable=true", "", "")
	wantBody(t, "serializable health without a leader", status, body, `{"health":"true","reason":""}`)
}

func TestEtcdLeases(t *testing.T) {
	keys := []string{"app/a", "app/b"}
	f := startEtcd(t, clientSettings{}, func(kind int, payload []byte) ([]byte, error) {
		switch kind {
		case workerReqLease:
			if r := (answerReader{data: payload}); r.int() != 42 {
				return nil, &workerError{status: workerNoLease}
			}
			b := appendCount(appendString(appendInt(appendInt(nil, 5), 30), nil), len(keys))
			for _, k := range keys {
				b = appendString(b, []byte(k))
			}
			return b, nil
		case workerReqLeases:
			return appendInt(appendInt(appendCount(appendInt(nil, 5), 2), 42), 43), nil
		}
		return noStore(kind, payload)
	})
	header := fmt.Sprintf(testHeader, 5)

	status, body := f.call("POST", "/v3/lease/grant", `{"TTL":30,"ID":"42"}`, "")
	wantBody(t, "grant", status, body, `{`+header+`,"ID":"42","TTL":"30"}`)
	if want := `{"type":"lease_grant","lease_id":42,"ttl":30}`; f.raft.lastEntry() != want {
		t.Errorf("grant: entry %s", f.raft.lastEntry())
	}
	status, body = f.call("POST", "/v3/lease/grant", `{"TTL":"30"}`, "")
	var granted struct {
		ID int64 `json:"ID,string"`
	}
	if err := json.Unmarshal([]byte(body), &granted); err != nil || granted.ID <= 0 {
		t.Errorf("grant without an ID: %d %s", status, body)
	}
	status, body = f.call("POST", "/v3/lease/grant", `{"TTL":"9000000001"}`, "")
	wantStatus(t, "grant of too long a lease", status, body, http.StatusBadRequest)

	f.raft.left = 17
	for _, path := range []string{"/v3/lease/timetolive", "/v3/kv/lease/timetolive"} {
		status, body = f.call("POST", path, `{"ID":42,"keys":true}`, "")
		wantBody(t, path, status, body, `{`+header+`,"ID":"42","TTL":"17","grantedTTL":"30","keys":["YXBwL2E=","YXBwL2I="]}`)
	}
	status, body = f.call("POST", "/v3/lease/timetolive", `{"ID":41}`, "")
	wantBody(t, "time to live of no lease", status, body, `{`+header+`,"ID":"41","TTL":"-1"}`)
	status, body = f.call("POST", "/v3/lease/leases", `{}`, "")
	wantBody(t, "leases", status, body, `{`+header+`,"leases":[{"ID":"42"},{"ID":"43"}]}`)

	// Patroni reads one answer and expects the body to end.
	f.raft.left = 30
	status, body = f.call("POST", "/v3/lease/keepalive", `{"ID":"42"}`, "")
	wantBody(t, "keepalive", status, body, `{"result":{`+header+`,"ID":"42","TTL":"30"}}`+"\n")
	f.raft.left = 0
	status, body = f.call("POST", "/v3/lease/keepalive", `{"ID":"41"}`, "")
	wantBody(t, "keepalive of no lease", status, body, `{"result":{`+header+`,"ID":"41"}}`+"\n")

	// The second message of a stream fails.
	f.raft.left = 30
	asked := 0
	f.raft.leaseErr = func() error {
		if asked++; asked == 2 {
			return errNoLeader
		}
		return nil
	}
	status, body = f.call("POST", "/v3/lease/keepalive", `{"ID":"42"}{"ID":"42"}{"ID":"42"}`, "")
	wantBody(t, "keepalive that loses the leader", status, body, `{"result":{`+header+`,"ID":"42","TTL":"30"}}`+"\n"+
		`{"error":{"grpc_code":14,"http_code":503,"message":"etcdserver: no leader","http_status":"Service Unavailable"}}`+"\n")

	status, body = f.call("POST", "/v3/lease/revoke", `{"ID":"42"}`, "")
	wantBody(t, "revoke", status, body, `{`+header+`}`)
	if want := `{"type":"lease_revoke","lease_id":42}`; f.raft.lastEntry() != want {
		t.Errorf("revoke: entry %s", f.raft.lastEntry())
	}
	f.raft.writeErr = &workerError{status: workerTooLarge, message: "the request was carried out"}
	status, body = f.call("POST", "/v3/kv/txn", `{}`, "")
	wantStatus(t, "an outcome that is too large", status, body, http.StatusTooManyRequests)
	if want := `{"error":"pgraft: the request was carried out","code":8,"message":"pgraft: the request was carried out"}`; body != want {
		t.Errorf("an outcome that is too large: %s", body)
	}

	f.raft.writeErr = &workerError{status: workerNoLease}
	status, body = f.call("POST", "/v3/lease/revoke", `{"ID":"41"}`, "")
	wantStatus(t, "revoke of no lease", status, body, http.StatusNotFound)
}

func TestEtcdAccess(t *testing.T) {
	dir := writePasswords(t, "full:x\nreader:x\napp:x\nother:x\n")
	limits := writePasswords(t, "# comment\nreader:read\napp:full:app/\n")
	leaseKey, leasePrefix, listedFor := "app/a", "app/", ""
	f := startEtcd(t, clientSettings{passwordFile: dir, accessFile: limits}, func(kind int, payload []byte) ([]byte, error) {
		switch kind {
		case workerReqRange:
			return appendCount(appendBool(appendInt(appendInt(nil, 5), 0), false), 0), nil
		case workerReqLease:
			b := appendString(appendInt(appendInt(nil, 5), 30), []byte(leasePrefix))
			return appendString(appendCount(b, 1), []byte(leaseKey)), nil
		case workerReqLeases:
			r := answerReader{data: payload}
			listedFor = string(r.take(r.count()))
			return appendInt(appendCount(appendInt(nil, 5), 1), 42), nil
		}
		return noStore(kind, payload)
	})
	f.raft.left = 9
	basic := func(user string) string { return "Basic " + b64(user+":x") }

	key := func(k string) string { return `"key":"` + b64(k) + `"` }
	span := func(k, end string) string { return key(k) + `,"range_end":"` + b64(end) + `"` }
	compare := `{"compare":[{` + key("x") + `}]}`
	nestedPut := func(k string) string {
		return `{"failure":[{"request_txn":{"failure":[{"request_put":{` + key(k) + `}}]}}]}`
	}
	nestedCompare := `{"success":[{"request_txn":{"compare":[{` + key("x") + `}]}}]}`

	for _, c := range []struct {
		user, path, body string
		allowed          bool
	}{
		{"full", "/v3/kv/put", `{` + key("x") + `}`, true},
		{"other", "/v3/kv/put", `{` + key("x") + `}`, true}, // not listed
		{"reader", "/v3/kv/range", `{` + span("\x00", "\x00") + `}`, true},
		{"reader", "/v3/kv/put", `{` + key("x") + `}`, false},
		{"reader", "/v3/kv/deleterange", `{` + key("x") + `}`, false},
		{"reader", "/v3/kv/txn", compare, true},
		{"reader", "/v3/kv/txn", nestedPut("x"), false},
		{"reader", "/v3/lease/grant", `{"TTL":5}`, false},
		{"reader", "/v3/lease/revoke", `{"ID":1}`, false},
		{"reader", "/v3/lease/keepalive", `{"ID":1}`, false},
		{"reader", "/v3/lease/timetolive", `{"ID":1,"keys":true}`, true},
		{"app", "/v3/kv/range", `{` + key("app/a") + `}`, true},
		{"app", "/v3/kv/range", `{` + key("app") + `}`, false},
		{"app", "/v3/kv/range", `{` + span("app/", "app0") + `}`, true},
		{"app", "/v3/kv/range", `{` + span("app/", "app1") + `}`, false},
		{"app", "/v3/kv/range", `{` + span("app/", "\x00") + `}`, false},
		{"app", "/v3/kv/range", `{` + span("a", "app/z") + `}`, false},
		{"app", "/v3/kv/put", `{` + key("app/a") + `,"prev_kv":true}`, true},
		{"app", "/v3/kv/put", `{` + key("x") + `,"prev_kv":true}`, false},
		{"app", "/v3/kv/deleterange", `{` + span("app/", "app0") + `}`, true},
		{"app", "/v3/kv/deleterange", `{` + span("app/", "b") + `}`, false},
		{"app", "/v3/kv/txn", compare, false},
		{"app", "/v3/kv/txn", nestedCompare, false},
		{"app", "/v3/kv/txn", nestedPut("x"), false},
		{"app", "/v3/kv/txn", nestedPut("app/a"), true},
		{"app", "/v3/lease/timetolive", `{"ID":1,"keys":true}`, true},
		{"app", "/v3/lease/keepalive", `{"ID":1}`, true},
		{"app", "/v3/lease/revoke", `{"ID":1}`, true},
	} {
		// What the outcome is does not matter here, only whether there is one.
		before := len(f.raft.entries)
		status, body := f.call("POST", c.path, c.body, basic(c.user))
		if denied := status == http.StatusForbidden; denied == c.allowed {
			t.Errorf("%s %s %s: status %d (%s)", c.user, c.path, c.body, status, body)
		}
		if !c.allowed {
			if want := `{"error":"etcdserver: permission denied","code":7,"message":"etcdserver: permission denied"}`; body != want {
				t.Errorf("%s %s: %s", c.user, c.path, body)
			}
			if len(f.raft.entries) != before {
				t.Errorf("%s %s %s: refused, but proposed", c.user, c.path, c.body)
			}
		}
	}
	if want := `{"type":"lease_revoke","lease_id":1,"key_prefix":"app/"}`; f.raft.lastEntry() != want {
		t.Errorf("revoke by a client with a prefix: entry %s", f.raft.lastEntry())
	}

	// Whether a client may use a lease depends on the prefix it was granted
	// under.  One it may use can still have keys it may not see.
	for _, c := range []struct {
		prefix, key         string
		alive, ttl, withKey int
	}{
		{"app/", "app/a", 200, 200, 200},
		{"app/sub/", "app/sub/a", 200, 200, 200},
		{"app/", "x", 200, 200, 403},
		{"app", "app/a", 403, 403, 403},
		{"other/", "app/a", 403, 403, 403},
		{"", "app/a", 403, 403, 403},
	} {
		leasePrefix, leaseKey = c.prefix, c.key
		what := fmt.Sprintf("lease of %q with key %q: ", c.prefix, c.key)
		status, answer := f.call("POST", "/v3/lease/keepalive", `{"ID":1}`, basic("app"))
		wantStatus(t, what+"keepalive", status, answer, c.alive)
		status, answer = f.call("POST", "/v3/lease/timetolive", `{"ID":1}`, basic("app"))
		wantStatus(t, what+"time to live", status, answer, c.ttl)
		status, answer = f.call("POST", "/v3/lease/timetolive", `{"ID":1,"keys":true}`, basic("app"))
		wantStatus(t, what+"keys", status, answer, c.withKey)
		status, answer = f.call("POST", "/v3/lease/keepalive", `{"ID":1}`, basic("full"))
		wantStatus(t, what+"keepalive without a limit", status, answer, http.StatusOK)
	}
	for user, want := range map[string]string{"app": "app/", "full": "", "reader": ""} {
		status, answer := f.call("POST", "/v3/lease/leases", `{}`, basic(user))
		wantStatus(t, "leases for "+user, status, answer, http.StatusOK)
		if listedFor != want {
			t.Errorf("%s gets the leases of %q", user, listedFor)
		}
	}

	// The rest is decided where the entry is applied, so it has the prefix.
	put := `{` + key("app/a") + `,"lease":"1"}`
	for _, c := range []struct{ path, body string }{
		{"/v3/lease/grant", `{"TTL":5,"ID":9}`},
		{"/v3/kv/put", put},
		{"/v3/kv/txn", `{"failure":[{"request_txn":{"success":[{"request_put":` + put + `}]}}]}`},
		{"/v3/kv/deleterange", `{` + key("app/a") + `}`},
		{"/v3/lease/revoke", `{"ID":1}`},
	} {
		f.call("POST", c.path, c.body, basic("app"))
		limited := f.raft.lastEntry()
		f.call("POST", c.path, c.body, basic("full"))
		free := f.raft.lastEntry()
		if want := strings.TrimSuffix(free, "}") + `,"key_prefix":"app/"}`; limited != want ||
			strings.Contains(free, "key_prefix") {
			t.Errorf("%s: entry of a client with a prefix %s, of one without %s", c.path, limited, free)
		}
	}
}

func TestClientAccessPrefixes(t *testing.T) {
	high := clientAccess{prefix: []byte("\xff\xff")}
	if !high.covers(keySpan{key: []byte("\xff\xff"), end: []byte{0}}) {
		t.Error("nothing after a prefix of 0xff is without it")
	}
	if high.covers(keySpan{key: []byte("\xff"), end: []byte{0}}) {
		t.Error("a key before the prefix is let through")
	}
	carry := clientAccess{prefix: []byte("a\xff")}
	if !carry.covers(keySpan{key: []byte("a\xff"), end: []byte("b")}) ||
		carry.covers(keySpan{key: []byte("a\xff"), end: []byte("b\x00")}) {
		t.Error("the end of a prefix that ends in 0xff is wrong")
	}
}

func TestClientAccessFile(t *testing.T) {
	known := map[string]clientUser{"a": {}, "b": {}}
	limits, err := loadAccessFile(writePasswords(t, "a:read:x:y\n\n*:read\nb:full\n"), known)
	if err != nil {
		t.Fatal(err)
	}
	auth := clientAuth{access: limits}
	if got := auth.accessOf("a"); !got.readOnly || string(got.prefix) != "x:y" {
		t.Errorf("a: %+v", got)
	}
	if got := auth.accessOf("b"); got.readOnly || len(got.prefix) != 0 {
		t.Errorf("b: %+v", got)
	}
	if got := auth.accessOf("c"); !got.readOnly {
		t.Errorf("the line for everybody else has no effect: %+v", got)
	}
	for _, content := range []string{"a:read:" + strings.Repeat("x", maxAPIKeyLen+1) + "\n", "a\n", "a:\n", "a:write\n", "a:read:\n", ":read\n", "a:read\na:full\n", "c:read\n"} {
		if _, err := loadAccessFile(writePasswords(t, content), known); err == nil {
			t.Errorf("%q was accepted", content)
		}
	}
	// The limits after the first megabyte would be lost without a word.
	long := strings.Repeat("# padding\n", maxAccessFile/10+1) + "a:read\n"
	_, err = loadAccessFile(writePasswords(t, long), known)
	wantErr(t, "a file that is too large", err, "is larger than")
	if _, err := loadAccessFile(writePasswords(t, "c:read\n"), nil); err != nil {
		t.Errorf("a name that may be in a certificate was refused: %v", err)
	}
	_, err = loadClientConfig(clientSettings{listenURLs: "http://127.0.0.1:2379", accessFile: "x"}, nil)
	wantErr(t, "limits without authentication", err, "not authenticated")
}

// testWrites returns the writes of a node that forwards to a leader the test
// controls.
type testWrites struct {
	*clientWrites
	mu     sync.Mutex
	leader uint64
	term   uint64
	sent   chan string // IDs of the entries that reached the leader
}

func newTestWrites() *testWrites {
	w := &testWrites{clientWrites: newClientWrites(), leader: 2, term: 5, sent: make(chan string, 100)}
	w.status = func() (self, leader, term uint64) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return 1, w.leader, w.term
	}
	w.forward = func(leader uint64, entry []byte) error {
		id, _, ok := parseClientEntry(entry)
		if !ok {
			return errInternal
		}
		w.sent <- id
		return nil
	}
	w.propose = func(context.Context, []byte) error { return errors.New("not the leader") }
	return w
}

func (w *testWrites) lead(leader, term uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.leader, w.term = leader, term
}

func (w *testWrites) start(timeout time.Duration) chan writeResult {
	done := make(chan writeResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		data, err := w.do(ctx, []byte(`{"type":"kv_txn"}`))
		done <- writeResult{data: data, err: err}
	}()
	return done
}

func TestClientEntryIdentity(t *testing.T) {
	entry := clientEntry("api-abc-1", 9, []byte(`{"type":"x"}`))
	if want := `{"client_id":"api-abc-1","term":9,"type":"x"}`; string(entry) != want {
		t.Errorf("entry %s", entry)
	}
	if id, term, ok := parseClientEntry(entry); !ok || id != "api-abc-1" || term != 9 {
		t.Errorf("parsed as %q, %d, %v", id, term, ok)
	}
	for _, other := range []string{"", `{"type":"put","client_id":"api-1"}`, `{"client_id":"pg_1_1"}`,
		`{"client_id":"api-1"}`, `{"client_id":"api-1","term":x,"a":1}`} {
		if _, _, ok := parseClientEntry([]byte(other)); ok {
			t.Errorf("%q was taken for an entry of a client", other)
		}
	}
}

// Several writes under way: each gets the outcome of its own entry, also when
// they are applied in another order than they were made.
func TestClientWriteOutcomes(t *testing.T) {
	w := newTestWrites()
	first := w.start(5 * time.Second)
	id1 := <-w.sent
	second := w.start(5 * time.Second)
	id2 := <-w.sent
	for _, id := range []string{id2, id1} {
		if skip, awaited := w.committed(5, clientEntry(id, 5, []byte(`{"a":1}`))); skip || !awaited {
			t.Errorf("entry of %s: skip %v, awaited %v", id, skip, awaited)
		}
		if !w.awaits(id) {
			t.Errorf("%s is not waited for", id)
		}
		w.applied(id, workerOK, []byte(id))
	}
	if r := <-first; r.err != nil || string(r.data) != id1 {
		t.Errorf("first write: %q, %v", r.data, r.err)
	}
	if r := <-second; r.err != nil || string(r.data) != id2 {
		t.Errorf("second write: %q, %v", r.data, r.err)
	}
	if len(w.waiting) != 0 {
		t.Errorf("%d writes are left over", len(w.waiting))
	}
}

// The leader changes before the entry is committed: the write is tried again
// with the new one, and an entry of the first attempt that turns up later is
// skipped.
func TestClientWriteLeaderChange(t *testing.T) {
	w := newTestWrites()
	done := w.start(10 * time.Second)
	id1 := <-w.sent
	w.lead(3, 6)
	w.committed(6, nil) // the empty entry of the new leader
	id2 := <-w.sent
	if id1 == id2 {
		t.Fatal("the second attempt has the ID of the first")
	}
	if skip, awaited := w.committed(6, clientEntry(id1, 5, []byte(`{"a":1}`))); !skip || awaited {
		t.Error("the entry of the first attempt would be applied under the new leader")
	}
	w.committed(6, clientEntry(id2, 6, []byte(`{"a":1}`)))
	w.applied(id2, workerOK, []byte("done"))
	if r := <-done; r.err != nil || string(r.data) != "done" {
		t.Errorf("%q, %v", r.data, r.err)
	}
}

func TestClientWriteFailures(t *testing.T) {
	// Committed before the leader changed: it must not be tried again.
	w := newTestWrites()
	done := w.start(300 * time.Millisecond)
	id := <-w.sent
	w.committed(5, clientEntry(id, 5, []byte(`{"a":1}`)))
	w.committed(6, nil)
	if r := <-done; r.err != errRequestTimeout {
		t.Errorf("a write not applied in time: %v", r.err)
	}
	if len(w.sent) != 0 {
		t.Error("a committed write was sent again")
	}

	// No answer at all: the outcome is not known.
	done = w.start(200 * time.Millisecond)
	w.lead(2, 6)
	if r := <-done; r.err != errRequestTimeout {
		t.Errorf("a write with no answer: %v", r.err)
	}

	// A snapshot may contain it.
	w = newTestWrites()
	done = w.start(5 * time.Second)
	<-w.sent
	w.snapshotInstalled(7)
	if r := <-done; r.err != errOutcomeLost {
		t.Errorf("a write that may be in a snapshot: %v", r.err)
	}

	// The leader refuses it for good, or wants it to be sent again.
	w = newTestWrites()
	done = w.start(5 * time.Second)
	w.finishID(<-w.sent, writeResult{err: errNotProposed})
	w.finishID(<-w.sent, writeResult{err: errNoSpace})
	if r := <-done; r.err != errNoSpace {
		t.Errorf("a write that was refused: %v", r.err)
	}

	// There is no leader.
	w = newTestWrites()
	w.lead(0, 5)
	start := time.Now()
	if r := <-w.start(200 * time.Millisecond); r.err != errNoLeader {
		t.Errorf("a write without a leader: %v", r.err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("a write without a leader took %v", took)
	}
}

func TestLeaseAsker(t *testing.T) {
	leader := uint64(2)
	l := newLeaseAsker()
	l.status = func() (uint64, uint64, uint64) { return 1, leader, 5 }
	asked := 0
	l.send = func(to uint64, q leaseQuestion) error {
		asked++
		if asked == 1 {
			// It no longer leads.
			l.answered(leaseAnswer{ID: q.ID, NotLeader: true})
			return nil
		}
		l.answered(leaseAnswer{ID: q.ID + 100, Seconds: 1}) // of somebody else
		l.answered(leaseAnswer{ID: q.ID, Seconds: 30})
		l.answered(leaseAnswer{ID: q.ID, Seconds: 31}) // late
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if ttl, err := l.ask(ctx, 42, true); ttl != 30 || err != nil || asked != 2 {
		t.Errorf("got %d, %v after %d questions", ttl, err, asked)
	}

	l.send = func(to uint64, q leaseQuestion) error {
		l.answered(leaseAnswer{ID: q.ID, Unconfirmed: true})
		return nil
	}
	if _, err := l.ask(ctx, 42, true); err != errRequestTimeout {
		t.Errorf("a keepalive that was not confirmed: %v", err)
	}
	leader = 0
	short, cancelShort := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelShort()
	if _, err := l.ask(short, 42, true); err != errNoLeader {
		t.Errorf("a keepalive without a leader: %v", err)
	}
}

func TestMemberDirectory(t *testing.T) {
	path := writePasswords(t, "not JSON")
	d := &memberDirectory{known: make(map[uint64]memberInfo)}
	captureLog(t, logLevelWarn, func() { d.open(path) })
	d.learn(3, memberInfo{API: clientAPILevel, Name: "c", ClientURLs: []string{"http://192.0.2.3:2379"}})
	captureLog(t, logLevelWarn, func() {
		d.learn(4, memberInfo{API: clientAPILevel, ClientURLs: []string{"javascript:alert(1)"}})
	})
	if data, err := os.ReadFile(path); err != nil || string(data) != "not JSON" {
		t.Errorf("learn wrote the file: %q, %v", data, err)
	}
	d.save()

	again := &memberDirectory{known: make(map[uint64]memberInfo)}
	again.open(path)
	if got := again.get(3); got.Name != "c" || len(got.ClientURLs) != 1 {
		t.Errorf("after a restart: %+v", got)
	}
	if got := again.get(4); got.ClientURLs != nil {
		t.Errorf("a URL that is not valid was kept: %+v", got)
	}
	if ids := again.lacking(raftpb.ConfState{Voters: []uint64{3, 4}}, 3); len(ids) != 0 {
		t.Errorf("after a restart nodes %v are not known to support the API", ids)
	}
}

// Writes are refused while a member that takes part, whatever its role, has not
// said that it can apply them.
func TestWritesNeedEveryMembersSupport(t *testing.T) {
	d := &memberDirectory{known: make(map[uint64]memberInfo)}
	alone := raftpb.ConfState{Voters: []uint64{1}}
	if err := checkMembersSupport(d, alone, 1); err != nil {
		t.Errorf("a node by itself: %v", err)
	}
	d.learn(2, memberInfo{API: clientAPILevel})
	d.learn(3, memberInfo{Name: "older"})
	d.heard(2)
	d.heard(5)
	for _, c := range []struct {
		what string
		conf raftpb.ConfState
		want []uint64
	}{
		{"supporting voters", raftpb.ConfState{Voters: []uint64{1, 2}}, nil},
		{"an older voter", raftpb.ConfState{Voters: []uint64{1, 2, 3}}, []uint64{3}},
		{"a voter not heard of", raftpb.ConfState{Voters: []uint64{1, 2, 4}}, nil},
		{"a voter that says nothing", raftpb.ConfState{Voters: []uint64{1, 2, 5}}, []uint64{5}},
		{"an older learner", raftpb.ConfState{Voters: []uint64{1, 2}, Learners: []uint64{3}}, []uint64{3}},
		{"a voter on its way out", raftpb.ConfState{Voters: []uint64{1, 2}, VotersOutgoing: []uint64{1, 3}}, []uint64{3}},
		{"a learner to be", raftpb.ConfState{Voters: []uint64{1, 2}, LearnersNext: []uint64{3}}, []uint64{3}},
	} {
		if got := d.lacking(c.conf, 1); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: nodes %v lack support, want %v", c.what, got, c.want)
		}
		captureLog(t, logLevelWarn, func() {
			err := checkMembersSupport(d, c.conf, 1)
			if (err != nil) != (c.want != nil) || (err != nil && err.(*apiError).code != codeUnavailable) {
				t.Errorf("%s: %v", c.what, err)
			}
		})
	}
	d.learn(3, memberInfo{API: clientAPILevel, Name: "upgraded"})
	if err := checkMembersSupport(d, raftpb.ConfState{Voters: []uint64{1, 2, 3}}, 1); err != nil {
		t.Errorf("once the last member was upgraded: %v", err)
	}
}

// historyStore is a store that has only a history, one change per revision.
type historyStore struct {
	mu     sync.Mutex
	oldest int64
	events map[int64][]byte // by revision
	last   int64
	reads  int
}

func (h *historyStore) serve(kind int, payload []byte) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch kind {
	case workerReqStatus:
		return appendInt(appendInt(appendInt(nil, h.last), 77), 0), nil
	case workerReqEvents:
		h.reads++
		r := answerReader{data: payload}
		after := r.int()
		r.int()  // limit
		r.byte() // previous entries
		if atStart := r.byte() != 0; after < h.oldest-1 && !(atStart && after == h.last-1) {
			return nil, &workerError{status: workerCompacted, message: string(appendInt(nil, h.oldest))}
		}
		b := appendInt(nil, max(h.last, after))
		b = appendCount(b, int(max(h.last-after, 0)))
		for rev := after + 1; rev <= h.last; rev++ {
			b = append(b, h.events[rev]...)
		}
		return b, nil
	}
	return noStore(kind, payload)
}

func TestEtcdWatch(t *testing.T) {
	put := func(key string, rev int64) []byte {
		return appendEntry([]byte{storePut, 0}, key, "v", rev, rev, 1, 0)
	}
	h := &historyStore{oldest: 3, last: 5, events: map[int64][]byte{
		3: put("a", 3), 4: put("b", 4),
		5: appendEntry(appendEntry([]byte{storeDelete, 1}, "a", "", 0, 5, 0, 0), "a", "v", 3, 3, 1, 0),
	}}
	f := startEtcd(t, clientSettings{}, h.serve)
	go f.server.hub.run(f.server)

	open := func(create string) *bufio.Reader {
		t.Helper()
		resp, err := httpClient(t, nil).Post(f.url+"/v3/watch", "application/json",
			strings.NewReader(`{"create_request":{`+create+`}}`))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return bufio.NewReader(resp.Body)
	}
	expect := func(what string, r *bufio.Reader, want string) {
		t.Helper()
		if line, err := r.ReadString('\n'); err != nil || line != want+"\n" {
			t.Errorf("%s: %v\n got %swant %s", what, err, line, want)
		}
	}
	header := func(rev int) string { return fmt.Sprintf(testHeader, rev) }

	// From a past revision, with only the deletes and what was there before.
	past := open(`"key":"YQ==","start_revision":"3","prev_kv":true`)
	expect("created", past, `{"result":{`+header(5)+`,"created":true}}`)
	expect("past events", past, `{"result":{`+header(5)+`,"events":[`+
		`{"kv":{"key":"YQ==","create_revision":"3","mod_revision":"3","version":"1","value":"dg=="}},`+
		`{"type":"DELETE","kv":{"key":"YQ==","mod_revision":"5"},"prev_kv":{"key":"YQ==","create_revision":"3","mod_revision":"3","version":"1","value":"dg=="}}]}}`)
	deletes := open(`"key":"AA==","range_end":"AA==","start_revision":3,"filters":["NOPUT"]`)
	expect("created", deletes, `{"result":{`+header(5)+`,"created":true}}`)
	expect("deletes", deletes, `{"result":{`+header(5)+`,"events":[{"type":"DELETE","kv":{"key":"YQ==","mod_revision":"5"}}]}}`)

	// A revision that is no longer kept.
	compacted := open(`"key":"YQ==","start_revision":"2"`)
	expect("created", compacted, `{"result":{`+header(5)+`,"created":true}}`)
	expect("compacted", compacted, `{"result":{`+header(1)+`,"canceled":true,"compact_revision":"3"}}`)

	// What happens from now on reaches every watch and is read once.
	current := open(`"key":"Yg=="`)
	expect("created", current, `{"result":{`+header(5)+`,"created":true}}`)
	deadline := time.Now().Add(5 * time.Second)
	for position := int64(0); position != 5 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		position, _ = f.server.hub.state()
	}
	h.mu.Lock()
	reads := h.reads
	h.events[6], h.last = put("b", 6), 6
	h.mu.Unlock()
	f.raft.mu.Lock()
	f.raft.rev = 6
	f.raft.mu.Unlock()
	expect("new event", current, `{"result":{`+header(6)+
		`,"events":[{"kv":{"key":"Yg==","create_revision":"6","mod_revision":"6","version":"1","value":"dg=="}}]}}`)
	h.mu.Lock()
	if h.reads != reads+1 {
		t.Errorf("one change was read %d times", h.reads-reads)
	}
	h.mu.Unlock()
}

// A watch from the store's revision when the history begins only after it, as
// it does once the history was dropped.
func TestEtcdWatchAfterHistoryLoss(t *testing.T) {
	put := appendEntry([]byte{storePut, 0}, "a", "v", 5, 5, 1, 0)
	h := &historyStore{oldest: 6, last: 5, events: map[int64][]byte{5: put}}
	f := startEtcd(t, clientSettings{}, h.serve)
	go f.server.hub.run(f.server)

	watch := func(start int) *bufio.Reader {
		t.Helper()
		resp, err := httpClient(t, nil).Post(f.url+"/v3/watch", "application/json",
			strings.NewReader(fmt.Sprintf(`{"create_request":{"key":"YQ==","start_revision":"%d"}}`, start)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return bufio.NewReader(resp.Body)
	}
	expect := func(r *bufio.Reader, want string) {
		t.Helper()
		if line, err := r.ReadString('\n'); err != nil || line != want+"\n" {
			t.Errorf("%v\n got %swant %s", err, line, want)
		}
	}
	event := func(rev int) string {
		return fmt.Sprintf(`{"result":{`+testHeader+`,"events":[{"kv":{"key":"YQ==","create_revision":"%d","mod_revision":"%d","version":"1","value":"dg=="}}]}}`, rev, rev, rev)
	}
	created := `{"result":{` + fmt.Sprintf(testHeader, 5) + `,"created":true}}`

	current := watch(5)
	expect(current, created)
	expect(current, event(5))

	old := watch(4)
	expect(old, created)
	expect(old, `{"result":{`+fmt.Sprintf(testHeader, 3)+`,"canceled":true,"compact_revision":"6"}}`)

	// The next write comes once, and nothing comes twice.
	h.mu.Lock()
	h.events[6], h.last = appendEntry([]byte{storePut, 0}, "a", "v", 6, 6, 1, 0), 6
	h.mu.Unlock()
	f.raft.mu.Lock()
	f.raft.rev = 6
	f.raft.mu.Unlock()
	expect(current, event(6))
}

// A member that was just started serves no reads before it has caught up, and
// then does without being asked.
func TestEtcdCatchUp(t *testing.T) {
	var mu sync.Mutex
	applied, confirmed, clusterID := uint64(10), uint64(0), int64(0)
	f := startClientServer(t, clientSettings{}, false)
	f.server.caughtUp.Store(false)
	f.server.raft = &catchUpRaft{fakeRaft: &fakeRaft{rev: 5}, index: func() uint64 {
		mu.Lock()
		defer mu.Unlock()
		return confirmed
	}}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			mu.Lock()
			upTo, id := applied, clusterID
			mu.Unlock()
			for req := f.queue.next(upTo); req != nil; req = f.queue.next(upTo) {
				answer := appendCount(appendBool(appendInt(appendInt(nil, 5), 0), false), 0)
				if req.kind == workerReqStatus {
					answer = appendInt(appendInt(appendInt(nil, 5), id), 0)
				}
				f.queue.complete(req.id, answer, nil)
			}
		}
	}()
	go f.server.catchUp()

	refused := func(when string) {
		t.Helper()
		for path, body := range map[string]string{
			"/v3/kv/range": `{"key":"YQ==","serializable":true}`,
			"/v3/watch":    `{"create_request":{"key":"YQ=="}}`,
			"/v3/kv/txn":   `{"success":[{"request_range":{"key":"YQ=="}}]}`,
			"/v3/kv/put":   `{"key":"YQ=="}`,

			"/v3/lease/keepalive": `{"ID":1}`,
		} {
			status, answer := f.call("POST", path, body, "")
			wantStatus(t, when+": "+path, status, answer, http.StatusServiceUnavailable)
			if !strings.Contains(answer, `"code":14`) {
				t.Errorf("%s: %s answered %s", when, path, answer)
			}
		}
		for _, path := range []string{"/health", "/health?serializable=true"} {
			status, answer := f.call("GET", path, "", "")
			wantStatus(t, when+": "+path, status, answer, http.StatusServiceUnavailable)
		}
		status, answer := f.call("GET", "/version", "", "")
		wantStatus(t, when+": version", status, answer, http.StatusOK)
	}
	refused("no leader")
	mu.Lock()
	confirmed = 12
	mu.Unlock()
	time.Sleep(3 * catchUpRetryDelay)
	refused("store behind")
	mu.Lock()
	applied = 12
	mu.Unlock()
	time.Sleep(3 * catchUpRetryDelay)
	refused("cluster ID not known")
	mu.Lock()
	clusterID = 77
	mu.Unlock()
	for deadline := time.Now().Add(5 * time.Second); !f.server.caughtUp.Load() && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	// From now on such a read needs no leader.
	mu.Lock()
	confirmed = 0
	mu.Unlock()
	status, body := f.call("POST", "/v3/kv/range", `{"key":"YQ==","serializable":true}`, "")
	wantStatus(t, "serializable read once caught up", status, body, http.StatusOK)
	if !strings.Contains(body, `"cluster_id":"77"`) {
		t.Errorf("the answer lacks the cluster ID: %s", body)
	}
	status, body = f.call("GET", "/health", "", "")
	wantStatus(t, "health once caught up", status, body, http.StatusOK)
}

// catchUpRaft confirms a read index once index returns one.
type catchUpRaft struct {
	*fakeRaft
	index func() uint64
}

func (c *catchUpRaft) readIndex(ctx context.Context) (uint64, error) {
	if index := c.index(); index != 0 {
		return index, nil
	}
	return 0, errStopped
}
