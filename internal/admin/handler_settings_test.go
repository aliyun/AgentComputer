package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"
)

func newAdminSettings(t *testing.T, cfg *config.Config, runtime settings.Runtime) (*AdminHandler, *storage.DB) {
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
	location := settings.Location{DatabasePath: filepath.Join(root, "data", "agentcomputer.db"), KeyPath: filepath.Join(root, "keys", "secrets.key")}
	location.Inject(cfg)
	if cfg.DockerExecution.TemplateID == "" {
		if err := config.InitializeOfficialComputer(&cfg.DockerExecution); err != nil {
			t.Fatal(err)
		}
	}
	if err := secrets.InitializeWithOptions(location.DatabasePath, location.KeyPath, false, secrets.InitializeOptions{
		AdditionalMigrations: []storage.Migration{settings.InitialMigration(cfg, "admin-test-owner", "test")},
	}); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(location.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	service, err := settings.New(ctx, db, location)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	if err := service.Activate(ctx, cfg, runtime); err != nil {
		t.Fatal(err)
	}
	secretService, err := secrets.New(db, location.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	h := NewAdminHandler(config.NewStore(cfg), nil, nil)
	h.SetSecrets(secretService)
	h.SetSettings(service, nil)
	return h, db
}

func settingsResponse[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	var out T
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("expected Settings status %d with no-store, got %d: %s", status, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid Settings response: %v", err)
	}
	return out
}

func expectSettingsProblem(t *testing.T, w *httptest.ResponseRecorder, status int, kind string) settingsErrorDTO {
	t.Helper()
	out := settingsResponse[struct{ Error settingsErrorDTO }](t, w, status).Error
	if out.Type != kind || out.Message == "" {
		t.Fatalf("expected %q Settings error, got %+v", kind, out)
	}
	return out
}

func TestAdminModePreviewAndAllApplyEntrypointsListBlockingMCP(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	cfg.MCPServers = map[string]config.MCPServerCfg{"browser": {Transport: "stdio", Command: "fixture-browser", Env: map[string]string{"PRIVATE_VALUE": "fixture-private-value"}, Modes: config.MCPModes{config.ExecModeDocker}}}
	h, db := newAdminSettings(t, cfg, nil)
	router, output, cookie := auditedAdmin(t, h, "token")
	request := func(method, path, body string) *httptest.ResponseRecorder {
		return adminAuditRequest(router, method, settingsRoute+path, body, cookie)
	}
	const draft = `"base_revision":1,"scope":"mode","changes":{"mode":"local"},"apply":true`
	plan := settingsResponse[settings.Plan](t, request("POST", "/preview", "{"+draft+"}"), 200)
	if len(plan.Groups) != 1 || len(plan.Groups[0].BlockingMCP) != 1 || plan.Groups[0].BlockingMCP[0] != (settings.MCPModeBlocker{Server: "browser", Reason: "enabled"}) {
		t.Fatal(plan)
	}
	blocked := request("PATCH", "", fmt.Sprintf(`{%s,"confirmation":%q,"idempotency_key":"blocked-mode"}`, draft, plan.Confirmation))
	problem := expectSettingsProblem(t, blocked, 409, "mcp_mode_blocked")
	if problem.Field != "mode" || len(problem.BlockingMCP) != 1 || problem.BlockingMCP[0].Server != "browser" {
		t.Fatal(problem)
	}
	var revisions, operations int
	if err := db.Read(context.Background(), func(tx *sql.Tx) error {
		if err := tx.QueryRow("SELECT count(*) FROM settings_revisions").Scan(&revisions); err != nil {
			return err
		}
		return tx.QueryRow("SELECT count(*) FROM settings_operations").Scan(&operations)
	}); err != nil || revisions != 1 || operations != 0 {
		t.Fatal("blocked apply wrote records", revisions, operations, err)
	}
	saved := request("PATCH", "", `{"base_revision":1,"scope":"mode","changes":{"mode":"local"},"apply":false,"idempotency_key":"saved-mode"}`)
	settingsResponse[settings.Operation](t, saved, 200)
	for _, scope := range []string{"", "mode"} {
		preview := settingsResponse[settings.Plan](t, request("POST", "/preview", fmt.Sprintf(`{"scope":"apply","base_revision":2,"apply_scope":%q}`, scope)), 200)
		w := request("POST", "/apply", fmt.Sprintf(`{"revision":2,"apply_scope":%q,"confirmation":%q,"idempotency_key":%q}`, scope, preview.Confirmation, "blocked-saved-"+scope))
		problem := expectSettingsProblem(t, w, 409, "mcp_mode_blocked")
		if len(problem.BlockingMCP) != 1 || problem.BlockingMCP[0].Reason != "enabled" {
			t.Fatal(problem)
		}
		assertAdminSecretsAbsent(t, w.Body.String(), "fixture-private-value", cfg.Storage.DatabasePath, cfg.Secrets.KeyPath)
	}
	assertAdminSecretsAbsent(t, blocked.Body.String()+output.String(), "fixture-private-value", cfg.Storage.DatabasePath, cfg.Secrets.KeyPath)
}

func TestAdminSettingsRoutesSessionAndOrigin(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Auth.AdminOrigin = "https://admin.example.test"
	h, _ := newAdminSettings(t, cfg, nil)
	router, output, cookie := auditedAdmin(t, h, "token")
	const id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "", ""}, {"GET", "/defaults?scope=computer", ""},
		{"GET", "/operations/" + id, ""}, {"POST", "/preview", `{}`},
		{"PATCH", "", `{}`}, {"POST", "/apply", `{}`}, {"POST", "/operations/" + id + "/cancel", `{}`},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			request := func(session *http.Cookie, origins []string) *httptest.ResponseRecorder {
				return adminOriginRequest(router, tc.method, settingsRoute+tc.path, tc.body, origins, session, false, "https", "")
			}
			expectSettingsProblem(t, request(nil, []string{cfg.Auth.AdminOrigin}), 401, "unauthenticated")
			if tc.method != http.MethodGet {
				for _, origins := range [][]string{nil, {"https://attacker.test"}, {"http://backend.internal:8080"}, {cfg.Auth.AdminOrigin, cfg.Auth.AdminOrigin}, {cfg.Auth.AdminOrigin + "/"}} {
					expectSettingsProblem(t, request(cookie, origins), 403, "forbidden")
				}
			}
		})
	}
	w := adminOriginRequest(router, "GET", settingsRoute, "", nil, cookie, false, "https", "")
	view := settingsResponse[settings.View](t, w, 200)
	if view.Revision != 1 || !view.StorageReady || view.BootID == "" || view.Generation == 0 || len(view.Fields) == 0 {
		t.Fatalf("incomplete initial Settings view: %+v", view)
	}
	for _, private := range []string{cfg.Storage.DatabasePath, cfg.Secrets.KeyPath} {
		assertAdminSecretsAbsent(t, w.Body.String()+output.String(), private)
	}
	for _, tc := range []struct {
		method, path, errorType string
		status                  int
	}{{"GET", "/private-path", "not_found", 404}, {"PUT", "", "method_not_allowed", 405}} {
		w := adminOriginRequest(router, tc.method, settingsRoute+tc.path, "", []string{cfg.Auth.AdminOrigin}, cookie, false, "https", "")
		expectSettingsProblem(t, w, tc.status, tc.errorType)
	}
}

func TestAdminSettingsSensitiveValuesStayOutOfPlansReceiptsAndAudit(t *testing.T) {
	const secretValue = "test-only-independent-secret-value"
	const envKey = "TEST_ONLY_COMPUTER_ENV"
	const envValue = "test-only-editable-env-value"
	const tokenValue = "test-only-persistent-auth-token"
	cfg := config.DefaultConfig()
	cfg.Auth.Token = tokenValue
	h, db := newAdminSettings(t, cfg, nil)
	router, output, cookie := auditedAdmin(t, h, "token")
	request := func(method, path, body string) *httptest.ResponseRecorder {
		return adminAuditRequest(router, method, settingsRoute+path, body, cookie)
	}
	created := adminAuditRequest(router, "POST", "/admin/api/secrets", fmt.Sprintf(`{"name":"independent-secret","value":%q}`, secretValue), cookie)
	settingsResponse[json.RawMessage](t, created, 201)
	etag := created.Header().Get("ETag")
	key, err := os.ReadFile(cfg.Secrets.KeyPath)
	if err != nil {
		t.Fatal("could not read the fixture key")
	}
	ciphertext := func() string {
		t.Helper()
		var sealed string
		if err := db.Read(context.Background(), func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT hex(nonce)||hex(ciphertext) FROM secrets WHERE name=?", "independent-secret").Scan(&sealed)
		}); err != nil {
			t.Fatal("could not inspect the fixture Secret")
		}
		return sealed
	}
	sealed := ciphertext()
	private := []string{secretValue, tokenValue, string(key), fmt.Sprintf("%x", key), sealed, cfg.Storage.DatabasePath, cfg.Secrets.KeyPath}
	const draft = `"base_revision":1,"scope":"computer","changes":{"docker_execution.env":{"TEST_ONLY_COMPUTER_ENV":"test-only-editable-env-value"}},"apply":false`
	preview := request("POST", "/preview", "{"+draft+"}")
	plan := settingsResponse[settings.Plan](t, preview, 200)
	if len(plan.Changes) != 1 || plan.Changes[0].Path != "docker_execution.env" || !plan.Changes[0].Sensitive {
		t.Fatal("the env difference lost its sensitive field classification")
	}
	body := fmt.Sprintf(`{%s,"idempotency_key":"sensitive-settings-save","confirmation":%q}`, draft, plan.Confirmation)
	saved := request("PATCH", "", body)
	op := settingsResponse[settings.Operation](t, saved, 200)
	if op.TargetRevision != 2 {
		t.Fatal("the save did not produce the expected Settings revision")
	}
	receipt := request("GET", "/operations/"+op.ID, "")
	settingsResponse[settings.Operation](t, receipt, 200)
	restore := request("POST", "/preview", `{"scope":"restore","base_revision":2,"source_revision":1}`)
	settingsResponse[settings.Plan](t, restore, 200)
	invalid := request("POST", "/preview", fmt.Sprintf(`{"scope":"computer","base_revision":2,"changes":{"docker_execution.env":%q}}`, envValue))
	expectSettingsProblem(t, invalid, 422, "invalid_settings")
	for _, response := range []*httptest.ResponseRecorder{preview, saved, receipt, restore, invalid} {
		assertAdminSecretsAbsent(t, response.Body.String(), append(private, envKey, envValue)...)
	}
	viewResponse := request("GET", "", "")
	view := settingsResponse[settings.View](t, viewResponse, 200)
	var desired struct {
		Computer struct {
			Env map[string]string `json:"env"`
		} `json:"docker_execution"`
	}
	if json.Unmarshal(view.Desired, &desired) != nil || desired.Computer.Env[envKey] != envValue {
		t.Fatal("the authenticated editor lost its ordinary env value")
	}
	assertAdminSecretsAbsent(t, viewResponse.Body.String(), private...)
	var snapshot string
	if err := db.Read(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT config_json FROM settings_revisions WHERE revision=?", op.TargetRevision).Scan(&snapshot)
	}); err != nil {
		t.Fatal("could not inspect the saved Settings snapshot")
	}
	assertAdminSecretsAbsent(t, snapshot, private...)
	if !strings.Contains(snapshot, envValue) {
		t.Fatal("ordinary env was not preserved in the private Settings snapshot")
	}
	metadata := adminAuditRequest(router, "GET", "/admin/api/secrets/independent-secret", "", cookie)
	settingsResponse[json.RawMessage](t, metadata, 200)
	if etag == "" || metadata.Header().Get("ETag") != etag || ciphertext() != sealed {
		t.Fatal("Settings changed the independent Secret version or ciphertext")
	}
	assertAdminSecretsAbsent(t, output.String(), append(private, envKey, envValue)...)
}

func TestAdminSettingsMCPReconnectUsesAuditedOperationProtocol(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Auth.AdminOrigin = "https://admin.example.test"
	cfg.MCPServers = map[string]config.MCPServerCfg{"example": {Transport: "stdio", Command: "do-not-log-command"}}
	h, _ := newAdminSettings(t, cfg, nil)
	reconnectCalls := 0
	h.settings.SetMCPReconnectHooks(settings.MCPReconnectHooks{
		Context: context.Background(), Gate: inflight.New(), DrainBudget: time.Second,
		Inspect: func(string) (uint64, int, bool) { reconnectCalls++; return 5, 0, true },
		Reconnect: func(context.Context, string, uint64, int, func(mcpclient.RetirementEvidence) error) (func(), error) {
			return nil, settings.ErrDrainTimeout
		},
	})
	router, output, cookie := auditedAdmin(t, h, "token")
	const route = settingsRoute + "/mcp/reconnect"
	const target = `{"base_revision":1,"server":"example"}`
	origins := []string{cfg.Auth.AdminOrigin}
	post := func(path, body string, origin []string, session *http.Cookie) *httptest.ResponseRecorder {
		return adminOriginRequest(router, http.MethodPost, path, body, origin, session, false, "https", "")
	}
	for _, path := range []string{route, route + "/preview"} {
		expectSettingsProblem(t, post(path, target, origins, nil), 401, "unauthenticated")
		expectSettingsProblem(t, post(path, target, []string{"https://wrong.example.test"}, cookie), 403, "forbidden")
		expectSettingsProblem(t, post(path, `{"base_revision":1,"server":"example","changes":{}}`, origins, cookie), 400, "invalid_argument")
	}
	expectSettingsProblem(t, post("/admin/api/mcp/example/reconnect", "", origins, cookie), 410, "settings_route_retired")
	view, err := h.settings.View(context.Background())
	if err != nil || view.Revision != 1 || view.Operation != nil || reconnectCalls != 0 {
		t.Fatal("retired reconnect accessed runtime hooks or created a Settings operation")
	}
	plan := settingsResponse[settings.Plan](t, post(route+"/preview", target, origins, cookie), 200)
	req := settings.MCPReconnectRequest{MCPReconnectTarget: settings.MCPReconnectTarget{BaseRevision: 1, Server: "example"}, IdempotencyKey: "reconnect-key-never-log"}
	body, _ := json.Marshal(req)
	expectSettingsProblem(t, post(route, string(body), origins, cookie), 409, "preview_expired")
	req.Confirmation = plan.Confirmation
	body, _ = json.Marshal(req)
	output.Reset()
	accepted := settingsResponse[settings.Operation](t, post(route, string(body), origins, cookie), 202)
	if accepted.MCPReconnect == nil || accepted.MCPReconnect.Server != "example" || accepted.TargetRevision != 1 {
		t.Fatalf("invalid operation receipt: %+v", accepted)
	}
	deadline := time.Now().Add(time.Second)
	for {
		w := adminOriginRequest(router, http.MethodGet, settingsRoute+"/operations/"+accepted.ID, "", nil, cookie, false, "https", "")
		stored := settingsResponse[settings.Operation](t, w, 200)
		if stored.Status == "timed_out" && stored.MCPReconnect.ErrorType == "drain_timeout" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("did not read terminal reconnect result: %+v", stored)
		}
		time.Sleep(time.Millisecond)
	}
	events := readAdminEvents(t, output)
	first, last := events[0], events[len(events)-1]
	if first.Action != "admin.settings.mcp_reconnect" || first.Outcome != audit.Accepted ||
		!strings.Contains(first.Resource["path"], accepted.ID) || !strings.Contains(first.Resource["path"], "revision=1") ||
		last.Action != "admin.settings.operation" || last.Details["status"] != "timed_out" || !strings.Contains(last.Resource["path"], "scope=mcp_reconnect") {
		t.Fatalf("missing reconnect audit metadata: %+v", events)
	}
	assertAdminSecretsAbsent(t, output.String(), req.IdempotencyKey, req.Confirmation, "do-not-log-command")
}

func TestAdminSettingsExecutionDiagnostics(t *testing.T) {
	cfg := config.DefaultConfig()
	h, _ := newAdminSettings(t, cfg, nil)
	calls := 0
	h.SetExecutionDiagnostics(func(context.Context) ExecutionDiagnostics {
		calls++
		return ExecutionDiagnostics{
			ModeSupport: map[string]settings.ModeSupport{
				config.ExecModeDocker:          {Reason: "docker_unavailable"},
				config.ExecModeLocalRestricted: {Supported: true},
				config.ExecModeLocal:           {Supported: true},
			},
			HostIdentity: "uid=1000 gid=1001", Interpreters: map[string]string{}, BwrapAvailable: true,
			ExecutionSpecsDiagnostics: &ExecutionSpecsDiagnostics{
				Enabled: true, Residue: calls, Occupied: calls, Maximum: 3, UnavailableReason: "cleanup_unresolved",
			},
		}
	})
	router, output, cookie := auditedAdmin(t, h, "token")
	w := adminAuditRequest(router, http.MethodGet, settingsRoute, "", nil)
	expectSettingsProblem(t, w, 401, "unauthenticated")
	if calls != 0 || strings.Contains(w.Body.String(), "host_identity") {
		t.Fatal("unauthenticated request accessed execution diagnostics")
	}
	for i := 1; i <= 2; i++ {
		w = adminAuditRequest(router, http.MethodGet, settingsRoute, "", cookie)
		view := settingsResponse[settingsViewDTO](t, w, 200)
		if view.Revision != 1 || view.Runtime == nil || view.Runtime.ExecutionSpecsDiagnostics == nil {
			t.Fatalf("incomplete Settings response: %s", w.Body)
		}
		rt := view.Runtime
		if len(rt.ModeSupport) != 3 || rt.ModeSupport[config.ExecModeDocker].Supported || rt.ModeSupport[config.ExecModeDocker].Reason != "docker_unavailable" || !rt.ModeSupport[config.ExecModeLocalRestricted].Supported || !rt.ModeSupport[config.ExecModeLocal].Supported {
			t.Fatal("mode support protocol did not preserve independent capability state", rt.ModeSupport)
		}
		if rt.HostIdentity != "uid=1000 gid=1001" || rt.Interpreters == nil || rt.ConfineAvailable || !rt.BwrapAvailable || !rt.Enabled || rt.Available || rt.Occupied != i || rt.Active != 0 || rt.Residue != i || rt.Maximum != 3 || rt.UnavailableReason != "cleanup_unresolved" {
			t.Fatalf("incorrect execution diagnostics: %s", w.Body)
		}
		if !strings.Contains(w.Body.String(), `"execution_specs_active":0`) {
			t.Fatal("zero active count must be serialized")
		}
		assertAdminSecretsAbsent(t, w.Body.String(), cfg.Storage.DatabasePath, cfg.Secrets.KeyPath)
		assertAdminSecretsAbsent(t, output.String(), cfg.Storage.DatabasePath, cfg.Secrets.KeyPath, "uid=1000 gid=1001")
	}
}

func TestAdminSettingsModeSupportErrorReasonsAreAllowlisted(t *testing.T) {
	for _, reason := range []string{"docker_unavailable", "bwrap_version_unsupported", "isolation_probe_failed", "/private/daemon-error"} {
		w := httptest.NewRecorder()
		settingsServiceError(w, httptest.NewRequest(http.MethodPost, settingsRoute+"/preview", nil),
			&settings.Error{Status: 422, Type: "mode_unavailable", Field: "mode", Reason: reason, Message: "The selected mode is unavailable."})
		problem := expectSettingsProblem(t, w, 422, "mode_unavailable")
		if problem.Field != "mode" || (reason == "/private/daemon-error" && problem.Reason != "") || (reason != "/private/daemon-error" && problem.Reason != reason) {
			t.Fatalf("incorrect public reason: %+v", problem)
		}
		assertAdminSecretsAbsent(t, w.Body.String(), "/private/daemon-error")
	}
}

func TestAdminSettingsStrictBodiesAndSafeErrors(t *testing.T) {
	h, db := newAdminSettings(t, config.DefaultConfig(), nil)
	h.SetSettings(h.settings, func(string) (map[string]json.RawMessage, error) {
		return nil, errors.New("private-sql-error-never-echo")
	})
	router, output, cookie := auditedAdmin(t, h, "token")
	request := func(method, path, body string) *httptest.ResponseRecorder {
		return adminAuditRequest(router, method, settingsRoute+path, body, cookie)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/preview", ""}, {"POST", "/preview", `null`}, {"PATCH", "", `[]`},
		{"POST", "/preview", `{"private-top-level-key":true}`}, {"PATCH", "", `{} {}`},
		{"POST", "/preview", `{"scope":"mcp","servers":{"known":{"private-nested-key":1}}}`},
		{"POST", "/apply", `{"revision":1,"private-apply-key":true}`},
		{"POST", "/operations/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/cancel", `{"private-cancel-key":true}`},
		{"POST", "/operations/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/cancel", `{} true`},
	} {
		w := request(tc.method, tc.path, tc.body)
		expectSettingsProblem(t, w, 400, "invalid_argument")
		if strings.Contains(w.Body.String(), "private-") {
			t.Fatal("decoder error exposed a request key")
		}
	}
	w := request("POST", "/preview", `{}`+strings.Repeat(" ", settings.MaxPayloadBytes))
	expectSettingsProblem(t, w, 413, "request_too_large")
	w = request("POST", "/preview", `{"scope":"apply","base_revision":1,"changes":{"mode":"docker"}}`)
	expectSettingsProblem(t, w, 422, "invalid_scope")
	w = request("POST", "/preview", `{"scope":"computer","base_revision":1,"apply_scope":"computer"}`)
	expectSettingsProblem(t, w, 422, "invalid_scope")
	w = request("PATCH", "", `{"scope":"computer","base_revision":1,"apply_scope":"computer","idempotency_key":"safe-key"}`)
	expectSettingsProblem(t, w, 422, "invalid_scope")
	w = request("POST", "/apply", `{"revision":1,"apply_scope":"private-scope","idempotency_key":"safe-key"}`)
	expectSettingsProblem(t, w, 422, "invalid_scope")
	w = request("POST", "/preview", `{"scope":"system","base_revision":1,"changes":{"auth.admin_origin":null}}`)
	if problem := expectSettingsProblem(t, w, 422, "invalid_field"); problem.Field != "auth.admin_origin" {
		t.Fatalf("missing field localization: %+v", problem)
	}
	w = request("POST", "/preview", `{"scope":"system","base_revision":1,"changes":{"private-unknown-field":42}}`)
	if problem := expectSettingsProblem(t, w, 422, "invalid_field"); problem.Field != "" {
		t.Fatal("unknown field was reflected in the Settings error")
	}
	w = request("GET", "/defaults?scope=private-query", "")
	expectSettingsProblem(t, w, 422, "invalid_scope")
	w = request("GET", "/defaults?scope=system", "")
	expectSettingsProblem(t, w, 503, "settings_unavailable")
	assertAdminSecretsAbsent(t, w.Body.String()+output.String(), "private-sql-error-never-echo", "private-top-level-key", "private-nested-key", "private-unknown-field", "private-query")
	db.FailClosed()
	w = request("PATCH", "", `{"scope":"mode","base_revision":1,"changes":{"mode":"docker"},"idempotency_key":"still-safe"}`)
	expectSettingsProblem(t, w, 503, "settings_unavailable")
}

func TestAdminSettingsCommitFailureClosesSharedSecretsStorage(t *testing.T) {
	ctx := t.Context()
	cfg := config.DefaultConfig()
	h, db := newAdminSettings(t, cfg, nil)
	router, output, cookie := auditedAdmin(t, h, "token")
	request := func(method, path, body string) *httptest.ResponseRecorder {
		return adminAuditRequest(router, method, path, body, cookie)
	}
	const secretPath = "/admin/api/secrets/shared-key"
	created := request("POST", "/admin/api/secrets", `{"name":"shared-key","value":"TEST_ONLY_SHARED_STORAGE"}`)
	if created.Code != 201 || created.Header().Get("ETag") == "" {
		t.Fatalf("initial Secret create: %d %s", created.Code, created.Body)
	}
	const saved = `{"scope":"system","base_revision":1,"changes":{"log_file":"/test-shared-storage.log"},"idempotency_key":"committed-settings"}`
	committed := settingsResponse[settings.Operation](t, request("PATCH", settingsRoute, saved), 200)
	if err := db.Write(ctx, func(conn *sql.Conn) error {
		// A deferred constraint fails the real Settings COMMIT, not its insert.
		_, err := conn.ExecContext(ctx, `CREATE TABLE test_commit_fault (
			revision INTEGER REFERENCES settings_revisions(revision) DEFERRABLE INITIALLY DEFERRED
		); CREATE TRIGGER test_settings_commit_fault AFTER INSERT ON settings_revisions
		BEGIN INSERT INTO test_commit_fault VALUES(-1); END;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const failed = `{"scope":"tools","base_revision":2,"changes":{"disabled_tools":["test_tool"]},"idempotency_key":"failed-settings","apply":true}`
	expectSettingsProblem(t, request("PATCH", settingsRoute, failed), 503, "settings_unavailable")
	if db.IsReady() || h.settings.Desired().LogFile != "/test-shared-storage.log" || h.settings.Effective().LogFile != cfg.LogFile ||
		len(h.settings.Desired().DisabledTools) != len(cfg.DisabledTools) || len(h.settings.Effective().DisabledTools) != len(cfg.DisabledTools) {
		t.Fatal("failed commit left storage ready or changed a published snapshot")
	}
	unavailable := settingsResponse[settings.View](t, request("GET", settingsRoute, ""), 200)
	if unavailable.StorageReady || unavailable.Revision != committed.TargetRevision || unavailable.Effective == nil {
		t.Fatalf("management view lost the unavailable storage state or running baseline: %+v", unavailable)
	}
	expectSettingsProblem(t, request("GET", settingsRoute+"/operations/"+committed.ID, ""), 503, "settings_unavailable")
	for _, w := range []*httptest.ResponseRecorder{
		request("GET", secretPath, ""),
		request("POST", "/admin/api/secrets", `{"name":"blocked-key","value":"TEST_ONLY_BLOCKED_STORAGE"}`),
	} {
		if w.Code != 503 {
			t.Fatalf("Secrets did not fail closed: %d %s", w.Code, w.Body)
		}
		assertAdminSecretsAbsent(t, w.Body.String()+output.String(), "TEST_ONLY_SHARED_STORAGE", "TEST_ONLY_BLOCKED_STORAGE", "test_commit_fault")
	}

	h.settings.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := storage.Open(cfg.Storage.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.Write(ctx, func(conn *sql.Conn) error {
		var count int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings_operations WHERE idempotency_key='failed-settings'`).Scan(&count); err != nil || count != 0 {
			return fmt.Errorf("failed transaction left %d operation records: %w", count, err)
		}
		_, err := conn.ExecContext(ctx, `DROP TRIGGER test_settings_commit_fault; DROP TABLE test_commit_fault;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	loc := settings.Location{DatabasePath: cfg.Storage.DatabasePath, KeyPath: cfg.Secrets.KeyPath}
	svc, err := settings.New(ctx, reopened, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	boot, err := svc.StartupConfig(ctx)
	if err != nil || boot.LogFile != cfg.LogFile || len(boot.DisabledTools) != len(cfg.DisabledTools) {
		t.Fatalf("reopen lost effective baseline: %v", err)
	}
	if err := svc.Activate(ctx, boot, nil); err != nil {
		t.Fatal(err)
	}
	secretService, err := secrets.New(reopened, cfg.Secrets.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	h.SetSettings(svc, nil)
	h.SetSecrets(secretService)
	router, _, cookie = auditedAdmin(t, h, "token")
	view := settingsResponse[settings.View](t, request("GET", settingsRoute, ""), 200)
	if view.Revision != committed.TargetRevision || !view.StorageReady {
		t.Fatalf("failed transaction changed revision: %+v", view)
	}
	if retry := settingsResponse[settings.Operation](t, request("PATCH", settingsRoute, saved), 200); retry.ID != committed.ID {
		t.Fatal("reopening lost committed idempotency record")
	}
	if w := request("GET", secretPath, ""); w.Code != 200 || w.Header().Get("ETag") != created.Header().Get("ETag") {
		t.Fatalf("reopening changed the existing Secret: %d %s", w.Code, w.Body)
	}
	if w := request("GET", "/admin/api/secrets/blocked-key", ""); w.Code != 404 {
		t.Fatalf("blocked Secret was written: %d %s", w.Code, w.Body)
	}
}

func TestAdminSettingsHistoryRestoreProtocolAndAudit(t *testing.T) {
	cfg := config.DefaultConfig()
	h, _ := newAdminSettings(t, cfg, nil)
	router, output, cookie := auditedAdmin(t, h, "token")
	request := func(method, path, body string) *httptest.ResponseRecorder {
		return adminAuditRequest(router, method, settingsRoute+path, body, cookie)
	}
	settingsResponse[settings.Operation](t, request("PATCH", "", `{"scope":"system","base_revision":1,"changes":{"log_file":"/private-restore-log"},"idempotency_key":"save-log"}`), 200)
	const restore = `{"scope":"restore","base_revision":2,"source_revision":1,"apply":false}`
	for _, body := range []string{
		`{"scope":"restore","base_revision":2,"source_revision":1,"changes":{}}`,
		`{"scope":"restore","base_revision":2,"source_revision":1,"servers":{}}`,
		`{"scope":"restore","base_revision":2,"source_revision":1,"apply":true}`,
	} {
		expectSettingsProblem(t, request("POST", "/preview", body), 422, "invalid_restore_request")
	}
	expectSettingsProblem(t, request("POST", "/preview", `{"scope":"restore","base_revision":2,"source_revision":"1"}`), 400, "invalid_argument")
	expectSettingsProblem(t, request("POST", "/preview", `{"scope":"apply","base_revision":2,"source_revision":1}`), 422, "invalid_source_revision")
	expectSettingsProblem(t, request("GET", "/history", ""), 404, "not_found")
	output.Reset()
	w := request("POST", "/preview", restore)
	plan := settingsResponse[settings.Plan](t, w, 200)
	previewEvent := oneAdminEvent(t, output, w, "admin.settings.preview", audit.Success)
	if plan.SourceRevision != 1 || plan.BaseRevision != 2 || !plan.RequiresConfirmation || !strings.Contains(previewEvent.Resource["path"], "source_revision=1") {
		t.Fatalf("restore preview or audit is missing revision metadata: %+v, %+v", plan, previewEvent)
	}
	assertAdminSecretsAbsent(t, w.Body.String(), cfg.Storage.DatabasePath, cfg.Secrets.KeyPath, "/private-restore-log")
	output.Reset()
	body := strings.TrimSuffix(restore, "}") + fmt.Sprintf(`,"idempotency_key":"private-restore-idempotency","confirmation":%q}`, plan.Confirmation)
	w = request("PATCH", "", body)
	op := settingsResponse[settings.Operation](t, w, 200)
	event := oneAdminEvent(t, output, w, "admin.settings.save", audit.Success)
	for _, want := range []string{"base_revision=2", "source_revision=1", "revision=3", "scope=restore", op.ID} {
		if !strings.Contains(event.Resource["path"], want) {
			t.Fatalf("restore audit is missing %q: %+v", want, event.Resource)
		}
	}
	if !strings.Contains(fmt.Sprint(event.Details["changed_fields"]), "log_file") || op.Plan.SourceRevision != 1 || op.TargetRevision != 3 || op.Status != "pending" {
		t.Fatalf("restore response or audit is incomplete: %+v, %+v", op, event)
	}
	assertAdminSecretsAbsent(t, output.String(), "/private-restore-log", plan.Confirmation, "private-restore-idempotency", cfg.Storage.DatabasePath, cfg.Secrets.KeyPath)
	assertAdminSecretsAbsent(t, w.Body.String(), "/private-restore-log", cfg.Storage.DatabasePath, cfg.Secrets.KeyPath)
}

func TestAdminSettingsScopedDefaults(t *testing.T) {
	h, _ := newAdminSettings(t, config.DefaultConfig(), nil)
	var gotScope string
	h.SetSettings(h.settings, func(scope string) (map[string]json.RawMessage, error) {
		gotScope = scope
		if scope == "mcp" {
			return map[string]json.RawMessage{
				"browser": json.RawMessage(`{"transport":"streamable-http","url":"http://127.0.0.1:8765/mcp","modes":[],"bearer_token_file":"/private-token","storage":{"database_path":"private-database"}}`),
			}, nil
		}
		return map[string]json.RawMessage{
			"docker_execution.ports":      json.RawMessage(`[]`),
			"docker_execution.host_ports": json.RawMessage(`{"playwright_mcp":8931,"cdp":9222,"novnc":6080}`),
			"docker_execution.state_dir":  json.RawMessage(`"private-state"`),
			"storage.database_path":       json.RawMessage(`"private-database"`),
			"auth.token_path":             json.RawMessage(`"private-token"`),
			"filesystem.enabled":          json.RawMessage(`true`),
		}, nil
	})
	router, _, cookie := auditedAdmin(t, h, "token")
	w := adminAuditRequest(router, "GET", settingsRoute+"/defaults?scope=computer", "", cookie)
	out := settingsResponse[map[string]json.RawMessage](t, w, 200)
	if gotScope != "computer" || len(out) != 1 || string(out["docker_execution.host_ports"]) != `{"playwright_mcp":8931,"cdp":9222,"novnc":6080}` {
		t.Fatalf("invalid scoped defaults: %s", w.Body)
	}
	w = adminAuditRequest(router, "GET", settingsRoute+"/defaults?scope=mcp", "", cookie)
	servers := settingsResponse[map[string]map[string]json.RawMessage](t, w, 200)
	server := servers["browser"]
	if gotScope != "mcp" || len(servers) != 1 || len(server) != 3 || string(server["transport"]) != `"streamable-http"` || string(server["modes"]) != `[]` {
		t.Fatalf("invalid MCP defaults: %s", w.Body)
	}
	assertAdminSecretsAbsent(t, w.Body.String(), "bearer_token_file", "private-token", "private-database")
	if view, err := h.settings.View(context.Background()); err != nil || view.Revision != 1 || view.Operation != nil {
		t.Fatalf("defaults modified Settings: %+v, %v", view, err)
	}
}

func TestAdminMCPSettingsValidationReturnsSafeField(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.MCPServers = map[string]config.MCPServerCfg{"provider:region.v1": {Transport: "stdio", Command: "/bin/fixture"}}
	h, _ := newAdminSettings(t, cfg, nil)
	router, output, cookie := auditedAdmin(t, h, "token")
	const value = "private-invalid-duration"
	for _, endpoint := range []struct{ method, path string }{{"POST", "/preview"}, {"PATCH", ""}} {
		body := `{"scope":"mcp","base_revision":1,"idempotency_key":"validate-definition","servers":{"provider:region.v1":{"transport":"stdio","command":"/bin/fixture","call_timeout":"` + value + `"}}}`
		w := adminAuditRequest(router, endpoint.method, settingsRoute+endpoint.path, body, cookie)
		expectSettingsProblem(t, w, http.StatusUnprocessableEntity, "invalid_settings")
		var result struct{ Error settingsErrorDTO }
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Error.Field != "mcpServers.provider:region.v1.call_timeout" {
			t.Fatalf("missing safe MCP field: %s (%v)", w.Body, err)
		}
		assertAdminSecretsAbsent(t, w.Body.String(), value)
	}
	for _, path := range []string{"mcpServers..env", "mcpServers.secret/value.env", "mcpServers.valid.arbitrary", "mcpServers." + strings.Repeat("x", 129) + ".url"} {
		if isMCPSettingsField(path) {
			t.Errorf("accepted unsafe error field %q", path)
		}
	}
	assertAdminSecretsAbsent(t, output.String(), value, "provider:region.v1")
}

func TestAdminSettingsRestoresDeletedComputerMCPWithoutCredentialDraft(t *testing.T) {
	for _, scenario := range []struct {
		reconfigured bool
		customPort   bool
	}{{false, false}, {true, false}, {false, true}, {true, true}} {
		t.Run(fmt.Sprintf("reconfigured=%v/custom=%v", scenario.reconfigured, scenario.customPort), func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.Mode = config.ExecModeDocker
			wantEndpoint := "http://127.0.0.1:8931/mcp"
			if err := config.InitializeOfficialComputer(&cfg.DockerExecution); err != nil {
				t.Fatal(err)
			}
			if scenario.customPort {
				cfg.DockerExecution.HostPorts.PlaywrightMCP = 28931
				if err := cfg.DockerExecution.ResolveOfficialComputer(); err != nil {
					t.Fatal(err)
				}
				wantEndpoint = "http://127.0.0.1:28931/mcp"
			}
			if scenario.reconfigured {
				cfg.MCPServers = map[string]config.MCPServerCfg{"playwright": {Transport: "stdio", Command: "/bin/previous"}}
			}
			h, _ := newAdminSettings(t, cfg, nil)
			enabled := true
			factory := config.MCPServerCfg{
				Transport: "streamable-http", URL: "http://127.0.0.1:8931/mcp",
				BearerTokenFile: filepath.Join(cfg.DockerExecution.StateDir, "api-token"),
				Modes:           config.MCPModes{config.ExecModeDocker}, Enabled: &enabled,
				CallTimeout: "120s", InitTimeout: "120s", HealthInterval: "30s",
			}
			providerUnavailable := false
			h.SetSettings(h.settings, func(scope string) (map[string]json.RawMessage, error) {
				if scope != "mcp" || providerUnavailable {
					return nil, errors.New("factory defaults unavailable")
				}
				body, err := json.Marshal(factory)
				return map[string]json.RawMessage{"playwright": body}, err
			})
			router, output, cookie := auditedAdmin(t, h, "token")
			w := adminAuditRequest(router, "GET", settingsRoute+"/defaults?scope=mcp", "", cookie)
			defaults := settingsResponse[map[string]*config.MCPServerCfg](t, w, http.StatusOK)
			assertAdminSecretsAbsent(t, w.Body.String(), "bearer_token_file", factory.BearerTokenFile)
			if defaults["playwright"].URL != wantEndpoint {
				t.Fatalf("factory preview endpoint = %q, want %q", defaults["playwright"].URL, wantEndpoint)
			}
			request := settings.Request{BaseRevision: 1, Scope: "mcp", Servers: defaults, DefaultServers: []string{"playwright"}}
			for _, mutation := range []string{"endpoint", "duplicate", "unknown", "scope", "token"} {
				bad := request
				entry := *defaults["playwright"]
				bad.Servers = map[string]*config.MCPServerCfg{"playwright": &entry}
				switch mutation {
				case "endpoint":
					entry.URL = "https://untrusted.example.test/mcp"
				case "duplicate":
					bad.DefaultServers = []string{"playwright", "playwright"}
				case "unknown":
					bad.DefaultServers = []string{"unknown"}
				case "scope":
					bad.Scope = "computer"
				case "token":
					entry.BearerTokenFile = factory.BearerTokenFile
				}
				body, _ := json.Marshal(bad)
				w = adminAuditRequest(router, "POST", settingsRoute+"/preview", string(body), cookie)
				expectSettingsProblem(t, w, http.StatusUnprocessableEntity, "invalid_settings")
				assertAdminSecretsAbsent(t, w.Body.String(), factory.BearerTokenFile, entry.URL)
			}
			body, _ := json.Marshal(request)
			w = adminAuditRequest(router, "POST", settingsRoute+"/preview", string(body), cookie)
			plan := settingsResponse[settings.Plan](t, w, http.StatusOK)
			if !plan.RequiresConfirmation {
				t.Fatal("binding a credential must require explicit review")
			}
			request.IdempotencyKey = "restore-computer-default"
			body, _ = json.Marshal(request)
			w = adminAuditRequest(router, "PATCH", settingsRoute, string(body), cookie)
			expectSettingsProblem(t, w, http.StatusConflict, "preview_expired")
			request.Confirmation = plan.Confirmation
			body, _ = json.Marshal(request)
			assertAdminSecretsAbsent(t, string(body), factory.BearerTokenFile)
			w = adminAuditRequest(router, "PATCH", settingsRoute, string(body), cookie)
			operation := settingsResponse[settings.Operation](t, w, http.StatusOK)
			entry := h.settings.Desired().MCPServers["playwright"]
			if operation.TargetRevision != 2 || entry.BearerTokenFile != factory.BearerTokenFile || entry.URL != wantEndpoint {
				t.Fatalf("factory binding was not restored: %+v", operation)
			}
			w = adminAuditRequest(router, "PATCH", settingsRoute, string(body), cookie)
			retried := settingsResponse[settings.Operation](t, w, http.StatusOK)
			if retried.ID != operation.ID || h.settings.Desired().MCPServers["playwright"].Transport != "streamable-http" {
				t.Fatal("defaults retry did not preserve the original operation")
			}
			portChange := settings.Request{BaseRevision: 2, Scope: "computer", Changes: map[string]json.RawMessage{
				"docker_execution.host_ports": json.RawMessage(`{"playwright_mcp":18931,"cdp":19222,"novnc":16080}`),
			}, IdempotencyKey: "change-computer-ports"}
			portPlan, err := h.settings.Preview(context.Background(), portChange)
			if err != nil {
				t.Fatal(err)
			}
			portChange.Confirmation = portPlan.Confirmation
			if _, err := h.settings.Save(context.Background(), portChange); err != nil {
				t.Fatal(err)
			}
			w = adminAuditRequest(router, "PATCH", settingsRoute, string(body), cookie)
			retried = settingsResponse[settings.Operation](t, w, http.StatusOK)
			if retried.ID != operation.ID || h.settings.Desired().MCPServers["playwright"].URL != "http://127.0.0.1:18931/mcp" {
				t.Fatal("retry after linked changes replayed the original factory settings")
			}
			changed := request
			changed.DefaultServers = nil
			mustReject := func(method, path string, draft settings.Request, status int, kind string) {
				t.Helper()
				wire, err := json.Marshal(draft)
				if err != nil {
					t.Fatal(err)
				}
				response := adminAuditRequest(router, method, settingsRoute+path, string(wire), cookie)
				expectSettingsProblem(t, response, status, kind)
				assertAdminSecretsAbsent(t, response.Body.String(), factory.BearerTokenFile)
			}
			mustReject("PATCH", "", changed, http.StatusConflict, "idempotency_conflict")
			changed = request
			changed.IdempotencyKey = "stale-computer-default"
			mustReject("PATCH", "", changed, http.StatusConflict, "revision_conflict")

			removePort := settings.Request{BaseRevision: 3, Scope: "computer", Changes: map[string]json.RawMessage{
				"docker_execution.ports": json.RawMessage(`["127.0.0.1:16080:6080"]`),
			}, Servers: map[string]*config.MCPServerCfg{"playwright": nil}, IdempotencyKey: "remove-computer-port"}
			for _, endpoint := range []struct{ method, path string }{{"POST", "/preview"}, {"PATCH", ""}} {
				mustReject(endpoint.method, endpoint.path, removePort, http.StatusUnprocessableEntity, "invalid_field")
			}
			removePort.Changes = map[string]json.RawMessage{
				"docker_execution.host_ports": json.RawMessage(`{"playwright_mcp":0,"cdp":19222,"novnc":16080}`),
			}
			for _, endpoint := range []struct{ method, path string }{{"POST", "/preview"}, {"PATCH", ""}} {
				mustReject(endpoint.method, endpoint.path, removePort, http.StatusUnprocessableEntity, "invalid_settings")
			}
			w = adminAuditRequest(router, "GET", settingsRoute+"/defaults?scope=mcp", "", cookie)
			changed.BaseRevision, changed.Confirmation = 3, ""
			changed.Servers = settingsResponse[map[string]*config.MCPServerCfg](t, w, http.StatusOK)
			assertAdminSecretsAbsent(t, w.Body.String(), "bearer_token_file", factory.BearerTokenFile)
			view := settingsResponse[settings.View](t, adminAuditRequest(router, "GET", settingsRoute, "", cookie), http.StatusOK)
			if view.Revision != 3 || h.settings.Desired().MCPServers["playwright"].URL != "http://127.0.0.1:18931/mcp" || changed.Servers["playwright"].URL != "http://127.0.0.1:18931/mcp" {
				t.Fatal("refused removal changed the Computer MCP mapping")
			}
			providerUnavailable = true
			mustReject("PATCH", "", changed, http.StatusServiceUnavailable, "settings_unavailable")
			w = adminAuditRequest(router, "PATCH", settingsRoute, string(body), cookie)
			retried = settingsResponse[settings.Operation](t, w, http.StatusOK)
			if retried.ID != operation.ID {
				t.Fatal("an unavailable defaults provider prevented replay of a committed receipt")
			}
			assertAdminSecretsAbsent(t, output.String(), factory.BearerTokenFile, "untrusted.example.test")
		})
	}
}

type blockingSettingsRuntime struct{ draining chan struct{} }

func (r *blockingSettingsRuntime) Inspect() settings.RuntimeState { return settings.RuntimeState{} }
func (r *blockingSettingsRuntime) Apply(ctx context.Context, _ settings.Group, _ *config.Config, progress settings.Progress) error {
	if err := progress("draining", false); err != nil {
		return err
	}
	close(r.draining)
	<-ctx.Done()
	return ctx.Err()
}

func TestAdminSettingsRevisionOperationAuditAndSecretsIndependence(t *testing.T) {
	runtime := &blockingSettingsRuntime{draining: make(chan struct{})}
	cfg := config.DefaultConfig()
	h, _ := newAdminSettings(t, cfg, runtime)
	gate := inflight.New()
	h.SetInFlightGate(gate)
	router, output, cookie := auditedAdmin(t, h, "token")
	request := func(method, path, body string) *httptest.ResponseRecorder {
		return adminAuditRequest(router, method, settingsRoute+path, body, cookie)
	}
	const change = `"base_revision":1,"scope":"execution_specs","changes":{"execution_specs.max_active_executions":17},"apply":false`
	w := request("POST", "/preview", "{"+change+"}")
	plan := settingsResponse[settings.Plan](t, w, 200)
	if plan.BaseRevision != 1 || len(plan.Changes) != 1 || plan.Confirmation == "" {
		t.Fatalf("invalid preview: %+v", plan)
	}
	view := settingsResponse[settings.View](t, request("GET", "", ""), 200)
	if view.Revision != 1 || view.Operation != nil {
		t.Fatal("preview persisted a revision or operation")
	}
	body := "{" + change + `,"idempotency_key":"private-save-key","confirmation":"` + plan.Confirmation + `"}`
	output.Reset()
	w = request("PATCH", "", body)
	stored := settingsResponse[settings.Operation](t, w, 200)
	event := oneAdminEvent(t, output, w, "admin.settings.save", audit.Success)
	if stored.BaseRevision != 1 || stored.TargetRevision != 2 || !validSettingsOperationID(stored.ID) || stored.Status != "pending" || len(stored.Units) == 0 {
		t.Fatalf("invalid save operation: %+v", stored)
	}
	for _, wanted := range []string{stored.ID, "base_revision=1", "revision=2", "scope=execution_specs"} {
		if !strings.Contains(event.Resource["path"], wanted) {
			t.Fatalf("audit target missing %s: %+v", wanted, event.Resource)
		}
	}
	if !strings.Contains(fmt.Sprint(event.Details["changed_fields"]), "execution_specs.max_active_executions") || event.Details["status"] != "pending" {
		t.Fatalf("missing audit result metadata: %+v", event)
	}
	assertAdminSecretsAbsent(t, output.String(), plan.Confirmation, "private-save-key", body, `"execution_specs.max_active_executions":17`)
	if h.settings.Desired().ExecutionSpecs.MaxActiveExecutions != 17 || h.settings.Effective().ExecutionSpecs.MaxActiveExecutions != cfg.ExecutionSpecs.MaxActiveExecutions {
		t.Fatal("save-only modified the running configuration or lost the desired value")
	}
	repeat := settingsResponse[settings.Operation](t, request("PATCH", "", body), 200)
	if repeat.ID != stored.ID || repeat.TargetRevision != stored.TargetRevision {
		t.Fatal("idempotent retry created another operation")
	}
	expectSettingsProblem(t, request("PATCH", "", strings.Replace(body, ":17", ":18", 1)), 409, "idempotency_conflict")
	expectSettingsProblem(t, request("POST", "/preview", "{"+change+"}"), 409, "revision_conflict")
	preview := settingsResponse[settings.Plan](t, request("POST", "/preview", `{"base_revision":2,"scope":"apply","apply":true}`), 200)
	if preview.BaseRevision != 2 || len(preview.Groups) == 0 {
		t.Fatalf("saved-target preview did not use the saved revision: %+v", preview)
	}
	body = fmt.Sprintf(`{"revision":2,"idempotency_key":"private-apply-key","confirmation":%q}`, preview.Confirmation)
	applying := settingsResponse[settings.Operation](t, request("POST", "/apply", body), 202)
	waitAdminSecrets(t, runtime.draining)
	if !gate.Freeze(0) {
		t.Fatal("asynchronous Settings operation held the HTTP in-flight gate")
	}
	gate.Unfreeze()
	w = adminAuditRequest(router, "POST", "/admin/api/secrets", `{"name":"api-key","value":"private-secret-value"}`, cookie)
	if w.Code != 201 || w.Header().Get("ETag") == "" {
		t.Fatalf("Settings drain blocked or changed Secrets: %d %s", w.Code, w.Body)
	}
	path := "/operations/" + applying.ID
	current := settingsResponse[settings.Operation](t, request("GET", path, ""), 200)
	if current.Status != "draining" || !current.Cancelable {
		t.Fatalf("operation not queryable during drain: %+v", current)
	}
	w = request("PATCH", "", `{"base_revision":2,"scope":"execution_specs","changes":{"execution_specs.max_active_executions":19},"idempotency_key":"busy-key"}`)
	if err := expectSettingsProblem(t, w, 409, "maintenance_busy"); err.OperationID != applying.ID {
		t.Fatal("busy response omitted the active operation")
	}
	settingsResponse[settings.Operation](t, request("POST", path+"/cancel", "{}"), 202)
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for current.Status != "canceled" || current.Cancelable {
		select {
		case <-deadline.C:
			t.Fatalf("operation did not finish canceling: %+v", current)
		case <-ticker.C:
			current = settingsResponse[settings.Operation](t, request("GET", path, ""), 200)
		}
	}
	if h.settings.Desired().ExecutionSpecs.MaxActiveExecutions != 17 || h.settings.Effective().ExecutionSpecs.MaxActiveExecutions == 17 {
		t.Fatal("cancellation reverted desired or applied a canceled change")
	}
}

func TestSettingsAuditPreservesRegisteredFieldsInLargePlan(t *testing.T) {
	plan := settings.Plan{}
	want := map[string]bool{}
	for _, field := range settings.Fields() {
		if !field.ReadOnly {
			plan.Changes = append(plan.Changes, settings.Change{Path: field.Path})
			want[field.Path] = true
		}
	}
	for _, unit := range []string{"admission", "connection", "policy"} {
		plan.Changes = append(plan.Changes, settings.Change{Path: "mcpServers.private-upstream:prod.v1." + unit, Unit: "mcp:private-upstream:prod.v1:" + unit})
		want["mcpServers.*."+unit] = true
	}
	plan.Changes = append(plan.Changes, settings.Change{Path: "private-invalid-field"})
	var output bytes.Buffer
	ctx, span := audit.Begin(context.Background(), audit.New(&output), "admin", "admin.settings.preview")
	request := httptest.NewRequest(http.MethodPost, settingsRoute+"/preview", nil).WithContext(ctx)
	auditSettingsPlan(request, plan)
	if err := span.Finish(); err != nil {
		t.Fatal(err)
	}
	events := readAdminEvents(t, &output)
	if len(events) != 1 || events[0].Truncated {
		t.Fatalf("missing or truncated audit: %s", output.String())
	}
	buckets, ok := events[0].Details["changed_fields"].([]any)
	if !ok {
		t.Fatal("audit omitted changed fields")
	}
	for _, bucket := range buckets {
		for _, field := range strings.Split(bucket.(string), "\n") {
			if !want[field] {
				t.Fatalf("unexpected or duplicate audited field: %q", field)
			}
			delete(want, field)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing audited fields: %v", want)
	}
	assertAdminSecretsAbsent(t, output.String(), "private-upstream", "private-invalid-field")
}

func TestAdminSettingsPatchAppliesMCPWithMetadataOnlyAudit(t *testing.T) {
	runtime := &blockingSettingsRuntime{draining: make(chan struct{})}
	h, _ := newAdminSettings(t, config.DefaultConfig(), runtime)
	router, output, cookie := auditedAdmin(t, h, "token")
	const draft = `"scope":"mcp","base_revision":1,"servers":{"private-server":{"transport":"streamable-http","url":"https://private-upstream.test/mcp","modes":[]}},"apply":true`
	w := adminAuditRequest(router, "POST", settingsRoute+"/preview", "{"+draft+"}", cookie)
	plan := settingsResponse[settings.Plan](t, w, 200)
	previewAudit := output.String()
	output.Reset()
	body := fmt.Sprintf(`{%s,"idempotency_key":"private-mcp-key","confirmation":%q}`, draft, plan.Confirmation)
	w = adminAuditRequest(router, "PATCH", settingsRoute, body, cookie)
	op := settingsResponse[settings.Operation](t, w, 202)
	event := oneAdminEvent(t, output, w, "admin.settings.save", audit.Accepted)
	if op.TargetRevision != 2 || !op.Cancelable || !strings.Contains(event.Resource["path"], "scope=mcp") {
		t.Fatalf("missing apply metadata: %+v, %+v", op, event)
	}
	for _, unit := range []string{"admission", "connection", "policy"} {
		if !strings.Contains(fmt.Sprint(event.Details["changed_fields"]), "mcpServers.*."+unit) {
			t.Fatalf("missing MCP field in audit: %+v", event)
		}
	}
	assertAdminSecretsAbsent(t, previewAudit+output.String(), "private-server", "private-upstream.test", "private-mcp-key", plan.Confirmation)
	waitAdminSecrets(t, runtime.draining)
	settingsResponse[settings.Operation](t, adminAuditRequest(router, "POST", settingsRoute+"/operations/"+op.ID+"/cancel", "", cookie), 202)
}

func TestAdminSettingsSavesOriginWithoutGrantingItAndNeverWritesLegacyConfig(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Auth.AdminOrigin = "https://effective-admin.test"
	h, db := newAdminSettings(t, cfg, nil)
	legacyPath := filepath.Join(t.TempDir(), "config.json")
	const legacyInput = `{"mode":"local","auth":{"admin_origin":"https://effective-admin.test"}}`
	if err := os.WriteFile(legacyPath, []byte(legacyInput), 0600); err != nil {
		t.Fatal(err)
	}
	providerCalls := 0
	h.tools = func() []ToolInfo { providerCalls++; return []ToolInfo{{Name: "known"}} }
	h.SetMCPServers(func() []MCPServerInfo { providerCalls++; return []MCPServerInfo{{Name: "known"}} })
	router, output, cookie := auditedAdmin(t, h, "token")
	const next = "https://new-admin.test"
	body := `{"scope":"system","base_revision":1,"changes":{"auth.admin_origin":"` + next + `"},"apply":false,"idempotency_key":"save-origin"}`
	request := func(method, path, body, origin string) *httptest.ResponseRecorder {
		return adminOriginRequest(router, method, path, body, []string{origin}, cookie, false, "https", "")
	}
	expectSettingsProblem(t, request("PATCH", settingsRoute, body, next), 403, "forbidden")
	settingsResponse[settings.Operation](t, request("PATCH", settingsRoute, body, cfg.Auth.AdminOrigin), 200)
	expectSettingsProblem(t, request("POST", settingsRoute+"/preview", `{"scope":"apply","base_revision":2}`, next), 403, "forbidden")
	settingsResponse[settings.Plan](t, request("POST", settingsRoute+"/preview", `{"scope":"apply","base_revision":2}`, cfg.Auth.AdminOrigin), 200)
	if h.settings.Desired().Auth.AdminOrigin != next || h.settings.Effective().Auth.AdminOrigin != cfg.Auth.AdminOrigin {
		t.Fatal("origin save did not preserve current effective trust")
	}
	w := request("POST", "/admin/api/secrets", `{"name":"api-key","value":"test-only"}`, next)
	if w.Code != 403 || !strings.Contains(w.Body.String(), `"error_type":"forbidden"`) {
		t.Fatalf("Settings changed the Secrets trust or error contract: %d %s", w.Code, w.Body)
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/config"}, {"PUT", "/config"}, {"POST", "/tools/known/toggle"}, {"POST", "/mcp/known/enable"}, {"POST", "/mcp/known/disable"}, {"POST", "/mcp/known/reconnect"},
	} {
		w = request(tc.method, "/admin/api"+tc.path, `{}`, cfg.Auth.AdminOrigin)
		expectSettingsProblem(t, w, 410, "settings_route_retired")
		if !strings.Contains(w.Body.String(), settingsRoute) {
			t.Fatal("missing migration guidance")
		}
	}
	if providerCalls != 0 || h.settings.Desired().Auth.AdminOrigin != next || h.settings.Effective().Auth.AdminOrigin != cfg.Auth.AdminOrigin {
		t.Fatal("retired mutations accessed providers or changed Settings state")
	}
	var revisions, operations int
	if err := db.Read(context.Background(), func(tx *sql.Tx) error {
		if err := tx.QueryRow("SELECT count(*) FROM settings_revisions").Scan(&revisions); err != nil {
			return err
		}
		return tx.QueryRow("SELECT count(*) FROM settings_operations").Scan(&operations)
	}); err != nil || revisions != 2 || operations != 1 {
		t.Fatalf("retired mutations wrote Settings records: revisions=%d operations=%d err=%v", revisions, operations, err)
	}
	if saved, err := os.ReadFile(legacyPath); err != nil || string(saved) != legacyInput {
		t.Fatal("legacy config file was modified")
	}
	assertAdminSecretsAbsent(t, output.String(), next, "test-only")
}

func TestAdminOverviewAndLogsReadEffectiveSettings(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Auth.Token = "effective-token"
	cfg.LogFile = filepath.Join(t.TempDir(), "effective.log")
	if err := os.WriteFile(cfg.LogFile, []byte("effective log line\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h, _ := newAdminSettings(t, cfg, nil)
	startup := cfg.Clone()
	startup.Mode = config.ExecModeDocker
	startup.LogFile = ""
	h.SetRuntimeConfig(startup)
	router, _, cookie := auditedAdmin(t, h, "token")
	w := adminAuditRequest(router, "GET", "/admin/api/overview", "", cookie)
	var overview OverviewDTO
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &overview) != nil || overview.Mode != cfg.Mode || overview.Token != cfg.Auth.Token {
		t.Fatalf("overview did not use the effective view: %d %s", w.Code, w.Body)
	}
	w = adminAuditRequest(router, "GET", "/admin/api/logs", "", cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "effective log line") {
		t.Fatalf("logs did not use the effective view: %d %s", w.Code, w.Body)
	}
}

func TestAdminSettingsInFlightOnlyForAuthorizedWriteHandler(t *testing.T) {
	h, _ := newAdminSettings(t, config.DefaultConfig(), nil)
	gate := inflight.New()
	h.SetInFlightGate(gate)
	router, _, cookie := auditedAdmin(t, h, "token")
	body := newAdminSecretsBarrier()
	r := httptest.NewRequest("POST", "http://example.com"+settingsRoute+"/preview", nil)
	r.Body = &adminSecretsBlockedBody{Reader: strings.NewReader(`{"base_revision":1,"scope":"apply"}`), barrier: body}
	r.Header.Set("Origin", "http://example.com")
	r.AddCookie(cookie)
	w, done := startAdminSecrets(t, router, r, body)
	waitAdminSecrets(t, body.entered)
	if gate.Freeze(0) {
		gate.Unfreeze()
		t.Fatal("write body read was not counted in flight")
	}
	body.unblock()
	waitAdminSecrets(t, done)
	settingsResponse[settings.Plan](t, w, 200)
	if !gate.Freeze(0) {
		t.Fatal("completed settings handler retained its in-flight reference")
	}
	defer gate.Unfreeze()
	for _, tc := range []struct {
		cookie *http.Cookie
		status int
		kind   string
	}{{nil, 401, "unauthenticated"}, {cookie, 403, "forbidden"}} {
		r := httptest.NewRequest("PATCH", "http://example.com"+settingsRoute, nil)
		if tc.cookie != nil {
			r.AddCookie(tc.cookie)
		}
		w, done := startAdminSecrets(t, router, r)
		waitAdminSecrets(t, done)
		expectSettingsProblem(t, w, tc.status, tc.kind)
	}
}
