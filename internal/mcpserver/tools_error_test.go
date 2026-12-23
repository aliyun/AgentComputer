package mcpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"

	"github.com/mark3labs/mcp-go/mcp"
)

type errShellRunner struct{}

func (errShellRunner) RunWithOptions(ctx context.Context, command string, timeout time.Duration, options execopts.Options) (*executor.ExecResult, error) {
	return nil, errors.New("shell exec failed")
}

type errCodeRunner struct{}

func (errCodeRunner) RunWithOptions(ctx context.Context, language, code string, timeout time.Duration, options execopts.Options) (*executor.ExecResult, error) {
	return nil, errors.New("code exec failed")
}

func TestShellToolHandler_RunError(t *testing.T) {
	h := shellToolHandler(errShellRunner{})
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"command": "ls", "timeout": float64(5)}
	res, err := h(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.IsError {
		t.Error("expected error result when executor fails")
	}
}

func TestCodeToolHandler_RunError(t *testing.T) {
	h := codeToolHandler(errCodeRunner{})
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"language": "python", "code": "print(1)", "timeout": float64(5)}
	res, err := h(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.IsError {
		t.Error("expected error result when executor fails")
	}
}

type auditShellRunner struct {
	exit                   int
	usesDocker, restricted bool
}

func (r auditShellRunner) RunWithOptions(context.Context, string, time.Duration, execopts.Options) (*executor.ExecResult, error) {
	return &executor.ExecResult{ExitCode: r.exit, Stdout: "secret stdout", Stderr: "secret stderr"}, nil
}
func (r auditShellRunner) IsDocker() bool     { return r.usesDocker }
func (r auditShellRunner) IsRestricted() bool { return r.restricted }

type auditCodeRunner struct{ auditShellRunner }

func (r auditCodeRunner) RunWithOptions(ctx context.Context, language, code string, timeout time.Duration, options execopts.Options) (*executor.ExecResult, error) {
	return r.auditShellRunner.RunWithOptions(ctx, code, timeout, options)
}

func TestAuditExecutionTypedResults(t *testing.T) {
	const source = "secret-source\n秘密"
	for _, exit := range []int{0, 2, -1} {
		for _, mode := range []string{"local", "docker", "local-restricted"} {
			for _, name := range []string{ToolNameShell, ToolNameCode} {
				t.Run(fmt.Sprintf("%s/%s/%d", name, mode, exit), func(t *testing.T) {
					var buf bytes.Buffer
					runner := auditShellRunner{exit: exit, usesDocker: mode == "docker", restricted: mode == "local-restricted"}
					handler := shellToolHandler(runner)
					args := map[string]any{"command": source, "timeout": float64(5)}
					if name == ToolNameCode {
						handler = codeToolHandler(auditCodeRunner{runner})
						args = map[string]any{"code": source, "language": "python", "timeout": float64(5)}
					}
					req := mcp.CallToolRequest{}
					req.Params.Name, req.Params.Arguments = name, args
					res, err := auditMiddleware(audit.New(&buf))(handler)(context.Background(), req)
					if err != nil || res.IsError != (exit != 0) || res.Meta.AdditionalFields["exit"] != exit {
						t.Fatalf("unexpected MCP execution result: %+v, %v", res, err)
					}
					e := oneAuditEvent(t, &buf)
					outcome, errorType := audit.Success, ""
					if exit != 0 {
						outcome, errorType = audit.Failure, "execution_failed"
					}
					if exit == -1 {
						errorType = "execution_interrupted"
					}
					if e.Action != name || e.Outcome != outcome || e.ErrorType != errorType || e.ExitCode == nil || *e.ExitCode != exit || e.ExecutionMode != mode {
						t.Fatalf("bad execution audit: %+v", e)
					}
					if e.InputBytes == nil || *e.InputBytes != len(source) || e.InputSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(source))) || len(e.InputSHA256) != 64 {
						t.Fatalf("bad source digest: %+v", e)
					}
					if e.InputPreview != source || e.Truncated {
						t.Fatalf("short source preview changed: %+v", e)
					}
					if strings.Contains(buf.String(), "secret stdout") || strings.Contains(buf.String(), "secret stderr") {
						t.Fatal("execution output leaked")
					}
				})
			}
		}
	}
}

func TestDockerShellRejectsMissingRunner(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	if _, err := executor.NewShellExecutor(cfg, nil, nil); err == nil {
		t.Fatal("docker executor accepted a missing container runner")
	}
}

func TestAuditExecutionInvalidArguments(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
	}{
		{"missing command", ToolNameShell, map[string]any{"code": "secret-source"}},
		{"invalid command", ToolNameShell, map[string]any{"command": 123, "password": "secret-source"}},
		{"missing language", ToolNameCode, map[string]any{"code": "secret-source"}},
		{"invalid language", ToolNameCode, map[string]any{"code": "secret-source", "language": 123}},
		{"missing code", ToolNameCode, map[string]any{"language": "python", "password": "secret-source"}},
		{"invalid code", ToolNameCode, map[string]any{"code": 123, "language": "python", "password": "secret-source"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			req := mcp.CallToolRequest{}
			req.Params.Name, req.Params.Arguments = tc.tool, tc.args
			handler := shellToolHandler(auditShellRunner{})
			if tc.tool == ToolNameCode {
				handler = codeToolHandler(auditCodeRunner{})
			}
			res, err := auditMiddleware(audit.New(&buf))(handler)(context.Background(), req)
			if err != nil || !res.IsError {
				t.Fatalf("unexpected response: %+v %v", res, err)
			}
			e := oneAuditEvent(t, &buf)
			if e.Outcome != audit.Failure || e.ErrorType != "invalid_argument" || e.InputSHA256 != "" || e.InputBytes != nil || e.InputPreview != "" || strings.Contains(buf.String(), `"input_preview"`) || strings.Contains(buf.String(), "secret") {
				t.Fatalf("bad invalid-argument event: %+v", e)
			}
		})
	}
}

func TestAuditExecutionInputPreview(t *testing.T) {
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
	for _, name := range []string{ToolNameShell, ToolNameCode} {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				var buf bytes.Buffer
				srv := NewServer("token", audit.New(&buf), nil, nil)
				handler := shellToolHandler(auditShellRunner{})
				args := map[string]any{"command": tc.source}
				if name == ToolNameCode {
					handler = codeToolHandler(auditCodeRunner{})
					args = map[string]any{"code": tc.source, "language": "python"}
				}
				srv.AddTool(mcp.NewTool(name), handler)
				body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "preview", "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
				if err != nil {
					t.Fatal(err)
				}
				w := auditPost(auditedHTTP(srv), string(body), "token")
				e := oneAuditEvent(t, &buf)
				if w.Code != 200 || e.Action != name || e.Outcome != audit.Success || e.AuthResult != "passed" {
					t.Fatalf("execution failed: response=%s event=%+v", w.Body, e)
				}
				if e.InputPreview != tc.preview || e.Truncated != tc.truncated {
					t.Fatalf("preview=%q truncated=%v, want %q truncated=%v", e.InputPreview, e.Truncated, tc.preview, tc.truncated)
				}
				if !utf8.ValidString(e.InputPreview) || len(e.InputPreview) > 1024 || audit.MaxInputPreviewBytes != 1024 {
					t.Fatal("preview must be valid UTF-8 within the 1024-byte limit")
				}
				if e.InputBytes == nil || *e.InputBytes != len(tc.source) || e.InputSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(tc.source))) {
					t.Fatalf("digest must cover the full source: %+v", e)
				}
				for _, secret := range []string{hidden, "secret stdout", "secret stderr"} {
					if strings.Contains(buf.String(), secret) {
						t.Fatalf("audit contains forbidden text %q", secret)
					}
				}
			})
		}
	}
}
