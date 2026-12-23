package mcpclient

import (
	"context"
	"testing"
	"time"

	"agentcomputer/internal/config"
)

func TestNewManager(t *testing.T) {
	m := NewManager()
	if m == nil {
		t.Fatal("expected non-nil manager")
	}
	if got := m.GetConnectedServers(); len(got) != 0 {
		t.Errorf("expected no connected servers, got %v", got)
	}
}

// Retrying cannot repair an empty command; only a new definition can.
func TestStart_SkipsEmptyCommand(t *testing.T) {
	m := NewManager()
	defer m.Close()

	m.Start(context.Background(), map[string]config.MCPServerCfg{"noop": {Transport: "stdio", Command: ""}})

	st := awaitStatus(t, m, "noop",
		func(s ServerStatus) bool { return s.LastError != "" }, "a recorded reason")
	if st.State != StateDisconnected {
		t.Errorf("expected state %q, got %q", StateDisconnected, st.State)
	}
	if !st.NextRetry.IsZero() || st.Attempts != 0 {
		t.Errorf("a server with no command is being retried: %+v", st)
	}
	if got := m.GetConnectedServers(); len(got) != 0 {
		t.Errorf("expected no connected servers, got %v", got)
	}
}

func TestConnect_BadCommand(t *testing.T) {
	m := NewManager()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := m.connect(ctx, "bad", config.MCPServerCfg{
		Transport: "stdio",
		Command:   "this-command-does-not-exist-xyz",
		Args:      []string{"--foo"},
		Env:       map[string]string{"K": "V"},
	})
	if err == nil {
		t.Error("expected error connecting to non-existent command")
	}
	if got := m.GetConnectedServers(); len(got) != 0 {
		t.Errorf("expected no connected servers after failure, got %v", got)
	}
}

func TestClose_Empty(t *testing.T) {
	m := NewManager()
	m.Close() // should not panic on empty
}
