package admin

import (
	"encoding/json"
	"sort"
	"strings"
)

// Tool source identifiers. Producers of ToolInfo set these; the admin console
// never infers a source from the tool name, because both server names and tool
// names may contain underscores (e.g. the filesystem tool "search_within_files"
// looks exactly like a proxied tool from a server named "search").
const (
	SourceBuiltinExec = "builtin:exec"
	SourceBuiltinFS   = "builtin:fs"
	// SourceMCPPrefix is followed by the external server name.
	SourceMCPPrefix = "mcp:"
)

// ToolView is a single tool as shown on the Tools page.
type ToolView struct {
	Name        string
	Description string
	Schema      json.RawMessage
	Disabled    bool
}

// ToolGroup is one section of the Tools page.
type ToolGroup struct {
	// Kind is "builtin" or "mcp"; the console uses it to pick a label style.
	Kind string
	// TitleKey is the i18n key for built-in groups; empty for MCP groups,
	// whose title is the server name itself.
	TitleKey string
	// Title is the fallback text used when i18n has no entry for TitleKey.
	Title string
	// Server is the external MCP server name, set only when Kind == "mcp".
	Server string
	// Status is the server's live connection state, set only when Kind ==
	// "mcp" and a status provider is wired up. It rides on the group rather
	// than sitting in a panel of its own so that a server's state and its
	// tools cannot drift apart on screen.
	Status *MCPServerView
	Tools  []ToolView
}

// groupTools splits tools into ordered, displayable sections: built-in
// execution tools, built-in filesystem tools, then one section per external MCP
// server sorted by name.
//
// servers lists every server named in the config, with its live state when one
// is known. Servers that contribute no tools still get an empty group, so a
// server that failed to connect is visibly present rather than silently
// missing — and its group header is where the reason is shown.
func groupTools(tools []ToolInfo, servers []MCPServerInfo) []ToolGroup {
	var exec, fs []ToolInfo
	byServer := make(map[string][]ToolInfo)

	for _, t := range tools {
		switch {
		case strings.HasPrefix(t.Source, SourceMCPPrefix):
			name := strings.TrimPrefix(t.Source, SourceMCPPrefix)
			byServer[name] = append(byServer[name], t)
		case t.Source == SourceBuiltinFS:
			fs = append(fs, t)
		default:
			exec = append(exec, t)
		}
	}

	status := make(map[string]*MCPServerView, len(servers))
	for _, s := range servers {
		// No state means nobody is tracking this server — the names came from
		// the config alone. Better to show the group with no status than to
		// invent one and have the page assert something it does not know.
		if s.State != "" {
			status[s.Name] = newMCPServerView(s)
		}
		if _, ok := byServer[s.Name]; !ok {
			byServer[s.Name] = nil
		}
	}

	serverNames := make([]string, 0, len(byServer))
	for name := range byServer {
		serverNames = append(serverNames, name)
	}
	sort.Strings(serverNames)

	groups := make([]ToolGroup, 0, 2+len(serverNames))
	if len(exec) > 0 {
		groups = append(groups, ToolGroup{
			Kind:     "builtin",
			TitleKey: "tools.group_exec",
			Title:    "Built-in · Execution",
			Tools:    toViews(exec),
		})
	}
	if len(fs) > 0 {
		groups = append(groups, ToolGroup{
			Kind:     "builtin",
			TitleKey: "tools.group_fs",
			Title:    "Built-in · Filesystem",
			Tools:    toViews(fs),
		})
	}
	for _, name := range serverNames {
		groups = append(groups, ToolGroup{
			Kind:   "mcp",
			Title:  name,
			Server: name,
			Status: status[name],
			Tools:  toViews(byServer[name]),
		})
	}

	return groups
}

// settling reports whether any external server is mid-connection, which the
// console uses to decide whether to refetch.
//
// Needed because connecting is a background job: a user who clicks reconnect
// gets an immediate answer of "connecting", and without this they would have to
// refresh by hand to find out how it went. Deliberately not true for a server
// waiting out a backoff — that is a state it will sit in for up to a minute, and
// polling throughout would be noise.
func settling(groups []ToolGroup) bool {
	for _, g := range groups {
		if g.Status != nil && g.Status.State == MCPStateConnecting {
			return true
		}
	}
	return false
}

func toViews(tools []ToolInfo) []ToolView {
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })

	views := make([]ToolView, 0, len(tools))
	for _, t := range tools {
		schemaBytes, err := json.Marshal(t.InputSchema)
		if err != nil {
			schemaBytes = []byte("{}")
		}
		views = append(views, ToolView{
			Name:        t.Name,
			Description: t.Description,
			Schema:      json.RawMessage(schemaBytes),
			Disabled:    t.Disabled,
		})
	}
	return views
}
