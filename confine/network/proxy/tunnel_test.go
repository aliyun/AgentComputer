package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func tcpOrigin(t *testing.T, handler func(*net.TCPConn)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		handler(conn.(*net.TCPConn))
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("origin worker did not stop")
		}
	})
	return listener.Addr().String()
}

func connectClient(t *testing.T, endpoint string) (*net.TCPConn, *bufio.Reader) {
	t.Helper()
	conn := proxyConn(t, endpoint)
	_, _ = io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: EXAMPLE.COM.:443\r\n\r\n")
	reader := bufio.NewReader(conn)
	resp := readResponse(t, reader, "CONNECT")
	if resp.StatusCode != 200 {
		_ = conn.Close()
		t.Fatalf("CONNECT: %d %v", resp.StatusCode, resp.Header)
	}
	return conn, reader
}

func TestHTTP10CONNECTWithoutHost(t *testing.T) {
	origin := tcpOrigin(t, func(conn *net.TCPConn) {
		payload := make([]byte, 5)
		if _, err := io.ReadFull(conn, payload); err != nil || string(payload) != "proof" {
			t.Errorf("tunnel payload: %q, %v", payload, err)
			return
		}
		_, _ = conn.Write(payload)
	})
	_, endpoint := startProxy(t, func(ctx context.Context, network, target string) (net.Conn, error) {
		if target != "example.com:443" {
			t.Errorf("unchecked target: %s", target)
		}
		return (&net.Dialer{}).DialContext(ctx, network, origin)
	})
	conn := proxyConn(t, endpoint)
	defer conn.Close()
	_, _ = io.WriteString(conn, "CONNECT example.com:443 HTTP/1.0\r\n\r\nproof")
	reader := bufio.NewReader(conn)
	if response := readResponse(t, reader, "CONNECT"); response.StatusCode != 200 {
		t.Fatalf("CONNECT status: %d", response.StatusCode)
	}
	payload := make([]byte, 5)
	if _, err := io.ReadFull(reader, payload); err != nil || string(payload) != "proof" {
		t.Fatalf("tunnel response: %q, %v", payload, err)
	}
}

func TestCONNECTBufferedBytesAndDownstreamHalfClose(t *testing.T) {
	payload := bytes.Repeat([]byte("buffered-tunnel-"), 8000)
	originResult := make(chan error, 1)
	origin := tcpOrigin(t, func(conn *net.TCPConn) {
		body, err := io.ReadAll(conn)
		if err != nil || !bytes.Equal(body, payload) {
			originResult <- fmt.Errorf("tunnel input: bytes=%d err=%v", len(body), err)
			return
		}
		_, err = conn.Write(append([]byte("echo:"), body...))
		if err == nil {
			err = conn.CloseWrite()
		}
		originResult <- err
	})
	_, endpoint := startProxy(t, fixtureDial(t, origin, "example.com:443"))
	conn := proxyConn(t, endpoint)
	defer conn.Close()
	// One write puts tunnel bytes in both stages of parser read-ahead.
	packet := append([]byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n"), payload...)
	if _, err := conn.Write(packet); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	if response := readResponse(t, reader, "CONNECT"); response.StatusCode != 200 {
		t.Fatalf("CONNECT status: %d", response.StatusCode)
	}
	body, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(body, append([]byte("echo:"), payload...)) {
		t.Fatalf("reverse data after half-close: bytes=%d err=%v", len(body), err)
	}
	if err := <-originResult; err != nil {
		t.Fatal(err)
	}
}

func TestCONNECTUpstreamHalfCloseKeepsUploadOpen(t *testing.T) {
	originResult := make(chan error, 1)
	origin := tcpOrigin(t, func(conn *net.TCPConn) {
		_, err := io.WriteString(conn, "greeting")
		if err == nil {
			err = conn.CloseWrite()
		}
		if err != nil {
			originResult <- err
			return
		}
		body, err := io.ReadAll(conn)
		if err == nil && string(body) != "upload-after-origin-fin" {
			err = fmt.Errorf("upload after half-close: %q", body)
		}
		originResult <- err
	})
	_, endpoint := startProxy(t, fixtureDial(t, origin, "example.com:443"))
	conn, reader := connectClient(t, endpoint)
	defer conn.Close()
	greeting, err := io.ReadAll(reader)
	if err != nil || string(greeting) != "greeting" {
		t.Fatalf("origin half-close: %q %v", greeting, err)
	}
	if _, err := io.WriteString(conn, "upload-after-origin-fin"); err != nil {
		t.Fatal(err)
	}
	_ = conn.CloseWrite()
	if err := <-originResult; err != nil {
		t.Fatal(err)
	}
}

func TestUDSListenerPreservesCONNECTHalfClose(t *testing.T) {
	// Keep the fixture pathname below Unix socket limits even on macOS, whose
	// default test temp root can have a long per-user prefix.
	dir, err := os.MkdirTemp("/tmp", "proxy-uds-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	listener, err := net.Listen("unix", filepath.Join(dir, "p.sock"))
	if err != nil {
		t.Fatal(err)
	}
	origin := tcpOrigin(t, func(conn *net.TCPConn) {
		body, err := io.ReadAll(conn)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = conn.Write(body)
		_ = conn.CloseWrite()
	})
	s := New(fixtureDial(t, origin, "example.com:443"))
	result := make(chan error, 1)
	go func() { result <- s.Serve(listener) }()
	defer func() {
		_ = s.Close()
		if err := <-result; !errors.Is(err, net.ErrClosed) {
			t.Errorf("UDS Serve: %v", err)
		}
	}()
	client, err := net.Dial("unix", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = io.WriteString(client, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\nuds-buffered")
	_ = client.(*net.UnixConn).CloseWrite()
	reader := bufio.NewReader(client)
	if resp := readResponse(t, reader, "CONNECT"); resp.StatusCode != 200 {
		t.Fatalf("UDS CONNECT: %d", resp.StatusCode)
	}
	body, err := io.ReadAll(reader)
	if err != nil || string(body) != "uds-buffered" {
		t.Fatalf("UDS tunnel bytes: %q %v", body, err)
	}
}

func TestUDSCloseCancelsPendingCONNECTAndUpload(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS POLLHUP distinguishes full close from SHUT_WR")
	}
	for name, packet := range map[string]string{
		"CONNECT":          "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n",
		"buffered CONNECT": "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n" + strings.Repeat("t", 512),
		"upload":           "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 999999\r\n\r\n",
		"buffered upload":  "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 999999\r\n\r\n" + strings.Repeat("b", 512),
	} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "proxy-uds-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			listener, err := net.Listen("unix", filepath.Join(dir, "p.sock"))
			if err != nil {
				t.Fatal(err)
			}
			entered, canceled := make(chan struct{}), make(chan error, 1)
			s := New(func(ctx context.Context, _, _ string) (net.Conn, error) {
				close(entered)
				<-ctx.Done()
				canceled <- ctx.Err()
				return nil, ctx.Err()
			})
			result := make(chan error, 1)
			go func() { result <- s.Serve(listener) }()
			defer func() {
				_ = s.Close()
				if err := <-result; !errors.Is(err, net.ErrClosed) {
					t.Errorf("Serve: %v", err)
				}
			}()
			client, err := net.Dial("unix", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if _, err := io.WriteString(client, packet); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("dial not entered")
			}
			_ = client.Close()
			select {
			case err := <-canceled:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("close waited for dial deadline: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("UDS close did not cancel pending dial")
			}
			await(t, func() bool { return len(s.upstream) == 0 && len(s.entry) == 0 })
		})
	}
}

func TestUDSHalfCloseDuringDialPreservesBufferedTunnel(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "proxy-uds-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	listener, err := net.Listen("unix", filepath.Join(dir, "p.sock"))
	if err != nil {
		t.Fatal(err)
	}
	origin := tcpOrigin(t, func(conn *net.TCPConn) {
		body, err := io.ReadAll(conn)
		if err != nil || string(body) != "pending-half-close" {
			t.Errorf("tunnel input: %q %v", body, err)
			return
		}
		_, _ = conn.Write(body)
		_ = conn.CloseWrite()
	})
	entered, release, canceled := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	s := New(func(ctx context.Context, network, authority string) (net.Conn, error) {
		close(entered)
		select {
		case <-ctx.Done():
			canceled <- ctx.Err()
			return nil, ctx.Err()
		case <-release:
			return fixtureDial(t, origin, "example.com:443")(ctx, network, authority)
		}
	})
	result := make(chan error, 1)
	go func() { result <- s.Serve(listener) }()
	defer func() {
		_ = s.Close()
		<-result
	}()
	client, err := net.Dial("unix", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = io.WriteString(client, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\npending-half-close")
	_ = client.(*net.UnixConn).CloseWrite()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("dial not entered")
	}
	select {
	case err := <-canceled:
		t.Fatalf("half-close canceled pending dial: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	reader := bufio.NewReader(client)
	if response := readResponse(t, reader, "CONNECT"); response.StatusCode != 200 {
		t.Fatalf("CONNECT status: %d", response.StatusCode)
	}
	body, err := io.ReadAll(reader)
	if err != nil || string(body) != "pending-half-close" {
		t.Fatalf("tunnel bytes lost while dialing: %q %v", body, err)
	}
}

func TestHTTPSCONNECTVerifiesOriginCertificate(t *testing.T) {
	var received atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		_, _ = io.WriteString(w, "verified TLS")
	}))
	defer origin.Close()
	_, endpoint := startProxy(t, fixtureDial(t, origin.Listener.Addr().String(), "example.com:443"))
	proxyURL, _ := url.Parse("http://" + endpoint)
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: roots}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	resp, err := client.Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != "verified TLS" || received.Load() != 1 {
		t.Fatalf("TLS response: %q %v", body, err)
	}
	untrusted := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}
	defer untrusted.CloseIdleConnections()
	if _, err := (&http.Client{Transport: untrusted, Timeout: 3 * time.Second}).Get("https://example.com/"); err == nil {
		t.Fatal("untrusted certificate accepted")
	}
	if received.Load() != 1 {
		t.Fatal("unverified TLS reached HTTP origin")
	}
}

func TestUpstreamLimitAcrossHTTPAndCONNECTAndCloseTunnels(t *testing.T) {
	var dials atomic.Int32
	peers := make(chan net.Conn, maxUpstream)
	s, endpoint := startProxy(t, func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		conn, peer := net.Pipe()
		peers <- peer
		return conn, nil
	})
	var clients []*net.TCPConn
	defer func() {
		for _, conn := range clients {
			_ = conn.Close()
		}
	}()
	for i := 0; i < maxUpstream; i++ {
		conn, _ := connectClient(t, endpoint)
		clients = append(clients, conn)
	}
	for _, raw := range []string{
		"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n",
		"GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n",
	} {
		conn := proxyConn(t, endpoint)
		_, _ = io.WriteString(conn, raw)
		resp := readResponse(t, bufio.NewReader(conn), "GET")
		_ = resp.Body.Close()
		_ = conn.Close()
		if resp.StatusCode != 503 || resp.Header.Get(errorHeader) != "connection_limit" {
			t.Fatalf("upstream cap: %d %v", resp.StatusCode, resp.Header)
		}
	}
	if dials.Load() != maxUpstream {
		t.Fatalf("extra dial at upstream cap: %d", dials.Load())
	}
	_ = s.Close()
	for _, conn := range clients {
		if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("downstream tunnel survived Close: %v", err)
		}
	}
	for i := 0; i < maxUpstream; i++ {
		peer := <-peers
		_ = peer.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("upstream tunnel survived Close: %v", err)
		}
		_ = peer.Close()
	}
	if len(s.upstream) != 0 || len(s.conns) != 0 {
		t.Fatal("tunnels remained registered")
	}
}

func TestTunnelIdleUsesBothDirections(t *testing.T) {
	originResult := make(chan error, 1)
	origin := tcpOrigin(t, func(conn *net.TCPConn) {
		body, err := io.ReadAll(conn)
		if err == nil && string(body) != strings.Repeat("x", 10) {
			err = fmt.Errorf("one-way idle stream: %q", body)
		}
		originResult <- err
	})
	s := New(fixtureDial(t, origin, "example.com:443"))
	s.limits.idle = 180 * time.Millisecond
	endpoint := serveProxy(t, s)
	conn, reader := connectClient(t, endpoint)
	defer conn.Close()
	ticker := time.NewTicker(35 * time.Millisecond)
	defer ticker.Stop()
	for i := 0; i < 10; i++ {
		<-ticker.C
		if _, err := io.WriteString(conn, "x"); err != nil {
			t.Fatalf("healthy one-way traffic expired: %v", err)
		}
	}
	// No traffic now: both ends must expire, without waiting for server Close.
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("idle tunnel did not close: %v", err)
	}
	if err := <-originResult; err != nil {
		t.Fatal(err)
	}
	await(t, func() bool { return len(s.upstream) == 0 })
}

func TestUnexpectedListenerFailureClosesEstablishedTunnel(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	peerReady := make(chan net.Conn, 1)
	s := New(func(context.Context, string, string) (net.Conn, error) {
		conn, peer := net.Pipe()
		peerReady <- peer
		return conn, nil
	})
	defer s.Close()
	result := make(chan error, 1)
	go func() { result <- s.Serve(listener) }()
	client, reader := connectClient(t, listener.Addr().String())
	defer client.Close()
	peer := <-peerReady
	defer peer.Close()
	_ = listener.Close() // External failure, not Server.Close.
	select {
	case err := <-s.Errors():
		if !errors.Is(err, errListenerFailed) {
			t.Fatalf("listener failure event: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("missing listener failure event")
	}
	select {
	case err := <-result:
		if !errors.Is(err, errListenerFailed) {
			t.Fatalf("listener failure return: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("listener failure did not stop Serve")
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("tunnel survived listener failure: %v", err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("upstream survived listener failure: %v", err)
	}
}
