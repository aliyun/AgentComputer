package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/execution"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/runtimeview"
	"agentcomputer/internal/settings"
)

func TestSettingsDiagnosticsUsesPublishedInventoryAndLiveDispatcher(t *testing.T) {
	bin := t.TempDir()
	var permitted = map[string]string{
		"python3": `[ "$1" = --version ] && printf 'Python 3.12.0\n' && printf '%s\n' '/private/host-output' >&2`,
		"node":    `exit 1`, // Found by PATH, but fails verification.
		"go":      `[ "$1" = version ] && printf 'go version go1.25.0 linux/amd64\n'`,
	}
	for name, body := range permitted {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	configuredPath := filepath.Join(bin, "private-configured-program")
	marker := filepath.Join(bin, "marker")
	if err := os.WriteFile(configuredPath, []byte(fmt.Sprintf("#!/bin/sh\n: > %q\n", marker)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("USER", "not-the-effective-user")
	t.Setenv("DOCKER_HOST", "unsupported://private-docker-host")
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	cfg.Auth.Token = "private-api-token"
	cfg.Storage.DatabasePath = "/private/db"
	cfg.Secrets.KeyPath = "/private/key"
	cfg.RestrictedExecution.BinaryPath = configuredPath
	cfg.RestrictedExecution.BwrapPath = filepath.Join(bin, "missing-bwrap")
	cfg.ExecutionSpecs.LocalRestricted.Enabled = false
	registry := runtimeview.NewRegistry(runtimeview.Spec{Mode: cfg.Mode})
	managed := execution.NewDispatcher(t.Context(), cfg, inflight.New())
	t.Cleanup(managed.Close)
	live := &settingsRuntime{cfg: cfg, registry: registry, managed: managed}
	supply := newSettingsDiagnostics(live)
	out := supply(t.Context())
	wantIdentity := fmt.Sprintf("uid=%d gid=%d", os.Geteuid(), os.Getegid())
	if out.HostIdentity != wantIdentity || !out.ConfineAvailable || out.BwrapAvailable {
		t.Fatalf("incorrect host observations: %+v", out)
	}
	if out.LanguageInventory == nil || out.LanguageInventory.Status != "pending" || len(out.LanguageInventory.Languages) != 0 || len(out.Interpreters) != 0 {
		t.Fatalf("unverified Docker mode reported interpreters: %+v", out)
	}
	if !reflect.DeepEqual(out.ComputerAvailable, observedBool(false)) || out.ComputerUnavailableReason != "docker_discovery_failed" || out.ComputerExists != nil {
		t.Fatalf("missing Docker discovery failure: %+v", out)
	}
	if out.ExecutionSpecsDiagnostics == nil || out.Enabled || out.Available || out.Active != 0 || out.Residue != 0 || out.Occupied != 0 || out.Maximum != cfg.ExecutionSpecs.MaxActiveExecutions || out.UnavailableReason != "backend_disabled" {
		t.Fatalf("incorrect dispatcher observations: %+v", out.ExecutionSpecsDiagnostics)
	}

	local := cfg.Clone()
	local.Mode = config.ExecModeLocal
	var spec runtimeview.Spec
	if err := live.buildExecutors(local, nil, nil, &spec); err != nil {
		t.Fatal(err)
	}
	live.publish(local, spec, nil, nil)
	// Polling must read the published result, not probe the current PATH.
	t.Setenv("PATH", t.TempDir())
	out = supply(t.Context())
	if out.LanguageInventory == nil || out.LanguageInventory.Status != "verified" ||
		!reflect.DeepEqual(out.LanguageInventory.Languages, []string{"golang", "python"}) ||
		!reflect.DeepEqual(out.Interpreters, map[string]string{"python": "python3", "golang": "go"}) {
		t.Fatalf("diagnostics did not use the published language inventory: %+v", out)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("diagnostics ran a configured program: %v", err)
	}
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{bin, "/private/", "not-the-effective-user", "private-api-token", "private-docker-host"} {
		if strings.Contains(string(data), private) {
			t.Fatalf("runtime leaked %q: %s", private, data)
		}
	}
}

func TestSettingsModeSupportIndependentOfActiveModeAndPolling(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	probes, docker := 0, true
	live := &settingsRuntime{cfg: cfg, modeDependencies: &executionModeDependencies{
		platform: "linux",
		dockerSupport: func(context.Context) (bool, string) {
			if !docker {
				return false, "docker_unavailable"
			}
			return true, ""
		},
		resolveRestricted: func(c config.RestrictedExecConfig) (config.RestrictedExecConfig, error) { return c, nil },
		newRestricted:     func(config.RestrictedExecConfig) (*restricted.Runner, error) { return &restricted.Runner{}, nil },
		probeRestricted:   func(context.Context, *restricted.Runner) error { probes++; return nil },
	}}
	live.probeMode(t.Context(), cfg, config.ExecModeLocalRestricted)
	for i := 0; i < 2; i++ {
		out := live.modeSupport(t.Context(), cfg, true, true)
		for _, mode := range []string{config.ExecModeDocker, config.ExecModeLocalRestricted, config.ExecModeLocal} {
			if !out[mode].Supported {
				t.Fatalf("inactive mode %s was disabled: %+v", mode, out)
			}
		}
	}
	if probes != 1 {
		t.Fatal("Settings polling launched a configured isolation program")
	}
	docker = false
	out := live.modeSupport(t.Context(), cfg, true, false)
	if out[config.ExecModeDocker].Reason != "docker_unavailable" || out[config.ExecModeLocalRestricted].Reason != "bwrap_unavailable" || !out[config.ExecModeLocal].Supported {
		t.Fatalf("lost dependencies did not invalidate support: %+v", out)
	}
	changed := cfg.Clone()
	changed.RestrictedExecution.BinaryPath = "/other/confine"
	if got := live.modeSupport(t.Context(), changed, true, true)[config.ExecModeLocalRestricted]; got.Supported || got.Reason != "mode_support_unverified" {
		t.Fatal("unverified policy inherited another policy's support", got)
	}
	if probes != 1 {
		t.Fatal("support observation executed a changed configured program")
	}
}

func TestSettingsRecoveryModeDiagnosticsDoNotRequireExecution(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("DOCKER_HOST", "unsupported://private-recovery-docker-host")
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	live := &settingsRuntime{cfg: cfg, registry: runtimeview.NewRegistry(runtimeview.Spec{Mode: cfg.Mode}), modeDependencies: &executionModeDependencies{
		platform: "darwin", dockerSupport: func(context.Context) (bool, string) { return false, "docker_unavailable" },
	}}
	supply := newSettingsDiagnostics(live)
	for i := 0; i < 2; i++ {
		out := supply(t.Context())
		if !out.ModeSupport[config.ExecModeLocal].Supported || out.ModeSupport[config.ExecModeDocker].Reason != "docker_unavailable" || out.ModeSupport[config.ExecModeLocalRestricted].Reason != "platform_unavailable" {
			t.Fatalf("recovery mode choices depended on unavailable execution: %+v", out.ModeSupport)
		}
		if live.runner != nil || live.restricted != nil || live.managed != nil || live.spec.Shell != nil || cfg.Mode != config.ExecModeDocker {
			t.Fatal("recovery diagnostics created execution resources or changed the existing mode")
		}
	}
	if err := live.ValidateMode(t.Context(), cfg); err == nil {
		t.Fatal("recovery runtime did not reject unsupported docker selection")
	}
	candidate := cfg.Clone()
	candidate.Mode = config.ExecModeLocal
	if err := live.ValidateMode(t.Context(), candidate); err != nil {
		t.Fatal("recovery runtime rejected supported local selection", err)
	}
}

func TestSettingsRestrictedReadiness(t *testing.T) {
	for _, tt := range []struct {
		platform                                 string
		confine, bwrap, current, verified, drain bool
		available                                *bool
		reason                                   string
	}{
		{"darwin", true, true, false, false, false, observedBool(false), "platform_unavailable"},
		{"linux", false, true, false, false, false, observedBool(false), "confine_unavailable"},
		{"linux", true, false, false, false, false, observedBool(false), "bwrap_unavailable"},
		{"linux", true, true, false, false, false, nil, "restricted_not_verified"},
		{"linux", true, true, true, false, false, observedBool(false), "restricted_runtime_unavailable"},
		{"linux", true, true, true, true, true, observedBool(false), "execution_draining"},
		{"linux", true, true, true, true, false, observedBool(true), ""},
	} {
		t.Run(tt.reason, func(t *testing.T) {
			available, reason := restrictedReadiness(tt.platform, tt.confine, tt.bwrap, tt.current, tt.verified, tt.drain, settings.ModeSupport{Supported: true})
			if !reflect.DeepEqual(available, tt.available) || reason != tt.reason {
				t.Fatalf("expected reason %q, got %q", tt.reason, reason)
			}
		})
	}
}

func TestSettingsRestrictedSupportRefreshesWithPublishedRunner(t *testing.T) {
	for _, failCommit := range []bool{false, true} {
		cfg := config.DefaultConfig()
		cfg.Mode = config.ExecModeLocalRestricted
		old := cfg.Clone()
		old.RestrictedExecution.Network = "unshare"
		cfg.RestrictedExecution.Network = "share"
		spec := runtimeview.Spec{Mode: cfg.Mode}
		live := &settingsRuntime{cfg: old, restricted: &restricted.Runner{}, registry: runtimeview.NewRegistry(spec),
			restrictedSupportPolicy: old.Clone(), restrictedSupport: settings.ModeSupport{Reason: "isolation_probe_failed"},
			modeDependencies: &executionModeDependencies{platform: "linux", dockerSupport: func(context.Context) (bool, string) { return true, "" }}}
		next := &restricted.Runner{}
		err := live.publishTogether(cfg, spec, nil, next, func() error {
			if failCommit {
				return errors.New("commit failed")
			}
			return nil
		})
		if failCommit {
			if err == nil || live.restricted == next || live.cfg != old || live.restrictedSupport.Supported {
				t.Fatal("failed publication changed support or runtime")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		support := live.modeSupport(t.Context(), cfg, true, true)[config.ExecModeLocalRestricted]
		if !support.Supported || !reflect.DeepEqual(live.restrictedSupportPolicy.RestrictedExecution, cfg.RestrictedExecution) {
			t.Fatal("verified installed policy retained stale mode support", support)
		}
		available, reason := restrictedReadiness("linux", true, true, true, true, false, support)
		if available == nil || !*available || reason != "" {
			t.Fatal("verified installed policy is not ready", reason)
		}
	}
}

func TestSettingsRestrictedReadinessPreservesModeSupportFailure(t *testing.T) {
	for _, reason := range []string{"bwrap_version_unsupported", "isolation_probe_failed", "mode_support_unverified"} {
		for _, current := range []bool{false, true} {
			available, got := restrictedReadiness("linux", true, true, current, true, false, settings.ModeSupport{Reason: reason})
			if available == nil || *available || got != reason {
				t.Fatalf("mode support failure was hidden: current=%v available=%v reason=%s", current, available, got)
			}
		}
	}
}

func TestSettingsComputerReadiness(t *testing.T) {
	privateErr := errors.New("private /docker/socket/path")
	for _, tt := range []struct {
		name, reason            string
		current, shell, install bool
		status                  *docker.ComputerStatus
		err                     error
		available, exists       *bool
	}{
		{name: "absent", reason: "docker_not_installed", available: observedBool(false)},
		{name: "discovery error", reason: "docker_discovery_failed", err: privateErr, available: observedBool(false)},
		{name: "installed but no live runner", reason: "computer_not_verified", install: true},
		{name: "missing active runner", reason: "computer_runtime_unavailable", current: true, install: true, available: observedBool(false)},
		{name: "local daemon responds with no Computer", current: true, shell: true, status: &docker.ComputerStatus{}, available: observedBool(true), exists: observedBool(false)},
		{name: "retained Computer", status: &docker.ComputerStatus{Exists: true, Registered: true}, available: observedBool(true), exists: observedBool(true)},
		{name: "unresponsive daemon", current: true, shell: true, status: &docker.ComputerStatus{}, err: privateErr, reason: "computer_state_unverified", available: observedBool(false)},
		{name: "unsafe state", current: true, shell: true, status: &docker.ComputerStatus{Exists: true, Registered: true, State: "unsafe"}, reason: "computer_state_unverified", available: observedBool(false), exists: observedBool(true)},
		{name: "maintenance", current: true, shell: true, status: &docker.ComputerStatus{Maintenance: true}, reason: "execution_draining", available: observedBool(false), exists: observedBool(false)},
		{name: "inactive executor", current: true, status: &docker.ComputerStatus{}, reason: "computer_runtime_unavailable", available: observedBool(false), exists: observedBool(false)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var observe func(context.Context) (docker.ComputerStatus, error)
			if tt.status != nil {
				observe = func(ctx context.Context) (docker.ComputerStatus, error) {
					if _, ok := ctx.Deadline(); !ok {
						t.Fatal("Computer observation must have a bounded deadline")
					}
					return *tt.status, tt.err
				}
			}
			installed := func() (bool, error) {
				if tt.status != nil {
					t.Fatal("live observations must not rely on install markers")
				}
				return tt.install, tt.err
			}
			available, reason, exists := computerReadiness(t.Context(), tt.current, tt.shell, false, observe, installed)
			if !reflect.DeepEqual(available, tt.available) || !reflect.DeepEqual(exists, tt.exists) || reason != tt.reason {
				t.Fatalf("expected reason %q, got %q", tt.reason, reason)
			}
		})
	}
}

type diagnosticExecutionObserver struct {
	state execution.Occupancy
	cap   execution.BackendCapability
}

func (d *diagnosticExecutionObserver) CurrentOccupancy() execution.Occupancy { return d.state }
func (d *diagnosticExecutionObserver) Capabilities() execution.Capabilities {
	return execution.Capabilities{SpecTypes: map[string]execution.BackendCapability{execution.Backend: d.cap}}
}

func TestSettingsExecutionSpecsReadiness(t *testing.T) {
	state := execution.Occupancy{Generation: 1, Enabled: true, Available: true, Active: 1, Occupied: 1, Maximum: 3}
	for _, tt := range []struct {
		name, reason string
		change       func(*diagnosticExecutionObserver)
	}{
		{name: "verified", change: func(*diagnosticExecutionObserver) {}},
		{name: "preparing still admits under current policy", change: func(d *diagnosticExecutionObserver) { d.state.Preparing = true }},
		{name: "capacity", reason: "execution_capacity_exceeded", change: func(d *diagnosticExecutionObserver) { d.state.Maximum = 1 }},
		{name: "residue even while disabled", reason: "cleanup_unresolved", change: func(d *diagnosticExecutionObserver) {
			d.state.Enabled, d.state.Available = false, false
			d.state.Residue, d.state.Occupied = 2, 3
		}},
		{name: "default network fails", reason: "default_network_unavailable", change: func(d *diagnosticExecutionObserver) {
			delete(d.cap.NetworkModes, "unshare") // An explicitly selected mode is still supported.
		}},
		{name: "backend check fails", reason: "state_unavailable", change: func(d *diagnosticExecutionObserver) {
			reason := "state_unavailable"
			d.cap.Available, d.cap.UnavailableReason = false, &reason
		}},
		{name: "opaque error is not forwarded", reason: "backend_unavailable", change: func(d *diagnosticExecutionObserver) {
			reason := "/private/internal-error"
			d.state.Available, d.cap.Available, d.cap.UnavailableReason = false, false, &reason
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := &diagnosticExecutionObserver{state: state, cap: execution.BackendCapability{
				Available: true, NetworkModes: map[string]execution.ModeCapability{"unshare": {Available: true}, "share": {Available: true}},
				Diagnostics: map[string]any{"filteredMissingDefaultPaths": []any{"/private/runtime/default/path"}},
			}}
			d.cap.Defaults.Network.Mode = "unshare"
			tt.change(d)
			out := executionSpecsReadiness(d)
			if out.Available != (tt.reason == "") || out.UnavailableReason != tt.reason || out.Enabled != d.state.Enabled || out.Active != d.state.Active || out.Residue != d.state.Residue || out.Occupied != d.state.Occupied || out.Maximum != d.state.Maximum || out.FilteredPaths != 1 {
				t.Fatalf("incorrect readiness and occupancy: %+v", out)
			}
			if data, err := json.Marshal(out); err != nil || strings.Contains(string(data), "/private/") {
				t.Fatalf("private runtime details leaked: %s (%v)", data, err)
			}
		})
	}
}
