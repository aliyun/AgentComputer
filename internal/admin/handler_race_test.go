package admin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"agentcomputer/internal/config"
)

// Read-only MCP status must use immutable snapshots while the store publishes
// replacements. Run with -race to guard against concurrent map iteration/write.
func TestHandleMCPServers_ServesWhileTheConfigIsBeingChanged(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.MCPServers = map[string]config.MCPServerCfg{
		"playwright": {Command: "docker", Args: []string{"run", "-i"}},
	}
	store := config.NewStore(cfg)

	h := NewAdminHandler(store, nil, nil)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				rec := httptest.NewRecorder()
				h.HandleMCPServers(rec, httptest.NewRequest(http.MethodGet, "/admin/api/mcp", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("expected 200, got %d", rec.Code)
					return
				}
			}
		})
	}
	// Simulate publication of server and tool state without legacy mutations.
	wg.Go(func() {
		for i := range 200 {
			enabled := i%2 == 0
			store.Update(func(c *config.Config) {
				entry := c.MCPServers["playwright"]
				entry.Enabled = &enabled
				c.MCPServers["playwright"] = entry
				c.DisabledTools = []string{fmt.Sprintf("tool_%d", i)}
			})
		}
	})
	wg.Wait()
}
