package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/config"
)

func mcpHandler(t *testing.T, servers []MCPServerInfo) *AdminHandler {
	t.Helper()
	h := NewAdminHandler(config.NewStore(config.DefaultConfig()), nil, nil)
	if servers != nil {
		h.SetMCPServers(func() []MCPServerInfo { return servers })
	}
	return h
}

func getMCPServers(t *testing.T, h *AdminHandler) MCPServersDTO {
	t.Helper()
	rec := httptest.NewRecorder()
	h.HandleMCPServers(rec, httptest.NewRequest(http.MethodGet, "/admin/api/mcp", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var out MCPServersDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not an MCP servers payload: %v", err)
	}
	return out
}

func getTools(t *testing.T, h *AdminHandler) ToolsDTO {
	t.Helper()
	rec := httptest.NewRecorder()
	h.HandleTools(rec, httptest.NewRequest(http.MethodGet, "/admin/api/tools", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var out ToolsDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not a tools payload: %v", err)
	}
	return out
}

func TestHandleMCPServers_ReportsStateAndDiagnostics(t *testing.T) {
	servers := []MCPServerInfo{
		{
			Name:        "playwright",
			State:       MCPStateConnected,
			Version:     "playwright-mcp 0.4.1",
			ToolCount:   3,
			Registered:  2,
			Skipped:     []string{"browser_pdf_save"},
			ConnectedAt: time.Now().Add(-90 * time.Minute),
		},
		{Name: "atlas", State: MCPStateDisconnected, LastError: "exec: \"atlas-mcp\": not found"},
		{Name: "legacy", State: MCPStateDisabled},
	}
	h := mcpHandler(t, servers)

	out := getMCPServers(t, h)
	if out.CanAct {
		t.Error("state provider must not enable mutations without Settings")
	}
	if out.Settling {
		t.Error("did not expect settling with nothing connecting")
	}
	// Sorted by name so the list does not reshuffle between polls and move a
	// button out from under the pointer.
	if len(out.Servers) != 3 {
		t.Fatalf("expected 3 servers, got %d", len(out.Servers))
	}
	if out.Servers[0].Name != "atlas" || out.Servers[2].Name != "playwright" {
		t.Errorf("expected servers sorted by name, got %+v", out.Servers)
	}

	byName := map[string]MCPStatusDTO{}
	for _, s := range out.Servers {
		byName[s.Name] = s
	}

	pw := byName["playwright"]
	if pw.State != MCPStateConnected || pw.Version != "playwright-mcp 0.4.1" {
		t.Errorf("unexpected playwright status: %+v", pw)
	}
	if pw.Uptime != "1h 30m" {
		t.Errorf("expected a formatted uptime of 1h 30m, got %q", pw.Uptime)
	}
	// The tool that lost a name collision is simply absent from the agent's view,
	// so the console has to be able to say so.
	if len(pw.Skipped) != 1 || pw.Skipped[0] != "browser_pdf_save" {
		t.Errorf("expected the skipped tool to be reported, got %+v", pw.Skipped)
	}
	if !pw.Enabled {
		t.Error("expected a connected server to report enabled")
	}

	atlas := byName["atlas"]
	if atlas.State != MCPStateDisconnected || !strings.Contains(atlas.LastError, "atlas-mcp") {
		t.Errorf("expected the failure and its reason, got %+v", atlas)
	}

	// enabled is what decides between offering enable and offering disable.
	if byName["legacy"].Enabled {
		t.Error("expected a disabled server to report enabled false")
	}
}

// A connecting server sets settling, which is what makes the console poll until
// a reconnect resolves instead of leaving the operator to refresh by hand.
func TestHandleMCPServers_SettlingWhileConnecting(t *testing.T) {
	h := mcpHandler(t, []MCPServerInfo{{Name: "playwright", State: MCPStateConnecting}})
	if !getMCPServers(t, h).Settling {
		t.Error("expected settling while a server is connecting")
	}
}

// Without Settings the state is still reported; only the controls go away.
func TestHandleMCPServers_CanActFalseWhenUnwired(t *testing.T) {
	servers := []MCPServerInfo{{Name: "playwright", State: MCPStateConnected}}
	h := mcpHandler(t, servers)

	out := getMCPServers(t, h)
	if out.CanAct {
		t.Error("expected canAct false without Settings")
	}
	if len(out.Servers) != 1 || out.Servers[0].State != MCPStateConnected {
		t.Errorf("expected the state to still be reported, got %+v", out.Servers)
	}
}

// The Tools payload carries each server's state on its own group, so a badge and
// the tools underneath it cannot drift apart on screen.
func TestHandleTools_CarriesServerStateOnTheGroup(t *testing.T) {
	servers := []MCPServerInfo{{Name: "playwright", State: MCPStateConnected}}
	h := mcpHandler(t, servers)

	out := getTools(t, h)
	if len(out.Groups) != 1 {
		t.Fatalf("expected one group for the configured server, got %+v", out.Groups)
	}
	g := out.Groups[0]
	if g.Kind != "mcp" || g.Server != "playwright" {
		t.Errorf("unexpected group: %+v", g)
	}
	if g.Status == nil || g.Status.State != MCPStateConnected {
		t.Errorf("expected the connected state on the group, got %+v", g.Status)
	}
}

// With no provider at all, the configured servers must still be accounted for,
// or a server that failed to connect would simply be missing. Its status stays
// nil rather than claiming a state nobody is tracking.
func TestHandleTools_FallsBackToConfiguredServerNames(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.MCPServers = map[string]config.MCPServerCfg{"playwright": {Command: "npx"}}
	h := NewAdminHandler(config.NewStore(cfg), nil, nil)

	out := getTools(t, h)
	if len(out.Groups) != 1 || out.Groups[0].Server != "playwright" {
		t.Fatalf("the configured server is missing from the payload: %+v", out.Groups)
	}
	if out.Groups[0].Status != nil {
		t.Errorf("a state was claimed for a server whose state is unknown: %+v", out.Groups[0].Status)
	}
}
