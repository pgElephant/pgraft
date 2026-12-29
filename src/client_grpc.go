package main

// The gRPC side of the client port.
//
// Connections come in through the HTTP server, with its limits on their
// number and on the time for the TLS handshake and the first line.  One that
// speaks HTTP/2 is passed on to a gRPC server: with TLS the client asks for
// "h2" (ALPN), without it the client begins with the preface of HTTP/2.  All
// other requests stay with the JSON API.
//
// A call is authenticated when its header arrives, before its message is
// read, unless a password has to be hashed for that, which its handler does.
// The limit on connections says little here, as one connection carries many
// calls, so the calls in progress have the same limit once more.
// client_grpc_etcd.go has the calls themselves.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"
)

const (
	// http2Preface is what net/http has read of the preface when it calls
	// the handler.
	http2Preface = "PRI * HTTP/2.0\r\n\r\n"

	// strangerMaxBytes is the most a client may send on a connection before
	// it has authenticated.  It has to hold a name, a password and the
	// frames around them.
	strangerMaxBytes = 4 * publicMaxBody

	// grpcMinPing is the shortest time between the pings of a client, as in
	// etcd.  A client that sends them faster is disconnected.
	grpcMinPing = 5 * time.Second

	// A stream that asks for a leader ends when there has been none at this
	// many looks in a row.
	leaderCheckInterval = time.Second
	leaderMaxMisses     = 3
)

var errTooManyRequests = &apiError{code: codeResourceExhausted, message: "etcdserver: too many requests"}

// grpcSide is what the client server keeps for gRPC.
type grpcSide struct {
	mu    sync.Mutex
	ports map[int64]*grpcPort // by the limit on the size of a message
	conns map[*grpcConn]struct{}

	calls     atomic.Int64 // in progress
	strangers atomic.Int64 // of these, the ones without authentication
}

// grpcPort is a gRPC server together with the listener it accepts from, which
// yields the connections passed on to it.  gRPC fixes the size of messages for
// the life of a server, so there is another one after pgraft.max_request_bytes
// has changed, for the connections made from then on.
type grpcPort struct {
	server *grpc.Server
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (p *grpcPort) Accept() (net.Conn, error) {
	select {
	case conn := <-p.conns:
		return conn, nil
	case <-p.closed:
		return nil, net.ErrClosed
	}
}

func (p *grpcPort) Close() error {
	p.once.Do(func() { close(p.closed) })
	return nil
}

func (p *grpcPort) Addr() net.Addr { return &net.TCPAddr{} }

// grpcConn is a connection that has been passed on.
type grpcConn struct {
	net.Conn
	s       *clientServer
	limited *limitedConn         // what is below Conn
	tls     *tls.ConnectionState // nil without TLS
	ahead   []byte               // has been read from Conn already
	once    sync.Once
	done    chan struct{} // closed with the connection

	known atomic.Bool // a client has authenticated

	// Only the goroutine that reads uses these.
	read  int       // bytes before that
	setup time.Time // when the beginning of HTTP/2 has to be over, or zero
}

// SetDeadline is how gRPC limits the time for the beginning of HTTP/2.
func (c *grpcConn) SetDeadline(t time.Time) error {
	c.setup = t
	return c.Conn.SetDeadline(t)
}

// Read ends the connection of a client that does not authenticate.
func (c *grpcConn) Read(p []byte) (n int, err error) {
	if len(c.ahead) > 0 {
		n = copy(p, c.ahead)
		c.ahead = c.ahead[n:]
	} else {
		if !c.known.Load() {
			deadline := time.Now().Add(strangerIdleTimeout)
			if !c.setup.IsZero() && c.setup.Before(deadline) {
				deadline = c.setup
			}
			c.Conn.SetReadDeadline(deadline)
			if c.known.Load() {
				c.Conn.SetReadDeadline(time.Time{}) // authenticated just now
			}
		}
		n, err = c.Conn.Read(p)
	}
	if !c.known.Load() {
		if c.read += n; c.read > strangerMaxBytes {
			return 0, errors.New("too much was sent without authentication")
		}
	}
	return n, err
}

// authenticated is called for each call of a client that has authenticated.
func (c *grpcConn) authenticated() {
	if c.known.CompareAndSwap(false, true) {
		c.Conn.SetReadDeadline(time.Time{})
	}
}

// Write does not wait for a client that has stopped reading.
func (c *grpcConn) Write(p []byte) (int, error) {
	c.Conn.SetWriteDeadline(time.Now().Add(c.s.cfg.requestTimeout))
	return c.Conn.Write(p)
}

func (c *grpcConn) Close() error {
	err := net.ErrClosed
	c.once.Do(func() {
		err = c.Conn.Close()
		c.s.grpc.mu.Lock()
		delete(c.s.grpc.conns, c)
		c.s.grpc.mu.Unlock()
		close(c.done)
	})
	return err
}

// beginsHTTP2 says whether a request is the preface of HTTP/2.
func beginsHTTP2(r *http.Request) bool {
	return r.Method == "PRI" && r.ProtoMajor == 2 && r.URL.Path == "*" && len(r.Header) == 0
}

// takePlain takes over a connection without TLS after the preface.
func (s *clientServer) takePlain(w http.ResponseWriter, r *http.Request) {
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		logError("cannot take over a client's connection: %v", err)
		return
	}
	limited, _ := r.Context().Value(connectionKey{}).(*limitedConn)
	ahead, _ := buf.Reader.Peek(buf.Reader.Buffered())
	s.passOn(&grpcConn{Conn: conn, limited: limited, tls: r.TLS, ahead: append([]byte(http2Preface), ahead...)})
}

// takeTLS takes over a connection on which the client has asked for HTTP/2.
// The HTTP server closes it on return.
func (s *clientServer) takeTLS(_ *http.Server, conn *tls.Conn, _ http.Handler) {
	limited, _ := conn.NetConn().(*limitedConn)
	state := conn.ConnectionState()
	c := &grpcConn{Conn: conn, limited: limited, tls: &state}
	s.passOn(c)
	<-c.done
}

// passOn gives a connection to the gRPC server.
func (s *clientServer) passOn(c *grpcConn) {
	c.s, c.done = s, make(chan struct{})
	limit := s.maxBody()

	g := &s.grpc
	g.mu.Lock()
	if s.ctx.Err() != nil {
		g.mu.Unlock()
		c.Close()
		return
	}
	port := g.ports[limit]
	if port == nil {
		port = s.newGRPCPort(limit)
		if g.ports == nil {
			g.ports, g.conns = make(map[int64]*grpcPort), make(map[*grpcConn]struct{})
		}
		g.ports[limit] = port
		go port.server.Serve(port)
	}
	g.conns[c] = struct{}{}
	g.mu.Unlock()

	select {
	case port.conns <- c:
	case <-port.closed:
		c.Close()
	}
}

func (s *clientServer) newGRPCPort(limit int64) *grpcPort {
	port := &grpcPort{conns: make(chan net.Conn), closed: make(chan struct{})}
	port.server = grpc.NewServer(
		grpc.Creds(grpcHandshake{}),
		grpc.InTapHandle(s.beginCall),
		grpc.UnaryInterceptor(s.interceptCall),
		grpc.StreamInterceptor(s.interceptStream),
		grpc.ForceServerCodec(grpcCodec{}),
		grpc.MaxRecvMsgSize(int(limit)),
		grpc.MaxConcurrentStreams(uint32(s.cfg.maxConnections)),
		grpc.MaxHeaderListSize(clientMaxHeaderBytes),
		grpc.ConnectionTimeout(s.cfg.requestTimeout),
		grpc.KeepaliveParams(keepalive.ServerParameters{MaxConnectionIdle: clientIdleTimeout}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: grpcMinPing, PermitWithoutStream: true}),
	)
	s.registerGRPC(port.server)
	return port
}

// stopGRPC ends every connection.  The calls have been told to end; until ctx
// ends they may still send their answers.
func (s *clientServer) stopGRPC(ctx context.Context) {
	g := &s.grpc
	g.mu.Lock()
	var servers sync.WaitGroup
	for _, port := range g.ports {
		servers.Add(1)
		go func() {
			defer servers.Done()
			port.server.GracefulStop()
		}()
	}
	g.mu.Unlock()

	stopped := make(chan struct{})
	go func() {
		servers.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
		return
	case <-ctx.Done():
	}
	g.mu.Lock()
	for c := range g.conns {
		// Not through TLS, which would wait to say goodbye.
		c.limited.Close()
	}
	g.mu.Unlock()
	select {
	case <-stopped:
	case <-time.After(clientStopTimeout / 2):
		logWarning("requests of gRPC clients have not ended in time")
	}
}

// grpcHandshake finds out who a connection belongs to.  There is nothing left
// to negotiate.
type grpcHandshake struct{}

// grpcPeer is what a call can learn about its connection.
type grpcPeer struct{ conn *grpcConn }

func (grpcPeer) AuthType() string { return "pgraft" }

func (grpcHandshake) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	c, ok := conn.(*grpcConn)
	if !ok {
		return nil, nil, errors.New("the connection is not one of the client port")
	}
	return c, grpcPeer{c}, nil
}

func (grpcHandshake) ClientHandshake(context.Context, string, net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, errors.New("this is not a client")
}

func (grpcHandshake) Info() credentials.ProtocolInfo            { return credentials.ProtocolInfo{} }
func (h grpcHandshake) Clone() credentials.TransportCredentials { return h }
func (grpcHandshake) OverrideServerName(string) error           { return nil }

// grpcCall is a call in progress.
type grpcCall struct {
	login   clientLogin
	refused error // the answer, if the client may not make this call
	place   *callPlace

	// admit authenticates the client if that has been left to the handler.
	admit func(context.Context) (clientLogin, error)

	needsLeader bool

	// timer ends the call at once, without a proper answer.  It runs while
	// the client has to send something or to take the answer.
	timer *time.Timer
	end   context.CancelFunc

	// fail ends the context of the handler, with the error to answer.
	fail context.CancelCauseFunc
}

type grpcCallKey struct{}

// noTime is a context that has ended: what would take time is not done.
var noTime = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// beginCall sees the header of every call before anything else of it is read.
// It runs on the goroutine that reads the connection, and must not wait.
//
// A call without valid authentication is not refused here but as soon as its
// message is there, because gRPC would keep the timer for the deadline of a
// call refused here, which the client can set to any time.  Until then
// strangerMaxBytes limits what is read.
func (s *clientServer) beginCall(ctx context.Context, info *tap.Info) (_ context.Context, err error) {
	defer func() {
		if p := recover(); p != nil {
			logError("panic beginning %q: %v\n%s", info.FullMethodName, p, debug.Stack())
			err = s.grpcError(errInternal)
		}
	}()
	client, _ := peer.FromContext(ctx)
	conn := client.AuthInfo.(grpcPeer).conn
	first := func(name string) string {
		if values := info.Header.Get(name); len(values) > 0 {
			return values[0]
		}
		return ""
	}

	// The clients of etcd send their token under a name of its own.
	header := make(http.Header)
	if token := first("token"); token != "" {
		header.Set("Authorization", token)
	} else {
		header.Set("Authorization", first("authorization"))
	}
	method := grpcMethods[info.FullMethodName]
	call := &grpcCall{needsLeader: first("hasleader") == "true"}
	shown := credentialsOf(&http.Request{Header: header, TLS: conn.tls})
	admit := func(ctx context.Context) (clientLogin, error) {
		login, err := s.admit(ctx, shown, conn.RemoteAddr().String(), conn.limited, method.public, !method.anytime)
		if !method.public && (err == nil || err == errNotCaughtUp) {
			conn.authenticated()
		}
		return login, err
	}
	stranger := method.public
	if first("origin") != "" {
		call.refused, stranger = errWebPage, true
	} else {
		call.login, call.refused = admit(noTime)
		switch call.refused {
		case nil, errNotCaughtUp:
		case errBadToken:
			stranger = true
		default:
			// The password has to be hashed.
			call.admit, call.refused, stranger = admit, nil, true
		}
	}

	if call.place = s.takeCall(stranger); call.place == nil {
		s.noise.log("refused a gRPC request from %s: there are too many already "+
			"(pgraft.client_api_max_connections)", conn.RemoteAddr())
		return nil, s.grpcError(errTooManyRequests)
	}
	ctx, call.end = context.WithCancel(ctx)
	call.timer = time.AfterFunc(s.cfg.requestTimeout, call.end)
	context.AfterFunc(ctx, func() {
		call.timer.Stop()
		call.place.release()
	})
	return context.WithValue(ctx, grpcCallKey{}, call), nil
}

// callPlace is the place of a call among those in progress.
type callPlace struct {
	g        *grpcSide
	stranger atomic.Bool // the client has not authenticated
}

// takeCall counts a call, or returns nil if there are as many as there may be.
// Those of strangers get a quarter of the places.
func (s *clientServer) takeCall(stranger bool) *callPlace {
	p, most := &callPlace{g: &s.grpc}, int64(s.cfg.maxConnections)
	p.stranger.Store(stranger)
	all, strangers := p.g.calls.Add(1), int64(0)
	if stranger {
		strangers = p.g.strangers.Add(1)
	}
	if all > most || strangers > max(most/4, 1) {
		p.release()
		return nil
	}
	return p
}

// authenticated makes the place that of a client that is no stranger.
func (p *callPlace) authenticated() {
	if p.stranger.CompareAndSwap(true, false) {
		p.g.strangers.Add(-1)
	}
}

func (p *callPlace) release() {
	p.authenticated()
	p.g.calls.Add(-1)
}

// handleCall runs the handler of a call with a context that also ends when
// the server stops, and gives its error the form for the client.  Calls are
// counted like requests of the JSON API: a stream that has begun succeeded,
// however it ends.
func (s *clientServer) handleCall(ctx context.Context, method string, stream bool,
	handle func(ctx context.Context, call *grpcCall) error) (err error) {
	// The process must survive a panic, which gRPC does not see to.
	started, begun := time.Now(), false
	defer func() {
		if p := recover(); p != nil {
			logError("panic serving %q: %v\n%s", method, p, debug.Stack())
			err = errInternal
		}
		err = s.grpcError(err)
		result := http.StatusOK
		if !begun {
			result = grpcHTTPStatus(err)
		}
		s.requests.count(method, result, time.Since(started), stream)
	}()
	call := ctx.Value(grpcCallKey{}).(*grpcCall)
	if call.admit != nil {
		call.timer.Stop()
		inTime, cancel := context.WithTimeout(ctx, s.cfg.requestTimeout)
		call.login, call.refused = call.admit(inTime)
		cancel()
		call.timer.Reset(s.cfg.requestTimeout)
		if call.refused == nil {
			call.place.authenticated()
		}
	}
	if call.refused != nil {
		return call.refused
	}
	if call.needsLeader && s.leader() == 0 {
		return errNoLeader
	}

	ctx, call.fail = context.WithCancelCause(withLogin(ctx, call.login))
	defer call.fail(nil)
	unlink := context.AfterFunc(s.ctx, func() { call.fail(errServerStopped) })
	defer unlink()
	// The client has to take what is sent last.
	defer call.timer.Reset(s.cfg.requestTimeout)

	if stream {
		begun = true
		s.requests.streams.Add(1)
		defer s.requests.streams.Add(-1)
	}
	err = handle(ctx, call)
	if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		if err = context.Cause(ctx); err == ctx.Err() {
			err = status.FromContextError(err).Err() // the client has gone
		}
	}
	return err
}

func (s *clientServer) interceptCall(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	err = s.handleCall(ctx, info.FullMethod, false, func(ctx context.Context, call *grpcCall) error {
		call.timer.Stop()
		ctx, cancel := context.WithTimeout(ctx, s.cfg.requestTimeout)
		defer cancel()
		var err error
		resp, err = handler(ctx, req)
		return err
	})
	return resp, err
}

func (s *clientServer) interceptStream(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	return s.handleCall(stream.Context(), info.FullMethod, true, func(ctx context.Context, call *grpcCall) error {
		if call.needsLeader {
			go s.requireLeader(ctx, call.fail)
		}
		return handler(srv, &grpcStream{ServerStream: stream, ctx: ctx, call: call, timeout: s.cfg.requestTimeout})
	})
}

// requireLeader ends a stream when the cluster has lost its leader, which lets
// the client look for another member.
func (s *clientServer) requireLeader(ctx context.Context, fail context.CancelCauseFunc) {
	ticker := time.NewTicker(leaderCheckInterval)
	defer ticker.Stop()
	for misses := 0; misses < leaderMaxMisses; {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if s.leader() == 0 {
			misses++
		} else {
			misses = 0
		}
	}
	fail(errNoLeader)
}

// grpcStream has the limits on time: the first message has to arrive in
// pgraft.client_api_request_timeout, and each answer to be taken.
type grpcStream struct {
	grpc.ServerStream
	ctx     context.Context
	call    *grpcCall
	timeout time.Duration
}

func (g *grpcStream) Context() context.Context { return g.ctx }

func (g *grpcStream) RecvMsg(m any) error {
	err := g.ServerStream.RecvMsg(m)
	if err == nil || err == io.EOF {
		g.call.timer.Stop()
	}
	return err
}

func (g *grpcStream) SendMsg(m any) error {
	timer := time.AfterFunc(g.timeout, g.call.end)
	defer timer.Stop()
	return g.ServerStream.SendMsg(m)
}

// receiveAll delivers the messages of a stream, so that its handler can wait
// for something else as well.  The channel is closed at the end of the
// messages; after an error ctx, that of the handler, has ended too.
func receiveAll[T any](ctx context.Context, receive func() (*T, error)) <-chan *T {
	fail := ctx.Value(grpcCallKey{}).(*grpcCall).fail
	messages := make(chan *T)
	go func() {
		defer close(messages)
		for {
			m, err := receive()
			if err != nil {
				if err != io.EOF {
					fail(err)
				}
				return
			}
			select {
			case messages <- m:
			case <-ctx.Done():
				return
			}
		}
	}()
	return messages
}

// grpcError gives an error the form in which gRPC sends it: the code and the
// message are the same as in the JSON API.
func (s *clientServer) grpcError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	e := s.clientError(err)
	return status.Error(codes.Code(e.code), e.message)
}

// grpcHTTPStatus returns the HTTP status that belongs to an error of
// grpcError, which is the one the JSON API answers with.
func grpcHTTPStatus(err error) int {
	switch code := status.Code(err); code {
	case codes.OK:
		return http.StatusOK
	case codes.Canceled:
		return 499 // the client has gone; there is no official one
	default:
		return (&apiError{code: int(code)}).httpStatus()
	}
}

// grpcCodec encodes the messages with the code generated for them, without
// reflection.
type grpcCodec struct{}

func (grpcCodec) Name() string { return "proto" }

func (grpcCodec) Marshal(v any) ([]byte, error) {
	m, ok := v.(interface{ Marshal() ([]byte, error) })
	if !ok {
		return nil, fmt.Errorf("cannot encode a %T", v)
	}
	return m.Marshal()
}

// Unmarshal runs before the interceptors, so a panic has to end here.
func (grpcCodec) Unmarshal(data []byte, v any) (err error) {
	defer func() {
		if p := recover(); p != nil {
			logError("panic decoding a %T: %v\n%s", v, p, debug.Stack())
			err = errInternal
		}
	}()
	m, ok := v.(interface{ Unmarshal([]byte) error })
	if !ok {
		return fmt.Errorf("cannot decode a %T", v)
	}
	if err := checkNesting(v, data); err != nil {
		return err
	}
	return m.Unmarshal(data)
}
