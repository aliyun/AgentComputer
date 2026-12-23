package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/fsops"
	"agentcomputer/internal/fstypes"
	"agentcomputer/internal/version"
)

func newTestOps(t *testing.T, maxUpload int64) *fsops.Ops {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ops, err := fsops.New([]string{root}, maxUpload)
	if err != nil {
		t.Fatal(err)
	}
	return ops
}

func TestBuildCapabilities(t *testing.T) {
	for _, mode := range []string{config.ExecModeLocal, config.ExecModeLocalRestricted, config.ExecModeDocker} {
		for _, files := range []string{"off", "limited", "unlimited"} {
			t.Run(mode+"/files-"+files, func(t *testing.T) {
				in := capabilityInputs{mode: mode, serverVersion: "1.2.3", shellEnabled: true, codeEnabled: true}
				switch files {
				case "limited":
					in.files = newTestOps(t, 100<<20)
				case "unlimited":
					in.files = newTestOps(t, 0)
				}
				caps := buildCapabilities(in)
				if err := caps.Validate(); err != nil {
					t.Fatalf("snapshot fails its own contract: %v", err)
				}
				if caps.APIVersion != "v1" || caps.ServerVersion != "1.2.3" || caps.Mode != mode {
					t.Errorf("top level = %q %q %q", caps.APIVersion, caps.ServerVersion, caps.Mode)
				}
				if len(caps.Features) != len(apitypes.RequiredFeatures())+3 {
					t.Errorf("features = %v, want old required keys plus three optional secrets keys", caps.Features)
				}

				on := apitypes.FeatureState{Supported: true, Enabled: true}
				off := apitypes.FeatureState{}
				want := map[string]apitypes.FeatureState{
					"secrets": off, "shell.secrets": off, "code.secrets": off,
					apitypes.FeatureShell:                 on,
					apitypes.FeatureCode:                  on,
					apitypes.FeatureFiles:                 on,
					apitypes.FeatureShellCwd:              on,
					apitypes.FeatureShellEnv:              on,
					apitypes.FeatureCodeCwd:               on,
					apitypes.FeatureCodeEnv:               on,
					apitypes.FeatureShellStructuredResult: off,
					apitypes.FeatureCodeStructuredResult:  off,
				}
				if files == "off" {
					want[apitypes.FeatureFiles] = apitypes.FeatureState{Supported: true}
				}
				if !reflect.DeepEqual(caps.Features, want) {
					t.Errorf("features = %+v\nwant %+v", caps.Features, want)
				}

				switch files {
				case "off":
					if caps.Limits.Files != nil {
						t.Errorf("limits.files = %+v, want nil", caps.Limits.Files)
					}
				case "limited":
					up := caps.Limits.Files.Upload
					if up.Unlimited || up.MaxBytes == nil || *up.MaxBytes != 100<<20 {
						t.Errorf("upload = %+v", up)
					}
				case "unlimited":
					up := caps.Limits.Files.Upload
					if !up.Unlimited || up.MaxBytes != nil {
						t.Errorf("upload = %+v", up)
					}
				}
			})
		}
	}
}

func TestBuildCapabilitiesDisabledExecutors(t *testing.T) {
	caps := buildCapabilities(capabilityInputs{mode: "local", serverVersion: "dev"})
	if err := caps.Validate(); err != nil {
		t.Fatalf("snapshot fails its own contract: %v", err)
	}
	for _, key := range []string{apitypes.FeatureShell, apitypes.FeatureShellCwd, apitypes.FeatureCodeEnv} {
		if state := caps.Features[key]; !state.Supported || state.Enabled {
			t.Errorf("%s = %+v, want supported but disabled", key, state)
		}
	}
	if caps.Limits.Shell != nil || caps.Limits.Code != nil || caps.Limits.Files != nil {
		t.Errorf("limits = %+v, want all null", caps.Limits)
	}
}

// The reported limits must be the values the executors and file operations
// enforce, not a second copy that can drift.
func TestBuildCapabilitiesMatchesEnforcedLimits(t *testing.T) {
	caps := buildCapabilities(capabilityInputs{
		mode: "local", serverVersion: "dev", shellEnabled: true, codeEnabled: true, files: newTestOps(t, 7),
	})
	shell, code, files := caps.Limits.Shell, caps.Limits.Code, caps.Limits.Files
	checks := []struct {
		name      string
		got, want int64
	}{
		{"shell default", int64(shell.DefaultTimeoutSeconds), int64(executor.DefaultShellTimeout / time.Second)},
		{"shell max", int64(shell.MaxTimeoutSeconds), int64(executor.MaxShellTimeout / time.Second)},
		{"shell stdout", int64(shell.StdoutMaxBytes), executor.MaxShellOutputLength},
		{"shell stderr", int64(shell.StderrMaxBytes), executor.MaxShellOutputLength},
		{"code default", int64(code.DefaultTimeoutSeconds), int64(executor.DefaultCodeTimeout / time.Second)},
		{"code max", int64(code.MaxTimeoutSeconds), int64(executor.MaxCodeTimeout / time.Second)},
		{"code stdout", int64(code.StdoutMaxBytes), executor.MaxCodeOutputLength},
		{"code stderr", int64(code.StderrMaxBytes), executor.MaxCodeOutputLength},
		{"text read", files.TextReadMaxBytes, fstypes.MaxInlineSize},
		{"base64 read", files.Base64ReadMaxBytes, fstypes.MaxBase64Size},
		{"read many", int64(files.ReadManyMaxPaths), fstypes.MaxReadMultipleFiles},
		{"grep default", int64(files.GrepDefaultMaxResults), fstypes.MaxSearchResults},
		{"grep file", files.GrepMaxFileBytes, fstypes.MaxSearchableSize},
		{"upload", *files.Upload.MaxBytes, 7},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

func capabilitiesRequest(method, token string) *http.Request {
	r := httptest.NewRequest(method, "/capabilities", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func TestCapabilitiesHandler(t *testing.T) {
	shell, code, detector := buildDeps(t)
	h := NewRouter(shell, code, detector, newTestOps(t, 0), auditTestToken, "local", nil, nil)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, capabilitiesRequest(http.MethodGet, auditTestToken))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	if got := w.Header().Get("Vary"); got != "Authorization" {
		t.Errorf("Vary = %q", got)
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	var caps apitypes.CapabilitiesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if err := caps.Validate(); err != nil {
		t.Fatalf("served snapshot is invalid: %v", err)
	}
	if caps.Mode != "local" || caps.ServerVersion != version.Version {
		t.Errorf("mode/version = %q/%q", caps.Mode, caps.ServerVersion)
	}
	if !caps.Features[apitypes.FeatureFiles].Enabled || !caps.Limits.Files.Upload.Unlimited {
		t.Errorf("files = %+v / %+v", caps.Features[apitypes.FeatureFiles], caps.Limits.Files)
	}
	// Disabled limits must be present as explicit nulls, not omitted.
	if !bytes.Contains(w.Body.Bytes(), []byte(`"limits":{`)) {
		t.Errorf("body lacks limits: %s", w.Body)
	}

	for _, token := range []string{"", "wrong-token"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, capabilitiesRequest(http.MethodGet, token))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("token %q: status = %d", token, w.Code)
		}
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("token %q: 401 Cache-Control = %q, want no-store", token, got)
		}
	}

	// chi answers 405 at the routing layer, before any group middleware, so it
	// carries no no-store. Clients only ever GET; this pins the known gap.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, capabilitiesRequest(http.MethodPost, auditTestToken))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "" {
		t.Errorf("405 Cache-Control = %q; a rejected request must not set it", got)
	}
}

func TestCapabilitiesFilesDisabled(t *testing.T) {
	h := NewRouter(nil, nil, nil, nil, auditTestToken, "docker", nil, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, capabilitiesRequest(http.MethodGet, auditTestToken))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var tree map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &tree); err != nil {
		t.Fatal(err)
	}
	limits := tree["limits"].(map[string]any)
	for _, key := range []string{"shell", "code", "files"} {
		value, ok := limits[key]
		if !ok || value != nil {
			t.Errorf("limits.%s = %v (present %v), want explicit null", key, value, ok)
		}
	}
}

func TestCapabilitiesUnavailableSnapshot(t *testing.T) {
	ops := newTestOps(t, 0)
	invalid := buildCapabilities(capabilityInputs{mode: "local", serverVersion: ""})
	body := encodeCapabilities(invalid)
	if body != nil {
		t.Fatal("an invalid snapshot must not be encoded")
	}
	h := newRouter(nil, nil, nil, ops, auditTestToken, "local", nil, nil, body)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, capabilitiesRequest(http.MethodGet, auditTestToken))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("503 Cache-Control = %q, want no-store", got)
	}
	if strings.TrimSpace(w.Body.String()) != `{"error":"capabilities are unavailable"}` {
		t.Errorf("body = %s", w.Body)
	}

	// The rest of the API keeps working.
	w = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/file/list_allowed_directories", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer "+auditTestToken)
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("file route status = %d: %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK {
		t.Errorf("health status = %d", w.Code)
	}
}

// tripwireRunner counts every call. A docker executor built on it reaches the
// Computer only through these methods, so a zero count after a capabilities
// request proves the route did not acquire, create or wake one.
type tripwireRunner struct{ calls atomic.Int32 }

func (r *tripwireRunner) RunBashCommand(context.Context, string, string, []docker.VolumeMount, *docker.RunOptions, execopts.Options) (string, string, int, error) {
	r.calls.Add(1)
	return "", "", 0, nil
}

func (r *tripwireRunner) RunCode(context.Context, string, string, string, string, []string, []docker.VolumeMount, *docker.RunOptions, execopts.Options) (string, string, int, error) {
	r.calls.Add(1)
	return "", "", 0, nil
}

func (r *tripwireRunner) EnsureImage(context.Context, string) error {
	r.calls.Add(1)
	return nil
}

func (r *tripwireRunner) ListContainers(context.Context) ([]docker.ContainerInfo, error) {
	r.calls.Add(1)
	return nil, nil
}

func (r *tripwireRunner) StopContainer(context.Context, string) error {
	r.calls.Add(1)
	return nil
}

func (r *tripwireRunner) RemoveContainer(context.Context, string) error {
	r.calls.Add(1)
	return nil
}

func (r *tripwireRunner) EngineInfo(context.Context) (*docker.EngineInfo, error) {
	r.calls.Add(1)
	return nil, nil
}

func (r *tripwireRunner) Shutdown(context.Context) error {
	r.calls.Add(1)
	return nil
}

func TestCapabilitiesHasNoSideEffects(t *testing.T) {
	// The handler's only input is the encoded snapshot.
	handlerType := reflect.TypeOf(makeCapabilitiesHandler)
	if handlerType.NumIn() != 1 || handlerType.In(0) != reflect.TypeOf([]byte(nil)) {
		t.Fatalf("makeCapabilitiesHandler must take only the encoded snapshot, got %v", handlerType)
	}

	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	if len(cfg.DockerExecution.LanguageRuntimes) == 0 {
		cfg.DockerExecution.LanguageRuntimes = map[string]config.LanguageRuntime{
			"python": {Enabled: true, Command: "python3", FileExt: ".py"},
		}
	}
	runner := &tripwireRunner{}
	shell, err := executor.NewShellExecutor(cfg, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, err := executor.NewCodeExecutor(cfg, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := NewRouter(shell, code, nil, newTestOps(t, 0), auditTestToken, cfg.Mode, nil, nil)
	for range 3 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, capabilitiesRequest(http.MethodGet, auditTestToken))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", w.Code, w.Body)
		}
	}
	if n := runner.calls.Load(); n != 0 {
		t.Fatalf("capabilities reached the container runner %d times", n)
	}
}

func TestCapabilitiesAuditPolicy(t *testing.T) {
	for _, tc := range []struct{ method, path, action string }{
		{http.MethodGet, "/api/v1/capabilities", "get_capabilities"},
		{http.MethodGet, "/capabilities", "get_capabilities"},
		{http.MethodPost, "/api/v1/capabilities", "http.request_rejected"},
	} {
		policy := restAuditPolicy(httptest.NewRequest(tc.method, tc.path, nil))
		if policy.Action != tc.action || policy.Route != "/api/v1/capabilities" || policy.Skip {
			t.Errorf("%s %s: policy = %+v, want action %q", tc.method, tc.path, policy, tc.action)
		}
	}
}
