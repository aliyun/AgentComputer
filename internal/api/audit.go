package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/fsops"
)

// Match chi's raw routing path without logging arbitrary paths or queries.
func restAuditPolicy(r *http.Request) audit.HTTPPolicy {
	path := r.URL.RawPath
	if path == "" {
		path = r.URL.Path
	}
	path = strings.TrimPrefix(path, "/api/v1")
	if policy, ok := audit.SecretsHTTPPolicy(path, r.Method, "/secrets"); ok {
		policy.Route = "/api/v1" + policy.Route
		return policy
	}
	method, action := "", ""
	switch path {
	case "/health":
		if r.Method == http.MethodGet {
			return audit.HTTPPolicy{Skip: true}
		}
		method = http.MethodGet
	case "/exec/shell":
		method, action = http.MethodPost, "run_shell_cmd"
	case "/exec/code":
		method, action = http.MethodPost, "run_code"
	case "/languages":
		method, action = http.MethodGet, "get_supported_languages"
	case "/capabilities":
		method, action = http.MethodGet, "get_capabilities"
	case "/file/upload":
		method, action = http.MethodPost, "upload_file"
	case "/file/download":
		method, action = http.MethodGet, "download_file"
	case "/file/read_file", "/file/read_multiple_files", "/file/write_file",
		"/file/modify_file", "/file/delete_file", "/file/copy_file", "/file/move_file",
		"/file/list_directory", "/file/create_directory", "/file/tree",
		"/file/get_file_info", "/file/search_files", "/file/search_within_files",
		"/file/list_allowed_directories":
		method, action = http.MethodPost, strings.TrimPrefix(path, "/file/")
	}
	if method == "" {
		return audit.HTTPPolicy{Action: "http.request_rejected", Route: "/api/v1/*"}
	}
	if r.Method != method {
		action = "http.request_rejected"
	}
	return audit.HTTPPolicy{Action: action, Route: "/api/v1" + path}
}

// Requested docker configuration may have fallen back to local execution.
func actualExecutionMode(exec any) string {
	known := false
	if e, ok := exec.(interface{ IsRestricted() bool }); ok {
		known = true
		if e.IsRestricted() {
			return "local-restricted"
		}
	}
	if e, ok := exec.(interface{ IsDocker() bool }); ok {
		known = true
		if e.IsDocker() {
			return "docker"
		}
	}
	if known {
		return "local"
	}
	return audit.Unknown
}

func auditExecError(ctx context.Context, err error) {
	errorType := "execution_failed"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		errorType = "timeout"
	case errors.Is(err, context.Canceled):
		errorType = "canceled"
	}
	audit.Outcome(ctx, audit.Failure, errorType)
}

func auditFileFailure(ctx context.Context, kind fsops.ErrorType) {
	errorType := string(fsops.TypeIO)
	switch kind {
	case fsops.TypeDenied:
		audit.Outcome(ctx, audit.Denied, "access_denied")
		return
	case fsops.TypeNotFound, fsops.TypeInvalidArg, fsops.TypeNotDir,
		fsops.TypeIsDir, fsops.TypeExists, fsops.TypeTooLarge, fsops.TypeDecode, fsops.TypeIO, "unavailable":
		errorType = string(kind)
	}
	audit.Outcome(ctx, audit.Failure, errorType)
}

func auditPath(ctx context.Context, path string) {
	audit.Update(ctx, func(e *audit.Event) { e.Resource["path"] = path })
}

// Bound samples before retaining them for the lifetime of the request.
func auditPaths(e *audit.Event, paths []string) {
	if len(paths) > 8 {
		paths = paths[:8]
		e.Truncated = true
	}
	e.Details["paths"] = append([]string(nil), paths...)
}

func auditFileRequest(ctx context.Context, request any) {
	audit.Update(ctx, func(e *audit.Event) {
		switch req := request.(type) {
		case fsops.ReadRequest:
			e.Resource["path"] = req.Path
			e.Details["encoding"] = string(req.Encoding)
		case fsops.WriteRequest:
			e.Resource["path"] = req.Path
			e.Details["encoding"], e.Details["append"] = string(req.Encoding), req.Append
		case fsops.ReplaceRequest:
			e.Resource["path"] = req.Path
			e.Details["find_provided"], e.Details["replace_provided"] = req.Find != "", req.Replace != ""
		case fsops.GrepRequest:
			e.Resource["path"] = req.Path
			e.Details["substring_provided"] = req.Substring != ""
		case apitypes.PathRequest:
			e.Resource["path"] = req.Path
		case apitypes.DeleteRequest:
			e.Resource["path"] = req.Path
			e.Details["recursive"] = req.Recursive
		case apitypes.TransferRequest:
			e.Resource["source_path"], e.Resource["destination_path"] = req.Source, req.Destination
		case apitypes.FindRequest:
			e.Resource["path"] = req.Path
		case apitypes.TreeRequest:
			e.Resource["path"] = req.Path
		case apitypes.MultiReadRequest:
			e.Details["requested_count"] = len(req.Paths)
			auditPaths(e, req.Paths)
		}
	})
}

// Typed metadata excludes file contents, match text, and error messages.
func auditFileResult(ctx context.Context, result any) {
	if batch, ok := result.(apitypes.MultiReadResponse); ok {
		failed := 0
		var bytesRead int64
		audit.Update(ctx, func(e *audit.Event) {
			requested, _ := e.Details["paths"].([]string)
			paths := make([]string, 0, 8)
			for i, entry := range batch.Files {
				path := entry.Path
				if entry.ErrorType != "" || entry.Error != "" {
					failed++
					if i < len(requested) {
						path = requested[i]
					}
				} else {
					bytesRead += entry.Size
				}
				if i < 8 {
					paths = append(paths, path)
				}
			}
			auditPaths(e, paths)
			e.Truncated = e.Truncated || len(batch.Files) > 8
			e.Details["bytes_read"] = bytesRead
		})
		audit.Batch(ctx, len(batch.Files), failed)
		return
	}
	audit.Update(ctx, func(e *audit.Event) {
		e.Outcome, e.ErrorType = audit.Success, ""
		switch data := result.(type) {
		case *fsops.FileContent:
			e.Resource["path"] = data.Path
			e.Details["encoding"] = string(data.Encoding)
			bytesRead := data.Size
			if data.Partial {
				// Partial is a requested line range, not a failed sub-operation.
				bytesRead = int64(len(data.Content))
			}
			e.Details["bytes_read"] = bytesRead
		case *fsops.WriteResult:
			e.Resource["path"] = data.Path
			e.Details["bytes_written"] = data.BytesWritten
		case *fsops.ReplaceResult:
			e.Resource["path"] = data.Path
			e.Details["count"] = data.Replacements
		case *fsops.DeleteResult:
			e.Resource["path"] = data.Path
		case *fsops.TransferResult:
			e.Resource["source_path"], e.Resource["destination_path"] = data.Source, data.Destination
		case *fsops.ListResult:
			e.Resource["path"] = data.Path
			e.Details["count"] = len(data.Entries)
		case *fsops.MkdirResult:
			e.Resource["path"] = data.Path
		case *fsops.FileNode:
			e.Resource["path"] = data.Path
		case *fsops.FileInfo:
			e.Resource["path"] = data.Path
		case *fsops.FindResult:
			e.Resource["path"] = data.Path
			e.Details["count"] = len(data.Matches)
		case *fsops.GrepResult:
			e.Resource["path"] = data.Path
			e.Details["count"] = len(data.Matches)
		case apitypes.AllowedDirsResponse:
			e.Details["count"] = len(data.Directories)
			auditPaths(e, data.Directories)
		default:
			e.Outcome = audit.Unknown
		}
	})
}
