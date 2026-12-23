package mcpserver

import (
	"context"
	"errors"
	"sync"
	"time"

	"agentcomputer/internal/audit"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type callStateKey struct{}

// Mutable call state must not be shared between concurrent requests.
type callState struct {
	mu       sync.Mutex
	id       any
	started  time.Time
	entered  bool
	rejected bool
}

func auditHooks(recorder *audit.Recorder) *server.Hooks {
	hooks := &server.Hooks{}
	hooks.AddOnRequestInitialization(func(ctx context.Context, id any, message any) error {
		toolName := toolWithDuplicateSecrets(message)
		if toolName == "" {
			return nil
		}
		// Raw rejection bypasses OnError and middleware, including HTTP call state.
		err := errors.New("invalid_argument: duplicate secrets fields or targets")
		if state, ok := ctx.Value(callStateKey{}).(*callState); ok {
			state.mu.Lock()
			alreadyRejected := state.rejected
			state.rejected = true
			state.mu.Unlock()
			if alreadyRejected {
				return err
			}
		}
		ctx, span := audit.Begin(ctx, recorder, "mcp", "mcp.request_rejected")
		span.StartAt(audit.Request(ctx).Started)
		defer span.Finish()
		audit.Update(ctx, func(e *audit.Event) {
			e.MCPRequestID, e.ToolName = id, toolName
			e.Details["secret_sensitive"] = true
		})
		audit.Outcome(ctx, audit.Failure, "invalid_argument")
		return err
	})
	hooks.AddBeforeCallTool(func(ctx context.Context, id any, _ *mcp.CallToolRequest) {
		if state, ok := ctx.Value(callStateKey{}).(*callState); ok {
			state.mu.Lock()
			state.id, state.started = id, time.Now()
			state.mu.Unlock()
		}
	})
	hooks.AddOnError(func(ctx context.Context, id any, method mcp.MCPMethod, message any, err error) {
		if method != mcp.MethodToolsCall {
			return
		}
		state, ok := ctx.Value(callStateKey{}).(*callState)
		if !ok {
			// Only HTTP supplies the per-message state needed to deduplicate.
			return
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.entered || state.rejected {
			return
		}
		var decodeErr *server.UnparsableMessageError
		var errorType, toolName string
		switch {
		case errors.Is(err, server.ErrToolNotFound):
			errorType = "tool_not_found"
			if request, ok := message.(*mcp.CallToolRequest); ok {
				toolName = request.Params.Name
			}
		case errors.As(err, &decodeErr) && decodeErr.GetMethod() == mcp.MethodToolsCall:
			errorType = "invalid_argument"
		default:
			return
		}
		// Raw decode-error messages may contain sensitive arguments.
		state.rejected = true
		ctx, span := audit.Begin(ctx, recorder, "mcp", "mcp.request_rejected")
		span.StartAt(audit.Request(ctx).Started)
		defer span.Finish()
		audit.Update(ctx, func(e *audit.Event) {
			e.MCPRequestID, e.ToolName = id, toolName
			if errorType == "invalid_argument" {
				e.Details["secret_sensitive"] = true
			}
		})
		audit.Outcome(ctx, audit.Failure, errorType)
	})
	return hooks
}

// Handlers annotate typed results; arbitrary MCP content must not establish success.
func auditMiddleware(recorder *audit.Recorder) func(server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (result *mcp.CallToolResult, err error) {
			action := "external_tool_call"
			switch req.Params.Name {
			case ToolNameSecrets:
				action = "secret.list"
			case ToolNameShell, ToolNameCode, ToolNameLanguages,
				ToolNameReadFile, ToolNameWriteFile, ToolNameListDirectory, ToolNameCreateDirectory,
				ToolNameCopyFile, ToolNameMoveFile, ToolNameSearchFiles, ToolNameGetFileInfo,
				ToolNameListAllowedDirectories, ToolNameReadMultipleFiles, ToolNameTree,
				ToolNameDeleteFile, ToolNameModifyFile, ToolNameSearchWithinFiles:
				action = req.Params.Name
			}
			ctx, span := audit.Begin(ctx, recorder, "mcp", action)
			defer func() {
				if p := recover(); p != nil {
					audit.Outcome(ctx, audit.Failure, "panic")
					_ = span.Finish()
					if req.Params.Name == ToolNameSecrets || ((req.Params.Name == ToolNameShell || req.Params.Name == ToolNameCode) && toolHasSecretRefs(req)) {
						panic("secret-sensitive tool failed")
					}
					panic(p)
				}
				_ = span.Finish()
			}()
			var id any
			if state, ok := ctx.Value(callStateKey{}).(*callState); ok {
				state.mu.Lock()
				state.entered = true
				id = state.id
				span.StartAt(state.started)
				state.mu.Unlock()
			}
			audit.Update(ctx, func(e *audit.Event) {
				e.ToolName, e.MCPRequestID = req.Params.Name, id
			})

			result, err = next(ctx, req)
			audit.Update(ctx, func(e *audit.Event) {
				// Do not overwrite an explicit denied/partial/exec/proxy result.
				if e.Outcome != audit.Unknown {
					return
				}
				if err != nil {
					e.Outcome, e.ErrorType = audit.Failure, callErrorType(err, "tool_error")
				} else if result != nil && result.IsError {
					e.Outcome, e.ErrorType = audit.Failure, "tool_error"
				}
				// A non-error wrapper alone does not establish business success.
			})
			return result, err
		}
	}
}

func callErrorType(err error, fallback string) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return fallback
	}
}

// Requested docker configuration may have fallen back to local execution.
func executionMode(exec any) string {
	if r, ok := exec.(interface{ IsRestricted() bool }); ok && r.IsRestricted() {
		return "local-restricted"
	}
	if s, ok := exec.(interface{ IsDocker() bool }); ok {
		if s.IsDocker() {
			return "docker"
		}
		return "local"
	}
	return ""
}

func invalidToolArgument(ctx context.Context, message string) *mcp.CallToolResult {
	audit.Outcome(ctx, audit.Failure, "invalid_argument")
	return mcp.NewToolResultError(message)
}
