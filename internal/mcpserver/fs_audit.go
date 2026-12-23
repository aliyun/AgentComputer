package mcpserver

import (
	"context"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/fsops"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Only filesystem handlers may interpret these arguments as file metadata.
func fsAuditInput(name string, next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := req.GetArguments()
		audit.Update(ctx, func(e *audit.Event) {
			resource := func(key, field string) {
				if value, ok := args[key].(string); ok {
					e.Resource[field] = value
				}
			}
			switch name {
			case ToolNameCopyFile, ToolNameMoveFile:
				resource("source", "source_path")
				resource("destination", "destination_path")
			case ToolNameListAllowedDirectories, ToolNameReadMultipleFiles:
				// These operations have no single input path.
			default:
				resource("path", "path")
			}
			switch name {
			case ToolNameReadFile, ToolNameWriteFile:
				if encoding, ok := args["encoding"].(string); ok {
					e.Details["encoding"] = encoding
				}
				if name == ToolNameWriteFile {
					e.Details["append"] = req.GetBool("append", false)
				}
			case ToolNameDeleteFile:
				e.Details["recursive"] = req.GetBool("recursive", false)
			case ToolNameModifyFile:
				_, e.Details["find_provided"] = args["find"]
				_, e.Details["replace_provided"] = args["replace"]
			case ToolNameSearchWithinFiles:
				_, e.Details["substring_provided"] = args["substring"]
			case ToolNameReadMultipleFiles:
				if paths, err := req.RequireStringSlice("paths"); err == nil {
					e.Details["requested_count"] = len(paths)
					setAuditPaths(e, paths)
				}
			}
		})
		return next(ctx, req)
	}
}

func auditFSError(ctx context.Context, err error) {
	outcome, errorType := audit.Failure, "io_error"
	if fsErr, ok := fsops.AsError(err); ok {
		switch fsErr.Type {
		case fsops.TypeDenied:
			outcome, errorType = audit.Denied, "access_denied"
		case fsops.TypeInvalidArg:
			errorType = "invalid_argument"
		case fsops.TypeNotFound, fsops.TypeNotDir, fsops.TypeIsDir, fsops.TypeExists,
			fsops.TypeTooLarge, fsops.TypeDecode, fsops.TypeIO:
			errorType = string(fsErr.Type)
		}
		audit.Update(ctx, func(e *audit.Event) {
			if fsErr.Path != "" {
				e.Resource["path"] = fsErr.Path
			}
		})
	}
	audit.Outcome(ctx, outcome, errorType)
}

func setAuditPaths(e *audit.Event, paths []string) {
	limit := len(paths)
	if limit > 8 {
		limit, e.Truncated = 8, true
	}
	e.Details["paths"] = append([]string(nil), paths[:limit]...)
}

// Typed results avoid interpreting arbitrary MCP text or structured content.
func fsToolResult(ctx context.Context, result any, text string) *mcp.CallToolResult {
	audit.Update(ctx, func(e *audit.Event) {
		e.Outcome, e.ErrorType = audit.Success, ""
		switch r := result.(type) {
		case *fsops.FileContent:
			e.Resource["path"] = r.Path
			e.Details["encoding"] = string(r.Encoding)
			// Size is the whole-file size, not bytes read for a line range.
			if !r.Partial {
				e.Details["bytes_read"] = r.Size
			}
		case *fsops.WriteResult:
			e.Resource["path"] = r.Path
			e.Details["bytes_written"] = r.BytesWritten
		case *fsops.ListResult:
			e.Resource["path"], e.Details["count"] = r.Path, len(r.Entries)
		case *fsops.MkdirResult:
			e.Resource["path"] = r.Path
		case *fsops.TransferResult:
			e.Resource["source_path"], e.Resource["destination_path"] = r.Source, r.Destination
		case *fsops.FindResult:
			e.Resource["path"], e.Details["count"] = r.Path, len(r.Matches)
		case *fsops.FileInfo:
			e.Resource["path"] = r.Path
		case allowedDirsResult:
			e.Details["count"] = len(r.Directories)
			setAuditPaths(e, r.Directories)
		case multiReadResult:
			paths := make([]string, 0, len(r.Files))
			for _, entry := range r.Files {
				paths = append(paths, entry.Path)
			}
			setAuditPaths(e, paths)
		case *fsops.FileNode:
			e.Resource["path"] = r.Path
		case *fsops.DeleteResult:
			e.Resource["path"] = r.Path
		case *fsops.ReplaceResult:
			e.Resource["path"], e.Details["count"] = r.Path, r.Replacements
		case *fsops.GrepResult:
			e.Resource["path"], e.Details["count"] = r.Path, len(r.Matches)
		default:
			e.Outcome = audit.Unknown
		}
	})
	if batch, ok := result.(multiReadResult); ok {
		failed := 0
		for _, entry := range batch.Files {
			if entry.ErrorType != "" || entry.Error != "" {
				failed++
			}
		}
		audit.Batch(ctx, len(batch.Files), failed)
	}
	return mcp.NewToolResultStructured(result, text)
}
