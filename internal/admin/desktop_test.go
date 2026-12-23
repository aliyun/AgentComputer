package admin

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
)

const desktopTestID = "existing-computer"

// Substitute only the Docker boundary, not routing, auth or the reverse proxy.
type desktopTestRunner struct {
	mockRunner
	lists, wakes, pins, active atomic.Int32
	released                   chan struct{}
}

func newDesktopTestRunner(state string) *desktopTestRunner {
	return &desktopTestRunner{
		mockRunner: mockRunner{containers: []docker.ContainerInfo{{ID: desktopTestID, Status: state}}},
		released:   make(chan struct{}, 1),
	}
}

func (d *desktopTestRunner) ListContainers(ctx context.Context) ([]docker.ContainerInfo, error) {
	d.lists.Add(1)
	return d.mockRunner.ListContainers(ctx)
}

func (d *desktopTestRunner) WakeComputer(_ context.Context, id string) error {
	d.wakes.Add(1)
	if id != desktopTestID {
		return errBoom
	}
	return nil
}

func (d *desktopTestRunner) PinComputer(id string) (func(), error) {
	d.pins.Add(1)
	if id != desktopTestID || d.containers[0].Status != "running" {
		return nil, errBoom
	}
	d.active.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() { d.active.Add(-1); d.released <- struct{}{} })
	}, nil
}

func desktopTestConfig(t *testing.T, upstream *httptest.Server, trusted bool) *config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Mode = "docker"
	cfg.DockerExecution.StateDir = t.TempDir()
	cfg.DockerExecution.Env = map[string]string{"NOVNC_USER": "desktop-test-user"}
	if upstream != nil {
		u, err := url.Parse(upstream.URL)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DockerExecution.Ports = []string{fmt.Sprintf("%s:%s:6080", u.Hostname(), u.Port())}
		if err := os.WriteFile(filepath.Join(cfg.DockerExecution.StateDir, "novnc-password"), []byte("test-only-desktop-password"), 0600); err != nil {
			t.Fatal(err)
		}
		if trusted {
			ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw})
			if err := os.WriteFile(filepath.Join(cfg.DockerExecution.StateDir, "ca.crt"), ca, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return cfg
}

func desktopTestRoutes(t *testing.T, runner *desktopTestRunner, sm *SessionManager, cfg *config.Config) http.Handler {
	t.Helper()
	h := NewAdminHandler(config.NewStore(cfg), runner, nil)
	r := chi.NewRouter()
	RegisterRoutes(r, sm, "desktop-test-token", h, consoleBundle(), nil)
	return r
}

func desktopTestSession(t *testing.T, sm *SessionManager) string {
	t.Helper()
	session, err := sm.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func desktopTestRequest(router http.Handler, method, id, endpoint, session, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://admin.test/admin/api/containers/"+id+"/"+endpoint, nil)
	if session != "" {
		req.AddCookie(&http.Cookie{Name: "session", Value: session})
	}
	req.Header.Set("Origin", origin)
	if endpoint == "desktop" {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestAdminDesktopRoutesRejectUnauthenticatedSessions(t *testing.T) {
	runner := newDesktopTestRunner("running")
	sm := NewSessionManager("desktop-test-token", time.Hour)
	router := desktopTestRoutes(t, runner, sm, desktopTestConfig(t, nil, false))
	raw, err := base64.URLEncoding.DecodeString(desktopTestSession(t, sm))
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), raw...)
	tampered[8] ^= 1
	// Preserve a valid HMAC so this exercises expiry, not signature rejection.
	binary.BigEndian.PutUint64(raw[:8], uint64(time.Now().Add(-2*time.Hour).Unix()))
	mac := hmac.New(sha256.New, sm.secretKey)
	mac.Write(raw[:24])
	copy(raw[24:], mac.Sum(nil))
	expired := base64.URLEncoding.EncodeToString(raw)
	if sm.ValidateSession(expired) {
		t.Fatal("expired fixture still validates")
	}
	for _, endpoint := range []struct{ method, path string }{{http.MethodPost, "wake"}, {http.MethodGet, "desktop"}} {
		for _, credential := range []struct{ name, value string }{
			{"missing", ""},
			{"invalid-base64", "!!!not-base64!!!"},
			{"short-payload", base64.URLEncoding.EncodeToString(raw[:1])},
			{"timestamp-only", base64.URLEncoding.EncodeToString(raw[:8])},
			{"truncated-signature", base64.URLEncoding.EncodeToString(raw[:len(raw)-1])},
			{"tampered", base64.URLEncoding.EncodeToString(tampered)},
			{"expired", expired},
		} {
			t.Run(endpoint.path+"/"+credential.name, func(t *testing.T) {
				rec := desktopTestRequest(router, endpoint.method, desktopTestID, endpoint.path, credential.value, "http://admin.test")
				var body map[string]string
				if rec.Code != http.StatusUnauthorized || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body["error"] == "" {
					t.Fatalf("expected 401 JSON, got %d %s", rec.Code, rec.Body.String())
				}
				if runner.lists.Load()+runner.wakes.Load()+runner.pins.Load() != 0 {
					t.Fatal("unauthorized request reached runner")
				}
			})
		}
	}
}

func TestAdminDesktopFrozenRequiresExplicitWake(t *testing.T) {
	runner := newDesktopTestRunner("frozen")
	sm := NewSessionManager("desktop-test-token", time.Hour)
	router := desktopTestRoutes(t, runner, sm, desktopTestConfig(t, nil, false))
	session := desktopTestSession(t, sm)
	rec := desktopTestRequest(router, http.MethodGet, desktopTestID, "desktop", session, "http://admin.test")
	if rec.Code != http.StatusConflict || runner.wakes.Load() != 0 || runner.pins.Load() != 0 {
		t.Fatalf("frozen desktop must not wake/pin: %d %s", rec.Code, rec.Body.String())
	}
	rec = desktopTestRequest(router, http.MethodPost, desktopTestID, "wake", session, "http://admin.test")
	if rec.Code != http.StatusNoContent || runner.wakes.Load() != 1 || runner.pins.Load() != 0 {
		t.Fatalf("explicit wake did not reach existing ID: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminDesktopRoutesUnknownID(t *testing.T) {
	runner := newDesktopTestRunner("running")
	sm := NewSessionManager("desktop-test-token", time.Hour)
	router := desktopTestRoutes(t, runner, sm, desktopTestConfig(t, nil, false))
	session := desktopTestSession(t, sm)
	for _, endpoint := range []struct{ method, path string }{{http.MethodPost, "wake"}, {http.MethodGet, "desktop"}} {
		t.Run(endpoint.path, func(t *testing.T) {
			rec := desktopTestRequest(router, endpoint.method, "!invalid-container-name!", endpoint.path, session, "http://admin.test")
			if rec.Code != http.StatusNotFound || runner.wakes.Load()+runner.pins.Load() != 0 {
				t.Fatalf("unknown ID reached wake/pin: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
	if len(runner.containers) != 1 || runner.containers[0].ID != desktopTestID {
		t.Fatal("unknown ID changed the computer inventory")
	}
}

func TestAdminDesktopRoutesRejectForeignOrMissingOrigin(t *testing.T) {
	runner := newDesktopTestRunner("running")
	sm := NewSessionManager("desktop-test-token", time.Hour)
	router := desktopTestRoutes(t, runner, sm, desktopTestConfig(t, nil, false))
	session := desktopTestSession(t, sm)
	for _, tc := range []struct{ name, method, endpoint, origin string }{
		{"desktop-foreign", http.MethodGet, "desktop", "https://foreign.test"},
		{"desktop-missing", http.MethodGet, "desktop", ""},
		{"wake-foreign", http.MethodPost, "wake", "https://foreign.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := desktopTestRequest(router, tc.method, desktopTestID, tc.endpoint, session, tc.origin)
			if rec.Code != http.StatusForbidden || runner.lists.Load()+runner.wakes.Load()+runner.pins.Load() != 0 {
				t.Fatalf("rejected origin reached runner: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func desktopTestEchoServer(t *testing.T, certificates ...tls.Certificate) (*httptest.Server, <-chan *http.Request, <-chan struct{}) {
	t.Helper()
	requests := make(chan *http.Request, 1)
	closed := make(chan struct{})
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Clone(context.Background())
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, http.Header{
			"Set-Cookie":       {"upstream-secret=test-only-desktop-password"},
			"WWW-Authenticate": {`Basic realm="test-only-desktop-password"`},
		})
		if err != nil {
			t.Errorf("upstream websocket upgrade failed: %v", err)
			close(closed)
			return
		}
		defer close(closed)
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, []byte("upstream-ready")); err != nil {
			return
		}
		for {
			kind, message, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(kind, message); err != nil {
				return
			}
		}
	}))
	if len(certificates) != 0 {
		upstream.TLS = &tls.Config{Certificates: certificates}
	}
	upstream.StartTLS()
	t.Cleanup(upstream.Close)
	return upstream, requests, closed
}

func desktopTestDial(t *testing.T, admin *httptest.Server, session, query string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	headers := http.Header{
		"Origin":        {admin.URL},
		"Cookie":        {"session=" + session + "; caller-cookie=must-not-forward"},
		"Authorization": {"Bearer caller-selected-secret"},
		"X-Secret":      {"must-not-forward"},
	}
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	return dialer.Dial("ws"+strings.TrimPrefix(admin.URL, "http")+"/admin/api/containers/"+desktopTestID+"/desktop"+query, headers)
}

func awaitDesktopTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for desktop lifecycle")
		var zero T
		return zero
	}
}

func TestAdminDesktopWebSocketProxyEchoAndPinLifetime(t *testing.T) {
	upstream, requests, closed := desktopTestEchoServer(t)
	runner := newDesktopTestRunner("running")
	sm := NewSessionManager("desktop-test-token", time.Hour)
	admin := httptest.NewServer(desktopTestRoutes(t, runner, sm, desktopTestConfig(t, upstream, true)))
	defer admin.Close()
	conn, resp, err := desktopTestDial(t, admin, desktopTestSession(t, sm), "?host=foreign.test&port=443&path=/redirect&target=https%3A%2F%2Fforeign.test")
	if err != nil {
		t.Fatalf("trusted TLS websocket proxy failed: %v", err)
	}
	defer conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Set-Cookie") != "" || resp.Header.Get("WWW-Authenticate") != "" {
		t.Fatalf("unexpected websocket response headers: %v", resp.Header)
	}
	request := awaitDesktopTest(t, requests)
	user, password, ok := request.BasicAuth()
	u, _ := url.Parse(upstream.URL)
	if !ok || user != "desktop-test-user" || password != "test-only-desktop-password" {
		t.Fatal("upstream did not receive configured Basic credentials")
	}
	if request.Header.Get("Cookie") != "" || request.Header.Get("X-Secret") != "" || request.Header.Get("Origin") != upstream.URL || request.Host != u.Host {
		t.Fatalf("caller headers escaped proxy boundary: %v", request.Header)
	}
	if request.URL.Path != "/websockify" || request.URL.RawQuery != "" {
		t.Fatalf("caller query redirected fixed target: %s", request.URL)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	kind, greeting, err := conn.ReadMessage()
	if err != nil || kind != websocket.TextMessage || string(greeting) != "upstream-ready" {
		t.Fatalf("unsolicited upstream message not forwarded: %q %v", greeting, err)
	}
	for _, tc := range []struct {
		kind int
		data []byte
	}{{websocket.TextMessage, []byte("client-to-upstream")}, {websocket.BinaryMessage, []byte{0, 255, 1, 128}}} {
		if err := conn.WriteMessage(tc.kind, tc.data); err != nil {
			t.Fatal(err)
		}
		kind, data, err := conn.ReadMessage()
		if err != nil || kind != tc.kind || !bytes.Equal(data, tc.data) {
			t.Fatalf("websocket echo mismatch: kind=%d data=%q err=%v", kind, data, err)
		}
	}
	if runner.active.Load() != 1 || runner.pins.Load() != 1 || runner.wakes.Load() != 0 {
		t.Fatal("connected desktop must hold one pin without waking")
	}
	conn.Close()
	awaitDesktopTest(t, closed)
	awaitDesktopTest(t, runner.released)
	if runner.active.Load() != 0 {
		t.Fatal("disconnected desktop leaked its pin")
	}
}

func TestAdminDesktopWebSocketConfiguredDNSSAN(t *testing.T) {
	const dnsName = "desktop.example.test"
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{dnsName},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	for _, tc := range []struct {
		name, san string
		succeeds  bool
	}{
		{"first-DNS-matches", "IP:127.0.0.1,DNS:" + dnsName + ",DNS:wrong.example.test", true},
		{"first-DNS-wrong", "DNS:wrong.example.test,DNS:" + dnsName, false},
		{"IP-only", "IP:127.0.0.1", false},
		{"no-SAN", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, requests, closed := desktopTestEchoServer(t, certificate)
			cfg := desktopTestConfig(t, upstream, true)
			cfg.DockerExecution.Env["TLS_SAN"] = tc.san
			target, _, transport, err := desktopTarget(cfg.DockerExecution)
			if err != nil {
				t.Fatal(err)
			}
			defer transport.CloseIdleConnections()
			if target.String() != upstream.URL+"/websockify" || target.Hostname() != "127.0.0.1" {
				t.Fatalf("DNS SAN changed fixed local target: %s", target)
			}
			runner := newDesktopTestRunner("running")
			sm := NewSessionManager("desktop-test-token", time.Hour)
			admin := httptest.NewServer(desktopTestRoutes(t, runner, sm, cfg))
			defer admin.Close()
			session := desktopTestSession(t, sm)
			conn, resp, err := desktopTestDial(t, admin, session, "?host="+dnsName+"&server_name="+dnsName+"&target=https%3A%2F%2F"+dnsName)
			if tc.succeeds {
				if err != nil {
					t.Fatalf("trusted domain-only TLS websocket failed: %v", err)
				}
				defer conn.Close()
				request := awaitDesktopTest(t, requests)
				user, password, ok := request.BasicAuth()
				if !ok || user != "desktop-test-user" || password != "test-only-desktop-password" {
					t.Fatal("upstream did not receive configured Basic credentials")
				}
				if request.TLS.ServerName != dnsName || request.Host != target.Host || request.Header.Get("Origin") != upstream.URL || request.URL.Path != target.Path || request.URL.RawQuery != "" {
					t.Fatalf("unexpected upstream SNI or fixed target: SNI=%s host=%s origin=%s URL=%s", request.TLS.ServerName, request.Host, request.Header.Get("Origin"), request.URL)
				}
				if request.Header.Get("Cookie") != "" || request.Header.Get("X-Secret") != "" || resp.Header.Get("Set-Cookie") != "" || resp.Header.Get("WWW-Authenticate") != "" {
					t.Fatal("credentials escaped the websocket proxy boundary")
				}
				conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				if _, greeting, err := conn.ReadMessage(); err != nil || string(greeting) != "upstream-ready" {
					t.Fatalf("TLS websocket greeting failed: %q %v", greeting, err)
				}
				if err := conn.WriteMessage(websocket.TextMessage, []byte("domain-only-TLS-echo")); err != nil {
					t.Fatal(err)
				}
				if _, message, err := conn.ReadMessage(); err != nil || string(message) != "domain-only-TLS-echo" {
					t.Fatalf("TLS websocket echo failed: %q %v", message, err)
				}
				conn.Close()
				awaitDesktopTest(t, closed)
			} else {
				if conn != nil {
					conn.Close()
					t.Fatal("mismatched TLS name unexpectedly upgraded")
				}
				if err == nil || resp == nil || resp.StatusCode != http.StatusBadGateway {
					t.Fatalf("expected sanitized TLS failure, got response=%v error=%v", resp, err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				var problem map[string]string
				if json.Unmarshal(body, &problem) != nil || problem["error"] != "computer desktop connection failed" || resp.Header.Get("WWW-Authenticate") != "" || resp.Header.Get("Set-Cookie") != "" {
					t.Fatalf("unsanitized TLS failure: headers=%v body=%s", resp.Header, body)
				}
				for _, secret := range []string{"test-only-desktop-password", "desktop-test-user", "caller-selected-secret", session} {
					if strings.Contains(string(body)+fmt.Sprint(resp.Header), secret) {
						t.Fatal("TLS failure leaked credentials")
					}
				}
				select {
				case <-requests:
					t.Fatal("credentials reached upstream before TLS name verification")
				default:
				}
			}
			awaitDesktopTest(t, runner.released)
			if runner.active.Load() != 0 {
				t.Fatal("TLS websocket leaked its pin")
			}
		})
	}
}

func TestAdminDesktopWebSocketClosesAtSignedSessionExpiry(t *testing.T) {
	upstream, _, closed := desktopTestEchoServer(t)
	runner := newDesktopTestRunner("running")
	sm := NewSessionManager("desktop-test-token", 2*time.Second)
	admin := httptest.NewServer(desktopTestRoutes(t, runner, sm, desktopTestConfig(t, upstream, true)))
	defer admin.Close()
	session := desktopTestSession(t, sm)
	raw, _ := base64.URLEncoding.DecodeString(session)
	expiry := time.Unix(int64(binary.BigEndian.Uint64(raw[:8])), 0).Add(sm.maxAge)
	conn, _, err := desktopTestDial(t, admin, session, "")
	if err != nil {
		t.Fatalf("unexpired websocket could not connect: %v", err)
	}
	defer conn.Close()
	conn.SetReadDeadline(expiry.Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("initial upstream message failed: %v", err)
	}
	if runner.active.Load() != 1 {
		t.Fatal("connection did not acquire its lifetime pin")
	}
	_, _, err = conn.ReadMessage()
	var networkError net.Error
	if err == nil || (errors.As(err, &networkError) && networkError.Timeout()) {
		t.Fatalf("session expiry did not close the current connection: %v", err)
	}
	if time.Now().Before(expiry) {
		t.Fatal("websocket closed before signed session expiry")
	}
	awaitDesktopTest(t, closed)
	awaitDesktopTest(t, runner.released)
	if runner.active.Load() != 0 {
		t.Fatal("expired websocket leaked its pin")
	}
}

func TestAdminDesktopStalledReaderReleasesPinAtSessionExpiry(t *testing.T) {
	closed := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(closed)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		payload := make([]byte, 1024*1024)
		for i := 0; i < 32; i++ {
			if err := conn.WriteMessage(websocket.BinaryMessage, payload); err != nil {
				return
			}
		}
		conn.ReadMessage()
	}))
	defer upstream.Close()
	runner := newDesktopTestRunner("running")
	sm := NewSessionManager("desktop-test-token", 3*time.Second)
	admin := httptest.NewServer(desktopTestRoutes(t, runner, sm, desktopTestConfig(t, upstream, true)))
	defer admin.Close()
	conn, _, err := desktopTestDial(t, admin, desktopTestSession(t, sm), "")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if tcp, ok := conn.UnderlyingConn().(*net.TCPConn); ok {
		if err := tcp.SetReadBuffer(1024); err != nil {
			t.Fatal(err)
		}
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	// Observe the frame header without draining its payload; socket buffers may fill before two writes finish.
	if kind, _, err := conn.NextReader(); err != nil || kind != websocket.BinaryMessage {
		t.Fatalf("upstream did not begin streaming: type=%d err=%v", kind, err)
	}
	if runner.active.Load() != 1 {
		t.Fatal("streaming desktop did not hold its pin")
	}
	awaitDesktopTest(t, runner.released)
	awaitDesktopTest(t, closed)
	if runner.active.Load() != 0 {
		t.Fatal("non-reading client leaked its pin after session expiry")
	}
}

func TestAdminDesktopWebSocketUpstreamErrorsDoNotLeakCredentials(t *testing.T) {
	for _, trusted := range []bool{true, false} {
		name := "untrusted-TLS"
		if trusted {
			name = "upstream-auth-refusal"
		}
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("WWW-Authenticate", `Basic realm="test-only-desktop-password"`)
				w.Header().Set("Set-Cookie", "upstream-secret=test-only-desktop-password")
				http.Error(w, "test-only-desktop-password", http.StatusUnauthorized)
			}))
			defer upstream.Close()
			runner := newDesktopTestRunner("running")
			sm := NewSessionManager("desktop-test-token", time.Hour)
			admin := httptest.NewServer(desktopTestRoutes(t, runner, sm, desktopTestConfig(t, upstream, trusted)))
			defer admin.Close()
			conn, resp, err := desktopTestDial(t, admin, desktopTestSession(t, sm), "")
			if conn != nil {
				conn.Close()
				t.Fatal("failed upstream unexpectedly upgraded")
			}
			if err == nil || resp == nil || resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("expected sanitized 502, got response=%v error=%v", resp, err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			var problem map[string]string
			if json.Unmarshal(body, &problem) != nil || problem["error"] == "" || strings.Contains(string(body), "test-only-desktop-password") || resp.Header.Get("WWW-Authenticate") != "" || resp.Header.Get("Set-Cookie") != "" {
				t.Fatalf("upstream credentials leaked: headers=%v body=%s", resp.Header, body)
			}
			wantRequests := int32(0)
			if trusted {
				wantRequests = 1
			}
			if requests.Load() != wantRequests {
				t.Fatalf("TLS verification boundary: upstream requests=%d, want %d", requests.Load(), wantRequests)
			}
			awaitDesktopTest(t, runner.released)
			if runner.active.Load() != 0 || runner.pins.Load() != 1 || runner.wakes.Load() != 0 {
				t.Fatal("failed upstream leaked pin or woke computer")
			}
		})
	}
}
