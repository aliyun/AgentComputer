package admin

import "testing"

func TestGroupTools_OrderAndBuckets(t *testing.T) {
	tools := []ToolInfo{
		{Name: "playwright_click", Source: SourceMCPPrefix + "playwright"},
		{Name: "read_file", Source: SourceBuiltinFS},
		{Name: "run_shell_cmd", Source: SourceBuiltinExec},
		{Name: "atlas_query", Source: SourceMCPPrefix + "atlas"},
		{Name: "run_code", Source: SourceBuiltinExec},
	}

	groups := groupTools(tools, nil)

	if len(groups) != 4 {
		t.Fatalf("expected 4 groups, got %d", len(groups))
	}

	wantTitles := []string{"Built-in · Execution", "Built-in · Filesystem", "atlas", "playwright"}
	for i, want := range wantTitles {
		if groups[i].Title != want {
			t.Errorf("group %d: expected title %q, got %q", i, want, groups[i].Title)
		}
	}

	// Tools are sorted within a group.
	exec := groups[0].Tools
	if len(exec) != 2 || exec[0].Name != "run_code" || exec[1].Name != "run_shell_cmd" {
		t.Errorf("unexpected execution group contents: %+v", exec)
	}

	if groups[2].Kind != "mcp" || groups[2].Server != "atlas" {
		t.Errorf("expected atlas to be an mcp group, got %+v", groups[2])
	}
}

// A filesystem tool whose name looks like "<server>_<tool>" must not be
// misfiled: attribution comes from Source, never from the name.
func TestGroupTools_DoesNotInferSourceFromName(t *testing.T) {
	groups := groupTools([]ToolInfo{
		{Name: "search_within_files", Source: SourceBuiltinFS},
	}, []MCPServerInfo{{Name: "search"}})

	if len(groups) != 2 {
		t.Fatalf("expected 2 groups, got %d", len(groups))
	}
	if groups[0].TitleKey != "tools.group_fs" || len(groups[0].Tools) != 1 {
		t.Errorf("expected the tool in the filesystem group, got %+v", groups[0])
	}
	if groups[1].Server != "search" || len(groups[1].Tools) != 0 {
		t.Errorf("expected an empty group for server %q, got %+v", "search", groups[1])
	}
}

// A configured server contributing no tools is still shown, so a server that
// failed to connect is visible rather than silently absent.
func TestGroupTools_ConfiguredServerWithoutTools(t *testing.T) {
	groups := groupTools([]ToolInfo{
		{Name: "run_code", Source: SourceBuiltinExec},
	}, []MCPServerInfo{{Name: "offline"}, {Name: "playwright"}})

	if len(groups) != 3 {
		t.Fatalf("expected 3 groups, got %d", len(groups))
	}
	for _, g := range groups[1:] {
		if g.Kind != "mcp" || len(g.Tools) != 0 {
			t.Errorf("expected an empty mcp group, got %+v", g)
		}
	}
}

// A disabled tool stays in its group: the console is where you turn it back on,
// so hiding it would make the state unreachable.
func TestGroupTools_KeepsDisabledTools(t *testing.T) {
	groups := groupTools([]ToolInfo{
		{Name: "run_code", Source: SourceBuiltinExec, Disabled: true},
	}, nil)

	if len(groups) != 1 || len(groups[0].Tools) != 1 {
		t.Fatalf("expected the disabled tool to be kept, got %+v", groups)
	}
	if !groups[0].Tools[0].Disabled {
		t.Error("expected the view to carry the disabled flag")
	}
}

// A tool with no Source falls into the execution bucket rather than vanishing.
func TestGroupTools_UnknownSourceIsNotDropped(t *testing.T) {
	groups := groupTools([]ToolInfo{{Name: "mystery"}}, nil)
	if len(groups) != 1 || len(groups[0].Tools) != 1 {
		t.Fatalf("expected the tool to be kept, got %+v", groups)
	}
}

func TestGroupTools_Empty(t *testing.T) {
	if groups := groupTools(nil, nil); len(groups) != 0 {
		t.Errorf("expected no groups, got %+v", groups)
	}
}

// A server nobody is tracking gets a group with no status, rather than a status
// asserting a state the page does not know.
func TestGroupTools_NoStatusForUntrackedServer(t *testing.T) {
	groups := groupTools(nil, []MCPServerInfo{{Name: "unknown", Command: "docker"}})
	if len(groups) != 1 {
		t.Fatalf("expected 1 group, got %d", len(groups))
	}
	if groups[0].Status != nil {
		t.Errorf("expected no status for an untracked server, got %+v", groups[0].Status)
	}
}

// settling drives the console's refetch loop: it must be true only while a
// server is mid-connection, not while one waits out a backoff.
func TestSettling(t *testing.T) {
	connecting := groupTools(nil, []MCPServerInfo{{Name: "a", State: MCPStateConnecting}})
	if !settling(connecting) {
		t.Error("expected settling while a server is connecting")
	}

	connected := groupTools(nil, []MCPServerInfo{{Name: "a", State: MCPStateConnected}})
	if settling(connected) {
		t.Error("did not expect settling once a server is connected")
	}

	if settling(nil) {
		t.Error("did not expect settling with no groups")
	}
}
