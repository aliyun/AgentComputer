package mcpclient

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/config"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// TestMain lets this test binary double as a real stdio MCP server. When the
// MCPCLIENT_HELPER env var is set the process serves an "echo" tool over
// stdin/stdout and never runs the test suite, which lets us exercise the real
// Connect/proxy code paths against a genuine subprocess.
func TestMain(m *testing.M) {
	if os.Getenv("MCPCLIENT_HELPER") == "1" {
		s := server.NewMCPServer("helper", "1.0.0", server.WithToolCapabilities(true))
		echoTool := mcp.NewTool("echo",
			mcp.WithDescription("echoes input text"),
			mcp.WithString("text", mcp.Required(), mcp.Description("text to echo")),
		)
		s.AddTool(echoTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			text, err := req.RequireString("text")
			if err != nil {
				return mcp.NewToolResultError("text required"), nil
			}
			return mcp.NewToolResultText("echo: " + text), nil
		})
		// A tool that never returns, used to exercise both the proxy call
		// timeout and the forced shutdown. It does not wedge the server's read
		// loop — mcp-go answers everything except tools/call inline and hands
		// tools/call to a worker pool — but it does wedge its shutdown: on EOF
		// the server closes the tool-call queue and waits for the workers, and
		// this one never finishes. The process never exits, so
		// transport.Stdio.Close() blocks on cmd.Wait() forever. Nothing short of
		// a kill gets out of it, which is what closeStdioClient is for.
		s.AddTool(mcp.NewTool("hang", mcp.WithDescription("never returns")),
			func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				select {}
			})
		_ = server.ServeStdio(s)
		os.Exit(0)
	}

	// Shortened for the suite: several tests deliberately wedge a helper and
	// then close it, and the production five seconds would be spent waiting for
	// a process already known to be stuck.
	closeTimeout = 500 * time.Millisecond

	// The retry ramp is about not hammering a server that is down; nothing in
	// it needs real seconds to be tested. The health interval stays long so
	// that only the tests which are about pinging do any.
	backoffMin = 20 * time.Millisecond
	backoffMax = 200 * time.Millisecond
	healthTimeout = 2 * time.Second

	os.Exit(m.Run())
}

// awaitState waits for a server to reach want, and returns its status there.
//
// Every test that used to read a connection result off a return value needs
// this now: connecting happens on the supervisor's goroutine, so the state is
// something to wait for rather than something to be handed.
func awaitState(t *testing.T, m *MCPClientManager, name string, want ServerState) ServerStatus {
	t.Helper()
	return awaitStatus(t, m, name, func(s ServerStatus) bool { return s.State == want },
		fmt.Sprintf("state %q", want))
}

// awaitStatus waits for a server's status to satisfy cond. desc describes what
// was being waited for, so a timeout says what was expected rather than only
// what was found.
func awaitStatus(t *testing.T, m *MCPClientManager, name string, cond func(ServerStatus) bool, desc string) ServerStatus {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	var last ServerStatus
	for {
		last = statusOf(t, m, name)
		if cond(last) {
			return last
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q to reach %s; it is %+v", name, desc, last)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// awaitTool waits for a proxy tool to appear on (or disappear from) srv.
func awaitTool(t *testing.T, srv *server.MCPServer, name string, present bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if (srv.GetTool(name) != nil) == present {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for tool %q to be present=%v", name, present)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// withCloseTimeout gives one test a different shutdown budget from the rest of
// the suite. Safe because nothing here runs in parallel, and needed because the
// suite-wide 500ms is deliberately too short to let anything shut down politely.
func withCloseTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	saved := closeTimeout
	closeTimeout = d
	t.Cleanup(func() { closeTimeout = saved })
}

func helperCfg() config.MCPServerCfg {
	return config.MCPServerCfg{
		Transport: "stdio",
		Command:   os.Args[0],
		Env:       map[string]string{"MCPCLIENT_HELPER": "1"},
	}
}

func TestConnect_Success(t *testing.T) {
	m := NewManager()
	defer m.Close()

	if err := m.connect(context.Background(), "helper", helperCfg()); err != nil {
		t.Fatalf("unexpected connect error: %v", err)
	}

	servers := m.GetConnectedServers()
	if len(servers) != 1 || servers[0] != "helper" {
		t.Fatalf("expected [helper], got %v", servers)
	}

	m.mu.RLock()
	wrapper := m.clients["helper"]
	m.mu.RUnlock()
	if wrapper == nil || len(wrapper.Tools) == 0 {
		t.Fatal("expected wrapper with tools")
	}
	found := false
	for _, tool := range wrapper.Tools {
		if tool.Name == "echo" {
			found = true
		}
	}
	if !found {
		t.Error("expected echo tool from helper server")
	}
}

func TestConnect_InitializeError(t *testing.T) {
	m := NewManager()
	defer m.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// /bin/sh -c 'exit 0' starts fine but exits immediately, so the MCP
	// Initialize handshake fails (broken/EOF pipe) rather than at spawn time.
	cfg := config.MCPServerCfg{Transport: "stdio", Command: "/bin/sh", Args: []string{"-c", "exit 0"}}
	if err := m.connect(ctx, "shortlived", cfg); err == nil {
		t.Error("expected initialize error for immediately-exiting process")
	}
	if got := m.GetConnectedServers(); len(got) != 0 {
		t.Errorf("expected no connected servers, got %v", got)
	}
}

// One server that will not start must not stop the others from coming up. This
// used to be a property of ConnectAll's continue-on-error loop; now it falls
// out of the servers being supervised independently.
func TestStart_OneBadServerDoesNotBlockTheRest(t *testing.T) {
	m := NewManager()
	defer m.Close()

	m.Start(context.Background(), map[string]config.MCPServerCfg{
		"helper": helperCfg(),
		"broken": {Transport: "stdio", Command: "this-command-truly-does-not-exist-zzz"},
	})

	awaitState(t, m, "helper", StateConnected)

	// Attempts survives the next transition to Connecting. Wait for the whole
	// failed-attempt snapshot, and verify several retry cycles rather than
	// assuming the supervisor stays disconnected after the first failure.
	attempts := 0
	for range 3 {
		broken := awaitStatus(t, m, "broken", func(s ServerStatus) bool {
			return s.Attempts > attempts && s.State == StateDisconnected &&
				s.LastError != "" && !s.NextRetry.IsZero()
		}, "a disconnected failed attempt with a scheduled retry")
		attempts = broken.Attempts
		if got := statusOf(t, m, "helper"); got.State != StateConnected {
			t.Fatalf("healthy server affected by retry: %+v", got)
		}
	}
}

func TestRegisterToolsToServer(t *testing.T) {
	m := NewManager()
	defer m.Close()
	if err := m.connect(context.Background(), "helper", helperCfg()); err != nil {
		t.Fatalf("connect: %v", err)
	}

	srv := server.NewMCPServer("test", "1.0.0", server.WithToolCapabilities(true))
	m.RegisterToolsToServer(srv)

	tools := srv.ListTools()
	if _, ok := tools["helper_echo"]; !ok {
		t.Errorf("expected proxy tool helper_echo registered, got %v", keys(tools))
	}
}

func TestMakeProxyHandler(t *testing.T) {
	m := NewManager()
	if err := m.connect(context.Background(), "helper", helperCfg()); err != nil {
		t.Fatalf("connect: %v", err)
	}

	// success path: proxy the call to the real subprocess
	h := m.makeProxyHandler("helper", "echo")
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"text": "hi"}
	res, err := h(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}
	if txt, ok := res.Content[0].(mcp.TextContent); !ok || !strings.Contains(txt.Text, "echo: hi") {
		t.Errorf("unexpected proxy result: %+v", res.Content)
	}

	// unknown server -> error result
	unknown := m.makeProxyHandler("nope", "echo")
	if r, _ := unknown(context.Background(), req); !r.IsError {
		t.Error("expected error result for unknown server")
	}

	// CallTool failure -> error result (close the underlying client first)
	m.mu.RLock()
	m.clients["helper"].Client.Close()
	m.mu.RUnlock()
	if r, _ := h(context.Background(), req); !r.IsError {
		t.Error("expected error result after client closed")
	}
}

func keys(m map[string]*server.ServerTool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
