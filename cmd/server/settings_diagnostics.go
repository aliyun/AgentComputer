package main

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"time"

	"agentcomputer/internal/admin"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/execution"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/runtimeview"
	"agentcomputer/internal/settings"
)

func newSettingsDiagnostics(live *settingsRuntime) func(context.Context) admin.ExecutionDiagnostics {
	identity := fmt.Sprintf("uid=%d gid=%d", os.Geteuid(), os.Getegid())
	live.mu.Lock()
	initial := live.cfg.Clone()
	live.mu.Unlock()
	live.probeMode(context.Background(), initial, config.ExecModeLocalRestricted)
	return func(ctx context.Context) admin.ExecutionDiagnostics {
		live.mu.Lock()
		cfg, runner, rr, hasShell := live.cfg, live.runner, live.restricted, live.spec.Shell != nil
		live.mu.Unlock()

		out := admin.ExecutionDiagnostics{HostIdentity: identity, Interpreters: map[string]string{}}
		out.ConfineAvailable, out.BwrapAvailable = restricted.DependencyAvailability(cfg.RestrictedExecution)
		out.ModeSupport = live.modeSupport(ctx, cfg, out.ConfineAvailable, out.BwrapAvailable)
		snapshot := live.registry.Current()
		inventory := snapshot.LanguageInventory()
		status := "pending"
		switch {
		case inventory.LastDetected:
			status = "stale"
		case inventory.Status == "ready", inventory.Status == "unavailable":
			status = "verified"
		case inventory.Status == "failed":
			status = "failed"
		}
		out.LanguageInventory = &admin.LanguageInventory{Status: status, Languages: inventory.Names()}
		if snapshot.Mode == config.ExecModeLocal {
			for _, language := range inventory.Languages {
				out.Interpreters[language.Name] = language.Command
			}
		}
		draining := snapshot.Draining(runtimeview.ScopeExecution)
		out.RestrictedAvailable, out.RestrictedUnavailableReason = restrictedReadiness(runtime.GOOS, out.ConfineAvailable, out.BwrapAvailable, cfg.IsLocalRestrictedMode(), rr != nil && hasShell, draining, out.ModeSupport[config.ExecModeLocalRestricted])

		var observeComputer func(context.Context) (docker.ComputerStatus, error)
		if computer, ok := runner.(*docker.DockerRunner); ok && computer != nil {
			observeComputer = computer.ComputerStatus
		}
		out.ComputerAvailable, out.ComputerUnavailableReason, out.ComputerExists = computerReadiness(ctx, cfg.IsDockerMode(), hasShell, draining, observeComputer, docker.DockerRuntimeInstalled)
		if live.managed != nil {
			out.ExecutionSpecsDiagnostics = executionSpecsReadiness(live.managed)
		}
		return out
	}
}

func (live *settingsRuntime) modeSupport(ctx context.Context, cfg *config.Config, confine, bwrap bool) map[string]settings.ModeSupport {
	live.mu.Lock()
	policy, restrictedSupport := live.restrictedSupportPolicy, live.restrictedSupport
	live.mu.Unlock()
	switch {
	case live.executionModeDependencies().platform != "linux":
		restrictedSupport = settings.ModeSupport{Reason: "platform_unavailable"}
	case !confine:
		restrictedSupport = settings.ModeSupport{Reason: "confine_unavailable"}
	case !bwrap:
		restrictedSupport = settings.ModeSupport{Reason: "bwrap_unavailable"}
	case policy == nil || !reflect.DeepEqual(policy.RestrictedExecution, cfg.RestrictedExecution):
		restrictedSupport = settings.ModeSupport{Reason: "mode_support_unverified"}
	}
	return map[string]settings.ModeSupport{
		config.ExecModeDocker:          live.probeMode(ctx, cfg, config.ExecModeDocker),
		config.ExecModeLocalRestricted: restrictedSupport,
		config.ExecModeLocal:           {Supported: true},
	}
}

func observedBool(value bool) *bool { return &value }

func restrictedReadiness(platform string, confine, bwrap, current, verified, draining bool, support settings.ModeSupport) (*bool, string) {
	switch {
	case platform != "linux":
		return observedBool(false), "platform_unavailable"
	case !confine:
		return observedBool(false), "confine_unavailable"
	case !bwrap:
		return observedBool(false), "bwrap_unavailable"
	case !support.Supported:
		return observedBool(false), support.Reason
	case !current:
		return nil, "restricted_not_verified"
	case draining:
		return observedBool(false), "execution_draining"
	case !verified:
		return observedBool(false), "restricted_runtime_unavailable"
	default:
		return observedBool(true), ""
	}
}

func computerReadiness(ctx context.Context, current, hasShell, draining bool, observe func(context.Context) (docker.ComputerStatus, error), installed func() (bool, error)) (available *bool, reason string, exists *bool) {
	if observe == nil {
		present, err := installed()
		switch {
		case err != nil:
			return observedBool(false), "docker_discovery_failed", nil
		case !present:
			return observedBool(false), "docker_not_installed", nil
		case current:
			return observedBool(false), "computer_runtime_unavailable", nil
		default:
			return nil, "computer_not_verified", nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	status, err := observe(ctx)
	if err == nil {
		exists = observedBool(status.Exists)
	}
	switch {
	case status.Closed || current && !hasShell:
		return observedBool(false), "computer_runtime_unavailable", exists
	case status.Maintenance || current && draining:
		return observedBool(false), "execution_draining", exists
	case err != nil || status.State == "unsafe" || status.Exists && !status.Registered:
		return observedBool(false), "computer_state_unverified", exists
	default:
		// No container is a valid on-demand state, not a dependency failure.
		return observedBool(true), "", exists
	}
}

type executionSpecsObserver interface {
	CurrentOccupancy() execution.Occupancy
	Capabilities() execution.Capabilities
}

func executionSpecsReadiness(dispatcher executionSpecsObserver) *admin.ExecutionSpecsDiagnostics {
	generation := dispatcher.CurrentOccupancy().Generation
	cap := dispatcher.Capabilities().SpecTypes[execution.Backend]
	state := dispatcher.CurrentOccupancy()
	out := &admin.ExecutionSpecsDiagnostics{
		Enabled: state.Enabled, Active: state.Active, Residue: state.Residue,
		Occupied: state.Occupied, Maximum: state.Maximum,
	}
	defaultNetwork := cap.NetworkModes[cap.Defaults.Network.Mode]
	if generation == state.Generation {
		// Capabilities copies its diagnostics through JSON. Expose only the count.
		if missing, ok := cap.Diagnostics["filteredMissingDefaultPaths"].([]any); ok {
			out.FilteredPaths = len(missing)
		}
	}
	switch {
	case state.Unresolved || state.Residue > 0:
		out.UnavailableReason = "cleanup_unresolved"
	case !state.Enabled:
		out.UnavailableReason = "backend_disabled"
	case state.Stopped:
		out.UnavailableReason = "backend_unavailable"
	case generation != state.Generation:
		out.UnavailableReason = "backend_not_verified"
	case !state.Available || !cap.Available:
		out.UnavailableReason = safeExecutionSpecsReason(cap.UnavailableReason)
	case !defaultNetwork.Available:
		out.UnavailableReason = "default_network_unavailable"
	case state.Occupied >= state.Maximum:
		out.UnavailableReason = "execution_capacity_exceeded"
	default:
		out.Available = true
	}
	return out
}

func safeExecutionSpecsReason(reason *string) string {
	if reason != nil {
		switch *reason {
		case "platform_unavailable", "state_unavailable", "invalid_defaults", "managed_protocol_unavailable", "bwrap_unavailable", "isolation_probe_failed":
			return *reason
		}
	}
	return "backend_unavailable"
}
