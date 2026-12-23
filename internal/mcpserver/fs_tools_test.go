package mcpserver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"agentcomputer/internal/fsops"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// fsHandlers returns the registered handlers keyed by tool name, so the tests
// exercise the same pairing the server does.
func fsHandlers(t *testing.T) (map[string]server.ToolHandlerFunc, string) {
	t.Helper()

	// macOS puts /var behind a symlink, which confinement would reject.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	ops, err := fsops.New([]string{root}, 0)
	if err != nil {
		t.Fatalf("new ops: %v", err)
	}

	handlers := make(map[string]server.ToolHandlerFunc)
	for _, entry := range filesystemTools() {
		handlers[entry.tool.Name] = entry.bind(ops)
	}
	return handlers, root
}

func callTool(t *testing.T, handler server.ToolHandlerFunc, args map[string]any) *mcp.CallToolResult {
	t.Helper()

	var request mcp.CallToolRequest
	request.Params.Arguments = args
	res, err := handler(context.Background(), request)
	if err != nil {
		t.Fatalf("handler returned a transport error: %v", err)
	}
	if res == nil {
		t.Fatal("handler returned no result")
	}
	return res
}

func resultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()

	if len(res.Content) == 0 {
		t.Fatal("expected fallback text alongside the structured content")
	}
	text, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("expected text content, got %T", res.Content[0])
	}
	return text.Text
}

// TestFilesystemToolHandlers walks the tools in an order where each one has
// something to act on, and checks that every result carries structured content
// of the type the tool declares.
func TestFilesystemToolHandlers(t *testing.T) {
	handlers, root := fsHandlers(t)
	file := filepath.Join(root, "notes.txt")

	steps := []struct {
		tool  string
		args  map[string]any
		check func(t *testing.T, res *mcp.CallToolResult)
	}{
		{ToolNameWriteFile, map[string]any{"path": file, "content": "alpha\nbeta\n"},
			func(t *testing.T, res *mcp.CallToolResult) {
				result, ok := res.StructuredContent.(*fsops.WriteResult)
				if !ok {
					t.Fatalf("expected *fsops.WriteResult, got %T", res.StructuredContent)
				}
				if !result.Created || result.BytesWritten != 11 {
					t.Errorf("unexpected write result %+v", result)
				}
				if !strings.Contains(resultText(t, res), "Created") {
					t.Errorf("expected the text to report a creation, got %q", resultText(t, res))
				}
			}},
		{ToolNameReadFile, map[string]any{"path": file},
			func(t *testing.T, res *mcp.CallToolResult) {
				content, ok := res.StructuredContent.(*fsops.FileContent)
				if !ok {
					t.Fatalf("expected *fsops.FileContent, got %T", res.StructuredContent)
				}
				if content.Content != "alpha\nbeta\n" {
					t.Errorf("unexpected content %q", content.Content)
				}
				if resultText(t, res) != content.Content {
					t.Error("expected the fallback text to be the file itself")
				}
			}},
		{ToolNameReadFile, map[string]any{"path": file, "start_line": float64(1), "end_line": float64(2)},
			func(t *testing.T, res *mcp.CallToolResult) {
				content := res.StructuredContent.(*fsops.FileContent)
				if !content.Partial || content.Content != "beta" {
					t.Errorf("expected the second line only, got %+v", content)
				}
			}},
		{ToolNameModifyFile, map[string]any{"path": file, "find": "alpha", "replace": "omega"},
			func(t *testing.T, res *mcp.CallToolResult) {
				result, ok := res.StructuredContent.(*fsops.ReplaceResult)
				if !ok {
					t.Fatalf("expected *fsops.ReplaceResult, got %T", res.StructuredContent)
				}
				if result.Replacements != 1 {
					t.Errorf("expected 1 replacement, got %d", result.Replacements)
				}
			}},
		{ToolNameGetFileInfo, map[string]any{"path": file},
			func(t *testing.T, res *mcp.CallToolResult) {
				info, ok := res.StructuredContent.(*fsops.FileInfo)
				if !ok {
					t.Fatalf("expected *fsops.FileInfo, got %T", res.StructuredContent)
				}
				if !info.IsFile {
					t.Error("expected a file")
				}
			}},
		{ToolNameCreateDirectory, map[string]any{"path": filepath.Join(root, "sub")},
			func(t *testing.T, res *mcp.CallToolResult) {
				result, ok := res.StructuredContent.(*fsops.MkdirResult)
				if !ok {
					t.Fatalf("expected *fsops.MkdirResult, got %T", res.StructuredContent)
				}
				if !result.Created {
					t.Error("expected the directory to be created")
				}
			}},
		{ToolNameCopyFile, map[string]any{"source": file, "destination": filepath.Join(root, "sub", "copy.txt")},
			func(t *testing.T, res *mcp.CallToolResult) {
				result, ok := res.StructuredContent.(*fsops.TransferResult)
				if !ok {
					t.Fatalf("expected *fsops.TransferResult, got %T", res.StructuredContent)
				}
				if result.Type != fsops.KindFile {
					t.Errorf("expected a file copy, got %q", result.Type)
				}
			}},
		{ToolNameMoveFile, map[string]any{"source": filepath.Join(root, "sub", "copy.txt"), "destination": filepath.Join(root, "sub", "moved.txt")},
			func(t *testing.T, res *mcp.CallToolResult) {
				result := res.StructuredContent.(*fsops.TransferResult)
				if filepath.Base(result.Destination) != "moved.txt" {
					t.Errorf("unexpected destination %q", result.Destination)
				}
			}},
		{ToolNameListDirectory, map[string]any{"path": root},
			func(t *testing.T, res *mcp.CallToolResult) {
				result, ok := res.StructuredContent.(*fsops.ListResult)
				if !ok {
					t.Fatalf("expected *fsops.ListResult, got %T", res.StructuredContent)
				}
				if len(result.Entries) != 2 {
					t.Errorf("expected 2 entries, got %d", len(result.Entries))
				}
			}},
		{ToolNameTree, map[string]any{"path": root, "depth": float64(2)},
			func(t *testing.T, res *mcp.CallToolResult) {
				node, ok := res.StructuredContent.(*fsops.FileNode)
				if !ok {
					t.Fatalf("expected *fsops.FileNode, got %T", res.StructuredContent)
				}
				if node.Type != fsops.KindDir || len(node.Children) == 0 {
					t.Errorf("expected a populated directory node, got %+v", node)
				}
			}},
		{ToolNameReadMultipleFiles, map[string]any{"paths": []any{file, filepath.Join(root, "missing.txt")}},
			func(t *testing.T, res *mcp.CallToolResult) {
				result, ok := res.StructuredContent.(multiReadResult)
				if !ok {
					t.Fatalf("expected multiReadResult, got %T", res.StructuredContent)
				}
				if len(result.Files) != 2 {
					t.Fatalf("expected 2 entries, got %d", len(result.Files))
				}
				if result.Files[1].ErrorType != fsops.TypeNotFound {
					t.Errorf("expected the missing file reported as not_found, got %q", result.Files[1].ErrorType)
				}
			}},
		{ToolNameSearchFiles, map[string]any{"path": root, "pattern": "*.txt"},
			func(t *testing.T, res *mcp.CallToolResult) {
				result, ok := res.StructuredContent.(*fsops.FindResult)
				if !ok {
					t.Fatalf("expected *fsops.FindResult, got %T", res.StructuredContent)
				}
				if len(result.Matches) != 2 {
					t.Errorf("expected 2 matches, got %d", len(result.Matches))
				}
			}},
		{ToolNameSearchWithinFiles, map[string]any{"path": root, "substring": "beta"},
			func(t *testing.T, res *mcp.CallToolResult) {
				result, ok := res.StructuredContent.(*fsops.GrepResult)
				if !ok {
					t.Fatalf("expected *fsops.GrepResult, got %T", res.StructuredContent)
				}
				if len(result.Matches) == 0 {
					t.Fatal("expected at least one match")
				}
				if result.Matches[0].Line != 2 {
					t.Errorf("expected the match on line 2, got %d", result.Matches[0].Line)
				}
			}},
		{ToolNameListAllowedDirectories, nil,
			func(t *testing.T, res *mcp.CallToolResult) {
				result, ok := res.StructuredContent.(allowedDirsResult)
				if !ok {
					t.Fatalf("expected allowedDirsResult, got %T", res.StructuredContent)
				}
				if len(result.Directories) != 1 || result.Directories[0] != root {
					t.Errorf("expected the allowed root %s, got %v", root, result.Directories)
				}
			}},
		{ToolNameDeleteFile, map[string]any{"path": file},
			func(t *testing.T, res *mcp.CallToolResult) {
				result, ok := res.StructuredContent.(*fsops.DeleteResult)
				if !ok {
					t.Fatalf("expected *fsops.DeleteResult, got %T", res.StructuredContent)
				}
				if result.Type != fsops.KindFile {
					t.Errorf("expected a file deletion, got %q", result.Type)
				}
			}},
	}

	for _, step := range steps {
		t.Run(step.tool, func(t *testing.T) {
			handler, ok := handlers[step.tool]
			if !ok {
				t.Fatalf("no handler registered for %s", step.tool)
			}

			res := callTool(t, handler, step.args)
			if res.IsError {
				t.Fatalf("unexpected error result: %s", resultText(t, res))
			}
			if res.StructuredContent == nil {
				t.Fatal("expected structured content")
			}
			if resultText(t, res) == "" {
				t.Error("expected non-empty fallback text")
			}
			step.check(t, res)
		})
	}
}

// TestFilesystemToolHandlers_MissingArguments checks that a call with nothing
// filled in is reported as a tool error rather than a transport failure, since
// the model has to be able to read the complaint and retry.
func TestFilesystemToolHandlers_MissingArguments(t *testing.T) {
	handlers, _ := fsHandlers(t)

	for name, handler := range handlers {
		if name == ToolNameListAllowedDirectories {
			continue // takes no arguments
		}
		t.Run(name, func(t *testing.T) {
			res := callTool(t, handler, map[string]any{})
			if !res.IsError {
				t.Errorf("expected an error result, got %q", resultText(t, res))
			}
		})
	}
}

func TestFilesystemToolHandlers_ErrorsCarryClassification(t *testing.T) {
	handlers, root := fsHandlers(t)

	cases := []struct {
		name   string
		tool   string
		args   map[string]any
		prefix fsops.ErrorType
	}{
		{"missing file", ToolNameReadFile,
			map[string]any{"path": filepath.Join(root, "nope.txt")}, fsops.TypeNotFound},
		{"outside allowed dirs", ToolNameReadFile,
			map[string]any{"path": "/etc/passwd"}, fsops.TypeDenied},
		{"read a directory", ToolNameReadFile,
			map[string]any{"path": root}, fsops.TypeIsDir},
		{"delete a directory without recursive", ToolNameDeleteFile,
			map[string]any{"path": root}, fsops.TypeIsDir},
		{"invalid glob", ToolNameSearchFiles,
			map[string]any{"path": root, "pattern": "[unclosed"}, fsops.TypeInvalidArg},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := callTool(t, handlers[tc.tool], tc.args)
			if !res.IsError {
				t.Fatalf("expected an error result, got %q", resultText(t, res))
			}
			if text := resultText(t, res); !strings.HasPrefix(text, string(tc.prefix)+": ") {
				t.Errorf("expected the text to lead with %q, got %q", tc.prefix, text)
			}
		})
	}
}
