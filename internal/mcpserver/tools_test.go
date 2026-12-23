package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/runtimeview"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func localShellExec(t *testing.T) *executor.ShellExecutor {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, err := executor.NewShellExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatalf("failed to build shell executor: %v", err)
	}
	return e
}

func localCodeExec(t *testing.T) *executor.CodeExecutor {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, err := executor.NewCodeExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatalf("failed to build code executor: %v", err)
	}
	return e
}

func TestBuildMCPResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result executor.ExecResult
	}{
		{"empty success", executor.ExecResult{ExitCode: 0}},
		{"empty failure", executor.ExecResult{ExitCode: 3}},
		{"success with stderr", executor.ExecResult{Stdout: " out\n\n", Stderr: "warning\r\n", ExitCode: 0}},
		{"failure with output", executor.ExecResult{Stdout: "<stdout>\n秘密\t", Stderr: " err\r\n", ExitCode: 3}},
		{"interrupted", executor.ExecResult{ExitCode: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := buildMCPResult(&tc.result)
			wantError := tc.result.ExitCode != 0
			if res.IsError != wantError {
				t.Errorf("IsError=%v, want %v", res.IsError, wantError)
			}
			structured, ok := res.StructuredContent.(*executor.ExecResult)
			if !ok || *structured != tc.result {
				t.Fatalf("unexpected structured content: %#v", res.StructuredContent)
			}
			wantText := fmt.Sprintf("exit_code: %d\n<stdout>\n%s\n</stdout>\n<stderr>\n%s\n</stderr>", tc.result.ExitCode, tc.result.Stdout, tc.result.Stderr)
			if got := resultText(t, res); got != wantText {
				t.Errorf("text=%q, want %q", got, wantText)
			}
			if res.Meta == nil || len(res.Meta.AdditionalFields) != 3 ||
				res.Meta.AdditionalFields["stdout"] != tc.result.Stdout ||
				res.Meta.AdditionalFields["stderr"] != tc.result.Stderr ||
				res.Meta.AdditionalFields["exit"] != tc.result.ExitCode {
				t.Fatalf("legacy metadata changed: %#v", res.Meta)
			}

			data, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				StructuredContent map[string]any    `json:"structuredContent"`
				IsError           bool              `json:"isError"`
				Meta              map[string]any    `json:"_meta"`
				Content           []mcp.TextContent `json:"content"`
			}
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			if len(wire.StructuredContent) != 3 ||
				wire.StructuredContent["stdout"] != tc.result.Stdout ||
				wire.StructuredContent["stderr"] != tc.result.Stderr ||
				wire.StructuredContent["exit_code"] != float64(tc.result.ExitCode) ||
				wire.IsError != wantError {
				t.Fatalf("unexpected serialized execution result: %s", data)
			}
			if len(wire.Meta) != 3 || wire.Meta["stdout"] != tc.result.Stdout ||
				wire.Meta["stderr"] != tc.result.Stderr || wire.Meta["exit"] != float64(tc.result.ExitCode) {
				t.Fatalf("unexpected serialized metadata: %s", data)
			}
			if len(wire.Content) != 1 || wire.Content[0].Type != "text" || wire.Content[0].Text != wantText {
				t.Fatalf("unexpected serialized text: %s", data)
			}
		})
	}
}

func TestShellToolHandler(t *testing.T) {
	h := shellToolHandler(localShellExec(t))

	// missing command
	res, err := h(context.Background(), mcp.CallToolRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.IsError {
		t.Error("expected error for missing command")
	}

	// success
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"command": "echo mcp-shell", "timeout": float64(5)}
	res, err = h(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.IsError {
		t.Errorf("unexpected error result")
	}
	if res.Meta == nil || !strings.Contains(res.Meta.AdditionalFields["stdout"].(string), "mcp-shell") {
		t.Errorf("expected stdout to contain output, got %#v", res.Meta)
	}
}

func TestCodeToolHandler(t *testing.T) {
	h := codeToolHandler(localCodeExec(t))

	// missing language
	res, _ := h(context.Background(), mcp.CallToolRequest{})
	if !res.IsError {
		t.Error("expected error for missing language")
	}

	// missing code
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"language": "python"}
	res, _ = h(context.Background(), req)
	if !res.IsError {
		t.Error("expected error for missing code")
	}

	// success (python available in test env)
	req = mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"language": "python", "code": "print('mcp-code')", "timeout": float64(10)}
	res, err := h(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.IsError {
		t.Error("unexpected error result")
	}
}

func TestExecToolHandlersEmptyOutput(t *testing.T) {
	shell := shellToolHandler(localShellExec(t))
	code := codeToolHandler(localCodeExec(t))
	for _, tc := range []struct {
		name    string
		handler server.ToolHandlerFunc
		args    map[string]any
		exit    int
	}{
		{"shell success", shell, map[string]any{"command": "exit 0"}, 0},
		{"shell failure", shell, map[string]any{"command": "exit 3"}, 3},
		{"code success", code, map[string]any{"language": "python", "code": "import sys; sys.exit(0)"}, 0},
		{"code failure", code, map[string]any{"language": "python", "code": "import sys; sys.exit(3)"}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := callTool(t, tc.handler, tc.args)
			structured, ok := res.StructuredContent.(*executor.ExecResult)
			if !ok || *structured != (executor.ExecResult{ExitCode: tc.exit}) {
				t.Fatalf("unexpected empty-output result: %#v", res.StructuredContent)
			}
			if res.IsError != (tc.exit != 0) || !strings.HasPrefix(resultText(t, res), fmt.Sprintf("exit_code: %d\n", tc.exit)) {
				t.Fatalf("exit status not visible: %+v", res)
			}
		})
	}
}

func TestLanguagesToolHandler(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	detector := executor.NewLanguageDetector(cfg)
	h := languagesToolHandler(detector)

	res, err := h(context.Background(), mcp.CallToolRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.IsError {
		t.Error("unexpected error result")
	}
}

func TestRegisterTools_NoPanic(t *testing.T) {
	srv := NewServer("token", audit.New(io.Discard), nil, nil)
	RegisterShellTool(srv, localShellExec(t))
	RegisterCodeTool(srv, localCodeExec(t))
	cfg := config.DefaultConfig()
	RegisterLanguagesTool(srv, executor.NewLanguageDetector(cfg))
}

func TestExecToolsDeclareOutputSchemas(t *testing.T) {
	srv := NewServer("token", audit.New(io.Discard), nil, nil)
	RegisterShellTool(srv, localShellExec(t))
	RegisterCodeTool(srv, localCodeExec(t))
	registered := srv.ListTools()

	for _, name := range []string{ToolNameShell, ToolNameCode} {
		t.Run(name, func(t *testing.T) {
			tool, ok := registered[name]
			if !ok {
				t.Fatal("tool not registered")
			}
			data, err := json.Marshal(tool.Tool)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				OutputSchema mcp.ToolOutputSchema `json:"outputSchema"`
			}
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			schema := wire.OutputSchema
			if schema.Type != "object" || len(schema.Properties) != 3 || len(schema.Required) != 3 {
				t.Fatalf("unexpected execution output schema: %+v", schema)
			}
			for field, wantType := range map[string]string{"stdout": "string", "stderr": "string", "exit_code": "integer"} {
				property, ok := schema.Properties[field].(map[string]any)
				if !ok || property["type"] != wantType || !slices.Contains(schema.Required, field) {
					t.Errorf("field %s must be required with type %s, got %#v", field, wantType, schema.Properties[field])
				}
			}
		})
	}
}

func TestNewFilesystemOps(t *testing.T) {
	t.Run("disabled yields no ops", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.Filesystem.Enabled = false

		ops, err := NewFilesystemOps(cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ops != nil {
			t.Error("expected nil ops when filesystem is disabled")
		}
	})

	t.Run("no directories yields no ops", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.Filesystem.Enabled = true
		cfg.Filesystem.AllowedDirectories = nil

		ops, err := NewFilesystemOps(cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ops != nil {
			t.Error("expected nil ops with no allowed directories")
		}
	})

	t.Run("a bad directory fails startup", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "afile")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}

		for name, dir := range map[string]string{
			"missing":         filepath.Join(t.TempDir(), "nope"),
			"not a directory": file,
		} {
			t.Run(name, func(t *testing.T) {
				cfg := config.DefaultConfig()
				cfg.Filesystem.Enabled = true
				cfg.Filesystem.AllowedDirectories = []string{dir}

				if _, err := NewFilesystemOps(cfg); err == nil {
					t.Error("expected an error")
				}
			})
		}
	})
}

func TestNewFilesystemOpsValidatesCapturedRoots(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workspace, data, keys := filepath.Join(root, "workspace"), filepath.Join(root, "data"), filepath.Join(root, "keys")
	for _, dir := range []string{workspace, data, keys} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.DefaultConfig()
	cfg.Storage.DatabasePath = filepath.Join(data, "test.db")
	cfg.Secrets.KeyPath = filepath.Join(keys, "test.key")
	cfg.DockerExecution.Volumes = nil
	alias := filepath.Join(root, "alias")
	cfg.Filesystem.AllowedDirectories = []string{alias}
	if err := os.Symlink(workspace, alias); err != nil {
		t.Fatal(err)
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("safe alias failed config validation: %v", err)
	}
	ops, err := NewFilesystemOps(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := ops.AllowedDirs(); !slices.Equal(got, []string{alias}) {
		t.Fatalf("advertised roots = %v, want configured alias %s", got, alias)
	}
	if _, err := ops.List(alias); err != nil {
		t.Fatalf("safe alias is not usable: %v", err)
	}

	for _, dir := range []string{data, keys} {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			if err := os.Remove(alias); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(dir, alias); err != nil {
				t.Fatal(err)
			}
			next, err := NewFilesystemOps(cfg)
			if next != nil || err == nil || !strings.Contains(err.Error(), "filesystem.allowed_directories") || strings.Contains(err.Error(), root) {
				t.Fatalf("expected a redacted protected-root rejection, got ops=%t, err=%v", next != nil, err)
			}
			if got := ops.ResolvedAllowedDirs(); !slices.Equal(got, []string{workspace}) {
				t.Fatalf("previous roots changed: %v", got)
			}
			if entries, err := ops.List(alias); err == nil || entries != nil {
				t.Fatal("the installed filesystem accepted the redirected alias")
			}
			if _, err := ops.List(workspace); err != nil {
				t.Fatalf("the installed filesystem lost access to the original root: %v", err)
			}
		})
	}
}

func TestFilesystemToolsListedByDefault(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Filesystem.Enabled = true
	cfg.Filesystem.AllowedDirectories = []string{t.TempDir()}

	ops, err := NewFilesystemOps(cfg)
	if err != nil {
		t.Fatalf("NewFilesystemOps: %v", err)
	}
	registry := runtimeview.NewRegistry(runtimeview.Spec{Mode: "local", Filesystem: ops})
	listed := runtimeToolList(t, auditedHTTP(NewServerWithRuntime(registry, "token", audit.New(io.Discard), nil)))

	for _, name := range []string{
		ToolNameReadFile, ToolNameWriteFile, ToolNameListDirectory,
		ToolNameCreateDirectory, ToolNameCopyFile, ToolNameMoveFile,
		ToolNameSearchFiles, ToolNameGetFileInfo, ToolNameListAllowedDirectories,
		ToolNameReadMultipleFiles, ToolNameTree, ToolNameDeleteFile,
		ToolNameModifyFile, ToolNameSearchWithinFiles,
	} {
		if _, ok := listed[name]; !ok {
			t.Errorf("tool %s was not listed", name)
		}
	}

	registry.Publish(runtimeview.Spec{Mode: "local", Filesystem: ops, DisabledTools: []string{ToolNameWriteFile, ToolNameDeleteFile}})
	listed = runtimeToolList(t, auditedHTTP(NewServerWithRuntime(registry, "token", audit.New(io.Discard), nil)))
	if _, ok := listed[ToolNameReadFile]; !ok {
		t.Error("read_file should be listed")
	}
	for _, name := range []string{ToolNameWriteFile, ToolNameDeleteFile} {
		if _, ok := listed[name]; ok {
			t.Errorf("%s should be hidden by disabled_tools", name)
		}
	}

	registry.Publish(runtimeview.Spec{Mode: "local"})
	if n := len(runtimeToolList(t, auditedHTTP(NewServerWithRuntime(registry, "token", audit.New(io.Discard), nil)))); n != 0 {
		t.Errorf("a disabled filesystem still listed %d tools", n)
	}
}

// Structured output is only useful if the schema is actually advertised, since
// that is what tells a client it can read structuredContent instead of parsing text.
func TestFilesystemToolsDeclareOutputSchemas(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Filesystem.Enabled = true
	cfg.Filesystem.AllowedDirectories = []string{t.TempDir()}

	ops, err := NewFilesystemOps(cfg)
	if err != nil {
		t.Fatalf("NewFilesystemOps: %v", err)
	}
	srv := NewServerWithRuntime(runtimeview.NewRegistry(runtimeview.Spec{Mode: "local", Filesystem: ops}), "token", audit.New(io.Discard), nil)

	registered := srv.ListTools()
	for _, entry := range filesystemTools() {
		st, ok := registered[entry.tool.Name]
		if !ok {
			t.Errorf("tool %s was not registered", entry.tool.Name)
			continue
		}
		if st.Tool.OutputSchema.Type == "" && st.Tool.RawOutputSchema == nil {
			t.Errorf("tool %s declares no output schema", entry.tool.Name)
		}
	}
}
