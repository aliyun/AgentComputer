package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/storage"

	"github.com/go-chi/chi/v5"
)

func testSecretsService(t *testing.T) *secrets.Service {
	t.Helper()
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

func secretRequest(router http.Handler, method, path, body, token, match string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if match != "" {
		r.Header.Set("If-Match", match)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func TestSecretsRESTRoutesAuthCRUDAndETag(t *testing.T) {
	service := testSecretsService(t)
	var logs bytes.Buffer
	router := NewRouter(nil, nil, nil, nil, "token", "local", nil, audit.New(&logs), service)
	const value = "TEST_ONLY_MANAGEMENT_VALUE"
	for _, tc := range []struct{ method, path, body string }{{"POST", "/secrets", `{"name":"api-key","value":"` + value + `"}`}, {"GET", "/secrets", ""}, {"GET", "/secrets/api-key", ""}, {"PATCH", "/secrets/api-key", `{"value":"` + value + `"}`}, {"DELETE", "/secrets/api-key", ""}} {
		w := secretRequest(router, tc.method, tc.path, tc.body, "", "")
		if w.Code != 401 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("unauthenticated secrets route/cache behavior incorrect")
		}
	}
	w := secretRequest(router, "POST", "/secrets", `{"name":"api-key","value":"`+value+`","description":"nonsecret purpose"}`, "token", "")
	if w.Code != 201 {
		t.Fatalf("create status %d", w.Code)
	}
	var first apitypes.SecretInfo
	if json.Unmarshal(w.Body.Bytes(), &first) != nil || first.ETag == "" || w.Header().Get("ETag") != first.ETag {
		t.Fatal("create metadata/ETag missing")
	}
	for _, path := range []string{"/secrets", "/secrets/api-key"} {
		w = secretRequest(router, "GET", path, "", "token", "")
		if w.Code != 200 || strings.Contains(w.Body.String(), value) || strings.Contains(w.Body.String(), `"value"`) {
			t.Fatal("read returned a secret value")
		}
	}
	w = secretRequest(router, "PATCH", "/secrets/api-key", `{"description":""}`, "token", first.ETag)
	if w.Code != 200 {
		t.Fatal("description-only update failed")
	}
	var second apitypes.SecretInfo
	json.Unmarshal(w.Body.Bytes(), &second)
	if second.ID != first.ID || second.Version != first.Version+1 || second.Description != "" || second.ETag == first.ETag {
		t.Fatal("update metadata contract failed")
	}
	w = secretRequest(router, "PATCH", "/secrets/api-key", `{"description":"stale"}`, "token", first.ETag)
	if w.Code != 412 {
		t.Fatal("stale PATCH accepted")
	}
	w = secretRequest(router, "DELETE", "/secrets/api-key", "", "token", first.ETag)
	if w.Code != 412 {
		t.Fatal("stale DELETE accepted")
	}
	w = secretRequest(router, "DELETE", "/secrets/api-key", "", "token", second.ETag)
	if w.Code != 204 || w.Body.Len() != 0 {
		t.Fatal("conditional delete failed")
	}
	w = secretRequest(router, "DELETE", "/secrets/api-key", "", "token", "")
	if w.Code != 404 {
		t.Fatal("repeated delete not 404")
	}
	w = secretRequest(router, "POST", "/secrets", `{"name":"api-key","value":"`+value+`"}`, "token", "")
	if w.Code != 201 {
		t.Fatal("recreate failed")
	}
	w = secretRequest(router, "DELETE", "/secrets/api-key", "", "token", second.ETag)
	if w.Code != 412 {
		t.Fatal("ABA guard failed")
	}
	if strings.Contains(logs.String(), value) || strings.Contains(logs.String(), "nonsecret purpose") || strings.Contains(logs.String(), `input_preview`) {
		t.Fatal("management audit leaked input")
	}
	for _, action := range []string{"secret.create", "secret.get", "secret.list", "secret.update", "secret.delete"} {
		if !strings.Contains(logs.String(), action) {
			t.Fatalf("missing action %s", action)
		}
	}
}

func TestSecretsManagementUnicodeEscapesPreserveValue(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`"\ud83d\ude00"`, "\U0001f600"},
		{`"\uD83D\uDE00\u0061"`, "\U0001f600a"},
		{`"\ufffd"`, "\ufffd"},
		{`"\\ud800"`, `\ud800`},
		{`"a\\\u0062\/\n"`, "a\\b/\n"},
	} {
		r := httptest.NewRequest("POST", "/secrets", strings.NewReader(`{"name":"key","value":`+tc.raw+`}`))
		r.Header.Set("Content-Type", "application/json")
		fields, ok := strictSecretBody(httptest.NewRecorder(), r, true)
		if !ok || fields["value"] != tc.want {
			t.Fatal("valid Unicode or literal escape was altered")
		}
	}
}

type strictManager struct{ calls int }

func (m *strictManager) IsReady() bool { return true }
func (m *strictManager) Create(context.Context, string, string, string) (apitypes.SecretInfo, error) {
	m.calls++
	return apitypes.SecretInfo{}, nil
}
func (m *strictManager) List(context.Context) ([]apitypes.SecretInfo, error) {
	m.calls++
	return nil, nil
}
func (m *strictManager) Get(context.Context, string) (apitypes.SecretInfo, error) {
	m.calls++
	return apitypes.SecretInfo{}, nil
}
func (m *strictManager) Update(context.Context, string, *string, *string, string) (apitypes.SecretInfo, error) {
	m.calls++
	return apitypes.SecretInfo{}, nil
}
func (m *strictManager) Delete(context.Context, string, string) error { m.calls++; return nil }

func TestSecretsManagementStrictInputHasNoServiceSideEffects(t *testing.T) {
	manager := &strictManager{}
	r := chi.NewRouter()
	r.Post("/secrets", makeSecretsHandler(manager))
	r.Patch("/secrets/{name}", makeSecretsHandler(manager))
	r.Delete("/secrets/{name}", makeSecretsHandler(manager))
	for _, tc := range []struct {
		method, body string
		status       int
	}{
		{"POST", `null`, 400}, {"POST", `[]`, 400}, {"POST", `{}`, 400}, {"POST", `{"name":"key"}`, 400},
		{"POST", `{"name":null,"value":"TEST_ONLY_BAD"}`, 400}, {"POST", `{"name":"key","value":null}`, 400},
		{"POST", `{"name":"key","value":1}`, 400}, {"POST", `{"name":"key","value":"a","description":null}`, 400},
		{"POST", `{"name":"key","value":"a","unknown":"TEST_ONLY_BAD"}`, 400},
		{"POST", `{"name":"key","value":"a","value":"TEST_ONLY_BAD"}`, 400},
		{"POST", `{"name":"key","value":"a","\u0076alue":"TEST_ONLY_BAD"}`, 400},
		{"POST", `{"name":"key","value":"\ud800"}`, 400},
		{"POST", `{"name":"key","value":"\udc00"}`, 400},
		{"POST", `{"name":"key","value":"\ud800\u0041"}`, 400},
		{"PATCH", `{"description":"\ud800"}`, 400},
		{"POST", `{"name":"key","value":"a"} {}`, 400}, {"POST", `{"name":"key","value":"` + strings.Repeat("a", 65536) + `"}`, 413},
		{"PATCH", `{}`, 400}, {"PATCH", `{"name":"renamed"}`, 400}, {"PATCH", `{"value":null}`, 400}, {"PATCH", `{"description":null}`, 400},
		{"PATCH", `{"description":"a","description":"b"}`, 400},
	} {
		path := "/secrets"
		if tc.method == "PATCH" {
			path += "/key"
		}
		w := secretRequest(r, tc.method, path, tc.body, "", "")
		if w.Code != tc.status || manager.calls != 0 || strings.Contains(w.Body.String(), "TEST_ONLY_BAD") {
			t.Fatalf("strict validation failed: status %d calls %d", w.Code, manager.calls)
		}
	}
	for _, method := range []string{"PATCH", "DELETE"} {
		for _, match := range []string{"*", `W/"v1"`, `"a", "b"`, "", `"a\\b"`} {
			req := httptest.NewRequest(method, "/secrets/key", strings.NewReader(`{"description":"safe"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header["If-Match"] = []string{match}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != 400 || manager.calls != 0 {
				t.Fatal("nonexact If-Match accepted")
			}
		}
	}
	req := httptest.NewRequest("DELETE", "/secrets/key", nil)
	req.Header["If-Match"] = []string{`"a"`, `"b"`}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatal("repeated header accepted")
	}
	req = httptest.NewRequest("POST", "/secrets", strings.NewReader(`{"name":"key","value":"TEST_ONLY_BAD"}`))
	req.Header.Set("Content-Type", "text/plain")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 400 || manager.calls != 0 {
		t.Fatal("non-JSON management request accepted")
	}
}

func TestSecretsExecStrictParsingAndFailureAudit(t *testing.T) {
	for _, fields := range []string{`,"secrets":[]`, `,"secrets":{"KEY":null}`, `,"secrets":{"KEY":1}`, `,"secrets":{"KEY":"a","KEY":"b"}`, `,"secrets":{"KEY":"a"},"secrets":null`} {
		for _, isCode := range []bool{false, true} {
			var logs bytes.Buffer
			runner := &optionsCodeRunner{}
			path, body := "/exec/shell", `{"command":"TEST_ONLY_SOURCE"`+fields+`}`
			handler := makeShellHandler(&runner.optionsRunner)
			if isCode {
				path, body = "/exec/code", `{"language":"python","code":"TEST_ONLY_SOURCE"`+fields+`}`
				handler = makeCodeHandler(runner)
			}
			w := httptest.NewRecorder()
			auditedHandler(path, handler, &logs).ServeHTTP(w, auditTestRequest("POST", path, strings.NewReader(body)))
			if w.Code != 400 || runner.calls != 0 || strings.Contains(logs.String(), "TEST_ONLY_SOURCE") {
				t.Fatal("invalid secrets executed or source audited")
			}
			event := oneAuditEvent(t, &logs)
			if event.InputSHA256 != "" || event.InputPreview != "" {
				t.Fatal("failed references hashed/previewed")
			}
		}
	}
	service := testSecretsService(t)
	service.Create(context.Background(), "api-key", "TEST_ONLY_RESOLVED", "")
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	shell, _ := executor.NewShellExecutor(cfg, nil, nil)
	shell.SetSecretsResolver(service)
	var logs bytes.Buffer
	router := NewRouter(shell, nil, nil, nil, "token", "local", nil, audit.New(&logs), service)
	for _, body := range []string{`{"command":"touch /tmp/TEST_ONLY_MUST_NOT_EXECUTE","secrets":{"KEY":"missing"}}`, `{"command":"TEST_ONLY_SOURCE","env":{"KEY":"x"},"secrets":{"KEY":"api-key"}}`} {
		w := secretRequest(router, "POST", "/exec/shell", body, "token", "")
		if w.Code != 404 && w.Code != 400 {
			t.Fatal("reference failure mapped incorrectly")
		}
	}
	w := secretRequest(router, "POST", "/exec/shell", `{"command":"printf '%s' \"$KEY\"; printf '%s' \"$KEY\" >&2","secrets":{"KEY":"api-key"}}`, "token", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "TEST_ONLY_RESOLVED") {
		t.Fatal("caller output scrubbed")
	}
	if strings.Contains(logs.String(), "TEST_ONLY_SOURCE") || strings.Contains(logs.String(), "TEST_ONLY_RESOLVED") || strings.Contains(logs.String(), `input_sha256`) || strings.Contains(logs.String(), `input_preview`) {
		t.Fatal("sensitive source/output leaked to audit")
	}
}

func TestSecretsExecDecodeBypassesAndRequiredFailures(t *testing.T) {
	const source = "TEST_ONLY_SOURCE 世界"
	cases := []struct {
		name, body string
		wantBytes  int // -1 means no reliably decoded source.
		sensitive  bool
		codeOnly   bool
	}{
		{"upper spelling", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","Secrets":{"KEY":"UPPER"}}`, len(source), true, false},
		{"all caps spelling", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","SECRETS":{"KEY":"api-key"}}`, len(source), true, false},
		{"mixed spelling", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secretS":{"KEY":"api-key"}}`, len(source), true, false},
		{"unicode folded spelling", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","ſecretſ":{"KEY":"api-key"}}`, len(source), true, false},
		{"escaped unicode folded spelling", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","\u017fecrets":{"KEY":"api-key"}}`, len(source), true, false},
		{"noncanonical null", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","Secrets":null}`, len(source), false, false},
		{"noncanonical empty", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","Secrets":{}}`, len(source), false, false},
		{"case null overwrite", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","Secrets":{"KEY":"UPPER"},"secrets":null}`, len(source), true, false},
		{"case empty overwrite", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","Secrets":{"KEY":"UPPER"},"secrets":{}}`, len(source), true, false},
		{"reverse case null overwrite", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":"api-key"},"Secrets":null}`, len(source), true, false},
		{"reverse case empty overwrite", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":"api-key"},"Secrets":{}}`, len(source), true, false},
		{"canonical null overwrite", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":"api-key"},"secrets":null}`, len(source), true, false},
		{"canonical empty overwrite", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":"api-key"},"secrets":{}}`, len(source), true, false},
		{"escaped duplicate", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":"api-key"},"\u0073ecrets":null}`, len(source), true, false},
		{"escaped duplicate first", `{"\u0073ecrets":null,"secrets":{"KEY":"api-key"},"$source":"TEST_ONLY_SOURCE 世界","language":"python"}`, len(source), true, false},
		{"escaped case duplicate", `{"secrets":{},"\u0053ecrets":{"KEY":"UPPER"},"$source":"TEST_ONLY_SOURCE 世界","language":"python"}`, len(source), true, false},
		{"duplicate before source", `{"secrets":{"KEY":"api-key"},"secrets":{},"$source":"TEST_ONLY_SOURCE 世界","language":"python"}`, len(source), true, false},
		{"empty duplicates still invalid", `{"secrets":null,"secrets":{},"$source":"TEST_ONLY_SOURCE 世界","language":"python"}`, len(source), false, false},
		{"malformed refs array", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":[]}`, len(source), true, false},
		{"malformed refs null target", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":null}}`, len(source), true, false},
		{"malformed refs number", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":1}}`, len(source), true, false},
		{"malformed refs escaped duplicate", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":"a","\u004bEY":"b"}}`, len(source), true, false},
		{"malformed refs truncated", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":"TEST_ONLY_RAW`, len(source), true, false},
		{"malformed noncanonical truncated", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","Secrets":{"KEY":"TEST_ONLY_RAW`, len(source), true, false},
		{"decode type error", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","timeout":"TEST_ONLY_RAW","secrets":{"KEY":"api-key"}}`, len(source), true, false},
		{"duplicate source keeps last bytes", `{"$source":"short","$source":"TEST_ONLY_SOURCE 世界","language":"python","Secrets":{"KEY":"UPPER"}}`, len(source), true, false},
		{"source aliases use map order", `{"$source":"TEST_ONLY_SOURCE 世界","$SOURCE":"short","language":"python","Secrets":{"KEY":"UPPER"}}`, len(source), true, false},
		{"source null alias preserves string", `{"$SOURCE":"TEST_ONLY_SOURCE 世界","$source":null,"language":"python","Secrets":{"KEY":"UPPER"}}`, len(source), true, false},
		{"trailing object", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":"api-key"}} {}`, len(source), true, false},
		{"trailing null", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":"api-key"}} null`, len(source), true, false},
		{"trailing garbage", `{"$source":"TEST_ONLY_SOURCE 世界","language":"python","secrets":{"KEY":"api-key"}} TEST_ONLY_RAW`, len(source), true, false},
		{"source missing", `{"language":"python","secrets":{"KEY":"api-key"}}`, -1, true, false},
		{"source null", `{"$source":null,"language":"python","secrets":{"KEY":"api-key"}}`, -1, true, false},
		{"source empty", `{"$source":"","language":"python","secrets":{"KEY":"api-key"}}`, 0, true, false},
		{"source invalid type", `{"$source":42,"language":"python","secrets":{"KEY":"api-key"}}`, -1, true, false},
		{"source incomplete", `{"secrets":{"KEY":"api-key"},"$source":"TEST_ONLY_RAW`, -1, true, false},
		{"source incomplete overwrite", `{"secrets":{"KEY":"api-key"},"$source":"TEST_ONLY_SOURCE 世界","$source":"TEST_ONLY_RAW`, -1, true, false},
		{"language missing", `{"code":"TEST_ONLY_SOURCE 世界","secrets":{"KEY":"api-key"}}`, len(source), true, true},
		{"language empty", `{"code":"TEST_ONLY_SOURCE 世界","language":"","secrets":{"KEY":"api-key"}}`, len(source), true, true},
	}
	for _, tc := range cases {
		for _, path := range []string{"/exec/shell", "/exec/code"} {
			if tc.codeOnly && path != "/exec/code" {
				continue
			}
			t.Run(tc.name+path, func(t *testing.T) {
				var logs bytes.Buffer
				runner := &optionsCodeRunner{}
				handler, sourceField := makeShellHandler(&runner.optionsRunner), "command"
				if path == "/exec/code" {
					handler, sourceField = makeCodeHandler(runner), "code"
				}
				body := strings.ReplaceAll(tc.body, "$source", sourceField)
				body = strings.ReplaceAll(body, "$SOURCE", strings.ToUpper(sourceField))
				w := httptest.NewRecorder()
				auditedHandler(path, handler, &logs).ServeHTTP(w, auditTestRequest("POST", path, strings.NewReader(body)))
				var response map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if w.Code != http.StatusBadRequest || response["error_type"] != "invalid_argument" || runner.calls != 0 {
					t.Fatalf("status=%d response=%v calls=%d", w.Code, response, runner.calls)
				}
				event := oneAuditEvent(t, &logs)
				if event.Outcome != audit.Failure || event.ErrorType != "invalid_argument" || event.InputPreview != "" || event.InputSHA256 != "" {
					t.Fatalf("unsafe failure audit: %+v", event)
				}
				if tc.wantBytes < 0 {
					if event.InputBytes != nil {
						t.Fatalf("fabricated source bytes: %d", *event.InputBytes)
					}
				} else if event.InputBytes == nil || *event.InputBytes != tc.wantBytes {
					t.Fatalf("source bytes=%v, want %d", event.InputBytes, tc.wantBytes)
				}
				if got := event.Details["secret_sensitive"] == true; got != tc.sensitive {
					t.Fatalf("sensitivity=%v, want %v", got, tc.sensitive)
				}
				for _, forbidden := range []string{source, "UPPER", "api-key", "TEST_ONLY_RAW", "input_preview", "input_sha256", "raw_body"} {
					if strings.Contains(logs.String()+w.Body.String(), forbidden) {
						t.Fatalf("response/audit leaked %q", forbidden)
					}
				}
			})
		}
	}
}

func TestSecretsExecSensitiveFailureClassification(t *testing.T) {
	for _, execErr := range []error{errors.New("TEST_ONLY_INTERNAL_SOURCE_OR_VALUE"), context.Canceled, context.DeadlineExceeded} {
		for _, path := range []string{"/exec/shell", "/exec/code"} {
			t.Run(path+execErr.Error(), func(t *testing.T) {
				var logs bytes.Buffer
				runner := &optionsCodeRunner{optionsRunner{err: execErr}}
				handler := makeShellHandler(&runner.optionsRunner)
				body := `{"command":"TEST_ONLY_SOURCE","secrets":{"KEY":"api-key"}}`
				if path == "/exec/code" {
					handler = makeCodeHandler(runner)
					body = `{"language":"python","code":"TEST_ONLY_SOURCE","secrets":{"KEY":"api-key"}}`
				}
				w := httptest.NewRecorder()
				auditedHandler(path, handler, &logs).ServeHTTP(w, auditTestRequest("POST", path, strings.NewReader(body)))
				if w.Code != http.StatusInternalServerError || strings.TrimSpace(w.Body.String()) != `{"error":"internal error","error_type":"internal_error"}` || runner.calls != 1 {
					t.Fatalf("status=%d response=%s calls=%d", w.Code, w.Body.String(), runner.calls)
				}
				event := oneAuditEvent(t, &logs)
				if event.ErrorType != "internal_error" || event.Outcome != audit.Failure || event.InputPreview != "" || event.InputSHA256 != "" || event.InputBytes == nil || *event.InputBytes != len("TEST_ONLY_SOURCE") || event.Details["secret_sensitive"] != true {
					t.Fatalf("unsafe failure audit: %+v", event)
				}
				assertAuditExcludes(t, &logs, "TEST_ONLY_SOURCE", "TEST_ONLY_INTERNAL_SOURCE_OR_VALUE", "api-key", "input_sha256", "input_preview")
			})
		}
	}
}

func TestSecretsCapabilitiesRequireValidatedServiceAndResolvers(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		service, executors                    bool
		notReady, shellResolver, codeResolver bool
		want                                  [3]bool
	}{
		{name: "nil service", executors: true, shellResolver: true, codeResolver: true},
		{name: "unready service", service: true, notReady: true, executors: true, shellResolver: true, codeResolver: true},
		{name: "validated service without executors", service: true, want: [3]bool{true, false, false}},
		{name: "executors without resolvers", service: true, executors: true, want: [3]bool{true, false, false}},
		{name: "shell resolver only", service: true, executors: true, shellResolver: true, want: [3]bool{true, true, false}},
		{name: "code resolver only", service: true, executors: true, codeResolver: true, want: [3]bool{true, false, true}},
		{name: "both resolvers", service: true, executors: true, shellResolver: true, codeResolver: true, want: [3]bool{true, true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var service *secrets.Service
			if tc.notReady {
				service = &secrets.Service{}
				if service.IsReady() {
					t.Fatal("uninitialized service is ready")
				}
			} else if tc.service {
				service = testSecretsService(t)
				if !service.IsReady() {
					t.Fatal("initialized SQLite/key service is not ready")
				}
			}
			var shell *executor.ShellExecutor
			var code *executor.CodeExecutor
			var detector *executor.LanguageDetector
			if tc.executors {
				shell, code, detector = buildDeps(t)
				resolver := service
				if (tc.shellResolver || tc.codeResolver) && !resolver.IsReady() {
					// Valid resolvers alone must not advertise an absent management service.
					resolver = testSecretsService(t)
				}
				if tc.shellResolver {
					shell.SetSecretsResolver(resolver)
				}
				if tc.codeResolver {
					code.SetSecretsResolver(resolver)
				}
			}
			srv := httptest.NewServer(NewRouter(shell, code, detector, nil, "test-only-token", "local", nil, nil, service))
			defer srv.Close()
			req, err := http.NewRequest(http.MethodGet, srv.URL+"/capabilities", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer test-only-token")
			response, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("capabilities status %d", response.StatusCode)
			}
			var caps struct {
				Features map[string]map[string]bool `json:"features"`
			}
			if err := json.NewDecoder(response.Body).Decode(&caps); err != nil {
				t.Fatal(err)
			}
			for i, key := range []string{"secrets", "shell.secrets", "code.secrets"} {
				state, exists := caps.Features[key]
				supported, hasSupported := state["supported"]
				enabled, hasEnabled := state["enabled"]
				if !exists || len(state) != 2 || !hasSupported || !hasEnabled || supported != tc.want[i] || enabled != tc.want[i] {
					t.Fatalf("%s = %v, want supported=enabled=%v", key, state, tc.want[i])
				}
			}
		})
	}
}

func TestSecretsCapabilityKeysRemainOptional(t *testing.T) {
	caps := buildCapabilities(capabilityInputs{mode: "local", serverVersion: "test", shellEnabled: true, codeEnabled: true, secretsReady: true, shellSecrets: true, codeSecrets: true})
	for _, key := range []string{"secrets", "shell.secrets", "code.secrets"} {
		if !caps.Features[key].Enabled {
			t.Fatal("ready chain not advertised")
		}
		delete(caps.Features, key)
	}
	if err := caps.Validate(); err != nil {
		t.Fatal("new keys became required")
	}
	caps = buildCapabilities(capabilityInputs{mode: "local", serverVersion: "test", shellEnabled: true, secretsReady: true})
	if caps.Features["shell.secrets"].Enabled {
		t.Fatal("unwired executor advertised injection")
	}
}
