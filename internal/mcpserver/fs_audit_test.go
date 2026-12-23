package mcpserver

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/fsops"
	"agentcomputer/internal/runtimeview"
)

func TestAuditFilesystemTypedResults(t *testing.T) {
	for _, name := range []string{
		ToolNameReadFile, ToolNameWriteFile, ToolNameListDirectory, ToolNameCreateDirectory,
		ToolNameCopyFile, ToolNameMoveFile, ToolNameSearchFiles, ToolNameGetFileInfo,
		ToolNameListAllowedDirectories, ToolNameReadMultipleFiles, ToolNameTree,
		ToolNameDeleteFile, ToolNameModifyFile, ToolNameSearchWithinFiles,
	} {
		t.Run(name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "input.txt")
			if err := os.WriteFile(path, []byte("secret-content\nsecond line\n"), 0600); err != nil {
				t.Fatal(err)
			}
			ops, err := fsops.New([]string{root}, 0)
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			srv := NewServerWithRuntime(runtimeview.NewRegistry(runtimeview.Spec{Mode: "local", Filesystem: ops}), "token", audit.New(&buf), nil)
			args := map[string]any{"path": path}
			switch name {
			case ToolNameReadFile:
				args["end_line"] = 1 // Partial=true is a successful range read.
			case ToolNameWriteFile:
				args["content"] = "secret-write-content"
			case ToolNameListDirectory, ToolNameTree:
				args["path"] = root
			case ToolNameCreateDirectory:
				args["path"] = filepath.Join(root, "newdir")
			case ToolNameCopyFile, ToolNameMoveFile:
				args = map[string]any{"source": path, "destination": filepath.Join(root, "dest.txt")}
			case ToolNameSearchFiles:
				args["path"], args["pattern"] = root, "*.txt"
			case ToolNameListAllowedDirectories:
				args = nil
			case ToolNameReadMultipleFiles:
				args = map[string]any{"paths": []string{path}}
			case ToolNameModifyFile:
				args["find"], args["replace"] = "secret-content", "secret-replacement"
			case ToolNameSearchWithinFiles:
				args["path"], args["substring"] = root, "secret-content"
			}
			body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
			if err != nil {
				t.Fatal(err)
			}
			w := auditPost(auditedHTTP(srv), string(body), "token")
			e := oneAuditEvent(t, &buf)
			if e.Action != name || e.Outcome != audit.Success || e.ErrorType != "" || e.ExitCode != nil || e.AuthResult != "passed" {
				t.Fatalf("unexpected typed audit: %+v; response %s", e, w.Body.String())
			}
			if e.InputSHA256 != "" || strings.Contains(buf.String(), "secret-") {
				t.Fatalf("file/search content leaked: %s", buf.String())
			}
			if name == ToolNameReadFile && !strings.Contains(w.Body.String(), "secret-content") {
				t.Fatal("file response content was changed")
			}
			if name == ToolNameWriteFile && e.Details["bytes_written"] != float64(len("secret-write-content")) {
				t.Fatalf("missing typed bytes: %+v", e)
			}
		})
	}
}

func TestAuditFilesystemErrorsAndBatches(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "ok.txt")
	if err := os.WriteFile(path, []byte("secret-content"), 0600); err != nil {
		t.Fatal(err)
	}
	ops, err := fsops.New([]string{root}, 0)
	if err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "missing.txt")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	for _, tc := range []struct {
		name, tool, outcome, errorType string
		args                           map[string]any
		total, failed                  int
	}{
		{"partial", ToolNameReadMultipleFiles, audit.Partial, "batch_failed", map[string]any{"paths": []string{path, missing}}, 2, 1},
		{"all failed", ToolNameReadMultipleFiles, audit.Failure, "batch_failed", map[string]any{"paths": []string{missing, outside}}, 2, 2},
		{"denied", ToolNameReadFile, audit.Denied, "access_denied", map[string]any{"path": outside}, 0, 0},
		{"not found", ToolNameReadFile, audit.Failure, "not_found", map[string]any{"path": missing}, 0, 0},
		{"missing argument", ToolNameWriteFile, audit.Failure, "invalid_argument", map[string]any{"path": path}, 0, 0},
		{"invalid source", ToolNameCopyFile, audit.Failure, "invalid_argument", map[string]any{"source": 123, "destination": path}, 0, 0},
		{"invalid encoding", ToolNameReadFile, audit.Failure, "invalid_argument", map[string]any{"path": path, "encoding": "wrong"}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			srv := NewServerWithRuntime(runtimeview.NewRegistry(runtimeview.Spec{Mode: "local", Filesystem: ops}), "token", audit.New(&buf), nil)
			body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tc.tool, "arguments": tc.args}})
			if err != nil {
				t.Fatal(err)
			}
			auditPost(auditedHTTP(srv), string(body), "token")
			e := oneAuditEvent(t, &buf)
			if e.Outcome != tc.outcome || e.ErrorType != tc.errorType || e.ExitCode != nil {
				t.Fatalf("wrong file error: %+v", e)
			}
			if tc.total > 0 && (e.Details["requested_count"] != float64(tc.total) || e.Details["failed_count"] != float64(tc.failed) || e.Details["success_count"] != float64(tc.total-tc.failed)) {
				t.Fatalf("wrong batch counts: %+v", e)
			}
			if strings.Contains(buf.String(), "secret-content") {
				t.Fatal("batch content leaked")
			}
		})
	}
}

func TestAuditFilesystemBoundsAndEscaping(t *testing.T) {
	ops, err := fsops.New([]string{t.TempDir()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	srv := NewServerWithRuntime(runtimeview.NewRegistry(runtimeview.Spec{Mode: "local", Filesystem: ops}), "token", audit.New(&buf), nil)
	paths := make([]string, 12)
	for i := range paths {
		paths[i] = "/outside/\n\t" + strings.Repeat("界", 3000)
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": ToolNameReadMultipleFiles, "arguments": map[string]any{"paths": paths}}})
	if err != nil {
		t.Fatal(err)
	}
	auditPost(auditedHTTP(srv), string(body), "token")
	e := oneAuditEvent(t, &buf)
	if !e.Truncated || e.Details["requested_count"] != float64(12) || e.Outcome != audit.Failure {
		t.Fatalf("not bounded: %+v", e)
	}
}
