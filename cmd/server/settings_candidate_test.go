package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execution"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/settings"
)

func TestValidateCandidateMirrorsTheApplyTimeCheck(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(root, "keys")
	if err := os.Mkdir(keys, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocalRestricted
	cfg.Storage.DatabasePath = filepath.Join(root, "data", "agentcomputer.db")
	cfg.Secrets.KeyPath = filepath.Join(keys, "secrets.key")
	cfg.ExecutionSpecs.StateDir = filepath.Join(root, "execution-specs", "state")
	cfg.ExecutionSpecs.RuntimeDir = filepath.Join(root, "execution-specs", "runtime")
	managed := execution.NewDispatcher(t.Context(), cfg, inflight.New())
	t.Cleanup(managed.Close)
	r := &settingsRuntime{cfg: cfg, managed: managed}

	// The parent of the secrets key is exactly what the apply would refuse.
	cfg.RestrictedExecution.ReadonlyPaths = []string{"/usr", root}
	err = r.ValidateCandidate(t.Context(), cfg)
	var rejected *execution.MountRejected
	if !errors.As(err, &rejected) || rejected.Rule != "protected_path" || rejected.Path != root {
		t.Fatalf("want a structured protected_path rejection, got %v", err)
	}

	// A policy error without a structured cause is still a client error.
	cfg.RestrictedExecution.ReadonlyPaths = []string{"/usr"}
	cfg.ExecutionSpecs.MaxActiveExecutions = 0
	var e *settings.Error
	if err := r.ValidateCandidate(t.Context(), cfg); !errors.As(err, &e) || e.Status != 422 {
		t.Fatalf("want a 422 for an invalid policy, got %v", err)
	}

	cfg.ExecutionSpecs.MaxActiveExecutions = 8
	if err := r.ValidateCandidate(t.Context(), cfg); err != nil {
		t.Fatalf("a valid target was rejected: %v", err)
	}
}
