package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/api"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/execution"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/fsops"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/mcpserver"
	"agentcomputer/internal/runtimeview"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestSettingsRuntimeModeSupportGuardPrecedesAdmission(t *testing.T) {
	live, _ := newSettingsAdmissionRuntime(t)
	live.cfg = live.cfg.Clone()
	live.cfg.Mode = config.ExecModeLocal
	live.cfg.MCPServers = map[string]config.MCPServerCfg{}
	calls := 0
	live.modeDependencies = &executionModeDependencies{platform: "linux", dockerSupport: func(context.Context) (bool, string) {
		calls++
		return false, "docker_unavailable"
	}}
	target := live.cfg.Clone()
	target.Mode = config.ExecModeDocker
	cfg, view := live.cfg, live.registry.Current()
	progress := 0
	settle, err := live.ApplyStaged(t.Context(), settings.Group{Key: "environment", Units: []string{"mode"}}, target,
		func(string, bool) error { progress++; return nil })
	var problem *settings.Error
	if settle != nil || !errors.As(err, &problem) || problem.Type != "mode_unavailable" || problem.Reason != "docker_unavailable" {
		t.Fatalf("unsupported direct mode application: settle=%v error=%v", settle != nil, err)
	}
	if calls != 1 || progress != 0 || live.MaintenanceBusy() || live.cfg != cfg || !reflect.DeepEqual(live.registry.Current(), view) {
		t.Fatal("mode validation disturbed admission, runtime or maintenance")
	}
	if err := live.ValidateMode(t.Context(), target); err == nil || calls != 2 {
		t.Fatal("support validation reused a stale observation")
	}
}

func TestOwnedDockerStartupWiresOfficialImageWithoutPulling(t *testing.T) {
	original := createDockerRunner
	t.Cleanup(func() { createDockerRunner = original })
	layout, loc := bootstrapLayout(t)
	cfg, err := factorySettings(layout, loc)
	if err != nil {
		t.Fatal(err)
	}
	template, err := config.ResolveComputerTemplate(cfg.DockerExecution.TemplateID, cfg.DockerExecution.TemplateVersion)
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately unusable if startup calls any runner operation.
	var constructed docker.ContainerRunner = &struct{ docker.ContainerRunner }{}
	createDockerRunner = func(_ context.Context, pool docker.PoolConfig) (docker.ContainerRunner, error) {
		if pool.Image != template.Image || !pool.OfficialImage || !pool.AutoPull || pool.IdleTimeout != 3*time.Minute {
			t.Fatalf("official runtime policy not passed to the pool: %+v", pool)
		}
		return constructed, nil
	}
	if got, err := initializeOwnedDocker(t.Context(), "test-owner", cfg); err != nil || got != constructed {
		t.Fatalf("startup = %v, %v", got, err)
	}
}

func TestSettingsRuntimePreparesOfficialImageByTag(t *testing.T) {
	for _, template := range config.OfficialComputerTemplates() {
		t.Run(template.ID, func(t *testing.T) {
			layout, loc := bootstrapLayout(t)
			cfg, err := factorySettings(layout, loc)
			if err != nil {
				t.Fatal(err)
			}
			cfg.DockerExecution.TemplateID, cfg.DockerExecution.TemplateVersion = template.ID, "latest"
			if err := cfg.DockerExecution.ResolveOfficialComputer(); err != nil {
				t.Fatal(err)
			}

			dir, err := os.MkdirTemp("/tmp", "ab-image-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "d")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("DOCKER_HOST", "unix://"+socket)
			t.Setenv("DOCKER_API_VERSION", "1.49")
			t.Setenv("DOCKER_TLS_VERIFY", "")
			t.Setenv("DOCKER_CERT_PATH", "")
			var calls atomic.Int32
			imageID := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(t.Name())))
			daemon := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead && r.URL.Path == "/_ping" {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				query := r.URL.Query()
				switch calls.Add(1) {
				case 1:
					if r.Method == http.MethodPost && r.URL.Path == "/v1.49/images/create" && len(query) == 3 &&
						query.Get("fromImage") == strings.TrimSuffix(template.Image, ":latest") && query.Get("tag") == "latest" && query.Get("platform") == "linux/amd64" {
						_, _ = fmt.Fprintln(w, `{"id":"aaaaaaaaaaaa","status":"Already exists"}`)
						_, _ = fmt.Fprintln(w, `{"status":"Image is up to date"}`)
						return
					}
				case 2:
					var platform map[string]string
					if r.Method == http.MethodGet && r.URL.Path == "/v1.49/images/"+template.Image+"/json" && len(query) == 1 &&
						json.Unmarshal([]byte(query.Get("platform")), &platform) == nil && reflect.DeepEqual(platform, map[string]string{"os": "linux", "architecture": "amd64"}) {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"Id": imageID, "Os": "linux", "Architecture": "amd64",
							"Config": map[string]any{"Healthcheck": map[string]any{"Test": []string{"CMD", "true"}}},
						})
						return
					}
				}
				t.Errorf("unexpected Docker operation: %s %s", r.Method, r.URL.RequestURI())
				http.Error(w, "unexpected Docker operation", http.StatusBadRequest)
			})}
			go func() { _ = daemon.Serve(listener) }()
			t.Cleanup(func() { _ = daemon.Close() })

			live := &settingsRuntime{owner: "test-owner"}
			var updates []docker.ImagePreparationUpdate
			got, err := live.PrepareComputerImage(t.Context(), cfg, func(update docker.ImagePreparationUpdate) {
				updates = append(updates, update)
			})
			if err != nil || got != imageID || calls.Load() != 2 {
				t.Fatalf("prepare %s = %q, %v with %d Docker calls; want %s after pull and inspect", template.Image, got, err, calls.Load(), imageID)
			}
			want := []docker.ImagePreparationUpdate{
				{Phase: "pulling"},
				{Layer: docker.ImagePullLayer{ID: "aaaaaaaaaaaa", Status: "cached"}},
				{Phase: "verifying"},
			}
			if !reflect.DeepEqual(updates, want) {
				t.Fatalf("preparation updates = %+v, want %+v", updates, want)
			}
		})
	}
}

func TestLocalComputerPreviewBindsExactRetainedID(t *testing.T) {
	ctx := t.Context()
	layout, loc := bootstrapLayout(t)
	cfg, err := factorySettings(layout, loc)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Mode = config.ExecModeLocal
	cfg.MCPServers = map[string]config.MCPServerCfg{}
	const owner = "retained-computer-test-owner"
	if err := initializeSettings(loc, cfg, false, owner, "factory", true); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc, err := settings.New(ctx, db, loc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	cfg, err = svc.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	busy := inflight.New()
	spec := runtimeview.Spec{Mode: cfg.Mode}
	live := &settingsRuntime{cfg: cfg, spec: spec, owner: owner, busy: busy,
		registry: runtimeview.NewRegistry(spec), mcp: mcpclient.NewManager(), managed: execution.NewDispatcher(ctx, cfg, busy)}
	t.Cleanup(live.mcp.Close)
	t.Cleanup(live.managed.Close)
	if err := svc.Activate(ctx, cfg, live); err != nil {
		t.Fatal(err)
	}

	// Use a short Unix socket path to exercise the real Docker client on both
	// Darwin and Linux. Preview must not perform any mutating request.
	dir, err := os.MkdirTemp("/tmp", "ab-docker-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "d")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", "unix://"+socket)
	t.Setenv("DOCKER_API_VERSION", "1.44")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	var inventory atomic.Int32
	id, name := strings.Repeat("c", 64), "/"+ownedDockerComputerName(owner)
	daemon := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		labels := map[string]string{"managed-by": "agentcomputer", "agentcomputer.owner": owner, "agentcomputer.strategy": "persistent", "agentcomputer.role": "computer-v1"}
		if r.URL.Path == "/_ping" && (r.Method == http.MethodHead || r.Method == http.MethodGet) {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/v1.44/containers/json":
				listed := []map[string]any{}
				if kind := inventory.Load(); kind != 0 {
					if kind == 2 {
						labels["agentcomputer.owner"] = "foreign-owner"
					}
					listed = append(listed, map[string]any{"Id": id, "Names": []string{name}, "Labels": labels})
				}
				_ = json.NewEncoder(w).Encode(listed)
				return
			case "/v1.44/containers/" + id + "/json":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": name,
					"Config": map[string]any{"Labels": labels}, "State": map[string]any{"Status": "paused", "Running": true, "Paused": true}})
				return
			}
		}
		t.Errorf("unexpected Docker operation: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected Docker operation", http.StatusBadRequest)
	})}
	go func() { _ = daemon.Serve(listener) }()
	t.Cleanup(func() { _ = daemon.Close() })

	draft := settings.Request{BaseRevision: 1, Scope: "computer", IdempotencyKey: "save-local-computer-policy",
		Changes: map[string]json.RawMessage{"docker_execution.memory": json.RawMessage(`"4g"`)}}
	preview := func(wantID string, wantState settings.ComputerState) settings.Plan {
		t.Helper()
		plan, err := svc.Preview(ctx, draft)
		if err != nil || len(plan.Groups) != 1 || plan.Groups[0].ComputerID != wantID || plan.Groups[0].ComputerState != wantState {
			t.Fatalf("preview groups = %+v, %v; want ID %q and state %s", plan.Groups, err, wantID, wantState)
		}
		return plan
	}
	absent := preview("", settings.ComputerStateOnDemand)
	inventory.Store(1)
	retained := preview(id, settings.ComputerStateRetained)
	if retained.Confirmation != absent.Confirmation || !live.Inspect().ComputerExists {
		t.Fatal("save-only confirmation should not authorize changes to the retained Computer")
	}
	inventory.Store(2)
	preview("unverified", settings.ComputerStateUnverified)
	inventory.Store(1)
	draft.Confirmation = retained.Confirmation
	saved, err := svc.Save(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.ApplySaved(ctx, settings.ApplyRequest{Revision: saved.TargetRevision, ApplyScope: "computer", IdempotencyKey: "apply-local-computer-policy"})
	var problem *settings.Error
	if !errors.As(err, &problem) || problem.Type != "no_changes" {
		t.Fatalf("local mode should refuse applying saved Computer creation policy: %v", err)
	}
	if got, runner := live.Computer(); runner != nil || !got.IsLocalMode() || got.DockerExecution.Memory != cfg.DockerExecution.Memory || svc.Desired().DockerExecution.Memory != "4g" {
		t.Fatalf("local mode should only save later creation policy, got mode=%s and runner=%v", got.Mode, runner)
	}
	if _, err := os.Lstat(filepath.Join(cfg.DockerExecution.StateDir, "computer.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview or absent/unknown apply opened a runner: %v", err)
	}
}

type settingsAdmissionRunner struct {
	docker.ContainerRunner
	entered chan struct{}
	finish  chan struct{}
	calls   atomic.Int32
}

func (r *settingsAdmissionRunner) RunBashCommand(ctx context.Context, _ string, _ string, _ []docker.VolumeMount, _ *docker.RunOptions, _ execopts.Options) (string, string, int, error) {
	r.calls.Add(1)
	if r.entered != nil {
		close(r.entered)
		select {
		case <-r.finish:
		case <-ctx.Done():
			return "", "", 1, ctx.Err()
		}
	}
	return "accepted old work", "", 0, nil
}

func newSettingsAdmissionRuntime(t *testing.T) (*settingsRuntime, settings.Location) {
	t.Helper()
	layout, loc := bootstrapLayout(t)
	cfg, err := factorySettings(layout, loc)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MCPServers = map[string]config.MCPServerCfg{}
	cfg.ExecutionSpecs.LocalRestricted.Enabled = false
	cfg.Filesystem.AllowedDirectories = []string{layout.WorkspaceDir}
	runner := &settingsAdmissionRunner{}
	shell, err := executor.NewShellExecutor(cfg, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, err := executor.NewCodeExecutor(cfg, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	files, err := mcpserver.NewFilesystemOps(cfg)
	if err != nil {
		t.Fatal(err)
	}
	spec := runtimeview.Spec{Mode: cfg.Mode, Shell: shell, Code: code, Filesystem: files}
	busy := inflight.New()
	live := &settingsRuntime{cfg: cfg, spec: spec, runner: runner, owner: "admission-test", busy: busy,
		computerBlocked: new(atomic.Bool), registry: runtimeview.NewRegistry(spec), mcp: mcpclient.NewManager(),
		managed: execution.NewDispatcher(t.Context(), cfg, busy)}
	live.mcp.Start(t.Context(), cfg.MCPServers, cfg.Mode)
	t.Cleanup(live.mcp.Close)
	t.Cleanup(live.managed.Close)
	return live, loc
}

func settingsRuntimeRequest(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer token")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func settingsRuntimeMCPCall(t *testing.T, h http.Handler, name string, args any) mcp.CallToolResult {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	w := settingsRuntimeRequest(h, "POST", "/mcp", string(body))
	var out struct {
		Result *mcp.CallToolResult `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || out.Result == nil {
		t.Fatalf("MCP response: %d %s (%v)", w.Code, w.Body, err)
	}
	return *out.Result
}

func settingsRuntimeMCP(live *settingsRuntime) http.Handler {
	return server.NewStreamableHTTPServer(mcpserver.NewServerWithRuntime(live.registry, "token", nil, nil),
		server.WithStateLess(true), server.WithDisableStreaming(true), server.WithHTTPContextFunc(mcpserver.HTTPContextFunc))
}

func TestSettingsRuntimeAdmissionHeldUntilSettlement(t *testing.T) {
	for _, key := range []string{"environment", "filesystem", "tools", "restricted_policy", "execution_specs", "computer_idle"} {
		for _, committed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/committed=%t", key, committed), func(t *testing.T) {
				live, _ := newSettingsAdmissionRuntime(t)
				target := live.cfg.Clone()
				if key == "restricted_policy" || key == "execution_specs" {
					// Even on Darwin the real owner must deny by admission policy,
					// not accidentally by a platform-unavailable backend.
					live.cfg.ExecutionSpecs.LocalRestricted.Enabled = true
					if err := live.managed.UpdatePolicy(t.Context(), live.cfg); err != nil {
						t.Fatal(err)
					}
					target.ExecutionSpecs.LocalRestricted.Enabled = true
					target.ExecutionSpecs.MaxActiveExecutions++
				}
				settle, err := live.ApplyStaged(t.Context(), settings.Group{Key: key}, target, func(string, bool) error { return nil })
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { settle(false) })
				if !live.MaintenanceBusy() {
					t.Fatal("maintenance lease released before settlement")
				}
				check := func(closed bool) {
					t.Helper()
					view := live.registry.Current()
					wantExec := key != "filesystem" && key != "execution_specs"
					wantFiles := key == "filesystem" || key == "tools"
					if view.Draining(view.ShellScope) != (closed && wantExec) || view.Draining(view.FilesystemScope) != (closed && wantFiles) {
						t.Fatal("wrong scope admission", view)
					}
					if key == "restricted_policy" || key == "execution_specs" {
						_, e := live.managed.Execute(t.Context(), &execution.Request{Kind: "shell", Source: "true"})
						if closed && (e == nil || e.Code != "backend_disabled") {
							t.Fatalf("v2 was not held: %+v", e)
						}
						if !closed && !live.managed.CurrentOccupancy().Enabled {
							t.Fatal("successful settlement left v2 disabled")
						}
					}
					if settingsRuntimeRequest(api.NewRouterWithRuntime(live.registry, "token", nil, nil), "GET", "/health", "").Code != 200 {
						t.Fatal("unrelated metadata recovery route was blocked")
					}
				}
				check(true)
				settle(committed)
				check(!committed)
				settle(!committed)
				check(!committed)
				if live.MaintenanceBusy() {
					t.Fatal("settlement retained the global maintenance lease")
				}
			})
		}
	}
}

func TestSettingsRuntimeCanceledDrainPreservesAcceptedWork(t *testing.T) {
	live, _ := newSettingsAdmissionRuntime(t)
	runner := live.runner.(*settingsAdmissionRunner)
	runner.entered, runner.finish = make(chan struct{}), make(chan struct{})
	finishOld := sync.OnceFunc(func() { close(runner.finish) })
	t.Cleanup(finishOld)
	rest := api.NewRouterWithRuntime(live.registry, "token", nil, nil)
	old := make(chan *httptest.ResponseRecorder, 1)
	go func() { old <- settingsRuntimeRequest(rest, "POST", "/exec/shell", `{"command":"old"}`) }()
	select {
	case <-runner.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("old work did not start")
	}
	ctx, cancel := context.WithCancel(t.Context())
	settle, err := live.ApplyStaged(ctx, settings.Group{Key: "environment"}, live.cfg.Clone(), func(string, bool) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled drain: %v", err)
	}
	if !live.registry.Current().Draining(runtimeview.ScopeExecution) {
		t.Fatal("admission reopened before failed result settlement")
	}
	settle(false)
	if live.registry.Current().Draining(runtimeview.ScopeExecution) || live.registry.Current().Generation != 1 {
		t.Fatal("benign canceled drain quarantined or published")
	}
	finishOld()
	select {
	case w := <-old:
		if w.Code != 200 || !strings.Contains(w.Body.String(), "accepted old work") {
			t.Fatalf("old work canceled: %d %s", w.Code, w.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old work did not complete")
	}
	if runner.calls.Load() != 1 {
		t.Fatal("runtime replayed accepted work")
	}
}

func TestSettingsRuntimePublishedEnvironmentKeepsExecutionControlled(t *testing.T) {
	live, _ := newSettingsAdmissionRuntime(t)
	runner := live.runner.(*settingsAdmissionRunner)
	runner.entered, runner.finish = make(chan struct{}), make(chan struct{})
	finishOld := sync.OnceFunc(func() { close(runner.finish) })
	t.Cleanup(finishOld)
	rest, wire := api.NewRouterWithRuntime(live.registry, "token", nil, nil), settingsRuntimeMCP(live)
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- settingsRuntimeRequest(rest, "POST", "/exec/shell", `{"command":"old"}`) }()
	select {
	case <-runner.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("old work did not start")
	}
	target := live.cfg.Clone()
	target.Mode = config.ExecModeLocal
	type result struct {
		settle func(bool)
		err    error
	}
	applied := make(chan result, 1)
	draining := make(chan struct{}, 1)
	go func() {
		settle, err := live.ApplyStaged(t.Context(), settings.Group{Key: "environment", Units: []string{"mode"}}, target,
			func(string, bool) error { draining <- struct{}{}; return nil })
		applied <- result{settle, err}
	}()
	select {
	case <-draining:
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not start")
	}
	check := func() {
		t.Helper()
		if w := settingsRuntimeRequest(rest, "POST", "/exec/shell", `{"command":"must not run"}`); w.Code != 503 {
			t.Fatalf("REST execution reopened: %d %s", w.Code, w.Body)
		}
		if got := settingsRuntimeMCPCall(t, wire, mcpserver.ToolNameShell, map[string]any{"command": "must not run"}); !got.IsError {
			t.Fatal("MCP execution reopened")
		}
		if w := settingsRuntimeRequest(rest, "POST", "/file/list_allowed_directories", ""); w.Code != 200 {
			t.Fatal("environment quarantined unaffected filesystem")
		}
	}
	check()
	finishOld()
	select {
	case w := <-first:
		if w.Code != 200 {
			t.Fatalf("old execution canceled: %d %s", w.Code, w.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old work did not complete")
	}
	var done result
	select {
	case done = <-applied:
	case <-time.After(5 * time.Second):
		t.Fatal("environment did not publish")
	}
	if done.err != nil {
		t.Fatal(done.err)
	}
	t.Cleanup(func() { done.settle(false) })
	if live.registry.Current().Mode != config.ExecModeLocal || !live.computerBlocked.Load() {
		t.Fatal("target was not published with Computer held")
	}
	check() // runtime succeeded, but no durable settlement yet
	done.settle(false)
	done.settle(true) // an accidental duplicate must not reopen quarantine
	check()
	if live.registry.Current().Mode != config.ExecModeLocal || !live.computerBlocked.Load() || runner.calls.Load() != 1 {
		t.Fatal("failed settlement rolled back or replayed the environment")
	}
}

func TestSettingsRuntimeToolPolicyHoldsExternallyOwnedCalls(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%t", committed), func(t *testing.T) {
			live, _ := newSettingsAdmissionRuntime(t)
			live.cfg.DisabledTools = []string{"external"}
			live.spec.DisabledTools = live.cfg.DisabledTools
			live.registry.Publish(live.spec)
			srv := mcpserver.NewServerWithRuntime(live.registry, "token", nil, nil)
			var calls atomic.Int32
			srv.AddTool(mcp.NewTool("external"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				calls.Add(1)
				return mcp.NewToolResultText("external"), nil
			})
			srv.AddTool(mcp.NewTool("unaffected"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("unaffected"), nil
			})
			wire := server.NewStreamableHTTPServer(srv, server.WithStateLess(true), server.WithDisableStreaming(true), server.WithHTTPContextFunc(mcpserver.HTTPContextFunc))
			target := live.cfg.Clone()
			target.DisabledTools = nil
			settle, err := live.ApplyStaged(t.Context(), settings.Group{Key: "tools"}, target, func(string, bool) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { settle(false) })
			if !settingsRuntimeMCPCall(t, wire, "external", map[string]any{}).IsError || calls.Load() != 0 {
				t.Fatal("newly enabled external tool admitted before result settlement")
			}
			if settingsRuntimeMCPCall(t, wire, "unaffected", map[string]any{}).IsError {
				t.Fatal("unaffected external tool blocked")
			}
			settle(committed)
			if got := settingsRuntimeMCPCall(t, wire, "external", map[string]any{}); got.IsError == committed {
				t.Fatal("wrong external tool settlement admission")
			}
		})
	}
}

func TestSettingsRuntimePreparationFailureDoesNotQuarantine(t *testing.T) {
	for _, key := range []string{"filesystem", "restricted_policy", "execution_specs"} {
		t.Run(key, func(t *testing.T) {
			live, _ := newSettingsAdmissionRuntime(t)
			target := live.cfg.Clone()
			if key == "filesystem" {
				target.Filesystem.AllowedDirectories = []string{filepath.Join(live.cfg.Filesystem.AllowedDirectories[0], "missing-directory")}
			} else {
				target.ExecutionSpecs.MaxActiveExecutions = 0
			}
			settle, err := live.ApplyStaged(t.Context(), settings.Group{Key: key}, target, func(string, bool) error { return nil })
			if err == nil {
				t.Fatal("invalid preparation succeeded")
			}
			settle(false)
			view := live.registry.Current()
			if view.Generation != 1 || view.Draining(view.ShellScope) || view.Draining(view.FilesystemScope) || live.MaintenanceBusy() {
				t.Fatal("preparation failure broke old admission")
			}
		})
	}
}

// The wrapper pauses only the result handoff; the actual settingsRuntime and
// settings worker perform all preparation, publication and DB settlement.
type settingsResultFaultRuntime struct {
	*settingsRuntime
	published  chan struct{}
	finish     chan struct{}
	settled    chan bool
	settlement func(bool) // Actual runtime callback, for duplicate-settlement checks.
}

func (r *settingsResultFaultRuntime) ApplyStaged(ctx context.Context, g settings.Group, c *config.Config, p settings.Progress) (func(bool), error) {
	settle, err := r.settingsRuntime.ApplyStaged(ctx, g, c, p)
	r.settlement = settle
	if err == nil {
		close(r.published)
		<-r.finish
	}
	return func(committed bool) { settle(committed); r.settled <- committed }, err
}

func TestSettingsRuntimeResultCommitFaultQuarantinesPublishedFilesystem(t *testing.T) {
	live, loc := newSettingsAdmissionRuntime(t)
	if err := initializeSettings(loc, live.cfg, false, live.owner, "factory", true); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc, err := settings.New(t.Context(), db, loc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	fault := &settingsResultFaultRuntime{settingsRuntime: live, published: make(chan struct{}), finish: make(chan struct{}), settled: make(chan bool, 1)}
	closeHandoff := sync.OnceFunc(func() { close(fault.finish) })
	t.Cleanup(closeHandoff)
	if err := svc.Activate(t.Context(), live.cfg, fault); err != nil {
		t.Fatal(err)
	}
	// Fail the real final transaction at COMMIT, after checkpoint and operation
	// writes succeeded, without disturbing the save/preparation transactions.
	if err := db.Write(t.Context(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(t.Context(), `CREATE TABLE result_parent(id INTEGER PRIMARY KEY);
		 CREATE TABLE result_fault(id INTEGER REFERENCES result_parent(id) DEFERRABLE INITIALLY DEFERRED);
		 CREATE TRIGGER result_commit_fault AFTER UPDATE ON settings_checkpoints WHEN NEW.source_revision=2
		 BEGIN INSERT INTO result_fault VALUES(1); END;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	oldView, releaseOld, err := live.registry.Acquire(func(s runtimeview.Snapshot) runtimeview.Scope { return s.FilesystemScope })
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOld()
	oldRoot := live.cfg.Filesystem.AllowedDirectories[0]
	oldPath := filepath.Join(oldRoot, "accepted.txt")
	if err := os.WriteFile(oldPath, []byte("old filesystem retained"), 0600); err != nil {
		t.Fatal(err)
	}
	nextRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal([]string{nextRoot})
	op, err := svc.Save(t.Context(), settings.Request{BaseRevision: 1, Scope: "filesystem", Apply: true, IdempotencyKey: "filesystem-result-commit-fault", Changes: map[string]json.RawMessage{"filesystem.allowed_directories": body}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-fault.published:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not publish")
	}
	rest, wire := api.NewRouterWithRuntime(live.registry, "token", nil, nil), settingsRuntimeMCP(live)
	check := func() {
		t.Helper()
		if w := settingsRuntimeRequest(rest, "POST", "/file/list_allowed_directories", ""); w.Code != 503 {
			t.Fatalf("REST reopened mutated files: %d %s", w.Code, w.Body)
		}
		if got := settingsRuntimeMCPCall(t, wire, mcpserver.ToolNameListAllowedDirectories, map[string]any{}); !got.IsError {
			t.Fatal("MCP reopened mutated files")
		}
		if live.registry.Current().Filesystem == oldView.Filesystem {
			t.Fatal("runtime silently rolled back the published filesystem")
		}
		if _, release, err := live.registry.Acquire(func(s runtimeview.Snapshot) runtimeview.Scope { return s.ShellScope }); err != nil {
			t.Fatal("unaffected execution quarantined")
		} else {
			release()
		}
		if w := settingsRuntimeRequest(rest, "GET", "/health", ""); w.Code != 200 {
			t.Fatal("metadata recovery blocked")
		}
	}
	check()
	closeHandoff()
	select {
	case committed := <-fault.settled:
		if committed {
			t.Fatal("failed COMMIT marked success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not settle")
	}
	check()
	if db.IsReady() || live.MaintenanceBusy() {
		t.Fatal("failed result did not fail storage closed or release maintenance")
	}
	if _, err := svc.Save(t.Context(), settings.Request{BaseRevision: 2, Scope: "filesystem", IdempotencyKey: "no-automatic-retry"}); err == nil {
		t.Fatal("failed storage accepted another mutation")
	}
	// The previously admitted request still owns the old filesystem snapshot.
	if content, err := oldView.Filesystem.Read(fsops.ReadRequest{Path: oldPath, Encoding: fsops.EncodingText}); err != nil || content.Content != "old filesystem retained" {
		t.Fatalf("accepted old filesystem invalidated: %+v %v", content, err)
	}
	svc.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	if err := recovered.Read(t.Context(), func(tx *sql.Tx) error {
		var revision int64
		var status string
		if err := tx.QueryRowContext(t.Context(), "SELECT source_revision FROM settings_checkpoints WHERE unit_key='filesystem'").Scan(&revision); err != nil {
			return err
		}
		if err := tx.QueryRowContext(t.Context(), "SELECT status FROM settings_operations WHERE operation_id=?", op.ID).Scan(&status); err != nil {
			return err
		}
		if revision != 1 || status == "applied" {
			t.Fatalf("failed result persisted success: revision=%d status=%s", revision, status)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type settingsMCPPolicyCall struct {
	entered chan struct{}
	finish  chan struct{}
	done    chan *httptest.ResponseRecorder
	release func()
	calls   atomic.Int32
	result  *httptest.ResponseRecorder // Only the test goroutine reads/writes this.
}

type settingsMCPPolicyUpstream struct {
	url               string
	calls             map[string]*settingsMCPPolicyCall
	initializes       atomic.Int32
	deletes           atomic.Int32
	pings             atomic.Int32
	pinged            chan struct{}
	initializeEntered chan struct{}
	initializeDone    chan struct{}
	releaseInitialize func()
}

func newSettingsMCPPolicyUpstream(t *testing.T, holdInitialize bool) *settingsMCPPolicyUpstream {
	t.Helper()
	u := &settingsMCPPolicyUpstream{calls: map[string]*settingsMCPPolicyCall{}, pinged: make(chan struct{}, 1),
		initializeEntered: make(chan struct{}), initializeDone: make(chan struct{})}
	initializeFinish := make(chan struct{})
	u.releaseInitialize = sync.OnceFunc(func() { close(initializeFinish) })
	for _, id := range []string{"old", "during", "after"} {
		call := &settingsMCPPolicyCall{entered: make(chan struct{}), finish: make(chan struct{}), done: make(chan *httptest.ResponseRecorder, 1)}
		call.release = sync.OnceFunc(func() { close(call.finish) })
		u.calls[id] = call
	}
	entered, initialized := sync.OnceFunc(func() { close(u.initializeEntered) }), sync.OnceFunc(func() { close(u.initializeDone) })
	hooks := &server.Hooks{}
	hooks.AddBeforeInitialize(func(ctx context.Context, _ any, _ *mcp.InitializeRequest) {
		u.initializes.Add(1)
		entered()
		defer initialized()
		if holdInitialize {
			select {
			case <-initializeFinish:
			case <-ctx.Done():
			}
		}
	})
	hooks.AddBeforePing(func(context.Context, any, *mcp.PingRequest) {
		u.pings.Add(1)
		select {
		case u.pinged <- struct{}{}:
		default:
		}
	})
	upstream := server.NewMCPServer("settings-policy-upstream", "1.0.0", server.WithToolCapabilities(true), server.WithHooks(hooks))
	upstream.AddTool(mcp.NewTool("block", mcp.WithString("id", mcp.Required())), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, err := req.RequireString("id")
		call := u.calls[id]
		if err != nil || call == nil {
			return mcp.NewToolResultError("unknown blocking call"), nil
		}
		if call.calls.Add(1) == 1 {
			close(call.entered)
		}
		select {
		case <-call.finish:
			return mcp.NewToolResultText("released " + id), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	upstream.AddTool(mcp.NewTool("echo"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("unrelated service works"), nil
	})
	protocol := server.NewStreamableHTTPServer(upstream, server.WithDisableStreaming(true))
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			u.deletes.Add(1)
		}
		protocol.ServeHTTP(w, r)
	}))
	u.url = httpServer.URL
	t.Cleanup(func() {
		u.releaseInitialize()
		for _, call := range u.calls {
			call.release()
		}
		httpServer.Close()
	})
	return u
}

type settingsMCPPolicyFixture struct {
	live            *settingsRuntime
	loc             settings.Location
	db              *storage.DB
	svc             *settings.Service
	fault           *settingsResultFaultRuntime
	wire            http.Handler
	upstream, other *settingsMCPPolicyUpstream
	initial, target config.MCPServerCfg
	finish          func()
}

func newSettingsMCPPolicyFixture(t *testing.T, failCommit, holdInitialize bool) *settingsMCPPolicyFixture {
	t.Helper()
	live, loc := newSettingsAdmissionRuntime(t)
	f := &settingsMCPPolicyFixture{live: live, loc: loc, upstream: newSettingsMCPPolicyUpstream(t, holdInitialize), other: newSettingsMCPPolicyUpstream(t, false)}
	f.initial = config.MCPServerCfg{Transport: "streamable-http", URL: f.upstream.url,
		CallTimeout: "5s", InitTimeout: "5s", HealthInterval: "0s"}
	f.target = f.initial
	f.target.CallTimeout, f.target.InitTimeout, f.target.HealthInterval = "40ms", "10ms", "5ms"
	live.cfg.MCPServers = map[string]config.MCPServerCfg{"policy": f.initial,
		"unrelated": {Transport: "streamable-http", URL: f.other.url, CallTimeout: "5s", InitTimeout: "5s", HealthInterval: "0s"}}
	// The admission fixture has already started its empty manager.
	live.mcp.Close()
	live.mcp = mcpclient.NewManager()
	aggregate := mcpserver.NewServerWithRuntime(live.registry, "token", nil, nil)
	live.mcp.RegisterToolsToServer(aggregate)
	f.wire = server.NewStreamableHTTPServer(aggregate, server.WithStateLess(true), server.WithDisableStreaming(true), server.WithHTTPContextFunc(mcpserver.HTTPContextFunc))
	live.mcp.Start(t.Context(), live.cfg.MCPServers, live.cfg.Mode)
	t.Cleanup(live.mcp.Close)
	if err := initializeSettings(loc, live.cfg, false, live.owner, "factory", true); err != nil {
		t.Fatal(err)
	}
	var err error
	f.db, err = storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.db.Close() })
	f.svc, err = settings.New(t.Context(), f.db, loc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.svc.Close)
	f.fault = &settingsResultFaultRuntime{settingsRuntime: live, published: make(chan struct{}), finish: make(chan struct{}), settled: make(chan bool, 1)}
	f.finish = sync.OnceFunc(func() { close(f.fault.finish) })
	t.Cleanup(f.finish)
	// Cleanup must release the paused handshake before either owner shuts down.
	t.Cleanup(f.upstream.releaseInitialize)
	if err := f.svc.Activate(t.Context(), live.cfg, f.fault); err != nil {
		t.Fatal(err)
	}
	if failCommit {
		// Deferred FK enforcement fails final COMMIT rather than an earlier write.
		if err := f.db.Write(t.Context(), func(conn *sql.Conn) error {
			_, err := conn.ExecContext(t.Context(), `CREATE TABLE policy_result_parent(id INTEGER PRIMARY KEY);
			 CREATE TABLE policy_result_fault(id INTEGER REFERENCES policy_result_parent(id) DEFERRABLE INITIALLY DEFERRED);
			 CREATE TRIGGER policy_result_commit_fault AFTER UPDATE ON settings_checkpoints
			 WHEN NEW.unit_key='mcp:policy:policy' AND NEW.source_revision=2
			 BEGIN INSERT INTO policy_result_fault VALUES(1); END;`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *settingsMCPPolicyFixture) awaitConnected(t *testing.T, name string) mcpclient.RuntimeStatus {
	t.Helper()
	deadline, tick := time.NewTimer(5*time.Second), time.NewTicker(5*time.Millisecond)
	defer deadline.Stop()
	defer tick.Stop()
	for {
		st, ok := f.live.mcp.RuntimeStatus(name)
		if ok && st.State == mcpclient.StateConnected && !st.Connecting && st.AdmissionOpen {
			return st
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("%s did not connect: %+v", name, st)
		}
	}
}

func (f *settingsMCPPolicyFixture) startBlocked(t *testing.T, id string) *settingsMCPPolicyCall {
	t.Helper()
	return f.startBlockedServer(t, "policy", id)
}

func (f *settingsMCPPolicyFixture) startBlockedServer(t *testing.T, name, id string) *settingsMCPPolicyCall {
	t.Helper()
	call := f.upstream.calls[id]
	completed := make(chan struct{})
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": mcpclient.ProxyToolName(name, "block"), "arguments": map[string]any{"id": id}}})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(completed)
		call.done <- settingsRuntimeRequest(f.wire, http.MethodPost, "/mcp", string(body))
	}()
	t.Cleanup(func() {
		call.release()
		select {
		case <-completed:
		case <-time.After(5 * time.Second):
			t.Error("blocking proxy call leaked after cleanup release")
		}
	})
	select {
	case <-call.entered:
	case call.result = <-call.done:
		t.Fatalf("%s was not admitted to upstream: %s", id, call.result.Body)
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not reach upstream", id)
	}
	return call
}

func (c *settingsMCPPolicyCall) assertHeld(t *testing.T) {
	t.Helper()
	// Four target budgets detect early publication without expiring the old call.
	timer := time.NewTimer(160 * time.Millisecond)
	defer timer.Stop()
	select {
	case c.result = <-c.done:
		t.Errorf("old-policy call completed before explicit release: %s", c.result.Body)
		<-timer.C
	case <-timer.C:
	}
}

func (c *settingsMCPPolicyCall) awaitResult(t *testing.T, wantError bool) {
	t.Helper()
	if c.result == nil {
		select {
		case c.result = <-c.done:
		case <-time.After(2 * time.Second):
			t.Fatal("proxy call did not finish")
		}
	}
	var out struct {
		Result *mcp.CallToolResult `json:"result"`
	}
	if err := json.Unmarshal(c.result.Body.Bytes(), &out); err != nil || c.result.Code != http.StatusOK || out.Result == nil {
		t.Fatalf("invalid proxy response: %d %s (%v)", c.result.Code, c.result.Body, err)
	}
	if out.Result.IsError != wantError || wantError && !strings.Contains(c.result.Body.String(), "timed out after 40ms") || !wantError && !strings.Contains(c.result.Body.String(), "released ") {
		t.Errorf("wrong captured timeout/result (wantError=%t): %s", wantError, c.result.Body)
	}
	if c.calls.Load() != 1 {
		t.Errorf("blocking call replayed %d times", c.calls.Load())
	}
}

func (f *settingsMCPPolicyFixture) savePolicy(t *testing.T) *settings.Operation {
	t.Helper()
	req := settings.Request{BaseRevision: 1, Scope: "mcp", Apply: true, IdempotencyKey: "mcp-policy-result",
		Servers: map[string]*config.MCPServerCfg{"policy": &f.target}}
	plan, err := f.svc.Preview(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Groups) != 1 || plan.Groups[0].Key != "mcp:policy" || plan.Groups[0].Strategy != "H" || !reflect.DeepEqual(plan.Groups[0].Units, []string{"mcp:policy:policy"}) {
		t.Fatalf("not a timeout-only policy plan: %+v", plan)
	}
	req.Confirmation = plan.Confirmation
	op, err := f.svc.Save(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.fault.published:
	case <-time.After(5 * time.Second):
		t.Fatal("real runtime did not stage the policy")
	}
	return op
}

func assertSettingsMCPPolicy(t *testing.T, got, want config.MCPServerCfg) {
	t.Helper()
	if got.CallTimeout != want.CallTimeout || got.InitTimeout != want.InitTimeout || got.HealthInterval != want.HealthInterval || got.URL != want.URL || got.Transport != want.Transport {
		t.Errorf("policy/connection = %+v, want %+v", got, want)
	}
}

func assertSettingsMCPPolicyCheckpoint(t *testing.T, db *storage.DB, wantRevision int64, want config.MCPServerCfg, operationID string, wantApplied bool) {
	t.Helper()
	if err := db.Read(t.Context(), func(tx *sql.Tx) error {
		for _, part := range []string{"policy", "connection", "admission"} {
			var revision int64
			var body []byte
			if err := tx.QueryRowContext(t.Context(), "SELECT source_revision,config_json FROM settings_checkpoints WHERE unit_key=?", "mcp:policy:"+part).Scan(&revision, &body); err != nil {
				return err
			}
			wantRev := int64(1)
			if part == "policy" {
				wantRev = wantRevision
				var projection struct {
					Definition config.MCPServerCfg `json:"definition"`
				}
				if err := json.Unmarshal(body, &projection); err != nil {
					return err
				}
				got := projection.Definition
				if got.CallTimeout != want.CallTimeout || got.InitTimeout != want.InitTimeout || got.HealthInterval != want.HealthInterval {
					t.Errorf("checkpoint policy = %+v, want %+v", got, want)
				}
			}
			if revision != wantRev {
				t.Errorf("%s checkpoint revision=%d, want %d", part, revision, wantRev)
			}
		}
		if operationID != "" {
			var status string
			if err := tx.QueryRowContext(t.Context(), "SELECT status FROM settings_operations WHERE operation_id=?", operationID).Scan(&status); err != nil {
				return err
			}
			if (status == "applied") != wantApplied {
				t.Errorf("operation status=%s, wantApplied=%t", status, wantApplied)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *settingsMCPPolicyFixture) assertNoReconnect(t *testing.T) {
	t.Helper()
	for _, upstream := range []*settingsMCPPolicyUpstream{f.upstream, f.other} {
		if upstream.initializes.Load() != 1 || upstream.deletes.Load() != 0 {
			t.Errorf("policy staging/settlement reconnected or retired HTTP transport: initialize=%d DELETE=%d", upstream.initializes.Load(), upstream.deletes.Load())
		}
	}
	if result := settingsRuntimeMCPCall(t, f.wire, mcpclient.ProxyToolName("unrelated", "echo"), map[string]any{}); result.IsError {
		t.Error("unrelated MCP service was blocked")
	}
}

func (f *settingsMCPPolicyFixture) assertIdempotentShutdown(t *testing.T) {
	t.Helper()
	f.live.mcp.Close()
	f.live.mcp.Close()
	for _, upstream := range []*settingsMCPPolicyUpstream{f.upstream, f.other} {
		if upstream.initializes.Load() != 1 || upstream.deletes.Load() != 1 {
			t.Errorf("shutdown duplicated HTTP lifecycle: initialize=%d DELETE=%d", upstream.initializes.Load(), upstream.deletes.Load())
		}
	}
}

func (f *settingsMCPPolicyFixture) settlePolicy(t *testing.T, committed bool) {
	t.Helper()
	f.finish()
	select {
	case got := <-f.fault.settled:
		if got != committed {
			t.Fatalf("worker settlement=%t, want %t", got, committed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not settle the real final transaction")
	}
	before, _ := f.live.mcp.RuntimeStatus("policy")
	// The settled notification synchronizes the callback; duplicate decisions stay inert.
	f.fault.settlement(!committed)
	f.fault.settlement(committed)
	after, _ := f.live.mcp.RuntimeStatus("policy")
	if before.Generation != after.Generation || before.AdmissionOpen != after.AdmissionOpen || f.live.MaintenanceBusy() {
		t.Error("duplicate callback changed policy/admission or retained maintenance")
	}
}

func TestSettingsRuntimeMCPPolicyWaitsForFinalCommit(t *testing.T) {
	for _, failCommit := range []bool{false, true} {
		name := "success"
		if failCommit {
			name = "final_COMMIT_failure"
		}
		t.Run(name, func(t *testing.T) {
			f := newSettingsMCPPolicyFixture(t, failCommit, false)
			before := f.awaitConnected(t, "policy")
			f.awaitConnected(t, "unrelated")
			old := f.startBlocked(t, "old")
			op := f.savePolicy(t)
			assertSettingsMCPPolicy(t, f.svc.Effective().MCPServers["policy"], f.initial)
			assertSettingsMCPPolicy(t, f.svc.Desired().MCPServers["policy"], f.target)
			assertSettingsMCPPolicyCheckpoint(t, f.db, 1, f.initial, op.ID, false)
			during := f.startBlocked(t, "during")
			old.assertHeld(t)
			during.assertHeld(t)
			st, _ := f.live.mcp.RuntimeStatus("policy")
			if !st.AdmissionOpen || st.Draining || st.ReclaimPending || st.Reclaimed || st.Active != 2 || st.Generation != before.Generation {
				t.Errorf("staging quarantined or published over the old safe connection: %+v", st)
			}
			if f.upstream.pings.Load() != 0 {
				t.Error("target health scheduling escaped before durable settlement")
			}
			f.assertNoReconnect(t)
			if _, err := f.live.mcp.ApplyServer(t.Context(), "policy", &f.target); !errors.Is(err, mcpclient.ErrLifecycleBusy) {
				t.Errorf("pending policy accepted another lifecycle mutation: %v", err)
			}
			f.settlePolicy(t, !failCommit)
			want, revision := f.target, int64(2)
			if failCommit {
				want, revision = f.initial, 1
				if f.db.IsReady() {
					t.Error("failed final COMMIT did not FailClosed the shared DB")
				}
				if err := f.db.Read(t.Context(), func(*sql.Tx) error { return nil }); !errors.Is(err, storage.ErrUnavailable) {
					t.Errorf("failed shared DB still admitted reads: %v", err)
				}
				if _, err := f.svc.Save(t.Context(), settings.Request{BaseRevision: 2, Scope: "mcp", IdempotencyKey: "no-retry"}); err == nil {
					t.Error("failed shared DB still admitted Settings writes")
				}
			}
			assertSettingsMCPPolicy(t, f.svc.Effective().MCPServers["policy"], want)
			after := f.startBlocked(t, "after")
			if failCommit {
				after.assertHeld(t)
				after.release()
				after.awaitResult(t, false)
				if f.upstream.pings.Load() != 0 {
					t.Error("failed COMMIT left uncommitted health policy active")
				}
			} else {
				after.awaitResult(t, true) // No release: the new 40ms budget must expire.
				after.release()
				deadline := time.NewTimer(2 * time.Second)
				defer deadline.Stop()
				for f.upstream.pings.Load() < 2 {
					select {
					case <-f.upstream.pinged:
					case <-deadline.C:
						t.Fatal("committed health interval did not start periodic pings")
					}
				}
			}

			old.assertHeld(t)
			during.assertHeld(t)
			old.release()
			during.release()
			old.awaitResult(t, false)
			during.awaitResult(t, false)
			f.assertNoReconnect(t)
			st, _ = f.live.mcp.RuntimeStatus("policy")
			wantGeneration := before.Generation
			if !failCommit {
				wantGeneration++
			}
			if !st.AdmissionOpen || st.State != mcpclient.StateConnected || st.Draining || st.ReclaimPending || st.Active != 0 || st.Generation != wantGeneration {
				t.Errorf("wrong settled policy status: %+v, want generation %d", st, wantGeneration)
			}
			// Reopen the real shared DB to check durable state even after FailClosed.
			f.svc.Close()
			if err := f.db.Close(); err != nil {
				t.Fatal(err)
			}
			recovered, err := storage.Open(f.loc.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			defer recovered.Close()
			assertSettingsMCPPolicyCheckpoint(t, recovered, revision, want, op.ID, !failCommit)
			if failCommit {
				if err := recovered.Read(t.Context(), func(tx *sql.Tx) error {
					var rows int
					if err := tx.QueryRowContext(t.Context(), "SELECT count(*) FROM policy_result_fault").Scan(&rows); err != nil {
						return err
					}
					if rows != 0 {
						t.Error("failed result transaction was not rolled back")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.assertIdempotentShutdown(t)
		})
	}
}

type settingsModeComputer struct{ *settingsAdmissionRunner }

func (r *settingsModeComputer) AcquireComputer(context.Context) (string, func(), error) {
	return strings.Repeat("a", 64), func() {}, nil
}
func (r *settingsModeComputer) ComputerRunning() bool                         { return true }
func (r *settingsModeComputer) SetBeforeFreeze(func(context.Context) error)   {}
func (r *settingsModeComputer) SetFreezeRollback(func(context.Context) error) {}
func (r *settingsModeComputer) SetAfterDestroy(func(context.Context) error)   {}

type settingsModeCleanupFault struct {
	*settingsRuntime
	fail bool
}

func (r *settingsModeCleanupFault) ApplyStaged(ctx context.Context, g settings.Group, cfg *config.Config, p settings.Progress) (func(bool), error) {
	return r.settingsRuntime.ApplyStaged(ctx, g, cfg, func(status string, irreversible bool) error {
		if err := p(status, irreversible); err != nil {
			return err
		}
		if r.fail && strings.Contains(status, `"Step":"mcp_cleanup_complete"`) {
			r.fail = false
			return errors.New("interrupted after verified MCP cleanup")
		}
		return nil
	})
}

func newSettingsModeMCPFixture(t *testing.T, managed, interrupted bool) *settingsMCPPolicyFixture {
	t.Helper()
	live, loc := newSettingsAdmissionRuntime(t)
	f := &settingsMCPPolicyFixture{live: live, loc: loc, upstream: newSettingsMCPPolicyUpstream(t, false)}
	deps := defaultExecutionModeDependencies()
	deps.dockerSupport = func(context.Context) (bool, string) { return true, "" }
	live.modeDependencies = &deps
	f.initial = config.MCPServerCfg{Transport: "streamable-http", URL: f.upstream.url + "/mcp",
		Modes: config.MCPModes{config.ExecModeDocker}, CallTimeout: "1m", InitTimeout: "5s", HealthInterval: "0s"}
	if managed {
		_, port, err := net.SplitHostPort(strings.TrimPrefix(f.upstream.url, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		hostPort, err := strconv.Atoi(port)
		if err != nil {
			t.Fatal(err)
		}
		live.cfg.DockerExecution.HostPorts.PlaywrightMCP = hostPort
		if err := live.cfg.DockerExecution.ResolveOfficialComputer(); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(live.cfg.DockerExecution.StateDir, 0700); err != nil {
			t.Fatal(err)
		}
		f.initial.BearerTokenFile = filepath.Join(live.cfg.DockerExecution.StateDir, "api-token")
		if err := os.WriteFile(f.initial.BearerTokenFile, []byte("fixture-token"), 0600); err != nil {
			t.Fatal(err)
		}
		live.runner = &settingsModeComputer{live.runner.(*settingsAdmissionRunner)}
	}
	live.cfg.MCPServers = map[string]config.MCPServerCfg{"mode-server": f.initial}
	live.mcp.Close()
	live.mcp = mcpclient.NewManager()
	if err := bindComputerMCP(live.cfg, live.runner, live.mcp, live.computerBlocked); err != nil {
		t.Fatal(err)
	}
	aggregate := mcpserver.NewServerWithRuntime(live.registry, "token", nil, nil)
	live.mcp.RegisterToolsToServer(aggregate)
	f.wire = server.NewStreamableHTTPServer(aggregate, server.WithStateLess(true), server.WithDisableStreaming(true), server.WithHTTPContextFunc(mcpserver.HTTPContextFunc))
	live.mcp.Start(t.Context(), live.cfg.MCPServers, live.cfg.Mode)
	t.Cleanup(live.mcp.Close)
	// Managed Computer is deliberately a cold fake; only ordinary HTTP must connect.
	if !managed {
		f.awaitConnected(t, "mode-server")
	}
	if err := initializeSettings(loc, live.cfg, false, live.owner, "factory", true); err != nil {
		t.Fatal(err)
	}
	var err error
	f.db, err = storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.db.Close() })
	f.svc, err = settings.New(t.Context(), f.db, loc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.svc.Close)
	if err := f.svc.Activate(t.Context(), live.cfg, &settingsModeCleanupFault{settingsRuntime: live, fail: interrupted}); err != nil {
		t.Fatal(err)
	}
	return f
}

func settingsModeRequest(revision int64, mode, key string) settings.Request {
	return settings.Request{BaseRevision: revision, Scope: "mode", Apply: true, IdempotencyKey: key,
		Changes: map[string]json.RawMessage{"mode": json.RawMessage(strconv.Quote(mode))}}
}

func assertSettingsModeMCPBlockers(t *testing.T, plan settings.Plan, reason string) {
	t.Helper()
	if len(plan.Groups) != 1 || plan.Groups[0].Key != "environment" || plan.Groups[0].TargetMode != config.ExecModeLocal {
		t.Fatalf("unexpected mode plan: %+v", plan)
	}
	blockers := plan.Groups[0].BlockingMCP
	if reason == "" {
		if len(blockers) != 0 {
			t.Fatalf("verified disabled MCP still blocks mode: %+v", blockers)
		}
		return
	}
	want := []settings.MCPModeBlocker{{Server: "mode-server", Reason: reason}}
	if !reflect.DeepEqual(blockers, want) {
		t.Fatalf("mode blockers = %+v, want %+v", blockers, want)
	}
}

func assertSettingsModeBlocked(t *testing.T, err error) {
	t.Helper()
	var typed *settings.Error
	if !errors.As(err, &typed) || typed.Status != http.StatusConflict || typed.Type != "mcp_mode_blocked" {
		t.Errorf("mode error = %v, want typed mcp_mode_blocked/409", err)
	}
}

func settingsModeStoreState(t *testing.T, db *storage.DB) [3]int64 {
	t.Helper()
	var state [3]int64
	if err := db.Read(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT desired_revision,
			(SELECT count(*) FROM settings_revisions), (SELECT count(*) FROM settings_operations)
			FROM settings_meta WHERE singleton=1`).Scan(&state[0], &state[1], &state[2])
	}); err != nil {
		t.Fatal(err)
	}
	return state
}

func awaitSettingsModeOperation(t *testing.T, f *settingsMCPPolicyFixture, id string) *settings.Operation {
	t.Helper()
	deadline, tick := time.NewTimer(5*time.Second), time.NewTicker(5*time.Millisecond)
	defer deadline.Stop()
	defer tick.Stop()
	for {
		op, err := f.svc.Operation(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		var workerActive bool
		if err := f.db.Read(t.Context(), func(tx *sql.Tx) error {
			return tx.QueryRowContext(t.Context(), "SELECT worker_active FROM settings_operations WHERE operation_id=?", id).Scan(&workerActive)
		}); err != nil {
			t.Fatal(err)
		}
		// Verified cleanup can remain pending after a post-receipt failure;
		// worker completion, not an applied-only status, is the terminal boundary.
		if !workerActive && !op.Cancelable && !f.live.MaintenanceBusy() {
			return op
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatal("settings operation did not settle and release maintenance", op)
		}
	}
}

func saveSettingsModeRequest(t *testing.T, f *settingsMCPPolicyFixture, req settings.Request) *settings.Operation {
	t.Helper()
	plan, err := f.svc.Preview(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	op, err := f.svc.Save(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func disableSettingsModeMCP(t *testing.T, f *settingsMCPPolicyFixture, revision int64) *settings.Operation {
	t.Helper()
	entry, disabled := f.initial, false
	entry.Enabled = &disabled
	return saveSettingsModeRequest(t, f, settings.Request{BaseRevision: revision, Scope: "mcp", Apply: true,
		IdempotencyKey: "disable-mode-server", Servers: map[string]*config.MCPServerCfg{"mode-server": &entry}})
}

func assertSettingsModeMCPDisabled(t *testing.T, f *settingsMCPPolicyFixture) {
	t.Helper()
	st, ok := f.live.mcp.RuntimeStatus("mode-server")
	if !ok || st.AdmissionOpen || st.Connecting || !st.Reclaimed || st.ReclaimPending || st.Active != 0 {
		t.Fatal("disabled MCP admission/cleanup not preserved", st)
	}
	cfg, _ := f.live.Computer()
	if f.svc.Desired().MCPServers["mode-server"].IsEnabled() || f.svc.Effective().MCPServers["mode-server"].IsEnabled() ||
		cfg.MCPServers["mode-server"].IsEnabled() {
		t.Fatal("mode operation reenabled the explicitly disabled MCP")
	}
	if len(f.svc.PendingMCPCleanups()) != 0 || len(f.live.Inspect().MCPPendingCleanup) != 0 {
		t.Fatal("verified cleanup still reported as pending")
	}
}

func TestSettingsRuntimeModeDepartureWithDockerMCP(t *testing.T) {
	for _, test := range []struct{ managed, interrupted bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		t.Run(fmt.Sprintf("managed=%t/interrupted=%t", test.managed, test.interrupted), func(t *testing.T) {
			f := newSettingsModeMCPFixture(t, test.managed, test.interrupted)
			req := settingsModeRequest(1, config.ExecModeLocal, "depart-docker")
			plan, err := f.svc.Preview(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			assertSettingsModeMCPBlockers(t, plan, "enabled")
			store, desired, effective, view := settingsModeStoreState(t, f.db), f.svc.Desired(), f.svc.Effective(), f.live.registry.Current()
			before, _ := f.live.mcp.RuntimeStatus("mode-server")
			req.Confirmation = plan.Confirmation
			op, err := f.svc.Save(t.Context(), req)
			assertSettingsModeBlocked(t, err)
			after, _ := f.live.mcp.RuntimeStatus("mode-server")
			if op != nil || settingsModeStoreState(t, f.db) != store || !reflect.DeepEqual(f.svc.Desired(), desired) ||
				!reflect.DeepEqual(f.svc.Effective(), effective) || !reflect.DeepEqual(f.live.registry.Current(), view) ||
				after.Generation != before.Generation || after.AdmissionOpen != before.AdmissionOpen || f.live.MaintenanceBusy() || f.upstream.deletes.Load() != 0 {
				t.Fatal("blocked mode Save created a revision/operation or changed the runtime")
			}

			op = disableSettingsModeMCP(t, f, 1)
			op = awaitSettingsModeOperation(t, f, op.ID)
			wantStatus := "applied"
			if test.interrupted {
				wantStatus = "pending"
				// The injected failure is AFTER the durable cleanup-complete receipt,
				// not a cleanup failure that would still forbid mode departure.
				found := false
				for _, unit := range op.Units {
					found = found || unit.Unit == "mcp:mode-server:admission" && unit.Status == "cleanup_complete"
				}
				if !found {
					t.Fatal("disable did not retain its verified cleanup receipt", op)
				}
			}
			if op.Status != wantStatus || f.svc.Effective().Mode != config.ExecModeDocker {
				t.Fatal("explicit disable unexpectedly changed mode or settlement", op)
			}
			assertSettingsModeMCPDisabled(t, f)
			initializes, deletes := f.upstream.initializes.Load(), f.upstream.deletes.Load()
			if !test.managed && (initializes != 1 || deletes != 1) {
				t.Fatalf("ordinary HTTP was not actually connected/retired: initialize=%d DELETE=%d", initializes, deletes)
			}

			req = settingsModeRequest(2, config.ExecModeLocal, "depart-after-disable")
			plan, err = f.svc.Preview(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			assertSettingsModeMCPBlockers(t, plan, "")
			op = saveSettingsModeRequest(t, f, req)
			op = awaitSettingsModeOperation(t, f, op.ID)
			if op.Status != "applied" || f.svc.Effective().Mode != config.ExecModeLocal || f.live.registry.Current().Mode != config.ExecModeLocal {
				t.Fatal("mode departure after verified disable failed", op)
			}
			assertSettingsModeMCPDisabled(t, f)

			req = settingsModeRequest(3, config.ExecModeDocker, "return-to-docker")
			plan, err = f.svc.Preview(t.Context(), req)
			if err != nil || len(plan.Groups) != 1 || len(plan.Groups[0].BlockingMCP) != 0 {
				t.Fatalf("return preview = %+v, %v", plan, err)
			}
			op = saveSettingsModeRequest(t, f, req)
			op = awaitSettingsModeOperation(t, f, op.ID)
			if op.Status != "applied" || f.svc.Effective().Mode != config.ExecModeDocker || f.live.registry.Current().Mode != config.ExecModeDocker {
				t.Fatal("return to docker failed", op)
			}
			assertSettingsModeMCPDisabled(t, f)
			if f.upstream.initializes.Load() != initializes || f.upstream.deletes.Load() != deletes {
				t.Fatal("mode departure/return reconnected or retired the disabled HTTP service again")
			}
		})
	}
}

func TestSettingsRuntimeModeDepartureWaitsForRealMCPCallCleanup(t *testing.T) {
	for _, applySaved := range []bool{false, true} {
		t.Run(fmt.Sprintf("apply_saved=%t", applySaved), func(t *testing.T) {
			f := newSettingsModeMCPFixture(t, false, false)
			revision := int64(1)
			if applySaved {
				// Persist an actual saved local target; do not manufacture an old plan.
				req := settingsModeRequest(revision, config.ExecModeLocal, "save-local-target")
				req.Apply = false
				op := saveSettingsModeRequest(t, f, req)
				revision = op.TargetRevision
				if f.svc.Effective().Mode != config.ExecModeDocker {
					t.Fatal("save-only mode target mutated runtime")
				}
			}
			old := f.startBlockedServer(t, "mode-server", "old")
			entry, disabled := f.initial, false
			entry.Enabled = &disabled
			saved := saveSettingsModeRequest(t, f, settings.Request{BaseRevision: revision, Scope: "mcp",
				IdempotencyKey: "save-disable-before-apply", Servers: map[string]*config.MCPServerCfg{"mode-server": &entry}})
			revision = saved.TargetRevision
			if !f.svc.Effective().MCPServers["mode-server"].IsEnabled() {
				t.Fatal("saving the disable closed admission before explicit application")
			}
			disable := disableSettingsModeMCP(t, f, revision)
			if len(disable.Plan.Changes) != 0 {
				t.Fatal("explicit disable application needed an unrelated draft change", disable.Plan)
			}
			revision = disable.TargetRevision
			deadline, tick := time.NewTimer(5*time.Second), time.NewTicker(5*time.Millisecond)
			defer deadline.Stop()
			defer tick.Stop()
			for {
				st, _ := f.live.mcp.RuntimeStatus("mode-server")
				if !st.AdmissionOpen && st.ReclaimPending && !st.Reclaimed && st.Active == 1 &&
					reflect.DeepEqual(f.svc.PendingMCPCleanups(), []settings.MCPCleanup{{Name: "mode-server", OperationID: disable.ID}}) {
					break
				}
				select {
				case <-tick.C:
				case <-deadline.C:
					t.Fatal("real disable did not publish closed admission with pending old-call cleanup", st)
				}
			}
			if !reflect.DeepEqual(f.live.Inspect().MCPPendingCleanup, []string{"mode-server"}) {
				t.Fatal("runtime inspection omitted the real manager's pending retirement")
			}
			req := settingsModeRequest(revision, config.ExecModeLocal, "blocked-during-cleanup")
			plan, err := f.svc.Preview(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			assertSettingsModeMCPBlockers(t, plan, "pending_cleanup")
			store, desired, effective, view := settingsModeStoreState(t, f.db), f.svc.Desired(), f.svc.Effective(), f.live.registry.Current()
			var op *settings.Operation
			if applySaved {
				plan, err = f.svc.PreviewSaved(t.Context(), revision, "mode")
				if err != nil {
					t.Fatal(err)
				}
				assertSettingsModeMCPBlockers(t, plan, "pending_cleanup")
				op, err = f.svc.ApplySaved(t.Context(), settings.ApplyRequest{Revision: revision, ApplyScope: "mode",
					Confirmation: plan.Confirmation, IdempotencyKey: "blocked-saved-during-cleanup"})
			} else {
				req.Confirmation = plan.Confirmation
				op, err = f.svc.Save(t.Context(), req)
			}
			assertSettingsModeBlocked(t, err)
			if op != nil || settingsModeStoreState(t, f.db) != store || !reflect.DeepEqual(f.svc.Desired(), desired) ||
				!reflect.DeepEqual(f.svc.Effective(), effective) || !reflect.DeepEqual(f.live.registry.Current(), view) {
				t.Fatal("pending-cleanup rejection wrote settings or changed mode")
			}
			old.assertHeld(t)
			st, _ := f.live.mcp.RuntimeStatus("mode-server")
			if st.AdmissionOpen || st.Reclaimed || st.Active != 1 || f.upstream.initializes.Load() != 1 || f.upstream.deletes.Load() != 0 {
				t.Fatal("blocked mode request forced retirement or reopened the old connection", st)
			}
			// Release well inside the real 30s drain budget: neither shortened
			// runtime contexts nor fabricated Service resource boundaries are used.
			old.release()
			old.awaitResult(t, false)
			disable = awaitSettingsModeOperation(t, f, disable.ID)
			if disable.Status != "applied" {
				t.Fatal("released old call did not allow verified cleanup", disable)
			}
			assertSettingsModeMCPDisabled(t, f)
			if applySaved {
				plan, err = f.svc.PreviewSaved(t.Context(), revision, "mode")
				if err != nil {
					t.Fatal(err)
				}
				assertSettingsModeMCPBlockers(t, plan, "")
				op, err = f.svc.ApplySaved(t.Context(), settings.ApplyRequest{Revision: revision, ApplyScope: "mode",
					Confirmation: plan.Confirmation, IdempotencyKey: "saved-after-cleanup"})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				plan, err = f.svc.Preview(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				assertSettingsModeMCPBlockers(t, plan, "")
				op = saveSettingsModeRequest(t, f, settingsModeRequest(revision, config.ExecModeLocal, "save-after-cleanup"))
			}
			op = awaitSettingsModeOperation(t, f, op.ID)
			if op.Status != "applied" || f.svc.Effective().Mode != config.ExecModeLocal || f.live.registry.Current().Mode != config.ExecModeLocal {
				t.Fatal("verified cleanup did not unblock mode application", op)
			}
			assertSettingsModeMCPDisabled(t, f)
			if f.upstream.initializes.Load() != 1 || f.upstream.deletes.Load() != 1 {
				t.Fatal("mode application reconnected or duplicated the real HTTP retirement")
			}
		})
	}
}

func TestSettingsRuntimeApplyStagedModeRejectsEnabledMCP(t *testing.T) {
	f := newSettingsModeMCPFixture(t, false, false)
	cfg, runner, view := f.live.cfg, f.live.runner, f.live.registry.Current()
	before, _ := f.live.mcp.RuntimeStatus("mode-server")
	store := settingsModeStoreState(t, f.db)
	target := cfg.Clone()
	target.Mode = config.ExecModeLocal
	progressCalls := 0
	// No preview metadata is supplied: the runtime must inspect installed MCP
	// definitions itself before preparing local executors or closing admission.
	settle, err := f.live.ApplyStaged(t.Context(), settings.Group{Key: "environment", Units: []string{"mode"}}, target,
		func(string, bool) error { progressCalls++; return nil })
	if settle != nil {
		settle(false)
		t.Fatal("blocked mode apply acquired a settlement/maintenance lease")
	}
	assertSettingsModeBlocked(t, err)
	after, _ := f.live.mcp.RuntimeStatus("mode-server")
	if progressCalls != 0 || f.live.MaintenanceBusy() || f.live.cfg != cfg || f.live.runner != runner ||
		!reflect.DeepEqual(f.live.registry.Current(), view) || settingsModeStoreState(t, f.db) != store ||
		after.Generation != before.Generation || !after.AdmissionOpen || after.State != mcpclient.StateConnected ||
		after.ReclaimPending || after.Reclaimed || f.upstream.initializes.Load() != 1 || f.upstream.deletes.Load() != 0 {
		t.Fatal("direct mode guard prepared executors or disturbed the installed HTTP connection", after)
	}
	if result := settingsRuntimeMCPCall(t, f.wire, mcpclient.ProxyToolName("mode-server", "echo"), map[string]any{}); result.IsError {
		t.Fatal("direct rejection closed MCP proxy admission")
	}
	if w := settingsRuntimeRequest(api.NewRouterWithRuntime(f.live.registry, "token", nil, nil), http.MethodPost, "/exec/shell", `{"command":"still docker"}`); w.Code != http.StatusOK {
		t.Fatalf("direct rejection closed old execution admission: %d %s", w.Code, w.Body)
	}
}

func TestSettingsRuntimeMCPPolicyPreservesOngoingInitialization(t *testing.T) {
	for _, failCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("final_COMMIT_failure=%t", failCommit), func(t *testing.T) {
			f := newSettingsMCPPolicyFixture(t, failCommit, true)
			f.awaitConnected(t, "unrelated")
			select {
			case <-f.upstream.initializeEntered:
			case <-time.After(5 * time.Second):
				t.Fatal("initial handshake did not start")
			}
			f.savePolicy(t)
			// Outlast the target 10ms budget while the old handshake remains blocked.
			timer := time.NewTimer(160 * time.Millisecond)
			select {
			case <-f.upstream.initializeDone:
				t.Error("staged init timeout canceled the ongoing old handshake")
				<-timer.C
			case <-timer.C:
			}
			timer.Stop()
			st, _ := f.live.mcp.RuntimeStatus("policy")
			if !st.Connecting || !st.AdmissionOpen || st.Draining || st.ReclaimPending {
				t.Errorf("staging interrupted ongoing initialization: %+v", st)
			}
			f.assertNoReconnect(t)
			f.upstream.releaseInitialize()
			f.awaitConnected(t, "policy")
			during := f.startBlocked(t, "during")
			during.assertHeld(t)
			during.release()
			during.awaitResult(t, false)
			if f.upstream.pings.Load() != 0 {
				t.Error("handshake completion picked up uncommitted health policy")
			}
			f.settlePolicy(t, !failCommit)
			f.assertNoReconnect(t)
			f.assertIdempotentShutdown(t)
		})
	}
}
