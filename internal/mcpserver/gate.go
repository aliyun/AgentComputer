package mcpserver

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"agentcomputer/internal/audit"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ToolGate decides which of the registered tools a client may see and call.
//
// Disabling filters rather than unregisters. server.DeleteTools would drop the
// tool definition and its handler, so re-enabling would mean rebuilding both —
// impossible for proxied tools once the upstream server is gone, and awkward
// for built-ins. Filtering leaves everything registered, which makes the toggle
// purely reversible and lets the page keep showing a disabled tool's schema.
//
// A gate is safe for concurrent use: toggles come from the admin console while
// an agent may be listing or calling tools.
type ToolGate struct {
	mu       sync.RWMutex
	disabled map[string]bool
}

func NewToolGate(disabled []string) *ToolGate {
	g := &ToolGate{disabled: make(map[string]bool, len(disabled))}
	for _, name := range disabled {
		if name != "" {
			g.disabled[name] = true
		}
	}
	return g
}

func (g *ToolGate) IsDisabled(name string) bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.disabled[name]
}

// SetDisabled toggles one tool. The name is the one clients see, i.e. the
// prefixed form for proxied tools.
func (g *ToolGate) SetDisabled(name string, disabled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if disabled {
		g.disabled[name] = true
	} else {
		delete(g.disabled, name)
	}
}

// Disabled returns disabled names in stable order.
func (g *ToolGate) Disabled() []string {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	defer g.mu.RUnlock()

	names := make([]string, 0, len(g.disabled))
	for name := range g.disabled {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Filter implements server.ToolFilterFunc: it drops disabled tools from the
// tools/list response.
func (g *ToolGate) Filter(_ context.Context, tools []mcp.Tool) []mcp.Tool {
	if g == nil {
		return tools
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if len(g.disabled) == 0 {
		return tools
	}

	kept := make([]mcp.Tool, 0, len(tools))
	for _, t := range tools {
		if !g.disabled[t.Name] {
			kept = append(kept, t)
		}
	}
	return kept
}

// Middleware rejects calls to disabled tools. Filtering the listing alone is
// not enough: a client that already knows a name — from a cached list, or a
// hardcoded prompt — can still call it.
func (g *ToolGate) Middleware(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if g.IsDisabled(req.Params.Name) {
			audit.Outcome(ctx, audit.Denied, "tool_disabled")
			return mcp.NewToolResultError(fmt.Sprintf(
				"tool %q is disabled on this server", req.Params.Name)), nil
		}
		return next(ctx, req)
	}
}
