package mcpserver

import (
	"context"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"

	"agentcomputer/internal/audit"

	"github.com/mark3labs/mcp-go/mcp"
)

func names(tools []mcp.Tool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name)
	}
	return out
}

func TestToolGate_FilterHidesDisabled(t *testing.T) {
	gate := NewToolGate([]string{"run_code", "playwright_browser_pdf_save"})
	all := []mcp.Tool{
		{Name: "run_shell_cmd"},
		{Name: "run_code"},
		{Name: "playwright_browser_pdf_save"},
		{Name: "playwright_browser_click"},
	}

	got := names(gate.Filter(context.Background(), all))
	want := []string{"run_shell_cmd", "playwright_browser_click"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("expected %v, got %v", want, got)
	}
}

// With nothing disabled the filter must be a pass-through, including for a
// gate built from an empty or nil list.
func TestToolGate_FilterPassesThroughWhenNothingDisabled(t *testing.T) {
	all := []mcp.Tool{{Name: "a"}, {Name: "b"}}
	for label, gate := range map[string]*ToolGate{
		"nil-gate":   nil,
		"empty-list": NewToolGate(nil),
		"blank-name": NewToolGate([]string{""}),
	} {
		if got := names(gate.Filter(context.Background(), all)); !reflect.DeepEqual(got, []string{"a", "b"}) {
			t.Errorf("%s: expected both tools, got %v", label, got)
		}
	}
}

// Hiding a tool from tools/list is not enough on its own: a client holding a
// cached list, or a prompt with the name baked in, can still call it.
func TestToolGate_MiddlewareRejectsDisabledCall(t *testing.T) {
	gate := NewToolGate([]string{"run_code"})

	called := false
	handler := gate.Middleware(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called = true
		return mcp.NewToolResultText("ran"), nil
	})

	req := mcp.CallToolRequest{}
	req.Params.Name = "run_code"
	res, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if called {
		t.Error("the underlying handler ran for a disabled tool")
	}
	if !res.IsError {
		t.Fatalf("expected an error result, got %+v", res)
	}
	if txt, ok := res.Content[0].(mcp.TextContent); !ok || !strings.Contains(txt.Text, "disabled") {
		t.Errorf("expected the message to say the tool is disabled, got %+v", res.Content)
	}
}

func TestToolGate_MiddlewarePassesEnabledCall(t *testing.T) {
	gate := NewToolGate([]string{"run_code"})
	handler := gate.Middleware(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ran"), nil
	})

	req := mcp.CallToolRequest{}
	req.Params.Name = "run_shell_cmd"
	res, err := handler(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.IsError {
		t.Errorf("an enabled tool was rejected: %+v", res)
	}
}

// A disabled tool must be re-enablable, which is the whole reason the gate
// filters instead of calling DeleteTools.
func TestToolGate_SetDisabledIsReversible(t *testing.T) {
	gate := NewToolGate(nil)

	gate.SetDisabled("run_code", true)
	if !gate.IsDisabled("run_code") {
		t.Fatal("expected run_code to be disabled")
	}
	gate.SetDisabled("run_code", false)
	if gate.IsDisabled("run_code") {
		t.Error("expected run_code to be enabled again")
	}
	if got := gate.Disabled(); len(got) != 0 {
		t.Errorf("expected an empty disabled list, got %v", got)
	}
}

func TestToolGate_DisabledIsSorted(t *testing.T) {
	gate := NewToolGate([]string{"zeta", "alpha", "mike"})
	want := []string{"alpha", "mike", "zeta"}
	for i := 0; i < 10; i++ {
		if got := gate.Disabled(); !reflect.DeepEqual(got, want) {
			t.Fatalf("iteration %d: expected %v, got %v", i, want, got)
		}
	}
}

// Toggles arrive from the admin console while an agent may be listing or
// calling tools.
func TestToolGate_ConcurrentUse(t *testing.T) {
	gate := NewToolGate([]string{"a"})
	all := []mcp.Tool{{Name: "a"}, {Name: "b"}}

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(3)
		go func(i int) { defer wg.Done(); gate.SetDisabled("a", i%2 == 0) }(i)
		go func() { defer wg.Done(); gate.Filter(context.Background(), all) }()
		go func() { defer wg.Done(); _ = gate.Disabled() }()
	}
	wg.Wait()
}

func TestNewServer_WithGate(t *testing.T) {
	if srv := NewServer("token", audit.New(io.Discard), NewToolGate([]string{"run_code"}), nil); srv == nil {
		t.Fatal("expected a server")
	}
}
