package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/execution"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/inflight"

	"github.com/go-chi/chi/v5"
)

func TestV2StrictAuthenticatedRoutesAndV1Regression(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.RestrictedExecution.WritablePaths = []string{}
	d := execution.NewDispatcher(context.Background(), cfg, nil)
	defer d.Close()
	log := &bytes.Buffer{}
	recorder := audit.New(log)
	gate := inflight.New()
	shell, e := executor.NewShellExecutor(cfg, nil, nil)
	if e != nil {
		t.Fatal(e)
	}
	root := chi.NewRouter()
	root.Mount("/api/v1", NewRouter(shell, nil, executor.NewLanguageDetector(cfg), nil, "token", "local", gate, recorder))
	root.Mount("/api/v2", NewExecutionRouter(d, "token", gate, recorder))
	call := func(method, path, body, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		root.ServeHTTP(w, r)
		return w
	}
	unauth := call("GET", "/api/v2/exec/capabilities", "", "")
	if unauth.Code != 401 || unauth.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("v2 auth/no-store missing")
	}
	var errorBody execution.APIError
	if json.Unmarshal(unauth.Body.Bytes(), &errorBody) != nil || errorBody.Code != "unauthenticated" || errorBody.ExecutionStarted {
		t.Fatal("v2 auth envelope invalid")
	}
	cap := call("GET", "/api/v2/exec/capabilities", "", "Bearer token")
	if cap.Code != 200 || cap.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("v2 capability unavailable")
	}
	var capabilities execution.Capabilities
	if json.Unmarshal(cap.Body.Bytes(), &capabilities) != nil || capabilities.APIVersion != 2 || capabilities.SpecTypes[execution.Backend].Available {
		t.Fatal("unprobed support advertised")
	}
	next := cfg.Clone()
	// Must differ from the default so the policy revision actually advances.
	next.RestrictedExecution.Network = "unshare"
	next.ExecutionSpecs.MaxActiveExecutions = 1
	if err := d.UpdatePolicy(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	updated := call("GET", "/api/v2/exec/capabilities", "", "Bearer token")
	var nextCaps execution.Capabilities
	if err := json.Unmarshal(updated.Body.Bytes(), &nextCaps); updated.Code != 200 || err != nil {
		t.Fatalf("updated capabilities: %d %s", updated.Code, updated.Body)
	}
	view := nextCaps.SpecTypes[execution.Backend]
	if view.Defaults.Network.Mode != "unshare" || view.Limits["maxActiveExecutions"] != 1 || view.DefaultsRevision == capabilities.SpecTypes[execution.Backend].DefaultsRevision {
		t.Fatal("v2 route did not follow the dispatcher's updated policy")
	}
	valid := `{"apiVersion":2,"command":"secret-input","spec":{"type":"local-restricted"}}`
	disabled := call("POST", "/api/v2/exec/shell", valid, "Bearer token")
	if disabled.Code != 503 {
		t.Fatalf("disabled backend status: %d %s", disabled.Code, disabled.Body.String())
	}
	if json.Unmarshal(disabled.Body.Bytes(), &errorBody) != nil || errorBody.Code != "backend_disabled" {
		t.Fatal("disabled error envelope")
	}
	invalid := call("POST", "/api/v2/exec/shell", strings.Replace(valid, `"apiVersion":2`, `"apiVersion":2,"apiVersion":2`, 1), "Bearer token")
	if invalid.Code != 400 {
		t.Fatal("v2 duplicate accepted")
	}
	unknown := call("POST", "/api/v2/exec/code", `{"apiVersion":2,"command":"x","spec":{"type":"local-restricted"}}`, "Bearer token")
	if unknown.Code != 400 {
		t.Fatal("v2 content kind mixed")
	}
	legacy := call("POST", "/api/v1/exec/shell", `{"command":"printf legacy","timeout":2,"unknown":"retained-v1-behavior"}`, "Bearer token")
	if legacy.Code != 200 {
		t.Fatalf("v1 behavior changed: %d %s", legacy.Code, legacy.Body.String())
	}
	var legacyWire map[string]json.RawMessage
	if json.Unmarshal(legacy.Body.Bytes(), &legacyWire) != nil || len(legacyWire) != 3 || string(legacyWire["stdout"]) != `"legacy"` {
		t.Fatal("v1 result schema changed")
	}
	if strings.Contains(log.String(), "secret-input") {
		t.Fatal("v2 logged sensitive input")
	}
	if w := call(http.MethodGet, "/api/v2/exec/shell", "", "Bearer token"); w.Code != 405 {
		t.Fatal("method rejection missing")
	}
}
