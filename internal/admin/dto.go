package admin

import (
	"encoding/json"
	"log"
	"net/http"
	"sort"

	"agentcomputer/internal/hoststats"
)

// This file is the only place the admin package decides what its HTTP responses
// look like. tools_view.go and mcp_view.go stay presentation-agnostic domain
// views; everything below turns them into the JSON the console consumes.

// ToolDTO is one tool as the console sees it.
type ToolDTO struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
	Disabled    bool            `json:"disabled"`
}

// MCPStatusDTO is the live state of one external MCP server. The formatted
// fields (uptime, retryIn) are computed server-side so the console does not have
// to re-derive durations from timestamps and drift out of step with the
// backoff schedule it is describing.
type MCPStatusDTO struct {
	Name        string   `json:"name"`
	State       string   `json:"state"`
	Transport   string   `json:"transport"`
	Endpoint    string   `json:"endpoint"`
	Applicable  bool     `json:"applicable"`
	Associated  bool     `json:"associated"`
	ContainerID string   `json:"containerId"`
	Command     string   `json:"command"`
	Version     string   `json:"version"`
	ToolCount   int      `json:"toolCount"`
	Registered  int      `json:"registered"`
	Skipped     []string `json:"skipped"`
	LastError   string   `json:"lastError"`
	Uptime      string   `json:"uptime"`
	RetryIn     string   `json:"retryIn"`
	Attempts    int      `json:"attempts"`
	Enabled     bool     `json:"enabled"`
	Retrying    bool     `json:"retrying"`
}

// ToolGroupDTO is one section of the Tools page. Status is nil for built-in
// groups, and also for an external server nobody is tracking — the console
// renders the group without a state badge rather than inventing one.
type ToolGroupDTO struct {
	Kind     string        `json:"kind"`
	TitleKey string        `json:"titleKey"`
	Title    string        `json:"title"`
	Server   string        `json:"server"`
	Status   *MCPStatusDTO `json:"status"`
	Tools    []ToolDTO     `json:"tools"`
}

// ToolsDTO is the Tools page payload.
type ToolsDTO struct {
	Total     int            `json:"total"`
	Enabled   int            `json:"enabled"`
	CanToggle bool           `json:"canToggle"`
	Settling  bool           `json:"settling"`
	Groups    []ToolGroupDTO `json:"groups"`
}

// MCPServersDTO is the MCP Servers page payload.
type MCPServersDTO struct {
	CanAct   bool           `json:"canAct"`
	Settling bool           `json:"settling"`
	Servers  []MCPStatusDTO `json:"servers"`
}

// OverviewDTO is the Overview page payload. It merges what used to be split
// between the status endpoint and the dashboard template.
type OverviewDTO struct {
	Status    string `json:"status"`
	Uptime    string `json:"uptime"`
	Mode      string `json:"mode"`
	Transport string `json:"transport"`
	Version   string `json:"version"`
	Addr      string `json:"addr"`
	Port      int    `json:"port"`
	// Token is served here and nowhere else. Settings omits the runtime token;
	// the console needs it here for the client-config snippet.
	Token  string              `json:"token"`
	Docker any                 `json:"docker,omitempty"`
	Host   *hoststats.Snapshot `json:"host,omitempty"`
}

func toolDTO(v ToolView) ToolDTO {
	schema := v.Schema
	if len(schema) == 0 {
		schema = json.RawMessage("{}")
	}
	return ToolDTO{
		Name:        v.Name,
		Description: v.Description,
		Schema:      schema,
		Disabled:    v.Disabled,
	}
}

func mcpStatusDTO(v *MCPServerView) *MCPStatusDTO {
	if v == nil {
		return nil
	}
	skipped := v.Skipped
	if skipped == nil {
		skipped = []string{}
	}
	return &MCPStatusDTO{
		Name:        v.Name,
		State:       v.State,
		Transport:   v.Transport,
		Endpoint:    v.Endpoint,
		Applicable:  v.Applicable,
		Associated:  v.Associated,
		ContainerID: v.ContainerID,
		Command:     v.Command,
		Version:     v.Version,
		ToolCount:   v.ToolCount,
		Registered:  v.Registered,
		Skipped:     skipped,
		LastError:   v.LastError,
		Uptime:      v.Uptime,
		RetryIn:     v.RetryIn,
		Attempts:    v.Attempts,
		Enabled:     v.Enabled(),
		Retrying:    v.Retrying(),
	}
}

func toolGroupDTOs(groups []ToolGroup) []ToolGroupDTO {
	out := make([]ToolGroupDTO, 0, len(groups))
	for _, g := range groups {
		tools := make([]ToolDTO, 0, len(g.Tools))
		for _, t := range g.Tools {
			tools = append(tools, toolDTO(t))
		}
		out = append(out, ToolGroupDTO{
			Kind:     g.Kind,
			TitleKey: g.TitleKey,
			Title:    g.Title,
			Server:   g.Server,
			Status:   mcpStatusDTO(g.Status),
			Tools:    tools,
		})
	}
	return out
}

func sortMCPStatus(servers []MCPStatusDTO) {
	sort.Slice(servers, func(i, j int) bool { return servers[i].Name < servers[j].Name })
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		// The status line is already on the wire, so there is nothing to report
		// to the client; a truncated body is all it will see.
		log.Printf("[admin] failed to encode response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
