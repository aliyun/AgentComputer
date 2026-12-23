package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"
)

// optionsRunner records what the handler hands to the executor.
type optionsRunner struct {
	calls   int
	options execopts.Options
	err     error
}

func (r *optionsRunner) RunWithOptions(_ context.Context, _ string, _ time.Duration, options execopts.Options) (*executor.ExecResult, error) {
	r.calls++
	r.options = options
	if r.err != nil {
		return nil, r.err
	}
	return &executor.ExecResult{Stdout: "ok"}, nil
}

type optionsCodeRunner struct{ optionsRunner }

func (r *optionsCodeRunner) RunWithOptions(ctx context.Context, _, _ string, timeout time.Duration, options execopts.Options) (*executor.ExecResult, error) {
	return r.optionsRunner.RunWithOptions(ctx, "", timeout, options)
}

func TestExecHandlersDecodeOptions(t *testing.T) {
	cases := []struct {
		name, fields string
		want         execopts.Options
	}{
		{"omitted", ``, execopts.Options{}},
		{"null", `,"cwd":null,"env":null`, execopts.Options{}},
		{"empty env", `,"env":{}`, execopts.Options{}},
		{"literal values", `,"cwd":"/srv/app","env":{"A":"","B":"$HOME","C":"x=y\n\"q\""}`,
			execopts.Options{WorkingDir: "/srv/app", Env: map[string]string{"A": "", "B": "$HOME", "C": "x=y\n\"q\""}}},
		{"duplicate key keeps last", `,"env":{"A":null,"A":"x"}`, execopts.Options{Env: map[string]string{"A": "x"}}},
		{"duplicate top-level env keeps last", `,"env":[],"env":{"A":"x"}`, execopts.Options{Env: map[string]string{"A": "x"}}},
		{"duplicate cwd keeps last", `,"cwd":42,"cwd":"/srv/app"`, execopts.Options{WorkingDir: "/srv/app"}},
		{"case aliases for cwd and env", `,"Cwd":"/srv/app","ENV":{"A":"x"}`, execopts.Options{WorkingDir: "/srv/app", Env: map[string]string{"A": "x"}}},
		{"null secrets", `,"secrets":null`, execopts.Options{}},
		{"empty secrets", `,"secrets":{}`, execopts.Options{Secrets: map[string]string{}}},
		{"escaped canonical secrets", `,"\u0073ecrets":{"KEY":"api-key"}`, execopts.Options{Secrets: map[string]string{"KEY": "api-key"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shell, code := &optionsRunner{}, &optionsCodeRunner{}
			for _, h := range []struct {
				handler http.HandlerFunc
				body    string
				runner  *optionsRunner
			}{
				{makeShellHandler(shell), `{"command":"true"` + tc.fields + `}`, shell},
				{makeCodeHandler(code), `{"language":"python","code":"pass"` + tc.fields + `}`, &code.optionsRunner},
			} {
				rec := httptest.NewRecorder()
				h.handler(rec, httptest.NewRequest(http.MethodPost, "/exec", strings.NewReader(h.body)))
				if rec.Code != http.StatusOK || h.runner.calls != 1 {
					t.Fatalf("status %d, calls %d: %s", rec.Code, h.runner.calls, rec.Body.String())
				}
				if !reflect.DeepEqual(h.runner.options, tc.want) {
					t.Fatalf("options = %#v, want %#v", h.runner.options, tc.want)
				}
			}
		})
	}
}

func TestExecHandlersRejectOptionTypesWithoutRunning(t *testing.T) {
	cases := []struct{ name, fields, message string }{
		{"empty cwd", `,"cwd":""`, "invalid cwd: must not be empty"},
		{"numeric cwd", `,"cwd":42`, "invalid cwd: expected string"},
		{"object cwd", `,"cwd":{"p":"private-value"}`, "invalid cwd: expected string"},
		{"array env", `,"env":["A=private-value"]`, "invalid env: expected object"},
		{"string env", `,"env":"A=private-value"`, "invalid env: expected object"},
		{"null env value", `,"env":{"A":null}`, "invalid env value: expected string"},
		{"numeric env value", `,"env":{"A":1}`, "invalid env value: expected string"},
		{"bool env value", `,"env":{"A":true}`, "invalid env value: expected string"},
		{"object env value", `,"env":{"A":{"v":"private-value"}}`, "invalid env value: expected string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, code := range []bool{false, true} {
				var log bytes.Buffer
				runner := &optionsCodeRunner{}
				path, body := "/exec/shell", `{"command":"private-command"`+tc.fields+`}`
				handler := makeShellHandler(&runner.optionsRunner)
				if code {
					path, body = "/exec/code", `{"language":"python","code":"private-command"`+tc.fields+`}`
					handler = makeCodeHandler(runner)
				}
				rec := httptest.NewRecorder()
				auditedHandler(path, handler, &log).ServeHTTP(rec, auditTestRequest(http.MethodPost, path, strings.NewReader(body)))
				if rec.Code != http.StatusBadRequest || runner.calls != 0 {
					t.Fatalf("status %d, calls %d", rec.Code, runner.calls)
				}
				if got := strings.TrimSpace(rec.Body.String()); got != `{"error":"`+tc.message+`"}` {
					t.Fatalf("body = %s, want %q", got, tc.message)
				}
				e := oneAuditEvent(t, &log)
				if e.Outcome != audit.Failure || e.ErrorType != "invalid_argument" || strings.Contains(log.String(), "private-value") {
					t.Fatalf("unexpected audit: %s", log.String())
				}
			}
		})
	}
}

// Contract checks beyond JSON types live in the executor; the handler must turn
// them into 400 rather than the 500 used for execution failures.
func TestExecHandlersMapExecutorOptionErrorsTo400(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	shell, err := executor.NewShellExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, err := executor.NewCodeExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, path, body, message string
		handler                   http.HandlerFunc
	}{
		{"relative cwd", "/exec/shell", `{"command":"touch private-marker","cwd":"tmp"}`, "invalid cwd: must be an absolute path", makeShellHandler(shell)},
		{"cwd NUL", "/exec/shell", `{"command":"touch private-marker","cwd":"/tmp\u0000x"}`, "invalid cwd: must be valid UTF-8 without NUL", makeShellHandler(shell)},
		{"bad env name", "/exec/shell", `{"command":"touch private-marker","env":{"1A":"x"}}`, "invalid env name: must match [A-Za-z_][A-Za-z0-9_]*", makeShellHandler(shell)},
		{"PWD reserved", "/exec/shell", `{"command":"touch private-marker","env":{"PWD":"/x"}}`, "invalid env name: PWD is reserved; use cwd", makeShellHandler(shell)},
		{"TMPDIR reserved for code", "/exec/code", `{"language":"python","code":"open('private-marker','w')","env":{"TMPDIR":"private-value"}}`, "invalid env name: TMPDIR is reserved for code execution", makeCodeHandler(code)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			rec := httptest.NewRecorder()
			auditedHandler(tc.path, tc.handler, &log).ServeHTTP(rec, auditTestRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			var resp apitypes.ErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Error != tc.message {
				t.Fatalf("body = %s, want %q", rec.Body.String(), tc.message)
			}
			if e := oneAuditEvent(t, &log); e.ErrorType != "invalid_argument" || e.Outcome != audit.Failure {
				t.Fatalf("unexpected audit: %+v", e)
			}
		})
	}
}

func TestExecHandlersAuditOptionSizesOnly(t *testing.T) {
	var log bytes.Buffer
	runner := &optionsRunner{}
	body := `{"command":"true","cwd":"/private-cwd-path","env":{"PRIVATE_NAME":"private-env-value","B":""}}`
	auditedHandler("/exec/shell", makeShellHandler(runner), &log).ServeHTTP(httptest.NewRecorder(), auditTestRequest(http.MethodPost, "/exec/shell", strings.NewReader(body)))
	e := oneAuditEvent(t, &log)
	wantBytes := float64(len("PRIVATE_NAME=private-env-value") + 1 + len("B=") + 1)
	if e.Details["cwd_provided"] != true || e.Details["env_count"] != float64(2) || e.Details["env_bytes"] != wantBytes {
		t.Fatalf("details = %#v", e.Details)
	}
	for _, secret := range []string{"private-cwd-path", "PRIVATE_NAME", "private-env-value"} {
		if strings.Contains(log.String(), secret) {
			t.Fatalf("audit leaked %q: %s", secret, log.String())
		}
	}

	log.Reset()
	auditedHandler("/exec/shell", makeShellHandler(runner), &log).ServeHTTP(httptest.NewRecorder(), auditTestRequest(http.MethodPost, "/exec/shell", strings.NewReader(`{"command":"true"}`)))
	if e := oneAuditEvent(t, &log); e.Details["cwd_provided"] != false || e.Details["env_count"] != float64(0) || e.Details["env_bytes"] != float64(0) {
		t.Fatalf("details without options = %#v", e.Details)
	}
}

func TestExecHandlersPreserveNonSecretsErrorsAndRejectTrailingJSON(t *testing.T) {
	type errorCase struct {
		name, body, message string
		err                 error
		status, calls       int
	}
	for _, path := range []string{"/exec/shell", "/exec/code"} {
		sourceField := "command"
		if path == "/exec/code" {
			sourceField = "code"
		}
		for _, secretFields := range []string{"", `,"secrets":null`, `,"secrets":{}`} {
			validBody := `{"` + sourceField + `":"plain-source","language":"python"` + secretFields + `}`
			cases := []errorCase{
				{"missing source", `{"language":"python"` + secretFields + `}`, sourceField + " is required", nil, 400, 0},
				{"wrong source type", `{"` + sourceField + `":42,"language":"python"` + secretFields + `}`, "invalid request body", nil, 400, 0},
				{"generic failure", validBody, "plain-execution-error", errors.New("plain-execution-error"), 500, 1},
				{"canceled", validBody, context.Canceled.Error(), context.Canceled, 500, 1},
			}
			if path == "/exec/code" {
				cases = append(cases, errorCase{"missing language", `{"code":"plain-source"` + secretFields + `}`, "language is required", nil, 400, 0})
			}
			for _, suffix := range []string{` {}`, ` null`, ` []`, ` true`, ` "text"`, ` 42`, ` garbage`} {
				cases = append(cases, errorCase{"trailing " + suffix, validBody + suffix, "invalid request body", nil, 400, 0})
			}
			for _, tc := range cases {
				t.Run(path+secretFields+tc.name, func(t *testing.T) {
					var logs bytes.Buffer
					runner := &optionsCodeRunner{optionsRunner{err: tc.err}}
					handler := makeShellHandler(&runner.optionsRunner)
					if path == "/exec/code" {
						handler = makeCodeHandler(runner)
					}
					w := httptest.NewRecorder()
					auditedHandler(path, handler, &logs).ServeHTTP(w, auditTestRequest("POST", path, strings.NewReader(tc.body)))
					if w.Code != tc.status || runner.calls != tc.calls || strings.TrimSpace(w.Body.String()) != `{"error":"`+tc.message+`"}` {
						t.Fatalf("status=%d calls=%d response=%s", w.Code, runner.calls, w.Body.String())
					}
					event := oneAuditEvent(t, &logs)
					if event.Details["secret_sensitive"] == true {
						t.Fatal("ordinary request marked sensitive")
					}
					if tc.message == "invalid request body" && (event.InputBytes != nil || event.InputPreview != "" || event.InputSHA256 != "") {
						t.Fatal("ordinary decode failure retained source")
					}
				})
			}
		}
	}
}

// The typed fields stay in apitypes for the agc client; old bodies without them
// still encode exactly as before.
func TestExecRequestTypesOmitUnsetOptions(t *testing.T) {
	for _, v := range []any{apitypes.ShellRequest{Command: "x"}, apitypes.CodeRequest{Language: "python", Code: "x"}} {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "cwd") || strings.Contains(string(data), "env") {
			t.Fatalf("unset options encoded: %s", data)
		}
	}
}
