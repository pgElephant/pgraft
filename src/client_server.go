package main

// The client server: HTTP and JSON for clients that are not PostgreSQL
// sessions, on the addresses in pgraft.listen_client_urls.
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
)

// Error codes, which are those of gRPC as in etcd's answers.
const (
	codeInvalidArgument  = 3
	codeDeadlineExceeded = 4
	codeNotFound         = 5
	codePermissionDenied = 7
	codeUnimplemented    = 12
	codeInternal         = 13
	codeUnavailable      = 14
	codeUnauthenticated  = 16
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
	case codeInvalidArgument:
		return http.StatusBadRequest
	case codeDeadlineExceeded:
		return http.StatusGatewayTimeout
	case codeNotFound:
		return http.StatusNotFound
	case codePermissionDenied:
		return http.StatusForbidden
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
)

// clientRequest is a request whose body has been read and whose sender has
// been authenticated.
type clientRequest struct {
	user string // empty without authentication
	body []byte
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
	method string
	path   string
	public bool // answered without authentication
	handle clientHandler
	stream clientStreamHandler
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

	routes    map[string]map[string]clientRoute // by path, then method
	http      *http.Server
	listeners []net.Listener
	conns     atomic.Int64
	ctx       context.Context // ends when the server stops
	cancel    context.CancelFunc
	noise     logLimiter
}

func newClientServer(cfg *clientConfig, queue *workerQueue, leader func() uint64, maxBody func() int64) *clientServer {
	s := &clientServer{cfg: cfg, queue: queue, leader: leader, maxBody: maxBody,
		routes: make(map[string]map[string]clientRoute)}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	for _, r := range s.clientRoutes() {
		s.addRoute(r)
	}
	s.http = &http.Server{
		Handler:           s,
		BaseContext:       func(net.Listener) context.Context { return s.ctx },
		ReadHeaderTimeout: cfg.requestTimeout, // covers the TLS handshake too
		IdleTimeout:       clientIdleTimeout,
		MaxHeaderBytes:    clientMaxHeaderBytes,
		// No HTTP/2: many requests on one connection would get around
		// the limit on connections.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ErrorLog:     log.New(&s.noise, "", 0),
	}
	return s
}

// clientRoutes lists the endpoints.
func (s *clientServer) clientRoutes() []clientRoute {
	return []clientRoute{
		{method: http.MethodGet, path: "/health", handle: s.serveHealth},
	}
}

func (s *clientServer) addRoute(r clientRoute) {
	if s.routes[r.path] == nil {
		s.routes[r.path] = make(map[string]clientRoute)
	}
	s.routes[r.path][r.method] = r
}

// serveHealth reports the node as healthy if it knows a leader and its
// background worker answers.  The body is the one etcd sends.
func (s *clientServer) serveHealth(ctx context.Context, _ *clientRequest) (any, error) {
	type health struct {
		Health string `json:"health"`
		Reason string `json:"reason"`
	}
	if s.leader() == 0 {
		return clientReply{http.StatusServiceUnavailable, health{"false", "RAFT NO LEADER"}}, nil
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
	if s.http.Shutdown(ctx) != nil {
		s.http.Close()
	}
}

// limitedListener closes connections beyond
// pgraft.client_api_max_connections at once, so that the client can turn to
// another member instead of waiting in the backlog.
type limitedListener struct {
	net.Listener
	s *clientServer
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.s.conns.Add(1) <= int64(l.s.cfg.maxConnections) {
			return &limitedConn{Conn: conn, s: l.s}, nil
		}
		l.s.conns.Add(-1)
		conn.Close()
		l.s.noise.log("refused a client connection: there are %d already "+
			"(pgraft.client_api_max_connections)", l.s.cfg.maxConnections)
	}
}

type limitedConn struct {
	net.Conn
	s    *clientServer
	once sync.Once
}

func (c *limitedConn) Close() error {
	c.once.Do(func() { c.s.conns.Add(-1) })
	return c.Conn.Close()
}

// ServeHTTP takes a request through the limits and authentication to its
// handler.
func (s *clientServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// A panic must not end the worker process, and the client gets an
	// answer if none was begun.  Goroutines a handler starts itself are
	// not covered.
	tw := &trackingWriter{ResponseWriter: w}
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
		s.sendError(tw, &apiError{code: codePermissionDenied, message: "requests from web pages are not accepted"})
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
	user := ""
	if !route.public {
		if user, ok = s.cfg.auth.authenticate(r, time.Now()); !ok {
			s.noise.log("refused a client request from %s: no valid certificate, password or token", r.RemoteAddr)
			if s.cfg.auth.users != nil {
				tw.Header().Set("WWW-Authenticate", `Basic realm="pgraft"`)
			}
			s.sendError(tw, errBadToken)
			return
		}
	}
	if route.stream != nil {
		s.serveStream(tw, r, rc, user, route.stream)
	} else {
		s.serveRequest(tw, r, rc, user, route.handle)
	}
}

func (s *clientServer) serveRequest(w *trackingWriter, r *http.Request, rc *http.ResponseController, user string, handle clientHandler) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.requestTimeout)
	defer cancel()

	limit := s.maxBody()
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

	value, err := handle(ctx, &clientRequest{user: user, body: body})
	rc.SetWriteDeadline(time.Now().Add(s.cfg.requestTimeout))
	if err != nil {
		s.sendError(w, err)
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

// sendError answers with an error.  One that is not an apiError is logged,
// and the client is told only that something failed.
func (s *clientServer) sendError(w http.ResponseWriter, err error) {
	var e *apiError
	if !errors.As(err, &e) {
		logError("client request failed: %v", err)
		e = errInternal
	}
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
	if _, err := st.w.Write(append(data, '\n')); err != nil {
		return err
	}
	return st.rc.Flush()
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
	if err == nil || w.begun {
		return
	}
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		err = errServerStopped
	}
	rc.SetWriteDeadline(time.Now().Add(s.cfg.requestTimeout))
	s.sendError(w, err)
}

// trackingWriter knows whether an answer has been begun.
type trackingWriter struct {
	http.ResponseWriter
	begun bool
}

func (w *trackingWriter) WriteHeader(status int) {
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
