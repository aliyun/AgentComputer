package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/api"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/runtimeview"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
)

func TestComputerStartupWarmupReleasesExecutionScopeOnDrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	registry := runtimeview.NewRegistry(runtimeview.Spec{Mode: config.ExecModeDocker})
	started := make(chan struct{})
	startComputerWarmup(ctx, registry, func(ctx context.Context) (bool, error) {
		close(started)
		<-ctx.Done()
		return false, ctx.Err()
	})
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("background warmup did not start")
	}
	if registry.Count(runtimeview.ScopeExecution) != 1 {
		t.Fatal("warmup did not hold the execution scope")
	}
	drain := registry.Quiesce(runtimeview.ScopeExecution)
	defer drain.Release()
	if err := drain.Drain(ctx); err != nil {
		t.Fatalf("settings drain was blocked by startup warmup: %v", err)
	}
}

func TestSecretsAccessLogUsesRouteWithoutChangingRequest(t *testing.T) {
	for _, prefix := range []string{"/api/v1/secrets", "/admin/api/secrets"} {
		var output bytes.Buffer
		logger := chimw.RequestLogger(secretsAccessLog{&chimw.DefaultLogFormatter{
			Logger: log.New(&output, "", 0), NoColor: true,
		}})
		uri := prefix + "/example-key?check=sample"
		handler := logger(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.RequestURI != uri {
				t.Fatalf("request URI changed: %q", r.RequestURI)
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, uri, nil))
		logged := output.String()
		if !strings.Contains(logged, prefix+"/{name}") || strings.Contains(logged, "example-key") || strings.Contains(logged, "check=sample") {
			t.Fatalf("unexpected access log: %q", logged)
		}
	}
}

func TestRootSecretsNoStoreBeforeMethodDispatch(t *testing.T) {
	for _, path := range []string{
		"/api/v1/secrets", "/api/v1/secrets/test-key", "/api/v1/secrets/test-key/extra",
		"/admin/api/secrets", "/admin/api/secrets/test-key", "/admin/api/secrets/test-key/extra",
		"/api/v1/secrets-other", "/api/v123/secrets", "/docs/secrets",
	} {
		for _, method := range []string{"BREW", http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
			t.Run(method+path, func(t *testing.T) {
				router := chi.NewRouter()
				router.Use(api.SecretsNoStore)
				for _, prefix := range []string{"/api/v1", "/admin/api"} {
					sub := chi.NewRouter()
					sub.Get("/secrets", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
					sub.Get("/secrets/{name}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
					router.Mount(prefix, sub)
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequest(method, path, nil))
				want := ""
				if strings.HasPrefix(path, "/api/v1/secrets") && path != "/api/v1/secrets-other" || strings.HasPrefix(path, "/admin/api/secrets") {
					want = "no-store"
				}
				if got := w.Header().Get("Cache-Control"); got != want {
					t.Fatalf("HTTP %d cache control = %q, want %q", w.Code, got, want)
				}
			})
		}
	}
}

func TestAuditRootMethodRejections(t *testing.T) {
	for _, tc := range []struct {
		method, path, source string
	}{
		{"BREW", "/api/v1/exec/shell?secret=query", "rest"},
		{"BREW", "/api/v1", "rest"},
		{"BREW", "/admin/api/config", "admin"},
		{"BREW", "/admin/api", "admin"},
		{http.MethodGet, "/api/v1/exec/shell", "rest"},
		{http.MethodPost, "/api/v1/exec/shell", "rest"},
		{"BREW", "/admin/", ""},
		{"BREW", "/docs/", ""},
		{"BREW", "/mcp", ""},
		{"BREW", "/api/v123", ""},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			var buf bytes.Buffer
			recorder := audit.New(&buf)
			makeRouter := func(record bool) http.Handler {
				router := chi.NewRouter()
				if record {
					router.Use(audit.HTTPContextMiddleware, auditUnknownHTTPMethod(recorder))
				}
				for _, entry := range []struct{ prefix, source, path string }{
					{"/api/v1", "rest", "/exec/shell"}, {"/admin/api", "admin", "/config"},
				} {
					sub := chi.NewRouter()
					if record {
						sub.Use(audit.HTTP(recorder, entry.source, func(*http.Request) audit.HTTPPolicy {
							return audit.HTTPPolicy{Action: "test.operation", Route: entry.prefix + entry.path}
						}))
					}
					sub.Post(entry.path, func(w http.ResponseWriter, r *http.Request) {
						audit.Outcome(r.Context(), audit.Success, "")
						w.WriteHeader(http.StatusNoContent)
					})
					router.Mount(entry.prefix, sub)
				}
				return router
			}
			before, after := httptest.NewRecorder(), httptest.NewRecorder()
			makeRouter(false).ServeHTTP(before, httptest.NewRequest(tc.method, tc.path, nil))
			makeRouter(true).ServeHTTP(after, httptest.NewRequest(tc.method, tc.path, nil))
			requestID := after.Header().Get("X-Request-ID")
			after.Header().Del("X-Request-ID")
			if before.Code != after.Code || before.Body.String() != after.Body.String() || !reflect.DeepEqual(before.Header(), after.Header()) {
				t.Fatal("audit changed routing response")
			}
			if tc.source == "" {
				if buf.Len() != 0 {
					t.Fatal("public route produced an event")
				}
				return
			}
			var event audit.Event
			if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &event); err != nil {
				t.Fatalf("want exactly one JSON event: %v: %s", err, buf.String())
			}
			if event.Source != tc.source || event.RequestID != requestID || strings.Contains(buf.String(), "secret") {
				t.Fatalf("invalid event: %+v", event)
			}
			if tc.method == "BREW" && (event.Action != "http.request_rejected" || event.ErrorType != "method_not_allowed" || event.AuthResult != "not_checked") {
				t.Fatalf("invalid rejection: %+v", event)
			}
		})
	}
}

func writeFile(path string) error {
	return os.WriteFile(path, []byte("x"), 0644)
}

func TestDockerOwnerStableCanonicalIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := writeFile(path); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(filepath.Dir(path), "alias.json")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, path)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := dockerOwner(path)
	if err != nil || len(owner) != 64 || strings.Trim(owner, "0123456789abcdef") != "" {
		t.Fatalf("owner must be an opaque SHA-256 digest: %q, %v", owner, err)
	}
	for _, candidate := range []string{path, alias, relative, filepath.Dir(path) + "/./config.json"} {
		got, err := dockerOwner(candidate)
		if err != nil || got != owner {
			t.Fatalf("identity changed for canonical alias %q: %q, %v", candidate, got, err)
		}
	}
	other := filepath.Join(filepath.Dir(path), "other.json")
	if err := writeFile(other); err != nil {
		t.Fatal(err)
	}
	if got, err := dockerOwner(other); err != nil || got == owner {
		t.Fatalf("different config files must not share ownership: %q, %v", got, err)
	}
	if got, err := dockerOwner(path + "-missing"); err == nil || got != "" {
		t.Fatal("uncanonicalizable config path must fail closed")
	}
}

func TestDockerOwnerIndependentOfStartupPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := writeFile(path); err != nil {
		t.Fatal(err)
	}
	layout, loc := bootstrapLayout(t)
	base, err := factorySettings(layout, loc)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := dockerPoolConfig(path, base)
	if err != nil {
		t.Fatal(err)
	}
	debian, _ := config.LookupComputerTemplate(config.DebianComputerTemplateID)
	changes := map[string]func(*config.DockerExecConfig){
		"host mount": func(c *config.DockerExecConfig) { c.Volumes[0].HostPath = "/other" },
		"memory":     func(c *config.DockerExecConfig) { c.Memory = "4g" },
		"template":   func(c *config.DockerExecConfig) { c.TemplateID, c.TemplateVersion = debian.ID, debian.Version },
		"env":        func(c *config.DockerExecConfig) { c.Env["APP_ENV"] = "fixture" },
		"host ports": func(c *config.DockerExecConfig) { c.HostPorts.CDP = 19222 },
		"idle timeout": func(c *config.DockerExecConfig) {
			c.IdleTimeout = "0s"
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			next := base.Clone()
			change(&next.DockerExecution)
			if err := next.DockerExecution.ResolveOfficialComputer(); err != nil {
				t.Fatal(err)
			}
			got, err := dockerPoolConfig(path, next)
			if err != nil || got.Owner != pool.Owner || got.ContainerName != pool.ContainerName {
				t.Fatalf("policy changed stable identity: %+v, %v", got, err)
			}
			management := name == "idle timeout" || name == "template"
			if management != reflect.DeepEqual(got.Policy, pool.Policy) {
				t.Fatalf("unexpected policy equality for %s", name)
			}
		})
	}
}

func TestDockerPoolConfigPinsResolvedMountsWithoutChangingDesiredConfig(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "config.json")
	if err := writeFile(path); err != nil {
		t.Fatal(err)
	}
	workspace, data, keys := filepath.Join(root, "workspace"), filepath.Join(root, "data"), filepath.Join(root, "keys")
	for _, dir := range []string{workspace, data, keys} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(root, "mount-alias")
	if err := os.Symlink(workspace, alias); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.Storage.DatabasePath = filepath.Join(data, "agentcomputer.db")
	cfg.Secrets.KeyPath = filepath.Join(keys, "secrets.key")
	cfg.DockerExecution.Volumes = []config.VolumeMountConfig{{HostPath: alias, ContainerPath: "/workspace"}}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	pool, err := dockerPoolConfig(path, cfg)
	if err != nil || len(pool.Policy.Volumes) != 1 || pool.Policy.Volumes[0].HostPath != workspace {
		t.Fatalf("runtime mount did not pin its resolved source: %+v, %v", pool.Policy.Volumes, err)
	}
	if cfg.DockerExecution.Volumes[0].HostPath != alias {
		t.Fatal("runtime resolution changed desired configuration")
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(data, alias); err != nil {
		t.Fatal(err)
	}
	if pool.Policy.Volumes[0].HostPath != workspace {
		t.Fatal("retargeting a configured alias changed the running policy")
	}
	if _, err := dockerPoolConfig(path, cfg); err == nil {
		t.Fatal("runtime setup accepted storage exposure after configuration validation")
	}
}

func TestDockerPoolConfigSingleComputerPolicyWiring(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := writeFile(path); err != nil {
		t.Fatal(err)
	}
	layout, loc := bootstrapLayout(t)
	cfg, err := factorySettings(layout, loc)
	if err != nil {
		t.Fatal(err)
	}
	template, _ := config.LookupComputerTemplate(config.DebianComputerTemplateID)
	cfg.DockerExecution.TemplateID, cfg.DockerExecution.TemplateVersion = template.ID, template.Version
	cfg.MCPServers = nil // This test exercises only pool configuration, not MCP binding.
	cfg.DockerExecution.Memory = "64m"
	cfg.DockerExecution.CPUs = "1"
	cfg.DockerExecution.Env = map[string]string{"APP_ENV": "fixture"}
	cfg.DockerExecution.HostPorts = config.ComputerHostPorts{PlaywrightMCP: 18931, CDP: 19222, NoVNC: 16080}
	cfg.DockerExecution.Volumes = []config.VolumeMountConfig{{HostPath: "/host", ContainerPath: "/work", ReadOnly: true}}
	if err := cfg.DockerExecution.ResolveOfficialComputer(); err != nil {
		t.Fatal(err)
	}

	pool, err := dockerPoolConfig(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := docker.ContainerPolicy{
		Volumes: []docker.VolumeMount{{HostPath: "/host", ContainerPath: "/work", ReadOnly: true}},
		Options: docker.RunOptions{
			Memory: "64m", CPUs: "1", Network: "bridge", WorkingDir: "/home/agentcomputer/workspace",
			Env: map[string]string{"APP_ENV": "fixture"},
			Ports: []docker.PortMapping{
				{HostIP: "127.0.0.1", HostPort: 18931, ContainerPort: 8931},
				{HostIP: "127.0.0.1", HostPort: 19222, ContainerPort: 9222},
				{HostIP: "127.0.0.1", HostPort: 16080, ContainerPort: 6080},
			},
		},
	}
	if pool.Image != template.Image || !pool.OfficialImage || pool.StateDir != cfg.DockerExecution.StateDir ||
		pool.ContainerName == "" || !reflect.DeepEqual(pool.Policy, want) {
		t.Fatalf("single computer policy not wired: %+v", pool)
	}
}

type bindingComputerRunner struct {
	hook      func(context.Context) error
	rollback  func(context.Context) error
	destroyed func(context.Context) error
}

func (r *bindingComputerRunner) AcquireComputer(context.Context) (string, func(), error) {
	return "computer-id", func() {}, nil
}

func (r *bindingComputerRunner) ComputerRunning() bool { return true }

func (r *bindingComputerRunner) SetBeforeFreeze(hook func(context.Context) error) { r.hook = hook }

func (r *bindingComputerRunner) SetFreezeRollback(hook func(context.Context) error) {
	r.rollback = hook
}

func (r *bindingComputerRunner) SetAfterDestroy(hook func(context.Context) error) {
	r.destroyed = hook
}

func TestBindComputerMCPByEndpointAndToken(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	cfg.DockerExecution.StateDir = t.TempDir()
	cfg.DockerExecution.Ports = []string{"127.0.0.1:18931:8931"}
	disabled := false
	cfg.MCPServers = map[string]config.MCPServerCfg{
		"browser": {
			Transport: "streamable-http", URL: "http://127.0.0.1:18931/mcp",
			BearerTokenFile: filepath.Join(cfg.DockerExecution.StateDir, "api-token"),
			Modes:           config.MCPModes{config.ExecModeDocker}, Enabled: &disabled,
		},
		"other": {
			Transport: "streamable-http", URL: "http://127.0.0.1:9000/mcp",
			Modes: config.MCPModes{config.ExecModeDocker}, Enabled: &disabled,
		},
	}

	runner := &bindingComputerRunner{}
	manager := mcpclient.NewManager()
	if err := bindComputerMCP(cfg, runner, manager, nil); err != nil {
		t.Fatal(err)
	}
	if runner.hook == nil || runner.rollback == nil || runner.destroyed == nil {
		t.Fatal("computer lifecycle hooks were not installed")
	}
	manager.Start(context.Background(), cfg.MCPServers, cfg.Mode)
	defer manager.Close()
	statuses := manager.Statuses()
	if len(statuses) != 2 || !statuses[0].Associated || statuses[1].Associated {
		t.Fatalf("unexpected associations: %+v", statuses)
	}
}

func TestBindComputerMCPRejectsCredentialEndpointMismatch(t *testing.T) {
	base := config.DefaultConfig()
	base.Mode = config.ExecModeDocker
	base.DockerExecution.StateDir = t.TempDir()
	base.DockerExecution.Ports = []string{"127.0.0.1:8931:8931"}
	tokenPath := filepath.Join(base.DockerExecution.StateDir, "api-token")

	for name, server := range map[string]config.MCPServerCfg{
		"token sent elsewhere": {
			Transport: "streamable-http", URL: "http://127.0.0.1:9000/mcp", BearerTokenFile: tokenPath,
		},
		"gateway without token": {
			Transport: "streamable-http", URL: "http://127.0.0.1:8931/mcp",
		},
		"gateway with query": {
			Transport: "streamable-http", URL: "http://127.0.0.1:8931/mcp?target=other", BearerTokenFile: tokenPath,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base.Clone()
			cfg.MCPServers = map[string]config.MCPServerCfg{"browser": server}
			if err := bindComputerMCP(cfg, &bindingComputerRunner{}, mcpclient.NewManager(), nil); err == nil {
				t.Fatal("expected binding to fail")
			}
		})
	}
}

func TestSettingsLogsDoNotPublishPartialTargets(t *testing.T) {
	dir := t.TempDir()
	previous := log.Writer()
	badParent := filepath.Join(dir, "file")
	if err := writeFile(badParent); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "next", "service.log")
	for _, locations := range []config.Config{
		{LogFile: filepath.Join(badParent, "app.log")},
		{LogFile: target, AuditLogFile: filepath.Join(badParent, "audit.log")},
	} {
		if _, cleanup, err := startSettingsLogs(&locations); err == nil {
			cleanup()
			t.Fatal("accepted invalid log locations")
		}
		if log.Writer() != previous {
			t.Fatal("failed candidate changed the published log writer")
		}
	}
	baseline := config.Config{
		LogFile:      filepath.Join(dir, "baseline", "service.log"),
		AuditLogFile: filepath.Join(dir, "baseline", "audit.log"),
	}
	recorder, closeLogs, err := startSettingsLogs(&baseline)
	if err != nil {
		t.Fatal(err)
	}
	log.Print("recovery service line")
	_, event := audit.Begin(context.Background(), recorder, "admin", "settings.saved")
	err = event.Finish()
	closeLogs()
	if err != nil {
		t.Fatal(err)
	}
	if log.Writer() != previous {
		t.Fatal("closing the logs did not restore the process writer")
	}
	service, err := os.ReadFile(baseline.LogFile)
	if err != nil || !bytes.Contains(service, []byte("recovery service line")) || bytes.Contains(service, []byte("settings.saved")) {
		t.Fatalf("unexpected baseline service log: %q (%v)", service, err)
	}
	data, err := os.ReadFile(baseline.AuditLogFile)
	var entry audit.Event
	if err != nil || json.Unmarshal(data, &entry) != nil || entry.Action != "settings.saved" {
		t.Fatalf("unexpected baseline audit log: %q (%v)", data, err)
	}
	if content, err := os.ReadFile(target); err != nil || len(content) != 0 {
		t.Fatalf("rejected target log was used: %q (%v)", content, err)
	}
}

func TestInitAuditLogFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit", "audit.log")
	file, err := initAuditLogFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("audit permissions: info=%v err=%v", info, err)
	}
	ctx, span := audit.Begin(context.Background(), audit.New(file), "rest", "run_code")
	audit.Exec(ctx, 0, "local")
	if err := span.Finish(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	var event audit.Event
	if err != nil || json.Unmarshal(data, &event) != nil || event.Outcome != audit.Success {
		t.Fatalf("expected pure JSON event, err=%v data=%s", err, data)
	}
	badParent := filepath.Join(dir, "file2")
	if err := writeFile(badParent); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if _, err := initAuditLogFile(filepath.Join(badParent, "nested", "audit.log")); err == nil {
		t.Error("expected error for invalid audit log path")
	}
}

func TestAuditFileAppendPreservesExistingPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, []byte("historical audit line\n"), 0640); err != nil {
		t.Fatal(err)
	}
	file, err := initAuditLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("existing permissions changed: info=%v err=%v", info, err)
	}
	_, span := audit.Begin(context.Background(), audit.New(file), "rest", "read_file")
	if err := span.Finish(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(data), "historical audit line\n{") {
		t.Fatalf("historical audit was not preserved: err=%v data=%s", err, data)
	}
}
