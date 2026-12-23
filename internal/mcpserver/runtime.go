package mcpserver

import (
	"context"
	"fmt"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/runtimeview"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// NewServerWithRuntime registers the dynamic shell, code, language and filesystem
// built-ins. Unlike NewServer it uses only the registry's tool policy, including
// for tools registered later by the Secrets service and the proxy manager. Those
// non-runtime tools still need their usual registration and lifecycle owners.
func NewServerWithRuntime(runtime *runtimeview.Registry, token string, recorder *audit.Recorder, busy *inflight.Gate) *server.MCPServer {
	files := filesystemTools()
	policy := &runtimeTools{registry: runtime, fileNames: make(map[string]bool, len(files))}
	for _, entry := range files {
		policy.fileNames[entry.tool.Name] = true
	}
	s := newServer(token, recorder, busy, policy.middleware, policy.filter)
	s.AddTool(shellTool(), policy.builtin(ToolNameShell, func(view runtimeview.Snapshot) server.ToolHandlerFunc {
		return shellToolHandler(view.Shell)
	}))
	s.AddTool(codeTool("Execute code in the effective execution environment."), policy.builtin(ToolNameCode, func(view runtimeview.Snapshot) server.ToolHandlerFunc {
		return codeToolHandler(view.Code)
	}))
	s.AddTool(languagesTool(), policy.builtin(ToolNameLanguages, func(view runtimeview.Snapshot) server.ToolHandlerFunc {
		return func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return languagesToolResult(ctx, view.LanguageInventory())
		}
	}))
	for _, entry := range files {
		name := entry.tool.Name
		s.AddTool(entry.tool, policy.builtin(name, func(view runtimeview.Snapshot) server.ToolHandlerFunc {
			return fsAuditInput(name, entry.bind(view.Filesystem))
		}))
	}
	runtime.OnChange(func() { NotifyToolListChanged(s) })
	return s
}

type runtimeTools struct {
	registry  *runtimeview.Registry
	fileNames map[string]bool
}

// access is shared by discovery and invocation. The empty scope denotes an
// operation without a runtime resource reference (metadata or externally owned).
func (p *runtimeTools) access(view runtimeview.Snapshot, name string) (runtimeview.Scope, string) {
	if view.ToolDisabled(name) {
		return "", "tool_disabled"
	}
	switch name {
	case ToolNameShell:
		if view.Shell == nil {
			return "", "tool_unavailable"
		}
		return view.ShellScope, ""
	case ToolNameCode:
		if view.Code == nil {
			return "", "tool_unavailable"
		}
		return view.CodeScope, ""
	case ToolNameLanguages:
		if view.Code == nil {
			return "", "tool_unavailable"
		}
	}
	if p.fileNames[name] {
		if view.Filesystem == nil {
			return "", "tool_unavailable"
		}
		return view.FilesystemScope, ""
	}
	return "", ""
}

func (p *runtimeTools) filter(_ context.Context, tools []mcp.Tool) []mcp.Tool {
	view := p.registry.Current()
	kept := make([]mcp.Tool, 0, len(tools))
	for _, tool := range tools {
		scope, rejection := p.access(view, tool.Name)
		if rejection != "" || view.Draining(scope) {
			continue
		}
		if tool.Name == ToolNameCode {
			tool.Description = codeDescription(view.Code.Description())
		}
		kept = append(kept, tool)
	}
	return kept
}

type toolAdmissionKey struct{}
type toolAdmission struct {
	policy *runtimeTools
	name   string
	view   runtimeview.Snapshot
}

func (p *runtimeTools) admit(name string) (runtimeview.Snapshot, func(), string) {
	var rejection string
	view, release, err := p.registry.Acquire(func(view runtimeview.Snapshot) runtimeview.Scope {
		var scope runtimeview.Scope
		scope, rejection = p.access(view, name)
		return scope
	})
	if err != nil {
		rejection = "tool_draining"
	}
	return view, release, rejection
}

func rejectTool(ctx context.Context, name, reason string) *mcp.CallToolResult {
	audit.Outcome(ctx, audit.Denied, reason)
	switch reason {
	case "tool_disabled":
		return mcp.NewToolResultError(fmt.Sprintf("tool %q is disabled on this server", name))
	case "tool_draining":
		return mcp.NewToolResultError(fmt.Sprintf("tool %q is being reconfigured", name))
	default:
		return mcp.NewToolResultError(fmt.Sprintf("tool %q is unavailable on this server", name))
	}
}

func (p *runtimeTools) middleware(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		name := req.Params.Name
		view, release, rejection := p.admit(name)
		if rejection != "" {
			return rejectTool(ctx, name, rejection), nil
		}
		defer release()
		return next(context.WithValue(ctx, toolAdmissionKey{}, toolAdmission{p, name, view}), req)
	}
}

// SDK middleware admits wire requests. A stored built-in handler also admits
// direct calls, so retaining its function value cannot retain an old executor,
// an old filesystem, or a way around the current tool policy.
func (p *runtimeTools) builtin(name string, bind func(runtimeview.Snapshot) server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if admitted, ok := ctx.Value(toolAdmissionKey{}).(toolAdmission); ok && admitted.policy == p && admitted.name == name {
			return bind(admitted.view)(ctx, req)
		}
		view, release, rejection := p.admit(name)
		if rejection != "" {
			return rejectTool(ctx, name, rejection), nil
		}
		defer release()
		return bind(view)(ctx, req)
	}
}
