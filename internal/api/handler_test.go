package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/config"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/inflight"
)

func buildDeps(t *testing.T) (*executor.ShellExecutor, *executor.CodeExecutor, *executor.LanguageDetector) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	shell, err := executor.NewShellExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatalf("shell exec: %v", err)
	}
	code, err := executor.NewCodeExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatalf("code exec: %v", err)
	}
	det := executor.NewLanguageDetector(cfg)
	return shell, code, det
}

func TestWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusTeapot, map[string]string{"k": "v"})
	if rec.Code != http.StatusTeapot {
		t.Errorf("expected 418, got %d", rec.Code)
	}
	if rec.Header().Get("Content-Type") != "application/json" {
		t.Error("expected json content type")
	}
}

func TestHealthHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	makeHealthHandler("local")(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "ok") {
		t.Error("expected ok status")
	}
}

func TestRouter_HealthNoAuth(t *testing.T) {
	shell, code, det := buildDeps(t)
	r := NewRouter(shell, code, det, nil, "secret", "local", nil, nil)
	srv := httptest.NewServer(r)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
}

func TestRouter_AuthRequired(t *testing.T) {
	shell, code, det := buildDeps(t)
	r := NewRouter(shell, code, det, nil, "secret", "local", nil, nil)
	srv := httptest.NewServer(r)
	defer srv.Close()

	// no token -> 401
	resp, _ := http.Post(srv.URL+"/exec/shell", "application/json", strings.NewReader(`{"command":"echo hi"}`))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

// Where the in-flight middleware sits decides whether a safe freeze is ever
// possible: health polling must not count as work, and real work must be held
// back while the gate is frozen.
func TestRouter_InflightGateSpansAuthedRoutesOnly(t *testing.T) {
	shell, code, det := buildDeps(t)
	busy := inflight.New()
	srv := httptest.NewServer(NewRouter(shell, code, det, nil, "secret", "local", busy, nil))
	defer srv.Close()

	if !busy.Freeze(0) {
		t.Fatal("expected to freeze an idle gate")
	}

	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatalf("health must answer while the gate is frozen: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 from health, got %d", resp.StatusCode)
	}

	answered := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/languages", nil)
		req.Header.Set("Authorization", "Bearer secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			answered <- 0
			return
		}
		resp.Body.Close()
		answered <- resp.StatusCode
	}()

	select {
	case <-answered:
		t.Fatal("an authenticated request went through while the gate was frozen")
	case <-time.After(100 * time.Millisecond):
	}

	busy.Unfreeze()

	select {
	case status := <-answered:
		if status != http.StatusOK {
			t.Errorf("expected 200 once the gate reopened, got %d", status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request stayed blocked after Unfreeze")
	}
}

func TestShellHandler(t *testing.T) {
	shell, _, _ := buildDeps(t)
	h := makeShellHandler(shell)

	// bad body
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/exec/shell", strings.NewReader("{bad")))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 bad body, got %d", rec.Code)
	}

	// missing command
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/exec/shell", strings.NewReader(`{"command":""}`)))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 missing command, got %d", rec.Code)
	}

	// success
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/exec/shell", strings.NewReader(`{"command":"echo api-shell","timeout":5}`)))
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var er apitypes.ExecResponse
	json.Unmarshal(rec.Body.Bytes(), &er)
	if !strings.Contains(er.Stdout, "api-shell") {
		t.Errorf("unexpected stdout %q", er.Stdout)
	}
}

func TestExecutionTimeoutResponse(t *testing.T) {
	shell, code, _ := buildDeps(t)
	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
		body string
	}{
		{"shell", makeShellHandler(shell), `{"command":"printf started; sleep 5","timeout":1}`},
		{"code", makeCodeHandler(code), `{"language":"python","code":"import time; print('started', flush=True); time.sleep(5)","timeout":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "code" && !slices.Contains(code.SupportedLanguages(), "python") {
				t.Skip("python required")
			}
			rec := httptest.NewRecorder()
			tc.h(rec, httptest.NewRequest(http.MethodPost, "/exec/"+tc.name, strings.NewReader(tc.body)))
			var res apitypes.ExecResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK || res.ExitCode != 124 || !strings.Contains(res.Stdout, "started") || !strings.Contains(res.Stderr, "Execution timed out after 1s") {
				t.Fatalf("status=%d response=%+v", rec.Code, res)
			}
		})
	}
}

func TestCodeHandler(t *testing.T) {
	_, code, _ := buildDeps(t)
	h := makeCodeHandler(code)

	// bad body
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/exec/code", strings.NewReader("{bad")))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 bad body, got %d", rec.Code)
	}

	// missing language
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/exec/code", strings.NewReader(`{"code":"print(1)"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 missing language, got %d", rec.Code)
	}

	// missing code
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/exec/code", strings.NewReader(`{"language":"python"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 missing code, got %d", rec.Code)
	}

	// success
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/exec/code", strings.NewReader(`{"language":"python","code":"print('api-code')","timeout":10}`)))
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	// unsupported language -> executor returns result with non-zero exit (not an error)
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/exec/code", strings.NewReader(`{"language":"cobol","code":"x","timeout":5}`)))
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 for unsupported language, got %d body=%s", rec.Code, rec.Body.String())
	}
	var uer apitypes.ExecResponse
	json.Unmarshal(rec.Body.Bytes(), &uer)
	if uer.ExitCode == 0 || !strings.Contains(uer.Stderr, "unsupported language") {
		t.Errorf("expected non-zero exit and unsupported language stderr, got %+v", uer)
	}
}

func TestLanguagesHandler(t *testing.T) {
	_, _, det := buildDeps(t)
	rec := httptest.NewRecorder()
	makeLanguagesHandler(det, "local")(rec, httptest.NewRequest(http.MethodGet, "/languages", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
	var lr apitypes.LanguagesResponse
	json.Unmarshal(rec.Body.Bytes(), &lr)
	if lr.Mode != "local" {
		t.Errorf("expected mode local, got %q", lr.Mode)
	}
	for i := 1; i < len(lr.Languages); i++ {
		if lr.Languages[i-1] > lr.Languages[i] {
			t.Errorf("languages not sorted: %v", lr.Languages)
		}
	}
}
