package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/fsops"
	"agentcomputer/internal/runtimeview"
)

func requestRuntime(router http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func runtimeJSON[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 || err != nil {
		t.Fatalf("status=%d decode=%v: %s", w.Code, err, w.Body)
	}
	return out
}

type runtimeRunner struct {
	tripwireRunner
	label     string
	entered   chan struct{}
	finish    chan struct{}
	inventory docker.LanguageInventory
}

func (r *runtimeRunner) RegisterLanguageProbe(docker.LanguageProbe)  {}
func (r *runtimeRunner) LanguageInventory() docker.LanguageInventory { return r.inventory.Clone() }

func (r *runtimeRunner) RunBashCommand(ctx context.Context, _ string, _ string, _ []docker.VolumeMount, _ *docker.RunOptions, options execopts.Options) (string, string, int, error) {
	if r.entered != nil {
		close(r.entered)
		select {
		case <-r.finish:
		case <-ctx.Done():
			return "", "", 1, ctx.Err()
		}
	}
	return r.label + options.Env["KEY"], "", 0, nil
}

func (r *runtimeRunner) RunCode(context.Context, string, string, string, string, []string, []docker.VolumeMount, *docker.RunOptions, execopts.Options) (string, string, int, error) {
	return r.label, "", 0, nil
}

func runtimeExecutors(t *testing.T, runner *runtimeRunner, language string) runtimeview.Spec {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	runner.inventory = docker.LanguageInventory{Status: docker.LanguagesReady, Languages: []docker.LanguageInfo{{Name: language}}}
	shell, err := executor.NewShellExecutor(cfg, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, err := executor.NewCodeExecutor(cfg, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	return runtimeview.Spec{Mode: cfg.Mode, Shell: shell, Code: code}
}

func awaitRuntime[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for admitted request")
		var zero T
		return zero
	}
}

func TestRuntimeRESTExecutionLanguagesAndCapabilities(t *testing.T) {
	service := testSecretsService(t)
	if _, err := service.Create(context.Background(), "api-key", "TEST_ONLY_RESOLVED", ""); err != nil {
		t.Fatal(err)
	}
	oldRunner := &runtimeRunner{label: "old:", entered: make(chan struct{}), finish: make(chan struct{})}
	finishOld := sync.OnceFunc(func() { close(oldRunner.finish) })
	defer finishOld()
	old := runtimeExecutors(t, oldRunner, "javascript")
	old.Shell.SetSecretsResolver(service)
	registry := runtimeview.NewRegistry(old)
	router := NewRouterWithRuntime(registry, "token", nil, nil, service)
	readCaps := func() apitypes.CapabilitiesResponse {
		w := requestRuntime(router, "GET", "/capabilities", "")
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("capabilities cache = %q", w.Header().Get("Cache-Control"))
		}
		return runtimeJSON[apitypes.CapabilitiesResponse](t, w)
	}
	if got := readCaps(); got.Mode != old.Mode || !got.Features["secrets"].Enabled || !got.Features["shell.secrets"].Enabled || got.Features["code.secrets"].Enabled {
		t.Fatalf("old capabilities: %+v", got)
	}
	body := `{"command":"test","secrets":{"KEY":"api-key"}}`
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- requestRuntime(router, "POST", "/exec/shell", body) }()
	awaitRuntime(t, oldRunner.entered)

	next := runtimeExecutors(t, &runtimeRunner{label: "next:"}, "python")
	next.Shell.SetSecretsResolver(service)
	next.Code.SetSecretsResolver(service)
	// Non-destructive replacement: the old handler continues using its executor.
	registry.Publish(next)
	if got := runtimeJSON[apitypes.ExecResponse](t, requestRuntime(router, "POST", "/exec/shell", body)); got.Stdout != "next:TEST_ONLY_RESOLVED" {
		t.Fatalf("new shell response: %+v", got)
	}
	if got := runtimeJSON[apitypes.ExecResponse](t, requestRuntime(router, "POST", "/exec/code", `{"language":"python","code":"test"}`)); got.Stdout != "next:" {
		t.Fatalf("new code response: %+v", got)
	}
	languages := requestRuntime(router, "GET", "/languages", "")
	if languages.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("language inventory must not be cached across Computer replacements")
	}
	if got := runtimeJSON[apitypes.LanguagesResponse](t, languages); got.Mode != next.Mode || got.Status != "ready" || !reflect.DeepEqual(got.Languages, []string{"python"}) {
		t.Fatalf("new languages: %+v", got)
	}
	if got := readCaps(); !got.Features["shell.secrets"].Enabled || !got.Features["code.secrets"].Enabled {
		t.Fatalf("new capabilities: %+v", got)
	}
	registry.Publish(runtimeview.Spec{Mode: config.ExecModeLocal})
	if got := readCaps(); got.Mode != config.ExecModeLocal || !got.Features["secrets"].Enabled || got.Features[apitypes.FeatureShell].Enabled || got.Features[apitypes.FeatureCode].Enabled {
		t.Fatalf("disabled capabilities: %+v", got)
	}
	if got := runtimeJSON[map[string]string](t, requestRuntime(router, "GET", "/health", "")); got["mode"] != config.ExecModeLocal {
		t.Fatalf("new health: %+v", got)
	}
	if got := requestRuntime(router, "POST", "/exec/shell", body); got.Code != 503 {
		t.Fatalf("disabled shell: %d %s", got.Code, got.Body)
	}
	finishOld()
	if got := runtimeJSON[apitypes.ExecResponse](t, awaitRuntime(t, first)); got.Stdout != "old:TEST_ONLY_RESOLVED" {
		t.Fatalf("old shell lost its admitted generation: %+v", got)
	}
}

type pausedBody struct {
	*bytes.Reader
	started, resume chan struct{}
	once            sync.Once
}

func (p *pausedBody) Read(b []byte) (int, error) {
	p.once.Do(func() { close(p.started); <-p.resume })
	return p.Reader.Read(b)
}

func TestRuntimeRESTUploadKeepsAdmittedOpsAndLimits(t *testing.T) {
	makeOps := func(limit int64) (*fsops.Ops, string) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ops, err := fsops.New([]string{root}, limit)
		if err != nil {
			t.Fatal(err)
		}
		return ops, root
	}
	oldOps, oldRoot := makeOps(100)
	newOps, newRoot := makeOps(2)
	registry := runtimeview.NewRegistry(runtimeview.Spec{Mode: "local", Filesystem: oldOps})
	router := NewRouterWithRuntime(registry, "token", nil, nil)
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	part, err := writer.CreateFormFile("file", "test.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("payload")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	upload := func(root string) *http.Request {
		r := httptest.NewRequest("POST", "/file/upload?path="+url.QueryEscape(filepath.Join(root, "test.txt")), bytes.NewReader(form.Bytes()))
		r.Header.Set("Content-Type", writer.FormDataContentType())
		r.Header.Set("Authorization", "Bearer token")
		return r
	}
	oldReq := upload(oldRoot)
	body := &pausedBody{Reader: bytes.NewReader(form.Bytes()), started: make(chan struct{}), resume: make(chan struct{})}
	resume := sync.OnceFunc(func() { close(body.resume) })
	defer resume()
	oldReq.Body = body
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, oldReq)
		first <- w
	}()
	awaitRuntime(t, body.started)
	drain := registry.Quiesce(runtimeview.ScopeFilesystem)
	defer drain.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := drain.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("in-flight upload was not counted: %v", err)
	}
	if got := requestRuntime(router, "POST", "/file/list_allowed_directories", ""); got.Code != 503 {
		t.Fatalf("draining filesystem returned %d", got.Code)
	}
	registry.Publish(runtimeview.Spec{Mode: "local", Filesystem: newOps, DisabledTools: []string{"list_allowed_directories"}})
	drain.Release()
	if got := requestRuntime(router, "POST", "/file/list_allowed_directories", ""); got.Code != 200 || !strings.Contains(got.Body.String(), newRoot) || strings.Contains(got.Body.String(), oldRoot) {
		t.Fatalf("REST did not adopt new ops or followed the MCP tool switches: %d %s", got.Code, got.Body)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, upload(newRoot))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("new limit not enforced: %d %s", w.Code, w.Body)
	}
	resume()
	if got := awaitRuntime(t, first); got.Code != 200 {
		t.Fatalf("old upload lost its admitted ops: %d %s", got.Code, got.Body)
	}
	if content, err := os.ReadFile(filepath.Join(oldRoot, "test.txt")); err != nil || string(content) != "payload" {
		t.Fatalf("old upload content %q, err=%v", content, err)
	}
}

func (*pausedBody) Close() error { return nil }
