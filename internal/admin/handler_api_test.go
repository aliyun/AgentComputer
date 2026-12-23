package admin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/docker/reclaim"
	"agentcomputer/internal/hoststats"

	"github.com/go-chi/chi/v5"
)

func newHandlerWithRunner(t *testing.T, runner docker.ContainerRunner) *AdminHandler {
	t.Helper()
	return NewAdminHandler(config.NewStore(config.DefaultConfig()), runner, nil)
}

func TestHandleOverview(t *testing.T) {
	// no runner
	h := newHandlerWithRunner(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	rec := httptest.NewRecorder()
	h.HandleOverview(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
	var body map[string]any
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body["status"] != "running" {
		t.Errorf("unexpected status %v", body["status"])
	}
	if _, ok := body["docker"]; ok {
		t.Error("did not expect docker info without runner")
	}
	if _, ok := body["host"]; ok {
		t.Error("did not expect host info without provider")
	}
	// The console builds its client-config snippet from these; config.AuthConfig
	// keeps the token out of GET /config, so this is the only place it appears.
	for _, key := range []string{"uptime", "mode", "transport", "version", "addr", "port", "token"} {
		if _, ok := body[key]; !ok {
			t.Errorf("expected %q in the overview payload", key)
		}
	}

	// with runner
	h = newHandlerWithRunner(t, &mockRunner{})
	rec = httptest.NewRecorder()
	h.HandleOverview(rec, httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil))
	json.Unmarshal(rec.Body.Bytes(), &body)
	if _, ok := body["docker"]; !ok {
		t.Error("expected docker info with runner")
	}
}

func TestHandleOverviewHostStats(t *testing.T) {
	cpu, used, total := 37.5, uint64(512), uint64(1024)
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		host hoststats.Snapshot
	}{
		{"available", hoststats.Snapshot{CPUPercent: &cpu, MemoryUsedBytes: &used, MemoryTotalBytes: &total, SampledAt: &at}},
		{"first sample", hoststats.Snapshot{MemoryUsedBytes: &used, MemoryTotalBytes: &total, SampledAt: &at, CPUUnavailableReason: hoststats.ReasonSampling}},
		{"CPU only", hoststats.Snapshot{CPUPercent: &cpu, SampledAt: &at, MemoryUnavailableReason: hoststats.ReasonMemorySampleUnavailable}},
		{"unavailable", hoststats.Snapshot{CPUUnavailableReason: hoststats.ReasonCPUSampleUnavailable, MemoryUnavailableReason: hoststats.ReasonMemorySampleUnavailable}},
		{"unsupported", hoststats.Snapshot{CPUUnavailableReason: hoststats.ReasonUnsupportedPlatform, MemoryUnavailableReason: hoststats.ReasonUnsupportedPlatform}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, engineFailure := range []bool{false, true} {
				runner := &mockRunner{}
				if engineFailure {
					runner.engineErr = fmt.Errorf("private engine diagnostic /private/host/resources: permission denied")
				}
				h := newHandlerWithRunner(t, runner)
				baselineRec := httptest.NewRecorder()
				h.HandleOverview(baselineRec, httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil))
				var baseline map[string]any
				if err := json.Unmarshal(baselineRec.Body.Bytes(), &baseline); err != nil {
					t.Fatal(err)
				}
				calls := 0
				h.SetHostStatsProvider(func() hoststats.Snapshot { calls++; return tc.host })
				rec := httptest.NewRecorder()
				h.HandleOverview(rec, httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil))
				if rec.Header().Get("Cache-Control") != "no-store" {
					t.Error("resource response can be cached")
				}
				if rec.Code != http.StatusOK || calls != 1 {
					t.Fatalf("host provider broke overview: status=%d calls=%d", rec.Code, calls)
				}
				var body map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{"status", "mode", "transport", "version", "addr", "port", "token"} {
					if body[key] != baseline[key] {
						t.Errorf("host changed existing field %q", key)
					}
				}
				if _, ok := body["uptime"].(string); !ok {
					t.Error("missing legacy uptime")
				}
				if _, ok := body["docker"]; ok == engineFailure {
					t.Error("host changed legacy Docker availability")
				}
				host, ok := body["host"].(map[string]any)
				if !ok {
					t.Fatalf("missing host object: %s", rec.Body.String())
				}
				expectedJSON, err := json.Marshal(tc.host)
				if err != nil {
					t.Fatal(err)
				}
				var expected map[string]any
				if err := json.Unmarshal(expectedJSON, &expected); err != nil {
					t.Fatal(err)
				}
				if len(host) != len(expected) {
					t.Errorf("unexpected host fields: %v", host)
				}
				for key, want := range expected {
					if got, exists := host[key]; !exists || got != want {
						t.Errorf("host %s = %v (present=%v), want %v", key, got, exists, want)
					}
				}
				for _, key := range []string{"cpu_percent", "memory_used_bytes", "memory_total_bytes", "sampled_at"} {
					if _, exists := host[key]; !exists {
						t.Errorf("nullable field %s was omitted", key)
					}
				}
				if tc.host.SampledAt != nil {
					if value, ok := host["sampled_at"].(string); !ok {
						t.Error("sampled_at is not an ISO string")
					} else if _, err := time.Parse(time.RFC3339Nano, value); err != nil {
						t.Errorf("invalid sampled_at: %v", err)
					}
				}
				for _, forbidden := range []string{"/private/", "permission denied", "diagnostic", "disk", "metrics"} {
					if strings.Contains(rec.Body.String(), forbidden) {
						t.Errorf("overview exposed %q: %s", forbidden, rec.Body.String())
					}
				}
			}
		})
	}
}

func TestHandleListContainers(t *testing.T) {
	// nil runner -> empty array
	h := newHandlerWithRunner(t, nil)
	rec := httptest.NewRecorder()
	h.HandleListContainers(rec, httptest.NewRequest(http.MethodGet, "/admin/api/containers", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("expected empty array, got code=%d body=%s", rec.Code, rec.Body.String())
	}

	sample := reclaim.Result{Status: "partial", BeforeBytes: 128 << 20, AfterBytes: 8 << 20, SwapAfterBytes: 32 << 20, DurationMS: 80}
	h = newHandlerWithRunner(t, &mockRunner{containers: []docker.ContainerInfo{{ID: "a", Status: "running", Active: 2, Reclaim: &sample}}})
	rec = httptest.NewRecorder()
	h.HandleListContainers(rec, httptest.NewRequest(http.MethodGet, "/admin/api/containers", nil))
	var containers []docker.ContainerInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &containers); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || len(containers) != 1 || containers[0].ID != "a" || containers[0].Status != "running" ||
		containers[0].Active != 2 || containers[0].Reclaim == nil || *containers[0].Reclaim != sample {
		t.Fatalf("lost container lifecycle or reclaim snapshot: %s", rec.Body.String())
	}

	// runner error
	h = newHandlerWithRunner(t, &mockRunner{listErr: errBoom})
	rec = httptest.NewRecorder()
	h.HandleListContainers(rec, httptest.NewRequest(http.MethodGet, "/admin/api/containers", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 on list error, got %d", rec.Code)
	}

	// runner returns nil list -> empty array
	h = newHandlerWithRunner(t, &mockRunner{containers: nil})
	rec = httptest.NewRecorder()
	h.HandleListContainers(rec, httptest.NewRequest(http.MethodGet, "/admin/api/containers", nil))
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("expected empty array for nil list, got %s", rec.Body.String())
	}
}

func stopReq(id string) *http.Request {
	req := httptest.NewRequest(http.MethodDelete, "/admin/api/containers/"+id, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", id)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func TestHandleStopContainer(t *testing.T) {
	// missing id
	h := newHandlerWithRunner(t, &mockRunner{})
	rec := httptest.NewRecorder()
	h.HandleStopContainer(rec, stopReq(""))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for missing id, got %d", rec.Code)
	}

	// nil runner
	h = newHandlerWithRunner(t, nil)
	rec = httptest.NewRecorder()
	h.HandleStopContainer(rec, stopReq("abc"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503 for nil runner, got %d", rec.Code)
	}

	// success
	m := &mockRunner{}
	h = newHandlerWithRunner(t, m)
	rec = httptest.NewRecorder()
	h.HandleStopContainer(rec, stopReq("abc"))
	if rec.Code != http.StatusNoContent {
		t.Errorf("expected 204 on success, got %d", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("expected an empty body on 204, got %q", rec.Body.String())
	}

	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"busy", docker.ErrContainerBusy, http.StatusConflict},
		{"wrapped busy", fmt.Errorf("stop container: %w", docker.ErrContainerBusy), http.StatusConflict},
		{"generic error", errBoom, http.StatusInternalServerError},
		{"busy message without sentinel", fmt.Errorf("%s", docker.ErrContainerBusy), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandlerWithRunner(t, &mockRunner{stopErr: tc.err})
			rec := httptest.NewRecorder()
			h.HandleStopContainer(rec, stopReq("abc"))
			if rec.Code != tc.status {
				t.Fatalf("expected %d for %v, got %d body=%s", tc.status, tc.err, rec.Code, rec.Body.String())
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["error"] == "" {
				t.Fatalf("missing JSON error: %s", rec.Body.String())
			}
		})
	}
}

func TestHandleGetLogs(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "svc.log")
	if err := os.WriteFile(logPath, []byte("line1\nline2\nline3\n"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.LogFile = logPath
	h := NewAdminHandler(config.NewStore(cfg), nil, nil)

	// service log
	rec := httptest.NewRecorder()
	h.HandleGetLogs(rec, httptest.NewRequest(http.MethodGet, "/admin/api/logs?type=service", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "line") {
		t.Errorf("expected log lines, got %s", rec.Body.String())
	}

	// with explicit offset
	rec = httptest.NewRecorder()
	h.HandleGetLogs(rec, httptest.NewRequest(http.MethodGet, "/admin/api/logs?type=service&offset=0", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 with offset, got %d", rec.Code)
	}

	// audit type not configured
	rec = httptest.NewRecorder()
	h.HandleGetLogs(rec, httptest.NewRequest(http.MethodGet, "/admin/api/logs?type=audit", nil))
	if !strings.Contains(rec.Body.String(), "No log file configured") {
		t.Errorf("expected no-config message, got %s", rec.Body.String())
	}

	// cannot open file
	cfg2 := config.DefaultConfig()
	cfg2.LogFile = filepath.Join(dir, "missing.log")
	h2 := NewAdminHandler(config.NewStore(cfg2), nil, nil)
	rec = httptest.NewRecorder()
	h2.HandleGetLogs(rec, httptest.NewRequest(http.MethodGet, "/admin/api/logs", nil))
	if !strings.Contains(rec.Body.String(), "Cannot open log file") {
		t.Errorf("expected cannot-open message, got %s", rec.Body.String())
	}
}

func TestHandleGetLogs_LargeFile(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "big.log")
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	// write >32KB across >500 lines to exercise seek-skip and maxLines truncation
	line := strings.Repeat("x", 80) + "\n"
	for i := 0; i < 700; i++ {
		f.WriteString(line)
	}
	f.Close()

	cfg := config.DefaultConfig()
	cfg.LogFile = logPath
	h := NewAdminHandler(config.NewStore(cfg), nil, nil)

	// default read (no offset) -> seekPos>0 skip branch + maxLines truncation
	rec := httptest.NewRecorder()
	h.HandleGetLogs(rec, httptest.NewRequest(http.MethodGet, "/admin/api/logs", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
	var body struct {
		Lines []string `json:"lines"`
	}
	json.Unmarshal(rec.Body.Bytes(), &body)
	if len(body.Lines) > 500 {
		t.Errorf("expected lines capped at 500, got %d", len(body.Lines))
	}

	// offset beyond file size -> clamp branch
	rec = httptest.NewRecorder()
	h.HandleGetLogs(rec, httptest.NewRequest(http.MethodGet, "/admin/api/logs?offset=99999999", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 with large offset, got %d", rec.Code)
	}
}

func TestAdminRoutes_AuthenticationMatrix(t *testing.T) {
	// Production route assembly and real handlers, with only the Docker boundary
	// substituted. Valid legacy mutation inputs prove authentication precedes 410.
	path := filepath.Join(t.TempDir(), "config.json")
	original := `{"mode":"local"}`
	if err := os.WriteFile(path, []byte(original), 0644); err != nil {
		t.Fatal(err)
	}
	runner := &mockRunner{}
	h := newHandlerWithRunner(t, runner)
	baseline := h.cfg.Current()
	var providerCalls atomic.Int32
	h.tools = func() []ToolInfo { providerCalls.Add(1); return []ToolInfo{{Name: "known"}} }
	h.SetMCPServers(func() []MCPServerInfo {
		providerCalls.Add(1)
		return []MCPServerInfo{{Name: "known"}}
	})
	sm := NewSessionManager("secret", time.Hour)
	router := chi.NewRouter()
	RegisterRoutes(router, sm, "secret", h, fstest.MapFS{"index.html": {Data: []byte("<html>console</html>")}}, nil)

	token, err := sm.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.URLEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	badPayload := append([]byte(nil), raw...)
	badPayload[8] ^= 1
	badSignature := append([]byte(nil), raw...)
	badSignature[24] ^= 1
	credentials := []struct{ name, cookie string }{
		{"missing", ""}, {"malformed", "not-a-session"},
		{"tampered-payload", base64.URLEncoding.EncodeToString(badPayload)},
		{"tampered-signature", base64.URLEncoding.EncodeToString(badSignature)},
		{"bearer-only", ""},
	}
	routes := []struct {
		method, path, body string
		status             int
	}{
		{http.MethodGet, "/api/overview", "", 200},
		{http.MethodGet, "/api/tools", "", 200},
		{http.MethodGet, "/api/mcp", "", 200},
		{http.MethodGet, "/api/logs", "", 200},
		{http.MethodGet, "/api/config", "", 410},
		{http.MethodGet, "/api/containers", "", 200},
		{http.MethodPut, "/api/config", `{"mode":"docker"}`, 410},
		{http.MethodPost, "/api/tools/known/toggle", `{"disabled":true}`, 410},
		{http.MethodPost, "/api/mcp/known/enable", "", 410},
		{http.MethodPost, "/api/mcp/known/disable", "", 410},
		{http.MethodPost, "/api/mcp/known/reconnect", "", 410},
		{http.MethodPost, "/api/mcp/known/unknown", "", 400},
		{http.MethodDelete, "/api/containers/known", "", 204},
		{http.MethodPost, "/api/restart", `{}`, 409},
	}
	for _, route := range routes {
		for _, credential := range credentials {
			t.Run(route.method+route.path+"/"+credential.name, func(t *testing.T) {
				req := httptest.NewRequest(route.method, "/admin"+route.path, strings.NewReader(route.body))
				if credential.cookie != "" {
					req.AddCookie(&http.Cookie{Name: "session", Value: credential.cookie})
				}
				if credential.name == "bearer-only" {
					req.Header.Set("Authorization", "Bearer secret")
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusUnauthorized || rec.Header().Get("Content-Type") != "application/json" {
					t.Fatalf("not gated: status=%d body=%s", rec.Code, rec.Body.String())
				}
				var body map[string]json.RawMessage
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body["error"]) == 0 {
					t.Fatalf("missing JSON error: %s", rec.Body.String())
				}
				if rec.Header().Get("Location") != "" || providerCalls.Load() != 0 || h.cfg.Current() != baseline || len(runner.stopped) != 0 {
					t.Fatal("unauthorized request redirected or executed a mutation")
				}
			})
		}
	}
	if t.Failed() {
		return
	}
	// Positive controls rule out accidentally testing nonexistent routes or
	// middleware that rejects every request, including valid sessions.
	for _, route := range routes {
		callsBefore, stopsBefore := providerCalls.Load(), len(runner.stopped)
		req := httptest.NewRequest(route.method, "/admin"+route.path, strings.NewReader(route.body))
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
		req.Header.Set("Origin", "http://"+req.Host)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != route.status {
			t.Fatalf("valid session on %s %s: %d %s", route.method, route.path, rec.Code, rec.Body.String())
		}
		if route.status == http.StatusGone && (providerCalls.Load() != callsBefore || len(runner.stopped) != stopsBefore || h.cfg.Current() != baseline) {
			t.Fatal("retired route accessed providers or changed runtime state")
		}
	}
	if len(runner.stopped) != 1 || h.cfg.Current() != baseline {
		t.Fatalf("only the container route may mutate state: stops=%v", runner.stopped)
	}
	saved, err := os.ReadFile(path)
	if err != nil || string(saved) != original {
		t.Fatalf("auth probes must never actually write the config: %v", err)
	}
	for _, endpoint := range []string{"/admin/", "/admin/settings"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, endpoint, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "console") {
			t.Fatalf("public shell was gated: %d", rec.Code)
		}
	}
}
