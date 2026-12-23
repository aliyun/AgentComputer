package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aliyun/AgentComputer/confine/network/address"
)

func startProxy(t *testing.T, dial DialContext) (*Server, string) {
	t.Helper()
	s := New(dial)
	endpoint := serveProxy(t, s)
	return s, endpoint
}

func serveProxy(t *testing.T, s *Server) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- s.Serve(listener) }()
	t.Cleanup(func() {
		_ = s.Close()
		select {
		case err := <-result:
			if !errors.Is(err, net.ErrClosed) && !errors.Is(err, errListenerFailed) {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Serve did not stop")
		}
	})
	return listener.Addr().String()
}

func proxyConn(t *testing.T, endpoint string) *net.TCPConn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", endpoint, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	return conn.(*net.TCPConn)
}

func readResponse(t *testing.T, reader *bufio.Reader, method string) *http.Response {
	t.Helper()
	response, err := http.ReadResponse(reader, &http.Request{Method: method})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// This replaces only the checked dialing dependency with a local protocol
// fixture. It is not evidence of DNS/address enforcement or Linux isolation.
func fixtureDial(t *testing.T, endpoint, wantTarget string) DialContext {
	t.Helper()
	return func(ctx context.Context, network, target string) (net.Conn, error) {
		if network != "tcp" || target != wantTarget {
			t.Errorf("unchecked dial arguments: %s %s", network, target)
			return nil, errors.New("unexpected fixture target")
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", endpoint)
	}
}

func await(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !condition() {
		select {
		case <-deadline.C:
			t.Fatal("condition did not become true")
		case <-ticker.C:
		}
	}
}

func TestHTTPStreamingAndSanitization(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	payload := bytes.Repeat([]byte("streaming-request-"), 100000)
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Host != "example.com:80" || r.RequestURI != "/upload?q=secret" || r.Header.Get("Authorization") != "Bearer source-secret" || !r.Close {
			t.Errorf("origin request facts: %s %s %v", r.Host, r.RequestURI, r.Header)
		}
		for _, key := range []string{"Proxy-Authorization", "Proxy-Authenticate", "X-Remove", "Keep-Alive", "Proxy-Connection", "TE", "Upgrade", "Trailer"} {
			if r.Header.Get(key) != "" {
				t.Errorf("origin received hop/proxy header %s", key)
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(body, payload) {
			t.Errorf("upload corrupted: length=%d err=%v", len(body), err)
		}
		if len(r.Trailer) != 0 {
			t.Errorf("request trailers leaked: %v", r.Trailer)
		}
		// Emit the exact wire fixture: net/http's server otherwise replaces a
		// nominated Connection header when the upstream request asks for close.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 307 Temporary Redirect\r\nConnection: X-Origin-Hop, close\r\n"+
			"X-Origin-Hop: secret\r\nProxy-Authenticate: secret\r\nProxy-Authorization: secret\r\n"+
			errorHeader+": domain_denied\r\nTrailer: "+errorHeader+", Proxy-Authenticate\r\n"+
			"Location: http://denied.example/redirect\r\nTransfer-Encoding: chunked\r\n\r\n")
		_, _ = fmt.Fprintf(conn, "%x\r\n", len(payload))
		_, _ = conn.Write(payload)
		_, _ = io.WriteString(conn, "\r\n0\r\n"+errorHeader+": address_denied\r\nProxy-Authenticate: trailer-secret\r\n\r\n")
	}))
	defer origin.Close()
	_, endpoint := startProxy(t, fixtureDial(t, origin.Listener.Addr().String(), "example.com:80"))
	for _, chunked := range []bool{false, true} {
		t.Run(fmt.Sprint("chunked=", chunked), func(t *testing.T) {
			conn := proxyConn(t, endpoint)
			defer conn.Close()
			framing := fmt.Sprintf("Content-Length: %d\r\n", len(payload))
			if chunked {
				framing = "Transfer-Encoding: chunked\r\nTrailer: Proxy-Authorization\r\n"
			}
			header := "POST http://EXAMPLE.com./upload?q=secret HTTP/1.1\r\nHost: example.com:80\r\n" + framing +
				"Authorization: Bearer source-secret\r\nProxy-Authorization: Basic proxy-secret\r\nProxy-Authenticate: fake\r\n" +
				"Connection: keep-alive, X-Remove\r\nKeep-Alive: timeout=999\r\nX-Remove: secret\r\nTE: trailers\r\nProxy-Connection: keep-alive\r\n\r\n"
			if _, err := io.WriteString(conn, header); err != nil {
				t.Fatal(err)
			}
			if chunked {
				_, _ = fmt.Fprintf(conn, "%x\r\n", len(payload))
				_, _ = conn.Write(payload)
				_, _ = io.WriteString(conn, "\r\n0\r\nProxy-Authorization: trailer-proxy-secret\r\n\r\n")
			} else {
				_, _ = conn.Write(payload)
			}
			response := readResponse(t, bufio.NewReader(conn), "POST")
			defer response.Body.Close()
			if response.StatusCode != 307 || !response.Close || response.Header.Get("Location") != "http://denied.example/redirect" {
				t.Fatalf("response facts: %d %v", response.StatusCode, response.Header)
			}
			for _, key := range []string{errorHeader, "Proxy-Authenticate", "Proxy-Authorization", "X-Origin-Hop", "Trailer"} {
				if response.Header.Get(key) != "" {
					t.Errorf("response leaked %s", key)
				}
			}
			body, err := io.ReadAll(response.Body)
			if err != nil || !bytes.Equal(body, payload) {
				t.Fatalf("response corrupted: length=%d err=%v", len(body), err)
			}
			if len(response.Trailer) != 0 {
				t.Fatalf("response trailers leaked: %v", response.Trailer)
			}
		})
	}
	if requests.Load() != 2 {
		t.Fatalf("redirect followed or request retried: %d", requests.Load())
	}
}

func TestHTTP10AndExpectContinue(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		_, _ = w.Write(append([]byte("received:"), body...))
	}))
	defer origin.Close()
	_, endpoint := startProxy(t, fixtureDial(t, origin.Listener.Addr().String(), "example.com:80"))
	t.Run("HTTP10", func(t *testing.T) {
		conn := proxyConn(t, endpoint)
		defer conn.Close()
		_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.0\r\nHost: EXAMPLE.COM.\r\n\r\n")
		resp := readResponse(t, bufio.NewReader(conn), "GET")
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || string(body) != "received:" || !resp.Close {
			t.Fatalf("HTTP10: %q %v", body, err)
		}
	})
	t.Run("Expect", func(t *testing.T) {
		conn := proxyConn(t, endpoint)
		defer conn.Close()
		_, _ = io.WriteString(conn, "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\nExpect: 100-continue\r\n\r\n")
		reader := bufio.NewReader(conn)
		if resp := readResponse(t, reader, "POST"); resp.StatusCode != 100 {
			t.Fatalf("continue: %d", resp.StatusCode)
		}
		_, _ = io.WriteString(conn, "hello")
		resp := readResponse(t, reader, "POST")
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || string(body) != "received:hello" {
			t.Fatalf("expect response: %q %v", body, err)
		}
	})
}

func TestErrorMappingAndNoSensitiveDetails(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"domain", &address.Error{Code: "domain_denied"}, 403, "domain_denied"},
		{"address", &address.Error{Code: "address_denied"}, 403, "address_denied"},
		{"dns", &address.Error{Code: "dns_failed"}, 502, "dns_failed"},
		{"upstream", &address.Error{Code: "upstream_failed"}, 502, "upstream_failed"},
		{"timeout", context.DeadlineExceeded, 504, "upstream_failed"},
		{"dns timeout", errors.Join(&address.Error{Code: "dns_failed"}, context.DeadlineExceeded), 504, "dns_failed"},
		{"unknown", errors.New("secret-token /private/socket 192.168.1.2"), 502, "upstream_failed"},
		{"limit", errConnectionLimit, 503, "connection_limit"},
		{"dns limit", &address.Error{Code: "connection_limit"}, 503, "connection_limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, endpoint := startProxy(t, func(context.Context, string, string) (net.Conn, error) { return nil, tc.err })
			for _, method := range []string{"GET", "CONNECT"} {
				conn := proxyConn(t, endpoint)
				target := "http://example.com/"
				host := "example.com"
				if method == "CONNECT" {
					target, host = "example.com:443", "example.com:443"
				}
				_, _ = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\n\r\n", method, target, host)
				resp := readResponse(t, bufio.NewReader(conn), method)
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				_ = conn.Close()
				if err != nil || resp.StatusCode != tc.status || resp.Header.Get(errorHeader) != tc.code {
					t.Fatalf("error mapping: %d %v %q %v", resp.StatusCode, resp.Header, body, err)
				}
				if strings.Contains(string(body), "secret") || strings.Contains(string(body), "/private") || strings.Contains(string(body), "192.168") {
					t.Fatal("sensitive error details exposed")
				}
			}
		})
	}
}

func TestEntryLimitAndClosePending(t *testing.T) {
	s, endpoint := startProxy(t, nil)
	var clients []*net.TCPConn
	defer func() {
		for _, conn := range clients {
			_ = conn.Close()
		}
	}()
	for i := 0; i < maxDownstream; i++ {
		conn := proxyConn(t, endpoint)
		clients = append(clients, conn)
		_, _ = io.WriteString(conn, "GET http://example.com/")
	}
	await(t, func() bool { return len(s.entry) == maxDownstream })
	extra := proxyConn(t, endpoint)
	defer extra.Close()
	response := readResponse(t, bufio.NewReader(extra), "GET")
	_ = response.Body.Close()
	if response.StatusCode != 503 || response.Header.Get(errorHeader) != "connection_limit" {
		t.Fatalf("entry rejection: %d %v", response.StatusCode, response.Header)
	}
	_ = s.Close()
	for _, conn := range clients {
		if _, err := conn.Read(make([]byte, 1)); err == nil {
			t.Fatal("pending connection survived Close")
		}
	}
	if len(s.entry) != 0 || len(s.upstream) != 0 || len(s.conns) != 0 {
		t.Fatal("connection registration survived Close")
	}
	if _, ok := <-s.Errors(); ok {
		t.Fatal("normal close reported listener failure")
	}
}

func TestConcurrentCloseCancelsAndJoinsLateDials(t *testing.T) {
	entered := make(chan struct{}, 16)
	peers := make(chan net.Conn, 16)
	s, endpoint := startProxy(t, func(ctx context.Context, _, _ string) (net.Conn, error) {
		entered <- struct{}{}
		<-ctx.Done()
		conn, peer := net.Pipe()
		peers <- peer
		// Exercise a dependency that returns a connection as cancellation races.
		return conn, nil
	})
	var clients []net.Conn
	defer func() {
		for _, conn := range clients {
			_ = conn.Close()
		}
	}()
	for i := 0; i < 16; i++ {
		conn := proxyConn(t, endpoint)
		clients = append(clients, conn)
		_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
	}
	for i := 0; i < 16; i++ {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("dial not entered")
		}
	}
	var closers sync.WaitGroup
	for i := 0; i < 16; i++ {
		closers.Add(1)
		go func() { defer closers.Done(); _ = s.Close() }()
	}
	closers.Wait()
	for i := 0; i < 16; i++ {
		peer := <-peers
		_ = peer.SetDeadline(time.Now().Add(time.Second))
		if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("late dial survived Close: %v", err)
		}
		_ = peer.Close()
	}
	if len(s.conns) != 0 || len(s.entry) != 0 || len(s.upstream) != 0 {
		t.Fatal("Close did not join connection cleanup")
	}
}

func TestDownstreamDisconnectCancelsDial(t *testing.T) {
	entered, canceled := make(chan struct{}), make(chan struct{})
	_, endpoint := startProxy(t, func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	})
	conn := proxyConn(t, endpoint)
	_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("dial not entered")
	}
	_ = conn.Close()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("downstream disconnect did not cancel pending dial")
	}
}

func TestFiniteHTTPAndDialDeadlines(t *testing.T) {
	t.Run("dial", func(t *testing.T) {
		s := New(func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, &address.Error{Code: "dns_failed"}
		})
		s.limits.dial = 50 * time.Millisecond
		endpoint := serveProxy(t, s)
		conn := proxyConn(t, endpoint)
		defer conn.Close()
		_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
		resp := readResponse(t, bufio.NewReader(conn), "GET")
		_ = resp.Body.Close()
		if resp.StatusCode != 504 || resp.Header.Get(errorHeader) != "dns_failed" {
			t.Fatalf("DNS deadline: %d %v", resp.StatusCode, resp.Header)
		}
	})
	t.Run("HTTP total", func(t *testing.T) {
		peerReady := make(chan net.Conn, 1)
		s := New(func(context.Context, string, string) (net.Conn, error) {
			conn, peer := net.Pipe()
			peerReady <- peer
			go func() {
				_, _ = http.ReadRequest(bufio.NewReader(peer))
			}()
			return conn, nil
		})
		s.limits.http = 80 * time.Millisecond
		endpoint := serveProxy(t, s)
		conn := proxyConn(t, endpoint)
		defer conn.Close()
		_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
		peer := <-peerReady
		defer peer.Close()
		_, _ = io.ReadAll(conn)
		await(t, func() bool { return len(s.upstream) == 0 })
		_ = peer.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("upstream survived HTTP deadline: %v", err)
		}
	})
	t.Run("slow header", func(t *testing.T) {
		s := New(nil)
		s.limits.header = 50 * time.Millisecond
		endpoint := serveProxy(t, s)
		conn := proxyConn(t, endpoint)
		defer conn.Close()
		_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost:")
		_, _ = io.ReadAll(conn)
		await(t, func() bool { return len(s.entry) == 0 })
	})
}

func TestUpstreamMalformedResponse(t *testing.T) {
	for name, raw := range map[string]string{
		"upgrade":       "HTTP/1.1 101 Switching Protocols\r\nConnection: upgrade\r\nUpgrade: websocket\r\n\r\n",
		"large":         "HTTP/1.1 200 OK\r\nX: " + strings.Repeat("x", maxHeaderBytes) + "\r\nContent-Length: 0\r\n\r\n",
		"HTTP2":         "HTTP/2.0 200 OK\r\nContent-Length: 0\r\n\r\n",
		"interim limit": strings.Repeat("HTTP/1.1 100 Continue\r\n\r\n", 17),
	} {
		t.Run(name, func(t *testing.T) {
			_, endpoint := startProxy(t, func(context.Context, string, string) (net.Conn, error) {
				conn, peer := net.Pipe()
				go func() {
					defer peer.Close()
					_, _ = http.ReadRequest(bufio.NewReader(peer))
					_, _ = io.WriteString(peer, raw)
				}()
				return conn, nil
			})
			conn := proxyConn(t, endpoint)
			defer conn.Close()
			_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
			resp := readResponse(t, bufio.NewReader(conn), "GET")
			_ = resp.Body.Close()
			if resp.StatusCode != 502 || resp.Header.Get(errorHeader) != "upstream_failed" {
				t.Fatalf("upstream malformed response: %d %v", resp.StatusCode, resp.Header)
			}
		})
	}
}

func TestDisconnectAfterUploadCancelsUpstream(t *testing.T) {
	ready, ended := make(chan error, 1), make(chan error, 1)
	_, endpoint := startProxy(t, func(context.Context, string, string) (net.Conn, error) {
		conn, peer := net.Pipe()
		go func() {
			defer peer.Close()
			req, err := http.ReadRequest(bufio.NewReader(peer))
			if err == nil {
				var body []byte
				body, err = io.ReadAll(req.Body)
				if err == nil && string(body) != "upload-data" {
					err = fmt.Errorf("upload bytes: %q", body)
				}
			}
			ready <- err
			_, err = peer.Read(make([]byte, 1))
			ended <- err
		}()
		return conn, nil
	})
	conn := proxyConn(t, endpoint)
	defer conn.Close()
	_, _ = io.WriteString(conn, "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 11\r\n\r\nupload-data")
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("upload did not reach origin")
	}
	_ = conn.Close()
	select {
	case err := <-ended:
		if err != io.EOF {
			t.Fatalf("upstream after disconnect: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("completed upload disconnect did not cancel upstream")
	}
}

func TestEarlyOriginResponseDoesNotDrainUpload(t *testing.T) {
	_, endpoint := startProxy(t, func(context.Context, string, string) (net.Conn, error) {
		conn, peer := net.Pipe()
		go func() {
			defer peer.Close()
			_, _ = http.ReadRequest(bufio.NewReader(peer))
			_, _ = io.WriteString(peer, "HTTP/1.1 413 Content Too Large\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		}()
		return conn, nil
	})
	conn := proxyConn(t, endpoint)
	defer conn.Close()
	_, _ = io.WriteString(conn, "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 999999999\r\n\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	response := readResponse(t, bufio.NewReader(conn), "POST")
	_ = response.Body.Close()
	if response.StatusCode != 413 {
		t.Fatalf("early response: %d", response.StatusCode)
	}
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("early response waited to drain upload: %v", err)
	}
}

func TestInvalidStreamingBodyReturns400(t *testing.T) {
	_, endpoint := startProxy(t, func(context.Context, string, string) (net.Conn, error) {
		conn, peer := net.Pipe()
		go func() {
			defer peer.Close()
			req, err := http.ReadRequest(bufio.NewReader(peer))
			if err == nil {
				_, _ = io.Copy(io.Discard, req.Body)
			}
		}()
		return conn, nil
	})
	for _, framing := range []string{
		"Transfer-Encoding: chunked\r\n\r\nZ\r\n",
		"Content-Length: 10\r\n\r\nshort",
	} {
		conn := proxyConn(t, endpoint)
		_, _ = io.WriteString(conn, "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\n"+framing)
		_ = conn.CloseWrite()
		resp := readResponse(t, bufio.NewReader(conn), "POST")
		_ = resp.Body.Close()
		_ = conn.Close()
		if resp.StatusCode != 400 || resp.Header.Get(errorHeader) != "invalid_request" {
			t.Fatalf("invalid streaming body: %d %v", resp.StatusCode, resp.Header)
		}
	}
}

func TestInterimAndOriginErrorHeadersAreNotEngineErrors(t *testing.T) {
	_, endpoint := startProxy(t, func(context.Context, string, string) (net.Conn, error) {
		conn, peer := net.Pipe()
		go func() {
			defer peer.Close()
			_, _ = http.ReadRequest(bufio.NewReader(peer))
			_, _ = io.WriteString(peer, "HTTP/1.1 103 Early Hints\r\nX-Confine-Error-Code: domain_denied\r\n\r\n"+
				"HTTP/1.1 403 Forbidden\r\nConnection: close, X-Remove\r\nX-Remove: sensitive\r\n"+
				"X-Confine-Error-Code: address_denied\r\nProxy-Authentication-Info: sensitive\r\nContent-Length: 6\r\n\r\norigin")
		}()
		return conn, nil
	})
	conn := proxyConn(t, endpoint)
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
	resp := readResponse(t, bufio.NewReader(conn), "GET")
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "origin" || resp.StatusCode != 403 {
		t.Fatalf("origin error response: %d %q %v", resp.StatusCode, body, err)
	}
	for _, name := range []string{errorHeader, "X-Remove", "Proxy-Authentication-Info"} {
		if resp.Header.Get(name) != "" {
			t.Fatalf("origin error leaked %s", name)
		}
	}
}

func TestInstancesHaveIndependentDialsAndResources(t *testing.T) {
	newInstance := func(label string) (*Server, string) {
		return startProxy(t, func(context.Context, string, string) (net.Conn, error) {
			conn, peer := net.Pipe()
			go func() {
				defer peer.Close()
				_, _ = http.ReadRequest(bufio.NewReader(peer))
				_, _ = fmt.Fprintf(peer, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(label), label)
			}()
			return conn, nil
		})
	}
	a, endpointA := newInstance("instance-a")
	b, endpointB := newInstance("instance-b")
	request := func(endpoint, want string) {
		conn := proxyConn(t, endpoint)
		defer conn.Close()
		_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
		resp := readResponse(t, bufio.NewReader(conn), "GET")
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || string(body) != want {
			t.Fatalf("cross-instance response: %q %v", body, err)
		}
	}
	for i := 0; i < 20; i++ {
		request(endpointA, "instance-a")
		request(endpointB, "instance-b")
	}
	_ = a.Close()
	request(endpointB, "instance-b")
	_ = b.Close()
	if len(a.conns) != 0 || len(b.conns) != 0 || len(a.upstream) != 0 || len(b.upstream) != 0 {
		t.Fatal("instance connections were not reclaimed")
	}
}

func TestSingleUseServer(t *testing.T) {
	s := New(nil)
	_ = s.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Serve(listener); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Serve after Close: %v", err)
	}
	if _, err := listener.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatal("unused listener not closed")
	}
}
