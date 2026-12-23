package main

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/settings"
)

var errBwrapVersionUnsupported = errors.New("bwrap version does not support required isolation options")

type executionModeDependencies struct {
	platform          string
	dockerSupport     func(context.Context) (bool, string)
	resolveRestricted func(config.RestrictedExecConfig) (config.RestrictedExecConfig, error)
	newRestricted     func(config.RestrictedExecConfig) (*restricted.Runner, error)
	probeRestricted   func(context.Context, *restricted.Runner) error
}

type executionRuntime struct {
	cfg        *config.Config
	runner     docker.ContainerRunner
	restricted *restricted.Runner
}

func defaultExecutionModeDependencies() executionModeDependencies {
	return executionModeDependencies{
		platform:          runtime.GOOS,
		dockerSupport:     docker.DockerModeSupport,
		resolveRestricted: restricted.ResolveDependencies,
		newRestricted:     restricted.NewRunner,
		probeRestricted:   probeRestrictedExecution,
	}
}

func probeExecutionMode(ctx context.Context, cfg *config.Config, mode string, deps executionModeDependencies) settings.ModeSupport {
	if mode == config.ExecModeLocal {
		return settings.ModeSupport{Supported: true}
	}
	if mode == config.ExecModeDocker {
		supported, reason := deps.dockerSupport(ctx)
		return settings.ModeSupport{Supported: supported, Reason: reason}
	}
	if mode != config.ExecModeLocalRestricted {
		return settings.ModeSupport{Reason: "mode_support_unverified"}
	}
	if deps.platform != "linux" {
		return settings.ModeSupport{Reason: "platform_unavailable"}
	}
	policy, err := deps.resolveRestricted(cfg.RestrictedExecution)
	if err != nil {
		var missing *restricted.MissingDependencyError
		if errors.As(err, &missing) && (missing.Name == "confine" || missing.Name == "bwrap") {
			return settings.ModeSupport{Reason: missing.Name + "_unavailable"}
		}
		return settings.ModeSupport{Reason: "restricted_dependencies_unavailable"}
	}
	runner, err := deps.newRestricted(policy)
	if err != nil {
		return settings.ModeSupport{Reason: "restricted_dependencies_unavailable"}
	}
	if err := deps.probeRestricted(ctx, runner); err != nil {
		if errors.Is(err, errBwrapVersionUnsupported) {
			return settings.ModeSupport{Reason: "bwrap_version_unsupported"}
		}
		return settings.ModeSupport{Reason: "isolation_probe_failed"}
	}
	return settings.ModeSupport{Supported: true}
}

func selectInitialExecutionMode(ctx context.Context, cfg *config.Config, deps executionModeDependencies) error {
	for _, mode := range []string{config.ExecModeDocker, config.ExecModeLocalRestricted, config.ExecModeLocal} {
		support := probeExecutionMode(ctx, cfg, mode, deps)
		if err := ctx.Err(); err != nil {
			return err
		}
		if !support.Supported {
			continue
		}
		cfg.Mode = mode
		if mode != config.ExecModeDocker {
			playwright := cfg.MCPServers["playwright"]
			enabled := false
			playwright.Enabled = &enabled
			cfg.MCPServers["playwright"] = playwright
		}
		return nil
	}
	return fmt.Errorf("no execution mode could be verified")
}

func initializeSettingsExecution(ctx context.Context, owner string, cfg *config.Config) (*executionRuntime, error) {
	result := &executionRuntime{cfg: cfg.Clone()}
	var err error
	switch cfg.Mode {
	case config.ExecModeDocker:
		result.runner, err = initializeOwnedDocker(ctx, owner, cfg)
	case config.ExecModeLocalRestricted:
		var policy config.RestrictedExecConfig
		policy, err = restricted.ResolveDependencies(cfg.RestrictedExecution)
		if err == nil {
			result.restricted, err = restricted.NewRunner(policy)
		}
		if err == nil {
			err = probeRestrictedExecution(ctx, result.restricted)
		}
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func probeRestrictedExecution(ctx context.Context, runner *restricted.Runner) error {
	const timeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := runner.Run(ctx, restricted.Request{Script: "exit 0", Timeout: timeout})
	if result != nil && result.ExitCode != 0 {
		for _, line := range strings.Split(result.Stderr, "\n") {
			if strings.TrimSpace(line) == "bwrap: Unknown option --disable-userns" {
				return fmt.Errorf("%w: %s", errBwrapVersionUnsupported, strings.TrimSpace(result.Stderr))
			}
		}
	}
	if err != nil {
		return err
	}
	if result == nil {
		return fmt.Errorf("confine returned no result")
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("confine exited %d: %s", result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	return nil
}
