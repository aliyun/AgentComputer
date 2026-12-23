package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/api"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/fsops"
	"agentcomputer/internal/runtimeview"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type runtimeSession struct{ notifications chan mcp.JSONRPCNotification }

func (*runtimeSession) Initialize()                                           {}
func (*runtimeSession) Initialized() bool                                     { return true }
func (*runtimeSession) SessionID() string                                     { return "runtime-test" }
func (s *runtimeSession) NotificationChannel() chan<- mcp.JSONRPCNotification { return s.notifications }

func runtimeRPC[T any](t *testing.T, h http.Handler, method, params string) T {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
	w := auditPost(h, body, "token")
	var out struct {
		Result *T `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 || err != nil || out.Result == nil {
		t.Fatalf("status=%d, decode=%v: %s", w.Code, err, w.Body)
	}
	return *out.Result
}

func runtimeToolList(t *testing.T, h http.Handler) map[string]mcp.Tool {
	t.Helper()
	list := runtimeRPC[mcp.ListToolsResult](t, h, "tools/list", `{}`)
	out := make(map[string]mcp.Tool, len(list.Tools))
	for _, tool := range list.Tools {
		out[tool.Name] = tool
	}
	return out
}

func runtimeToolCall(t *testing.T, h http.Handler, name, args string) *mcp.CallToolResult {
	t.Helper()
	result := runtimeRPC[mcp.CallToolResult](t, h, "tools/call", fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, args))
	return &result
}

func runtimeFiles(t *testing.T, value string) (*fsops.Ops, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ops, err := fsops.New([]string{root}, 0)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "runtime.txt")
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	return ops, path
}

func TestRuntimeMCPListCallAndNotificationUseEffectivePolicy(t *testing.T) {
	oldFiles, oldPath := runtimeFiles(t, "old")
	newFiles, newPath := runtimeFiles(t, "next")
	registry := runtimeview.NewRegistry(runtimeview.Spec{Mode: "local", Filesystem: oldFiles})
	rest := api.NewRouterWithRuntime(registry, "token", nil, nil)
	srv := NewServerWithRuntime(registry, "token", nil, nil)
	var externalCalls atomic.Int32
	const external = "external_example"
	srv.AddTool(mcp.NewTool(external), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		externalCalls.Add(1)
		return mcp.NewToolResultText("external"), nil
	})
	session := &runtimeSession{notifications: make(chan mcp.JSONRPCNotification, 10)}
	if err := srv.RegisterSession(context.Background(), session); err != nil {
		t.Fatal(err)
	}
	defer srv.UnregisterSession(context.Background(), session.SessionID())
	h := auditedHTTP(srv)
	list := runtimeToolList(t, h)
	if list[ToolNameReadFile].Name == "" || list[ToolNameWriteFile].Name == "" || list[external].Name == "" || list[ToolNameCode].Name != "" {
		t.Fatalf("unexpected initial tools: %v", list)
	}
	oldHandler := srv.GetTool(ToolNameReadFile).Handler
	read := func(path string) *mcp.CallToolResult {
		return runtimeToolCall(t, h, ToolNameReadFile, fmt.Sprintf(`{"path":%q}`, path))
	}
	if got := read(oldPath); got.IsError || resultText(t, got) != "old" {
		t.Fatalf("initial read = %+v", got)
	}
	registry.Publish(runtimeview.Spec{Mode: "local", Filesystem: newFiles, DisabledTools: []string{ToolNameWriteFile, external}})
	select {
	case note := <-session.notifications:
		if note.Method != "notifications/tools/list_changed" {
			t.Fatalf("unexpected notification %q", note.Method)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publication did not notify MCP session")
	}
	list = runtimeToolList(t, h)
	if list[ToolNameReadFile].Name == "" || list[ToolNameWriteFile].Name != "" || list[external].Name != "" {
		t.Fatalf("disabled tools not applied: %v", list)
	}
	if got := runtimeToolCall(t, h, external, `{}`); !got.IsError || externalCalls.Load() != 0 {
		t.Fatal("a cached external tool could bypass the disabled policy")
	}
	if got := runtimeToolCall(t, h, ToolNameWriteFile, fmt.Sprintf(`{"path":%q,"content":"must not write"}`, newPath)); !got.IsError {
		t.Fatal("a known filesystem name could bypass the disabled policy")
	}
	if got := read(oldPath); !got.IsError {
		t.Fatal("old allowed directory still reachable")
	}
	if got := read(newPath); got.IsError || resultText(t, got) != "next" {
		t.Fatalf("new read = %+v", got)
	}
	restWrite := httptest.NewRequest("POST", "/file/write_file", strings.NewReader(fmt.Sprintf(`{"path":%q,"content":"via REST"}`, newPath)))
	restWrite.Header.Set("Authorization", "Bearer token")
	w := httptest.NewRecorder()
	rest.ServeHTTP(w, restWrite)
	if got := read(newPath); w.Code != 200 || got.IsError || resultText(t, got) != "via REST" {
		t.Fatalf("REST/MCP did not share new filesystem independently of MCP policy: %d %s; %+v", w.Code, w.Body, got)
	}
	drain := registry.Quiesce(runtimeview.ScopeFilesystem)
	defer drain.Release()
	if len(runtimeToolList(t, h)) != 0 || !read(newPath).IsError {
		t.Fatal("draining filesystem still listed or callable")
	}
	if err := drain.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	registry.Publish(runtimeview.Spec{Mode: "local", Filesystem: newFiles, DisabledTools: []string{ToolNameReadFile, external}})
	drain.Release()
	if got := callTool(t, oldHandler, map[string]any{"path": newPath}); !got.IsError || !strings.Contains(resultText(t, got), "disabled") {
		t.Fatal("retained built-in handler bypassed new policy")
	}
	registry.Publish(runtimeview.Spec{Mode: "local"})
	if len(runtimeToolList(t, h)) != 1 || !read(newPath).IsError {
		t.Fatal("filesystem disable did not hide and reject old tools")
	}
}

type runtimeCodeRunner struct {
	docker.ContainerRunner
	inventory docker.LanguageInventory
}

func (*runtimeCodeRunner) RegisterLanguageProbe(docker.LanguageProbe)    {}
func (r *runtimeCodeRunner) LanguageInventory() docker.LanguageInventory { return r.inventory.Clone() }

func (runtimeCodeRunner) RunCode(_ context.Context, _ string, _ string, command string, _ string, _ []string, _ []docker.VolumeMount, _ *docker.RunOptions, _ execopts.Options) (string, string, int, error) {
	return command, "", 0, nil
}

func TestRuntimeMCPCodeMetadataAndHandlerChangeTogether(t *testing.T) {
	build := func(language string) runtimeview.Spec {
		cfg := config.DefaultConfig()
		cfg.Mode = config.ExecModeDocker
		runner := &runtimeCodeRunner{inventory: docker.LanguageInventory{Status: docker.LanguagesReady, Languages: []docker.LanguageInfo{{Name: language}}}}
		code, err := executor.NewCodeExecutor(cfg, runner, nil)
		if err != nil {
			t.Fatal(err)
		}
		return runtimeview.Spec{Mode: cfg.Mode, Code: code}
	}
	registry := runtimeview.NewRegistry(build("javascript"))
	srv := NewServerWithRuntime(registry, "token", nil, nil)
	h := auditedHTTP(srv)
	check := func(language, command string) {
		t.Helper()
		if tool := runtimeToolList(t, h)[ToolNameCode]; !strings.Contains(tool.Description, "- "+language) {
			t.Fatalf("code description did not follow generation: %+v", tool)
		}
		got := runtimeToolCall(t, h, ToolNameLanguages, `{}`)
		if got.IsError || resultText(t, got) != fmt.Sprintf(`[%q]`, language) {
			t.Fatalf("languages result = %+v", got)
		}
		content, ok := got.StructuredContent.(map[string]any)
		if !ok || content["status"] != "ready" {
			t.Fatalf("missing structured inventory: %+v", got)
		}
		if got := runtimeToolCall(t, h, ToolNameCode, fmt.Sprintf(`{"language":%q,"code":"test"}`, language)); got.IsError || !strings.Contains(resultText(t, got), command) {
			t.Fatalf("code result = %+v", got)
		}
	}
	check("javascript", "node")
	registry.Publish(build("python"))
	check("python", "python3")
}

func TestRuntimeMCPDoesNotReadmitAcrossPublish(t *testing.T) {
	oldFiles, oldPath := runtimeFiles(t, "old")
	registry := runtimeview.NewRegistry(runtimeview.Spec{Mode: "local", Filesystem: oldFiles})
	p := &runtimeTools{registry: registry, fileNames: map[string]bool{ToolNameReadFile: true}}
	handler := p.builtin(ToolNameReadFile, func(view runtimeview.Snapshot) server.ToolHandlerFunc { return handleReadFile(view.Filesystem) })
	call := p.middleware(func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		registry.Publish(runtimeview.Spec{Mode: "local"})
		return handler(ctx, req)
	})
	var req mcp.CallToolRequest
	req.Params.Name, req.Params.Arguments = ToolNameReadFile, map[string]any{"path": oldPath}
	result, err := call(context.Background(), req)
	if err != nil || result == nil || result.IsError || resultText(t, result) != "old" {
		t.Fatalf("admitted handler re-read the published generation: %+v, %v", result, err)
	}
}
