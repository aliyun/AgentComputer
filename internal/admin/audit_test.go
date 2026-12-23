package admin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"

	"github.com/go-chi/chi/v5"
)

func auditedAdmin(t *testing.T, h *AdminHandler, token string) (http.Handler, *bytes.Buffer, *http.Cookie) {
	t.Helper()
	sm := NewSessionManager(token, time.Hour)
	session, err := sm.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	router := chi.NewRouter()
	RegisterRoutes(router, sm, token, h, fstest.MapFS{
		"index.html":    {Data: []byte("<html>console</html>")},
		"assets/app.js": {Data: []byte("console.log('app')")},
	}, audit.New(&output))
	return router, &output, &http.Cookie{Name: "session", Value: session}
}

func adminAuditRequest(router http.Handler, method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if cookie != nil {
		req.AddCookie(cookie)
	}
	req.Header.Set("Origin", "http://"+req.Host)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.RemoteAddr = "192.0.2.23:12345"
	req.Header.Set("X-Forwarded-For", "198.51.100.4")
	req.Header.Set("X-Real-IP", "198.51.100.5")
	req.Header.Set("X-Request-ID", "client-supplied-secret-id")
	req.Header.Set("Authorization", "Bearer header-secret-never-log")
	req.Header.Set("X-Secret", "extra-header-secret-never-log")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	return response
}

func readAdminEvents(t *testing.T, output *bytes.Buffer) []audit.Event {
	t.Helper()
	var events []audit.Event
	decoder := json.NewDecoder(bytes.NewReader(output.Bytes()))
	for {
		var event audit.Event
		if err := decoder.Decode(&event); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("invalid audit JSON: %v", err)
		}
		if event.InputPreview != "" || strings.Contains(output.String(), `"input_preview"`) {
			t.Fatalf("admin input must never be previewed: %+v", event)
		}
		events = append(events, event)
	}
	return events
}

func oneAdminEvent(t *testing.T, output *bytes.Buffer, response *httptest.ResponseRecorder, action, outcome string) audit.Event {
	t.Helper()
	events := readAdminEvents(t, output)
	if len(events) != 1 {
		t.Fatalf("expected exactly one event, got %d: %s", len(events), output)
	}
	event := events[0]
	if event.Source != "admin" || event.Action != action || event.Outcome != outcome {
		t.Fatalf("unexpected event: %+v", event)
	}
	if event.EventID == "" || event.RequestID == "" || event.RequestID != response.Header().Get("X-Request-ID") || event.RequestID == "client-supplied-secret-id" {
		t.Fatalf("missing or untrusted event/request ID: %+v", event)
	}
	if event.PeerIP != "192.0.2.23" || event.ClientIP != event.PeerIP {
		t.Fatalf("forwarded headers changed peer attribution: %+v", event)
	}
	if event.InputBytes != nil || event.InputSHA256 != "" {
		t.Fatalf("admin input must never be hashed: %+v", event)
	}
	assertAdminSecretsAbsent(t, output.String(), "header-secret-never-log", "extra-header-secret-never-log", "client-supplied-secret-id")
	return event
}

func assertAdminSecretsAbsent(t *testing.T, output string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		sum := sha256.Sum256([]byte(secret))
		if strings.Contains(output, secret) || strings.Contains(output, hex.EncodeToString(sum[:])) {
			t.Fatal("audit contains a sensitive value or its digest")
		}
	}
}

func TestAdminAuditLogin(t *testing.T) {
	const token = "login-token-never-log"
	tests := []struct {
		name, body, outcome, auth, errorType string
		status                               int
	}{
		{"success", `{"token":"` + token + `"}`, audit.Success, "passed", "", 204},
		{"wrong-token", `{"token":"wrong-token-never-log"}`, audit.Denied, "failed", "unauthenticated", 401},
		{"missing-token", `{}`, audit.Denied, "failed", "unauthenticated", 401},
		{"malformed", `{"token":"malformed-token-never-log"`, audit.Failure, "not_checked", "invalid_argument", 400},
		{"wrong-type", `{"token":123}`, audit.Failure, "not_checked", "invalid_argument", 400},
		{"empty", "", audit.Failure, "not_checked", "invalid_argument", 400},
		{"oversized", `{"token":"` + strings.Repeat("x", 1<<14) + `"}`, audit.Failure, "not_checked", "invalid_argument", 400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router, output, cookie := auditedAdmin(t, newHandler(t), token)
			response := adminAuditRequest(router, http.MethodPost, "/admin/api/login?token=query-secret-never-log", tt.body, cookie)
			if response.Code != tt.status {
				t.Fatalf("status=%d want %d", response.Code, tt.status)
			}
			event := oneAdminEvent(t, output, response, "admin.login", tt.outcome)
			if event.AuthMethod != "bearer" || event.AuthResult != tt.auth || event.ErrorType != tt.errorType || event.HTTPStatus != tt.status || event.HTTPRoute != "/admin/api/login" {
				t.Fatalf("unexpected login event: %+v", event)
			}
			assertAdminSecretsAbsent(t, output.String(), token, "wrong-token-never-log", "malformed-token-never-log", "query-secret-never-log", cookie.Value, tt.body)
			for _, issued := range response.Result().Cookies() {
				assertAdminSecretsAbsent(t, output.String(), issued.Value)
			}
		})
	}
}

func TestAdminAuditLogout(t *testing.T) {
	for _, credential := range []string{"valid", "missing", "invalid"} {
		t.Run(credential, func(t *testing.T) {
			router, output, cookie := auditedAdmin(t, newHandler(t), "logout-token-never-log")
			outcome, auth := audit.Success, "passed"
			if credential != "valid" {
				outcome, auth = audit.Denied, "failed"
				cookie = nil
				if credential == "invalid" {
					cookie = &http.Cookie{Name: "session", Value: "invalid-session-never-log"}
				}
			}
			response := adminAuditRequest(router, http.MethodPost, "/admin/api/logout", "", cookie)
			if response.Code != 204 {
				t.Fatalf("logout behavior changed: %d", response.Code)
			}
			event := oneAdminEvent(t, output, response, "admin.logout", outcome)
			if event.AuthMethod != "admin_session" || event.AuthResult != auth || event.HTTPStatus != 204 {
				t.Fatalf("incorrect logout authentication: %+v", event)
			}
			cookies := response.Result().Cookies()
			if len(cookies) != 1 || cookies[0].Name != "session" || cookies[0].MaxAge != -1 {
				t.Fatal("logout did not clear session cookie")
			}
			if cookie != nil {
				assertAdminSecretsAbsent(t, output.String(), cookie.Value)
			}
		})
	}
}

func TestAdminAuditReadsAndRefusals(t *testing.T) {
	reads := []struct{ path, action string }{
		{"overview", "admin.overview.read"}, {"tools", "admin.tools.list"},
		{"mcp", "admin.mcp.list"}, {"logs?type=audit", "admin.logs.read"},
		{"containers", "admin.containers.list"},
	}
	for _, route := range reads {
		t.Run(route.path, func(t *testing.T) {
			router, output, cookie := auditedAdmin(t, newHandler(t), "read-token-never-log")
			for _, badCookie := range []*http.Cookie{nil, {Name: "session", Value: "bad-session-never-log"}} {
				output.Reset()
				response := adminAuditRequest(router, http.MethodGet, "/admin/api/"+route.path, "", badCookie)
				if response.Code != 401 {
					t.Fatalf("ungated read: %d", response.Code)
				}
				event := oneAdminEvent(t, output, response, route.action, audit.Denied)
				if event.AuthMethod != "admin_session" || event.AuthResult != "failed" || event.ErrorType != "unauthenticated" {
					t.Fatalf("missing authentication refusal: %+v", event)
				}
				assertAdminSecretsAbsent(t, output.String(), "bad-session-never-log")
			}
			output.Reset()
			for i := 0; i < 3; i++ {
				response := adminAuditRequest(router, http.MethodGet, "/admin/api/"+route.path, "", cookie)
				if response.Code != 200 || output.Len() != 0 {
					t.Fatalf("successful read generated audit noise: status=%d audit=%s", response.Code, output)
				}
			}
		})
	}
}

func TestAdminAuditMutations(t *testing.T) {
	tests := []struct {
		method, path, body, action, outcome, resourceKey, resource string
		status                                                     int
	}{
		{http.MethodPost, "/admin/api/tools/known/toggle", `{"disabled":true}`, "admin.tool.toggle", audit.Failure, "", "", 410},
		{http.MethodDelete, "/admin/api/containers/container-123", "", "admin.container.stop", audit.Success, "container_id", "container-123", 204},
		{http.MethodPost, "/admin/api/mcp/known/enable", "", "admin.mcp.enable", audit.Failure, "", "", 410},
		{http.MethodPost, "/admin/api/mcp/known/disable", "", "admin.mcp.disable", audit.Failure, "", "", 410},
		{http.MethodPost, "/admin/api/mcp/known/reconnect", "", "admin.mcp.reconnect", audit.Failure, "", "", 410},
		{http.MethodPost, "/admin/api/restart", `{}`, "admin.server.restart", audit.Failure, "", "", 409},
		{http.MethodGet, "/admin/api/config", "", "admin.config.read", audit.Failure, "", "", 410},
		{http.MethodPut, "/admin/api/config", `{"mode":"docker"}`, "admin.config.update", audit.Failure, "", "", 410},
	}
	for _, tt := range tests {
		t.Run(tt.action+tt.resource, func(t *testing.T) {
			h := newHandler(t)
			runner := &mockRunner{}
			h.runner = runner
			effects := 0
			baseline := h.cfg.Current()
			h.tools = func() []ToolInfo { effects++; return []ToolInfo{{Name: "known"}} }
			h.SetMCPServers(func() []MCPServerInfo { effects++; return []MCPServerInfo{{Name: "known"}} })
			router, output, cookie := auditedAdmin(t, h, "mutation-token-never-log")

			response := adminAuditRequest(router, tt.method, tt.path, tt.body, nil)
			denied := oneAdminEvent(t, output, response, tt.action, audit.Denied)
			if response.Code != 401 || denied.AuthResult != "failed" || effects != 0 || len(runner.stopped) != 0 {
				t.Fatal("unauthenticated mutation reached the business handler")
			}
			output.Reset()
			response = adminAuditRequest(router, tt.method, tt.path, tt.body, cookie)
			if response.Code != tt.status {
				t.Fatalf("status=%d body=%s", response.Code, response.Body)
			}
			event := oneAdminEvent(t, output, response, tt.action, tt.outcome)
			if event.AuthResult != "passed" || event.AuthMethod != "admin_session" || event.HTTPMethod != tt.method || event.HTTPStatus != tt.status {
				t.Fatalf("incorrect mutation metadata: %+v", event)
			}
			if tt.resourceKey != "" && event.Resource[tt.resourceKey] != tt.resource {
				t.Fatalf("missing resource: %+v", event)
			}
			if tt.status == http.StatusGone && (effects != 0 || len(runner.stopped) != 0 || h.cfg.Current() != baseline || event.ErrorType != "settings_route_retired" || len(event.Details)+len(event.Resource) != 0) {
				t.Fatalf("retired route retained a side effect or input metadata: %+v", event)
			}
			assertAdminSecretsAbsent(t, output.String(), cookie.Value)
		})
	}
}

func TestAdminAuditRetiredConfigDoesNotRecordInput(t *testing.T) {
	h := newHandler(t)
	router, output, cookie := auditedAdmin(t, h, "config-login-token")
	response := adminAuditRequest(router, http.MethodPut, "/admin/api/config", `{"mode":"local","auth":{"token":"ignored-token-secret"},"unknown-secret-key":42}`, cookie)
	event := oneAdminEvent(t, output, response, "admin.config.update", audit.Failure)
	if response.Code != http.StatusGone || event.ErrorType != "settings_route_retired" {
		t.Fatalf("configuration endpoint still accepts input: response=%d event=%+v", response.Code, event)
	}
	assertAdminSecretsAbsent(t, output.String(), "ignored-token-secret", "unknown-secret-key")
}

func TestAdminAuditFailures(t *testing.T) {
	tests := []struct {
		name, method, path, body, action, errorType string
		status                                      int
		setup                                       func(*AdminHandler)
	}{
		{"config-retired", http.MethodPut, "/admin/api/config", `{"mode":"invalid-secret-value"}`, "admin.config.update", "settings_route_retired", 410, nil},
		{"toggle-retired", http.MethodPost, "/admin/api/tools/known/toggle", `{"disabled":"private-invalid-value"}`, "admin.tool.toggle", "settings_route_retired", 410, nil},
		{"stop", http.MethodDelete, "/admin/api/containers/known", "", "admin.container.stop", "http_error", 500, func(h *AdminHandler) { h.runner = &mockRunner{stopErr: errors.New("private-stop-error-never-log")} }},
		{"reconnect-retired", http.MethodPost, "/admin/api/mcp/known/reconnect", "", "admin.mcp.reconnect", "settings_route_retired", 410, nil},
		{"list", http.MethodGet, "/admin/api/containers", "", "admin.containers.list", "http_error", 500, func(h *AdminHandler) { h.runner = &mockRunner{listErr: errors.New("private-list-error-never-log")} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHandler(t)
			h.tools = func() []ToolInfo { return []ToolInfo{{Name: "known"}} }
			h.SetMCPServers(func() []MCPServerInfo { return []MCPServerInfo{{Name: "known"}} })
			if tt.setup != nil {
				tt.setup(h)
			}
			router, output, cookie := auditedAdmin(t, h, "failure-token")
			response := adminAuditRequest(router, tt.method, tt.path, tt.body, cookie)
			event := oneAdminEvent(t, output, response, tt.action, audit.Failure)
			if response.Code != tt.status || event.HTTPStatus != tt.status || event.ErrorType != tt.errorType || event.AuthResult != "passed" {
				t.Fatalf("incorrect failure: %+v response=%d", event, response.Code)
			}
			if _, ok := event.Details["changed_fields"]; ok {
				t.Fatal("failed save claimed changed config fields")
			}
			assertAdminSecretsAbsent(t, output.String(), "private-save-error-never-log", "private-stop-error-never-log", "private-list-error-never-log", "private-invalid-value", "invalid-secret-value")
		})
	}
}

func TestAdminAuditUnknownRoutesAndPublicSPA(t *testing.T) {
	h := newHandler(t)
	h.SetMCPServers(func() []MCPServerInfo { t.Error("unknown action accessed state provider"); return nil })
	router, output, cookie := auditedAdmin(t, h, "unknown-route-token")
	for _, tt := range []struct{ method, path, route, errorType string }{
		{http.MethodGet, "/admin/api/private-unknown-path", "/admin/api/*", "not_found"},
		{http.MethodGet, "/admin/api/%63onfig", "/admin/api/*", "not_found"},
		{http.MethodGet, "/admin/api", "/admin/api/*", "not_found"},
		{http.MethodPost, "/admin/api/config", "/admin/api/config", "method_not_allowed"},
		{http.MethodGet, "/admin/api/login", "/admin/api/login", "method_not_allowed"},
		{http.MethodGet, "/admin/api/tools/known/toggle", "/admin/api/tools/{name}/toggle", "method_not_allowed"},
		{http.MethodPost, "/admin/api/mcp/known/private-unknown-action", "/admin/api/mcp/{name}/{action}", "invalid_argument"},
	} {
		t.Run(tt.method+tt.path, func(t *testing.T) {
			output.Reset()
			response := adminAuditRequest(router, tt.method, tt.path+"?private-query-never-log=true", "", cookie)
			event := oneAdminEvent(t, output, response, "http.request_rejected", audit.Failure)
			if event.HTTPRoute != tt.route || event.ErrorType != tt.errorType {
				t.Fatalf("unrecognized request mapped unsafely: %+v", event)
			}
			if tt.errorType == "invalid_argument" {
				if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "unknown action") {
					t.Fatalf("unknown action did not return 400: %d %s", response.Code, response.Body)
				}
			} else if response.Code != 200 || !strings.Contains(response.Body.String(), "console") {
				t.Fatalf("public SPA fallback behavior changed: %d %s", response.Code, response.Body)
			}
			assertAdminSecretsAbsent(t, output.String(), "%63onfig", "private-unknown-path", "private-unknown-action", "private-query-never-log")
		})
	}
	for _, path := range []string{"/admin", "/admin/", "/admin/settings", "/admin/assets/app.js", "/admin/apiculture"} {
		output.Reset()
		response := adminAuditRequest(router, http.MethodGet, path, "", nil)
		if response.Code >= 400 || output.Len() != 0 {
			t.Fatalf("public request audited or rejected: %s %d %s", path, response.Code, output)
		}
	}
}

func TestAdminAuditPanicAndWriteFailure(t *testing.T) {
	t.Run("panic", func(t *testing.T) {
		h := newHandler(t)
		h.SetMCPServers(func() []MCPServerInfo { panic("private-panic-never-log") })
		router, output, cookie := auditedAdmin(t, h, "panic-token")
		response := adminAuditRequest(router, http.MethodGet, "/admin/api/mcp", "", cookie)
		event := oneAdminEvent(t, output, response, "admin.mcp.list", audit.Failure)
		if response.Code != 500 || event.ErrorType != "panic" {
			t.Fatalf("panic was not recovered outside auditing: %+v response=%d", event, response.Code)
		}
		assertAdminSecretsAbsent(t, output.String(), "private-panic-never-log")
	})
	t.Run("query-write-failure", func(t *testing.T) {
		router, output, cookie := auditedAdmin(t, newHandler(t), "write-error-token")
		req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
		req.AddCookie(cookie)
		response := &adminFailingWriter{header: make(http.Header)}
		router.ServeHTTP(response, req)
		events := readAdminEvents(t, output)
		if len(events) != 1 || events[0].Outcome != audit.Failure || events[0].ErrorType != "transfer_failed" || events[0].HTTPStatus != 200 {
			t.Fatalf("failed polling response was suppressed: %+v", events)
		}
		assertAdminSecretsAbsent(t, output.String(), "private-write-error-never-log", cookie.Value)
	})
}

type adminFailingWriter struct{ header http.Header }

func (w *adminFailingWriter) Header() http.Header { return w.header }
func (*adminFailingWriter) WriteHeader(int)       {}
func (*adminFailingWriter) Write([]byte) (int, error) {
	return 0, errors.New("private-write-error-never-log")
}

func TestAdminAuditConcurrentRequests(t *testing.T) {
	h := newHandler(t)
	const count = 24
	servers := make([]MCPServerInfo, count)
	for i := range servers {
		servers[i].Name = fmt.Sprintf("server-%d", i)
	}
	h.SetMCPServers(func() []MCPServerInfo { t.Error("retired reconnect accessed provider"); return servers })
	router, output, cookie := auditedAdmin(t, h, "parallel-token")
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			response := adminAuditRequest(router, http.MethodPost, fmt.Sprintf("/admin/api/mcp/server-%d/reconnect", i), "", cookie)
			if response.Code != http.StatusGone {
				t.Errorf("retired reconnect status=%d", response.Code)
			}
		}(i)
	}
	wg.Wait()
	events := readAdminEvents(t, output)
	if len(events) != count {
		t.Fatalf("expected %d events, got %d", count, len(events))
	}
	ids, requestIDs := map[string]bool{}, map[string]bool{}
	for _, event := range events {
		if ids[event.EventID] || requestIDs[event.RequestID] || event.Action != "admin.mcp.reconnect" || event.Outcome != audit.Failure || event.ErrorType != "settings_route_retired" || event.HTTPStatus != http.StatusGone || event.AuthResult != "passed" || len(event.Resource)+len(event.Details) != 0 {
			t.Fatalf("concurrent retired events mixed, duplicated or retained input: %+v", event)
		}
		ids[event.EventID], requestIDs[event.RequestID] = true, true
	}
}

func TestAdminAuditLogsMaximumLine(t *testing.T) {
	// A maximum-size JSONL event including its newline fits the existing scanner.
	line := `{"padding":"` + strings.Repeat("x", audit.MaxEventBytes-len(`{"padding":""}`)-1) + `"}`
	if !json.Valid([]byte(line)) || len(line)+1 != audit.MaxEventBytes {
		t.Fatal("invalid maximum-line fixture")
	}
	path := filepath.Join(t.TempDir(), "audit.log")
	contents := "legacy audit line\n" + line + "\n"
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.AuditLogFile = path
	h := NewAdminHandler(config.NewStore(cfg), nil, nil)
	router, output, cookie := auditedAdmin(t, h, "log-read-token")
	for _, suffix := range []string{"", "&offset=0", "&offset=18"} {
		response := adminAuditRequest(router, http.MethodGet, "/admin/api/logs?type=audit"+suffix, "", cookie)
		var payload struct {
			Lines  []string `json:"lines"`
			Offset int64    `json:"offset"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if response.Code != 200 || len(payload.Lines) == 0 || payload.Lines[len(payload.Lines)-1] != line || payload.Offset != int64(len(contents)) {
			t.Fatalf("max-sized audit line not returned intact: status=%d lines=%d offset=%d", response.Code, len(payload.Lines), payload.Offset)
		}
		if output.Len() != 0 {
			t.Fatalf("reading audit log generated more audit: %s", output)
		}
	}
}
