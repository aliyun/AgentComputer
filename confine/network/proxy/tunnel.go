package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"sync"
	"time"
)

func (s *Server) connect(downstream *ownedConn, buffered *bufio.Reader, authority string) {
	// The five-second header deadline is not the DNS/dial budget.
	_ = downstream.SetDeadline(time.Now().Add(s.limits.dial + s.limits.header))
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stopPeerWatcher := watchPeerClose(downstream, cancel)
	defer stopPeerWatcher()
	op, err := s.begin(ctx)
	if err != nil {
		respondError(downstream, err)
		return
	}
	defer op.close()
	upstream, err := op.dial(ctx, "tcp", authority)
	if err != nil {
		respondError(downstream, err)
		return
	}
	_ = downstream.SetWriteDeadline(time.Now().Add(s.limits.header))
	if _, err := io.WriteString(downstream, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	activity := &tunnelActivity{downstream: downstream, upstream: upstream, idle: s.limits.idle}
	activity.touch()
	results := make(chan error, 2)
	copyDirection := func(dst net.Conn, reader io.Reader) {
		// Hide WriterTo/ReaderFrom so neither side can bypass the fixed buffer
		// or the shared activity deadline. buffered includes all parser read-ahead.
		_, err := io.CopyBuffer(
			struct{ io.Writer }{activityWriter{dst, activity}},
			struct{ io.Reader }{activityReader{reader, activity}},
			make([]byte, copyBuffer),
		)
		if err == nil {
			if half, ok := underlying(dst).(interface{ CloseWrite() error }); ok {
				err = half.CloseWrite()
			}
		}
		results <- err
	}
	go copyDirection(upstream, buffered)
	go copyDirection(downstream, upstream)
	if err := <-results; err != nil {
		_ = downstream.Close()
		_ = upstream.Close()
	}
	<-results
}

func underlying(conn net.Conn) net.Conn {
	if owned, ok := conn.(*ownedConn); ok {
		return owned.Conn
	}
	return conn
}

// Any traffic in either direction refreshes both endpoints. Independent read
// deadlines would incorrectly kill a healthy one-way download after 60 seconds.
type tunnelActivity struct {
	mu                   sync.Mutex
	downstream, upstream net.Conn
	idle                 time.Duration
}

func (a *tunnelActivity) touch() {
	a.mu.Lock()
	defer a.mu.Unlock()
	deadline := time.Now().Add(a.idle)
	_ = a.downstream.SetDeadline(deadline)
	_ = a.upstream.SetDeadline(deadline)
}

type activityReader struct {
	io.Reader
	activity *tunnelActivity
}

func (r activityReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n != 0 {
		r.activity.touch()
	}
	return n, err
}

type activityWriter struct {
	io.Writer
	activity *tunnelActivity
}

func (w activityWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n != 0 {
		w.activity.touch()
	}
	return n, err
}
