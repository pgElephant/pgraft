package main

// Tests for the client users and roles of the store: what a client may do,
// how they go together with the files, and what ends when they change.  The
// changes themselves are applied by pgraft_auth.c; see test/sql/pgraft_auth.sql
// and test/t/045_etcd_auth.pl.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.etcd.io/etcd/api/v3/authpb"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type testUser struct {
	name, password string
	stamp          int64
	roles          []string
}

type testRole struct {
	name  string
	perms []authPermission
}

// authData encodes users and roles as pgraft_auth.c does.  Passwords are
// hashed with one iteration, to be quick.
func authData(revision int64, enabled bool, roles []testRole, users []testUser) []byte {
	count := func(b []byte, n int) []byte { return append(b, 0, 0, byte(n>>8), byte(n)) }
	b := appendBool(appendInt(count(nil, authFormat), revision), enabled)
	b = count(b, len(roles))
	for _, r := range roles {
		b = count(appendString(b, []byte(r.name)), len(r.perms))
		for _, p := range r.perms {
			b = appendString(appendString(append(b, byte(p.kind)), p.key), p.end)
		}
	}
	b = count(b, len(users))
	for _, u := range users {
		hashed := ""
		if u.password != "" {
			salt := []byte(fmt.Sprintf("salt of %8d", u.stamp))
			hashed = verifier{1, salt, pbkdf2(u.password, salt, 1)}.String()
		}
		b = appendInt(appendString(appendString(b, []byte(u.name)), []byte(hashed)), u.stamp)
		b = count(b, len(u.roles))
		for _, role := range u.roles {
			b = appendString(b, []byte(role))
		}
	}
	return b
}

func perm(kind int, key, end string) authPermission {
	return authPermission{kind, keySpan{key: []byte(key), end: []byte(end)}}
}

// useAuthData has the server's store of users hold data for one test.
func useAuthData(t *testing.T, data []byte) {
	t.Helper()
	clientAuthStore.load(data)
	t.Cleanup(func() { clientAuthStore.load(nil) })
}

func TestPBKDF2(t *testing.T) {
	// From RFC 7914, section 11, as far as one block goes.
	for _, c := range []struct {
		password, salt string
		iterations     int
		want           string
	}{
		{"passwd", "salt", 1, "55ac046e56e3089fec1691c22544b605f94185216dde0465e68b9d57c20dacbc"},
		{"Password", "NaCl", 80000, "4ddcd8f60b98be21830cee5ef22701f9641a4418d04c0414aeff08876b34ab56"},
	} {
		if got := hex.EncodeToString(pbkdf2(c.password, []byte(c.salt), c.iterations)); got != c.want {
			t.Errorf("pbkdf2(%q, %q, %d) = %s", c.password, c.salt, c.iterations, got)
		}
	}
}

func TestAuthVerifier(t *testing.T) {
	a := newAuthStore()
	one, err := a.newVerifier(context.Background(), "secret")
	if err != nil {
		t.Fatal(err)
	}
	two, _ := a.newVerifier(context.Background(), "secret")
	if one == two {
		t.Error("the same password gives the same hash twice")
	}
	v, err := parseVerifier(one)
	if err != nil || v.iterations != passwordIterations || len(v.salt) != passwordSaltLen || v.String() != one {
		t.Errorf("%q parses as %+v, %v", one, v, err)
	}
	for _, bad := range []string{"", "secret", "md5$1$00$00", "pbkdf2-sha256$0$00$" + strings.Repeat("00", 32), "pbkdf2-sha256$1$00$00"} {
		if _, err := parseVerifier(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestAuthRanges(t *testing.T) {
	rights := (&authState{roles: map[string][]authPermission{
		"a": {perm(permRead, "a", "c"), perm(permReadWrite, "b", "d"), perm(permWrite, "x", "")},
		"b": {perm(permRead, "d", "e"), perm(permRead, "p", "\x00")},
	}}).rightsOf([]string{"a", "b", "gone"})
	span := func(key, end string) keySpan { return keySpan{key: []byte(key), end: []byte(end)} }
	for _, c := range []struct {
		key, end    string
		read, write bool
	}{
		{"a", "", true, false}, {"b", "", true, true}, {"d", "", true, false}, {"e", "", false, false},
		{"a", "e", true, false}, {"a", "e\x00", false, false}, {"b", "d", true, true}, {"b", "d\x00", true, false},
		{"p", "\x00", true, false}, {"o", "\x00", false, false}, {"q", "zz", true, false},
		{"x", "", true, true}, {"x", "x\x00", true, true}, {"x\x00", "", true, false}, {"", "\x00", false, false},
	} {
		if got := rights.mayRead(span(c.key, c.end)); got != c.read {
			t.Errorf("mayRead(%q, %q) = %v", c.key, c.end, got)
		}
		if got := rights.mayWrite(span(c.key, c.end)); got != c.write {
			t.Errorf("mayWrite(%q, %q) = %v", c.key, c.end, got)
		}
	}
	all := (&authState{roles: map[string][]authPermission{"r": {perm(permReadWrite, "\x00", "\x00")}}}).rightsOf([]string{"r"})
	if !all.mayRead(allKeys) || !all.mayWrite(allKeys) {
		t.Error("a permission for every key does not cover every key")
	}
	if root := (&authState{}).rightsOf([]string{rootName}); !root.mayWrite(allKeys) {
		t.Error("the root role may not do everything")
	}
}

// Users of the store and clients of the files.
func TestAuthStoreAndFiles(t *testing.T) {
	a := &clientAuth{certificates: true, store: newAuthStore(), clusterKey: []byte("k"),
		access: map[string]clientAccess{"host": {readOnly: true}, "both": {}, "listed": {}, anyClient: {readOnly: true, prefix: []byte("p/")}}}
	var err error
	if a.users, err = loadPasswordFile(writePasswords(t, "filed:f\nboth:f\nlisted:f\n"), a.clusterKey); err != nil {
		t.Fatal(err)
	}
	roles := []testRole{{"app", []authPermission{perm(permReadWrite, "app/", "app0")}}}
	users := []testUser{{"app", "s", 3, []string{"app"}}, {"both", "s", 4, nil}, {"certified", "", 5, nil}, {"root", "r", 1, []string{"root"}}}
	ctx, now := context.Background(), time.Now()

	type want struct{ files, store bool }
	for _, c := range []struct {
		what string
		cred clientCredentials
		want want
	}{
		{"password of the file", clientCredentials{name: "filed", password: "f", hasPassword: true}, want{true, true}},
		{"wrong password of the file", clientCredentials{name: "filed", password: "s", hasPassword: true}, want{false, false}},
		{"password of the store", clientCredentials{name: "app", password: "s", hasPassword: true}, want{false, true}},
		{"wrong password of the store", clientCredentials{name: "app", password: "f", hasPassword: true}, want{false, false}},
		{"name in both, password of the store", clientCredentials{name: "both", password: "s", hasPassword: true}, want{false, true}},
		{"name in both, password of the file", clientCredentials{name: "both", password: "f", hasPassword: true}, want{true, false}},
		{"user without a password", clientCredentials{name: "certified", hasPassword: true}, want{false, false}},
		{"unknown name", clientCredentials{name: "x", password: "s", hasPassword: true}, want{false, false}},
		{"certificate of the store", clientCredentials{certificate: "certified", hasCertificate: true}, want{true, true}},
		{"certificate with a line", clientCredentials{certificate: "host", hasCertificate: true}, want{true, true}},
		{"certificate without one", clientCredentials{certificate: "x", hasCertificate: true}, want{true, false}},
		{"certificate for a name of the password file", clientCredentials{certificate: "filed", hasCertificate: true}, want{true, false}},
		{"the same, with the password", clientCredentials{certificate: "filed", hasCertificate: true,
			name: "filed", password: "f", hasPassword: true}, want{true, true}},
		{"certificate for a name in both files", clientCredentials{certificate: "listed", hasCertificate: true}, want{true, true}},
		{"certificate named *", clientCredentials{certificate: anyClient, hasCertificate: true}, want{true, false}},
		{"nothing", clientCredentials{}, want{false, false}},
	} {
		for _, enabled := range []bool{false, true} {
			a.store.load(authData(7, enabled, roles, users))
			_, err := a.authenticate(ctx, c.cred, now)
			ok := c.want.files
			if enabled {
				ok = c.want.store
			}
			if (err == nil) != ok || (err != nil && err != errBadToken) {
				t.Errorf("%s, enabled %v: %v", c.what, enabled, err)
			}
		}
	}

	// Requests that go on while the users are enabled, such as watches.
	for _, c := range []struct {
		cred clientCredentials
		want error
	}{
		{clientCredentials{certificate: "filed", hasCertificate: true}, errBadToken},
		{clientCredentials{certificate: "host", hasCertificate: true}, nil},
		{clientCredentials{name: "filed", password: "f", hasPassword: true}, nil},
	} {
		a.store.load(authData(7, false, roles, users))
		login, err := a.authenticate(ctx, c.cred, now)
		if err != nil || checkLogin(withLogin(ctx, login), a.accessOf(login.user)) != nil {
			t.Fatalf("%+v before the users are enabled: %v", login, err)
		}
		a.store.load(authData(8, true, roles, users))
		if err := checkLogin(withLogin(ctx, login), a.accessOf(login.user)); err != c.want {
			t.Errorf("%+v after the users are enabled: %v", login, err)
		}
	}

	// Enabled now.  A line in a file does not count for a user of the store.
	for user, w := range map[string]struct{ admin, readOnly bool }{
		"root": {true, false}, "app": {false, false}, "both": {false, true}, "filed": {false, true},
		"host": {false, true}, "gone": {false, true}, "": {false, true},
	} {
		if access := a.accessOf(user); access.admin() != w.admin || access.readOnly != w.readOnly {
			t.Errorf("%q: admin %v, read only %v", user, access.admin(), access.readOnly)
		}
	}
	if a.accessOf("filed").checkRead(keySpan{key: []byte("p/x")}) != nil || a.accessOf("gone").checkRead(keySpan{key: []byte("p/x")}) == nil {
		t.Error("the access file is not applied to the clients it is for")
	}

	// Data that cannot be read lets nobody in on the strength of it.
	captureLog(t, logLevelError, func() { a.store.load([]byte("damaged")) })
	if _, err := a.authenticate(ctx, clientCredentials{name: "root", password: "r", hasPassword: true}, now); err != errBadToken {
		t.Errorf("with damaged data: %v", err)
	}
}

func TestAuthTokensAndPasswordsEnd(t *testing.T) {
	a := &clientAuth{store: newAuthStore(), clusterKey: []byte("k")}
	app := testUser{"app", "s", 3, nil}
	load := func(users ...testUser) { a.store.load(authData(9, true, nil, users)) }
	load(app)
	ctx, now := context.Background(), time.Now()
	token, err := a.login(ctx, "app", "s", now)
	if err != nil {
		t.Fatal(err)
	}
	withToken := func() error {
		_, err := a.authenticate(ctx, clientCredentials{token: token}, now)
		return err
	}
	if withToken() != nil {
		t.Error("the token is refused")
	}
	other := &clientAuth{store: a.store, clusterKey: []byte("other")}
	if _, ok := other.checkToken(a.storeState(), token, now); ok {
		t.Error("another cluster accepts the token")
	}
	if len(a.store.proven) != 1 {
		t.Error("the password is not remembered")
	}

	app.roles = []string{"x"}
	load(app)
	if withToken() != nil || len(a.store.proven) != 1 {
		t.Error("a change of roles ends the login")
	}
	app.stamp = 8 // the same password set again, or the user added again
	load(app)
	if withToken() != errBadToken || len(a.store.proven) != 0 {
		t.Error("a new password does not end the login")
	}
	load()
	if withToken() != errBadToken {
		t.Error("the token of a deleted user is accepted")
	}

	// When it is not the caller's turn the time limit holds.
	load(app)
	for range maxHashing {
		a.store.hashing <- struct{}{}
	}
	short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if _, err := a.login(short, "app", "s", now); err != errRequestTimeout {
		t.Errorf("without a turn: %v", err)
	}
}

// A write whose rights changed on the way is checked again.
func TestAuthWriteIsCheckedAgain(t *testing.T) {
	roles := []testRole{{"app", []authPermission{perm(permReadWrite, "app/", "app0")}}}
	users := []testUser{{"app", "s", 3, []string{"app"}}}
	useAuthData(t, authData(5, true, roles, users))
	f := startEtcd(t, clientSettings{}, noStore)
	f.raft.outcome = outcome(6, true, response(storePut, 0, false, 0, 0))
	put := `{"key":"` + b64("app/a") + `","value":"` + b64("1") + `"}`
	auth := basicAuth("app", "s")

	status, body := f.call("POST", "/v3/kv/put", put, auth)
	wantStatus(t, "put", status, body, http.StatusOK)
	if e := f.raft.lastEntry(); !strings.HasSuffix(e, `"auth_rev":5,"auth_user":"app"}`) {
		t.Errorf("the entry is %s", e)
	}

	raft := &changingRaft{fakeRaft: f.raft}
	f.server.raft = raft
	raft.change = func() { clientAuthStore.load(authData(6, true, roles, users)) }
	status, body = f.call("POST", "/v3/kv/put", put, auth)
	wantStatus(t, "put across a change", status, body, http.StatusOK)
	if e := f.raft.lastEntry(); !strings.Contains(e, `"auth_rev":6,`) {
		t.Errorf("the second entry is %s", e)
	}
	raft.change = func() { clientAuthStore.load(authData(7, true, nil, users)) }
	status, body = f.call("POST", "/v3/kv/put", put, auth)
	wantStatus(t, "put across the loss of a role", status, body, http.StatusForbidden)
	raft.change = func() { clientAuthStore.load(authData(8, true, roles, []testUser{{"app", "new", 8, []string{"app"}}})) }
	clientAuthStore.load(authData(7, true, roles, users))
	status, body = f.call("POST", "/v3/kv/put", put, auth)
	wantStatus(t, "put across a new password", status, body, http.StatusUnauthorized)
}

// changingRaft answers the next write as one that a change came before.
type changingRaft struct {
	*fakeRaft
	change func()
}

func (r *changingRaft) write(ctx context.Context, members []byte) ([]byte, error) {
	if change := r.change; change != nil {
		r.change = nil
		change()
		return nil, &workerError{status: workerAuth + authChanged}
	}
	return r.fakeRaft.write(ctx, members)
}

func TestAuthRequests(t *testing.T) {
	roles := []testRole{{"app", []authPermission{perm(permRead, "a", ""), perm(permReadWrite, "b", "\x00")}}}
	users := []testUser{{"app", "s", 3, []string{"app"}}, {"root", "r", 1, []string{"root"}}}
	useAuthData(t, authData(5, true, roles, users))
	f := startEtcd(t, clientSettings{}, func(int, []byte) ([]byte, error) { return nil, nil })
	root, app := basicAuth("root", "r"), basicAuth("app", "s")

	for _, c := range []struct {
		path, body, auth, want string
	}{
		{"status", `{}`, root, `"enabled":true,"authRevision":"5"}`},
		{"user/list", `{}`, root, `"users":["app","root"]}`},
		{"user/get", `{"name":"app"}`, root, `"roles":["app"]}`},
		{"user/get", `{"name":"app"}`, app, `"roles":["app"]}`},
		{"role/list", `{}`, root, `"roles":["app"]}`},
		{"role/get", `{"role":"app"}`, app, `"perm":[{"key":"YQ=="},{"permType":"READWRITE","key":"Yg==","range_end":"AA=="}]}`},
	} {
		status, body := f.call("POST", "/v3/auth/"+c.path, c.body, c.auth)
		wantStatus(t, c.path, status, body, http.StatusOK)
		if !strings.HasSuffix(body, c.want) {
			t.Errorf("%s answered %s", c.path, body)
		}
	}

	// The entries.
	for _, c := range []struct{ path, body, want string }{
		{"enable", `{}`, `{"type":"auth","op":"enable","auth_rev":5}`},
		{"disable", `{}`, `{"type":"auth","op":"disable","auth_rev":5}`},
		{"user/add", `{"name":"u","options":{"no_password":true}}`, `{"type":"auth","op":"user_add","user":"u","auth_rev":5}`},
		{"user/delete", `{"name":"u"}`, `{"type":"auth","op":"user_delete","user":"u","auth_rev":5}`},
		{"user/grant", `{"user":"u","role":"r"}`, `{"type":"auth","op":"user_grant","user":"u","role":"r","auth_rev":5}`},
		{"user/revoke", `{"name":"u","role":"r"}`, `{"type":"auth","op":"user_revoke","user":"u","role":"r","auth_rev":5}`},
		{"role/add", `{"name":"r"}`, `{"type":"auth","op":"role_add","role":"r","auth_rev":5}`},
		{"role/delete", `{"role":"r"}`, `{"type":"auth","op":"role_delete","role":"r","auth_rev":5}`},
		{"role/grant", `{"name":"r","perm":{"key":"YQ=="}}`,
			`{"type":"auth","op":"role_grant","role":"r","perm":0,"key":"61","end":"","auth_rev":5}`},
		{"role/grant", `{"name":"r","perm":{"permType":"WRITE","key":"YQ==","rangeEnd":"AA=="}}`,
			`{"type":"auth","op":"role_grant","role":"r","perm":1,"key":"61","end":"00","auth_rev":5}`},
		{"role/revoke", `{"role":"r","key":"YQ==","range_end":"Yg=="}`,
			`{"type":"auth","op":"role_revoke","role":"r","key":"61","end":"62","auth_rev":5}`},
	} {
		status, body := f.call("POST", "/v3/auth/"+c.path, c.body, root)
		wantStatus(t, c.path, status, body, http.StatusOK)
		if got := f.raft.lastEntry(); got != c.want {
			t.Errorf("%s wrote %s", c.path, got)
		}
		before := len(f.raft.entries)
		status, body = f.call("POST", "/v3/auth/"+c.path, c.body, app)
		wantStatus(t, c.path+" by another user", status, body, http.StatusForbidden)
		if len(f.raft.entries) != before {
			t.Errorf("%s by another user was written", c.path)
		}
	}

	// A password goes into the entry as a hash only.
	for _, path := range []string{"user/add", "user/changepw"} {
		status, body := f.call("POST", "/v3/auth/"+path, `{"name":"u","password":"hunter2"}`, root)
		wantStatus(t, path, status, body, http.StatusOK)
		var e struct{ Verifier string }
		if err := json.Unmarshal([]byte(f.raft.lastEntry()), &e); err != nil {
			t.Fatal(err)
		}
		if _, err := parseVerifier(e.Verifier); err != nil || strings.Contains(f.raft.lastEntry(), "hunter2") {
			t.Errorf("%s wrote %s", path, f.raft.lastEntry())
		}
	}

	for _, c := range []struct{ path, body, want string }{
		{"user/add", `{"password":"x"}`, "etcdserver: user name is empty"},
		{"user/add", `{"name":"u"}`, "pgraft: the password must not be empty"},
		{"user/add", `{"name":"` + strings.Repeat("u", 256) + `","password":"x"}`, "pgraft: the name of a user"},
		{"user/get", `{"name":"x"}`, "etcdserver: user name not found"},
		{"role/get", `{"role":"x"}`, "etcdserver: role name not found"},
		{"role/add", `{}`, "etcdserver: role name is empty"},
		{"role/grant", `{"name":"r"}`, "etcdserver: permission not given"},
		{"role/grant", `{"name":"r","perm":{"key":"Yg==","range_end":"YQ=="}}`, "etcdserver: invalid auth management"},
	} {
		status, body := f.call("POST", "/v3/auth/"+c.path, c.body, root)
		wantStatus(t, c.path+c.body[:2], status, body, http.StatusBadRequest)
		if !strings.Contains(body, c.want) {
			t.Errorf("%s %s answered %s", c.path, c.body, body)
		}
	}
}

// A write that returns what was there before needs the right to read it.
func TestAuthPrevKVReads(t *testing.T) {
	roles := []testRole{
		{"writer", []authPermission{perm(permWrite, "a/", "a0")}},
		{"both", []authPermission{perm(permReadWrite, "a/", "a0")}},
		{"half", []authPermission{perm(permWrite, "a/", "a0"), perm(permRead, "a/k", "")}}}
	users := []testUser{{"writer", "s", 3, []string{"writer"}}, {"both", "s", 4, []string{"both"}}, {"half", "s", 5, []string{"half"}}}
	useAuthData(t, authData(5, true, roles, users))
	f := startEtcd(t, clientSettings{}, noStore)
	conn := dialGRPC(t, f.url, insecure.NewCredentials())
	kv := etcdserverpb.NewKVClient(conn)

	put := func(prev bool) *etcdserverpb.PutRequest {
		return &etcdserverpb.PutRequest{Key: []byte("a/k"), Value: []byte("v"), PrevKv: prev}
	}
	del := func(prev bool) *etcdserverpb.DeleteRangeRequest {
		return &etcdserverpb.DeleteRangeRequest{Key: []byte("a/"), RangeEnd: []byte("a0"), PrevKv: prev}
	}
	putOp := func(prev bool) *etcdserverpb.RequestOp {
		return &etcdserverpb.RequestOp{Request: &etcdserverpb.RequestOp_RequestPut{RequestPut: put(prev)}}
	}
	delOp := func(prev bool) *etcdserverpb.RequestOp {
		return &etcdserverpb.RequestOp{Request: &etcdserverpb.RequestOp_RequestDeleteRange{RequestDeleteRange: del(prev)}}
	}
	nested := func(op *etcdserverpb.RequestOp) *etcdserverpb.TxnRequest {
		return &etcdserverpb.TxnRequest{Failure: []*etcdserverpb.RequestOp{{Request: &etcdserverpb.RequestOp_RequestTxn{
			RequestTxn: &etcdserverpb.TxnRequest{Success: []*etcdserverpb.RequestOp{op}}}}}}
	}
	call := func(ctx context.Context, m any) (err error) {
		switch m := m.(type) {
		case *etcdserverpb.PutRequest:
			_, err = kv.Put(ctx, m)
		case *etcdserverpb.DeleteRangeRequest:
			_, err = kv.DeleteRange(ctx, m)
		case *etcdserverpb.TxnRequest:
			_, err = kv.Txn(ctx, m)
		}
		return err
	}

	key, end := `"key":"`+b64("a/k")+`"`, `"key":"`+b64("a/")+`","range_end":"`+b64("a0")+`"`
	prev := `,"prev_kv":true`
	nestedBody := func(op string) string {
		return `{"failure":[{"request_txn":{"success":[{` + op + `}]}}]}`
	}
	for _, c := range []struct {
		what, path, body string
		message          any
		allowed          string // the users that may
	}{
		{"put", "put", `{` + key + `}`, put(false), "writer both half"},
		{"put, prev_kv", "put", `{` + key + prev + `}`, put(true), "both half"},
		{"delete", "deleterange", `{` + end + `}`, del(false), "writer both half"},
		{"delete, prev_kv", "deleterange", `{` + end + prev + `}`, del(true), "both"},
		{"nested put", "txn", nestedBody(`"request_put":{` + key + `}`), nested(putOp(false)), "writer both half"},
		{"nested put, prev_kv", "txn", nestedBody(`"request_put":{` + key + prev + `}`), nested(putOp(true)), "both half"},
		{"nested delete", "txn", nestedBody(`"request_delete_range":{` + end + `}`), nested(delOp(false)), "writer both half"},
		{"nested delete, prev_kv", "txn", nestedBody(`"request_delete_range":{` + end + prev + `}`), nested(delOp(true)), "both"},
	} {
		for _, user := range []string{"writer", "both", "half"} {
			// Only whether it is refused matters, not the outcome.
			allowed := strings.Contains(c.allowed, user)
			before := len(f.raft.entries)
			got, body := f.call("POST", "/v3/kv/"+c.path, c.body, basicAuth(user, "s"))
			if (got == http.StatusForbidden) == allowed {
				t.Errorf("%s by %s: status %d (%s)", c.what, user, got, body)
			}
			err := call(grpcContext(t, "authorization", basicAuth(user, "s")), c.message)
			if (status.Code(err) == codes.PermissionDenied) == allowed {
				t.Errorf("%s by %s over gRPC: %v", c.what, user, err)
			}
			if !allowed && len(f.raft.entries) != before {
				t.Errorf("%s by %s was refused, but proposed", c.what, user)
			}
		}
	}
}

func TestAuthEndsWatches(t *testing.T) {
	roles := []testRole{{"a", []authPermission{perm(permRead, "a", "")}}, {"b", []authPermission{perm(permRead, "b", "")}}}
	user := testUser{"app", "s", 3, []string{"a", "b"}}
	useAuthData(t, authData(5, true, roles, []testUser{user}))
	f := startEtcd(t, clientSettings{}, func(kind int, _ []byte) ([]byte, error) {
		return appendInt(appendInt(appendInt(nil, 5), 1), 0), nil
	})
	req, err := http.NewRequest("POST", f.url+"/v3/watch", strings.NewReader(
		`{"create_request":{"key":"`+b64("a")+`"}}{"create_request":{"key":"`+b64("b")+`"}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", basicAuth("app", "s"))
	resp, err := httpClient(t, nil).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	next := func() string {
		var m json.RawMessage
		if err := dec.Decode(&m); err != nil {
			return err.Error()
		}
		return string(m)
	}
	for range 2 {
		if m := next(); !strings.Contains(m, `"created":true`) {
			t.Fatalf("got %s", m)
		}
	}
	user.roles = []string{"a"}
	clientAuthStore.load(authData(6, true, roles, []testUser{user}))
	if m := next(); !strings.Contains(m, `"watch_id":"1"`) || !strings.Contains(m, `"canceled":true`) || !strings.Contains(m, "PermissionDenied") {
		t.Errorf("after the loss of a role: %s", m)
	}
	clientAuthStore.load(authData(7, true, roles, nil))
	if m := next(); !strings.Contains(m, errBadToken.message) {
		t.Errorf("after the loss of the user: %s", m)
	}
}

// The same calls over gRPC make the same entries and answers.
func TestAuthOverGRPC(t *testing.T) {
	roles := []testRole{{"app", []authPermission{perm(permRead, "a", ""), perm(permReadWrite, "b", "\x00")}}}
	users := []testUser{{"app", "s", 3, []string{"app"}}, {"root", "r", 1, []string{"root"}}}
	useAuthData(t, authData(5, true, roles, users))
	f := startEtcd(t, clientSettings{}, func(int, []byte) ([]byte, error) { return nil, nil })
	auth := etcdserverpb.NewAuthClient(dialGRPC(t, f.url, insecure.NewCredentials()))
	login := func(name, password string) context.Context {
		r, err := auth.Authenticate(grpcContext(t), &etcdserverpb.AuthenticateRequest{Name: name, Password: password})
		if err != nil {
			t.Fatal(err)
		}
		return grpcContext(t, "token", r.Token)
	}
	root, app := login("root", "r"), login("app", "s")
	_, err := auth.Authenticate(grpcContext(t), &etcdserverpb.AuthenticateRequest{Name: "app", Password: "r"})
	wantCode(t, "a wrong password", err, codes.InvalidArgument, errAuthFailed.message)

	key, end := []byte("a"), []byte("b")
	for _, c := range []struct {
		want string
		call func(ctx context.Context) error
	}{
		{`"op":"enable"`, func(ctx context.Context) error {
			_, err := auth.AuthEnable(ctx, &etcdserverpb.AuthEnableRequest{})
			return err
		}},
		{`"op":"disable"`, func(ctx context.Context) error {
			_, err := auth.AuthDisable(ctx, &etcdserverpb.AuthDisableRequest{})
			return err
		}},
		{`"op":"user_add","user":"u"`, func(ctx context.Context) error {
			_, err := auth.UserAdd(ctx, &etcdserverpb.AuthUserAddRequest{Name: "u", Options: &authpb.UserAddOptions{NoPassword: true}})
			return err
		}},
		{`"op":"user_password","user":"u","verifier":"pbkdf2-sha256$600000$`, func(ctx context.Context) error {
			_, err := auth.UserChangePassword(ctx, &etcdserverpb.AuthUserChangePasswordRequest{Name: "u", Password: "x"})
			return err
		}},
		{`"op":"user_delete","user":"u"`, func(ctx context.Context) error {
			_, err := auth.UserDelete(ctx, &etcdserverpb.AuthUserDeleteRequest{Name: "u"})
			return err
		}},
		{`"op":"user_grant","user":"u","role":"r"`, func(ctx context.Context) error {
			_, err := auth.UserGrantRole(ctx, &etcdserverpb.AuthUserGrantRoleRequest{User: "u", Role: "r"})
			return err
		}},
		{`"op":"user_revoke","user":"u","role":"r"`, func(ctx context.Context) error {
			_, err := auth.UserRevokeRole(ctx, &etcdserverpb.AuthUserRevokeRoleRequest{Name: "u", Role: "r"})
			return err
		}},
		{`"op":"role_add","role":"r"`, func(ctx context.Context) error {
			_, err := auth.RoleAdd(ctx, &etcdserverpb.AuthRoleAddRequest{Name: "r"})
			return err
		}},
		{`"op":"role_delete","role":"r"`, func(ctx context.Context) error {
			_, err := auth.RoleDelete(ctx, &etcdserverpb.AuthRoleDeleteRequest{Role: "r"})
			return err
		}},
		{`"op":"role_grant","role":"r","perm":2,"key":"61","end":"62"`, func(ctx context.Context) error {
			_, err := auth.RoleGrantPermission(ctx, &etcdserverpb.AuthRoleGrantPermissionRequest{Name: "r",
				Perm: &authpb.Permission{PermType: authpb.READWRITE, Key: key, RangeEnd: end}})
			return err
		}},
		{`"op":"role_revoke","role":"r","key":"61","end":"62"`, func(ctx context.Context) error {
			_, err := auth.RoleRevokePermission(ctx, &etcdserverpb.AuthRoleRevokePermissionRequest{Role: "r", Key: key, RangeEnd: end})
			return err
		}},
	} {
		if err := c.call(root); err != nil || !strings.HasPrefix(f.raft.lastEntry(), `{"type":"auth",`+c.want) {
			t.Errorf("%s: %v, entry %s", c.want, err, f.raft.lastEntry())
		}
		before := len(f.raft.entries)
		wantCode(t, c.want+" by another user", c.call(app), codes.PermissionDenied, errPermissionDenied.message)
		if len(f.raft.entries) != before {
			t.Errorf("%s by another user was written", c.want)
		}
	}
	_, err = auth.RoleGrantPermission(root, &etcdserverpb.AuthRoleGrantPermissionRequest{Name: "r"})
	wantCode(t, "no permission", err, codes.InvalidArgument, errPermNotGiven.message)

	if r, err := auth.UserList(root, &etcdserverpb.AuthUserListRequest{}); err != nil || !slices.Equal(r.Users, []string{"app", "root"}) {
		t.Errorf("users: %v, %v", r, err)
	}
	if r, err := auth.UserGet(app, &etcdserverpb.AuthUserGetRequest{Name: "app"}); err != nil || !slices.Equal(r.Roles, []string{"app"}) {
		t.Errorf("user: %v, %v", r, err)
	}
	if r, err := auth.RoleList(root, &etcdserverpb.AuthRoleListRequest{}); err != nil || !slices.Equal(r.Roles, []string{"app"}) {
		t.Errorf("roles: %v, %v", r, err)
	}
	if r, err := auth.RoleGet(app, &etcdserverpb.AuthRoleGetRequest{Role: "app"}); err != nil || len(r.Perm) != 2 ||
		r.Perm[0].PermType != authpb.READ || r.Perm[1].PermType != authpb.READWRITE || string(r.Perm[1].RangeEnd) != "\x00" {
		t.Errorf("role: %v, %v", r, err)
	}
	if r, err := auth.AuthStatus(app, &etcdserverpb.AuthStatusRequest{}); err != nil || !r.Enabled || r.AuthRevision != 5 {
		t.Errorf("status: %v, %v", r, err)
	}
}

// What a gRPC client has begun ends with its rights.
func TestAuthEndsGRPC(t *testing.T) {
	roles := []testRole{{"app", []authPermission{perm(permReadWrite, "a", "")}}}
	user := testUser{"app", "s", 3, []string{"app"}}
	useAuthData(t, authData(5, true, roles, []testUser{user}))
	f := startEtcd(t, clientSettings{}, func(kind int, payload []byte) ([]byte, error) {
		switch kind {
		case workerReqStatus:
			return appendInt(appendInt(appendInt(nil, 5), 1), 0), nil
		case workerReqLease:
			return nil, &workerError{status: workerNoLease}
		}
		return emptyRange(kind, payload)
	})
	f.raft.left = 9
	conn := dialGRPC(t, f.url, insecure.NewCredentials())
	r, err := etcdserverpb.NewAuthClient(conn).Authenticate(grpcContext(t), &etcdserverpb.AuthenticateRequest{Name: "app", Password: "s"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := grpcContext(t, "token", r.Token)
	watch := func() etcdserverpb.Watch_WatchClient {
		w, err := etcdserverpb.NewWatchClient(conn).Watch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		w.Send(&etcdserverpb.WatchRequest{RequestUnion: &etcdserverpb.WatchRequest_CreateRequest{
			CreateRequest: &etcdserverpb.WatchCreateRequest{Key: []byte("a")}}})
		if m, err := w.Recv(); err != nil || !m.Created || m.Canceled {
			t.Fatalf("watch: %v, %v", m, err)
		}
		return w
	}
	w := watch()
	alive, err := etcdserverpb.NewLeaseClient(conn).LeaseKeepAlive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	alive.Send(&etcdserverpb.LeaseKeepAliveRequest{ID: 42})
	if m, err := alive.Recv(); err != nil || m.TTL != 9 {
		t.Fatalf("keepalive: %v, %v", m, err)
	}

	user.roles = nil
	clientAuthStore.load(authData(6, true, roles, []testUser{user}))
	if m, err := w.Recv(); err != nil || !m.Canceled || m.CancelReason != watchDenied {
		t.Errorf("a watch after the loss of the role: %v, %v", m, err)
	}
	user.roles = []string{"app"}
	clientAuthStore.load(authData(7, true, roles, []testUser{user}))
	w = watch()

	// A write whose user gets another password on the way.
	kv := etcdserverpb.NewKVClient(conn)
	raft := &changingRaft{fakeRaft: f.raft}
	f.server.raft = raft
	user.stamp = 8
	raft.change = func() { clientAuthStore.load(authData(8, true, roles, []testUser{user})) }
	_, err = kv.Put(ctx, &etcdserverpb.PutRequest{Key: []byte("a")})
	wantCode(t, "a write across a new password", err, codes.Unauthenticated, errBadToken.message)
	_, err = w.Recv()
	wantCode(t, "the watch", err, codes.Unauthenticated, errBadToken.message)
	alive.Send(&etcdserverpb.LeaseKeepAliveRequest{ID: 42})
	_, err = alive.Recv()
	wantCode(t, "the keepalive", err, codes.Unauthenticated, errBadToken.message)
	_, err = kv.Range(ctx, &etcdserverpb.RangeRequest{Key: []byte("a")})
	wantCode(t, "the token", err, codes.Unauthenticated, errBadToken.message)
}

// A password that has to be hashed is checked by the handler of the call, so
// that the other calls of the connection go on.
func TestAuthPasswordOverGRPC(t *testing.T) {
	roles := []testRole{{"app", []authPermission{perm(permReadWrite, "a", "")}}}
	users := []testUser{{"app", "s", 3, []string{"app"}}, {"other", "o", 4, []string{"app"}}}
	useAuthData(t, authData(5, true, roles, users))
	f := startEtcd(t, clientSettings{}, emptyRange)
	conn := dialGRPC(t, f.url, insecure.NewCredentials())
	kv := etcdserverpb.NewKVClient(conn)
	get := func(name, password string) error {
		_, err := kv.Range(grpcContext(t, "authorization", basicAuth(name, password)), &etcdserverpb.RangeRequest{Key: []byte("a")})
		return err
	}
	if err := get("app", "s"); err != nil {
		t.Errorf("with a password: %v", err)
	}
	if n, m := f.server.strangers.Load(), f.server.grpc.strangers.Load(); n != 0 || m != 0 {
		t.Errorf("%d connections and %d calls count as not authenticated", n, m)
	}

	for range maxHashing {
		clientAuthStore.hashing <- struct{}{}
	}
	waiting := make(chan error)
	go func() { waiting <- get("other", "o") }()
	for i := 0; f.server.grpc.strangers.Load() == 0; i++ {
		if i == 500 {
			t.Fatal("the call that waits is not there")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := get("app", "s"); err != nil {
		t.Errorf("while another call waits: %v", err)
	}
	for range maxHashing {
		<-clientAuthStore.hashing
	}
	if err := <-waiting; err != nil {
		t.Errorf("the call that waited: %v", err)
	}
	captureLog(t, logLevelWarn, func() {
		wantCode(t, "a wrong password", get("app", "x"), codes.Unauthenticated, errBadToken.message)
	})
	for i := 0; f.server.grpc.calls.Load() != 0 || f.server.grpc.strangers.Load() != 0; i++ {
		if i == 500 {
			t.Fatalf("%d calls are still counted, %d of strangers", f.server.grpc.calls.Load(), f.server.grpc.strangers.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The metrics ask for the same authentication.
func TestAuthOfMetrics(t *testing.T) {
	setStoreReport(t, nil)
	useAuthData(t, authData(5, true, nil, []testUser{{"monitoring", "m", 3, nil}}))
	f := startClientServer(t, clientSettings{}, true)
	for auth, want := range map[string]int{"": http.StatusUnauthorized, basicAuth("monitoring", "x"): http.StatusUnauthorized,
		basicAuth("monitoring", "m"): http.StatusOK} {
		status, body := f.call("GET", "/metrics", "", auth)
		wantStatus(t, "metrics with "+auth, status, body, want)
	}
}

func TestAuthEntriesNeedSupport(t *testing.T) {
	entry := func(members string) []byte { return clientEntry("api-x-1", 3, []byte(members)) }
	if !needsAuthStore(entry(`{"type":"auth","op":"enable"}`)) {
		t.Error("a change of the users needs no support")
	}
	put := entry(`{"type":"kv_txn","success":[{"value":"\"type\":\"auth\""}]}`)
	if needsAuthStore(put) {
		t.Error("a write needs support without users")
	}
	useAuthData(t, authData(1, false, nil, nil))
	if !needsAuthStore(put) {
		t.Error("a write needs no support although there have been users")
	}
}

func TestAuthRangesMerge(t *testing.T) {
	got := mergeRanges([]keyRange{{[]byte("c"), []byte("d")}, {[]byte("a"), []byte("b")}, {[]byte("b"), []byte("c")}, {[]byte("x"), nil}, {[]byte("y"), []byte("z")}})
	want := keyRanges{{[]byte("a"), []byte("d")}, {[]byte("x"), nil}}
	if !slices.EqualFunc(got, want, func(a, b keyRange) bool {
		return string(a.start) == string(b.start) && string(a.end) == string(b.end)
	}) {
		t.Errorf("merged to %q", got)
	}
}

func basicAuth(name, password string) string { return "Basic " + b64(name+":"+password) }
