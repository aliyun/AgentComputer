package admin

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcomputer/internal/api"
	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/config"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/storage"
)

func adminSecretsService(t *testing.T) *secrets.Service {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"data", "keys"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	database, key := filepath.Join(root, "data", "agentcomputer.db"), filepath.Join(root, "keys", "secrets.key")
	if err := secrets.Initialize(database, key, false); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	service, err := secrets.New(db, key)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestAdminSecretsSessionOriginAndSharedRESTService(t *testing.T) {
	service := adminSecretsService(t)
	h := NewAdminHandler(config.NewStore(config.DefaultConfig()), nil, nil)
	h.SetSecrets(service)
	router, logs, cookie := auditedAdmin(t, h, "token")
	request := func(method, path, body, origin string, session bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://agentcomputer.test"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if session {
			r.AddCookie(cookie)
		}
		r.Header.Set("Forwarded", "host=evil.test;proto=https")
		r.Header.Set("X-Forwarded-Host", "evil.test")
		r.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct{ method, path, body string }{{"POST", "/admin/api/secrets", `{"name":"api-key","value":"TEST_ONLY_ADMIN_VALUE"}`}, {"GET", "/admin/api/secrets", ""}, {"GET", "/admin/api/secrets/api-key", ""}, {"PATCH", "/admin/api/secrets/api-key", `{"description":"safe"}`}, {"DELETE", "/admin/api/secrets/api-key", ""}} {
		w := request(tc.method, tc.path, tc.body, "http://agentcomputer.test", false)
		if w.Code != 401 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("admin secrets bypassed session/cache boundary")
		}
	}
	for _, origin := range []string{"", "null", "https://agentcomputer.test", "http://evil.test", "https://evil.test", "http://agentcomputer.test/", "http://agentcomputer.test?x=y", "http://agentcomputer.test#x", "http://user@agentcomputer.test"} {
		w := request("POST", "/admin/api/secrets", `{"name":"api-key","value":"TEST_ONLY_ADMIN_VALUE"}`, origin, true)
		if w.Code != 403 || !strings.Contains(w.Body.String(), `"error_type":"forbidden"`) {
			t.Fatal("untrusted Origin accepted")
		}
	}
	items, err := service.List(context.Background())
	if err != nil || len(items) != 0 {
		t.Fatal("denied writes touched service")
	}
	w := request("POST", "/admin/api/secrets", `{"name":"api-key","value":"TEST_ONLY_ADMIN_VALUE","description":"admin purpose"}`, "http://agentcomputer.test", true)
	if w.Code != 201 {
		t.Fatalf("same-origin create status %d", w.Code)
	}
	var first apitypes.SecretInfo
	json.Unmarshal(w.Body.Bytes(), &first)
	rest := api.NewRouter(nil, nil, nil, nil, "token", "local", nil, nil, service)
	r := httptest.NewRequest("GET", "/secrets/api-key", nil)
	r.Header.Set("Authorization", "Bearer token")
	w = httptest.NewRecorder()
	rest.ServeHTTP(w, r)
	var fromREST apitypes.SecretInfo
	json.Unmarshal(w.Body.Bytes(), &fromREST)
	if w.Code != 200 || fromREST.ID != first.ID || fromREST.ETag != first.ETag {
		t.Fatal("REST/admin do not share service")
	}
	for _, method := range []string{"PATCH", "DELETE"} {
		w = request(method, "/admin/api/secrets/api-key", `{"description":"cross-site"}`, "http://evil.test", true)
		if w.Code != 403 {
			t.Fatal("write Origin boundary incomplete")
		}
	}
	w = request("PATCH", "/admin/api/secrets/api-key", `{"description":null}`, "http://agentcomputer.test", true)
	if w.Code != 400 {
		t.Fatal("admin strict null rule missing")
	}
	w = request("GET", "/admin/api/secrets/api-key", "", "http://evil.test", true)
	if w.Code != 200 {
		t.Fatal("read incorrectly requires write Origin")
	}
	if strings.Contains(logs.String(), "TEST_ONLY_ADMIN_VALUE") || strings.Contains(logs.String(), "admin purpose") {
		t.Fatal("admin management audit leaked input")
	}
}

// These barriers stop real body reads and storage context checks, not a mock
// service. The session/origin middleware never consults Context.Done; storage's
// Write and database/sql's connection acquisition do, before opening a transaction.
type adminSecretsBarrier struct {
	entered, release       chan struct{}
	enterOnce, releaseOnce sync.Once
}

func newAdminSecretsBarrier() *adminSecretsBarrier {
	return &adminSecretsBarrier{entered: make(chan struct{}), release: make(chan struct{})}
}

func (b *adminSecretsBarrier) block() {
	b.enterOnce.Do(func() { close(b.entered) })
	<-b.release
}

func (b *adminSecretsBarrier) unblock() {
	b.releaseOnce.Do(func() { close(b.release) })
}

type adminSecretsBlockedBody struct {
	*strings.Reader
	barrier *adminSecretsBarrier
}

func (b *adminSecretsBlockedBody) Read(p []byte) (int, error) {
	b.barrier.block()
	return b.Reader.Read(p)
}

func (b *adminSecretsBlockedBody) Close() error { return nil }

type adminSecretsStorageContext struct {
	context.Context
	barrier *adminSecretsBarrier
}

func (c *adminSecretsStorageContext) Done() <-chan struct{} {
	c.barrier.block()
	return c.Context.Done()
}

func waitAdminSecrets(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("admin secrets handler did not reach the expected boundary")
	}
}

func startAdminSecrets(t *testing.T, router http.Handler, r *http.Request, barriers ...*adminSecretsBarrier) (*httptest.ResponseRecorder, <-chan struct{}) {
	t.Helper()
	w := httptest.NewRecorder()
	started, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		close(started)
		router.ServeHTTP(w, r)
	}()
	<-started
	t.Cleanup(func() {
		for _, b := range barriers {
			b.unblock()
		}
		waitAdminSecrets(t, done)
	})
	return w, done
}

var adminSecretsCRUD = []struct {
	method, path, body string
	status             int
}{
	{"POST", "/admin/api/secrets", `{"name":"api-key","value":"TEST_ONLY_GATE_VALUE"}`, 201},
	{"GET", "/admin/api/secrets", "", 200},
	{"GET", "/admin/api/secrets/api-key", "", 200},
	{"PATCH", "/admin/api/secrets/api-key", `{"description":"updated"}`, 200},
	{"DELETE", "/admin/api/secrets/api-key", "", 204},
}

func adminSecretsGateFixture(t *testing.T, busy *inflight.Gate, seed bool) (http.Handler, *http.Cookie, *secrets.Service) {
	t.Helper()
	service := adminSecretsService(t)
	if seed {
		if _, err := service.Create(context.Background(), "api-key", "TEST_ONLY_GATE_VALUE", "original"); err != nil {
			t.Fatal(err)
		}
	}
	h := NewAdminHandler(config.NewStore(config.DefaultConfig()), nil, nil)
	h.SetSecrets(service)
	h.SetInFlightGate(busy)
	router, _, cookie := auditedAdmin(t, h, "token")
	return router, cookie, service
}

func adminSecretsGateRequest(method, path, body, origin string, cookie *http.Cookie) (*http.Request, *adminSecretsBarrier, *adminSecretsBarrier) {
	bodyBarrier, storageBarrier := newAdminSecretsBarrier(), newAdminSecretsBarrier()
	r := httptest.NewRequest(method, "http://agentcomputer.test"+path, nil)
	r.Body = &adminSecretsBlockedBody{Reader: strings.NewReader(body), barrier: bodyBarrier}
	r = r.WithContext(&adminSecretsStorageContext{Context: r.Context(), barrier: storageBarrier})
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", origin)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	return r, bodyBarrier, storageBarrier
}

func assertAdminSecretsState(t *testing.T, service *secrets.Service, count int, version int64) {
	t.Helper()
	items, err := service.List(context.Background())
	if err != nil || len(items) != count || count > 0 && items[0].Version != version {
		t.Fatalf("unexpected persisted secrets state: count=%d, err=%v", len(items), err)
	}
}

func TestAdminSecretsCRUDIsInFlightAndCompletionRefreshesQuiet(t *testing.T) {
	for _, tc := range adminSecretsCRUD {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			// A zero-value gate's old completion stamp makes the quiet assertion
			// meaningful without waiting or resetting private gate internals.
			busy := new(inflight.Gate)
			if !busy.Freeze(time.Hour) {
				t.Fatal("expected an old, idle gate")
			}
			busy.Unfreeze()
			router, cookie, service := adminSecretsGateFixture(t, busy, tc.method != "POST")
			r, body, storage := adminSecretsGateRequest(tc.method, tc.path, tc.body, "http://agentcomputer.test", cookie)
			startedAt := time.Now()
			w, done := startAdminSecrets(t, router, r, body, storage)
			if tc.method == "POST" || tc.method == "PATCH" {
				waitAdminSecrets(t, body.entered)
				if busy.Freeze(0) {
					busy.Unfreeze()
					t.Fatal("the gate froze during a secrets body read")
				}
				body.unblock()
			}
			waitAdminSecrets(t, storage.entered)
			if busy.Freeze(0) {
				busy.Unfreeze()
				t.Fatal("the gate froze during a secrets storage operation")
			}
			storage.unblock()
			waitAdminSecrets(t, done)
			if w.Code != tc.status {
				t.Fatalf("status=%d, want %d", w.Code, tc.status)
			}
			if !busy.Freeze(0) {
				t.Fatal("completed handler left work in flight")
			}
			busy.Unfreeze()
			if busy.Freeze(time.Hour) {
				busy.Unfreeze()
				t.Fatal("completion did not reset the quiet period")
			}
			if busy.Idle() > time.Since(startedAt) {
				t.Fatal("completion did not refresh idle time")
			}
			count, version := 1, int64(1)
			if tc.method == "PATCH" {
				version = 2
			} else if tc.method == "DELETE" {
				count = 0
			}
			assertAdminSecretsState(t, service, count, version)
		})
	}
}

func TestAdminSecretsFrozenGateDefersBodyAndStorageUntilUnfreeze(t *testing.T) {
	for _, tc := range adminSecretsCRUD {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			busy := inflight.New()
			router, cookie, service := adminSecretsGateFixture(t, busy, tc.method != "POST")
			if !busy.Freeze(0) {
				t.Fatal("could not freeze idle gate")
			}
			// Cleanup must unfreeze before request cleanup waits for blocked
			// handlers, including when an assertion fails.
			frozen := true
			unfreeze := func() {
				if frozen {
					busy.Unfreeze()
					frozen = false
				}
			}
			r, body, storage := adminSecretsGateRequest(tc.method, tc.path, tc.body, "http://agentcomputer.test", cookie)
			w, done := startAdminSecrets(t, router, r, body, storage)
			t.Cleanup(unfreeze)
			select {
			case <-body.entered:
				t.Fatal("frozen request started reading its body")
			case <-storage.entered:
				t.Fatal("frozen request entered storage")
			case <-done:
				t.Fatal("frozen request completed without waiting")
			case <-time.After(50 * time.Millisecond):
			}
			count := 1
			if tc.method == "POST" {
				count = 0
			}
			assertAdminSecretsState(t, service, count, 1)
			unfreeze()
			if tc.method == "POST" || tc.method == "PATCH" {
				waitAdminSecrets(t, body.entered)
				body.unblock()
			}
			waitAdminSecrets(t, storage.entered)
			storage.unblock()
			waitAdminSecrets(t, done)
			if w.Code != tc.status {
				t.Fatalf("unfrozen status=%d, want %d", w.Code, tc.status)
			}
		})
	}
}

func TestAdminSecretsFrozenGateDoesNotDelayAuthenticationOrOriginRejection(t *testing.T) {
	for _, tc := range adminSecretsCRUD {
		for _, authenticated := range []bool{false, true} {
			if authenticated && tc.method == "GET" {
				continue // Reads deliberately do not require same-origin headers.
			}
			name := tc.method + tc.path + "/unauthenticated"
			if authenticated {
				name = tc.method + tc.path + "/cross-origin"
			}
			t.Run(name, func(t *testing.T) {
				busy := new(inflight.Gate)
				router, cookie, service := adminSecretsGateFixture(t, busy, true)
				if !busy.Freeze(time.Hour) {
					t.Fatal("could not freeze idle gate")
				}
				origin, status := "http://agentcomputer.test", http.StatusUnauthorized
				if authenticated {
					origin, status = "http://evil.test", http.StatusForbidden
				} else {
					cookie = nil
				}
				r, body, storage := adminSecretsGateRequest(tc.method, tc.path, tc.body, origin, cookie)
				w, done := startAdminSecrets(t, router, r, body, storage)
				t.Cleanup(busy.Unfreeze)
				waitAdminSecrets(t, done)
				if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("denied status=%d, want %d with no-store", w.Code, status)
				}
				select {
				case <-body.entered:
					t.Fatal("denied request read its body")
				case <-storage.entered:
					t.Fatal("denied request touched storage")
				default:
				}
				assertAdminSecretsState(t, service, 1, 1)
				if busy.Idle() < time.Hour {
					t.Fatal("denied request refreshed the quiet period")
				}
			})
		}
	}
}

func TestAdminSecretsGateDoesNotFreezeOtherAdminRoutes(t *testing.T) {
	busy := inflight.New()
	router, cookie, _ := adminSecretsGateFixture(t, busy, false)
	if !busy.Freeze(0) {
		t.Fatal("could not freeze idle gate")
	}
	r := httptest.NewRequest("GET", "http://agentcomputer.test/admin/api/overview", nil)
	r.AddCookie(cookie)
	w, done := startAdminSecrets(t, router, r)
	t.Cleanup(busy.Unfreeze)
	waitAdminSecrets(t, done)
	if w.Code != http.StatusOK {
		t.Fatalf("other admin route status=%d", w.Code)
	}
}

// auditedAdmin assembles the production RegisterRoutes tree. Ignore its synthetic
// cookie: these tests use only a cookie returned by the real login endpoint.
func adminOriginFixture(t *testing.T, origin string) (http.Handler, *secrets.Service, *config.Store, string) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Auth.AdminOrigin = origin
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	store := config.NewStore(cfg)
	path := filepath.Join(t.TempDir(), "config.json")
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	h := NewAdminHandler(store, nil, nil)
	// Effective startup intent may differ from the saved snapshot. Route assembly
	// must use SetRuntimeConfig's immutable snapshot, not the store's latest value.
	h.SetRuntimeConfig(cfg)
	store.Update(func(next *config.Config) { next.Auth.AdminOrigin = "https://saved-but-inactive.test" })
	service := adminSecretsService(t)
	h.SetSecrets(service)
	router, _, _ := auditedAdmin(t, h, "token")
	return router, service, store, path
}

func adminOriginRequest(router http.Handler, method, path, body string, origins []string, cookie *http.Cookie, tlsRequest bool, forwardedProto, etag string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://backend.internal:8080"+path, strings.NewReader(body))
	if tlsRequest {
		r.TLS = &tls.ConnectionState{}
	}
	r.Header.Set("Content-Type", "application/json")
	if origins != nil {
		r.Header["Origin"] = origins
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if etag != "" {
		r.Header.Set("If-Match", etag)
	}
	r.Header.Set("X-Forwarded-Proto", forwardedProto)
	r.Header.Set("X-Forwarded-Host", "attacker.test")
	r.Header.Set("Forwarded", "for=192.0.2.1;host=attacker.test;proto="+forwardedProto)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func adminOriginLogin(t *testing.T, router http.Handler, tlsRequest, secure bool, forwardedProto string) *http.Cookie {
	t.Helper()
	w := adminOriginRequest(router, "POST", "/admin/api/login", `{"token":"token"}`, nil, nil, tlsRequest, forwardedProto, "")
	cookies := w.Result().Cookies()
	if w.Code != http.StatusNoContent || len(cookies) != 1 {
		t.Fatalf("login status=%d cookies=%d", w.Code, len(cookies))
	}
	cookie := cookies[0]
	if cookie.Name != "session" || cookie.Path != "/admin" || !cookie.HttpOnly ||
		cookie.SameSite != http.SameSiteStrictMode || cookie.Secure != secure || cookie.MaxAge <= 0 {
		t.Fatal("login cookie violated startup TLS/session boundary")
	}
	return cookie
}

func TestAdminSecretsExternalOriginLoginCRUD(t *testing.T) {
	for _, tc := range []struct {
		name, configured, origin, forwardedProto string
		tlsRequest, secure                       bool
	}{
		{"default HTTP ignores forged HTTPS", "", "http://backend.internal:8080", "https", false, false},
		{"default TLS ignores forged HTTP", "", "https://backend.internal:8080", "http", true, true},
		{"HTTPS proxy rewrites Host", "https://admin.example.com", "https://admin.example.com", "http", false, true},
		{"HTTPS proxy ignores forged HTTPS host", "https://admin.example.com:8443", "https://admin.example.com:8443", "https", false, true},
		{"HTTP external ignores forged HTTPS", "http://admin.example.com", "http://admin.example.com", "https", false, false},
		{"HTTP external still secures TLS cookie", "http://admin.example.com", "http://admin.example.com", "http", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, service, _, _ := adminOriginFixture(t, tc.configured)
			cookie := adminOriginLogin(t, router, tc.tlsRequest, tc.secure, tc.forwardedProto)
			request := func(method, path, body string, origins []string, session *http.Cookie, etag string) *httptest.ResponseRecorder {
				return adminOriginRequest(router, method, path, body, origins, session, tc.tlsRequest, tc.forwardedProto, etag)
			}
			for _, op := range adminSecretsCRUD {
				w := request(op.method, op.path, op.body, []string{tc.origin}, nil, "")
				if w.Code != 401 {
					t.Fatalf("unauthenticated %s status=%d", op.method, w.Code)
				}
			}
			create := request("POST", "/admin/api/secrets", `{"name":"api-key","value":"TEST_ONLY_PROXY_VALUE"}`, []string{tc.origin}, cookie, "")
			if create.Code != 201 || create.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("create through rewritten backend Host status=%d", create.Code)
			}
			etag := create.Header().Get("ETag")
			badOrigins := [][]string{
				nil, {""}, {"null"}, {"https://attacker.test"}, {"http://attacker.test"},
				{tc.origin, tc.origin}, {tc.origin, "https://attacker.test"},
				{tc.origin + ", " + tc.origin}, {tc.origin + " https://attacker.test"},
				{tc.origin + "/"}, {tc.origin + "?"}, {tc.origin + "#"}, {" " + tc.origin},
			}
			for _, candidate := range []string{"http://backend.internal:8080", "https://backend.internal:8080", "https://saved-but-inactive.test"} {
				if candidate != tc.origin {
					badOrigins = append(badOrigins, []string{candidate})
				}
			}
			for _, origins := range badOrigins {
				for _, method := range []string{"POST", "PATCH", "DELETE"} {
					path, body := "/admin/api/secrets/api-key", `{"description":"denied"}`
					if method == "POST" {
						path, body = "/admin/api/secrets", `{"name":"denied-key","value":"TEST_ONLY_DENIED_VALUE"}`
					}
					w := request(method, path, body, origins, cookie, etag)
					if w.Code != 403 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), `"error_type":"forbidden"`) {
						t.Fatalf("%s accepted Origin %q: status=%d", method, origins, w.Code)
					}
				}
			}
			assertAdminSecretsState(t, service, 1, 1)
			for _, path := range []string{"/admin/api/secrets", "/admin/api/secrets/api-key"} {
				w := request("GET", path, "", nil, cookie, "")
				if w.Code != 200 || strings.Contains(w.Body.String(), "TEST_ONLY_PROXY_VALUE") {
					t.Fatalf("read status=%d or secret value leaked", w.Code)
				}
			}
			w := request("PATCH", "/admin/api/secrets/api-key", `{"description":"updated","value":"TEST_ONLY_ROTATED_VALUE"}`, []string{tc.origin}, cookie, etag)
			if w.Code != 200 || w.Header().Get("ETag") == etag {
				t.Fatalf("patch status=%d", w.Code)
			}
			assertAdminSecretsState(t, service, 1, 2)
			w = request("DELETE", "/admin/api/secrets/api-key", "", []string{tc.origin}, cookie, w.Header().Get("ETag"))
			if w.Code != 204 {
				t.Fatalf("delete status=%d", w.Code)
			}
			assertAdminSecretsState(t, service, 0, 0)
		})
	}
}

func TestAdminSecretsHTTPSProxyCookieRoundTrip(t *testing.T) {
	// Allocate the external origin before assembling routes so it is startup config.
	proxy := httptest.NewUnstartedServer(nil)
	t.Cleanup(proxy.Close)
	origin := "https://admin.example.test"
	router, service, _, _ := adminOriginFixture(t, origin)
	observed := make(chan *http.Request, 16)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- r.Clone(r.Context())
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(backend.Close)
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	reverse := httputil.NewSingleHostReverseProxy(target)
	direct := reverse.Director
	reverse.Director = func(r *http.Request) {
		direct(r)
		r.Host = target.Host
		// These client/proxy claims cannot override the configured HTTPS origin.
		r.Header.Set("X-Forwarded-Proto", "http")
		r.Header.Set("X-Forwarded-Host", "attacker.test")
		r.Header.Set("Forwarded", "host=attacker.test;proto=http")
	}
	proxy.Config.Handler = reverse
	proxy.StartTLS()
	client := proxy.Client()
	transport := client.Transport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig.ServerName, _, err = net.SplitHostPort(proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// Loopback is a secure-cookie exception in browsers and Go 1.26; use a real-domain Origin.
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, proxy.Listener.Addr().String())
	}
	client.Transport = transport
	t.Cleanup(transport.CloseIdleConnections)
	client.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body, etag string) (*http.Response, string) {
		t.Helper()
		r, err := http.NewRequest(method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		if etag != "" {
			r.Header.Set("If-Match", etag)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		seen := <-observed
		if seen.TLS != nil || seen.Host != target.Host || seen.Host == proxy.Listener.Addr().String() {
			t.Fatal("test did not traverse HTTPS termination and backend Host rewriting")
		}
		return resp, string(data)
	}
	resp, _ := request("POST", "/admin/api/login", `{"token":"token"}`, "")
	cookies := resp.Cookies()
	if resp.StatusCode != 204 || len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatal("TLS-terminated login did not return a protected session cookie")
	}
	secureAdmin, err := url.Parse(origin + "/admin/api/secrets")
	if err != nil || len(client.Jar.Cookies(secureAdmin)) != 1 {
		t.Fatal("HTTPS session cookie was not stored for the external host")
	}
	insecureAdmin := *secureAdmin
	insecureAdmin.Scheme = "http"
	if len(client.Jar.Cookies(&insecureAdmin)) != 0 {
		t.Fatal("Secure session cookie became available on HTTP for the same external host")
	}
	etag := ""
	for _, op := range adminSecretsCRUD {
		resp, data := request(op.method, op.path, op.body, etag)
		if resp.StatusCode != op.status || resp.Header.Get("Cache-Control") != "no-store" || strings.Contains(data, "TEST_ONLY_GATE_VALUE") {
			t.Fatalf("proxy/browser-cookie %s status=%d", op.method, resp.StatusCode)
		}
		if next := resp.Header.Get("ETag"); next != "" {
			etag = next
		}
	}
	assertAdminSecretsState(t, service, 0, 0)
}

func TestAdminSecretsRetiredConfigAndSnapshotsKeepStartupBoundary(t *testing.T) {
	for _, startup := range []string{"", "http://admin.example.com", "https://admin.example.com"} {
		t.Run("startup_"+startup, func(t *testing.T) {
			router, service, store, path := adminOriginFixture(t, startup)
			secure := strings.HasPrefix(startup, "https://")
			origin := startup
			if origin == "" {
				origin = "http://backend.internal:8080"
			}
			cookie := adminOriginLogin(t, router, false, secure, "https")
			nextOrigin := "https://new-admin.example.com"
			if secure {
				nextOrigin = "http://new-admin.example.com"
			}
			// The retired config endpoint cannot write even a valid origin change.
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			body := `{"auth":{"admin_origin":"` + nextOrigin + `"}}`
			w := adminOriginRequest(router, "PUT", "/admin/api/config", body, nil, cookie, false, "https", "")
			if w.Code != http.StatusGone {
				t.Fatalf("retired origin save status=%d", w.Code)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) {
				t.Fatal("retired route changed the legacy file")
			}
			// Publishing another snapshot still must not hot-switch Secrets or login.
			store.Update(func(next *config.Config) { next.Auth.AdminOrigin = nextOrigin })
			cookie = adminOriginLogin(t, router, false, secure, "https")
			w = adminOriginRequest(router, "POST", "/admin/api/secrets", `{"name":"denied-key","value":"TEST_ONLY_RELOAD_VALUE"}`, []string{nextOrigin}, cookie, false, "https", "")
			if w.Code != 403 {
				t.Fatal("snapshot change hot-switched Origin boundary")
			}
			w = adminOriginRequest(router, "POST", "/admin/api/secrets", `{"name":"api-key","value":"TEST_ONLY_STARTUP_VALUE"}`, []string{origin}, cookie, false, "https", "")
			if w.Code != 201 {
				t.Fatalf("startup origin no longer accepted: status=%d", w.Code)
			}
			assertAdminSecretsState(t, service, 1, 1)
			// A fresh handler/route registration models restart and adopts the new origin.
			h := NewAdminHandler(store, nil, nil)
			h.SetSecrets(service)
			restarted, _, _ := auditedAdmin(t, h, "token")
			newCookie := adminOriginLogin(t, restarted, false, !secure, "http")
			w = adminOriginRequest(restarted, "DELETE", "/admin/api/secrets/api-key", "", []string{nextOrigin}, newCookie, false, "http", "")
			if w.Code != 204 {
				t.Fatalf("restart did not adopt saved origin: status=%d", w.Code)
			}
			assertAdminSecretsState(t, service, 0, 0)
		})
	}
}

func TestSecretsOriginUsesTLSNotForwardedHeaders(t *testing.T) {
	for _, tc := range []struct {
		origin string
		tls    bool
		want   bool
	}{{"http://box.test", false, true}, {"https://box.test", true, true}, {"https://box.test", false, false}, {"http://box.test", true, false}} {
		r := httptest.NewRequest("POST", "http://box.test/admin/api/secrets", nil)
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("X-Forwarded-Proto", "https")
		if tc.tls {
			r.TLS = &tls.ConnectionState{}
		}
		if got := trustedSecretOrigin(r, ""); got != tc.want {
			t.Fatal("TLS origin classification incorrect")
		}
	}
	r := httptest.NewRequest("POST", "http://box.test/admin/api/secrets", nil)
	r.Header["Origin"] = []string{"http://box.test", "http://box.test"}
	if trustedSecretOrigin(r, "") {
		t.Fatal("repeated Origin accepted")
	}
	sm := NewSessionManager("token", 0)
	r = httptest.NewRequest("POST", "https://box.test/admin/api/login", strings.NewReader(`{"token":"token"}`))
	w := httptest.NewRecorder()
	sm.HandleLogin("token")(w, r)
	if w.Code != 204 || len(w.Result().Cookies()) != 1 || !w.Result().Cookies()[0].Secure {
		t.Fatal("HTTPS session not Secure")
	}
}
