package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"agentcomputer/internal/api"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/hoststats"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/settings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/mark3labs/mcp-go/mcp"
)

type ToolInfo struct {
	Name        string
	Description string
	InputSchema mcp.ToolInputSchema
	// Source attributes the tool to where it came from. Values are
	// SourceBuiltinExec, SourceBuiltinFS, or SourceMCPPrefix + server name.
	// An empty value is treated as SourceBuiltinExec's sibling "other" bucket.
	Source string
	// Disabled reports whether the tool is hidden from agents. A disabled tool
	// is still listed here: the console is where you turn it back on.
	Disabled bool
}

// ToolsProvider returns the tools currently registered on the MCP server. It is
// called on every request so the console reflects live state rather than a
// snapshot taken at startup — external MCP servers may connect or drop at any
// time.
type ToolsProvider func() []ToolInfo

type AdminHandler struct {
	// Each response uses one immutable snapshot to avoid mixing concurrent publications.
	cfg *config.Store
	// runtime is the immutable startup snapshot and authentication boundary.
	runtime              *config.Config
	runner               docker.ContainerRunner
	computer             func() (*config.Config, docker.ContainerRunner)
	tools                ToolsProvider
	mcpServers           MCPServersProvider
	startTime            time.Time
	secrets              *secrets.Service
	settings             *settings.Service
	settingsDefaults     func(scope string) (map[string]json.RawMessage, error)
	executionDiagnostics func(context.Context) ExecutionDiagnostics
	hostStats            func() hoststats.Snapshot
	busy                 *inflight.Gate
}

func NewAdminHandler(cfg *config.Store, runner docker.ContainerRunner, tools ToolsProvider) *AdminHandler {
	return &AdminHandler{
		cfg:       cfg,
		runtime:   cfg.Current(),
		runner:    runner,
		tools:     tools,
		startTime: time.Now(),
	}
}

// SetRuntimeConfig fixes the startup authentication boundary before requests are served.
func (h *AdminHandler) SetRuntimeConfig(cfg *config.Config) { h.runtime = cfg.Clone() }

func (h *AdminHandler) SetComputerProvider(provider func() (*config.Config, docker.ContainerRunner)) {
	h.computer = provider
}

func (h *AdminHandler) currentComputer() (*config.Config, docker.ContainerRunner) {
	if h.computer != nil {
		return h.computer()
	}
	return h.runtime, h.runner
}

// SetHostStatsProvider wires cached host measurements before requests are served.
func (h *AdminHandler) SetHostStatsProvider(provider func() hoststats.Snapshot) {
	h.hostStats = provider
}

func (h *AdminHandler) SetInFlightGate(busy *inflight.Gate) { h.busy = busy }

// RegisterRoutes is the production admin route assembly, shared by main and
// route-level auth tests. Every data/mutation route belongs to the gated group.
func RegisterRoutes(r chi.Router, sessionMgr *SessionManager, token string, h *AdminHandler, consoleFS fs.FS, recorder *audit.Recorder) {
	// These trust boundaries are restart-only, even when the saved store reloads.
	adminOrigin := h.runtime.Auth.AdminOrigin
	secureCookie := strings.HasPrefix(adminOrigin, "https://")
	r.Route("/admin", func(r chi.Router) {
		r.Use(middleware.Recoverer)
		r.Use(api.SecretsNoStore)
		r.Use(audit.HTTP(recorder, "admin", adminHTTPPolicy))
		r.Use(auditUnmatchedRequest)
		r.Post("/api/login", sessionMgr.handleLogin(token, secureCookie))
		r.Post("/api/logout", func(w http.ResponseWriter, r *http.Request) {
			// Clearing a cookie does not prove that the caller was authenticated.
			HandleLogout(w, r)
			sessionMgr.auditSession(r)
		})
		r.Group(func(r chi.Router) {
			r.Use(sessionMgr.APIMiddleware())
			r.Get("/api/overview", h.HandleOverview)
			r.Get("/api/tools", h.HandleTools)
			r.Post("/api/tools/{name}/toggle", retiredSettingsRoute)
			r.Get("/api/mcp", h.HandleMCPServers)
			r.Post("/api/mcp/{name}/{action}", func(w http.ResponseWriter, r *http.Request) {
				switch MCPServerAction(chi.URLParam(r, "action")) {
				case MCPActionEnable, MCPActionDisable, MCPActionReconnect:
					retiredSettingsRoute(w, r)
				default:
					writeError(w, http.StatusBadRequest, "unknown action")
				}
			})
			r.Get("/api/logs", h.HandleGetLogs)
			r.Get("/api/config", retiredSettingsRoute)
			r.Put("/api/config", retiredSettingsRoute)
			r.Get("/api/containers", h.HandleListContainers)
			r.Delete("/api/containers/{id}", h.HandleStopContainer)
			r.Post("/api/containers/{id}/wake", h.HandleWakeComputer)
			r.Get("/api/containers/{id}/desktop", sessionMgr.desktopLifetime(h.HandleDesktop))
			r.Group(func(r chi.Router) {
				r.Use(secretWriteOrigin(adminOrigin))
				r.Use(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						done := h.busy.Begin()
						defer done()
						next.ServeHTTP(w, r)
					})
				})
				api.MountSecretsRoutes(r, h.secrets, "/api")
			})
		})
		h.mountSettingsRoutes(r, sessionMgr, adminOrigin)
		// The public SPA contains no data; its API requests are gated above.
		console := http.StripPrefix("/admin", NewConsoleHandler(consoleFS))
		r.Handle("/", console)
		r.Handle("/*", console)
	})
	r.Handle("/admin", http.RedirectHandler("/admin/", http.StatusMovedPermanently))
}

// SetMCPServers provides status only; mutations use the Settings protocol.
func (h *AdminHandler) SetMCPServers(provider MCPServersProvider) {
	h.mcpServers = provider
}

// mcpServerInfos returns the live state of every configured external MCP
// server, or — when nothing is wired up — the bare names from the config, so
// the console still accounts for every configured server.
func (h *AdminHandler) mcpServerInfos() []MCPServerInfo {
	if h.mcpServers != nil {
		return h.mcpServers()
	}
	cfg := h.cfg.Current()
	if h.settings != nil {
		cfg = h.effectiveConfig()
	}
	infos := make([]MCPServerInfo, 0, len(cfg.MCPServers))
	for name, srv := range cfg.MCPServers {
		infos = append(infos, MCPServerInfo{Name: name, Command: srv.Command})
	}
	return infos
}

// toolGroups builds the ordered sections for the Tools page from the live tool
// set, along with the total and enabled counts shown in the header.
func (h *AdminHandler) toolGroups() (groups []ToolGroup, total, enabled int) {
	var tools []ToolInfo
	if h.tools != nil {
		tools = h.tools()
	}

	for _, t := range tools {
		if !t.Disabled {
			enabled++
		}
	}

	// Servers listed in config but absent from the live tool set become empty
	// groups: "configured but contributing nothing" is the answer to "why did my
	// tools disappear", so it must be visible.
	groups = groupTools(tools, h.mcpServerInfos())
	return groups, len(tools), enabled
}

func formatDuration(d time.Duration) string {
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60
	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm", days, hours, mins)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, mins)
	}
	return fmt.Sprintf("%dm", mins)
}

// HandleTools returns every registered tool, grouped and counted.
func (h *AdminHandler) HandleTools(w http.ResponseWriter, r *http.Request) {
	groups, total, enabled := h.toolGroups()

	audit.Outcome(r.Context(), audit.Success, "")
	writeJSON(w, http.StatusOK, ToolsDTO{
		Total:     total,
		Enabled:   enabled,
		CanToggle: h.settings != nil,
		Settling:  settling(groups),
		Groups:    toolGroupDTOs(groups),
	})
}

// HandleMCPServers returns the live state of every configured external MCP
// server.
//
// Separate from HandleTools even though the two overlap, because the MCP Servers
// page is about the servers themselves — including ones contributing no tools at
// all, which is precisely the case an operator goes looking for.
func (h *AdminHandler) HandleMCPServers(w http.ResponseWriter, r *http.Request) {
	infos := h.mcpServerInfos()

	servers := make([]MCPStatusDTO, 0, len(infos))
	for _, info := range infos {
		dto := mcpStatusDTO(newMCPServerView(info))
		servers = append(servers, *dto)
	}
	// Sorted here rather than left in provider order, so the list does not
	// reshuffle between polls and move the button under the pointer.
	sortMCPStatus(servers)

	anyConnecting := false
	for _, s := range servers {
		if s.State == MCPStateConnecting {
			anyConnecting = true
			break
		}
	}

	canAct := false
	if h.settings != nil {
		canAct = h.settings.MCPReconnectAvailable()
	}
	audit.Outcome(r.Context(), audit.Success, "")
	writeJSON(w, http.StatusOK, MCPServersDTO{
		CanAct:   canAct,
		Settling: anyConnecting,
		Servers:  servers,
	})
}
