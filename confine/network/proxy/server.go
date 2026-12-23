// Package proxy implements a single-request HTTP/1 forward proxy and CONNECT
// tunnels. The injected dialer must enforce domain/address policy and the shared
// DNS/dial budget. No environment proxy, health endpoint, or policy bypass exists.
package proxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/aliyun/AgentComputer/confine/network/address"
	"golang.org/x/sys/unix"
)

const (
	maxDownstream = 128
	maxUpstream   = 64
	copyBuffer    = 32 << 10
	errorHeader   = "X-Confine-Error-Code"
)

var (
	errConnectionLimit = errors.New("proxy connection limit")
	errListenerFailed  = errors.New("proxy listener failed")
)

// DialContext is the policy-checked dialing boundary. It receives "tcp" and a
// normalized hostname:port, never an unchecked URL or a proxy destination.
// TCP/Unix connections and their wrappers must preserve CloseWrite for CONNECT
// half-closes; the minimal net.Conn interface itself cannot express half-close.
type DialContext func(context.Context, string, string) (net.Conn, error)

type budgets struct {
	header, http, dial, idle time.Duration
}

// Server owns all pending, HTTP and tunnel connections. It is single-use;
// callers shorten the enclosing execution lifetime by calling Close.
// A trusted startup handshake belongs in the supplied listener wrapper.
type Server struct {
	dial   DialContext
	limits budgets
	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.Mutex
	listener   net.Listener
	serving    bool
	closed     bool
	acceptDone chan struct{}
	conns      map[*ownedConn]struct{}
	workers    sync.WaitGroup
	done       chan struct{}
	errors     chan error
	entry      chan struct{}
	upstream   chan struct{}
}

// New constructs a fail-closed server. A nil dialer never falls back to net.Dial.
func New(dial DialContext) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		dial: dial, limits: budgets{5 * time.Second, 120 * time.Second, 10 * time.Second, 60 * time.Second},
		ctx: ctx, cancel: cancel, conns: make(map[*ownedConn]struct{}),
		done: make(chan struct{}), errors: make(chan error, 1),
		entry: make(chan struct{}, maxDownstream), upstream: make(chan struct{}, maxUpstream),
	}
}

// Errors reports an unexpected listener failure, without addresses or paths.
// It is closed on Close; normal shutdown produces no event.
func (s *Server) Errors() <-chan error { return s.errors }

// Serve blocks until Close or a listener failure. It never queues excess entry
// connections or creates a worker for them. It may only be called once.
func (s *Server) Serve(listener net.Listener) error {
	if listener == nil {
		return errors.New("proxy listener is nil")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = listener.Close()
		return net.ErrClosed
	}
	if s.serving {
		s.mu.Unlock()
		return errors.New("proxy already serving")
	}
	s.serving, s.listener = true, listener
	s.acceptDone = make(chan struct{})
	acceptDone := s.acceptDone
	s.mu.Unlock()
	var finished sync.Once
	finishAccept := func() { finished.Do(func() { close(acceptDone) }) }
	defer finishAccept()
	for {
		conn, err := listener.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			if !closed {
				s.errors <- errListenerFailed
			}
			s.mu.Unlock()
			if closed {
				return net.ErrClosed
			}
			// Close joins Accept as well as workers; leave this loop before
			// initiating cleanup from its own failure path.
			finishAccept()
			_ = s.Close()
			return errListenerFailed
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return net.ErrClosed
		}
		select {
		case s.entry <- struct{}{}:
			owned := s.ownLocked(conn)
			s.workers.Add(1)
			s.mu.Unlock()
			go s.handle(owned)
		default:
			// Reject without allocating a worker or queue entry. net.Conn has
			// no portable try-write; a tiny deadline bounds best-effort 503
			// delivery even to a peer which refuses to read.
			owned := s.ownLocked(conn)
			s.mu.Unlock()
			_ = owned.SetWriteDeadline(time.Now().Add(10 * time.Millisecond))
			writeError(owned, http.StatusServiceUnavailable, "connection_limit")
			_ = owned.Close()
		}
	}
}

// Close prevents registration before taking the connection snapshot, cancels
// pending dials, closes both sides of every tunnel, and joins request workers.
// The dialer must honor cancellation; ignored contexts cannot be forcibly joined.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		done := s.done
		s.mu.Unlock()
		<-done
		return nil
	}
	s.closed = true
	s.cancel()
	listener, acceptDone := s.listener, s.acceptDone
	conns := make([]*ownedConn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	close(s.errors)
	s.mu.Unlock()
	if listener != nil {
		_ = listener.Close()
	}
	for _, conn := range conns {
		_ = conn.Close()
	}
	if acceptDone != nil {
		<-acceptDone
	}
	s.workers.Wait()
	close(s.done)
	return nil
}

func (s *Server) ownLocked(conn net.Conn) *ownedConn {
	owned := &ownedConn{Conn: conn, server: s}
	s.conns[owned] = struct{}{}
	return owned
}

type ownedConn struct {
	net.Conn
	server *Server
	once   sync.Once
	err    error
}

func (c *ownedConn) Close() error {
	c.once.Do(func() {
		c.err = c.Conn.Close()
		c.server.mu.Lock()
		delete(c.server.conns, c)
		c.server.mu.Unlock()
	})
	return c.err
}

func (s *Server) handle(conn *ownedConn) {
	defer s.workers.Done()
	defer func() { <-s.entry }()
	defer conn.Close()
	started := time.Now()
	_ = conn.SetDeadline(started.Add(s.limits.header))
	input := bufio.NewReaderSize(conn, maxHeaderBytes)
	raw, facts, err := readHeader(input)
	if err != nil {
		if facts.http {
			_ = conn.SetWriteDeadline(time.Now().Add(s.limits.header))
			if writeError(conn, http.StatusBadRequest, "invalid_request") {
				drainRejectedInput(conn, input)
			}
		}
		return
	}
	req, reader, authority, err := parseRequest(raw, input, facts)
	if err != nil {
		if writeError(conn, http.StatusBadRequest, "invalid_request") {
			drainRejectedInput(conn, input)
		}
		return
	}
	if req.Method == "CONNECT" {
		s.connect(conn, reader, authority)
		return
	}
	s.forward(conn, reader, req, authority, started.Add(s.limits.http))
}

// operation holds a slot through DNS/dial and response/tunnel completion. A
// Transport dial may finish after RoundTrip returns: closing the operation also
// makes that late registration fail, even while the server remains open.
type operation struct {
	server          *Server
	ctx             context.Context
	cancel          context.CancelFunc
	mu              sync.Mutex
	closed          bool
	conns           []*ownedConn
	dials           sync.WaitGroup
	captureResponse bool
	responseHop     []string
}

func (s *Server) begin(ctx context.Context) (*operation, error) {
	select {
	case s.upstream <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		return nil, errConnectionLimit
	}
	ctx, cancel := context.WithCancel(ctx)
	return &operation{server: s, ctx: ctx, cancel: cancel}, nil
}

func (op *operation) dial(_ context.Context, network, authority string) (net.Conn, error) {
	op.mu.Lock()
	if op.closed {
		op.mu.Unlock()
		return nil, context.Canceled
	}
	op.dials.Add(1)
	op.mu.Unlock()
	defer op.dials.Done()
	ctx, cancel := context.WithTimeout(op.ctx, op.server.limits.dial)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if op.server.dial == nil {
		return nil, errors.New("upstream dialer unavailable")
	}
	conn, err := op.server.dial(ctx, network, authority)
	if err != nil {
		if conn != nil {
			_ = conn.Close()
		}
		// Checked dialers may intentionally hide DNS details in a coded error;
		// preserve that code while retaining the shared deadline's 504 semantics.
		if ctx.Err() != nil {
			err = errors.Join(err, ctx.Err())
		}
		return nil, err
	}
	if conn == nil {
		return nil, errors.New("upstream dialer returned no connection")
	}
	op.mu.Lock()
	op.server.mu.Lock()
	if op.closed || op.server.closed || op.ctx.Err() != nil || ctx.Err() != nil {
		op.server.mu.Unlock()
		op.mu.Unlock()
		_ = conn.Close()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	owned := op.server.ownLocked(conn)
	op.conns = append(op.conns, owned)
	op.server.mu.Unlock()
	op.mu.Unlock()
	if deadline, ok := op.ctx.Deadline(); ok {
		_ = owned.SetDeadline(deadline)
	}
	if op.captureResponse {
		return &responseConn{Conn: owned, reader: bufio.NewReaderSize(owned, maxHeaderBytes), op: op}, nil
	}
	return owned, nil
}

func (op *operation) close() {
	op.mu.Lock()
	op.closed = true
	op.cancel()
	conns := op.conns
	op.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	op.dials.Wait()
	<-op.server.upstream
}

func (s *Server) forward(conn *ownedConn, reader *bufio.Reader, req *http.Request, authority string, deadline time.Time) {
	ctx, cancel := context.WithDeadline(s.ctx, deadline)
	defer cancel()
	_ = conn.SetDeadline(deadline)
	stopPeerWatcher := watchPeerClose(conn, cancel)
	defer stopPeerWatcher()
	watcher := &disconnectWatcher{conn: conn, reader: reader, cancel: cancel}
	defer watcher.stop()
	body := &requestBody{ReadCloser: req.Body, conn: conn, cancel: cancel, watcher: watcher, request: req}
	if req.Body == nil || req.Body == http.NoBody {
		req.Body = http.NoBody
		watcher.start()
	} else {
		req.Body = body
		defer body.Close()
	}
	op, err := s.begin(ctx)
	if err != nil {
		respondError(conn, err)
		return
	}
	defer op.close()
	op.captureResponse = true
	if req.Header.Get("Expect") != "" {
		if _, err := io.WriteString(conn, "HTTP/1.1 100 Continue\r\n\r\n"); err != nil {
			return
		}
	}
	stripHeaders(req.Header)
	req.Header.Del("Expect")
	req.Trailer = nil
	req.RequestURI = ""
	req.URL.Host = authority
	req.Close = true
	req = req.WithContext(ctx)
	// A transport per operation has no reusable or detached cross-request dials.
	// Use the operation context, not Transport's detached dial context, so a
	// downstream disconnect cancels DNS/dial as well as RoundTrip.
	transport := &http.Transport{
		Proxy: nil, DialContext: op.dial, DisableKeepAlives: true,
		DisableCompression: true, ForceAttemptHTTP2: false,
		MaxResponseHeaderBytes: maxHeaderBytes, ResponseHeaderTimeout: s.limits.http,
	}
	defer transport.CloseIdleConnections()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		if body.invalidFraming() {
			err = errInvalidRequest
		}
		respondError(conn, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		respondError(conn, errors.New("upstream upgrade unsupported"))
		return
	}
	op.mu.Lock()
	for _, name := range op.responseHop {
		resp.Header.Del(name)
	}
	op.mu.Unlock()
	stripHeaders(resp.Header)
	resp.Header.Del(errorHeader)
	// Drop all trailers, including undeclared ones discovered at EOF. The
	// standard writer snapshots nil Trailer before streaming the body.
	resp.Trailer = nil
	resp.Close = true
	_ = resp.Write(conn)
}

func watchPeerClose(conn net.Conn, cancel context.CancelFunc) func() {
	peer, ok := underlying(conn).(syscall.Conn)
	if !ok {
		return func() {}
	}
	raw, err := peer.SyscallConn()
	if err != nil {
		cancel()
		return func() {}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				closed := false
				err := raw.Control(func(fd uintptr) {
					// HUP observes a full UDS close without consuming body/tunnel bytes or treating SHUT_WR as a disconnect.
					fds := []unix.PollFd{{Fd: int32(fd)}}
					_, err := unix.Poll(fds, 0)
					closed = (err != nil && !errors.Is(err, unix.EINTR)) || fds[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0
				})
				if closed || err != nil {
					cancel()
					return
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// requestBody never drains on Close: an upstream early response must not make
// net/http's server-body Close read an unbounded, attacker-controlled upload.
type requestBody struct {
	io.ReadCloser
	conn    net.Conn
	cancel  context.CancelFunc
	watcher *disconnectWatcher
	request *http.Request
	mu      sync.Mutex
	eof     bool
	closed  bool
	invalid bool
}

func (b *requestBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.request.Trailer = nil
	if err == io.EOF {
		b.eof = true
		if !b.closed {
			b.watcher.start()
		}
	} else if err != nil && !b.closed {
		var networkError net.Error
		b.invalid = b.invalid || !errors.As(err, &networkError)
		b.cancel()
	}
	return n, err
}

func (b *requestBody) invalidFraming() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.invalid
}

func (b *requestBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed && !b.eof {
		_ = b.conn.SetReadDeadline(time.Now())
	}
	b.closed = true
	return nil
}

// Reading for disconnect is safe only after the entire request body is consumed.
// Before that, Body.Read errors and the finite deadline provide cancellation;
// concurrently probing the socket would steal upload bytes. Pipelining is not
// supported: a byte after the sole request terminates this downstream connection.
type disconnectWatcher struct {
	conn    net.Conn
	reader  *bufio.Reader
	cancel  context.CancelFunc
	mu      sync.Mutex
	started bool
	stopped bool
	wg      sync.WaitGroup
}

func (w *disconnectWatcher) start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started || w.stopped {
		return
	}
	w.started = true
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		_, _ = w.reader.ReadByte()
		w.cancel()
	}()
}

func (w *disconnectWatcher) stop() {
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
	_ = w.conn.Close()
	w.wg.Wait()
}

func respondError(conn net.Conn, err error) {
	status, code := errorResponse(err)
	writeError(conn, status, code)
}

func errorResponse(err error) (int, string) {
	if errors.Is(err, errInvalidRequest) {
		return http.StatusBadRequest, "invalid_request"
	}
	if errors.Is(err, errConnectionLimit) {
		return http.StatusServiceUnavailable, "connection_limit"
	}
	code := address.ErrorCode(err)
	switch code {
	case "domain_denied", "address_denied":
		return http.StatusForbidden, code
	case "connection_limit":
		return http.StatusServiceUnavailable, code
	case "dns_failed", "upstream_failed":
	default:
		code = "upstream_failed"
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return http.StatusGatewayTimeout, code
	}
	return http.StatusBadGateway, code
}

func writeError(conn net.Conn, status int, code string) bool {
	// Only local fixed strings are emitted, never an error's sensitive text.
	body := http.StatusText(status) + "\n"
	response := "HTTP/1.1 " + strconv.Itoa(status) + " " + http.StatusText(status) + "\r\n" +
		"Connection: close\r\nContent-Type: text/plain; charset=utf-8\r\n" +
		errorHeader + ": " + code + "\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
	n, err := io.WriteString(conn, response)
	return err == nil && n == len(response)
}

func drainRejectedInput(conn net.Conn, input *bufio.Reader) {
	half, ok := underlying(conn).(interface{ CloseWrite() error })
	if !ok || half.CloseWrite() != nil {
		return
	}
	// Closing with unread UDS input can reset the relay before it forwards the 400.
	_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	_, _ = io.CopyBuffer(struct{ io.Writer }{io.Discard}, io.LimitReader(input, 64<<10), make([]byte, copyBuffer))
}
