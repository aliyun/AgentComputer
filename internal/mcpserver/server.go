package mcpserver

import (
	"context"
	"net/http"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/auth"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/version"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Streamable HTTP dispatches one message per POST, so call state is request-local.
func HTTPContextFunc(ctx context.Context, r *http.Request) context.Context {
	ctx = audit.RequestContext(ctx, r)
	return context.WithValue(ctx, callStateKey{}, &callState{})
}

// inflightMiddleware counts a tool call as work for as long as it runs, which
// is the signal a manual restart waits on. The library wraps this around
// every registered tool, so the built-in executors, the filesystem tools and
// every proxied external tool are covered by this one hook.
func inflightMiddleware(busy *inflight.Gate) func(server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			done := busy.Begin()
			defer done()

			return next(ctx, req)
		}
	}
}

// NewServer builds the aggregating MCP server. gate may be nil, in which case
// every registered tool is visible and callable; busy may be nil, in which case
// tool calls are not tracked and nothing will ever freeze the gate.
func NewServer(token string, recorder *audit.Recorder, gate *ToolGate, busy *inflight.Gate) *server.MCPServer {
	if gate == nil {
		return newServer(token, recorder, busy, nil, nil)
	}
	return newServer(token, recorder, busy, gate.Middleware, gate.Filter)
}

func newServer(token string, recorder *audit.Recorder, busy *inflight.Gate, admit server.ToolHandlerMiddleware, filter server.ToolFilterFunc) *server.MCPServer {
	authMiddleware := auth.MakeToolMiddleware(token)

	opts := []server.ServerOption{
		server.WithToolCapabilities(true),
		server.WithLogging(),
		server.WithHooks(auditHooks(recorder)),
		// Middlewares are applied outermost-first in registration order. Audit
		// leads so it also records rejected (unauthenticated) calls with their
		// source IP; the gate trails auth so an unauthenticated caller is told
		// "unauthorized" rather than learning which tools exist but are off.
		server.WithToolHandlerMiddleware(auditMiddleware(recorder)),
		server.WithToolHandlerMiddleware(authMiddleware),
	}
	if admit != nil {
		opts = append(opts, server.WithToolHandlerMiddleware(admit), server.WithToolFilter(filter))
	}
	// Registered last, so it is the innermost wrapper: only calls that got past
	// auth and the tool gate count as work, and a rejected call must not reset
	// the quiet period a restart waits for.
	opts = append(opts, server.WithToolHandlerMiddleware(inflightMiddleware(busy)))

	return server.NewMCPServer("Agent Computer", version.Version, opts...)
}

// NotifyToolListChanged tells connected clients to re-read tools/list. Toggling
// a tool changes what the filter returns without touching the tool registry, so
// the server emits no notification of its own and an agent would otherwise keep
// using the list it fetched at connect time.
func NotifyToolListChanged(mcpServer *server.MCPServer) {
	mcpServer.SendNotificationToAllClients("notifications/tools/list_changed", nil)
}
