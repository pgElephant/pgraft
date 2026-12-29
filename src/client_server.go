package main

// The client server: HTTP and JSON for clients that are not PostgreSQL
// sessions, on the addresses in pgraft.listen_client_urls.  Connections that
// speak HTTP/2 are passed on to the gRPC server (client_grpc.go).
//
// This file has the listeners, the limits, authentication and the way from a
// request to its handler.  clientRoutes() lists what is served.  A handler
// runs on a goroutine and must not touch anything of PostgreSQL's: what needs
// the store goes to the background worker through s.queue (client_queue.go).

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// Limits that have no setting.
const (
	clientMaxHeaderBytes = 32 << 10
	clientIdleTimeout    = 2 * time.Minute // a connection between requests
	clientStopTimeout    = time.Second     // for requests in progress at shutdown
	clientLogInterval    = 10 * time.Second

	// publicMaxBody is the most a client that need not authenticate may
	// send, which is plenty for a name and a password.
	publicMaxBody = 16 << 10

	// strangerIdleTimeout is how long a connection on which no client has
	// authenticated yet may keep the server waiting.
	strangerIdleTimeout = 10 * time.Second
)

// Error codes, which are those of gRPC as in etcd's answers.
const (
	codeInvalidArgument    = 3
	codeDeadlineExceeded   = 4
	codeNotFound           = 5
	codePermissionDenied   = 7
	codeResourceExhausted  = 8
	codeFailedPrecondition = 9
	codeOutOfRange         = 11
	codeUnimplemented      = 12
	codeInternal           = 13
	codeUnavailable        = 14
	codeUnauthenticated    = 16
)

// apiError is an error a handler returns for the client to see.  It is sent
// the way etcd's gateway does, with the HTTP status that belongs to the code
// unless status is set.
type apiError struct {
	status  int
	code    int
	message string
}

func (e *apiError) Error() string { return e.message }

func (e *apiError) httpStatus() int {
	if e.status != 0 {
		return e.status
	}
	switch e.code {
	case codeInvalidArgument, codeFailedPrecondition, codeOutOfRange:
		return http.StatusBadRequest
	case codeDeadlineExceeded:
		return http.StatusGatewayTimeout
	case codeNotFound:
		return http.StatusNotFound
	case codePermissionDenied:
		return http.StatusForbidden
	case codeResourceExhausted:
		return http.StatusTooManyRequests
	case codeUnimplemented:
		return http.StatusNotImplemented
	case codeUnavailable:
		return http.StatusServiceUnavailable
	case codeUnauthenticated:
		return http.StatusUnauthorized
	}
	return http.StatusInternalServerError
}

var (
	errRequestTimeout  = &apiError{code: codeUnavailable, message: "etcdserver: request timed out"}
	errRequestTooLarge = &apiError{status: http.StatusRequestEntityTooLarge,
		code: codeInvalidArgument, message: "etcdserver: request is too large"}
	errBadToken = &apiError{code: codeUnauthenticated, message: "etcdserver: invalid auth token"}
	errInternal = &apiError{code: codeInternal, message: "internal error"}
	errWebPage  = &apiError{code: codePermissionDenied, message: "requests from web pages are not accepted"}
)

// clientRequest is a request whose body has been read and whose sender has
// been authenticated.
type clientRequest struct {
	user  string // empty without authentication
	body  []byte
	query url.Values
}

// clientHandler answers a request with a value that is sent as JSON.  ctx
// ends when the request has taken pgraft.client_api_request_timeout, the
// client has gone or the server stops.
type clientHandler func(ctx context.Context, req *clientRequest) (any, error)

// clientStreamHandler answers with any number of JSON values, for as long as
// it does not return.  ctx ends when the client has gone or the server stops;
// the handler has to return then.
type clientStreamHandler func(ctx context.Context, st *clientStream) error

// clientRoute is one endpoint.  It has either a handler or a stream handler.
type clientRoute struct {
	method    string
	path      string
	public    bool // answered without authentication
	usesStore bool // refused until the store has caught up
	handle    clientHandler
	stream    clientStreamHandler
}

// clientReply is what a handler returns to set the HTTP status itself.
type clientReply struct {
	status int
	value  any
}

// clientServer is one start of the client port.
type clientServer struct {
	cfg     *clientConfig
	queue   *workerQueue
	leader  func() uint64 // the raft leader's ID, 0 if there is none
	maxBody func() int64  // most bytes in one message from a client
	raft    raftSide
	hub     *watchHub // reads new changes for all watches

	clusterID atomic.Uint64 // 0 until it is known
	caughtUp  atomic.Bool   // see catchUp

	routes    map[string]map[string]clientRoute // by path, then method
	http      *http.Server
	listeners []net.Listener
	conns     atomic.Int64
	strangers atomic.Int64    // of these, the ones where nobody has authenticated
	ctx       context.Context // ends when the server stops
	cancel    context.CancelFunc
	noise     logLimiter
	grpc      grpcSide

	requests    requestMetrics
	raftMetrics func() raftMetrics
}

func newClientServer(cfg *clientConfig, queue *workerQueue, leader func() uint64, maxBody func() int64) *clientServer {
	s := &clientServer{cfg: cfg, queue: queue, leader: leader, maxBody: maxBody,
		raft: liveRaft{}, hub: newWatchHub(), raftMetrics: currentRaftMetrics,
		routes: make(map[string]map[string]clientRoute)}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	for _, r := range s.clientRoutes() {
		s.addRoute(r)
	}
	s.http = &http.Server{
		Handler:           s,
		BaseContext:       func(net.Listener) context.Context { return s.ctx },
		ConnContext:       withConnection,
		ReadHeaderTimeout: cfg.requestTimeout, // covers the TLS handshake too
		IdleTimeout:       clientIdleTimeout,
		MaxHeaderBytes:    clientMaxHeaderBytes,
		// HTTP/2 is only for gRPC, which has a limit on requests: many of
		// them on one connection would get around that on connections.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){"h2": s.takeTLS},
		ErrorLog:     log.New(&s.noise, "", 0),
	}
	return s
}

// clientRoutes lists the endpoints.
func (s *clientServer) clientRoutes() []clientRoute {
	return append(append([]clientRoute{
		{method: http.MethodGet, path: "/health", handle: s.serveHealth},
	}, s.metricsRoutes()...), append(s.etcdRoutes(), s.authRoutes()...)...)
}

func (s *clientServer) addRoute(r clientRoute) {
	if s.routes[r.path] == nil {
		s.routes[r.path] = make(map[string]clientRoute)
	}
	s.routes[r.path][r.method] = r
}

// serveHealth reports the node as healthy if it knows a leader, serves the
// store and its background worker answers.  The body is the one etcd sends, and so is the
// meaning of ?serializable=true: the node is not asked to know a leader.
func (s *clientServer) serveHealth(ctx context.Context, req *clientRequest) (any, error) {
	type health struct {
		Health string `json:"health"`
		Reason string `json:"reason"`
	}
	if req.query.Get("serializable") != "true" && s.leader() == 0 {
		return clientReply{http.StatusServiceUnavailable, health{"false", "RAFT NO LEADER"}}, nil
	}
	if !s.caughtUp.Load() {
		return clientReply{http.StatusServiceUnavailable, health{"false", errNotCaughtUp.message}}, nil
	}
	if _, err := s.queue.do(ctx, workerReqHealth, nil, 0); err != nil {
		logWarning("client health request failed: %v", err)
		return clientReply{http.StatusServiceUnavailable, health{"false", "the background worker does not answer"}}, nil
	}
	return health{"true", ""}, nil
}

// start binds every address and begins to serve, or binds none.
func (s *clientServer) start() error {
	for _, u := range s.cfg.listen {
		ln, err := net.Listen("tcp", u.addr)
		if err != nil {
			for _, open := range s.listeners {
				open.Close()
			}
			s.listeners = nil
			s.cancel()
			return fmt.Errorf("cannot listen on %s: %w", u.text, err)
		}
		s.listeners = append(s.listeners, ln)
	}
	for i, u := range s.cfg.listen {
		var ln net.Listener = &limitedListener{Listener: s.listeners[i], s: s}
		if u.tls {
			ln = tls.NewListener(ln, s.cfg.tls)
		}
		go func() {
			if err := s.http.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				logError("client port at %s stopped: %v", u.text, err)
			}
		}()
		logInfo("listening for clients on %s", u.text)
	}
	return nil
}

// stop closes the port and ends every request, streams included.  It returns
// within about clientStopTimeout whatever the clients do.
func (s *clientServer) stop() {
	s.cancel()
	s.queue.close()
	ctx, cancel := context.WithTimeout(context.Background(), clientStopTimeout)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		s.stopGRPC(ctx)
		close(stopped)
	}()
	if s.http.Shutdown(ctx) != nil {
		s.http.Close()
	}
	<-stopped
}

// limitedListener closes connections beyond
// pgraft.client_api_max_connections at once, so that the client can turn to
// another member instead of waiting in the backlog.  Connections on which
// nobody has authenticated do not get the last quarter, so that they cannot
// take the place of every client.
type limitedListener struct {
	net.Listener
	s *clientServer
}

func (l *limitedListener) Accept() (net.Conn, error) {
	most := int64(l.s.cfg.maxConnections)
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		all, strangers := l.s.conns.Add(1), l.s.strangers.Add(1)
		if all <= most && strangers <= most-most/4 {
			return &limitedConn{Conn: conn, s: l.s}, nil
		}
		l.s.conns.Add(-1)
		l.s.strangers.Add(-1)
		conn.Close()
		l.s.requests.refused.Add(1)
		l.s.noise.log("refused a client connection: there are %d already, %d of them not authenticated "+
			"(pgraft.client_api_max_connections)", all-1, strangers-1)
	}
}

type limitedConn struct {
	net.Conn
	s *clientServer

	mu     sync.Mutex
	known  bool // a client has authenticated
	closed bool
}

func (c *limitedConn) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.s.conns.Add(-1)
		if !c.known {
			c.s.strangers.Add(-1)
		}
	}
	c.closed = true
	c.mu.Unlock()
	return c.Conn.Close()
}

func (c *limitedConn) authenticated() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.known && !c.closed {
		c.s.strangers.Add(-1)
	}
	c.known = true
}

// SetReadDeadline is how net/http limits the wait for a request.
func (c *limitedConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	known := c.known
	c.mu.Unlock()
	if limit := time.Now().Add(strangerIdleTimeout); !known && t.After(limit) {
		t = limit
	}
	return c.Conn.SetReadDeadline(t)
}

type connectionKey struct{}

// withConnection lets a request find its connection.
func withConnection(ctx context.Context, conn net.Conn) context.Context {
	if secure, ok := conn.(*tls.Conn); ok {
		conn = secure.NetConn()
	}
	return context.WithValue(ctx, connectionKey{}, conn)
}

// ServeHTTP takes a request through the limits and authentication to its
// handler.
func (s *clientServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if beginsHTTP2(r) {
		s.takePlain(w, r)
		return
	}

	// A panic must not end the worker process, and the client gets an
	// answer if none was begun.  Goroutines a handler starts itself are
	// not covered.
	tw := &trackingWriter{ResponseWriter: w}
	began, stream := time.Now(), false
	defer func() { s.requests.count(s.endpoint(r.URL.Path), tw.sent(), time.Since(began), stream) }()
	defer func() {
		if p := recover(); p != nil {
			logError("panic serving %s %q: %v\n%s", r.Method, r.URL.Path, p, debug.Stack())
			if !tw.begun {
				tw.Header().Set("Connection", "close")
				s.sendError(tw, errInternal)
			}
		}
	}()

	// These also bound reading the rest of the body after an early answer.
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(s.cfg.requestTimeout))
	rc.SetWriteDeadline(time.Now().Add(s.cfg.requestTimeout))

	// Only browsers send Origin.  A web page must not be able to use the
	// port with the network access of whoever looks at it.
	if r.Header.Get("Origin") != "" {
		s.sendError(tw, errWebPage)
		return
	}
	methods, ok := s.routes[r.URL.Path]
	if !ok {
		s.sendError(tw, &apiError{code: codeNotFound, message: "Not Found"})
		return
	}
	route, ok := methods[r.Method]
	if !ok {
		s.sendError(tw, &apiError{status: http.StatusMethodNotAllowed, code: codeUnimplemented, message: "Method Not Allowed"})
		return
	}
	conn, _ := r.Context().Value(connectionKey{}).(*limitedConn)
	// Checking a password can take a while, and have to wait.
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.requestTimeout)
	login, err := s.admit(ctx, credentialsOf(r), r.RemoteAddr, conn, route.public, route.usesStore)
	cancel()
	rc.SetWriteDeadline(time.Now().Add(s.cfg.requestTimeout))
	if err != nil {
		if err == errBadToken && s.cfg.auth.passwords() {
			tw.Header().Set("WWW-Authenticate", `Basic realm="pgraft"`)
		}
		s.sendError(tw, err)
		return
	}
	if !route.public {
		rc.SetReadDeadline(time.Now().Add(s.cfg.requestTimeout))
		r = r.WithContext(withLogin(r.Context(), login))
	}
	if route.stream != nil {
		stream = true
		s.requests.streams.Add(1)
		defer s.requests.streams.Add(-1)
		s.serveStream(tw, r, rc, login.user, route.stream)
	} else {
		s.serveRequest(tw, r, rc, login.user, route)
	}
}

// admit authenticates the sender of a request, unless the request is public,
// and refuses what needs the store until that is there.
func (s *clientServer) admit(ctx context.Context, c clientCredentials, from string, conn *limitedConn,
	public, usesStore bool) (login clientLogin, err error) {
	if !public {
		if login, err = s.cfg.auth.authenticate(ctx, c, time.Now()); err != nil {
			if err == errBadToken {
				s.noise.log("refused a client request from %s: no valid certificate, password or token", from)
			}
			return clientLogin{}, err
		}
		if conn != nil {
			conn.authenticated()
		}
	}
	if usesStore && !s.caughtUp.Load() {
		return login, errNotCaughtUp
	}
	return login, nil
}

func (s *clientServer) serveRequest(w *trackingWriter, r *http.Request, rc *http.ResponseController, user string, route clientRoute) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.requestTimeout)
	defer cancel()

	limit := s.maxBody()
	if route.public {
		limit = min(limit, publicMaxBody)
	}
	if r.ContentLength > limit {
		w.Header().Set("Connection", "close")
		s.sendError(w, errRequestTooLarge)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w.ResponseWriter, r.Body, limit))
	if err != nil {
		rc.SetWriteDeadline(time.Now().Add(s.cfg.requestTimeout))
		var tooLarge *http.MaxBytesError
		w.Header().Set("Connection", "close")
		if errors.As(err, &tooLarge) {
			s.sendError(w, errRequestTooLarge)
		} else {
			s.sendError(w, &apiError{status: http.StatusRequestTimeout, code: codeDeadlineExceeded,
				message: "the request body did not arrive"})
		}
		return
	}
	// From here on a read only serves to notice that the client has gone,
	// and must not report a deadline as that.
	rc.SetReadDeadline(time.Time{})

	value, err := route.handle(ctx, &clientRequest{user: user, body: body, query: r.URL.Query()})
	rc.SetWriteDeadline(time.Now().Add(s.cfg.requestTimeout))
	if err != nil {
		s.sendError(w, err)
		return
	}
	if text, ok := value.(clientText); ok {
		w.Header().Set("Content-Type", text.contentType)
		w.Write(text.data)
		return
	}
	status := http.StatusOK
	if reply, ok := value.(clientReply); ok {
		status, value = reply.status, reply.value
	}
	s.sendJSON(w, status, value)
}

func (s *clientServer) sendJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		logError("cannot encode an answer for a client: %v", err)
		status, data = http.StatusInternalServerError, []byte(`{"error":"internal error","code":13,"message":"internal error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(data)
}

// clientError returns what a client is told about an error.  One that is not
// an apiError is logged, and the client learns only that something failed.
func (s *clientServer) clientError(err error) *apiError {
	var e *apiError
	if !errors.As(err, &e) {
		logError("client request failed: %v", err)
		e = errInternal
	}
	return e
}

func (s *clientServer) sendError(w http.ResponseWriter, err error) {
	e := s.clientError(err)
	s.sendJSON(w, e.httpStatus(), struct {
		Error   string `json:"error"`
		Code    int    `json:"code"`
		Message string `json:"message"`
	}{e.message, e.code, e.message})
}

// clientStream is a request that is answered with a stream of JSON values,
// one to a line, as etcd's gateway sends them.  The request body may be a
// stream of values as well.  The time limit for requests applies to the first
// value of the body and to each send, not to the stream as a whole.  A stream
// takes up a connection, which is closed when it ends.
type clientStream struct {
	user string

	// messages delivers the values in the request body.  It is closed at the
	// end of the body, which is not the end of the stream: a client may send
	// one message and then only listen.  A body that is not valid ends ctx,
	// and err says why.
	messages chan json.RawMessage

	s   *clientServer
	w   *trackingWriter
	rc  *http.ResponseController
	err atomic.Pointer[apiError]

	lost bool // a message could not be sent
}

// send writes one value to the client.  Only the goroutine the handler runs on
// may call it.  An error means that the client is gone or does not read, and
// the handler should return.
func (st *clientStream) send(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	st.rc.SetWriteDeadline(time.Now().Add(st.s.cfg.requestTimeout))
	if !st.w.begun {
		st.w.Header().Set("Content-Type", "application/json")
	}
	_, err = st.w.Write(append(data, '\n'))
	if err == nil {
		err = st.rc.Flush()
	}
	st.lost = st.lost || err != nil
	return err
}

// streamError gives an error the form it has in a stream.
func streamError(e *apiError) any {
	type status struct {
		GRPCCode   int    `json:"grpc_code"`
		HTTPCode   int    `json:"http_code"`
		Message    string `json:"message"`
		HTTPStatus string `json:"http_status"`
	}
	return struct {
		Error status `json:"error"`
	}{status{e.code, e.httpStatus(), e.message, http.StatusText(e.httpStatus())}}
}

// receive reads the request body until it ends, fails or ctx ends.
func (st *clientStream) receive(ctx context.Context, cancel context.CancelFunc, body io.Reader) {
	defer close(st.messages)
	limited := &messageReader{r: body, limit: st.s.maxBody()}
	limited.left = limited.limit
	dec := json.NewDecoder(limited)
	for first := true; ; first = false {
		var msg json.RawMessage
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				st.rc.SetReadDeadline(time.Time{})
				return
			}
			var refused *apiError
			if !errors.As(err, &refused) {
				refused = &apiError{code: codeInvalidArgument, message: "the request body is not valid JSON or did not arrive"}
			}
			st.err.Store(refused)
			cancel()
			return
		}
		limited.left = limited.limit
		if first {
			st.rc.SetReadDeadline(time.Time{})
		}
		select {
		case st.messages <- msg:
		case <-ctx.Done():
			return
		}
	}
}

// messageReader limits what is read until left is set again.
type messageReader struct {
	r           io.Reader
	limit, left int64
}

func (m *messageReader) Read(p []byte) (int, error) {
	if m.left <= 0 {
		return 0, errRequestTooLarge
	}
	if int64(len(p)) > m.left {
		p = p[:m.left]
	}
	n, err := m.r.Read(p)
	m.left -= int64(n)
	return n, err
}

func (s *clientServer) serveStream(w *trackingWriter, r *http.Request, rc *http.ResponseController, user string, handle clientStreamHandler) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Read and write at the same time.  The connection cannot be used for
	// another request afterwards, as the body may not have been read.
	rc.EnableFullDuplex()
	w.Header().Set("Connection", "close")

	st := &clientStream{user: user, messages: make(chan json.RawMessage), s: s, w: w, rc: rc}
	received := make(chan struct{})
	go func() {
		defer close(received)
		st.receive(ctx, cancel, r.Body)
	}()
	// The server closes the body when this returns and would wait for a read
	// in progress, so end that first, also if the handler panics.
	defer func() {
		cancel()
		rc.SetReadDeadline(time.Unix(1, 0))
		<-received
	}()

	err := handle(ctx, st)
	if refused := st.err.Load(); refused != nil {
		err = refused
	}
	if err == nil || st.lost {
		return
	}
	if w.begun {
		// The status has been sent, so the error is one more message.
		if r.Context().Err() == nil {
			st.send(streamError(s.clientError(err)))
		}
		return
	}
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		err = errServerStopped
	}
	rc.SetWriteDeadline(time.Now().Add(s.cfg.requestTimeout))
	s.sendError(w, err)
}

// trackingWriter knows whether an answer has been begun, and its status.
type trackingWriter struct {
	http.ResponseWriter
	begun  bool
	status int // 0 if it was not set
}

// sent returns the status of the answer.  net/http sends 200 by itself.
func (w *trackingWriter) sent() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *trackingWriter) WriteHeader(status int) {
	if !w.begun {
		w.status = status
	}
	w.begun = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *trackingWriter) Write(p []byte) (int, error) {
	w.begun = true
	return w.ResponseWriter.Write(p)
}

// logLimiter logs warnings that a client can cause at will, at most one every
// clientLogInterval.
type logLimiter struct {
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (l *logLimiter) log(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() && time.Since(l.last) < clientLogInterval {
		l.suppressed++
		return
	}
	if l.suppressed > 0 {
		format += fmt.Sprintf(" (%d more messages about clients were not logged)", l.suppressed)
	}
	l.last, l.suppressed = time.Now(), 0
	logWarning(format, args...)
}

// Write takes the messages of net/http, such as failed TLS handshakes.
func (l *logLimiter) Write(p []byte) (int, error) {
	l.log("client port: %s", bytes.TrimSpace(p))
	return len(p), nil
}
