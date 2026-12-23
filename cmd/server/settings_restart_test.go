package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"
)

type settingsRestartMainProcess struct {
	cmd    *exec.Cmd
	done   chan struct{}
	err    error
	output bytes.Buffer
	cancel context.CancelFunc
}

func startSettingsRestartMain(t *testing.T, ctx context.Context, layout config.InstallationContext, loc settings.Location, managed bool) *settingsRestartMainProcess {
	t.Helper()
	childCtx, cancel := context.WithCancel(ctx)
	p := &settingsRestartMainProcess{done: make(chan struct{}), cancel: cancel}
	p.cmd = exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestSettingsMainManagedRestartMovesListenerAndOrigin$")
	p.cmd.Dir = filepath.Dir(layout.StateDir)
	// Do not inherit another test child's location or opt-in.
	for _, env := range os.Environ() {
		if !strings.HasPrefix(env, "AGENT_COMPUTER_TEST_SETTINGS_MAIN_") {
			p.cmd.Env = append(p.cmd.Env, env)
		}
	}
	p.cmd.Env = append(p.cmd.Env, "AGENT_COMPUTER_TEST_SETTINGS_MAIN_CHILD=1",
		"AGENT_COMPUTER_TEST_SETTINGS_MAIN_DB="+loc.DatabasePath,
		"AGENT_COMPUTER_TEST_SETTINGS_MAIN_KEY="+loc.KeyPath,
		"AGENT_COMPUTER_TEST_SETTINGS_MAIN_ROOT="+filepath.Dir(layout.StateDir))
	if managed {
		p.cmd.Env = append(p.cmd.Env, "AGENT_COMPUTER_TEST_SETTINGS_MAIN_MANAGED_RESTART=1")
	}
	p.cmd.Stdout, p.cmd.Stderr = &p.output, &p.output
	p.cmd.WaitDelay = 2 * time.Second
	if err := p.cmd.Start(); err != nil {
		cancel()
		t.Fatal("start owned main child:", err)
	}
	go func() {
		p.err = p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		defer cancel()
		select {
		case <-p.done:
			return
		default:
		}
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		grace := time.NewTimer(15 * time.Second)
		defer grace.Stop()
		select {
		case <-p.done:
			return
		case <-grace.C:
		}
		_ = p.cmd.Process.Kill() // Never signal a process group or an unowned PID.
		reap := time.NewTimer(5 * time.Second)
		defer reap.Stop()
		select {
		case <-p.done:
		case <-reap.C:
			t.Error("owned main child did not finish after forced cleanup")
		}
	})
	return p
}

func (p *settingsRestartMainProcess) diagnostic() string {
	// Allow-list fixed stage/error labels rather than echoing arbitrary output.
	var labels []string
	for _, label := range []string{
		"storage unavailable", "shared storage initialization identity could not be verified",
		"secrets storage validation failed", "execution initialization failed", "transport=http",
		"failed to create shell executor", "failed to create code executor", "failed to initialize filesystem operations",
		"failed to create admin handler", "failed to load admin console", "failed to load docs",
		"starting HTTP server", "no safe management recovery listener", "panic:",
		"address already in use", "no such file or directory", "invalid argument", "permission denied",
	} {
		if strings.Contains(p.output.String(), label) {
			labels = append(labels, label)
		}
	}
	return strings.Join(labels, ", ")
}

func (p *settingsRestartMainProcess) waitClean(t *testing.T, ctx context.Context, phase string) {
	t.Helper()
	deadline, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	select {
	case <-p.done:
		p.cancel()
		if p.err != nil {
			// Never print arbitrary server output, session cookies, or fixture credentials.
			t.Fatalf("%s: main did not exit 0: %v (%d diagnostic bytes captured)", phase, p.err, p.output.Len())
		}
	case <-deadline.Done():
		t.Fatalf("%s: main did not naturally exit before the deadline", phase)
	}
}

func TestSettingsMainManagedRestartMovesListenerAndOrigin(t *testing.T) {
	if settingsBootstrapMainChild() {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	layout, loc := bootstrapLayout(t)
	cfg, err := factorySettings(layout, loc)
	if err != nil {
		t.Fatal(err)
	}
	// Reserve both ports simultaneously so they cannot accidentally be identical.
	var reservations []net.Listener
	for range 2 {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		reservations = append(reservations, ln)
		t.Cleanup(func() { _ = ln.Close() })
	}
	oldPort := reservations[0].Addr().(*net.TCPAddr).Port
	newPort := reservations[1].Addr().(*net.TCPAddr).Port
	oldOrigin := fmt.Sprintf("http://127.0.0.1:%d", oldPort)
	newOrigin := fmt.Sprintf("http://127.0.0.1:%d", newPort)
	cfg.Transport, cfg.Mode = "http", config.ExecModeLocal
	cfg.HTTP = config.HTTPConfig{Addr: "127.0.0.1", Port: oldPort}
	cfg.Auth.AdminOrigin = oldOrigin
	cfg.MCPServers = map[string]config.MCPServerCfg{}
	// Local-only boots do not initialize the factory Computer state directory.
	cfg.Filesystem.AllowedDirectories = []string{layout.WorkspaceDir}
	cfg.ExecutionSpecs.LocalRestricted.Enabled = false
	if err := initializeSettings(loc, cfg, false, "managed-restart-test-owner", "factory", true); err != nil {
		t.Fatal(err)
	}
	fixtureToken, err := config.ReadToken(cfg.Auth.TokenPath)
	if err != nil {
		t.Fatal("read valid fixture token:", err)
	}
	originalFiles := make(map[string]os.FileInfo)
	for _, path := range []string{loc.DatabasePath, loc.KeyPath, cfg.Auth.TokenPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		originalFiles[path] = info
	}
	originalKey := readBootstrapFixture(t, loc.KeyPath)
	originalToken := readBootstrapFixture(t, cfg.Auth.TokenPath)
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	originalDBID := db.DatabaseID()
	if err := validateInitializationMarker(db); err != nil {
		_ = db.Close()
		t.Fatal("fixture was not explicitly initialized:", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, ln := range reservations {
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// Fresh sockets and verbatim cookies prevent pooled connections from hiding a restart.
	transport := &http.Transport{DisableKeepAlives: true, DialContext: (&net.Dialer{Timeout: time.Second}).DialContext}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	send := func(base, method, path string, payload any, origin string, cookie *http.Cookie) (*http.Response, []byte, error) {
		t.Helper()
		var body []byte
		if payload != nil {
			var err error
			body, err = json.Marshal(payload)
			if err != nil {
				t.Fatal("encode test request:", err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
		if err != nil {
			return nil, nil, err
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		result, err := io.ReadAll(io.LimitReader(resp.Body, settings.MaxPayloadBytes+1))
		return resp, result, err
	}
	decode := func(body []byte, out any) {
		t.Helper()
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatal("decode response (body withheld):", err)
		}
	}
	call := func(base, method, path string, payload any, origin string, cookie *http.Cookie, want int) (*http.Response, []byte) {
		t.Helper()
		resp, body, err := send(base, method, path, payload, origin, cookie)
		if err != nil {
			t.Fatalf("%s %s: transport failed: %v", method, path, err)
		}
		if resp.StatusCode != want {
			var problem struct {
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			_ = json.Unmarshal(body, &problem)
			t.Fatalf("%s %s: status=%d, want=%d, problem=%s (body withheld)", method, path, resp.StatusCode, want, problem.Error.Type)
		}
		return resp, body
	}
	poll := func(phase string, p *settingsRestartMainProcess, check func() bool) {
		t.Helper()
		deadline, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-p.done:
				t.Fatalf("%s: main exited early: %v (%d diagnostic bytes captured; %s)", phase, p.err, p.output.Len(), p.diagnostic())
			default:
			}
			if check() {
				return
			}
			select {
			case <-p.done:
				t.Fatalf("%s: main exited early: %v (%d diagnostic bytes captured; %s)", phase, p.err, p.output.Len(), p.diagnostic())
			case <-deadline.Done():
				t.Fatalf("%s: condition not reached before deadline", phase)
			case <-tick.C:
			}
		}
	}
	ready := func(phase, base string, p *settingsRestartMainProcess) {
		t.Helper()
		poll(phase, p, func() bool {
			resp, body, err := send(base, http.MethodGet, "/admin/api/settings", nil, "", nil)
			if err != nil || resp.StatusCode != http.StatusUnauthorized {
				return false
			}
			var problem struct {
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			return json.Unmarshal(body, &problem) == nil && problem.Error.Type == "unauthenticated"
		})
	}
	login := func(base string) *http.Cookie {
		t.Helper()
		resp, _ := call(base, http.MethodPost, "/admin/api/login", map[string]string{"token": fixtureToken}, "", nil, http.StatusNoContent)
		for _, cookie := range resp.Cookies() {
			if cookie.Name == "session" && cookie.Value != "" {
				if !cookie.HttpOnly || cookie.Path != "/admin" || cookie.SameSite != http.SameSiteStrictMode {
					t.Fatal("login did not issue the protected Admin cookie")
				}
				return cookie
			}
		}
		t.Fatal("login did not issue a session cookie")
		return nil
	}
	view := func(base string, cookie *http.Cookie) settings.View {
		t.Helper()
		_, body := call(base, http.MethodGet, "/admin/api/settings", nil, "", cookie, http.StatusOK)
		var result settings.View
		decode(body, &result)
		return result
	}
	assertView := func(v settings.View, revision int64, managed bool, effectivePort int, effectiveOrigin string, desiredPort int, desiredOrigin string) {
		t.Helper()
		if v.Revision != revision || v.BootID == "" || !v.StorageReady || v.Recovery || v.RestartAvailable != managed {
			t.Fatalf("unexpected Settings state: revision=%d ready=%t recovery=%t managed=%t", v.Revision, v.StorageReady, v.Recovery, v.RestartAvailable)
		}
		var effective, desired config.Config
		decode(v.Effective, &effective)
		decode(v.Desired, &desired)
		if effective.HTTP.Addr != "127.0.0.1" || effective.HTTP.Port != effectivePort || effective.Auth.AdminOrigin != effectiveOrigin ||
			desired.HTTP.Addr != "127.0.0.1" || desired.HTTP.Port != desiredPort || desired.Auth.AdminOrigin != desiredOrigin {
			t.Fatal("listener/Origin desired or effective state did not match the authorized boot")
		}
		if effective.Mode != config.ExecModeLocal || desired.Mode != config.ExecModeLocal || len(effective.MCPServers) != 0 || len(desired.MCPServers) != 0 {
			t.Fatal("test escaped pure local, empty-MCP configuration")
		}
	}
	previewSaved := func(base, origin string, cookie *http.Cookie, revision int64) settings.Plan {
		t.Helper()
		_, body := call(base, http.MethodPost, "/admin/api/settings/preview", settings.Request{BaseRevision: revision, Scope: "apply"}, origin, cookie, http.StatusOK)
		var plan settings.Plan
		decode(body, &plan)
		return plan
	}
	assertDeniedOrigins := func(base string, cookie *http.Cookie, revision int64, rejected string) {
		t.Helper()
		for _, origin := range []string{"", rejected} {
			call(base, http.MethodPost, "/admin/api/settings/preview", settings.Request{BaseRevision: revision, Scope: "apply"}, origin, cookie, http.StatusForbidden)
			call(base, http.MethodPost, "/admin/api/secrets", map[string]string{"name": "denied-origin", "value": "synthetic-denied-origin-value"}, origin, cookie, http.StatusForbidden)
		}
	}

	boot1 := startSettingsRestartMain(t, ctx, layout, loc, false)
	ready("boot1 old listener ready", oldOrigin, boot1)
	cookie1 := login(oldOrigin)
	v1 := view(oldOrigin, cookie1)
	assertView(v1, 1, false, oldPort, oldOrigin, oldPort, oldOrigin)
	assertDeniedOrigins(oldOrigin, cookie1, v1.Revision, newOrigin)
	const secretName, secretValue = "restart-survivor", "synthetic-managed-restart-secret"
	createdResp, body := call(oldOrigin, http.MethodPost, "/admin/api/secrets", map[string]string{"name": secretName, "value": secretValue, "description": "restart fixture"}, oldOrigin, cookie1, http.StatusCreated)
	var originalSecret secrets.SecretInfo
	decode(body, &originalSecret)
	originalETag := createdResp.Header.Get("ETag")
	if originalSecret.ID == "" || originalSecret.Version != 1 || originalETag == "" || originalSecret.ETag != originalETag {
		t.Fatal("synthetic Secret did not return its identity/version/ETag")
	}
	portJSON, _ := json.Marshal(newPort)
	originJSON, _ := json.Marshal(newOrigin)
	_, body = call(oldOrigin, http.MethodPatch, "/admin/api/settings", settings.Request{
		BaseRevision: v1.Revision, Scope: "system", IdempotencyKey: "save-only-listener-origin",
		Changes: map[string]json.RawMessage{"http.port": portJSON, "auth.admin_origin": originJSON},
	}, oldOrigin, cookie1, http.StatusOK)
	var saved settings.Operation
	decode(body, &saved)
	if saved.TargetRevision != v1.Revision+1 || saved.Status != "pending" {
		t.Fatalf("save-only operation: revision=%d status=%s", saved.TargetRevision, saved.Status)
	}
	v1 = view(oldOrigin, cookie1)
	assertView(v1, saved.TargetRevision, false, oldPort, oldOrigin, newPort, newOrigin)
	assertDeniedOrigins(oldOrigin, cookie1, v1.Revision, newOrigin)
	_, body = call(oldOrigin, http.MethodPost, "/admin/api/restart", settings.RestartRequest{Revision: v1.Revision, BootID: v1.BootID, IdempotencyKey: "unmanaged-restart"}, oldOrigin, cookie1, http.StatusConflict)
	var problem struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	decode(body, &problem)
	if problem.Error.Type != "restart_unmanaged" {
		t.Fatalf("unmanaged restart problem=%s", problem.Error.Type)
	}
	if err := boot1.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal("gracefully stop boot1:", err)
	}
	boot1.waitClean(t, ctx, "ordinary stop after save-only")

	boot2 := startSettingsRestartMain(t, ctx, layout, loc, true)
	ready("boot2 still uses old listener", oldOrigin, boot2)
	cookie2 := login(oldOrigin)
	v2 := view(oldOrigin, cookie2)
	assertView(v2, saved.TargetRevision, true, oldPort, oldOrigin, newPort, newOrigin)
	if v2.BootID == v1.BootID {
		t.Fatal("ordinary restart reused boot1 identity")
	}
	for _, unit := range v2.Units {
		if unit.Unit == "listener" && unit.Status == "pending_restart" {
			t.Fatal("ordinary restart treated a save-only cold target as authorized")
		}
	}
	assertDeniedOrigins(oldOrigin, cookie2, v2.Revision, newOrigin)
	_, body = call(oldOrigin, http.MethodPost, "/admin/api/restart", settings.RestartRequest{Revision: v2.Revision, BootID: v2.BootID, IdempotencyKey: "unconfirmed-restart"}, oldOrigin, cookie2, http.StatusConflict)
	decode(body, &problem)
	if problem.Error.Type != "no_pending_restart" {
		t.Fatalf("save-only restart problem=%s", problem.Error.Type)
	}
	plan := previewSaved(oldOrigin, oldOrigin, cookie2, v2.Revision)
	if plan.Confirmation == "" || len(plan.Changes) != 2 || len(plan.Groups) != 1 ||
		plan.Groups[0].Key != "listener" || plan.Groups[0].Strategy != "C" || !plan.Groups[0].Confirmation {
		t.Fatal("saved cold target preview did not require explicit confirmation of both fields")
	}
	if plan.Changes[0].Path != "auth.admin_origin" || plan.Changes[1].Path != "http.port" {
		t.Fatal("saved apply preview did not bind exactly the intended cold fields")
	}
	_, body = call(oldOrigin, http.MethodPost, "/admin/api/settings/apply", settings.ApplyRequest{
		Revision: v2.Revision, IdempotencyKey: "missing-cold-confirmation",
	}, oldOrigin, cookie2, http.StatusConflict)
	decode(body, &problem)
	if problem.Error.Type != "preview_expired" {
		t.Fatalf("unconfirmed saved apply problem=%s", problem.Error.Type)
	}
	call(oldOrigin, http.MethodPost, "/admin/api/settings/apply", settings.ApplyRequest{
		Revision: v2.Revision, IdempotencyKey: "target-origin-cannot-authorize", Confirmation: plan.Confirmation,
	}, newOrigin, cookie2, http.StatusForbidden)
	_, body = call(oldOrigin, http.MethodPost, "/admin/api/settings/apply", settings.ApplyRequest{
		Revision: v2.Revision, IdempotencyKey: "authorize-saved-listener-origin", Confirmation: plan.Confirmation,
	}, oldOrigin, cookie2, http.StatusAccepted)
	var applied settings.Operation
	decode(body, &applied)
	poll("saved cold target authorized", boot2, func() bool {
		_, body := call(oldOrigin, http.MethodGet, "/admin/api/settings/operations/"+applied.ID, nil, "", cookie2, http.StatusOK)
		var op settings.Operation
		decode(body, &op)
		if op.Status == "failed" || op.Status == "partial" || op.Status == "canceled" {
			t.Fatalf("authorize cold target failed: status=%s", op.Status)
		}
		return op.Status == "pending_restart" && !op.Cancelable
	})
	v2 = view(oldOrigin, cookie2)
	assertView(v2, saved.TargetRevision, true, oldPort, oldOrigin, newPort, newOrigin)
	pending := false
	for _, unit := range v2.Units {
		if unit.Unit == "listener" && unit.Status == "pending_restart" && unit.SourceRevision == saved.TargetRevision {
			pending = true
		}
	}
	if !pending {
		t.Fatal("listener has no pending_restart authorization for the saved revision")
	}
	// Authorization alone still cannot move the running Origin boundary.
	assertDeniedOrigins(oldOrigin, cookie2, v2.Revision, newOrigin)
	_, body = call(oldOrigin, http.MethodPost, "/admin/api/restart", settings.RestartRequest{
		Revision: v2.Revision, BootID: v2.BootID, IdempotencyKey: "managed-listener-origin-restart",
	}, oldOrigin, cookie2, http.StatusAccepted)
	var restarted settings.Operation
	decode(body, &restarted)
	if restarted.ID == "" || restarted.TargetRevision != v2.Revision || restarted.Restart == nil || restarted.Restart.BootID != v2.BootID ||
		!restarted.Restart.ListenerChanged || !restarted.Restart.AdminOriginChanged || restarted.Restart.ResultBootID != "" {
		t.Fatal("restart acceptance did not bind the current boot/revision and both cold changes")
	}
	boot2.waitClean(t, ctx, "accepted managed restart")

	boot3 := startSettingsRestartMain(t, ctx, layout, loc, true)
	ready("boot3 new listener ready", newOrigin, boot3)
	// Continue the persistence checks even if session invalidation regresses.
	resp, _, err := send(newOrigin, http.MethodGet, "/admin/api/settings", nil, "", cookie2)
	if err != nil {
		t.Fatal("transmit real boot2 cookie to boot3:", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("boot3 accepted the actual boot2 session cookie: status=%d, want=401", resp.StatusCode)
	}
	cookie3 := login(newOrigin)
	v3 := view(newOrigin, cookie3)
	assertView(v3, saved.TargetRevision, true, newPort, newOrigin, newPort, newOrigin)
	if v3.BootID == v2.BootID || v3.BootID == v1.BootID {
		t.Fatal("replacement main did not establish a fresh boot identity")
	}
	_, body = call(newOrigin, http.MethodGet, "/admin/api/settings/operations/"+restarted.ID, nil, "", cookie3, http.StatusOK)
	var result settings.Operation
	decode(body, &result)
	if result.ID != restarted.ID || result.Status != "applied" || result.TargetRevision != saved.TargetRevision || result.Restart == nil ||
		result.Restart.BootID != v2.BootID || result.Restart.ResultBootID != v3.BootID || result.Restart.ResultBootID == v2.BootID || result.Restart.ErrorType != "" ||
		!result.Restart.ListenerChanged || !result.Restart.AdminOriginChanged {
		t.Fatal("restart operation did not reconcile to an applied result from the actual replacement boot")
	}
	if len(result.Units) != 1 || result.Units[0].Unit != "listener" || result.Units[0].SourceRevision != saved.TargetRevision || result.Units[0].Status != "applied" {
		t.Fatal("restart did not mark the authorized listener unit applied")
	}
	if _, _, err := send(oldOrigin, http.MethodGet, "/admin/api/settings", nil, "", cookie2); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatal("old HTTP listener did not refuse a fresh connection after the successful switch")
	}
	// Rebinding proves there is no lingering old listener; no host service is stopped.
	oldProbe, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", oldPort))
	if err != nil {
		t.Fatal("old listener was not released:", err)
	}
	if err := oldProbe.Close(); err != nil {
		t.Fatal(err)
	}
	assertDeniedOrigins(newOrigin, cookie3, v3.Revision, oldOrigin)
	previewSaved(newOrigin, newOrigin, cookie3, v3.Revision)
	call(newOrigin, http.MethodPost, "/admin/api/secrets", map[string]string{"name": "new-origin-probe", "value": "synthetic-new-origin-value"}, newOrigin, cookie3, http.StatusCreated)
	secretResp, body := call(newOrigin, http.MethodGet, "/admin/api/secrets/"+secretName, nil, "", cookie3, http.StatusOK)
	var survivingSecret secrets.SecretInfo
	decode(body, &survivingSecret)
	if !reflect.DeepEqual(survivingSecret, originalSecret) || secretResp.Header.Get("ETag") != originalETag {
		t.Fatal("restart changed the original Secret metadata, identity, version, or ETag")
	}
	if err := boot3.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal("gracefully stop boot3:", err)
	}
	boot3.waitClean(t, ctx, "final owned main shutdown")

	for path, before := range originalFiles {
		after, err := os.Stat(path)
		if err != nil || !os.SameFile(before, after) {
			t.Fatal("restart replaced a persistent fixture file:", path, err)
		}
	}
	if !bytes.Equal(originalKey, readBootstrapFixture(t, loc.KeyPath)) || !bytes.Equal(originalToken, readBootstrapFixture(t, cfg.Auth.TokenPath)) {
		t.Fatal("restart changed master key or authentication token bytes")
	}
	// Settings writes change database bytes, so verify identity and decryption instead.
	db, err = storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.DatabaseID() != originalDBID || validateInitializationMarker(db) != nil {
		t.Fatal("restart changed shared database initialization identity")
	}
	secretService, err := secrets.New(db, loc.KeyPath)
	if err != nil {
		t.Fatal("open surviving Secrets service:", err)
	}
	resolved, err := secretService.Resolve(ctx, execopts.Options{Secrets: map[string]string{"RESTART_FIXTURE": secretName}}, execopts.Shell)
	if err != nil || resolved.Env["RESTART_FIXTURE"] != secretValue || len(resolved.Secrets) != 0 {
		t.Fatal("original Secret reference did not resolve after the real restart (value withheld)")
	}
	t.Log("three real local main boots verified listener/Origin activation, save-only isolation, operation reconciliation, and persistent Secrets identity")
}

func TestRestartPreflightReusesOwnListenerAndProbesChangedListener(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keyDir := filepath.Join(root, "keys")
	if err := os.Mkdir(keyDir, 0700); err != nil {
		t.Fatal(err)
	}
	current := config.DefaultConfig()
	current.Auth.TokenPath = filepath.Join(keyDir, "token")
	if _, err := config.CreateToken(current.Auth.TokenPath); err != nil {
		t.Fatal(err)
	}
	listen := func() *net.TCPListener {
		t.Helper()
		ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		return ln
	}
	running := listen()
	current.HTTP = config.HTTPConfig{Addr: "127.0.0.1", Port: running.Addr().(*net.TCPAddr).Port}
	next := current.Clone()
	next.Auth.AdminOrigin = "https://console.example.test"
	next.LogFile = filepath.Join(root, "new-dir", "service.log")
	ctx := context.Background()
	if result := preflightSettingsRestart(ctx, running, current, next); result != "" {
		t.Fatalf("origin/log-only change should reuse the live listener: %s", result)
	}
	ephemeral := current.Clone()
	ephemeral.HTTP.Port = 0
	if result := preflightSettingsRestart(ctx, running, ephemeral, ephemeral); result != settings.RestartListenerCheck {
		t.Fatalf("preflight accepted an unstable ephemeral listener: %q", result)
	}
	if _, err := os.Stat(filepath.Dir(next.LogFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preflight created the log directory")
	}
	occupied := listen()
	next.HTTP.Port = occupied.Addr().(*net.TCPAddr).Port
	if result := preflightSettingsRestart(ctx, running, current, next); result != settings.RestartListenerCheck {
		t.Fatalf("preflight did not reject the occupied target: %q", result)
	}
	if err := occupied.Close(); err != nil {
		t.Fatal(err)
	}
	if result := preflightSettingsRestart(ctx, running, current, next); result != "" {
		t.Fatalf("preflight rejected a free target: %q", result)
	}
	probe, err := net.Listen("tcp4", next.ListenAddr())
	if err != nil {
		t.Fatal("preflight leaked its probe listener", err)
	}
	_ = probe.Close()
	next.HTTP = current.HTTP
	next.AuditLogFile = filepath.Join(root, "token-link")
	if err := os.Symlink(current.Auth.TokenPath, next.AuditLogFile); err != nil {
		t.Fatal(err)
	}
	if result := preflightSettingsRestart(ctx, running, current, next); result != settings.RestartConfigCheck {
		t.Fatalf("preflight did not reject the private log alias during config validation: %q", result)
	}
	next.AuditLogFile = filepath.Join(root, "log-is-directory")
	if err := os.Mkdir(next.AuditLogFile, 0700); err != nil {
		t.Fatal(err)
	}
	if result := preflightSettingsRestart(ctx, running, current, next); result != settings.RestartLogCheck {
		t.Fatalf("preflight did not reject a directory as a log destination: %q", result)
	}
	next.AuditLogFile = ""
	next.Auth.TokenPath = filepath.Join(keyDir, "missing")
	if result := preflightSettingsRestart(ctx, running, current, next); result != settings.RestartAuthCheck {
		t.Fatalf("preflight accepted a missing token: %q", result)
	}
	next.Auth.TokenPath, next.AuditLogFile = current.Auth.TokenPath, ""
	next.Mode = config.ExecModeLocalRestricted
	next.RestrictedExecution.BinaryPath = filepath.Join(root, "missing-confine")
	if result := preflightSettingsRestart(ctx, running, current, next); result != settings.RestartRuntimeCheck {
		t.Fatalf("preflight accepted a missing restricted executable: %q", result)
	}
}

func waitRestartAdmissionClosed(t *testing.T, a *restartAdmission) {
	t.Helper()
	until := time.Now().Add(time.Second)
	for {
		a.mu.Lock()
		closed := a.idle != nil
		a.mu.Unlock()
		if closed {
			return
		}
		if time.Now().After(until) {
			t.Fatal("restart did not pause admission")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRestartAdmissionWaitsForAcceptedHandlersAndGateReaders(t *testing.T) {
	busy := inflight.New()
	a := &restartAdmission{busy: busy}
	entered, finish := make(chan struct{}), make(chan struct{})
	handler := a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			close(entered)
			<-finish
			busy.Begin()() // admitted handler can still call a nested business tool
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	status := func(method, path string) int {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w.Code
	}
	requestDone := make(chan int, 1)
	go func() { requestDone <- status(http.MethodPost, "/mcp") }()
	<-entered
	residue := busy.Begin()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type result struct {
		release func()
		err     error
	}
	drained := make(chan result, 1)
	go func() {
		release, err := a.drain(ctx)
		drained <- result{release, err}
	}()
	waitRestartAdmissionClosed(t, a)
	if status(http.MethodPost, "/api/v2/exec/shell") != 503 || status(http.MethodPatch, "/admin/api/settings") != 503 ||
		status(http.MethodGet, "/admin/api/settings/operations/id") != 204 || status(http.MethodPost, "/admin/api/restart") != 204 {
		t.Fatal("restart drain did not isolate business admission and status polling")
	}
	close(finish)
	select {
	case got := <-requestDone:
		if got != http.StatusNoContent {
			t.Fatal(got)
		}
	case <-ctx.Done():
		t.Fatal("admitted work did not finish naturally")
	}
	select {
	case <-drained:
		t.Fatal("restart drained while a tracked cleanup was still in flight")
	default:
	}
	residue()
	select {
	case d := <-drained:
		if d.err != nil || d.release == nil {
			t.Fatal(d.err)
		}
		d.release()
	case <-ctx.Done():
		t.Fatal("restart did not drain after work finished")
	}
	if status(http.MethodPatch, "/admin/api/settings") != 204 {
		t.Fatal("admission did not reopen")
	}
}

func TestRestartAdmissionTimeoutReopensWithoutCancelingWork(t *testing.T) {
	busy := inflight.New()
	a := &restartAdmission{busy: busy}
	release := busy.Begin()
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if resume, err := a.drain(ctx); resume != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected bounded natural timeout, got %v", err)
	}
	w := httptest.NewRecorder()
	a.guard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		busy.Begin()()
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if w.Code != http.StatusNoContent || busy.Freeze(0) {
		t.Fatal("timed-out drain did not reopen while preserving the old work")
	}
}

func TestRestartAdmissionDrainsComputerAfterHandlersBeforeFreezing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		busy := inflight.New()
		entered, finish, waiting := make(chan struct{}), make(chan struct{}), make(chan struct{})
		a := &restartAdmission{busy: busy, drainComputer: func(ctx context.Context) error {
			close(waiting)
			<-ctx.Done()
			return ctx.Err()
		}}
		h := a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/mcp" {
				close(entered)
				<-finish
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		request := func(path string) int {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
			return w.Code
		}
		go request("/mcp")
		<-entered
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			release, err := a.drain(ctx)
			if release != nil {
				release()
			}
			done <- err
		}()
		synctest.Wait()
		select {
		case <-waiting:
			t.Error("Computer drain started before an admitted handler returned")
		default:
		}
		close(finish)
		synctest.Wait()
		select {
		case <-waiting:
		default:
			t.Error("Computer drain was not called")
		}
		if request("/api/v1/exec/shell") != http.StatusServiceUnavailable {
			t.Error("new HTTP work was admitted during Computer drain")
		}
		if !busy.Freeze(0) {
			t.Error("shared gate was already frozen while waiting on Computer")
		} else {
			busy.Unfreeze()
		}
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Computer drain timeout not propagated: %v", err)
		}
		if request("/api/v1/exec/shell") != http.StatusNoContent {
			t.Fatal("Computer drain timeout did not reopen HTTP admission")
		}
	})
}
