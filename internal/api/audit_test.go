package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/auth"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/fsops"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == execsupervisor.Argument {
		os.Exit(execsupervisor.Main())
	}
	os.Exit(m.Run())
}

const auditTestToken = "private-bearer-credential"

func newAuditTestRouter(t *testing.T, maxUpload int64, mounted bool) (http.Handler, *bytes.Buffer, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ops, err := fsops.New([]string{root}, maxUpload)
	if err != nil {
		t.Fatal(err)
	}
	shell, code, detector := buildDeps(t)
	var log bytes.Buffer
	router := NewRouter(shell, code, detector, ops, auditTestToken, "local", nil, audit.New(&log))
	if mounted {
		outer := chi.NewRouter()
		outer.Mount("/api/v1", router)
		return outer, &log, root
	}
	return router, &log, root
}

func auditTestRequest(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.Header.Set("Authorization", "Bearer "+auditTestToken)
	r.Header.Set("Cookie", "session=private-cookie-value")
	r.Header.Set("X-Request-ID", "untrusted-request-id")
	r.Header.Set("X-Forwarded-For", "203.0.113.99")
	r.Header.Set("X-Real-IP", "203.0.113.98")
	r.RemoteAddr = "192.0.2.20:4321"
	return r
}

func auditJSONRequest(t *testing.T, target string, body any) *http.Request {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return auditTestRequest(http.MethodPost, target, bytes.NewReader(data))
}

func auditEvents(t *testing.T, log *bytes.Buffer) []audit.Event {
	t.Helper()
	var events []audit.Event
	decoder := json.NewDecoder(bytes.NewReader(log.Bytes()))
	for {
		var event audit.Event
		if err := decoder.Decode(&event); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("invalid audit JSON: %v", err)
		}
		events = append(events, event)
	}
	if strings.Count(log.String(), "\n") != len(events) {
		t.Fatal("audit must contain exactly one JSON object per line")
	}
	return events
}

func oneAuditEvent(t *testing.T, log *bytes.Buffer) audit.Event {
	t.Helper()
	events := auditEvents(t, log)
	if len(events) != 1 {
		t.Fatalf("want one audit event, got %d: %s", len(events), log.String())
	}
	e := events[0]
	if e.EventID == "" || e.RequestID == "" || e.Source != "rest" || e.Timestamp == "" {
		t.Fatalf("missing event metadata: %+v", e)
	}
	if e.PeerIP != "192.0.2.20" || e.ClientIP != e.PeerIP || e.RequestID == "untrusted-request-id" {
		t.Fatalf("untrusted HTTP metadata used: %+v", e)
	}
	if e.InputBytes == nil || *e.InputBytes == 0 || (e.Action != "run_shell_cmd" && e.Action != "run_code") {
		if e.InputPreview != "" || strings.Contains(log.String(), `"input_preview"`) {
			t.Fatalf("unexpected input preview: %+v", e)
		}
	}
	assertAuditExcludes(t, log, auditTestToken, "private-cookie-value", "private-query-value", "untrusted-request-id", "203.0.113.99", "203.0.113.98")
	return e
}

func assertAuditExcludes(t *testing.T, log *bytes.Buffer, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(log.String(), secret) {
			t.Errorf("audit contains forbidden text %q", secret)
		}
	}
}

func assertAuditResult(t *testing.T, event audit.Event, action, outcome, errorType string, status int) {
	t.Helper()
	if event.Action != action || event.Outcome != outcome || event.ErrorType != errorType || event.HTTPStatus != status {
		t.Fatalf("unexpected result: %+v; want %s %s %s HTTP %d", event, action, outcome, errorType, status)
	}
}

func TestRESTAuditRoutes(t *testing.T) {
	h, log, _ := newAuditTestRouter(t, 0, true)
	cases := []struct {
		name, method, path, body, token string
		action, outcome, errorType      string
		status                          int
		exit                            *int
	}{
		{"shell success", "POST", "/exec/shell", `{"command":"printf private-command-content","timeout":5}`, auditTestToken, "run_shell_cmd", audit.Success, "", 200, intPointer(0)},
		{"shell nonzero", "POST", "/exec/shell", `{"command":"printf private-stderr-content >&2; exit 7"}`, auditTestToken, "run_shell_cmd", audit.Failure, "execution_failed", 200, intPointer(7)},
		{"unsupported code", "POST", "/exec/code", `{"language":"nonexistent","code":"private-source-content"}`, auditTestToken, "run_code", audit.Failure, "execution_failed", 200, intPointer(1)},
		{"bad JSON", "POST", "/exec/shell", `{private-invalid-json`, auditTestToken, "run_shell_cmd", audit.Failure, "invalid_argument", 400, nil},
		{"missing command", "POST", "/exec/shell", `{}`, auditTestToken, "run_shell_cmd", audit.Failure, "invalid_argument", 400, nil},
		{"bad code JSON", "POST", "/exec/code", `{private-invalid-json`, auditTestToken, "run_code", audit.Failure, "invalid_argument", 400, nil},
		{"missing language", "POST", "/exec/code", `{"code":"private-source-content"}`, auditTestToken, "run_code", audit.Failure, "invalid_argument", 400, nil},
		{"missing code", "POST", "/exec/code", `{"language":"python"}`, auditTestToken, "run_code", audit.Failure, "invalid_argument", 400, nil},
		{"missing token", "POST", "/exec/shell", `{"command":"private-command-content"}`, "", "run_shell_cmd", audit.Denied, "unauthenticated", 401, nil},
		{"wrong token", "POST", "/file/write_file", `{"content":"private-file-content"}`, "private-wrong-token", "write_file", audit.Denied, "unauthenticated", 401, nil},
		{"unknown route", "GET", "/private-unknown-target", "", auditTestToken, "http.request_rejected", audit.Failure, "not_found", 404, nil},
		{"wrong method", "GET", "/exec/shell", "", auditTestToken, "http.request_rejected", audit.Failure, "method_not_allowed", 405, nil},
		{"health wrong method", "POST", "/health", "", "", "http.request_rejected", audit.Failure, "method_not_allowed", 405, nil},
		{"languages", "GET", "/languages", "", auditTestToken, "get_supported_languages", audit.Success, "", 200, nil},
		{"capabilities", "GET", "/capabilities", "", auditTestToken, "get_capabilities", audit.Success, "", 200, nil},
		{"capabilities missing token", "GET", "/capabilities", "", "", "get_capabilities", audit.Denied, "unauthenticated", 401, nil},
		{"capabilities wrong method", "POST", "/capabilities", "", auditTestToken, "http.request_rejected", audit.Failure, "method_not_allowed", 405, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log.Reset()
			r := auditTestRequest(tc.method, "/api/v1"+tc.path+"?token=private-query-value", strings.NewReader(tc.body))
			r.Header.Del("Authorization")
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			e := oneAuditEvent(t, log)
			assertAuditResult(t, e, tc.action, tc.outcome, tc.errorType, tc.status)
			if w.Header().Get("X-Request-ID") != e.RequestID {
				t.Fatal("response does not carry the audit request ID")
			}
			if tc.exit != nil && (e.ExitCode == nil || *e.ExitCode != *tc.exit) {
				t.Fatalf("exit = %v, want %d", e.ExitCode, *tc.exit)
			}
			if tc.exit == nil && e.ExitCode != nil {
				t.Fatalf("fabricated exit code: %+v", e)
			}
			if e.Action == "run_shell_cmd" && tc.exit != nil && e.ExecutionMode != "local" {
				t.Fatalf("expected actual local mode: %+v", e)
			}
			if tc.outcome == audit.Denied {
				if e.AuthMethod != "bearer" || e.AuthResult != "failed" || e.InputSHA256 != "" {
					t.Fatalf("auth denial ran the handler: %+v", e)
				}
			} else if tc.action != "http.request_rejected" && e.AuthResult != "passed" {
				t.Fatalf("missing successful authentication: %+v", e)
			}
			if tc.name == "bad JSON" || tc.name == "bad code JSON" {
				if e.InputSHA256 != "" {
					t.Fatal("malformed body must not be hashed")
				}
			}
			var wantPreview string
			switch tc.name {
			case "shell success":
				wantPreview = "printf private-command-content"
			case "shell nonzero":
				wantPreview = "printf private-stderr-content >&2; exit 7"
			case "unsupported code", "missing language":
				// REST records decoded code before checking required fields.
				wantPreview = "private-source-content"
			}
			if e.InputPreview != wantPreview || e.Truncated {
				t.Fatalf("preview=%q truncated=%v, want %q untruncated", e.InputPreview, e.Truncated, wantPreview)
			}
			if wantPreview == "" {
				assertAuditExcludes(t, log, `"input_preview"`, "private-command-content", "private-stderr-content", "private-source-content")
			}
			assertAuditExcludes(t, log, "private-invalid-json", "private-file-content", "private-wrong-token", "private-unknown-target")
		})
	}
	log.Reset()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/health", nil))
	if w.Code != 200 || log.Len() != 0 {
		t.Fatalf("health must not be audited: status=%d log=%s", w.Code, log)
	}
}

func intPointer(value int) *int { return &value }

func TestRESTAuditEncodedRoutes(t *testing.T) {
	for _, mounted := range []bool{false, true} {
		t.Run(fmt.Sprintf("mounted=%v", mounted), func(t *testing.T) {
			h, log, _ := newAuditTestRouter(t, 0, mounted)
			for _, tc := range []struct {
				method, path string
			}{
				{http.MethodGet, "/%68ealth"},
				{http.MethodGet, "/%6canguages"},
				{http.MethodPost, "/exec/%73hell"},
				{http.MethodPost, "/exec/%63ode"},
				{http.MethodPost, "/file/%75pload"},
				{http.MethodPost, "/file/%72ead_file"},
			} {
				t.Run(tc.path, func(t *testing.T) {
					log.Reset()
					target := tc.path
					if mounted {
						target = "/api/v1" + target
					}
					r := auditTestRequest(tc.method, target+"?token=private-query-value", nil)
					if r.URL.RawPath == "" {
						t.Fatal("regression request must have a raw path")
					}
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					if w.Code != http.StatusNotFound || w.Body.String() != "404 page not found\n" {
						t.Fatalf("encoded alias response changed: status=%d body=%q", w.Code, w.Body.String())
					}
					e := oneAuditEvent(t, log)
					assertAuditResult(t, e, "http.request_rejected", audit.Failure, "not_found", http.StatusNotFound)
					if e.HTTPRoute != "/api/v1/*" {
						t.Fatalf("encoded alias classified as a real route: %+v", e)
					}
					assertAuditExcludes(t, log, tc.path)
				})
			}
		})
	}
}

func TestRESTAuditUnknownMethod(t *testing.T) {
	// A parent chi router rejects unregistered verbs before reaching a mount;
	// that outer boundary must be instrumented by the server composition root.
	var log bytes.Buffer
	h := NewRouter(nil, nil, nil, nil, auditTestToken, "local", nil, audit.New(&log))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, auditTestRequest("BREW", "/exec/shell?token=private-query-value", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", w.Code)
	}
	assertAuditResult(t, oneAuditEvent(t, &log), "http.request_rejected", audit.Failure, "method_not_allowed", 405)
}

func TestRESTAuditFileOperations(t *testing.T) {
	h, log, root := newAuditTestRouter(t, 0, false)
	path := filepath.Join(root, "source.txt")
	copyPath := filepath.Join(root, "copy.txt")
	moved := filepath.Join(root, "moved.txt")
	missing := filepath.Join(root, "missing.txt")
	cases := []struct {
		action, outcome, errorType string
		body                       any
		status                     int
	}{
		{"write_file", audit.Success, "", map[string]any{"path": root + "/unused/../source.txt", "content": "private-file-content\nprivate-second-line\n"}, 200},
		{"read_file", audit.Success, "", map[string]any{"path": path, "start_line": 1, "end_line": 2}, 200},
		{"get_file_info", audit.Success, "", map[string]any{"path": path}, 200},
		{"list_directory", audit.Success, "", map[string]any{"path": root}, 200},
		{"create_directory", audit.Success, "", map[string]any{"path": filepath.Join(root, "sub")}, 200},
		{"tree", audit.Success, "", map[string]any{"path": root}, 200},
		{"copy_file", audit.Success, "", map[string]any{"source": path, "destination": root + "/unused/../copy.txt"}, 200},
		{"move_file", audit.Success, "", map[string]any{"source": copyPath, "destination": moved}, 200},
		{"modify_file", audit.Success, "", map[string]any{"path": path, "find": "private-second-line", "replace": "private-replacement"}, 200},
		{"search_files", audit.Success, "", map[string]any{"path": root, "pattern": "private-pattern*"}, 200},
		{"search_within_files", audit.Success, "", map[string]any{"path": root, "substring": "private-file-content"}, 200},
		{"list_allowed_directories", audit.Success, "", nil, 200},
		{"read_multiple_files", audit.Success, "", map[string]any{"paths": []string{path, moved}}, 200},
		{"read_multiple_files", audit.Partial, "batch_failed", map[string]any{"paths": []string{path, missing}}, 200},
		{"read_multiple_files", audit.Failure, "batch_failed", map[string]any{"paths": []string{missing, "/outside/private-denied-target"}}, 200},
		{"delete_file", audit.Success, "", map[string]any{"path": moved}, 200},
		{"read_file", audit.Denied, "access_denied", map[string]any{"path": "/outside/private-denied-target"}, 403},
		{"read_file", audit.Failure, "not_found", map[string]any{"path": missing}, 404},
		{"write_file", audit.Failure, "decode_error", map[string]any{"path": path, "encoding": "base64", "content": "private-invalid-base64"}, 400},
		{"get_file_info", audit.Failure, "invalid_argument", map[string]any{}, 400},
	}
	for _, tc := range cases {
		t.Run(tc.action+"/"+tc.outcome, func(t *testing.T) {
			log.Reset()
			w := httptest.NewRecorder()
			h.ServeHTTP(w, auditJSONRequest(t, "/file/"+tc.action+"?token=private-query-value", tc.body))
			if w.Code != tc.status {
				t.Fatalf("status=%d want %d: %s", w.Code, tc.status, w.Body)
			}
			e := oneAuditEvent(t, log)
			assertAuditResult(t, e, tc.action, tc.outcome, tc.errorType, tc.status)
			if e.AuthResult != "passed" || e.InputSHA256 != "" || e.InputBytes != nil {
				t.Fatalf("unexpected file authentication or input hash: %+v", e)
			}
			if tc.action == "write_file" && tc.outcome == audit.Success && e.Resource["path"] != path {
				t.Fatalf("must prefer normalized fsops path: %+v", e)
			}
			if tc.action == "copy_file" && e.Resource["destination_path"] != copyPath {
				t.Fatalf("must prefer normalized destination: %+v", e)
			}
			if tc.action == "read_file" && tc.outcome == audit.Denied && e.Resource["path"] != "/outside/private-denied-target" {
				t.Fatal("denied operation lost its requested path")
			}
			if tc.action == "read_multiple_files" {
				wantFailed := float64(0)
				if tc.outcome == audit.Partial {
					wantFailed = 1
				} else if tc.outcome == audit.Failure {
					wantFailed = 2
				}
				if e.Details["requested_count"] != float64(2) || e.Details["failed_count"] != wantFailed || e.Details["success_count"] != 2-wantFailed {
					t.Fatalf("incorrect batch counts: %+v", e.Details)
				}
			}
			assertAuditExcludes(t, log, "private-file-content", "private-second-line", "private-replacement", "private-pattern", "private-invalid-base64", "content", "substring\"", "find\"", "replace\"")
		})
	}
	log.Reset()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, auditTestRequest("POST", "/file/write_file", strings.NewReader("{private-bad-file-json")))
	assertAuditResult(t, oneAuditEvent(t, log), "write_file", audit.Failure, "invalid_argument", 400)
	assertAuditExcludes(t, log, "private-bad-file-json")

	log.Reset()
	paths := make([]string, 20)
	for i := range paths {
		paths[i] = root + "/missing-" + fmt.Sprint(i) + "\n\t"
	}
	h.ServeHTTP(httptest.NewRecorder(), auditJSONRequest(t, "/file/read_multiple_files", map[string]any{"paths": paths}))
	e := oneAuditEvent(t, log)
	if !e.Truncated || len(e.Details["paths"].([]any)) != 8 || e.Details["requested_count"] != float64(20) {
		t.Fatalf("unbounded or incorrect path samples: %+v", e)
	}
	if log.Len() > audit.MaxEventBytes {
		t.Fatal("event exceeds size limit")
	}
}

func TestRESTAuditFilesystemUnavailable(t *testing.T) {
	var log bytes.Buffer
	h := NewRouter(nil, nil, nil, nil, auditTestToken, "local", nil, audit.New(&log))
	r := auditTestRequest("POST", "/file/read_file", strings.NewReader(`{"path":"private-disabled-path"}`))
	h.ServeHTTP(httptest.NewRecorder(), r)
	assertAuditResult(t, oneAuditEvent(t, &log), "read_file", audit.Failure, "unavailable", 503)
}

// These small runners exercise typed failures and panic through an HTTP route,
// without widening the production runner interfaces just for instrumentation.
type auditShellRunner struct {
	result *executor.ExecResult
	err    error
	panic  bool
}

func (s auditShellRunner) RunWithOptions(context.Context, string, time.Duration, execopts.Options) (*executor.ExecResult, error) {
	if s.panic {
		panic("private-panic-value")
	}
	return s.result, s.err
}

type auditCodeRunner struct{ auditShellRunner }

func (c auditCodeRunner) RunWithOptions(context.Context, string, string, time.Duration, execopts.Options) (*executor.ExecResult, error) {
	return c.auditShellRunner.RunWithOptions(context.Background(), "", 0, execopts.Options{})
}

func auditedHandler(path string, handler http.HandlerFunc, log *bytes.Buffer) http.Handler {
	r := chi.NewRouter()
	r.Use(chimw.Recoverer)
	r.Use(audit.HTTP(audit.New(log), "rest", restAuditPolicy))
	r.Use(auth.BearerTokenMiddleware(auditTestToken))
	r.Post(path, handler)
	return r
}

func TestRESTAuditExecutionErrors(t *testing.T) {
	cases := []struct {
		name, kind string
		runner     auditShellRunner
		status     int
	}{
		{"error", "execution_failed", auditShellRunner{err: errors.New("private-execution-error")}, 500},
		{"canceled", "canceled", auditShellRunner{err: fmt.Errorf("wrapped: %w", context.Canceled)}, 500},
		{"timeout", "timeout", auditShellRunner{err: context.DeadlineExceeded}, 500},
		{"interrupted", "execution_interrupted", auditShellRunner{result: &executor.ExecResult{ExitCode: -1, Stderr: "private-stderr-content"}}, 200},
		{"panic", "panic", auditShellRunner{panic: true}, 500},
	}
	for _, tc := range cases {
		for _, code := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/code=%v", tc.name, code), func(t *testing.T) {
				var log bytes.Buffer
				path, action, body := "/exec/shell", "run_shell_cmd", `{"command":"private-source-content"}`
				handler := makeShellHandler(tc.runner)
				if code {
					path, action, body = "/exec/code", "run_code", `{"language":"python","code":"private-source-content"}`
					handler = makeCodeHandler(auditCodeRunner{tc.runner})
				}
				w := httptest.NewRecorder()
				r := auditTestRequest("POST", path, strings.NewReader(body))
				ctx, cancel := context.WithCancel(r.Context())
				cancel()
				auditedHandler(path, handler, &log).ServeHTTP(w, r.WithContext(ctx))
				if w.Code != tc.status {
					t.Fatalf("status=%d, want %d", w.Code, tc.status)
				}
				e := oneAuditEvent(t, &log)
				if e.Action != action || e.Outcome != audit.Failure || e.ErrorType != tc.kind {
					t.Fatalf("unexpected execution result: %+v", e)
				}
				if tc.name != "panic" && e.HTTPStatus != tc.status {
					t.Fatalf("wrong committed HTTP status: %+v", e)
				}
				if tc.name == "interrupted" {
					if e.ExitCode == nil || *e.ExitCode != -1 {
						t.Fatalf("interrupted exit code lost: %+v", e)
					}
				} else if e.ExitCode != nil {
					t.Fatalf("fabricated exit code on error: %+v", e)
				}
				if e.InputPreview != "private-source-content" {
					t.Fatalf("execution error lost source preview: %+v", e)
				}
				assertAuditExcludes(t, &log, "private-stderr-content", "private-execution-error", "private-panic-value")
			})
		}
	}
}

func TestRESTAuditSourceDigest(t *testing.T) {
	const source = "private-source-content\n  exact whitespace\t世界"
	want := sha256.Sum256([]byte(source))
	for _, path := range []string{"/exec/shell", "/exec/code"} {
		var log bytes.Buffer
		runner := auditShellRunner{result: &executor.ExecResult{Stdout: "private-stdout", Stderr: "private-stderr"}}
		handler := makeShellHandler(runner)
		body := map[string]any{"command": source, "timeout": 3}
		if path == "/exec/code" {
			handler = makeCodeHandler(auditCodeRunner{runner})
			body = map[string]any{"code": source, "language": "python", "timeout": 3}
		}
		auditedHandler(path, handler, &log).ServeHTTP(httptest.NewRecorder(), auditJSONRequest(t, path, body))
		e := oneAuditEvent(t, &log)
		if e.InputSHA256 != hex.EncodeToString(want[:]) || e.InputBytes == nil || *e.InputBytes != len(source) || e.Outcome != audit.Success {
			t.Fatalf("incorrect digest or result: %+v", e)
		}
		if e.ExecutionMode != audit.Unknown {
			t.Fatalf("mock without mode methods must not fabricate local mode: %+v", e)
		}
		if e.InputPreview != source || e.Truncated {
			t.Fatalf("short source preview changed: %+v", e)
		}
		assertAuditExcludes(t, &log, "private-stdout", "private-stderr")
	}
}

func TestRESTAuditInputPreview(t *testing.T) {
	const hidden = "PRIVATE_OMITTED_SOURCE_SUFFIX"
	cases := []struct {
		name, source, preview string
		truncated             bool
	}{
		{"ascii 1023", strings.Repeat("a", 1023), strings.Repeat("a", 1023), false},
		{"ascii 1024", strings.Repeat("a", 1024), strings.Repeat("a", 1024), false},
		{"ascii 1025", strings.Repeat("a", 1025), strings.Repeat("a", 1021) + "...", true},
		{"unicode 1024", strings.Repeat("a", 1021) + "界", strings.Repeat("a", 1021) + "界", false},
		{"unicode split", strings.Repeat("a", 1020) + "界" + hidden, strings.Repeat("a", 1020) + "...", true},
		{"unicode prefix", strings.Repeat("界", 341) + hidden, strings.Repeat("界", 340) + "...", true},
		{"long hidden suffix", strings.Repeat("a", 4096) + hidden, strings.Repeat("a", 1021) + "...", true},
		{"JSON escaping", " \t\r\n\"quoted\"\\<tag>&\x00秘密\n ", " \t\r\n\"quoted\"\\<tag>&\x00秘密\n ", false},
		{"escaped 1024", strings.Repeat("\"", 1024), strings.Repeat("\"", 1024), false},
	}
	for _, path := range []string{"/exec/shell", "/exec/code"} {
		for _, tc := range cases {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				var log bytes.Buffer
				runner := auditShellRunner{result: &executor.ExecResult{Stdout: "private-stdout", Stderr: "private-stderr"}}
				handler := makeShellHandler(runner)
				body := map[string]any{"command": tc.source}
				if path == "/exec/code" {
					handler = makeCodeHandler(auditCodeRunner{runner})
					body = map[string]any{"code": tc.source, "language": "python"}
				}
				w := httptest.NewRecorder()
				auditedHandler(path, handler, &log).ServeHTTP(w, auditJSONRequest(t, path, body))
				e := oneAuditEvent(t, &log)
				if w.Code != http.StatusOK || e.Outcome != audit.Success {
					t.Fatalf("execution failed: status=%d event=%+v", w.Code, e)
				}
				if e.InputPreview != tc.preview || e.Truncated != tc.truncated {
					t.Fatalf("preview=%q truncated=%v, want %q truncated=%v", e.InputPreview, e.Truncated, tc.preview, tc.truncated)
				}
				if !utf8.ValidString(e.InputPreview) || len(e.InputPreview) > 1024 || audit.MaxInputPreviewBytes != 1024 {
					t.Fatal("preview must be valid UTF-8 within the 1024-byte limit")
				}
				want := sha256.Sum256([]byte(tc.source))
				if e.InputBytes == nil || *e.InputBytes != len(tc.source) || e.InputSHA256 != hex.EncodeToString(want[:]) {
					t.Fatalf("digest must cover the full source: %+v", e)
				}
				assertAuditExcludes(t, &log, hidden, "private-stdout", "private-stderr")
			})
		}
	}
}

type modeAuditRunner struct {
	auditShellRunner
	usesDocker, restricted bool
}

func (r modeAuditRunner) IsDocker() bool     { return r.usesDocker }
func (r modeAuditRunner) IsRestricted() bool { return r.restricted }

func TestRESTAuditExecutionMode(t *testing.T) {
	for _, mode := range []string{"local", "docker", "local-restricted"} {
		var log bytes.Buffer
		runner := modeAuditRunner{
			auditShellRunner: auditShellRunner{result: &executor.ExecResult{}},
			usesDocker:       mode == "docker", restricted: mode == "local-restricted",
		}
		h := auditedHandler("/exec/shell", makeShellHandler(runner), &log)
		h.ServeHTTP(httptest.NewRecorder(), auditJSONRequest(t, "/exec/shell", map[string]any{"command": "private-mode-source"}))
		if e := oneAuditEvent(t, &log); e.ExecutionMode != mode {
			t.Fatalf("mode = %q, want %q", e.ExecutionMode, mode)
		}
	}
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	if _, err := executor.NewShellExecutor(cfg, nil, nil); err == nil {
		t.Fatal("docker executor accepted a missing container runner")
	}
}

func TestRESTAuditConcurrentRequests(t *testing.T) {
	h, log, _ := newAuditTestRouter(t, 0, false)
	const count = 24
	type response struct {
		id, digest, source string
		exit, status       int
	}
	responses := make([]response, count)
	var wg sync.WaitGroup
	for i := range responses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			source := fmt.Sprintf("printf private-concurrent-%d; exit %d", i, i%3)
			body, _ := json.Marshal(map[string]any{"command": source})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, auditTestRequest("POST", "/exec/shell", bytes.NewReader(body)))
			sum := sha256.Sum256([]byte(source))
			responses[i] = response{id: w.Header().Get("X-Request-ID"), digest: hex.EncodeToString(sum[:]), source: source, exit: i % 3, status: w.Code}
		}(i)
	}
	wg.Wait()
	events := auditEvents(t, log)
	if len(events) != count {
		t.Fatalf("want %d events, got %d", count, len(events))
	}
	byRequest := make(map[string]audit.Event)
	ids := make(map[string]bool)
	for _, event := range events {
		if ids[event.EventID] || event.EventID == "" || event.RequestID == "" {
			t.Fatal("duplicate or empty event ID")
		}
		ids[event.EventID] = true
		if _, exists := byRequest[event.RequestID]; exists {
			t.Fatal("duplicate request ID")
		}
		byRequest[event.RequestID] = event
	}
	for _, response := range responses {
		e := byRequest[response.id]
		if response.status != 200 || e.InputSHA256 != response.digest || e.InputPreview != response.source || e.InputBytes == nil || *e.InputBytes != len(response.source) || e.Truncated || e.ExitCode == nil || *e.ExitCode != response.exit {
			t.Fatalf("concurrent events crossed requests: response=%+v event=%+v", response, e)
		}
	}
	assertAuditExcludes(t, log, auditTestToken, "private-cookie-value", "private-query-value")
}

func multipartAuditRequest(t *testing.T, path, filename, content string, finish bool) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if path != "" {
		if err := writer.WriteField("path", path); err != nil {
			t.Fatal(err)
		}
	}
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		t.Fatal(err)
	}
	if finish {
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
	}
	r := auditTestRequest("POST", "/file/upload?token=private-query-value", &body)
	r.Header.Set("Content-Type", writer.FormDataContentType())
	return r
}

func TestRESTAuditUploads(t *testing.T) {
	h, log, root := newAuditTestRouter(t, 32, false)
	blocked := filepath.Join(root, "blocked")
	if err := os.WriteFile(blocked, []byte("private-existing-content"), 0600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, path, content, kind, outcome string
		finish                             bool
		status                             int
		transferred                        int64
	}{
		{"success directory", root, "private-upload-content", "", audit.Success, true, 200, 22},
		{"too large", filepath.Join(root, "large.bin"), strings.Repeat("private-large-content", 10), "too_large", audit.Failure, true, 413, 33},
		{"interrupted", filepath.Join(root, "interrupted.bin"), "private-upload-content", "transfer_failed", audit.Failure, false, 500, 22},
		{"too large directory", root, strings.Repeat("private-large-content", 10), "too_large", audit.Failure, true, 413, 33},
		{"interrupted directory", root, "private-upload-content", "transfer_failed", audit.Failure, false, 500, 22},
		{"denied", "/outside/upload.bin", "private-upload-content", "access_denied", audit.Denied, true, 403, 0},
		{"destination failure", filepath.Join(blocked, "child.bin"), "private-upload-content", "not_a_directory", audit.Failure, true, 409, 0},
		{"missing path", "", "private-upload-content", "invalid_argument", audit.Failure, true, 400, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log.Reset()
			w := httptest.NewRecorder()
			h.ServeHTTP(w, multipartAuditRequest(t, tc.path, "../safe.bin", tc.content, tc.finish))
			if w.Code != tc.status {
				t.Fatalf("status=%d want %d: %s", w.Code, tc.status, w.Body)
			}
			e := oneAuditEvent(t, log)
			assertAuditResult(t, e, "upload_file", tc.outcome, tc.kind, tc.status)
			if e.Details["transferred_bytes"] != float64(tc.transferred) {
				t.Fatalf("wrong streamed byte count: %+v", e.Details)
			}
			wantPath := tc.path
			if tc.path == root {
				wantPath = filepath.Join(root, "safe.bin")
			}
			if e.Resource["path"] != wantPath {
				t.Fatalf("path = %q want %q", e.Resource["path"], wantPath)
			}
			assertAuditExcludes(t, log, "private-upload-content", "private-large-content", "private-existing-content", "multipart", "../safe.bin")
		})
	}
	for _, target := range []string{"/file/upload", "/file/upload?path=" + url.QueryEscape(filepath.Join(root, "bad.bin"))} {
		log.Reset()
		r := auditTestRequest("POST", target, strings.NewReader("private-malformed-multipart"))
		if strings.Contains(target, "?") {
			r.Header.Set("Content-Type", "multipart/form-data; boundary=private-boundary")
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
		assertAuditResult(t, oneAuditEvent(t, log), "upload_file", audit.Failure, "invalid_argument", 400)
		assertAuditExcludes(t, log, "private-malformed-multipart", "private-boundary")
	}
}

// Deliberately does not embed ResponseRecorder, so io.Copy cannot bypass Write
// through an inherited ReaderFrom implementation.
type interruptedResponse struct {
	header                            http.Header
	status, calls, remaining, written int
	short                             bool
}

func (w *interruptedResponse) Header() http.Header { return w.header }
func (w *interruptedResponse) WriteHeader(status int) {
	w.calls++
	if w.status == 0 {
		w.status = status
	}
}
func (w *interruptedResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(200)
	}
	n := min(len(p), w.remaining)
	w.remaining -= n
	w.written += n
	if w.short {
		return n, nil
	}
	return n, errors.New("private-response-stream-error")
}

type truncatingResponse struct {
	*httptest.ResponseRecorder
	truncate func()
}

func (w truncatingResponse) WriteHeader(status int) {
	w.truncate()
	w.ResponseRecorder.WriteHeader(status)
}

func TestRESTAuditDownloadSizeMismatch(t *testing.T) {
	h, log, root := newAuditTestRouter(t, 0, false)
	path := filepath.Join(root, "shrinking.txt")
	if err := os.WriteFile(path, []byte("private-shrinking-content"), 0600); err != nil {
		t.Fatal(err)
	}
	w := truncatingResponse{ResponseRecorder: httptest.NewRecorder(), truncate: func() {
		if err := os.Truncate(path, 3); err != nil {
			t.Fatal(err)
		}
	}}
	h.ServeHTTP(w, auditTestRequest("GET", "/file/download?path="+url.QueryEscape(path), nil))
	e := oneAuditEvent(t, log)
	assertAuditResult(t, e, "download_file", audit.Failure, "transfer_failed", 200)
	if e.Details["transferred_bytes"] != float64(3) || e.Details["expected_bytes"] != float64(len("private-shrinking-content")) || w.Body.Len() != 3 {
		t.Fatalf("short EOF was not counted correctly: %+v", e)
	}
}

type zeroUploadReader struct{}

func (zeroUploadReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

type streamingUploadProbe struct {
	reader   io.Reader
	root     string
	bytes    int64
	streamed bool
}

func (p *streamingUploadProbe) Read(b []byte) (int, error) {
	// Before the request has finished, a streaming handler must already have
	// written some earlier bytes to its temporary file. A body-buffering audit
	// adapter cannot satisfy this, even if it eventually writes the same data.
	if !p.streamed && p.bytes > 128<<10 {
		paths, _ := filepath.Glob(filepath.Join(p.root, ".upload-*"))
		for _, path := range paths {
			if info, err := os.Stat(path); err == nil && info.Size() > 0 {
				p.streamed = true
			}
		}
	}
	n, err := p.reader.Read(b)
	p.bytes += int64(n)
	return n, err
}

func TestRESTAuditUploadRemainsStreaming(t *testing.T) {
	h, log, root := newAuditTestRouter(t, 0, false)
	var envelope bytes.Buffer
	writer := multipart.NewWriter(&envelope)
	if _, err := writer.CreateFormFile("file", "large.bin"); err != nil {
		t.Fatal(err)
	}
	headerLen := envelope.Len()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	const size = 4 << 20
	probe := &streamingUploadProbe{
		root: root,
		reader: io.MultiReader(bytes.NewReader(envelope.Bytes()[:headerLen]),
			io.LimitReader(zeroUploadReader{}, size), bytes.NewReader(envelope.Bytes()[headerLen:])),
	}
	destination := filepath.Join(root, "large.bin")
	r := auditTestRequest("POST", "/file/upload?path="+url.QueryEscape(destination), probe)
	r.Header.Set("Content-Type", writer.FormDataContentType())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	e := oneAuditEvent(t, log)
	assertAuditResult(t, e, "upload_file", audit.Success, "", 200)
	if !probe.streamed || e.Details["transferred_bytes"] != float64(size) || e.Details["bytes_written"] != float64(size) {
		t.Fatalf("upload was not streamed or counted: streamed=%v event=%+v", probe.streamed, e)
	}
	if e.InputBytes != nil || e.InputSHA256 != "" {
		t.Fatal("upload must not hash the file body")
	}
}

func TestRESTAuditDownloadsAndResponseFailures(t *testing.T) {
	h, log, root := newAuditTestRouter(t, 0, false)
	path := filepath.Join(root, "download.txt")
	const content = "private-download-content"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	target := "/file/download?path=" + url.QueryEscape(path) + "&token=private-query-value"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, auditTestRequest("GET", target, nil))
	e := oneAuditEvent(t, log)
	assertAuditResult(t, e, "download_file", audit.Success, "", 200)
	if e.Resource["path"] != path || e.Details["transferred_bytes"] != float64(len(content)) || e.Details["expected_bytes"] != float64(len(content)) || w.Body.String() != content {
		t.Fatalf("incorrect successful download: %+v", e)
	}
	assertAuditExcludes(t, log, content)
	for _, short := range []bool{false, true} {
		t.Run(fmt.Sprintf("download short=%v", short), func(t *testing.T) {
			log.Reset()
			w := &interruptedResponse{header: make(http.Header), remaining: 4, short: short}
			h.ServeHTTP(w, auditTestRequest("GET", target, nil))
			e := oneAuditEvent(t, log)
			assertAuditResult(t, e, "download_file", audit.Failure, "transfer_failed", 200)
			if e.Details["transferred_bytes"] != float64(4) || e.Details["expected_bytes"] != float64(len(content)) || w.status != 200 || w.calls != 1 {
				t.Fatalf("download rewrote status or lost byte count: %+v writer=%+v", e, w)
			}
			assertAuditExcludes(t, log, content, "private-response-stream-error")
		})
	}
	log.Reset()
	broken := &interruptedResponse{header: make(http.Header), remaining: 1}
	h.ServeHTTP(broken, auditTestRequest("POST", "/file/list_allowed_directories", nil))
	assertAuditResult(t, oneAuditEvent(t, log), "list_allowed_directories", audit.Failure, "transfer_failed", 200)

	for _, tc := range []struct {
		path, outcome, kind string
		status              int
	}{
		{"", audit.Failure, "invalid_argument", 400},
		{"/outside/download", audit.Denied, "access_denied", 403},
		{filepath.Join(root, "missing"), audit.Failure, "not_found", 404},
	} {
		log.Reset()
		h.ServeHTTP(httptest.NewRecorder(), auditTestRequest("GET", "/file/download?path="+url.QueryEscape(tc.path), nil))
		assertAuditResult(t, oneAuditEvent(t, log), "download_file", tc.outcome, tc.kind, tc.status)
	}
}
