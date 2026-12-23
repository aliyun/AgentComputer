package mcpclient

import (
	"context"
	"strings"
	"testing"

	"agentcomputer/internal/config"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func boolPtr(b bool) *bool { return &b }

func statusOf(t *testing.T, m *MCPClientManager, name string) ServerStatus {
	t.Helper()
	for _, s := range m.Statuses() {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no status for %q; got %+v", name, m.Statuses())
	return ServerStatus{}
}

// The field was dead until now, and every config written before it existed
// omits it. Unset therefore has to keep meaning enabled.
func TestStart_HonoursEnabled(t *testing.T) {
	m := NewManager()
	defer m.Close()

	on := helperCfg()
	off := helperCfg()
	off.Enabled = boolPtr(false)
	explicit := helperCfg()
	explicit.Enabled = boolPtr(true)

	m.Start(context.Background(), map[string]config.MCPServerCfg{
		"unset": on, "off": off, "on": explicit,
	})

	awaitState(t, m, "off", StateDisabled)
	for _, name := range []string{"unset", "on"} {
		awaitState(t, m, name, StateConnected)
	}
}

// A server that never connected has to appear anyway, with the reason: its
// absence is the thing the user is trying to explain.
func TestStatuses_IncludeServersThatNeverConnected(t *testing.T) {
	m := NewManager()
	defer m.Close()

	m.Start(context.Background(), map[string]config.MCPServerCfg{
		"broken":  {Transport: "stdio", Command: "this-command-truly-does-not-exist-zzz"},
		"nocmd":   {Transport: "stdio"},
		"working": helperCfg(),
	})
	awaitStatus(t, m, "broken", func(s ServerStatus) bool { return s.State == StateDisconnected && s.LastError != "" }, "a disconnected status with a recorded reason")
	awaitStatus(t, m, "nocmd", func(s ServerStatus) bool { return s.LastError != "" }, "a recorded reason")
	awaitState(t, m, "working", StateConnected)

	statuses := m.Statuses()
	if len(statuses) != 3 {
		t.Fatalf("expected all 3 configured servers, got %+v", statuses)
	}
	// Sorted, so the console does not reshuffle between renders.
	if statuses[0].Name != "broken" || statuses[1].Name != "nocmd" || statuses[2].Name != "working" {
		t.Errorf("expected servers sorted by name, got %s, %s, %s",
			statuses[0].Name, statuses[1].Name, statuses[2].Name)
	}

	if got := statusOf(t, m, "nocmd").LastError; !strings.Contains(got, "no command") {
		t.Errorf("expected the missing command to be reported, got %q", got)
	}
}

func TestStatuses_ReportsToolCounts(t *testing.T) {
	m := NewManager()
	defer m.Close()
	if err := m.connect(context.Background(), "helper", helperCfg()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	m.RegisterToolsToServer(server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true)))

	st := statusOf(t, m, "helper")
	if st.ToolCount == 0 || st.Registered != st.ToolCount {
		t.Errorf("expected every advertised tool to be registered, got %d of %d", st.Registered, st.ToolCount)
	}
	if !strings.Contains(st.Version, "helper") {
		t.Errorf("expected the upstream identity, got %q", st.Version)
	}
	if !st.Connected() {
		t.Error("expected the server to report itself connected")
	}
}

// Switching a server off has to take its tools away too; leaving them
// registered would let an agent call into a connection that is gone.
func TestSetEnabled_WithdrawsAndRepublishesTools(t *testing.T) {
	srv := server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true))
	m := NewManager()
	defer m.Close()

	m.RegisterToolsToServer(srv)
	m.Start(context.Background(), map[string]config.MCPServerCfg{"helper": helperCfg()})
	awaitState(t, m, "helper", StateConnected)
	if srv.GetTool("helper_echo") == nil {
		t.Fatal("expected helper_echo to be registered to begin with")
	}

	if err := m.SetEnabled("helper", false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	awaitState(t, m, "helper", StateDisabled)
	awaitTool(t, srv, "helper_echo", false)
	if got := m.GetConnectedServers(); len(got) != 0 {
		t.Errorf("expected no connected servers, got %v", got)
	}

	if err := m.SetEnabled("helper", true); err != nil {
		t.Fatalf("enable: %v", err)
	}
	awaitState(t, m, "helper", StateConnected)
	awaitTool(t, srv, "helper_echo", true)
}

func TestSetEnabled_UnknownServer(t *testing.T) {
	m := NewManager()
	if err := m.SetEnabled("nope", true); err == nil {
		t.Error("expected an error for a server that is not configured")
	}
}

func TestReconnect_RepublishesTools(t *testing.T) {
	srv := server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true))
	m := NewManager()
	defer m.Close()

	m.RegisterToolsToServer(srv)
	m.Start(context.Background(), map[string]config.MCPServerCfg{"helper": helperCfg()})
	first := awaitState(t, m, "helper", StateConnected).ConnectedAt

	if err := m.Reconnect("helper"); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	// Keyed on a newer ConnectedAt rather than on the state alone: the server is
	// already connected, so waiting for "connected" would be satisfied by the
	// connection the reconnect is supposed to replace.
	st := awaitStatus(t, m, "helper", func(s ServerStatus) bool {
		return s.State == StateConnected && s.ConnectedAt.After(first)
	}, "a newer connection")

	// Registered exactly once, not twice: a reconnect that left the old claim
	// in place would make every subsequent one a no-op collision.
	if srv.GetTool("helper_echo") == nil {
		t.Fatal("helper_echo is missing after a reconnect")
	}
	if len(st.Skipped) != 0 {
		t.Errorf("the reconnect collided with its own stale claims: %v", st.Skipped)
	}
	if st.Registered != st.ToolCount {
		t.Errorf("expected %d registered tools, got %d", st.ToolCount, st.Registered)
	}
}

func TestReconnect_RefusesUnknownAndDisabled(t *testing.T) {
	m := NewManager()
	defer m.Close()

	if err := m.Reconnect("nope"); err == nil {
		t.Error("expected an error for a server that is not configured")
	}

	off := helperCfg()
	off.Enabled = boolPtr(false)
	m.Start(context.Background(), map[string]config.MCPServerCfg{"off": off})
	awaitState(t, m, "off", StateDisabled)

	// Reconnecting a switched-off server would contradict the switch without
	// touching it, leaving the console showing "disabled" over live tools.
	if err := m.Reconnect("off"); err == nil {
		t.Error("expected reconnecting a disabled server to be refused")
	}
}

// Withdrawing one server must not take another's tools with it, however much
// their prefixes look alike.
func TestDisconnect_WithdrawsOnlyItsOwnTools(t *testing.T) {
	srv := server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true))
	m := NewManager()

	injectServer(m, "a", mcp.NewTool("one"), mcp.NewTool("two"))
	injectServer(m, "a_b", mcp.NewTool("three"))
	m.RegisterToolsToServer(srv)

	for _, name := range []string{"a_one", "a_two", "a_b_three"} {
		if srv.GetTool(name) == nil {
			t.Fatalf("expected %q to be registered to begin with", name)
		}
	}

	m.mu.Lock()
	m.unregisterLocked("a")
	m.mu.Unlock()

	if srv.GetTool("a_b_three") == nil {
		t.Error("a_b's tool was withdrawn along with a's")
	}
	for _, name := range []string{"a_one", "a_two"} {
		if srv.GetTool(name) != nil {
			t.Errorf("%q survived its server being withdrawn", name)
		}
	}
	if owners := m.ToolOwners(); len(owners) != 1 || owners["a_b_three"] != "a_b" {
		t.Errorf("expected only a_b's tool to still have an owner, got %v", owners)
	}
}

// A tool that lost a name collision is invisible to agents, so the console has
// to be able to say which ones and why.
func TestStatuses_ReportsSkippedTools(t *testing.T) {
	srv := server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("run_code"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, nil
	})

	m := NewManager()
	m.remember("run", config.MCPServerCfg{Transport: "stdio", Command: "x"})
	injectServer(m, "run", mcp.NewTool("code"), mcp.NewTool("other"))
	m.RegisterToolsToServer(srv)

	st := statusOf(t, m, "run")
	if len(st.Skipped) != 1 || st.Skipped[0] != "code" {
		t.Errorf("expected the colliding tool to be reported as skipped, got %v", st.Skipped)
	}
	if st.Registered != 1 {
		t.Errorf("expected 1 of 2 tools registered, got %d", st.Registered)
	}
}

// ToolOwners drives source attribution in the admin console. A tool that was
// skipped is not ours, and claiming it would misfile a built-in as proxied.
func TestToolOwners_ExcludesSkippedTools(t *testing.T) {
	srv := server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("run_code"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, nil
	})

	m := NewManager()
	injectServer(m, "run", mcp.NewTool("code"))
	m.RegisterToolsToServer(srv)

	if owner, claimed := m.ToolOwners()["run_code"]; claimed {
		t.Errorf("the built-in run_code was attributed to %q", owner)
	}
}
