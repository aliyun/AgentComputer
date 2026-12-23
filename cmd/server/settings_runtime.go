package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/execution"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/mcpserver"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/runtimeview"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/settings"
)

const settingsDrainTimeout = 30 * time.Second

type settingsRuntime struct {
	mu                      sync.Mutex
	cfg                     *config.Config
	spec                    runtimeview.Spec
	runner                  docker.ContainerRunner
	restricted              *restricted.Runner
	owner                   string
	registry                *runtimeview.Registry
	mcp                     *mcpclient.MCPClientManager
	managed                 *execution.Dispatcher
	busy                    *inflight.Gate
	secrets                 *secrets.Service
	computerBlocked         *atomic.Bool
	modeDependencies        *executionModeDependencies
	restrictedSupportPolicy *config.Config
	restrictedSupport       settings.ModeSupport
}

func reconcileSettingsComputer(ctx context.Context, service *settings.Service, baseline *config.Config) (*config.Config, bool, error) {
	boundary, err := service.ComputerRecovery(ctx)
	if err != nil || boundary == nil {
		return baseline, false, err
	}
	var policy *config.Config
	switch boundary.Outcome {
	case settings.ComputerRetained:
		policy = baseline
	case settings.ComputerAbsent, settings.ComputerReplacement:
		if boundary.TargetBlocked {
			return baseline, true, nil
		}
		policy, err = service.ApplyStartupTarget(ctx, baseline)
		if err != nil {
			return baseline, true, err
		}
	default:
		return baseline, true, nil
	}
	pool, err := ownedDockerPoolConfig(boundary.Owner, policy)
	if err != nil {
		return baseline, true, nil
	}
	observed, err := docker.InspectComputerRecovery(ctx, pool, boundary.OldID, boundary.ReplacementID)
	if err != nil || service.ResolveStartupComputer(settings.ComputerObservation(observed)) == settings.ComputerRecoveryUnavailable {
		return baseline, true, nil
	}
	c, err := service.StartupConfig(ctx)
	return c, false, err
}

func (r *settingsRuntime) executionModeDependencies() executionModeDependencies {
	if r.modeDependencies != nil {
		return *r.modeDependencies
	}
	return defaultExecutionModeDependencies()
}

func (r *settingsRuntime) probeMode(ctx context.Context, cfg *config.Config, mode string) settings.ModeSupport {
	support := probeExecutionMode(ctx, cfg, mode, r.executionModeDependencies())
	if mode == config.ExecModeLocalRestricted {
		r.mu.Lock()
		r.restrictedSupportPolicy, r.restrictedSupport = cfg.Clone(), support
		r.mu.Unlock()
	}
	return support
}

func (r *settingsRuntime) ValidateMode(ctx context.Context, cfg *config.Config) error {
	support := r.probeMode(ctx, cfg, cfg.Mode)
	if !support.Supported {
		return &settings.Error{Status: 422, Type: "mode_unavailable", Field: "mode", Reason: support.Reason,
			Message: "The selected execution mode is not supported by this system."}
	}
	return ctx.Err()
}

func (r *settingsRuntime) MaintenanceBusy() bool { return r.busy.Maintenance().Busy() }

func (r *settingsRuntime) DrainReferences(group settings.Group) (int, bool) {
	if name, ok := strings.CutPrefix(group.Key, "mcp:"); ok {
		return r.mcp.Count(name), true
	}
	if group.Key != "environment" {
		return 0, false
	}
	n := r.registry.Count(runtimeview.ScopeExecution)
	if len(group.AffectedMCP) != 0 {
		n += r.mcp.Count(group.AffectedMCP...)
	}
	if slices.Contains(group.Units, "computer_creation") {
		r.mu.Lock()
		computer, _ := r.runner.(*docker.DockerRunner)
		r.mu.Unlock()
		if computer != nil {
			n += computer.MaintenanceReferences()
		}
	}
	return n, true
}

func (r *settingsRuntime) Inspect() settings.RuntimeState {
	r.mu.Lock()
	runner := r.runner
	r.mu.Unlock()
	state := settings.RuntimeState{
		Generation: r.registry.Current().Generation,
		Active: map[string]int{
			"mode":            r.registry.Count(runtimeview.ScopeExecution),
			"filesystem":      r.registry.Count(runtimeview.ScopeFilesystem),
			"execution_specs": r.managed.CurrentOccupancy().Active,
		},
		MaintenanceBusy:   r.busy.Maintenance().Busy(),
		MCPPendingCleanup: r.mcp.PendingRetirements(),
	}
	observed, err := r.computerInventory(context.Background(), runner)
	state.Active["computer_creation"] = observed.Active
	if err != nil {
		// A nonempty, non-ID sentinel binds confirmation to uncertainty and
		// cannot match either a verified absence or any approved resource.
		state.ComputerID = "unverified"
	} else {
		state.ComputerExists, state.ComputerID = observed.Exists, observed.ID
	}
	for _, server := range r.mcp.Statuses() {
		if n := r.mcp.Count(server.Name); n != 0 {
			state.Active["mcp:"+server.Name] = n
		}
	}
	return state
}

func (r *settingsRuntime) computerInventory(ctx context.Context, runner docker.ContainerRunner) (docker.ComputerStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if runner == nil {
		return docker.InspectComputerInventory(ctx, r.owner, ownedDockerComputerName(r.owner))
	}
	computer, ok := runner.(*docker.DockerRunner)
	if !ok || computer == nil {
		return docker.ComputerStatus{}, docker.ErrComputerChanged
	}
	status, err := computer.ComputerStatus(ctx)
	if err == nil && status.Exists && !status.Registered {
		err = docker.ErrComputerChanged
	}
	return status, err
}

func (r *settingsRuntime) mcpReconnectHooks(ctx context.Context) settings.MCPReconnectHooks {
	return settings.MCPReconnectHooks{
		Context: ctx, Gate: r.busy, DrainBudget: settingsDrainTimeout,
		Inspect: func(name string) (uint64, int, bool) {
			st, ok := r.mcp.RuntimeStatus(name)
			return st.Generation, st.Active, ok && st.AdmissionOpen && !st.ReclaimPending
		},
		Reconnect: func(ctx context.Context, name string, generation uint64, maxActive int, beforeRetire func(mcpclient.RetirementEvidence) error) (func(), error) {
			result, err := r.mcp.ReconnectInstalledStaged(ctx, name, generation, maxActive, mcpclient.ReplacementHooks{
				BeforeRetire: beforeRetire, HoldActivation: true,
			})
			switch {
			case errors.Is(err, mcpclient.ErrReconnectChanged):
				return nil, settings.ErrMCPReconnectStale
			case result.CloseError != "":
				return nil, settings.ErrRuntimeUnavailable
			case errors.Is(err, mcpclient.ErrDrainTimeout):
				return nil, settings.ErrDrainTimeout
			default:
				return result.Activate, err
			}
		},
	}
}

func (r *settingsRuntime) Apply(ctx context.Context, group settings.Group, cfg *config.Config, progress settings.Progress) error {
	settle, err := r.ApplyStaged(ctx, group, cfg, progress)
	if settle != nil {
		settle(err == nil)
	}
	return err
}

func (r *settingsRuntime) ApplyStaged(ctx context.Context, group settings.Group, cfg *config.Config, progress settings.Progress) (func(bool), error) {
	lease := r.busy.Maintenance().TryAcquire()
	if lease == nil {
		return nil, errors.New("another maintenance operation is in progress")
	}
	r.mu.Lock()
	current := r.cfg
	r.mu.Unlock()
	if err := settings.MCPModeError(settings.ModeMCPBlockers(current, cfg, r.mcp.PendingRetirements())); err != nil {
		lease.Release()
		return nil, err
	}
	if current.Mode != cfg.Mode {
		if err := r.ValidateMode(ctx, cfg); err != nil {
			lease.Release()
			return nil, err
		}
	}
	view := r.registry.Current()
	var scopes []runtimeview.Scope
	switch group.Key {
	case "environment", "restricted_policy", "computer_idle":
		scopes = []runtimeview.Scope{view.ShellScope, view.CodeScope}
	case "filesystem":
		scopes = []runtimeview.Scope{view.FilesystemScope}
	case "tools":
		scopes = []runtimeview.Scope{view.ShellScope, view.CodeScope, view.FilesystemScope}
	}
	drain := r.registry.Quiesce(scopes...)
	r.mu.Lock()
	old := r.cfg
	r.mu.Unlock()
	var tools []string
	if group.Key == "tools" {
		for _, name := range append(slices.Clone(old.DisabledTools), cfg.DisabledTools...) {
			if slices.Contains(old.DisabledTools, name) != slices.Contains(cfg.DisabledTools, name) {
				tools = append(tools, name)
			}
		}
	}
	toolHold := r.registry.QuiesceTools(tools...)
	stage := &settingsRuntimeStage{}
	err := r.apply(ctx, group, cfg, progress, stage)
	// Only unchanged preparation failures reopen admission after failed settlement.
	changed := r.registry.Current().Generation != view.Generation || errors.Is(err, settings.ErrRuntimeUnavailable)
	var once sync.Once
	return func(committed bool) {
		once.Do(func() {
			defer lease.Release()
			committed = committed && err == nil
			for _, settle := range stage.settlements {
				committed = settle(committed) && committed
			}
			if committed {
				for _, reopen := range stage.reopen {
					reopen()
				}
				for _, activate := range stage.activations {
					activate()
				}
			}
			if committed || err != nil && !changed {
				toolHold.Release()
				drain.Release()
			}
		})
	}, err
}

// Peer activation waits for the durable runtime result.
type settingsRuntimeStage struct {
	reopen      []func()
	activations []func()
	settlements []func(bool) bool
}

func (s *settingsRuntimeStage) activate(fn func()) {
	if fn != nil {
		s.activations = append(s.activations, fn)
	}
}

func (r *settingsRuntime) apply(ctx context.Context, group settings.Group, cfg *config.Config, progress settings.Progress, stage *settingsRuntimeStage) error {
	r.mu.Lock()
	old, spec, runner, restrictedRunner := r.cfg, r.spec, r.runner, r.restricted
	r.mu.Unlock()
	if group.Key == "environment" {
		return r.applyEnvironment(ctx, group, old, cfg, spec, runner, restrictedRunner, progress, stage)
	}
	if name, ok := strings.CutPrefix(group.Key, "mcp:"); ok {
		bindings, err := r.computerBindings(cfg, runner)
		if err != nil {
			return err
		}
		entry := serverDefinition(cfg, name)
		closeAdmission := slices.Contains(group.MCPAdmissionClosures(old, cfg), name)
		if err := r.applyMCP(ctx, name, entry, bindings[name], closeAdmission, progress, stage.activate); err != nil {
			return err
		}
		r.publish(cfg, spec, runner, restrictedRunner)
		return nil
	}
	switch group.Key {
	case "filesystem":
		ops, err := mcpserver.NewFilesystemOps(cfg)
		if err != nil {
			return err
		}
		spec.Filesystem = ops
	case "tools":
		spec.DisabledTools = cfg.DisabledTools
	case "restricted_policy":
		if cfg.IsLocalRestrictedMode() && spec.Code != nil {
			next, err := initializeSettingsExecution(ctx, r.owner, cfg)
			if err != nil {
				return err
			}
			restrictedRunner = next.restricted
			if err := r.buildExecutors(cfg, runner, restrictedRunner, &spec); err != nil {
				return err
			}
		}
		return r.stageManagedPolicy(ctx, old, cfg, func(commit func() error) error {
			return r.publishTogether(cfg, spec, runner, restrictedRunner, commit)
		}, stage)
	case "execution_specs":
		return r.stageManagedPolicy(ctx, old, cfg, func(commit func() error) error {
			return r.publishTogether(cfg, spec, runner, restrictedRunner, commit)
		}, stage)
	case "computer_idle":
		if computer, ok := runner.(*docker.DockerRunner); ok {
			idle, err := time.ParseDuration(cfg.DockerExecution.IdleTimeout)
			if err != nil {
				return err
			}
			if err := computer.UpdateComputerRuntime(idle, cfg.DockerExecution.AutoPull); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported runtime settings group %q", group.Key)
	}
	r.publish(cfg, spec, runner, restrictedRunner)
	return nil
}

// A disabled dispatcher preserves accepted work while its prepared publication awaits settlement.
var _ settings.CandidateValidator = (*settingsRuntime)(nil)

// ValidateCandidate runs the dispatcher's read-only preview, so a target the
// apply would refuse is rejected when it is saved instead of failing later. A
// structured mount rejection passes through with its chain for the settings
// layer to explain; any other invalid policy becomes a client error, not an
// outage.
func (r *settingsRuntime) ValidateCandidate(ctx context.Context, cfg *config.Config) error {
	_, err := r.managed.Preview(ctx, cfg)
	if err == nil {
		return nil
	}
	var rejected *execution.MountRejected
	if errors.As(err, &rejected) {
		return err
	}
	if errors.Is(err, execution.ErrInvalidPolicy) {
		return &settings.Error{Status: 422, Type: "invalid_policy", Message: err.Error()}
	}
	return err
}

func (r *settingsRuntime) stageManagedPolicy(ctx context.Context, old, cfg *config.Config, publish func(func() error) error, stage *settingsRuntimeStage) error {
	if _, err := r.managed.Preview(ctx, cfg); err != nil {
		return err
	}
	wasAvailable := r.managed.CurrentOccupancy().Available
	disabled := old.Clone()
	disabled.ExecutionSpecs.LocalRestricted.Enabled = false
	if old.ExecutionSpecs.LocalRestricted.Enabled {
		if err := r.managed.UpdatePolicy(ctx, disabled); err != nil {
			return err
		}
	}
	ready, decision := make(chan struct{}), make(chan bool)
	done := make(chan error, 1)
	go func() {
		done <- r.managed.UpdatePolicyTogether(context.WithoutCancel(ctx), cfg, func(commit func() error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			close(ready)
			if !<-decision {
				return settings.ErrRuntimeUnavailable
			}
			return publish(commit)
		})
	}()
	select {
	case <-ready:
		stage.settlements = append(stage.settlements, func(committed bool) bool {
			decision <- committed
			return <-done == nil
		})
		return nil
	case err := <-done:
		if old.ExecutionSpecs.LocalRestricted.Enabled {
			restoreErr := r.managed.UpdatePolicy(context.WithoutCancel(ctx), old)
			if restoreErr != nil || wasAvailable && !r.managed.CurrentOccupancy().Available {
				return r.unavailable(errors.Join(err, restoreErr, settings.ErrRuntimeUnavailable))
			}
		}
		return err
	}
}

func (r *settingsRuntime) publish(cfg *config.Config, spec runtimeview.Spec, runner docker.ContainerRunner, rr *restricted.Runner) {
	_ = r.publishTogether(cfg, spec, runner, rr, nil)
}

func (r *settingsRuntime) publishTogether(cfg *config.Config, spec runtimeview.Spec, runner docker.ContainerRunner, rr *restricted.Runner, commit func() error) error {
	_, err := r.registry.PublishTogether(spec, func() error {
		if commit != nil {
			if err := commit(); err != nil {
				return err
			}
		}
		r.mu.Lock()
		if cfg.IsLocalRestrictedMode() && rr != nil && rr != r.restricted {
			r.restrictedSupportPolicy = cfg.Clone()
			r.restrictedSupport = settings.ModeSupport{Supported: true}
		}
		r.cfg, r.spec, r.runner, r.restricted = cfg, spec, runner, rr
		r.mu.Unlock()
		return nil
	})
	return err
}

func (r *settingsRuntime) buildExecutors(cfg *config.Config, runner docker.ContainerRunner, rr *restricted.Runner, spec *runtimeview.Spec) error {
	shell, err := executor.NewShellExecutor(cfg, runner, rr)
	if err != nil {
		return err
	}
	code, err := executor.NewCodeExecutor(cfg, runner, rr)
	if err != nil {
		return err
	}
	shell.SetSecretsResolver(r.secrets)
	code.SetSecretsResolver(r.secrets)
	spec.Mode, spec.Shell, spec.Code = cfg.Mode, shell, code
	return nil
}

func serverDefinition(cfg *config.Config, name string) *config.MCPServerCfg {
	if entry, found := cfg.MCPServers[name]; found {
		return &entry
	}
	return nil
}

func (r *settingsRuntime) computerBindings(cfg *config.Config, runner docker.ContainerRunner) (map[string]mcpclient.ComputerLifecycle, error) {
	names, err := config.ComputerMCPNames(cfg)
	if err != nil || len(names) == 0 {
		return nil, err
	}
	computer, ok := runner.(computerRunner)
	lifecycle := computerLifecycle{runner: computer, blocked: r.computerBlocked}
	if ok {
		attachComputerMCPHooks(lifecycle, r.mcp)
	} else if r.computerBlocked == nil || !r.computerBlocked.Load() {
		return nil, errors.New("Computer lifecycle is unavailable")
	}
	bindings := make(map[string]mcpclient.ComputerLifecycle, len(names))
	for _, name := range names {
		bindings[name] = lifecycle
	}
	return bindings, nil
}

func (r *settingsRuntime) applyMCP(ctx context.Context, name string, target *config.MCPServerCfg, binding mcpclient.ComputerLifecycle, deny bool, progress settings.Progress, stage func(func())) error {
	var receipt func() error
	hooks := mcpclient.ReplacementHooks{
		BeforeDrain: func() error { return progress("draining", false) },
		BeforeRetire: func(evidence mcpclient.RetirementEvidence) error {
			return progress.MCPReplacementIntent(name, evidence)
		},
		HoldActivation: true,
	}
	if deny {
		intent := progress.MCPLocalRetirementIntent
		if r.mcp.HasOnlyHTTPTransport(name) {
			intent = progress.MCPAdmissionIntent
		}
		if err := intent(name); err != nil {
			return err
		}
		ctx = context.WithoutCancel(ctx)
		receipt = func() error {
			if err := progress.MCPAdmissionClosed(name); err != nil {
				return err
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			next := r.cfg.Clone()
			if target == nil {
				delete(next.MCPServers, name)
			} else if entry, exists := next.MCPServers[name]; exists {
				disabled := false
				entry.Enabled = &disabled
				next.MCPServers[name] = entry
			}
			r.cfg = next
			return nil
		}
	}
	result, err := r.mcp.ApplyServerStaged(ctx, name, target, binding, receipt, hooks)
	if errors.Is(err, mcpclient.ErrDrainTimeout) {
		return settings.ErrDrainTimeout
	}
	if err != nil {
		return err
	}
	stage(result.Activate)
	if !deny {
		return nil
	}
	if !result.AdmissionApplied || result.AdmissionOpen || !result.Reclaimed {
		return errors.New("MCP admission denial and cleanup were not verified")
	}
	return progress.MCPCleanupComplete(name)
}

func (r *settingsRuntime) PrepareComputerImage(ctx context.Context, cfg *config.Config, report func(docker.ImagePreparationUpdate)) (string, error) {
	pool, err := ownedDockerPoolConfig(r.owner, cfg)
	if err != nil {
		return "", err
	}
	return docker.PrepareOfficialComputerImage(ctx, pool, report)
}

func (r *settingsRuntime) applyEnvironment(ctx context.Context, group settings.Group, old, cfg *config.Config, spec runtimeview.Spec, runner docker.ContainerRunner, rr *restricted.Runner, progress settings.Progress, stage *settingsRuntimeStage) error {
	modeChanged := old.Mode != cfg.Mode
	creationChanged := false
	servers := map[string]bool{}
	for _, unit := range group.Units {
		if unit == "computer_creation" {
			creationChanged = true
		}
		if name, _, ok := settings.ParseMCPUnit(unit); ok {
			servers[name] = true
		}
	}
	computer, _ := runner.(*docker.DockerRunner)
	var opened *docker.DockerRunner
	published := false
	defer func() {
		if opened != nil && (!published || runner != opened) {
			_ = opened.Shutdown(context.Background())
		}
	}()
	enteringDocker := modeChanged && cfg.IsDockerMode()
	preparedImage := settings.PreparedComputerImage(ctx)
	if creationChanged && (!cfg.IsDockerMode() || preparedImage == "") {
		return errors.New("Computer creation changes require Docker mode and an approved official image")
	}
	if runner == nil && (creationChanged || enteringDocker) {
		observed, err := r.computerInventory(ctx, nil)
		if err != nil {
			return err
		}
		if creationChanged && observed.ID != group.ComputerID {
			return docker.ErrComputerChanged
		}
		if observed.Exists || enteringDocker {
			policy := cfg
			if creationChanged && observed.Exists {
				policy = old // Verify the policy that was installed, not the replacement.
			}
			pool, err := ownedDockerPoolConfig(r.owner, policy)
			if err != nil {
				return err
			}
			if creationChanged && observed.Exists {
				pool.IdleTimeout = 0 // Don't freeze a retained Computer during preparation.
			}
			openCtx, cancel := context.WithTimeout(ctx, time.Second)
			opened, err = docker.NewDockerRunnerForSettings(openCtx, pool, observed.ID)
			cancel()
			if err != nil {
				return err
			}
			computer = opened
			if enteringDocker {
				runner = opened
			}
		}
	}
	var target *docker.PreparedComputer
	if creationChanged && computer != nil {
		pool, err := ownedDockerPoolConfig(r.owner, cfg)
		if err != nil {
			return err
		}
		if preparedImage != "" {
			target, err = computer.PrepareComputerWithImage(ctx, group.ComputerID, pool, preparedImage)
		} else {
			target, err = computer.PrepareComputer(ctx, group.ComputerID, pool)
		}
		if err != nil {
			return err
		}
	}
	if modeChanged && cfg.IsLocalRestrictedMode() {
		prepared, err := initializeSettingsExecution(ctx, r.owner, cfg)
		if err != nil {
			return err
		}
		rr = prepared.restricted
	}
	if spec.Code == nil || modeChanged || creationChanged && cfg.IsDockerMode() {
		if err := r.buildExecutors(cfg, runner, rr, &spec); err != nil {
			return err
		}
	}
	bindings, err := r.computerBindings(cfg, runner)
	if err != nil {
		return err
	}
	oldBindings, err := config.ComputerMCPNames(old)
	if err != nil {
		return err
	}
	for _, name := range oldBindings {
		if bindings[name] == nil {
			servers[name] = true
		}
	}
	for name := range bindings {
		if !slices.Contains(oldBindings, name) {
			servers[name] = true
		}
	}
	if err := progress("draining", false); err != nil {
		return err
	}
	drain := r.registry.Quiesce(runtimeview.ScopeExecution)
	defer drain.Release()
	drainCtx, done := context.WithTimeout(ctx, settingsDrainTimeout)
	defer done()
	if err := drain.Drain(drainCtx); err != nil {
		return settingsDrainError(err)
	}
	if creationChanged && target == nil {
		// No runner was necessary for the approved absence. Recheck after
		// draining rather than allowing a resource that appeared meanwhile to
		// silently inherit an uninstalled creation policy.
		observed, err := r.computerInventory(drainCtx, runner)
		if err != nil {
			return err
		}
		if observed.Exists || group.ComputerID != "" {
			return docker.ErrComputerChanged
		}
	}
	staged := map[string]bool{}
	for _, name := range group.MCPAdmissionClosures(old, cfg) {
		entry := serverDefinition(cfg, name)
		if entry != nil && entry.IsEnabled() && entry.AppliesToMode(old.Mode) {
			disabled := false
			entry.Enabled = &disabled
			staged[name] = true
		}
		if err := r.applyMCP(drainCtx, name, entry, bindings[name], true, progress, stage.activate); err != nil {
			return err
		}
		delete(servers, name)
	}

	changed := false
	mcpCtx := drainCtx
	resumeComputers := true
	if target != nil {
		maintenance, err := computer.BeginComputerMaintenance()
		if err != nil {
			return err
		}
		resume := func() {
			maintenance.Close()
			resumeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = r.mcp.ResumeComputers(resumeCtx)
		}
		defer func() {
			if published {
				stage.reopen = append(stage.reopen, resume)
			} else if resumeComputers {
				resume()
			}
		}()
		if err := r.mcp.SuspendComputers(drainCtx); err != nil {
			return settingsDrainError(err)
		}
		if err := maintenance.Drain(drainCtx); err != nil {
			return settingsDrainError(err)
		}
		intent := false
		result, applyErr := maintenance.Apply(ctx, group.ComputerID, target, (group.ComputerID != "" || preparedImage != "") && cfg.IsDockerMode(), func(context.Context) error {
			err := progress.ComputerIntent(r.owner, group.ComputerID)
			intent = err == nil
			return err
		})
		if applyErr != nil {
			if intent && !result.RemovalRequested && result.Old == docker.ComputerOldAvailable {
				if receiptErr := progress.ComputerReceipt(r.owner, group.ComputerID, settings.ComputerRetained, ""); receiptErr != nil {
					resumeComputers = false
					return r.unavailable(receiptErr)
				}
				return applyErr
			}
			if intent || result.Old == docker.ComputerOldLost || result.Old == docker.ComputerOldUnknown || result.Old == docker.ComputerOldUnavailable {
				resumeComputers = false
				return r.unavailable(applyErr)
			}
			return applyErr
		}
		var cancelMCP context.CancelFunc
		mcpCtx, cancelMCP = context.WithTimeout(ctx, settingsDrainTimeout)
		defer cancelMCP()
		outcome := settings.ComputerAbsent
		if result.Ready && result.ContainerID != "" {
			names := make([]string, 0, len(bindings))
			for name := range bindings {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				entry := cfg.MCPServers[name]
				if entry.IsEnabled() && entry.AppliesToMode(cfg.Mode) {
					if err := r.mcp.VerifyComputerEndpoint(mcpCtx, name, entry); err != nil {
						resumeComputers = false
						return r.unavailable(err)
					}
				}
			}
			outcome = settings.ComputerReplacement
		}
		if err := progress.ComputerReceipt(r.owner, group.ComputerID, outcome, result.ContainerID); err != nil {
			resumeComputers = false
			return r.unavailable(err)
		}
		changed = true
	}

	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entry, previous := serverDefinition(cfg, name), serverDefinition(old, name)
		bindingChanged := slices.Contains(oldBindings, name) != (bindings[name] != nil)
		if !bindingChanged && reflect.DeepEqual(entry, previous) {
			continue
		}
		if err := r.applyMCP(mcpCtx, name, entry, bindings[name], false, progress, stage.activate); err != nil {
			if changed {
				resumeComputers = false
				return r.unavailable(err)
			}
			return err
		}
		changed = true
	}
	if modeChanged {
		results, err := r.mcp.SetModeStaged(mcpCtx, cfg.Mode)
		if err != nil {
			resumeComputers = false
			return r.unavailable(err)
		}
		for _, result := range results {
			stage.activate(result.Activate)
		}
		for name := range staged {
			if err := r.applyMCP(mcpCtx, name, serverDefinition(cfg, name), bindings[name], false, progress, stage.activate); err != nil {
				resumeComputers = false
				return r.unavailable(err)
			}
		}
	}
	if enteringDocker && target == nil && computer != nil {
		computer.RefreshRunningLanguageInventory(ctx)
	}
	r.publish(cfg, spec, runner, rr)
	if r.computerBlocked != nil {
		r.computerBlocked.Store(true)
		stage.reopen = append(stage.reopen, func() { r.computerBlocked.Store(false) })
	}
	published = true
	return nil
}

func settingsDrainError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(settings.ErrDrainTimeout, err)
	}
	return err
}

func (r *settingsRuntime) unavailable(err error) error {
	if r.computerBlocked != nil {
		r.computerBlocked.Store(true)
	}
	r.mu.Lock()
	r.spec.Shell, r.spec.Code = nil, nil
	spec := r.spec
	r.mu.Unlock()
	r.registry.Publish(spec)
	return errors.Join(settings.ErrRuntimeUnavailable, err)
}

func (r *settingsRuntime) Computer() (*config.Config, docker.ContainerRunner) {
	view := r.registry.Current()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.cfg.IsDockerMode() || r.spec.Shell == nil || r.computerBlocked != nil && r.computerBlocked.Load() || view.Draining(view.ShellScope) {
		return r.cfg, nil
	}
	return r.cfg, r.runner
}

func (r *settingsRuntime) Close() {
	r.mu.Lock()
	runner := r.runner
	r.mu.Unlock()
	if runner != nil {
		_ = runner.Shutdown(context.Background())
	}
}
