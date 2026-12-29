package main

// Tests for the client server: its settings, authentication, limits and
// shutdown, over the loopback interface, and the queue to the worker.  A
// goroutine stands in for the background worker.

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

const testMaxBody = 1024

// clientFixture is a running client server.
type clientFixture struct {
	t      *testing.T
	server *clientServer
	queue  *workerQueue
	url    string
	leader uint64
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func mustLoadClientConfig(t *testing.T, s clientSettings) *clientConfig {
	t.Helper()
	cfg, err := loadClientConfig(s, []byte("cluster key"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil {
		t.Fatal("loadClientConfig returned no configuration")
	}
	return cfg
}

// startClientServer starts a server with the settings, on a free port unless
// they name one, and with extra routes.  With worker set, something answers
// the queue.
func startClientServer(t *testing.T, s clientSettings, worker bool, routes ...clientRoute) *clientFixture {
	t.Helper()
	if s.listenURLs == "" {
		s.listenURLs = "http://" + freeAddr(t)
	}
	if s.maxConnections == 0 {
		s.maxConnections = 50
	}
	if s.requestTimeout == 0 {
		s.requestTimeout = 5 * time.Second
	}
	f := &clientFixture{t: t, queue: newWorkerQueue(), url: s.listenURLs, leader: 1}
	f.server = newClientServer(mustLoadClientConfig(t, s), f.queue,
		func() uint64 { return f.leader }, func() int64 { return testMaxBody })
	f.server.caughtUp.Store(true)
	for _, r := range routes {
		f.server.addRoute(r)
	}
	if err := f.server.start(); err != nil {
		t.Fatal(err)
	}
	stopWorker := make(chan struct{})
	if worker {
		go func() {
			for {
				select {
				case <-stopWorker:
					return
				case <-time.After(time.Millisecond):
				}
				for req := f.queue.next(0); req != nil; req = f.queue.next(0) {
					f.queue.complete(req.id, req.payload, nil)
				}
			}
		}()
	}
	t.Cleanup(func() {
		close(stopWorker)
		f.server.stop()
	})
	return f
}

// httpClient returns a client that shares no connection with another test.
func httpClient(t *testing.T, cfg *tls.Config) *http.Client {
	transport := &http.Transport{TLSClientConfig: cfg}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 20 * time.Second}
}

// call sends a request and returns the status and body.
func (f *clientFixture) call(method, path, body, authorization string) (int, string) {
	f.t.Helper()
	req, err := http.NewRequest(method, f.url+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	// The server allows a limited number of connections, idle ones included.
	client := httpClient(f.t, nil)
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		f.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp.StatusCode, string(data)
}

func wantStatus(t *testing.T, what string, got int, body string, want int) {
	t.Helper()
	if got != want {
		t.Errorf("%s: status %d, want %d (%s)", what, got, want, body)
	}
}

func writePasswords(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "passwords")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClientURLs(t *testing.T) {
	urls, err := parseClientURLs("setting", " http://127.0.0.1:2379/, https://[::1]:2380 ,")
	if err != nil {
		t.Fatal(err)
	}
	if len(urls) != 2 || urls[0].addr != "127.0.0.1:2379" || urls[0].tls ||
		urls[1].addr != "[::1]:2380" || !urls[1].tls {
		t.Errorf("parsed as %+v", urls)
	}
	for _, bad := range []string{
		"127.0.0.1:2379", "ftp://127.0.0.1:21", "http://127.0.0.1", "http://:2379",
		"http://127.0.0.1:0", "http://127.0.0.1:70000", "http://127.0.0.1:2379/v3",
		"http://user@127.0.0.1:2379",
	} {
		if _, err := parseClientURLs("setting", bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestClientSettings(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, dir, "clients")
	cert, key := ca.issue(t, dir, "server")
	passwords := writePasswords(t, "patroni:secret\n")
	const plain, secure = "http://127.0.0.1:2379", "https://127.0.0.1:2379"

	if cfg, err := loadClientConfig(clientSettings{}, nil); cfg != nil || err != nil {
		t.Errorf("no settings: got %v, %v; want no client port", cfg, err)
	}
	bad := map[string]clientSettings{
		"https without certificate":     {listenURLs: secure},
		"https without key":             {listenURLs: secure, certFile: cert},
		"certificate without https":     {listenURLs: plain, certFile: cert, keyFile: key},
		"client certs without CA":       {listenURLs: secure, certFile: cert, keyFile: key, certAuth: true},
		"CA that is not used":           {listenURLs: secure, certFile: cert, keyFile: key, caFile: ca.file},
		"client certs on http":          {listenURLs: plain + "," + secure, certFile: cert, keyFile: key, caFile: ca.file, certAuth: true},
		"missing password file":         {listenURLs: plain, passwordFile: filepath.Join(dir, "none")},
		"advertised wildcard":           {listenURLs: plain, advertiseURLs: "http://0.0.0.0:2379"},
		"advertised URL without a port": {listenURLs: plain, advertiseURLs: "http://db1"},
	}
	for name, s := range bad {
		if cfg, err := loadClientConfig(s, nil); err == nil || cfg != nil {
			t.Errorf("%s: got %v, %v; want an error", name, cfg, err)
		}
	}

	cfg := mustLoadClientConfig(t, clientSettings{listenURLs: "http://0.0.0.0:2379," + plain})
	if len(cfg.advertise) != 1 || cfg.advertise[0] != plain {
		t.Errorf("advertises %v, want the address that is not a wildcard", cfg.advertise)
	}

	warnings := []struct {
		s    clientSettings
		want string
	}{
		{clientSettings{advertiseURLs: plain}, "no client port is opened"},
		{clientSettings{listenURLs: "http://192.0.2.1:2379"}, "has no authentication"},
		{clientSettings{listenURLs: "http://192.0.2.1:2379", passwordFile: passwords}, "in clear text"},
		{clientSettings{listenURLs: plain}, ""},
		{clientSettings{listenURLs: plain, passwordFile: passwords}, ""},
		{clientSettings{listenURLs: "https://192.0.2.1:2379", passwordFile: passwords, certFile: cert, keyFile: key}, ""},
	}
	for _, c := range warnings {
		out := captureLog(t, logLevelWarn, func() {
			if _, err := loadClientConfig(c.s, nil); err != nil {
				t.Errorf("%+v: %v", c.s, err)
			}
		})
		if (c.want == "" && out != "") || !strings.Contains(out, c.want) {
			t.Errorf("%+v: logged %q, want %q", c.s, out, c.want)
		}
	}
}

func TestClientPasswordFile(t *testing.T) {
	users, err := loadPasswordFile(writePasswords(t, "# comment\n\npatroni:se:cret \nother:x\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	auth := clientAuth{users: users}
	for _, c := range []struct {
		name, password string
		want           bool
	}{
		{"patroni", "se:cret ", true}, {"patroni", "se:cret", false}, {"other", "x", true},
		{"other", "se:cret ", false}, {"nobody", "", false}, {"", "", false},
	} {
		if err := auth.checkPassword(context.Background(), &authState{}, c.name, c.password); (err == nil) != c.want {
			t.Errorf("checkPassword(%q, %q) = %v", c.name, c.password, err)
		}
	}

	for _, content := range []string{"", "# only a comment\n", "hunter2\n", "a:\n", ":hunter2\n", "a:hunter2\na:hunter2\n"} {
		_, err := loadPasswordFile(writePasswords(t, content), nil)
		if err == nil {
			t.Errorf("%q was accepted", content)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error shows a password: %v", err)
		}
	}

	open := writePasswords(t, "a:b\n")
	if err := os.Chmod(open, 0644); err != nil {
		t.Fatal(err)
	}
	_, err = loadPasswordFile(open, nil)
	wantErr(t, "a file others can read", err, "group or world access")
}

func TestClientTokens(t *testing.T) {
	load := func(content, clusterKey string) *clientAuth {
		users, err := loadPasswordFile(writePasswords(t, content), []byte(clusterKey))
		if err != nil {
			t.Fatal(err)
		}
		return &clientAuth{users: users}
	}
	now := time.Unix(1800000000, 0)
	a := load("patroni:secret\nother:x\n", "k")
	ctx, files := context.Background(), &authState{}
	if _, err := a.login(ctx, "patroni", "wrong", now); err != errAuthFailed {
		t.Error("logged in with a wrong password")
	}
	token, err := a.login(ctx, "patroni", "secret", now)
	if err != nil {
		t.Fatal(err)
	}
	if name, ok := a.checkToken(files, token, now); !ok || name != "patroni" {
		t.Errorf("token gives %q, %v", name, ok)
	}
	// Another member has the same cluster token and password file.
	if _, ok := load("patroni:secret\n", "k").checkToken(files, token, now); !ok {
		t.Error("another member refuses the token")
	}
	for name, other := range map[string]*clientAuth{
		"after a password change": load("patroni:changed\n", "k"),
		"in another cluster":      load("patroni:secret\n", "other"),
		"for a removed user":      load("other:x\n", "k"),
	} {
		if _, ok := other.checkToken(files, token, now); ok {
			t.Errorf("the token is accepted %s", name)
		}
	}
	if _, ok := a.checkToken(files, token, now.Add(clientTokenLifetime)); ok {
		t.Error("an expired token is accepted")
	}
	parts := strings.Split(token, ".")
	for _, forged := range []string{
		"", "..", "x", parts[0] + "." + parts[1] + ".", parts[0] + ".9999999999." + parts[2],
		"b3RoZXI." + parts[1] + "." + parts[2],
	} {
		if _, ok := a.checkToken(files, forged, now); ok {
			t.Errorf("forged token %q is accepted", forged)
		}
	}
}

func TestClientHealth(t *testing.T) {
	f := startClientServer(t, clientSettings{}, true)
	status, body := f.call("GET", "/health", "", "")
	wantStatus(t, "health", status, body, http.StatusOK)
	if body != `{"health":"true","reason":""}` {
		t.Errorf("health answered %s", body)
	}
	status, body = f.call("GET", "/nothing", "", "")
	wantStatus(t, "unknown path", status, body, http.StatusNotFound)
	status, body = f.call("POST", "/health", "", "")
	wantStatus(t, "wrong method", status, body, http.StatusMethodNotAllowed)
}

func TestClientHealthFailures(t *testing.T) {
	f := startClientServer(t, clientSettings{requestTimeout: 300 * time.Millisecond}, false)
	status, body := f.call("GET", "/health", "", "")
	wantStatus(t, "silent worker", status, body, http.StatusServiceUnavailable)
	if f.queue.next(0) != nil {
		t.Error("the request is still queued after it was given up")
	}

	f = startClientServer(t, clientSettings{}, true)
	f.leader = 0
	status, body = f.call("GET", "/health", "", "")
	wantStatus(t, "no leader", status, body, http.StatusServiceUnavailable)
	if !strings.Contains(body, "NO LEADER") {
		t.Errorf("no leader: answered %s", body)
	}
}

func TestClientPasswordAuthentication(t *testing.T) {
	var f *clientFixture
	logged := captureLog(t, logLevelInfo, func() {
		f = startClientServer(t, clientSettings{passwordFile: writePasswords(t, "patroni:hunter2\n")}, true,
			clientRoute{method: "POST", path: "/open", public: true,
				handle: func(context.Context, *clientRequest) (any, error) { return "open", nil }},
			clientRoute{method: "POST", path: "/whoami",
				handle: func(_ context.Context, req *clientRequest) (any, error) { return req.user, nil }})
		basic := func(name, password string) string {
			r, _ := http.NewRequest("GET", "/", nil)
			r.SetBasicAuth(name, password)
			return r.Header.Get("Authorization")
		}
		token, _ := f.server.cfg.auth.login(context.Background(), "patroni", "hunter2", time.Now())
		for _, c := range []struct {
			what, authorization string
			want                int
		}{
			{"no credentials", "", http.StatusUnauthorized},
			{"wrong password", basic("patroni", "hunter3"), http.StatusUnauthorized},
			{"unknown user", basic("nobody", "hunter2"), http.StatusUnauthorized},
			{"bad token", "x.y.z", http.StatusUnauthorized},
			{"password", basic("patroni", "hunter2"), http.StatusOK},
			{"token", token, http.StatusOK},
			{"bearer token", "Bearer " + token, http.StatusOK},
		} {
			status, body := f.call("GET", "/health", "", c.authorization)
			wantStatus(t, c.what, status, body, c.want)
			if c.want != http.StatusOK && !strings.Contains(body, `"code":16`) {
				t.Errorf("%s: answered %s", c.what, body)
			}
		}
		status, body := f.call("POST", "/open", "", "")
		wantStatus(t, "public route", status, body, http.StatusOK)
		if _, body = f.call("POST", "/whoami", "", token); body != `"patroni"` {
			t.Errorf("the handler sees user %s", body)
		}
	})
	if strings.Contains(logged, "hunter") {
		t.Errorf("a password was logged:\n%s", logged)
	}
	if !strings.Contains(logged, "refused a client request") {
		t.Errorf("no refusal was logged:\n%s", logged)
	}
}

func TestClientTLS(t *testing.T) {
	dir := t.TempDir()
	ca, other := newTestCA(t, dir, "clients"), newTestCA(t, dir, "other")
	cert, key := ca.issue(t, dir, "server")
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	config := func(from *testCA, name string) *tls.Config {
		cfg := &tls.Config{RootCAs: pool}
		if from != nil {
			c, k := from.issue(t, dir, name)
			pair, err := tls.LoadX509KeyPair(c, k)
			if err != nil {
				t.Fatal(err)
			}
			// Sent even if the server does not list its authority.
			cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
		}
		return cfg
	}
	get := func(f *clientFixture, cfg *tls.Config) (int, error) {
		resp, err := httpClient(t, cfg).Get(f.url + "/health")
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		return resp.StatusCode, nil
	}
	settings := func() clientSettings {
		return clientSettings{listenURLs: "https://" + freeAddr(t), certFile: cert, keyFile: key}
	}

	f := startClientServer(t, settings(), true)
	if status, err := get(f, config(nil, "")); err != nil || status != http.StatusOK {
		t.Errorf("https: %d, %v", status, err)
	}

	s := settings()
	s.certAuth, s.caFile = true, ca.file
	f = startClientServer(t, s, true)
	if status, err := get(f, config(ca, "client")); err != nil || status != http.StatusOK {
		t.Errorf("with a certificate: %d, %v", status, err)
	}
	if status, err := get(f, config(nil, "")); err == nil {
		t.Errorf("without a certificate: status %d, want a failed handshake", status)
	}
	if status, err := get(f, config(other, "rogue")); err == nil {
		t.Errorf("with a certificate from another authority: status %d, want a failed handshake", status)
	}

	// With passwords as well, either will do, but not neither.
	s = settings()
	s.certAuth, s.caFile, s.passwordFile = true, ca.file, writePasswords(t, "a:b\n")
	f = startClientServer(t, s, true)
	if status, err := get(f, config(ca, "client2")); err != nil || status != http.StatusOK {
		t.Errorf("either, with a certificate: %d, %v", status, err)
	}
	if status, err := get(f, config(nil, "")); err != nil || status != http.StatusUnauthorized {
		t.Errorf("either, with neither: %d, %v", status, err)
	}
	f.url = strings.Replace(f.url, "https://", "https://a:b@", 1)
	if status, err := get(f, config(nil, "")); err != nil || status != http.StatusOK {
		t.Errorf("either, with a password: %d, %v", status, err)
	}
}

func echoRoute() clientRoute {
	return clientRoute{method: "POST", path: "/echo",
		handle: func(_ context.Context, req *clientRequest) (any, error) { return string(req.body), nil }}
}

func TestClientRequestLimits(t *testing.T) {
	f := startClientServer(t, clientSettings{requestTimeout: 500 * time.Millisecond}, true, echoRoute(),
		clientRoute{method: "POST", path: "/slow",
			handle: func(ctx context.Context, _ *clientRequest) (any, error) {
				<-ctx.Done()
				return nil, contextError(ctx)
			}})

	status, body := f.call("POST", "/echo", strings.Repeat("x", testMaxBody), "")
	wantStatus(t, "largest body", status, body, http.StatusOK)
	status, body = f.call("POST", "/echo", strings.Repeat("x", testMaxBody+1), "")
	wantStatus(t, "body too large", status, body, http.StatusRequestEntityTooLarge)

	// The same without a Content-Length to refuse it by.
	resp, err := httpClient(t, nil).Post(f.url+"/echo", "application/json",
		io.MultiReader(strings.NewReader(strings.Repeat("x", 3*testMaxBody))))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	wantStatus(t, "chunked body too large", resp.StatusCode, "", http.StatusRequestEntityTooLarge)

	status, body = f.call("POST", "/slow", "", "")
	wantStatus(t, "slow handler", status, body, http.StatusServiceUnavailable)
	if !strings.Contains(body, "request timed out") {
		t.Errorf("slow handler: answered %s", body)
	}

	req, _ := http.NewRequest("GET", f.url+"/health", nil)
	req.Header.Set("X-Large", strings.Repeat("x", 4*clientMaxHeaderBytes))
	if resp, err := httpClient(t, nil).Do(req); err == nil {
		resp.Body.Close()
		wantStatus(t, "header too large", resp.StatusCode, "", http.StatusRequestHeaderFieldsTooLarge)
	}

	// A client that stops in the middle of the header or of the body is not
	// waited for.
	for what, c := range map[string]struct{ sent, want string }{
		"half a header": {"GET /health HTTP/1.1\r\nHost: x\r\n", ""},
		"half a body":   {"POST /echo HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n12345", "HTTP/1.1 408 "},
	} {
		conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		io.WriteString(conn, c.sent)
		answer, err := io.ReadAll(conn)
		if err != nil {
			t.Errorf("%s: the connection was not closed: %v", what, err)
		}
		if strings.Contains(string(answer), " 200 ") || !strings.HasPrefix(string(answer), c.want) {
			t.Errorf("%s: answered %q", what, answer)
		}
		conn.Close()
	}
}

func TestClientConnectionLimit(t *testing.T) {
	f := startClientServer(t, clientSettings{maxConnections: 1}, true)
	addr := strings.TrimPrefix(f.url, "http://")
	ask := func() (net.Conn, error) {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			return nil, err
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(conn, "GET /health HTTP/1.1\r\nHost: x\r\n\r\n")
		if _, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil {
			conn.Close()
			return nil, err
		}
		return conn, nil
	}
	first, err := ask()
	if err != nil {
		t.Fatal(err)
	}
	if second, err := ask(); err == nil {
		second.Close()
		t.Error("a connection beyond the limit was served")
	}
	first.Close()
	for i := 0; ; i++ {
		again, err := ask()
		if err == nil {
			again.Close()
			break
		}
		if i == 100 {
			t.Fatalf("no connection is accepted after the first was closed: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Connections on which nobody has authenticated leave a quarter of the places
// to others, and may not stay idle for long.
func TestClientStrangers(t *testing.T) {
	f := startClientServer(t, clientSettings{maxConnections: 4,
		passwordFile: writePasswords(t, "app:x\n")}, true)
	addr := strings.TrimPrefix(f.url, "http://")
	dial := func() net.Conn {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		return conn
	}
	ask := func(conn net.Conn, header string) int {
		io.WriteString(conn, "GET /health HTTP/1.1\r\nHost: x\r\n"+header+"\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			return 0
		}
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	login := "Authorization: Basic " + b64("app:x") + "\r\n"

	first := dial()
	if status := ask(first, ""); status != http.StatusUnauthorized {
		t.Fatalf("a request without a password: status %d", status)
	}
	for _, conn := range []net.Conn{dial(), dial()} {
		if status := ask(conn, ""); status != http.StatusUnauthorized {
			t.Fatalf("a request without a password: status %d", status)
		}
	}
	if status := ask(dial(), login); status != 0 {
		t.Errorf("a fourth connection was served while three are not authenticated: status %d", status)
	}
	if status := ask(first, login); status != http.StatusOK {
		t.Fatalf("a request with the password: status %d", status)
	}
	if status := ask(dial(), login); status != http.StatusOK {
		t.Errorf("the last place is not given to a client: status %d", status)
	}
}

// deadlineConn remembers the deadline it was given.
type deadlineConn struct {
	net.Conn
	deadline time.Time
}

func (c *deadlineConn) SetReadDeadline(t time.Time) error {
	c.deadline = t
	return nil
}

func TestClientStrangerIdleTime(t *testing.T) {
	under := &deadlineConn{}
	conn := &limitedConn{Conn: under, s: &clientServer{}}
	idle := func() time.Duration {
		conn.SetReadDeadline(time.Now().Add(clientIdleTimeout))
		return time.Until(under.deadline)
	}
	if got := idle(); got > strangerIdleTimeout {
		t.Errorf("a connection nobody has authenticated on may be idle for %v", got)
	}
	conn.SetReadDeadline(time.Time{})
	if !under.deadline.IsZero() {
		t.Error("a deadline was set where there is to be none")
	}
	conn.authenticated()
	if got := idle(); got <= strangerIdleTimeout {
		t.Errorf("the connection of a client may be idle for only %v", got)
	}
}

func TestClientPublicBodyLimit(t *testing.T) {
	public := echoRoute()
	public.path, public.public = "/public", true
	f := startClientServer(t, clientSettings{}, true, echoRoute(), public)
	f.server.maxBody = func() int64 { return 4 * publicMaxBody } // before the first request
	for _, c := range []struct {
		path       string
		size, want int
	}{
		{"/public", publicMaxBody, http.StatusOK},
		{"/public", publicMaxBody + 1, http.StatusRequestEntityTooLarge},
		{"/v3/auth/authenticate", publicMaxBody + 1, http.StatusRequestEntityTooLarge},
		{"/echo", publicMaxBody + 1, http.StatusOK},
	} {
		status, _ := f.call("POST", c.path, strings.Repeat("x", c.size), "")
		wantStatus(t, fmt.Sprintf("%d bytes for %s", c.size, c.path), status, "", c.want)
	}
}

func TestClientPanicAndErrors(t *testing.T) {
	f := startClientServer(t, clientSettings{}, true,
		clientRoute{method: "POST", path: "/panic",
			handle: func(context.Context, *clientRequest) (any, error) { panic("handler bug") }},
		clientRoute{method: "POST", path: "/panicstream",
			stream: func(context.Context, *clientStream) error { panic("handler bug") }},
		clientRoute{method: "POST", path: "/fail",
			handle: func(context.Context, *clientRequest) (any, error) { return nil, errors.New("private detail") }})
	out := captureLog(t, logLevelInfo, func() {
		for _, path := range []string{"/panic", "/panicstream", "/fail"} {
			status, body := f.call("POST", path, "", "")
			wantStatus(t, path, status, body, http.StatusInternalServerError)
			if strings.Contains(body, "bug") || strings.Contains(body, "private") {
				t.Errorf("%s: the client is told %s", path, body)
			}
		}
	})
	if !strings.Contains(out, "handler bug") || !strings.Contains(out, "private detail") {
		t.Errorf("the failures are not in the log:\n%s", out)
	}
	status, body := f.call("GET", "/health", "", "")
	wantStatus(t, "health after a panic", status, body, http.StatusOK)

	req, _ := http.NewRequest("GET", f.url+"/health", nil)
	req.Header.Set("Origin", "http://web.example")
	resp, err := httpClient(t, nil).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	wantStatus(t, "request from a web page", resp.StatusCode, "", http.StatusForbidden)
}

// echoStream sends back every message, and then waits for the end.
func echoStream(ctx context.Context, st *clientStream) error {
	for {
		select {
		case msg, ok := <-st.messages:
			if !ok {
				st.messages = nil
				continue
			}
			if err := st.send(msg); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func TestClientStream(t *testing.T) {
	const timeout = 300 * time.Millisecond
	f := startClientServer(t, clientSettings{requestTimeout: timeout}, true,
		clientRoute{method: "POST", path: "/stream", stream: echoStream})

	// Messages go back and forth for longer than a request may take.
	body, input := io.Pipe()
	go io.WriteString(input, `{"n":0}`)
	resp, err := httpClient(t, nil).Post(f.url+"/stream", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewReader(resp.Body)
	for n := 0; n < 3; n++ {
		if n > 0 {
			time.Sleep(2 * timeout)
			fmt.Fprintf(input, `{"n":%d}`, n)
		}
		line, err := lines.ReadString('\n')
		if want := fmt.Sprintf("{\"n\":%d}\n", n); err != nil || line != want {
			t.Fatalf("message %d came back as %q, %v", n, line, err)
		}
	}

	// A body that ends does not end the stream; stopping the server does.
	input.Close()
	ended := make(chan struct{})
	go func() {
		io.Copy(io.Discard, lines)
		close(ended)
	}()
	select {
	case <-ended:
		t.Fatal("the stream ended with the request body")
	case <-time.After(2 * timeout):
	}
	start := time.Now()
	f.server.stop()
	if took := time.Since(start); took > 2*clientStopTimeout {
		t.Errorf("stopping took %v with a stream open", took)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the stream is open after the server stopped")
	}
}

// Once a stream has begun, an error is one more message of it, whether it
// comes from the handler or from the body.
func TestClientStreamErrors(t *testing.T) {
	stream := func(path string, end error) clientRoute {
		return clientRoute{method: "POST", path: path, stream: func(_ context.Context, st *clientStream) error {
			for msg := range st.messages {
				if err := st.send(msg); err != nil {
					return err
				}
			}
			return end
		}}
	}
	f := startClientServer(t, clientSettings{}, true, stream("/ends", nil),
		stream("/fails", errNoLeader), stream("/breaks", errors.New("private detail")))
	message := func(code, status int, text string) string {
		return fmt.Sprintf(`{"error":{"grpc_code":%d,"http_code":%d,"message":%q,"http_status":%q}}`+"\n",
			code, status, text, http.StatusText(status))
	}
	captureLog(t, logLevelWarn, func() {
		for _, c := range []struct{ path, body, want string }{
			{"/ends", `{"n":1}`, ""},
			{"/fails", `{"n":1}`, message(14, 503, "etcdserver: no leader")},
			{"/breaks", `{"n":1}`, message(13, 500, errInternal.message)},
			{"/ends", `{"n":1}{`, message(3, 400, "the request body is not valid JSON or did not arrive")},
		} {
			status, body := f.call("POST", c.path, c.body, "")
			if want := `{"n":1}` + "\n" + c.want; status != http.StatusOK || body != want {
				t.Errorf("%s %s: status %d\n got %swant %s", c.path, c.body, status, body, want)
			}
		}
	})
}

func TestClientStreamRefusesBadBody(t *testing.T) {
	f := startClientServer(t, clientSettings{requestTimeout: 500 * time.Millisecond}, true,
		clientRoute{method: "POST", path: "/stream", stream: echoStream})
	status, body := f.call("POST", "/stream", "not json", "")
	wantStatus(t, "bad JSON", status, body, http.StatusBadRequest)
	status, body = f.call("POST", "/stream", `"`+strings.Repeat("x", 2*testMaxBody)+`"`, "")
	wantStatus(t, "message too large", status, body, http.StatusRequestEntityTooLarge)
}

func TestClientServerStopAndRestart(t *testing.T) {
	addr := freeAddr(t)
	f := startClientServer(t, clientSettings{listenURLs: "http://" + addr}, false)

	// One client that says nothing, and one whose request is with the worker.
	idle, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	answered := make(chan int, 1)
	go func() {
		resp, err := http.Get(f.url + "/health")
		if err != nil {
			answered <- 0
			return
		}
		resp.Body.Close()
		answered <- resp.StatusCode
	}()
	for i := 0; f.queue.next(0) == nil; i++ {
		if i == 5000 {
			t.Fatal("the request did not reach the queue")
		}
		time.Sleep(time.Millisecond)
	}

	start := time.Now()
	f.server.stop()
	if took := time.Since(start); took > 2*clientStopTimeout {
		t.Errorf("stopping took %v", took)
	}
	if status := <-answered; status == http.StatusOK {
		t.Error("a request the worker never answered succeeded")
	}
	if conn, err := net.Dial("tcp", addr); err == nil {
		conn.Close()
		t.Error("the port is open after the server stopped")
	}

	f = startClientServer(t, clientSettings{listenURLs: "http://" + addr}, true)
	status, body := f.call("GET", "/health", "", "")
	wantStatus(t, "health after a restart", status, body, http.StatusOK)
}

func TestClientServerAddressInUse(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	free := freeAddr(t)
	cfg := mustLoadClientConfig(t, clientSettings{
		listenURLs:     "http://" + free + ",http://" + taken.Addr().String(),
		maxConnections: 1, requestTimeout: time.Second})
	s := newClientServer(cfg, newWorkerQueue(), func() uint64 { return 1 }, func() int64 { return 1 })
	wantErr(t, "start", s.start(), "cannot listen on http://"+taken.Addr().String())
	if conn, err := net.Dial("tcp", free); err == nil {
		conn.Close()
		t.Error("the first address stays open after the second failed")
	}
}

// pipeHolds says whether the pipe has a byte, and leaves it as it was.
func pipeHolds(p *wakePipe) bool {
	var buf [8]byte
	n, _ := syscall.Read(p.r, buf[:])
	if n > 0 {
		p.signal()
	}
	return n > 0
}

func TestWorkerQueue(t *testing.T) {
	pipe, err := newWakePipe()
	if err != nil {
		t.Fatal(err)
	}
	q := newWorkerQueue()
	q.attach(pipe)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		data string
		err  error
	}
	do := func(ctx context.Context, payload string, after uint64) chan result {
		ch := make(chan result, 1)
		q.mu.Lock()
		before := q.lastID
		q.mu.Unlock()
		go func() {
			data, err := q.do(ctx, workerReqHealth, []byte(payload), after)
			ch <- result{string(data), err}
		}()
		for queued := false; !queued; time.Sleep(time.Millisecond) {
			q.mu.Lock()
			queued = q.lastID > before
			q.mu.Unlock()
		}
		return ch
	}

	if q.next(0) != nil || pipeHolds(pipe) {
		t.Fatal("a new queue is not empty")
	}
	late := do(ctx, "late", 7)
	now := do(ctx, "now", 0)
	if !pipeHolds(pipe) {
		t.Error("the worker is not woken by a request")
	}
	// The one that waits for entry 7 is passed over.
	req := q.next(6)
	if req == nil || string(req.payload) != "now" {
		t.Fatalf("took %+v, want the request that need not wait", req)
	}
	q.complete(req.id, []byte("done"), nil)
	if r := <-now; r.data != "done" || r.err != nil {
		t.Errorf("answered %+v", r)
	}
	q.awake()
	if q.next(6) != nil || pipeHolds(pipe) {
		t.Error("the worker stays awake for a request it cannot serve yet")
	}
	q.entryQueued(7)
	if !pipeHolds(pipe) {
		t.Error("the worker is not woken by the entry a request waits for")
	}
	if q.lastQueuedEntry() != 7 {
		t.Errorf("last entry is %d", q.lastQueuedEntry())
	}
	// An entry that comes when the worker has finished applying, but has not
	// looked for requests yet, is not in the store.  It has to wake it again.
	q.awake()
	q.entryQueued(8)
	if q.next(6) != nil || !pipeHolds(pipe) {
		t.Error("an entry that comes too late for this round does not start the next")
	}
	req = q.next(7)
	if req == nil || string(req.payload) != "late" {
		t.Fatalf("took %+v, want the request for entry 7", req)
	}
	q.complete(req.id, nil, &workerError{status: 1, message: "failed"})
	if r := <-late; r.err == nil {
		t.Error("the worker's error did not arrive")
	}

	// Given up while queued, and while the worker has it.
	short, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	queued, taken := do(short, "queued", 100), do(short, "taken", 0)
	req = q.next(0)
	for _, ch := range []chan result{queued, taken} {
		if r := <-ch; r.err != errRequestTimeout {
			t.Errorf("a request given up ended with %+v", r)
		}
	}
	q.complete(req.id, nil, nil)
	if q.next(1000) != nil {
		t.Error("a request given up is still queued")
	}

	waiting := do(ctx, "waiting", 0)
	q.close()
	if r := <-waiting; r.err != errServerStopped {
		t.Errorf("a request at shutdown ended with %+v", r)
	}
	if _, err := q.do(ctx, workerReqHealth, nil, 0); err != errServerStopped {
		t.Errorf("a request after shutdown ended with %v", err)
	}
}

func TestClientErrorFormat(t *testing.T) {
	f := startClientServer(t, clientSettings{}, true,
		clientRoute{method: "POST", path: "/denied",
			handle: func(context.Context, *clientRequest) (any, error) {
				return nil, &apiError{code: codePermissionDenied, message: "etcdserver: permission denied"}
			}})
	status, body := f.call("POST", "/denied", "{}", "")
	wantStatus(t, "denied", status, body, http.StatusForbidden)
	var e struct {
		Error, Message string
		Code           int
	}
	if err := json.Unmarshal([]byte(body), &e); err != nil ||
		e.Error != "etcdserver: permission denied" || e.Message != e.Error || e.Code != 7 {
		t.Errorf("answered %s (%v)", body, err)
	}
}

// Goroutines must never call PostgreSQL.  The files that serve HTTP cannot
// call C at all, and the rest of the Go layer calls only the C functions named
// pgraft_..._from_go.  This checks both, and that the functions called so do
// not use what only the server's own thread may.
func TestGoroutinesDoNotCallPostgreSQL(t *testing.T) {
	comment := regexp.MustCompile(`(?s)/\*.*?\*/`)
	function := regexp.MustCompile(`(?ms)^(pgraft_\w+_from_go)\(.*?^\}`)
	unsafeCall := regexp.MustCompile(`\b(elog|ereport|palloc\w*|pfree|pstrdup|psprintf|LWLock\w*|SpinLock\w*|SPI_\w+|SetLatch|ShmemInitStruct|MemoryContext\w*)\s*\(`)
	callbacks := make(map[string]string) // name to the unsafe call in it, if any
	sources, err := filepath.Glob("*.c")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range sources {
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		code := comment.ReplaceAllString(string(source), "")
		for _, m := range function.FindAllStringSubmatch(code, -1) {
			callbacks[m[1]] = unsafeCall.FindString(m[0])
		}
		// This file holds nothing but callbacks and their helpers.
		if name == "pgraft_go_callbacks.c" {
			if found := unsafeCall.FindString(code); found != "" {
				t.Errorf("%s uses %s), which is not safe on a Go thread", name, found)
			}
		}
	}
	if len(callbacks) == 0 {
		t.Fatal("no callback found in the C sources")
	}

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(name, "client_") && name != "client_export.go" {
			checked++
			for _, imp := range file.Imports {
				if imp.Path.Value == `"C"` || imp.Path.Value == `"unsafe"` {
					t.Errorf("%s imports %s; what needs C belongs in the worker, behind the queue", name, imp.Path.Value)
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "C" || !strings.HasPrefix(sel.Sel.Name, "pgraft_") {
				return true
			}
			if found, ok := callbacks[sel.Sel.Name]; !ok {
				t.Errorf("%s calls C.%s, which is not a callback for Go threads", name, sel.Sel.Name)
			} else if found != "" {
				t.Errorf("%s calls C.%s, which uses %s), not safe on a Go thread", name, sel.Sel.Name, found)
			}
			return true
		})
	}
	if checked < 3 {
		t.Errorf("only %d client_*.go files were found", checked)
	}
}
