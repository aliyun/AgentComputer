package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"agentcomputer/internal/config"
)

func newHandler(t *testing.T) *AdminHandler {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Auth.Token = "tok"
	tools := ToolsProvider(func() []ToolInfo {
		return []ToolInfo{{Name: "run_shell_cmd", Description: "run a shell", Source: SourceBuiltinExec}}
	})
	return NewAdminHandler(config.NewStore(cfg), nil, tools)
}

func TestFormatDuration(t *testing.T) {
	// minutes only
	if got := formatDuration(5 * time.Minute); got != "5m" {
		t.Errorf("expected 5m, got %s", got)
	}
	// hours + minutes
	if got := formatDuration(2*time.Hour + 30*time.Minute); got != "2h 30m" {
		t.Errorf("expected 2h 30m, got %s", got)
	}
	// days + hours + minutes
	if got := formatDuration(25*time.Hour + 15*time.Minute); got != "1d 1h 15m" {
		t.Errorf("expected 1d 1h 15m, got %s", got)
	}
}

// The provider is nil when no tool source is wired up. The payload must still be
// well-formed rather than absent: the console renders an empty Tools page from
// it, and a missing groups array would be indistinguishable from a failure.
func TestHandleTools_NilProvider(t *testing.T) {
	cfg := config.DefaultConfig()
	h := NewAdminHandler(config.NewStore(cfg), nil, nil)
	rec := httptest.NewRecorder()
	h.HandleTools(rec, httptest.NewRequest(http.MethodGet, "/admin/api/tools", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}

	var out ToolsDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not a tools payload: %v", err)
	}
	if out.Total != 0 || out.Enabled != 0 {
		t.Errorf("expected zero counts, got total=%d enabled=%d", out.Total, out.Enabled)
	}
	if out.CanToggle {
		t.Error("expected canToggle false with no toggler wired up")
	}
	if out.Groups == nil {
		t.Error("expected an empty groups array rather than null")
	}
}
