package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"agentcomputer/internal/config"
)

// Without Settings, tools are still listed but mutations are unavailable.
func TestHandleTools_CanToggleFalseWhenUnwired(t *testing.T) {
	h := NewAdminHandler(config.NewStore(config.DefaultConfig()), nil, func() []ToolInfo {
		return []ToolInfo{{Name: "run_code", Source: SourceBuiltinExec}}
	})

	rec := httptest.NewRecorder()
	h.HandleTools(rec, httptest.NewRequest(http.MethodGet, "/admin/api/tools", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var out ToolsDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not a tools payload: %v", err)
	}
	if out.CanToggle {
		t.Error("expected canToggle false without Settings")
	}
	if out.Total != 1 {
		t.Errorf("expected the tool to still be listed, got total=%d", out.Total)
	}
}

func TestHandleTools_CountsAndSchema(t *testing.T) {
	tools := []ToolInfo{
		{Name: "run_code", Source: SourceBuiltinExec},
		{Name: "run_shell_cmd", Source: SourceBuiltinExec, Disabled: true},
	}
	h, _ := newAdminSettings(t, config.DefaultConfig(), nil)
	h.tools = func() []ToolInfo { return tools }

	rec := httptest.NewRecorder()
	h.HandleTools(rec, httptest.NewRequest(http.MethodGet, "/admin/api/tools", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var out ToolsDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not a tools payload: %v", err)
	}
	if !out.CanToggle {
		t.Error("expected canToggle true with Settings")
	}
	if out.Total != 2 || out.Enabled != 1 {
		t.Errorf("expected 1 of 2 tools enabled, got total=%d enabled=%d", out.Total, out.Enabled)
	}
	if len(out.Groups) != 1 || len(out.Groups[0].Tools) != 2 {
		t.Fatalf("expected both tools in one group, got %+v", out.Groups)
	}
	// An absent schema must still serialize as an object for the console.
	for _, tool := range out.Groups[0].Tools {
		if len(tool.Schema) == 0 {
			t.Errorf("tool %q has no schema", tool.Name)
		}
	}
}
