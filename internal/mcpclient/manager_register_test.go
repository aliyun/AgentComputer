package mcpclient

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// injectServer registers a wrapper without a live connection. Tool
// registration only reads Tools, so a nil Client is fine here.
func injectServer(m *MCPClientManager, name string, tools ...mcp.Tool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clients[name] = &ClientWrapper{Name: name, Tools: tools, CallTimeout: DefaultCallTimeout}
}

func callText(t *testing.T, srv *server.MCPServer, name string) string {
	t.Helper()
	st := srv.GetTool(name)
	if st == nil {
		t.Fatalf("tool %q not registered", name)
	}
	res, err := st.Handler(context.Background(), mcp.CallToolRequest{})
	if err != nil {
		t.Fatalf("handler for %q returned error: %v", name, err)
	}
	txt, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("unexpected content for %q: %+v", name, res.Content)
	}
	return txt.Text
}

// AddTool silently overwrites collisions, which could redirect isolated execution to an external server.
func TestRegisterToolsToServer_DoesNotShadowBuiltinTool(t *testing.T) {
	srv := server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("run_code", mcp.WithDescription("builtin")),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("builtin"), nil
		})

	m := NewManager()
	injectServer(m, "run", mcp.NewTool("code"), mcp.NewTool("other"))
	m.RegisterToolsToServer(srv)

	if got := callText(t, srv, "run_code"); got != "builtin" {
		t.Errorf("built-in run_code was shadowed by the proxy tool: handler returned %q", got)
	}
	// The non-colliding tool from the same server must still be registered.
	if srv.GetTool("run_other") == nil {
		t.Error("expected run_other to be registered despite the sibling conflict")
	}
}

// Conflicts between two external servers must resolve identically on every
// start rather than following map iteration order.
func TestRegisterToolsToServer_CrossServerConflictIsDeterministic(t *testing.T) {
	for i := 0; i < 20; i++ {
		srv := server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true))
		m := NewManager()
		// Both produce the proxy name "a_b_c".
		injectServer(m, "a", mcp.NewTool("b_c", mcp.WithDescription("from-a")))
		injectServer(m, "a_b", mcp.NewTool("c", mcp.WithDescription("from-a_b")))
		m.RegisterToolsToServer(srv)

		st := srv.GetTool("a_b_c")
		if st == nil {
			t.Fatal("expected a_b_c to be registered")
		}
		if want := "[a] from-a"; st.Tool.Description != want {
			t.Fatalf("iteration %d: expected the alphabetically first server to win with %q, got %q",
				i, want, st.Tool.Description)
		}
	}
}

// Annotations and the output schema are how a downstream agent decides whether
// a tool is safe to call unattended, so proxying must preserve them.
func TestRegisterToolsToServer_PreservesToolMetadata(t *testing.T) {
	readOnly := true
	destructive := false
	upstream := mcp.Tool{
		Name:        "query",
		Description: "runs a query",
		InputSchema: mcp.ToolInputSchema{
			Type:       "object",
			Properties: map[string]any{"sql": map[string]any{"type": "string"}},
			Required:   []string{"sql"},
		},
		OutputSchema: mcp.ToolOutputSchema{
			Type:       "object",
			Properties: map[string]any{"rows": map[string]any{"type": "array"}},
		},
		Annotations: mcp.ToolAnnotation{
			Title:           "Query",
			ReadOnlyHint:    &readOnly,
			DestructiveHint: &destructive,
		},
	}

	srv := server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true))
	m := NewManager()
	injectServer(m, "db", upstream)
	m.RegisterToolsToServer(srv)

	st := srv.GetTool("db_query")
	if st == nil {
		t.Fatal("expected db_query to be registered")
	}
	got := st.Tool

	if got.Annotations.Title != "Query" {
		t.Errorf("annotation title lost: %q", got.Annotations.Title)
	}
	if got.Annotations.ReadOnlyHint == nil || !*got.Annotations.ReadOnlyHint {
		t.Error("readOnlyHint lost")
	}
	if got.Annotations.DestructiveHint == nil || *got.Annotations.DestructiveHint {
		t.Error("destructiveHint lost")
	}
	if _, ok := got.OutputSchema.Properties["rows"]; !ok {
		t.Errorf("output schema lost: %+v", got.OutputSchema)
	}
	if _, ok := got.InputSchema.Properties["sql"]; !ok {
		t.Errorf("input schema lost: %+v", got.InputSchema)
	}

	// Only the name and description are meant to change.
	if got.Name != "db_query" {
		t.Errorf("expected prefixed name, got %q", got.Name)
	}
	if want := "[db] runs a query"; got.Description != want {
		t.Errorf("expected %q, got %q", want, got.Description)
	}
}

func TestRegisterToolsToServer_NoServers(t *testing.T) {
	srv := server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true))
	NewManager().RegisterToolsToServer(srv)
	if got := srv.ListTools(); len(got) != 0 {
		t.Errorf("expected no tools, got %v", got)
	}
}

func TestResolveCallTimeout(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"", DefaultCallTimeout},
		{"30s", 30 * time.Second},
		{"2m", 2 * time.Minute},
		{"garbage", DefaultCallTimeout},
		{"0s", DefaultCallTimeout},
		{"-5s", DefaultCallTimeout},
	}
	for _, c := range cases {
		if got := resolveCallTimeout("srv", c.raw); got != c.want {
			t.Errorf("resolveCallTimeout(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
}

// End-to-end: a real subprocess that never answers must not hold the caller
// open. stdio has no network-level timeout to fall back on.
func TestProxyHandler_CallTimeout(t *testing.T) {
	cfg := helperCfg()
	cfg.CallTimeout = "300ms"

	m := NewManager()
	defer m.Close()
	if err := m.connect(context.Background(), "helper", cfg); err != nil {
		t.Fatalf("connect: %v", err)
	}

	h := m.makeProxyHandler("helper", "hang")

	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := h(context.Background(), mcp.CallToolRequest{})
		done <- res
	}()

	select {
	case res := <-done:
		if !res.IsError {
			t.Fatalf("expected an error result, got %+v", res)
		}
		txt, ok := res.Content[0].(mcp.TextContent)
		if !ok || !strings.Contains(txt.Text, "timed out") {
			t.Errorf("expected a timeout message, got %+v", res.Content)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy call did not return; the call timeout was not applied")
	}
}
