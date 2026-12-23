package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"agentcomputer/internal/config"
	"agentcomputer/internal/fsops"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Filesystem tool names. They are the names MCP clients see, so they are also
// what disabled_tools and the admin console's tool switches are written in terms
// of.
const (
	ToolNameReadFile               = "read_file"
	ToolNameWriteFile              = "write_file"
	ToolNameListDirectory          = "list_directory"
	ToolNameCreateDirectory        = "create_directory"
	ToolNameCopyFile               = "copy_file"
	ToolNameMoveFile               = "move_file"
	ToolNameSearchFiles            = "search_files"
	ToolNameGetFileInfo            = "get_file_info"
	ToolNameListAllowedDirectories = "list_allowed_directories"
	ToolNameReadMultipleFiles      = "read_multiple_files"
	ToolNameTree                   = "tree"
	ToolNameDeleteFile             = "delete_file"
	ToolNameModifyFile             = "modify_file"
	ToolNameSearchWithinFiles      = "search_within_files"
)

// multiReadResult wraps the per-file entries, because structuredContent has to
// be a JSON object rather than a bare array.
type multiReadResult struct {
	Files []fsops.MultiReadEntry `json:"files"`
}

type allowedDirsResult struct {
	Directories []string `json:"directories"`
}

// treeOutputSchema is written by hand because fsops.FileNode refers to itself
// through Children, and the schema reflector inlines nested types instead of
// referencing them — generating from the Go type overflows the stack. A self
// $ref expresses the same recursion in one line.
var treeOutputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string"},
    "path": {"type": "string"},
    "type": {"type": "string", "enum": ["file", "directory", "symlink"]},
    "size": {"type": "integer"},
    "modified": {"type": "string", "format": "date-time"},
    "children": {"type": "array", "items": {"$ref": "#"}}
  },
  "required": ["name", "path", "type", "modified"]
}`)

// NewFilesystemOps builds the shared operations layer from configuration, or
// returns nil when filesystem access is turned off. The same instance backs both
// the MCP tools and the REST endpoints. Validate the roots captured by Ops, not
// a separate resolution of the configured directory aliases.
func NewFilesystemOps(cfg *config.Config) (*fsops.Ops, error) {
	if !cfg.ShouldEnableFilesystem() {
		log.Printf("[filesystem] disabled (filesystem.enabled=false)")
		return nil, nil
	}
	if len(cfg.Filesystem.AllowedDirectories) == 0 {
		log.Printf("[filesystem] no allowed directories configured, filesystem access unavailable")
		return nil, nil
	}

	ops, err := fsops.New(cfg.Filesystem.AllowedDirectories, cfg.Filesystem.MaxUploadSize)
	if err != nil {
		return nil, fmt.Errorf("filesystem: %w", err)
	}
	if err := config.ValidateResolvedFilesystemDirectories(cfg, ops.ResolvedAllowedDirs()); err != nil {
		return nil, err
	}
	return ops, nil
}

type fsTool struct {
	tool mcp.Tool
	bind func(*fsops.Ops) server.ToolHandlerFunc
}

func filesystemTools() []fsTool {
	return []fsTool{
		{
			tool: mcp.NewTool(ToolNameReadFile,
				mcp.WithDescription(`Read the contents of a file.

Text files are returned as-is; other files are returned base64-encoded. For a file too large to return whole, pass start_line and end_line to read a slice of it. start_line is 0-based and end_line is exclusive. search_within_files reports 1-based line numbers: to read a single matching line L, pass start_line=L-1 and end_line=L.`),
				mcp.WithString("path", mcp.Required(), mcp.Description("Path to the file to read")),
				mcp.WithString("encoding",
					mcp.Description(`How to return the bytes: "utf-8", "base64", or omit to choose by file type`),
					mcp.Enum("", string(fsops.EncodingText), string(fsops.EncodingBase64)),
				),
				mcp.WithNumber("start_line", mcp.Description("First line to return, 0-based (utf-8 only); for search_within_files line L, use L-1"), mcp.Min(0)),
				mcp.WithNumber("end_line", mcp.Description("Line to stop before, 0-based and exclusive (utf-8 only); to read only search_within_files line L, use start_line=L-1 and end_line=L"), mcp.Min(0)),
				mcp.WithOutputSchema[fsops.FileContent](),
			),
			bind: handleReadFile,
		},
		{
			tool: mcp.NewTool(ToolNameWriteFile,
				mcp.WithDescription("Create a file or overwrite an existing one. Parent directories are created as needed."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Path where to write the file")),
				mcp.WithString("content", mcp.Required(), mcp.Description("Content to write")),
				mcp.WithString("encoding",
					mcp.Description(`How to interpret content: "utf-8" (default) or "base64" for binary`),
					mcp.Enum("", string(fsops.EncodingText), string(fsops.EncodingBase64)),
				),
				mcp.WithBoolean("append", mcp.Description("Append instead of overwriting (default: false)")),
				mcp.WithBoolean("leading_newline", mcp.Description("Prefix the content with a newline (utf-8 only)")),
				mcp.WithBoolean("trailing_newline", mcp.Description("Append a newline to the content (utf-8 only)")),
				mcp.WithOutputSchema[fsops.WriteResult](),
			),
			bind: handleWriteFile,
		},
		{
			tool: mcp.NewTool(ToolNameListDirectory,
				mcp.WithDescription("List the files and directories directly inside a path."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Path of the directory to list")),
				mcp.WithOutputSchema[fsops.ListResult](),
			),
			bind: handleListDirectory,
		},
		{
			tool: mcp.NewTool(ToolNameCreateDirectory,
				mcp.WithDescription("Create a directory, including any missing parents. Succeeds if it already exists."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Path of the directory to create")),
				mcp.WithOutputSchema[fsops.MkdirResult](),
			),
			bind: handleCreateDirectory,
		},
		{
			tool: mcp.NewTool(ToolNameCopyFile,
				mcp.WithDescription("Copy a file, or a directory and everything under it."),
				mcp.WithString("source", mcp.Required(), mcp.Description("Source path of the file or directory")),
				mcp.WithString("destination", mcp.Required(), mcp.Description("Destination path")),
				mcp.WithOutputSchema[fsops.TransferResult](),
			),
			bind: handleCopyFile,
		},
		{
			tool: mcp.NewTool(ToolNameMoveFile,
				mcp.WithDescription("Move or rename a file or directory."),
				mcp.WithString("source", mcp.Required(), mcp.Description("Source path of the file or directory")),
				mcp.WithString("destination", mcp.Required(), mcp.Description("Destination path")),
				mcp.WithOutputSchema[fsops.TransferResult](),
			),
			bind: handleMoveFile,
		},
		{
			tool: mcp.NewTool(ToolNameSearchFiles,
				mcp.WithDescription("Recursively find files and directories whose name matches a glob pattern."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Directory to search from")),
				mcp.WithString("pattern", mcp.Required(), mcp.Description("Glob pattern matched against file names, e.g. *.go")),
				mcp.WithOutputSchema[fsops.FindResult](),
			),
			bind: handleSearchFiles,
		},
		{
			tool: mcp.NewTool(ToolNameGetFileInfo,
				mcp.WithDescription("Retrieve metadata about a file or directory: size, permissions, MIME type and timestamps."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Path to the file or directory")),
				mcp.WithOutputSchema[fsops.FileInfo](),
			),
			bind: handleGetFileInfo,
		},
		{
			tool: mcp.NewTool(ToolNameListAllowedDirectories,
				mcp.WithDescription("Return the directories these filesystem tools are allowed to access."),
				mcp.WithOutputSchema[allowedDirsResult](),
			),
			bind: handleListAllowedDirectories,
		},
		{
			tool: mcp.NewTool(ToolNameReadMultipleFiles,
				mcp.WithDescription(fmt.Sprintf(
					"Read up to %d files in one call. A file that cannot be read is reported in its own entry rather than failing the call.",
					fsops.MaxReadMultipleFiles)),
				mcp.WithArray("paths",
					mcp.Required(),
					mcp.Description("Paths of the files to read"),
					mcp.Items(map[string]any{"type": "string"}),
				),
				mcp.WithOutputSchema[multiReadResult](),
			),
			bind: handleReadMultipleFiles,
		},
		{
			tool: mcp.NewTool(ToolNameTree,
				mcp.WithDescription("Return a directory structure as a nested tree."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Path of the directory to traverse")),
				mcp.WithNumber("depth", mcp.Description("Maximum depth to traverse (default: 3)"), mcp.Min(0)),
				mcp.WithBoolean("follow_symlinks", mcp.Description("Follow symbolic links (default: false)")),
				mcp.WithRawOutputSchema(treeOutputSchema),
			),
			bind: handleTree,
		},
		{
			tool: mcp.NewTool(ToolNameDeleteFile,
				mcp.WithDescription("Delete a file, or a directory when recursive is set."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Path to the file or directory to delete")),
				mcp.WithBoolean("recursive", mcp.Description("Required to delete a directory and its contents (default: false)")),
				mcp.WithOutputSchema[fsops.DeleteResult](),
			),
			bind: handleDeleteFile,
		},
		{
			tool: mcp.NewTool(ToolNameModifyFile,
				mcp.WithDescription("Update a file by finding and replacing text, literally or by regular expression. WARNING: replaces ALL matches by default (all_occurrences=true); set all_occurrences=false to replace only the first match."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Path to the file to modify")),
				mcp.WithString("find", mcp.Required(), mcp.Description("Text to search for, or a regular expression when regex is set")),
				mcp.WithString("replace", mcp.Required(), mcp.Description("Text to replace with")),
				mcp.WithBoolean("all_occurrences", mcp.Description("Replace every match rather than the first (default: true)")),
				mcp.WithBoolean("regex", mcp.Description("Treat find as a regular expression (default: false)")),
				mcp.WithOutputSchema[fsops.ReplaceResult](),
			),
			bind: handleModifyFile,
		},
		{
			tool: mcp.NewTool(ToolNameSearchWithinFiles,
				mcp.WithDescription(`Search the contents of text files for a substring, reporting the path and 1-based line number of every match.

To read a single matching line L with read_file, pass start_line=L-1 and end_line=L: read_file uses a 0-based start and an exclusive end.

Unlike search_files, which matches file names, this reads the files themselves. Binary files and files over 10MB are skipped.`),
				mcp.WithString("path", mcp.Required(), mcp.Description("Directory to search from")),
				mcp.WithString("substring", mcp.Required(), mcp.Description("Text to look for within file contents")),
				mcp.WithNumber("depth", mcp.Description("Maximum directory depth to search (default: unlimited)"), mcp.Min(0)),
				mcp.WithNumber("max_results",
					mcp.Description(fmt.Sprintf("Maximum matches to return (default: %d)", fsops.MaxSearchResults)),
					mcp.Min(0),
				),
				mcp.WithOutputSchema[fsops.GrepResult](),
			),
			bind: handleSearchWithinFiles,
		},
	}
}

// fsToolError renders a failed operation for the model. The classification is
// included so that the model can tell "you are not allowed here" from "that file
// is not there" and correct itself.
func fsToolError(ctx context.Context, err error) *mcp.CallToolResult {
	auditFSError(ctx, err)
	if fsErr, ok := fsops.AsError(err); ok {
		return mcp.NewToolResultError(fmt.Sprintf("%s: %s", fsErr.Type, fsErr.Msg))
	}
	return mcp.NewToolResultError(err.Error())
}

func handleReadFile(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := request.RequireString("path")
		if err != nil {
			return invalidToolArgument(ctx, "path is required and must be a string"), nil
		}

		content, err := ops.Read(fsops.ReadRequest{
			Path:      path,
			Encoding:  fsops.Encoding(request.GetString("encoding", "")),
			StartLine: request.GetInt("start_line", 0),
			EndLine:   request.GetInt("end_line", 0),
		})
		if err != nil {
			return fsToolError(ctx, err), nil
		}

		// The fallback text is the file itself, so a client that ignores
		// structuredContent still gets something useful.
		return fsToolResult(ctx, content, content.Content), nil
	}
}

func handleWriteFile(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := request.RequireString("path")
		if err != nil {
			return invalidToolArgument(ctx, "path is required and must be a string"), nil
		}
		content, err := request.RequireString("content")
		if err != nil {
			return invalidToolArgument(ctx, "content is required and must be a string"), nil
		}

		result, err := ops.Write(fsops.WriteRequest{
			Path:            path,
			Content:         content,
			Encoding:        fsops.Encoding(request.GetString("encoding", "")),
			Append:          request.GetBool("append", false),
			LeadingNewline:  request.GetBool("leading_newline", false),
			TrailingNewline: request.GetBool("trailing_newline", false),
		})
		if err != nil {
			return fsToolError(ctx, err), nil
		}

		verb := "Wrote"
		if result.Created {
			verb = "Created"
		}
		return fsToolResult(ctx, result, fmt.Sprintf("%s %s (%d bytes written, now %d bytes)",
			verb, result.Path, result.BytesWritten, result.Size)), nil
	}
}

func handleListDirectory(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := request.RequireString("path")
		if err != nil {
			return invalidToolArgument(ctx, "path is required and must be a string"), nil
		}

		result, err := ops.List(path)
		if err != nil {
			return fsToolError(ctx, err), nil
		}

		var text strings.Builder
		fmt.Fprintf(&text, "%s (%d entries)\n", result.Path, len(result.Entries))
		for _, entry := range result.Entries {
			if entry.Type == fsops.KindDir {
				fmt.Fprintf(&text, "[DIR]  %s\n", entry.Name)
				continue
			}
			fmt.Fprintf(&text, "[FILE] %s - %d bytes\n", entry.Name, entry.Size)
		}
		return fsToolResult(ctx, result, text.String()), nil
	}
}

func handleCreateDirectory(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := request.RequireString("path")
		if err != nil {
			return invalidToolArgument(ctx, "path is required and must be a string"), nil
		}

		result, err := ops.Mkdir(path)
		if err != nil {
			return fsToolError(ctx, err), nil
		}

		text := fmt.Sprintf("Directory already exists: %s", result.Path)
		if result.Created {
			text = fmt.Sprintf("Created directory %s", result.Path)
		}
		return fsToolResult(ctx, result, text), nil
	}
}

func handleCopyFile(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		source, destination, errResult := requireSourceAndDestination(ctx, request)
		if errResult != nil {
			return errResult, nil
		}

		result, err := ops.Copy(source, destination)
		if err != nil {
			return fsToolError(ctx, err), nil
		}
		return fsToolResult(ctx, result,
			fmt.Sprintf("Copied %s to %s", result.Source, result.Destination)), nil
	}
}

func handleMoveFile(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		source, destination, errResult := requireSourceAndDestination(ctx, request)
		if errResult != nil {
			return errResult, nil
		}

		result, err := ops.Move(source, destination)
		if err != nil {
			return fsToolError(ctx, err), nil
		}
		return fsToolResult(ctx, result,
			fmt.Sprintf("Moved %s to %s", result.Source, result.Destination)), nil
	}
}

func requireSourceAndDestination(ctx context.Context, request mcp.CallToolRequest) (string, string, *mcp.CallToolResult) {
	source, err := request.RequireString("source")
	if err != nil {
		return "", "", invalidToolArgument(ctx, "source is required and must be a string")
	}
	destination, err := request.RequireString("destination")
	if err != nil {
		return "", "", invalidToolArgument(ctx, "destination is required and must be a string")
	}
	return source, destination, nil
}

func handleSearchFiles(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := request.RequireString("path")
		if err != nil {
			return invalidToolArgument(ctx, "path is required and must be a string"), nil
		}
		pattern, err := request.RequireString("pattern")
		if err != nil {
			return invalidToolArgument(ctx, "pattern is required and must be a string"), nil
		}

		result, err := ops.Find(path, pattern)
		if err != nil {
			return fsToolError(ctx, err), nil
		}

		if len(result.Matches) == 0 {
			return fsToolResult(ctx, result,
				fmt.Sprintf("No files matching %q under %s", pattern, result.Path)), nil
		}

		var text strings.Builder
		fmt.Fprintf(&text, "Found %d matches:\n", len(result.Matches))
		for _, match := range result.Matches {
			if match.Type == fsops.KindDir {
				fmt.Fprintf(&text, "[DIR]  %s\n", match.Path)
				continue
			}
			fmt.Fprintf(&text, "[FILE] %s - %d bytes\n", match.Path, match.Size)
		}
		return fsToolResult(ctx, result, text.String()), nil
	}
}

func handleGetFileInfo(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := request.RequireString("path")
		if err != nil {
			return invalidToolArgument(ctx, "path is required and must be a string"), nil
		}

		info, err := ops.Stat(path)
		if err != nil {
			return fsToolError(ctx, err), nil
		}

		kind := "File"
		if info.IsDirectory {
			kind = "Directory"
		}
		return fsToolResult(ctx, info, fmt.Sprintf(
			"%s: %s\nSize: %d bytes\nPermissions: %s\nType: %s\nModified: %s",
			kind, info.Path, info.Size, info.Permissions, info.MIMEType,
			info.Modified.Format("2006-01-02 15:04:05"))), nil
	}
}

func handleListAllowedDirectories(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		dirs := ops.AllowedDirs()
		result := allowedDirsResult{Directories: dirs}
		return fsToolResult(ctx, result,
			"Allowed directories:\n"+strings.Join(dirs, "\n")), nil
	}
}

func handleReadMultipleFiles(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		paths, err := request.RequireStringSlice("paths")
		if err != nil {
			return invalidToolArgument(ctx, "paths is required and must be an array of strings"), nil
		}

		entries, err := ops.ReadMultiple(paths)
		if err != nil {
			return fsToolError(ctx, err), nil
		}

		var text strings.Builder
		for _, entry := range entries {
			if entry.Error != "" {
				fmt.Fprintf(&text, "--- %s (%s: %s) ---\n", entry.Path, entry.ErrorType, entry.Error)
				continue
			}
			fmt.Fprintf(&text, "--- %s ---\n%s\n", entry.Path, entry.Content)
		}
		return fsToolResult(ctx, multiReadResult{Files: entries}, text.String()), nil
	}
}

func handleTree(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := request.RequireString("path")
		if err != nil {
			return invalidToolArgument(ctx, "path is required and must be a string"), nil
		}

		node, err := ops.Tree(path, request.GetInt("depth", 0), request.GetBool("follow_symlinks", false))
		if err != nil {
			return fsToolError(ctx, err), nil
		}

		var text strings.Builder
		writeTreeText(&text, node, 0)
		return fsToolResult(ctx, node, text.String()), nil
	}
}

func writeTreeText(out *strings.Builder, node *fsops.FileNode, depth int) {
	fmt.Fprintf(out, "%s%s", strings.Repeat("  ", depth), node.Name)
	if node.Type == fsops.KindDir {
		out.WriteString("/")
	}
	out.WriteString("\n")
	for _, child := range node.Children {
		writeTreeText(out, child, depth+1)
	}
}

func handleDeleteFile(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := request.RequireString("path")
		if err != nil {
			return invalidToolArgument(ctx, "path is required and must be a string"), nil
		}

		result, err := ops.Delete(path, request.GetBool("recursive", false))
		if err != nil {
			return fsToolError(ctx, err), nil
		}
		return fsToolResult(ctx, result,
			fmt.Sprintf("Deleted %s %s", result.Type, result.Path)), nil
	}
}

func handleModifyFile(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := request.RequireString("path")
		if err != nil {
			return invalidToolArgument(ctx, "path is required and must be a string"), nil
		}
		find, err := request.RequireString("find")
		if err != nil {
			return invalidToolArgument(ctx, "find is required and must be a string"), nil
		}
		replace, err := request.RequireString("replace")
		if err != nil {
			return invalidToolArgument(ctx, "replace is required and must be a string"), nil
		}

		allOccurrences := request.GetBool("all_occurrences", true)
		result, err := ops.Replace(fsops.ReplaceRequest{
			Path:           path,
			Find:           find,
			Replace:        replace,
			AllOccurrences: &allOccurrences,
			Regex:          request.GetBool("regex", false),
		})
		if err != nil {
			return fsToolError(ctx, err), nil
		}
		return fsToolResult(ctx, result, fmt.Sprintf(
			"Made %d replacements in %s", result.Replacements, result.Path)), nil
	}
}

func handleSearchWithinFiles(ops *fsops.Ops) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := request.RequireString("path")
		if err != nil {
			return invalidToolArgument(ctx, "path is required and must be a string"), nil
		}
		substring, err := request.RequireString("substring")
		if err != nil {
			return invalidToolArgument(ctx, "substring is required and must be a string"), nil
		}

		result, err := ops.Grep(fsops.GrepRequest{
			Path:       path,
			Substring:  substring,
			Depth:      request.GetInt("depth", 0),
			MaxResults: request.GetInt("max_results", 0),
		})
		if err != nil {
			return fsToolError(ctx, err), nil
		}

		if len(result.Matches) == 0 {
			return fsToolResult(ctx, result,
				fmt.Sprintf("No occurrences of %q under %s", substring, result.Path)), nil
		}

		var text strings.Builder
		fmt.Fprintf(&text, "Found %d occurrences of %q:\n", len(result.Matches), substring)
		for _, match := range result.Matches {
			fmt.Fprintf(&text, "%s:%d: %s\n", match.Path, match.Line, match.Text)
		}
		if result.Truncated {
			fmt.Fprintf(&text, "\nResults truncated; there may be more matches.\n")
		}
		return fsToolResult(ctx, result, text.String()), nil
	}
}
