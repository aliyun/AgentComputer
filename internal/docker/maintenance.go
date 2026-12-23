package docker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"agentcomputer/internal/config"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

var (
	ErrComputerMaintenance = errors.New("computer admission is closed for maintenance")
	ErrComputerChanged     = errors.New("computer identity changed or could not be verified; inspect it again")
)

const (
	DefaultComputerDrainTimeout = 30 * time.Second
	ComputerImagePullTimeout    = 20 * time.Minute
)

// ComputerStatus is an observation, not a lease. Exists/ID/State come from
// Docker, not the current execution mode or the pool's cached state. Activity
// counters may overlap: a lifecycle operation can also hold a lifecycle lease.
type ComputerStatus struct {
	Exists, Registered, Maintenance, Closed bool
	ID, State                               string
	Active                                  int // Pins, including descendants, cleanup and managed callers.
	Lifecycle, Leases, Reclaims             int
	registeredMissing                       string // Directly confirmed missing; eligible for cache-only cleanup.
}

func (s ComputerStatus) Busy() bool {
	return s.Maintenance || s.Active != 0 || s.Lifecycle != 0 || s.Leases != 0 || s.Reclaims != 0
}

// InspectComputerInventory observes the singleton without opening a runner,
// touching its state directory, or mutating Docker. Only a genuinely missing
// runtime or a successful empty inventory counts as absence.
func InspectComputerInventory(ctx context.Context, owner, name string) (ComputerStatus, error) {
	return inspectComputerInventory(ctx, owner, name, DockerRuntimeInstalled)
}

func inspectComputerInventory(ctx context.Context, owner, name string, installed func() (bool, error)) (ComputerStatus, error) {
	if strings.TrimSpace(owner) == "" || strings.TrimSpace(name) == "" {
		return ComputerStatus{}, ErrComputerChanged
	}
	if err := ctx.Err(); err != nil {
		return ComputerStatus{}, err
	}
	present, err := installed()
	if err != nil || !present {
		return ComputerStatus{}, errors.Join(err, ctx.Err())
	}
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	cli, err := newDockerClient(ctx)
	if err != nil {
		return ComputerStatus{}, err
	}
	defer cli.Close()
	p := &ContainerPool{cli: cli, cfg: PoolConfig{Owner: owner, ContainerName: name}}
	status, _, _, err := p.readComputerInventory(ctx)
	return status, err
}

// ComputerRecoveryObservation is a startup observation, not a lease or an
// adoption decision. Verified attests to identity and uniqueness; PolicyVerified
// additionally requires a matching policy and a clear execution journal.
// An empty OwnedID means absence only when Verified is true. OldAbsent requires
// a Docker not-found response for a nonempty old ID.
type ComputerRecoveryObservation struct {
	Owner, OwnedID                      string
	Verified, OldAbsent, PolicyVerified bool
}

// InspectComputerRecovery checks exact IDs from a durable startup boundary
// using the local Docker daemon. Pass the trusted owner and name in cfg and
// the baseline policy for a retained receipt or target policy for a replacement
// receipt, without internal credential mounts. An absent Computer has no
// installed policy to verify. The caller must use the receipt to decide which
// configuration can start, and must keep admission closed on error.
//
// This does not open the runner or lock the state directory, reconcile, pull an
// image, execute in a container, or change any Docker or on-disk state.
func InspectComputerRecovery(ctx context.Context, cfg PoolConfig, oldID, replacementID string) (ComputerRecoveryObservation, error) {
	obs := ComputerRecoveryObservation{Owner: cfg.Owner}
	if strings.TrimSpace(cfg.Owner) == "" || strings.TrimSpace(cfg.ContainerName) == "" {
		return obs, fmt.Errorf("%w: startup inspection requires the trusted computer owner and name", ErrComputerChanged)
	}
	if (oldID != "" && !fullContainerID(oldID)) ||
		(replacementID != "" && (!fullContainerID(replacementID) || replacementID == oldID)) {
		return obs, fmt.Errorf("%w: startup inspection requires distinct full container IDs", ErrComputerChanged)
	}
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return obs, err
	}
	cli, err := newDockerClient(ctx)
	if err != nil {
		return obs, err
	}
	defer cli.Close()

	// A zero registry is intentional: these helpers use only cfg and the client.
	p := &ContainerPool{cli: cli, cfg: cfg}
	name := "/" + cfg.ContainerName
	var info container.InspectResponse
	var inspectedID string
	oldAbsent := false
	for _, id := range []string{oldID, replacementID} {
		if id == "" {
			continue
		}
		current, err := p.inspectOwned(ctx, id)
		switch {
		case errdefs.IsNotFound(err):
			oldAbsent = oldAbsent || id == oldID
		case err != nil:
			return obs, fmt.Errorf("inspect startup computer %s: %w", id, err)
		case current.Name != name || inspectedID != "":
			return obs, fmt.Errorf("%w: conflicting recorded computer IDs or names", ErrComputerChanged)
		default:
			info, inspectedID = current, id
		}
	}

	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return obs, fmt.Errorf("list startup computers: %w", err)
	}
	listedID, err := listedComputerID(cfg.Owner, cfg.ContainerName, listed, oldID, replacementID)
	if err != nil {
		return obs, err
	}
	if listedID != inspectedID {
		return obs, fmt.Errorf("%w: computer inventory does not match exact-ID inspection", ErrComputerChanged)
	}
	if err := ctx.Err(); err != nil {
		return obs, err
	}
	obs.OwnedID, obs.Verified, obs.OldAbsent = inspectedID, true, oldAbsent
	if inspectedID == "" {
		return obs, nil
	}
	if err := p.verifyStartupComputerPolicy(ctx, info); err != nil {
		return obs, err
	}
	if err := ctx.Err(); err != nil {
		return obs, err
	}
	obs.PolicyVerified = true
	return obs, nil
}

func (p *ContainerPool) verifyStartupComputerPolicy(ctx context.Context, info container.InspectResponse) error {
	state, err := physicalComputerState(info.ID, info.State)
	if err != nil {
		return err
	}
	if err := verifyExistingComputerHealth(info, state); err != nil {
		return err
	}
	if err := p.verifyStartupComputerJournal(info.ID); err != nil {
		return err
	}
	cfg := p.cfg
	cfg.Policy = cloneComputerPolicy(cfg.Policy)
	token := filepath.Join(cfg.StateDir, computerAPITokenName)
	password := filepath.Join(cfg.StateDir, computerNoVNCPasswordName)
	if err := validateCredentialFile(token, true); err != nil {
		return err
	}
	if err := validateCredentialFile(password, false); err != nil {
		return err
	}
	if err := addComputerSecretMounts(&cfg, token, password); err != nil {
		return err
	}
	if err := validateComputerTarget(cfg); err != nil {
		return err
	}
	if !cfg.OfficialImage {
		imageID, err := p.computerImageID(ctx, cfg)
		if err != nil {
			return err
		}
		if info.Image != imageID || info.Config.Labels[imageLabel] != cfg.Image {
			return policyMismatch("Image")
		}
	}
	return (&ContainerPool{cli: p.cli, cfg: cfg}).validatePolicy(ctx, info, cfg.Image, nil)
}

func verifyExistingComputerHealth(info container.InspectResponse, state string) error {
	if state == "running" && (info.State.Health == nil || info.State.Health.Status != "healthy") {
		return errors.New("running computer is not healthy in Docker inspection")
	}
	return nil
}

func (p *ContainerPool) verifyStartupComputerJournal(id string) error {
	stateDir := filepath.Clean(p.cfg.StateDir)
	if !filepath.IsAbs(stateDir) {
		return errors.New("startup computer journal requires an absolute state directory")
	}
	journal := p.journalDir(id)
	// The journal is keyed by the trusted owner and exact ID, not a pool entry.
	// A missing owner/ID directory is normal; a symlink or invalid state root is
	// not evidence that no unfinished requests exist.
	for _, dir := range []string{stateDir, filepath.Dir(journal), journal} {
		info, err := os.Lstat(dir)
		if dir != stateDir && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect startup computer journal: %w", err)
		}
		if !info.IsDir() {
			return errors.New("startup computer journal path is not a directory")
		}
	}
	pending, err := p.pendingRequests(id)
	if err != nil {
		return fmt.Errorf("read startup computer journal: %w", err)
	}
	if pending {
		return fmt.Errorf("%w: computer has an unfinished execution journal", ErrContainerBusy)
	}
	return nil
}

func (d *DockerRunner) ComputerStatus(ctx context.Context) (ComputerStatus, error) {
	p := d.pool
	ctx, done, err := p.operation(ctx)
	if err != nil {
		p.mu.RLock()
		defer p.mu.RUnlock()
		return ComputerStatus{Closed: p.closed}, err
	}
	defer done()
	status, _, _, err := p.observeComputer(ctx)
	return status, err
}

// listedComputerID never resolves ambiguous ownership by choosing the first
// matching entry. The inventory must be unfiltered to see wrong-role and
// foreign-name collisions. Recorded IDs may not appear with foreign labels.
func listedComputerID(owner, name string, listed []container.Summary, recordedIDs ...string) (string, error) {
	var id string
	for _, c := range listed {
		hasName := name != "" && slices.Contains(c.Names, "/"+name)
		if c.Labels[ownerLabel] != owner {
			if hasName || c.ID != "" && slices.Contains(recordedIDs, c.ID) {
				return "", fmt.Errorf("%w: the computer name is held by another container or a recorded ID is foreign", ErrComputerChanged)
			}
			continue
		}
		if !ownedContainer(c.Labels, owner) || !fullContainerID(c.ID) || name != "" && !hasName || id != "" {
			return "", fmt.Errorf("%w: conflicting computer ownership, name, or ID in Docker inventory", ErrComputerChanged)
		}
		id = c.ID
	}
	return id, nil
}

func (p *ContainerPool) readComputerInventory(ctx context.Context) (ComputerStatus, container.InspectResponse, []container.Summary, error) {
	var status ComputerStatus
	var info container.InspectResponse
	listed, err := p.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return status, info, nil, fmt.Errorf("list computers: %w", err)
	}
	id, err := listedComputerID(p.cfg.Owner, p.cfg.ContainerName, listed)
	if err != nil || id == "" {
		return status, info, listed, errors.Join(err, ctx.Err())
	}
	info, err = p.inspectOwned(ctx, id)
	if err != nil {
		return status, info, nil, errors.Join(ErrComputerChanged, err)
	}
	if p.cfg.ContainerName != "" && info.Name != "/"+p.cfg.ContainerName {
		return status, info, nil, ErrComputerChanged
	}
	state, err := physicalComputerState(id, info.State)
	if err != nil {
		return status, info, nil, errors.Join(ErrComputerChanged, err)
	}
	status.Exists, status.ID, status.State = true, id, state
	return status, info, listed, ctx.Err()
}

// observeComputer is called from a registered operation and excludes itself
// from the lifecycle count.
func (p *ContainerPool) observeComputer(ctx context.Context) (ComputerStatus, container.InspectResponse, []container.Summary, error) {
	status, info, listed, err := p.readComputerInventory(ctx)
	p.mu.RLock()
	status.Active, status.Lifecycle, status.Reclaims = p.active, p.lifecycle-1, p.reclaims
	status.Maintenance, status.Closed = p.maintenance != nil, p.closed
	for _, lease := range p.leases {
		status.Leases += lease.refs
	}
	mc := p.containers[computerKey]
	status.Registered = status.Exists && mc != nil && mc.ID == status.ID && len(p.containers) == 1
	p.mu.RUnlock()
	if err != nil {
		return status, info, nil, err
	}
	if !status.Exists && mc != nil {
		if !fullContainerID(mc.ID) {
			return status, info, nil, fmt.Errorf("%w: invalid registered computer ID", ErrComputerChanged)
		}
		if _, err := p.inspectOwned(ctx, mc.ID); !errdefs.IsNotFound(err) {
			return status, info, nil, errors.Join(ErrComputerChanged, errors.New("the registered computer is not listed"), err)
		}
		status.registeredMissing = mc.ID
	}
	return status, info, listed, ctx.Err()
}

func (p *ContainerPool) inspectOwned(ctx context.Context, id string) (container.InspectResponse, error) {
	info, err := p.cli.ContainerInspect(ctx, id)
	if err == nil && (!fullContainerID(id) || info.ID != id ||
		info.Config == nil || !p.ownsContainer(id, info.Config.Labels)) {
		err = fmt.Errorf("%w: untrusted inspection metadata for %s", ErrComputerChanged, id)
	}
	return info, err
}

// UpdateComputerRuntime changes only future idle decisions and image
// preparation. It never pulls, starts, rebuilds or interrupts a computer.
func (d *DockerRunner) UpdateComputerRuntime(idleTimeout time.Duration, autoPull bool) error {
	if idleTimeout < 0 {
		return errors.New("computer idle timeout cannot be negative")
	}
	p := d.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("container registry is closed")
	}
	if p.maintenance != nil {
		return ErrComputerMaintenance
	}
	p.cfg.IdleTimeout, p.cfg.AutoPull = idleTimeout, autoPull
	return nil
}

// ComputerMaintenance keeps new pool acquisition closed while Main drains and
// replaces this Computer and publishes the corresponding request snapshot.
// The caller must Close it before reconnecting dependents that Acquire it.
type ComputerMaintenance struct {
	runner    *DockerRunner
	mu        sync.Mutex
	drained   bool
	attempted bool
}

func (d *DockerRunner) BeginComputerMaintenance() (*ComputerMaintenance, error) {
	p := d.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("container registry is closed")
	}
	if p.maintenance != nil {
		return nil, ErrComputerMaintenance
	}
	m := &ComputerMaintenance{runner: d}
	p.maintenance = m
	p.notifyLocked()
	return m, nil
}

// Close restores runner admission; it is idempotent and cannot reopen a newer
// maintenance attempt. It does not roll back an already applied policy.
func (m *ComputerMaintenance) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.runner.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	m.closeLocked(p)
}

func (m *ComputerMaintenance) closeLocked(p *ContainerPool) {
	if p.maintenance == m {
		p.maintenance = nil
		p.notifyLocked()
	}
}

func (d *DockerRunner) MaintenanceReferences() int {
	p := d.pool
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := p.active + p.lifecycle + p.reclaims
	for _, lease := range p.leases {
		n += lease.refs
	}
	return n
}

// Drain waits for existing pins (including background work) and maintenance
// I/O to finish naturally. Cancellation/timeout automatically reopens old
// admission; it does not cancel executions or schedule a later rebuild.
func (m *ComputerMaintenance) Drain(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, DefaultComputerDrainTimeout)
	defer cancel()
	p := m.runner.pool
	for {
		p.mu.Lock()
		if p.maintenance != m || p.closed || m.attempted {
			p.mu.Unlock()
			return ErrComputerMaintenance
		}
		if err := ctx.Err(); err != nil {
			m.closeLocked(p)
			p.mu.Unlock()
			return err
		}
		if p.active == 0 && p.lifecycle == 0 && p.reclaims == 0 && len(p.leases) == 0 {
			m.drained = true
			p.mu.Unlock()
			return nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
	}
}

// PreparedComputer is an opaque immutable candidate tied to the runner and to
// the exact ID observed in preview (empty means no owned Computer).
type PreparedComputer struct {
	runner   *DockerRunner
	oldID    string
	cfg      PoolConfig
	imageID  string
	explicit bool
}

// PrepareComputer takes the same policy input as NewDockerRunner, without the
// internal credential mounts. It does not acquire a second state lock, create
// or wake a container, or alter the old policy. Apply rechecks its preconditions.
func (d *DockerRunner) PrepareComputer(ctx context.Context, expectedID string, cfg PoolConfig) (*PreparedComputer, error) {
	return d.prepareComputer(ctx, expectedID, cfg, "")
}

func (d *DockerRunner) PrepareComputerWithImage(ctx context.Context, expectedID string, cfg PoolConfig, imageID string) (*PreparedComputer, error) {
	if imageID == "" {
		return nil, errors.New("the official image has not been prepared")
	}
	return d.prepareComputer(ctx, expectedID, cfg, imageID)
}

func (d *DockerRunner) prepareComputer(ctx context.Context, expectedID string, cfg PoolConfig, imageID string) (*PreparedComputer, error) {
	if cfg.OfficialImage && imageID == "" {
		return nil, errors.New("the target official image has not been prepared")
	}
	p := d.pool
	ctx, done, err := p.beginOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	p.mu.RLock()
	maintaining := p.maintenance != nil
	p.mu.RUnlock()
	if maintaining {
		return nil, ErrComputerMaintenance
	}
	if !d.fixedPolicy || cfg.StateDir != p.cfg.StateDir || cfg.Owner != p.cfg.Owner || cfg.ContainerName != p.cfg.ContainerName {
		return nil, errors.New("computer maintenance cannot change the runner's state directory, owner or name")
	}
	if err := d.verifyInstanceLock(); err != nil {
		return nil, err
	}
	cfg.Policy = cloneComputerPolicy(cfg.Policy)
	if err := prepareComputerCredentials(&cfg, true); err != nil {
		return nil, err
	}
	if err := validateComputerTarget(cfg); err != nil {
		return nil, err
	}
	checkCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	status, info, listed, err := p.observeComputer(checkCtx)
	if err == nil {
		err = p.checkComputerIdentity(status, expectedID)
	}
	if err == nil {
		cfg.memoryResolution, err = resolveCreationResources(checkCtx, p.cli, cfg.Policy.Options)
	}
	if err == nil && (status.Exists || imageID != "") {
		err = p.checkComputerDependencies(checkCtx, cfg, status, info, listed)
	}
	cancel()
	if err != nil {
		return nil, err
	}
	if imageID != "" {
		checkCtx, cancel = context.WithTimeout(ctx, cleanupTimeout)
		defer cancel()
		actual, err := p.computerImageID(checkCtx, cfg)
		if err != nil {
			return nil, err
		}
		if actual != imageID {
			return nil, errors.New("the official image changed after preparation")
		}
		return &PreparedComputer{runner: d, oldID: expectedID, cfg: cfg, imageID: imageID, explicit: true}, nil
	}
	if !status.Exists {
		// Validate capacity now, but resolve again at the actual on-demand creation.
		cfg.memoryResolution = nil
		// No Computer is being rebuilt. Image and external dependencies are
		// prepared by the first request that actually needs to create it.
		return &PreparedComputer{runner: d, cfg: cfg}, nil
	}
	if cfg.AutoPull {
		pullCtx, cancel := context.WithTimeout(ctx, ComputerImagePullTimeout)
		err := pullComputerImage(pullCtx, p.cli, cfg.Image)
		cancel()
		if err != nil {
			return nil, err
		}
	}
	checkCtx, cancel = context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	imageID, err = p.computerImageID(checkCtx, cfg)
	if err != nil {
		return nil, err
	}
	return &PreparedComputer{runner: d, oldID: expectedID, cfg: cfg, imageID: imageID}, nil
}

func cloneComputerPolicy(policy ContainerPolicy) ContainerPolicy {
	policy.Volumes = slices.Clone(policy.Volumes)
	policy.Options.Ports = slices.Clone(policy.Options.Ports)
	policy.Options.Env = cloneStringMap(policy.Options.Env)
	return policy
}

func (d *DockerRunner) verifyInstanceLock() error {
	if d.instanceLock == nil {
		return errors.New("computer state directory is not locked by this runner")
	}
	held, err := d.instanceLock.Stat()
	if err != nil {
		return fmt.Errorf("check held computer state lock: %w", err)
	}
	current, err := os.Lstat(filepath.Join(d.pool.cfg.StateDir, "computer.lock"))
	if err != nil || !os.SameFile(held, current) {
		return errors.New("computer state lock path no longer matches the held lock")
	}
	return nil
}

func (p *ContainerPool) checkComputerIdentity(status ComputerStatus, expectedID string) error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if status.ID != expectedID || status.Exists != (expectedID != "") || p.recoveryErr != nil || p.recovering != 0 {
		return ErrComputerChanged
	}
	registered := p.containers[computerKey]
	switch {
	case expectedID != "":
		if !status.Registered || len(p.containers) != 1 || registered == nil || registered.ID != expectedID {
			return ErrComputerChanged
		}
	case len(p.containers) != 0:
		if len(p.containers) != 1 || registered == nil || registered.ID != status.registeredMissing {
			return ErrComputerChanged
		}
	}
	return nil
}

type ComputerOldState string

const (
	ComputerOldUnknown     ComputerOldState = "unknown"
	ComputerOldAbsent      ComputerOldState = "absent"
	ComputerOldAvailable   ComputerOldState = "available"
	ComputerOldUnavailable ComputerOldState = "unavailable"
	ComputerOldLost        ComputerOldState = "lost"
)

// ComputerApplyResult separates old-resource availability from installation of
// the new policy. A failed new start may retain a new ID for same-ID recovery;
// it never implies rollback of the old writable layer.
type ComputerApplyResult struct {
	Old                  ComputerOldState
	PolicyApplied, Ready bool
	RemovalRequested     bool
	ContainerID          string
}

// Apply commits at most once on a drained handle. With a nil target it deletes
// only the confirmed old ID. A target is installed atomically on the same runner;
// startReplacement only starts a replacement for an already running Computer.
// An absent, frozen or stopped Computer stays on demand. beforeDestroy must
// durably record the irreversible boundary and is mandatory when an old ID
// exists. After it succeeds, caller cancellation no longer interrupts removal.
func (m *ComputerMaintenance) Apply(ctx context.Context, expectedID string, target *PreparedComputer, startReplacement bool, beforeDestroy func(context.Context) error) (ComputerApplyResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := ComputerApplyResult{Old: ComputerOldUnknown}
	d, p := m.runner, m.runner.pool
	p.mu.RLock()
	valid := p.maintenance == m && !p.closed
	p.mu.RUnlock()
	if !valid || !m.drained || m.attempted {
		return result, ErrComputerMaintenance
	}
	m.attempted = true
	ctx, done, err := p.beginOperation(ctx)
	if err != nil {
		return result, err
	}
	defer done()
	if target != nil && (target.runner != d || target.oldID != expectedID) {
		return result, ErrComputerChanged
	}
	checkCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	status, info, listed, err := p.observeComputer(checkCtx)
	if err == nil {
		err = p.checkComputerIdentity(status, expectedID)
	}
	if err != nil {
		result.Old = p.oldAfterIdentityError(checkCtx, expectedID)
		cancel()
		return result, err
	}
	mc := p.find(expectedID)
	if mc == nil {
		result.Old = ComputerOldAbsent
	} else {
		result.Old = p.oldComputerState(checkCtx, mc, info)
	}
	if err = d.verifyInstanceLock(); err == nil && target != nil {
		err = p.recheckComputerTarget(checkCtx, target, status, info, listed)
	}
	if err == nil && mc != nil {
		if pending, journalErr := p.pendingRequests(mc.ID); pending || journalErr != nil {
			err = errors.Join(fmt.Errorf("%w: computer has an unfinished execution journal", ErrContainerBusy), journalErr)
		} else if target != nil && result.Old != ComputerOldAvailable {
			err = ErrComputerChanged
		}
	}
	if err == nil {
		err = checkCtx.Err()
	}
	cancel()
	if err != nil {
		return result, err
	}
	if mc != nil {
		if beforeDestroy == nil {
			return result, errors.New("computer destruction requires a persistence callback")
		}
		if err := beforeDestroy(ctx); err != nil {
			return result, err
		}
		ctx = context.WithoutCancel(ctx)
		// The callback can block on durable I/O. Recheck exact ownership and
		// dependencies once more immediately before the first Docker mutation.
		checkCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
		status, info, listed, err = p.observeComputer(checkCtx)
		if err == nil {
			err = p.checkComputerIdentity(status, expectedID)
		}
		if err != nil {
			result.Old = p.oldAfterIdentityError(checkCtx, expectedID)
			cancel()
			return result, err
		}
		result.Old = p.oldComputerState(checkCtx, mc, info)
		if status.Closed {
			err = errors.New("container registry is closed")
		} else if target != nil && result.Old != ComputerOldAvailable {
			err = ErrComputerChanged
		} else if err = d.verifyInstanceLock(); err == nil && target != nil {
			err = p.recheckComputerTarget(checkCtx, target, status, info, listed)
		}
		if err == nil {
			err = checkCtx.Err()
		}
		cancel()
		if err != nil {
			return result, err
		}
		// Do not pre-stop: a failed remove may leave the old Computer usable.
		result.RemovalRequested = true
		if err := removeContainer(p.cli, mc.ID); err != nil {
			reconcileCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
			current, inspectErr := p.inspectOwned(reconcileCtx, mc.ID)
			if !errdefs.IsNotFound(inspectErr) {
				if inspectErr == nil {
					result.Old = p.oldComputerState(reconcileCtx, mc, current)
				} else {
					result.Old = ComputerOldUnknown
				}
				if result.Old != ComputerOldAvailable {
					p.quarantine(mc.ID)
				}
				cancel()
				return result, errors.Join(err, inspectErr)
			}
			cancel()
		}
		result.Old = ComputerOldLost
		p.forgetRemoved(mc)
		p.afterComputerDestroyed(mc.ID)
	} else if status.registeredMissing != "" {
		// An exact ID inspection already confirmed absence. Drop cached
		// references, but do not issue a redundant Docker removal.
		p.forgetRemoved(p.find(status.registeredMissing))
		p.afterComputerDestroyed(status.registeredMissing)
	}
	if target == nil {
		return result, nil
	}
	if mc == nil {
		if beforeDestroy == nil {
			return result, errors.New("Computer policy publication requires a persistence callback")
		}
		if err := beforeDestroy(ctx); err != nil {
			return result, err
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	start := startReplacement && (target.explicit || status.State == "running")
	cfg := target.cfg
	cfg.Policy = cloneComputerPolicy(cfg.Policy)
	p.mu.Lock()
	p.cfg.Image, p.cfg.OfficialImage, p.cfg.Policy = cfg.Image, cfg.OfficialImage, cfg.Policy
	p.cfg.memoryResolution = nil
	if start {
		p.cfg.memoryResolution = cfg.memoryResolution
	}
	p.cfg.IdleTimeout, p.cfg.AutoPull = cfg.IdleTimeout, cfg.AutoPull
	p.mu.Unlock()
	result.PolicyApplied = true
	if !start {
		return result, nil
	}
	inspectCtx, inspectCancel := context.WithTimeout(ctx, cleanupTimeout)
	after, _, _, err := p.readComputerInventory(inspectCtx)
	inspectCancel()
	if err != nil {
		return result, err
	}
	if after.Exists {
		return result, fmt.Errorf("%w: an unregistered Computer exists after removal", ErrComputerChanged)
	}
	if target.explicit {
		ctx = context.WithValue(ctx, computerCreationImageKey{}, target.imageID)
	}
	_, err = p.getOrCreate(ctx, cfg.Image, cfg.Policy.Volumes, &cfg.Policy.Options)
	p.mu.RLock()
	if created := p.containers[computerKey]; created != nil {
		result.ContainerID = created.ID
	}
	p.mu.RUnlock()
	result.Ready = err == nil
	return result, err
}

func (p *ContainerPool) oldComputerState(ctx context.Context, mc *ManagedContainer, info container.InspectResponse) ComputerOldState {
	p.mu.RLock()
	usable := (mc.Status == "running" || mc.Status == "frozen" || mc.Status == "exited") && mc.policyErr == nil
	p.mu.RUnlock()
	state, err := physicalComputerState(mc.ID, info.State)
	var reason string
	switch {
	case !usable:
		reason = "registry"
	case err != nil:
		reason = "docker_state"
	case p.validatePolicy(ctx, info, mc.Image, mc.policy) != nil:
		reason = "policy"
	case state == "running" && (info.State.Health == nil || info.State.Health.Status != "healthy"):
		reason = "health"
	default:
		if pending, err := p.pendingRequests(mc.ID); pending || err != nil {
			reason = "execution_journal"
		}
	}
	if reason != "" {
		log.Printf("[computer] event=settings_replacement phase=verify_old state=unavailable reason=%s", reason)
		return ComputerOldUnavailable
	}
	return ComputerOldAvailable
}

func (p *ContainerPool) oldAfterIdentityError(ctx context.Context, expectedID string) ComputerOldState {
	if fullContainerID(expectedID) {
		if _, err := p.inspectOwned(ctx, expectedID); errdefs.IsNotFound(err) {
			return ComputerOldLost
		}
	}
	return ComputerOldUnknown
}

func validateComputerTarget(cfg PoolConfig) error {
	opts := cfg.Policy.Options
	if strings.TrimSpace(cfg.Image) == "" || cfg.IdleTimeout < 0 {
		return errors.New("computer requires an image and nonnegative idle timeout")
	}
	if strings.HasSuffix(opts.Memory, "%") {
		if _, ok := config.MemoryPercentage(opts.Memory); !ok {
			return policyMismatch("Options.Memory")
		}
	} else if _, err := policyMemory(opts.Memory); err != nil {
		return err
	}
	if _, err := policyCPUs(opts.CPUs); err != nil {
		return err
	}
	if opts.WorkingDir != "" && (!path.IsAbs(opts.WorkingDir) || strings.ContainsRune(opts.WorkingDir, 0)) {
		return policyMismatch("Options.WorkingDir")
	}
	for name, value := range opts.Env {
		if name == "" || strings.ContainsAny(name, "=\x00") || strings.ContainsRune(value, 0) {
			return policyMismatch("Options.Env")
		}
	}
	seen := make(map[string]bool, len(cfg.Policy.Volumes))
	for _, v := range cfg.Policy.Volumes {
		if _, ok := policyMountPath(v.HostPath); !ok {
			return policyMismatch("Volumes.HostPath")
		}
		dst, ok := policyMountPath(v.ContainerPath)
		if !ok || dst == "/" || seen[dst] {
			return policyMismatch("Volumes.ContainerPath")
		}
		seen[dst] = true
	}
	netMode := container.NetworkMode(opts.Network)
	if len(opts.Ports) > 0 && (netMode.IsHost() || netMode.IsNone() || netMode.IsContainer()) {
		return policyMismatch("Options.Ports")
	}
	for i, mapping := range opts.Ports {
		if ip := net.ParseIP(mapping.HostIP); ip == nil || ip.To4() == nil || ip.To4().String() != mapping.HostIP ||
			mapping.HostPort == 0 || mapping.ContainerPort == 0 {
			return policyMismatch("Options.Ports")
		}
		for _, prior := range opts.Ports[:i] {
			if prior.HostPort == mapping.HostPort && portIPsOverlap(prior.HostIP, mapping.HostIP) {
				return policyMismatch("Options.Ports")
			}
		}
	}
	return nil
}

type computerCreationImageKey struct{}

type ImagePreparationUpdate struct {
	Phase string
	Layer ImagePullLayer
}

func PrepareOfficialComputerImage(ctx context.Context, cfg PoolConfig, report func(ImagePreparationUpdate)) (string, error) {
	check, cancel := context.WithTimeout(ctx, cleanupTimeout)
	cli, err := newDockerClient(check)
	cancel()
	if err != nil {
		return "", err
	}
	defer cli.Close()
	return prepareOfficialImage(ctx, cli, cfg, report)
}

func prepareOfficialImage(ctx context.Context, cli dockerAPI, cfg PoolConfig, report func(ImagePreparationUpdate)) (string, error) {
	if !cfg.OfficialImage || cfg.Image == "" {
		return "", errors.New("official Computer image is not configured")
	}
	var reportLayer func(ImagePullLayer)
	if report != nil {
		report(ImagePreparationUpdate{Phase: "pulling"})
		reportLayer = func(layer ImagePullLayer) { report(ImagePreparationUpdate{Layer: layer}) }
	}
	pull, cancel := context.WithTimeout(ctx, ComputerImagePullTimeout)
	err := pullComputerImageForPlatform(pull, cli, cfg.Image, []ocispec.Platform{officialImagePlatform}, reportLayer)
	cancel()
	if err != nil {
		return "", err
	}
	if report != nil {
		report(ImagePreparationUpdate{Phase: "verifying"})
	}
	check, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	return inspectComputerImage(check, cli, cfg)
}

func (p *ContainerPool) computerImageID(ctx context.Context, cfg PoolConfig) (string, error) {
	return inspectComputerImage(ctx, p.cli, cfg)
}

var officialImagePlatform = ocispec.Platform{OS: "linux", Architecture: "amd64"}

func inspectComputerImage(ctx context.Context, cli dockerAPI, cfg PoolConfig) (string, error) {
	var opts []client.ImageInspectOption
	if cfg.OfficialImage && !versions.LessThan(cli.ClientVersion(), "1.49") {
		opts = append(opts, client.ImageInspectWithPlatform(&officialImagePlatform))
	}
	img, _, err := cli.ImageInspectWithRaw(ctx, cfg.Image, opts...)
	if err != nil {
		return "", fmt.Errorf("inspect target computer image %q: %w", cfg.Image, err)
	}
	if img.ID == "" || img.Config == nil {
		return "", errors.New("target computer image has incomplete inspection metadata")
	}
	if cfg.OfficialImage && (img.Os != officialImagePlatform.OS || img.Architecture != officialImagePlatform.Architecture) {
		return "", errors.New("target Computer image must be Linux/amd64")
	}
	health := img.Config.Healthcheck
	if health == nil || len(health.Test) < 2 || (health.Test[0] != "CMD" && health.Test[0] != "CMD-SHELL") {
		return "", errors.New("target computer image has no Docker health check")
	}
	if cfg.Policy.Options.WorkingDir == "" && img.Config.WorkingDir != "" {
		return "", fmt.Errorf("target computer image has a default working directory; specify one explicitly: %w", policyMismatch("Options.WorkingDir"))
	}
	return img.ID, ctx.Err()
}

func (p *ContainerPool) recheckComputerTarget(ctx context.Context, target *PreparedComputer, status ComputerStatus, info container.InspectResponse, listed []container.Summary) error {
	cfg := target.cfg
	resolved, err := resolveCreationResources(ctx, p.cli, cfg.Policy.Options)
	if err != nil {
		return err
	}
	if cfg.memoryResolution != nil && (resolved == nil || *resolved != *cfg.memoryResolution) {
		return errors.New("Docker memory capacity changed after preparation; review the Computer settings again")
	}
	if err := validateCredentialFile(filepath.Join(cfg.StateDir, computerAPITokenName), true); err != nil {
		return err
	}
	if err := validateCredentialFile(filepath.Join(cfg.StateDir, computerNoVNCPasswordName), false); err != nil {
		return err
	}
	if target.oldID == "" && !target.explicit {
		return ctx.Err()
	}
	imageID, err := p.computerImageID(ctx, cfg)
	if err != nil {
		return err
	}
	if imageID != target.imageID {
		return errors.New("target computer image changed after preparation")
	}
	return p.checkComputerDependencies(ctx, cfg, status, info, listed)
}

func (p *ContainerPool) checkComputerDependencies(ctx context.Context, cfg PoolConfig, status ComputerStatus, info container.InspectResponse, listed []container.Summary) error {
	opts := cfg.Policy.Options
	mode := container.NetworkMode(opts.Network)
	switch {
	case mode.IsContainer():
		dep, err := p.cli.ContainerInspect(ctx, mode.ConnectedContainer())
		if err != nil {
			return fmt.Errorf("inspect target computer network container: %w", err)
		}
		if !fullContainerID(dep.ID) || dep.ID == status.ID ||
			dep.State == nil || !dep.State.Running || dep.State.Restarting || dep.State.Dead {
			return errors.New("target computer network container is the old Computer or is not available")
		}
	case policyNetwork(opts.Network) != "bridge" && !mode.IsHost() && !mode.IsNone():
		if _, err := p.cli.NetworkInspect(ctx, opts.Network, client.NetworkInspectOptions{}); err != nil {
			return fmt.Errorf("inspect target computer network: %w", err)
		}
	}
	for _, c := range listed {
		if c.ID == status.ID {
			continue
		}
		if cfg.ContainerName != "" && slices.Contains(c.Names, "/"+cfg.ContainerName) {
			return errors.New("target computer name is held by another container")
		}
		for _, binding := range c.Ports {
			if binding.Type != "tcp" || binding.PublicPort == 0 {
				continue
			}
			for _, want := range opts.Ports {
				if want.HostPort == binding.PublicPort && (!binding.IP.IsValid() || portIPsOverlap(want.HostIP, binding.IP.String())) {
					return fmt.Errorf("target computer port %s is published by another container", computerPortAddress(want))
				}
			}
		}
	}
	for _, want := range opts.Ports {
		// Only a confirmed, currently published old binding may be exempted.
		// A narrow old bind does not cover a new wildcard and is checked like
		// any other host listener, even when that conservatively blocks rebuild.
		if oldPublishesPort(info, want) {
			continue
		}
		var lc net.ListenConfig
		l, err := lc.Listen(ctx, "tcp4", computerPortAddress(want))
		if err != nil {
			return fmt.Errorf("target computer port %s is not available: %w", computerPortAddress(want), err)
		}
		_ = l.Close()
	}
	return ctx.Err()
}

func computerPortAddress(p PortMapping) string {
	return net.JoinHostPort(p.HostIP, strconv.Itoa(int(p.HostPort)))
}

func portIPsOverlap(a, b string) bool {
	return a == b || a == "0.0.0.0" || b == "0.0.0.0" || b == "" || b == "::"
}

func oldPublishesPort(info container.InspectResponse, want PortMapping) bool {
	if info.State == nil || !info.State.Running || info.NetworkSettings == nil {
		return false
	}
	for port, bindings := range info.NetworkSettings.Ports {
		if port.Proto() != "tcp" {
			continue
		}
		for _, binding := range bindings {
			if binding.HostPort == strconv.Itoa(int(want.HostPort)) &&
				(binding.HostIP == mappingHostIP(want.HostIP) || binding.HostIP == mappingHostIP("0.0.0.0")) {
				return true
			}
		}
	}
	return false
}
