package execution

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"

	"agentcomputer/internal/config"
)

var (
	ErrRestartRequired        = errors.New("execution policy change requires restart")
	ErrInvalidPolicy          = errors.New("invalid execution policy")
	ErrPolicyUpdateInProgress = errors.New("execution policy update in progress")
	ErrPolicySuperseded       = errors.New("execution policy generation superseded")
	ErrDispatcherStopped      = errors.New("execution dispatcher stopped")
)

var networkModes = []string{"unshare", "share", "restricted"}

// The immutable driver keeps platform probes and executions independently
// testable without weakening the production platform/managed-protocol checks.
type backendDriver struct {
	platform func() bool
	protocol func(context.Context, string) bool
	mode     func(*backend, context.Context, <-chan struct{}, string, string) (bool, bool)
	execute  func(*backend, context.Context, <-chan struct{}, string, Resolved, time.Time) (Result, bool, *APIError)
}

func defaultBackendDriver() backendDriver {
	return backendDriver{platform: platformAvailable, protocol: probeProtocol, mode: (*backend).probeMode, execute: (*backend).execute}
}

// Occupancy includes cleanup ownership, not just live request handlers.
// Preparing indicates a backend/policy preparation, not an admitted workload.
type Occupancy struct {
	Active     int    `json:"active"`
	Residue    int    `json:"residue"`
	Occupied   int    `json:"occupied"`
	Maximum    int    `json:"maximum"`
	Enabled    bool   `json:"enabled"`
	Available  bool   `json:"available"`
	Unresolved bool   `json:"unresolved"`
	Stopped    bool   `json:"stopped"`
	Preparing  bool   `json:"preparing"`
	Generation uint64 `json:"generation"`
}

func (d *Dispatcher) CurrentOccupancy() Occupancy {
	d.mu.Lock()
	defer d.mu.Unlock()
	return Occupancy{Active: d.active, Residue: d.residues, Occupied: d.active + d.residues, Maximum: d.maximum, Enabled: d.capability.Enabled, Available: d.capability.Available && !d.stopped && !d.unresolved, Unresolved: d.unresolved, Stopped: d.stopped, Preparing: d.preparing, Generation: d.generation}
}

func (d *Dispatcher) validatePolicy(cfg *config.Config) error {
	if cfg == nil {
		return ErrInvalidPolicy
	}
	old := d.startup
	for _, field := range []struct {
		name, before, after string
	}{
		{"execution_specs.state_dir", old.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.StateDir},
		{"execution_specs.runtime_dir", old.ExecutionSpecs.RuntimeDir, cfg.ExecutionSpecs.RuntimeDir},
		{"restricted_execution.binary_path", old.RestrictedExecution.BinaryPath, cfg.RestrictedExecution.BinaryPath},
		{"restricted_execution.bwrap_path", old.RestrictedExecution.BwrapPath, cfg.RestrictedExecution.BwrapPath},
		{"storage.database_path", old.Storage.DatabasePath, cfg.Storage.DatabasePath},
		{"secrets.key_path", old.Secrets.KeyPath, cfg.Secrets.KeyPath},
	} {
		if field.before != field.after {
			return fmt.Errorf("%w: %s", ErrRestartRequired, field.name)
		}
	}
	if cfg.ExecutionSpecs.MaxActiveExecutions < 1 || cfg.ExecutionSpecs.MaxActiveExecutions > journalRecords {
		return fmt.Errorf("%w: execution_specs.max_active_executions", ErrInvalidPolicy)
	}
	switch cfg.RestrictedExecution.Network {
	case "", "unshare", "share":
	default:
		return fmt.Errorf("%w: restricted_execution.network", ErrInvalidPolicy)
	}
	return nil
}

func setUnavailable(cap *BackendCapability, reason string) {
	cap.Available = false
	cap.UnavailableReason = stringPtr(reason)
	for _, mode := range networkModes {
		cap.NetworkModes[mode] = ModeCapability{UnavailableReason: stringPtr(reason)}
	}
}

func inheritAvailability(cap *BackendCapability, previous BackendCapability) {
	cap.Available = previous.Available
	cap.UnavailableReason = previous.UnavailableReason
	for mode, value := range previous.NetworkModes {
		cap.NetworkModes[mode] = value
	}
}

func (d *Dispatcher) targetSnapshot(ctx context.Context, cfg *config.Config) (snapshot, error) {
	s := makeSnapshotContext(ctx, cfg)
	if err := ctx.Err(); err != nil {
		return snapshot{}, err
	}
	d.mu.Lock()
	// Keep startup storage protection and the ORIGINAL pinned journal paths,
	// including paths whose symlink names changed since initialization.
	s.protected = append(s.protected, d.protected...)
	d.mu.Unlock()
	if err := validateFilesystem(&s.spec.Filesystem, s.protected); err != nil {
		return snapshot{}, fmt.Errorf("%w: restricted_execution filesystem defaults: %w", ErrInvalidPolicy, err)
	}
	return s, nil
}

// Preview is non-mutating: it never opens a journal or runs managed workloads.
// Availability is conservative when enable/network changes require fresh probes;
// the returned reason and availabilityRequiresProbe diagnostic say so explicitly.
func (d *Dispatcher) Preview(ctx context.Context, cfg *config.Config) (Capabilities, error) {
	if err := d.validatePolicy(cfg); err != nil {
		return Capabilities{}, err
	}
	cfg = cfg.Clone()
	s, err := d.targetSnapshot(ctx, cfg)
	if err != nil {
		return Capabilities{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	cap := policyCapability(s, cfg.ExecutionSpecs.LocalRestricted.Enabled, cfg.ExecutionSpecs.MaxActiveExecutions)
	if cap.Enabled {
		inheritAvailability(&cap, d.capabilityLocked())
		switch {
		case d.stopped:
			setUnavailable(&cap, "backend_unavailable")
		case d.unresolved:
			setUnavailable(&cap, "cleanup_unresolved")
		case !d.driver.platform():
			setUnavailable(&cap, "platform_unavailable")
		case d.journal == nil:
			setUnavailable(&cap, "backend_initialization_required")
			cap.Diagnostics["availabilityRequiresProbe"] = true
		case needsBackendProbe(d.capability, s):
			setUnavailable(&cap, "backend_probe_required")
			cap.Diagnostics["availabilityRequiresProbe"] = true
		}
	}
	return copyCapabilities(cap), nil
}

func needsBackendProbe(previous BackendCapability, s snapshot) bool {
	return !previous.Enabled || !previous.Available || previous.Defaults.Network.Mode != s.spec.Network.Mode
}

// UpdatePolicy publishes defaults, languages, capability and admission limits on
// this owner. It does not cancel workloads, clear residues or reopen its journal.
// A published policy can have an unavailable backend or individual network
// modes; callers must consult Capabilities. Invalid/restart/canceled/stale
// changes do not publish, but any journal/residues discovered remain owned.
func (d *Dispatcher) UpdatePolicy(ctx context.Context, cfg *config.Config) error {
	return d.UpdatePolicyTogether(ctx, cfg, nil)
}

// UpdatePolicyTogether gives the caller a single synchronous commit to coordinate with another admission boundary.
func (d *Dispatcher) UpdatePolicyTogether(ctx context.Context, cfg *config.Config, publish func(commit func() error) error) error {
	if err := d.validatePolicy(cfg); err != nil {
		return err
	}
	cfg = cfg.Clone()
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return ErrDispatcherStopped
	}
	if d.preparing {
		d.mu.Unlock()
		return ErrPolicyUpdateInProgress
	}
	generation, previous, b, shutdown := d.generation, d.capability, d.backend, d.shutdown
	d.preparing = true
	d.notify()
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.preparing = false
		d.notify()
		d.mu.Unlock()
	}()

	prepareCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-shutdown:
			cancel()
		case <-prepareCtx.Done():
		}
	}()
	s, err := d.targetSnapshot(prepareCtx, cfg)
	if err != nil {
		d.mu.Lock()
		stale := d.generation != generation
		d.mu.Unlock()
		if stale {
			return ErrPolicySuperseded
		}
		return err
	}
	cap := policyCapability(s, cfg.ExecutionSpecs.LocalRestricted.Enabled, cfg.ExecutionSpecs.MaxActiveExecutions)
	if cap.Enabled {
		inheritAvailability(&cap, previous)
		if needsBackendProbe(previous, s) {
			b, cap = d.prepareBackend(prepareCtx, cfg, &s, cap)
		}
	}
	commit := func() error {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.generation != generation || d.stopped {
			return ErrPolicySuperseded
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if cap.Enabled && d.unresolved {
			setUnavailable(&cap, "cleanup_unresolved")
		}
		if cap.UnavailableReason != nil && *cap.UnavailableReason == "invalid_defaults" {
			return fmt.Errorf("%w: restricted_execution filesystem defaults", ErrInvalidPolicy)
		}
		d.snapshot, d.backend, d.capability = s, b, cap
		d.maximum = cfg.ExecutionSpecs.MaxActiveExecutions
		d.generation++
		d.notify()
		return nil
	}
	if publish != nil {
		return publish(commit)
	}
	return commit()
}

// prepareBackend runs before startup publication or under the single preparing
// slot. Slow discovery and probes run outside mu. Durable ownership and cleanup
// uncertainty survive shutdown/cancellation invalidating policy publication.
func (d *Dispatcher) prepareBackend(ctx context.Context, cfg *config.Config, s *snapshot, cap BackendCapability) (*backend, BackendCapability) {
	d.mu.Lock()
	b, j, unresolved, shutdown := d.backend, d.journal, d.unresolved, d.shutdown
	d.mu.Unlock()
	unavailable := func(reason string) (*backend, BackendCapability) {
		setUnavailable(&cap, reason)
		return b, cap
	}
	if unresolved {
		return unavailable("cleanup_unresolved")
	}
	if !d.driver.platform() {
		return unavailable("platform_unavailable")
	}
	// Hold the in-flight gate across journal recovery and managed probes. If
	// preparation leaves any residue, transfer the gate to that ownership.
	release := d.busy.Begin()
	retain := false
	defer func() {
		if !retain {
			release()
		}
	}()
	if ctx.Err() != nil {
		return unavailable("backend_unavailable")
	}
	if j == nil {
		var err error
		j, err = openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
		if err != nil {
			return unavailable("state_unavailable")
		}
		count, poisoned := j.health()
		if poisoned && count == 0 {
			count = 1
		}
		s.protected = append(s.protected, j.statePath, j.runtimePath)
		d.mu.Lock()
		d.journal = j // keep the pinned journal even if policy publication fails
		d.protected = append(d.protected, j.statePath, j.runtimePath)
		if count > 0 {
			d.retainResiduesLocked(count, release)
			retain = true
		}
		d.mu.Unlock()
		if count > 0 {
			return unavailable("cleanup_unresolved")
		}
	} else {
		// Active journal records are NOT residues. Never recover or reopen a
		// live journal; the dispatcher's accounting remains authoritative.
		_, poisoned := j.health()
		if poisoned {
			d.mu.Lock()
			d.unresolved = true
			if d.active == 0 && d.residues == 0 {
				d.retainResiduesLocked(1, release)
				retain = true
			}
			d.mu.Unlock()
			return unavailable("cleanup_unresolved")
		}
		if !j.rootsMatch() {
			return unavailable("state_unavailable")
		}
	}
	if err := validateFilesystem(&cap.Defaults.Filesystem, s.protected); err != nil {
		return unavailable("invalid_defaults")
	}
	if b == nil {
		binary, err := locateExecutable(cfg.RestrictedExecution.BinaryPath)
		if err != nil {
			return unavailable("managed_protocol_unavailable")
		}
		bwrapPath := cfg.RestrictedExecution.BwrapPath
		if bwrapPath == "" {
			bwrapPath = "bwrap"
		}
		bwrap, err := locateExecutable(bwrapPath)
		if err != nil {
			return unavailable("bwrap_unavailable")
		}
		// Never mutate a backend captured by an admitted request. Only the
		// executable references are prepared here; ownership stays pinned.
		b = &backend{binary: binary, bwrap: bwrap, journal: j}
	}
	if !d.driver.protocol(ctx, b.binary) {
		return unavailable("managed_protocol_unavailable")
	}
	common := false
	for _, mode := range networkModes {
		if ctx.Err() != nil {
			return unavailable("backend_unavailable")
		}
		d.mu.Lock()
		unresolved = d.unresolved
		d.mu.Unlock()
		if unresolved {
			return unavailable("cleanup_unresolved")
		}
		available, clean := d.driver.mode(b, ctx, shutdown, s.revision, mode)
		if !clean {
			d.mu.Lock()
			d.retainResiduesLocked(1, release)
			d.mu.Unlock()
			retain = true
			return unavailable("cleanup_unresolved")
		}
		reason := stringPtr("network_probe_failed")
		if available {
			reason = nil
			common = true
		}
		cap.NetworkModes[mode] = ModeCapability{Available: available, UnavailableReason: reason}
	}
	cap.Available = common
	cap.UnavailableReason = stringPtr("isolation_probe_failed")
	if common {
		cap.UnavailableReason = nil
	}
	return b, cap
}

func locateExecutable(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}
