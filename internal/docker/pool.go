package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/docker/reclaim"
)

var ErrContainerBusy = errors.New("container has active tasks; wait for them to finish before destroying it")

type ManagedContainer struct {
	ID        string
	Image     string
	Status    string
	CreatedAt time.Time
	LastUsed  time.Time
	// Active includes preparation, descendants and cleanup; it is not a limit.
	Active        int
	helperPath    string
	reclaimCancel context.CancelFunc
	reclaimJob    *reclaim.Job
	reclaimDone   <-chan struct{}
	reclaimEpoch  uint64
	reclaimResult *reclaim.Result
	policy        *ContainerPolicy
	policyErr     error
	caExported    bool
	// wake is set while Docker health still reports the result from before unpause.
	wake *wakeHealth
	// Language scans belong to the exact registered Computer and are refreshed
	// when it wakes or when Docker reports a different process start time.
	languages        *LanguageInventory
	languagesStarted string
	languagesCurrent bool
	languageReadyErr bool
}

type wakeHealth struct {
	lastProbe time.Time
	verified  bool
}

// ContainerPool tracks the one persistent computer owned by this instance.
// Leases protect lifecycle transitions only, never serialize executions.
type ContainerPool struct {
	cli            dockerAPI
	containers     map[string]*ManagedContainer
	mu             sync.RWMutex
	cfg            PoolConfig
	stopCh         chan struct{}
	stopOnce       sync.Once
	shutdownMu     sync.Mutex
	leases         map[string]*executionLease
	creating       int
	active         int
	backgroundPins int // Transferred execution pins, until finalization and release.
	closed         bool
	changed        chan struct{}
	ctx            context.Context
	cancel         context.CancelFunc
	lifecycle      int // In-flight lifecycle I/O, excluding cancellable lease waiters.
	maintenance    *ComputerMaintenance
	reclaims       int // Includes running helpers whose cancellation has been requested.
	recovering     int
	recoveryErr    error // Unknown owned IDs must not be replaced after partial recovery.
	scannerDone    chan struct{}
	reclaim        func(context.Context, string, string) *reclaim.Job
	recoverReclaim func(context.Context, string, string) *reclaim.Job
	beforeFreeze   func(context.Context) error
	freezeRollback func(context.Context) error
	afterDestroy   func(context.Context) error
	languageProbe  LanguageProbe
}

type executionLease struct {
	gate chan struct{}
	refs int
}

// lease serializes lifecycle transitions or helper installation for one
// environment, never its executions. Waiters are cancellable during shutdown.
func (p *ContainerPool) lease(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, fmt.Errorf("container registry is closed")
	}
	if key == computerLifecycleLease && p.maintenance != nil {
		p.mu.Unlock()
		return nil, ErrComputerMaintenance
	}
	if p.leases == nil {
		p.leases = make(map[string]*executionLease)
	}
	lease := p.leases[key]
	if lease == nil {
		lease = &executionLease{gate: make(chan struct{}, 1)}
		p.leases[key] = lease
	}
	lease.refs++
	p.mu.Unlock()
	drop := func() {
		p.mu.Lock()
		lease.refs--
		if lease.refs == 0 {
			delete(p.leases, key)
		}
		p.notifyLocked()
		p.mu.Unlock()
	}
	select {
	case lease.gate <- struct{}{}:
		release := func() { <-lease.gate; drop() }
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	case <-p.stopCh:
		drop()
		return nil, fmt.Errorf("container registry is closed")
	}
}

func (p *ContainerPool) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

const computerLifecycleLease = "computer-v1"

// acquire pins the computer across all phases of a request. Many callers may
// pin it simultaneously; only lifecycle transitions serialize.
func (p *ContainerPool) acquire(ctx context.Context, image string, volumes []VolumeMount, opts *RunOptions) (*ManagedContainer, func(), error) {
	release, err := p.lease(ctx, computerLifecycleLease)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	mc, err := p.getOrCreate(ctx, image, volumes, opts)
	if err != nil {
		return nil, nil, err
	}
	unpin, err := p.pinAdmitted(mc.ID, true)
	return mc, unpin, err
}

func (p *ContainerPool) acquireConfigured(ctx context.Context, onlyIfAbsent bool) (*ManagedContainer, func(), error) {
	release, err := p.lease(ctx, computerLifecycleLease)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, nil, fmt.Errorf("container registry is closed")
	}
	cfg := p.cfg
	newComputer := len(p.containers) == 0 && p.recovering == 0 && p.recoveryErr == nil
	if onlyIfAbsent {
		if p.maintenance != nil {
			p.mu.Unlock()
			return nil, nil, ErrComputerMaintenance
		}
		if !newComputer {
			p.mu.Unlock()
			return nil, nil, nil
		}
	}
	p.lifecycle++
	p.mu.Unlock()
	ctx, cancel := p.requestContext(ctx)
	defer func() {
		cancel()
		p.mu.Lock()
		p.lifecycle--
		p.notifyLocked()
		p.mu.Unlock()
	}()

	if newComputer {
		inspectCtx, inspectCancel := context.WithTimeout(ctx, cleanupTimeout)
		exists, err := computerExists(inspectCtx, p.cli, cfg.Owner)
		inspectCancel()
		if err != nil {
			return nil, nil, err
		}
		if exists {
			return nil, nil, fmt.Errorf("an unregistered computer exists; restart Agent Computer to recover it before creating a new environment")
		}
		if onlyIfAbsent {
			log.Print("[pool] event=warmup status=starting")
		}
		if cfg.OfficialImage {
			imageID, err := prepareOfficialImage(ctx, p.cli, cfg, nil)
			if err != nil {
				return nil, nil, err
			}
			ctx = context.WithValue(ctx, computerCreationImageKey{}, imageID)
		} else if cfg.AutoPull {
			pullCtx, cancel := context.WithTimeout(ctx, ComputerImagePullTimeout)
			defer cancel()
			if err := pullComputerImage(pullCtx, p.cli, cfg.Image); err != nil {
				return nil, nil, err
			}
		}
	}
	mc, err := p.getOrCreate(ctx, cfg.Image, cfg.Policy.Volumes, &cfg.Policy.Options)
	if err != nil {
		return nil, nil, err
	}
	unpin, err := p.pinAdmitted(mc.ID, true)
	return mc, unpin, err
}

func (p *ContainerPool) pin(id string) (func(), error) {
	return p.pinAdmitted(id, false)
}

// An existing lifecycle lease may hand off to a pin while admission is closed.
func (p *ContainerPool) pinAdmitted(id string, leased bool) (func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, fmt.Errorf("container registry is closed")
	}
	if !leased && p.maintenance != nil {
		return nil, ErrComputerMaintenance
	}
	for _, mc := range p.containers {
		if mc.ID == id && mc.Status == "running" {
			mc.Active++
			p.active++
			var once sync.Once
			return func() {
				once.Do(func() {
					p.mu.Lock()
					mc.Active--
					p.active--
					mc.LastUsed = time.Now()
					p.notifyLocked()
					p.mu.Unlock()
				})
			}, nil
		}
	}
	return nil, fmt.Errorf("container %s is not available", id)
}

// quarantine refuses new work without interrupting other active executions.
// It never schedules deletion; only an explicit Stop may destroy an environment.
func (p *ContainerPool) quarantine(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, mc := range p.containers {
		if mc.ID == id {
			mc.Status = "quarantined"
			p.cancelReclaimLocked(mc)
		}
	}
}

func (p *ContainerPool) cancelReclaimLocked(mc *ManagedContainer) {
	if mc.reclaimCancel != nil {
		mc.reclaimCancel()
	}
}

// operation bounds Docker I/O and registers it before shutdown can close the
// client. Reconciliation after an ambiguous mutation gets its own fresh budget.
func (p *ContainerPool) operation(parent context.Context) (context.Context, func(), error) {
	ctx, done, err := p.beginOperation(parent)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	return ctx, func() { cancel(); done() }, nil
}

func (p *ContainerPool) beginOperation(parent context.Context) (context.Context, func(), error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, nil, fmt.Errorf("container registry is closed")
	}
	p.lifecycle++
	p.mu.Unlock()
	ctx, cancel := p.requestContext(parent)
	return ctx, func() {
		cancel()
		p.mu.Lock()
		p.lifecycle--
		p.notifyLocked()
		p.mu.Unlock()
	}, nil
}

func (p *ContainerPool) requestContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(p.ctx, cancel)
	if p.ctx.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

func (p *ContainerPool) find(id string) *ManagedContainer {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, mc := range p.containers {
		if mc.ID == id {
			return mc
		}
	}
	return nil
}

// acquireID is the same wake-and-pin path for direct Exec and CopyFile callers.
func (p *ContainerPool) acquireID(ctx context.Context, id string) (func(), error) {
	mc := p.find(id)
	if mc == nil {
		return nil, fmt.Errorf("container %s not found in pool", id)
	}
	release, err := p.lease(ctx, computerLifecycleLease)
	if err != nil {
		return nil, err
	}
	defer release()
	opCtx, done, err := p.operation(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if err := p.ensureRunning(opCtx, mc, mc.policy); err != nil {
		return nil, err
	}
	if err := p.ensureComputerReady(ctx, mc); err != nil {
		return nil, err
	}
	return p.pinAdmitted(id, true)
}

// Physical reconciliation must remain possible even when execution policy changes.
func (p *ContainerPool) inspectState(ctx context.Context, id string) (string, error) {
	_, state, err := p.inspectContainer(ctx, id)
	return state, err
}

func (p *ContainerPool) inspectContainer(ctx context.Context, id string) (container.InspectResponse, string, error) {
	info, err := p.cli.ContainerInspect(ctx, id)
	if err != nil {
		return info, "", err
	}
	if info.ID != id || info.Config == nil ||
		!p.ownsContainer(id, info.Config.Labels) || info.State == nil {
		return info, "", fmt.Errorf("container %s has untrusted inspection metadata", id)
	}
	state, err := physicalComputerState(id, info.State)
	return info, state, err
}

func physicalComputerState(id string, s *container.State) (string, error) {
	if s == nil {
		return "", fmt.Errorf("container %s has no physical state", id)
	}
	if s.Dead || s.Restarting || s.OOMKilled || s.Error != "" {
		return "", fmt.Errorf("container %s is unsafe (%s)", id, s.Status)
	}
	switch {
	case s.Paused && s.Running && s.Status == "paused":
		return "frozen", nil
	case s.Running && !s.Paused && s.Status == "running":
		return "running", nil
	case !s.Running && !s.Paused && (s.Status == "exited" || s.Status == "created"):
		return "exited", nil
	default:
		return "", fmt.Errorf("container %s has unsafe state %s", id, s.Status)
	}
}

func matchesPreparedImage(info container.InspectResponse) bool {
	if info.Config == nil {
		return false
	}
	expected := info.Config.Labels[preparedImageLabel]
	return expected != "" && (info.Image == expected || (info.ImageManifestDescriptor != nil && info.ImageManifestDescriptor.Digest.String() == expected))
}

func (p *ContainerPool) validatePolicy(ctx context.Context, info container.InspectResponse, image string, requested *ContainerPolicy) error {
	validate := func(policy ContainerPolicy) error {
		network := container.NetworkMode(policy.Options.Network)
		if network.IsContainer() && info.ID != "" && info.HostConfig != nil &&
			info.HostConfig.NetworkMode.IsContainer() && network != info.HostConfig.NetworkMode {
			target, err := p.cli.ContainerInspect(ctx, network.ConnectedContainer())
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil || !fullContainerID(target.ID) {
				return policyMismatch("Options.Network")
			}
			policy.Options.Network = "container:" + target.ID
		}
		if p.cfg.OfficialImage && !matchesPreparedImage(info) {
			return policyMismatch("Image")
		}
		return policy.validate(info, image)
	}

	policy := p.cfg.Policy
	if p.cfg.Image == "" {
		if requested == nil {
			return validate(policy)
		}
		policy = *requested
	} else {
		if image != p.cfg.Image {
			return policyMismatch("Config.Image")
		}
		expectedDigest, err := policy.digest()
		if err != nil {
			return err
		}
		if info.Config == nil || info.Config.Labels[policyLabel] != expectedDigest {
			return policyMismatch("Config.Labels.agentcomputer.policy")
		}
		if requested != nil {
			requestedDigest, err := requested.digest()
			if err != nil || requestedDigest != expectedDigest {
				return policyMismatch("ContainerPolicy")
			}
		}
	}
	return validate(policy)
}

func (p *ContainerPool) reconcile(mc *ManagedContainer) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	state, err := p.inspectState(ctx, mc.ID)
	p.mu.Lock()
	defer p.mu.Unlock()
	if mc.Status == "quarantined" {
		return state, errors.Join(err, fmt.Errorf("container %s is quarantined", mc.ID))
	}
	if err != nil {
		mc.Status = "quarantined"
	} else if state == "exited" {
		// Only ensureRunning may restart an inspected, journal-free exited ID.
		mc.Status = "exited"
	} else {
		mc.Status = state
	}
	return state, err
}

// Caller holds the image lifecycle lease, but never the registry mutex over I/O.
func (p *ContainerPool) ensureRunning(ctx context.Context, mc *ManagedContainer, policy *ContainerPolicy) (retErr error) {
	began := time.Now()
	action, stage, from := "check", "availability", ""
	defer func() {
		if action == "check" && retErr == nil {
			return
		}
		p.mu.RLock()
		state := mc.Status
		p.mu.RUnlock()
		status, code := "ok", ""
		if retErr != nil {
			status, code = "failed", stage
			if errors.Is(retErr, context.Canceled) {
				status = "canceled"
			} else if errors.Is(retErr, context.DeadlineExceeded) {
				status = "timeout"
			}
		}
		log.Printf("[pool] event=resume container=%s action=%s phase=finish from=%s state=%s status=%s error=%q duration_ms=%d", mc.ID, action, from, state, status, code, time.Since(began).Milliseconds())
	}()
	p.mu.Lock()
	from = mc.Status
	p.cancelReclaimLocked(mc)
	if p.recovering != 0 || p.recoveryErr != nil {
		err := fmt.Errorf("container recovery is incomplete; refusing execution: %v", p.recoveryErr)
		p.mu.Unlock()
		return err
	}
	if mc.policyErr != nil {
		err := fmt.Errorf("container %s: %w", mc.ID, mc.policyErr)
		p.mu.Unlock()
		return err
	}
	if p.closed || !p.registeredLocked(mc) ||
		(mc.Status != "running" && mc.Status != "frozen" && mc.Status != "exited") {
		p.mu.Unlock()
		return fmt.Errorf("container %s is not available", mc.ID)
	}
	active := mc.Active
	reclaimDone, needsRecovery := mc.reclaimDone, p.recoverReclaim != nil
	p.mu.Unlock()
	stage = "reclaim_recovery"
	if needsRecovery && reclaimDone != nil {
		// An unstarted writer must not acquire its policy lock after recovery passes.
		waitCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
		select {
		case <-reclaimDone:
			cancel()
		case <-waitCtx.Done():
			err := waitCtx.Err()
			cancel()
			return fmt.Errorf("reclaim execution unresolved; refusing wake: %w", err)
		}
	}
	if err := p.recoverReclaimPolicy(ctx, mc.ID); err != nil {
		return err
	}
	stage = "execution_journal"
	if active == 0 {
		if pending, err := p.pendingRequests(mc.ID); pending || err != nil {
			p.quarantine(mc.ID)
			return fmt.Errorf("container %s has an unfinished execution journal: %v", mc.ID, err)
		}
	}
	stage = "inspect"
	info, state, err := p.inspectContainer(ctx, mc.ID)
	if err != nil {
		// Even cancellation can hide a real physical transition by the daemon.
		_, confirmErr := p.reconcile(mc)
		return errors.Join(err, confirmErr)
	}
	from = state
	stage = "policy"
	if err := p.validatePolicy(ctx, info, mc.Image, policy); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p.mu.Lock()
		mc.policyErr = err
		p.mu.Unlock()
		p.quarantine(mc.ID)
		return fmt.Errorf("container %s: %w", mc.ID, err)
	}
	stage = "availability"
	if state == "running" {
		p.mu.Lock()
		if p.closed || mc.Status == "quarantined" {
			p.mu.Unlock()
			return fmt.Errorf("container %s is not available", mc.ID)
		}
		if mc.Status != "running" || mc.languagesStarted != info.State.StartedAt {
			mc.languagesCurrent = false
		}
		mc.Status = "running"
		p.mu.Unlock()
		return ctx.Err()
	}
	if active != 0 {
		p.quarantine(mc.ID)
		return fmt.Errorf("container %s changed physical state with active requests", mc.ID)
	}
	p.mu.Lock()
	if p.closed || mc.Status == "quarantined" || ctx.Err() != nil {
		p.mu.Unlock()
		return fmt.Errorf("container %s wake cancelled: %w", mc.ID, context.Canceled)
	}
	mc.Status = "waking"
	mc.languagesCurrent = false // Even an unpause needs a fresh scan (same StartedAt).
	// Even a failed wake must not be refrozen by an idle time from before the freeze.
	mc.LastUsed = time.Now()
	if state == "frozen" {
		mc.wake = &wakeHealth{lastProbe: lastHealthProbe(info)}
	} else {
		// The entrypoint can replace an expired CA when the same container restarts.
		mc.wake, mc.caExported = nil, false
	}
	p.mu.Unlock()
	action, stage = "start", "confirm_running"
	if state == "frozen" {
		action = "unpause"
	}
	log.Printf("[pool] event=resume container=%s action=%s phase=start from=%s", mc.ID, action, from)
	if state == "frozen" {
		err = p.cli.ContainerUnpause(ctx, mc.ID)
	} else {
		p.removeComputerCA()
		err = p.cli.ContainerStart(ctx, mc.ID, client.ContainerStartOptions{})
	}
	confirmed, confirmErr := p.reconcile(mc)
	if confirmErr != nil || confirmed != "running" {
		return errors.Join(err, confirmErr, fmt.Errorf("container %s did not wake (%s)", mc.ID, confirmed))
	}
	// A lost API response is harmless when inspection confirms running, but a
	// cancelled caller must not start an execution after reconciliation.
	stage = "caller_context"
	return ctx.Err()
}

const (
	computerReadyTimeout = 120 * time.Second
	computerReadyPoll    = 250 * time.Millisecond
)

func (p *ContainerPool) ensureComputerReady(ctx context.Context, mc *ManagedContainer) (retErr error) {
	ctx, cancel := p.requestContext(ctx)
	defer cancel()
	ctx, timeoutCancel := context.WithTimeout(ctx, computerReadyTimeout)
	defer timeoutCancel()
	began, waiting, phase := time.Now(), false, "health"
	defer func() {
		if retErr != nil && ctx.Err() == nil {
			p.mu.Lock()
			if p.languageProbe != nil && p.registeredLocked(mc) {
				mc.languageReadyErr, mc.languagesCurrent = true, false
			}
			p.mu.Unlock()
		}
		var wakeErr *wakeHealthError
		if retErr != nil && !errors.As(retErr, &wakeErr) {
			retErr = fmt.Errorf("computer %s is not ready; environment retained: %w", mc.ID, retErr)
		}
		if !waiting && retErr == nil {
			return
		}
		status := "ok"
		if retErr != nil {
			status = "failed"
			if errors.Is(retErr, context.DeadlineExceeded) {
				status = "timeout"
			} else if errors.Is(retErr, context.Canceled) {
				status = "canceled"
			}
		}
		// Probe diagnostics may contain output left by previous secret-bearing executions.
		log.Printf("[pool] event=ready container=%s phase=%s status=%s duration_ms=%d", mc.ID, phase, status, time.Since(began).Milliseconds())
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		inspectCtx, inspectCancel := context.WithTimeout(ctx, cleanupTimeout)
		info, state, err := p.inspectContainer(inspectCtx, mc.ID)
		inspectCancel()
		if err != nil {
			return err
		}
		if state != "running" {
			return fmt.Errorf("container stopped running while waiting for health (%s)", state)
		}
		if info.State.Health == nil {
			return fmt.Errorf("computer image has no Docker health check")
		}
		status := info.State.Health.Status
		p.mu.Lock()
		wake := mc.wake
		if wake != nil && !lastHealthProbe(info).Equal(wake.lastProbe) {
			// Docker has probed since the unpause, so its status is current again.
			mc.wake, wake = nil, nil
		}
		verified := wake != nil && wake.verified
		p.mu.Unlock()
		if wake != nil {
			if !verified {
				waiting, phase = true, "wake_probe"
				if err := p.probeAfterWake(ctx, mc, info); err != nil {
					return err
				}
			}
			status = "healthy"
		}
		switch status {
		case "healthy":
			if phase != "wake_probe" {
				phase = "export_ca"
			}
			if err := p.exportComputerCA(ctx, mc); err != nil {
				return err
			}
			p.detectComputerLanguages(ctx, mc, info.State.StartedAt)
			return ctx.Err()
		case "starting":
			if !waiting {
				waiting = true
				log.Printf("[pool] event=ready container=%s phase=health status=waiting", mc.ID)
			}
		default:
			return fmt.Errorf("Docker health status is %q", status)
		}
		timer := time.NewTimer(computerReadyPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (p *ContainerPool) registeredLocked(want *ManagedContainer) bool {
	for _, mc := range p.containers {
		if mc == want {
			return true
		}
	}
	return false
}

const cleanupTimeout = 5 * time.Second

const (
	ownerLabel         = "agentcomputer.owner"
	strategyLabel      = "agentcomputer.strategy"
	imageLabel         = "agentcomputer.image"
	preparedImageLabel = "agentcomputer.image-id"
	roleLabel          = "agentcomputer.role"
	policyLabel        = "agentcomputer.policy"
	computerRole       = "computer-v1"
	computerKey        = "computer"
)

func fullContainerID(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, ch := range value {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func containerLabels(owner string) map[string]string {
	return map[string]string{
		"managed-by": "agentcomputer", ownerLabel: owner,
		strategyLabel: "persistent", roleLabel: computerRole,
	}
}

func ownerFilters(owner string) client.Filters {
	return make(client.Filters).
		Add("label", "managed-by=agentcomputer").
		Add("label", ownerLabel+"="+owner).
		Add("label", strategyLabel+"=persistent").
		Add("label", roleLabel+"="+computerRole)
}

func ownedContainer(labels map[string]string, owner string) bool {
	// Never trust a daemon or proxy to have honored the requested filters. The
	// role label deliberately excludes pre-singleton persistent containers.
	return owner != "" && labels["managed-by"] == "agentcomputer" &&
		labels[ownerLabel] == owner && labels[strategyLabel] == "persistent" &&
		labels[roleLabel] == computerRole
}

func (p *ContainerPool) containerOwner(string) string {
	return p.cfg.Owner
}

// computerExists reports whether this instance already owns a computer, so
// startup can tell a first boot from a restart that must not change the
// container policy of a computer it is about to recover.
func computerExists(ctx context.Context, cli dockerAPI, owner string) (bool, error) {
	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: ownerFilters(owner)})
	if err != nil {
		return false, fmt.Errorf("list existing computer: %w", err)
	}
	for _, candidate := range listed {
		if ownedContainer(candidate.Labels, owner) {
			return true, nil
		}
	}
	return false, nil
}
func (p *ContainerPool) ownsContainer(_ string, labels map[string]string) bool {
	return ownedContainer(labels, p.cfg.Owner)
}

func (p *ContainerPool) contains(id string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, mc := range p.containers {
		if mc.ID == id {
			return true
		}
	}
	return false
}

func removeContainer(cli dockerAPI, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	err := cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

// retire is explicit destruction, not an idle/shutdown reaper.
func (p *ContainerPool) retire(id string) error {
	return p.Stop(context.Background(), id)
}

// removeLocked requires the image lease. Force removal also handles frozen
// containers without risking a failed graceful stop leaving them behind.
func (p *ContainerPool) removeLocked(mc *ManagedContainer) error {
	p.quarantine(mc.ID)
	err := removeContainer(p.cli, mc.ID)
	if err != nil {
		return err
	}
	p.forgetRemoved(mc)
	return nil
}

// Caller excludes new pins while forgetting an already destroyed ID.
func (p *ContainerPool) forgetRemoved(mc *ManagedContainer) {
	if journalErr := p.removeJournal(mc.ID); journalErr != nil {
		log.Printf("[pool] remove execution journal %s: %v", mc.ID, journalErr)
	}
	p.mu.Lock()
	for key, existing := range p.containers {
		if existing == mc {
			delete(p.containers, key)
		}
	}
	p.notifyLocked()
	p.mu.Unlock()
}

func NewContainerPool(cli dockerAPI, cfg PoolConfig) *ContainerPool {
	if cfg.Owner == "" {
		cfg.Owner = rand.Text()
	}
	cfg.Policy = cloneComputerPolicy(cfg.Policy)

	ctx, cancel := context.WithCancel(context.Background())
	p := &ContainerPool{
		cli:         cli,
		containers:  make(map[string]*ManagedContainer),
		cfg:         cfg,
		stopCh:      make(chan struct{}),
		scannerDone: make(chan struct{}),
		changed:     make(chan struct{}),
		ctx:         ctx,
		cancel:      cancel,
	}
	go p.cleanupLoop()
	return p
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	copy := make(map[string]string, len(values))
	for key, value := range values {
		copy[key] = value
	}
	return copy
}

func (p *ContainerPool) RecoverExisting(ctx context.Context) (resultErr error) {
	release, err := p.lease(ctx, computerLifecycleLease)
	if err != nil {
		return err
	}
	defer release()
	ctx, done, err := p.operation(ctx)
	if err != nil {
		return err
	}
	defer done()
	p.mu.Lock()
	p.recovering++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.recovering--
		p.recoveryErr = resultErr
		p.mu.Unlock()
	}()

	containers, err := p.recoveryCandidates(ctx)
	if err != nil {
		return err
	}
	conflict := len(containers) > 1
	for index, c := range containers {
		image := c.Image
		if configured := c.Labels[imageLabel]; configured != "" {
			image = configured
		}
		mc := &ManagedContainer{
			ID: c.ID, Image: image, Status: "quarantined",
			CreatedAt: time.Unix(c.Created, 0), LastUsed: time.Now(),
		}
		var info container.InspectResponse
		var state string
		var inspectErr error
		if !conflict {
			inspectErr = p.recoverReclaimPolicy(ctx, c.ID)
			resultErr = errors.Join(resultErr, inspectErr)
		}
		if inspectErr == nil {
			info, state, inspectErr = p.inspectContainer(ctx, c.ID)
		}
		pending, journalErr := p.pendingRequests(c.ID)
		if inspectErr == nil && !conflict && !pending && journalErr == nil {
			mc.policyErr = p.validatePolicy(ctx, info, image, nil)
			if mc.policyErr == nil {
				mc.Status = state
			}
		}
		if mc.Status == "quarantined" {
			log.Printf("[pool] event=recover container=%s state=quarantined journal_pending=%t journal_failed=%t inspect_failed=%t policy_error=%q selection_required=%t", c.ID, pending, journalErr != nil, inspectErr != nil, fmt.Sprint(mc.policyErr), conflict)
		}
		p.mu.Lock()
		key := computerKey
		if index > 0 || p.containers[key] != nil {
			key = "conflict:" + c.ID
		}
		p.containers[key] = mc
		p.mu.Unlock()
	}
	if conflict {
		return fmt.Errorf("multiple %s containers found for owner %s; all candidates quarantined", computerRole, p.cfg.Owner)
	}
	return resultErr
}

func (p *ContainerPool) recoveryCandidates(ctx context.Context) ([]container.Summary, error) {
	listed, err := p.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: ownerFilters(p.cfg.Owner)})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}
	result := make([]container.Summary, 0, len(listed))
	for _, c := range listed {
		if ownedContainer(c.Labels, p.cfg.Owner) {
			result = append(result, c)
		}
	}
	return result, nil
}

func (p *ContainerPool) GetOrCreate(ctx context.Context, image string, volumes []VolumeMount, opts *RunOptions) (*ManagedContainer, error) {
	release, err := p.lease(ctx, computerLifecycleLease)
	if err != nil {
		return nil, err
	}
	defer release()
	return p.getOrCreate(ctx, image, volumes, opts)
}

// Caller holds the singleton computer lifecycle lease. Executions themselves
// remain concurrent once the computer is ready and pinned.
func (p *ContainerPool) getOrCreate(ctx context.Context, image string, volumes []VolumeMount, opts *RunOptions) (*ManagedContainer, error) {
	opCtx, done, err := p.operation(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	mc, err := p.getOrCreateRunning(opCtx, image, volumes, opts)
	if err != nil {
		return nil, err
	}
	if err := p.ensureComputerReady(ctx, mc); err != nil {
		return nil, err
	}
	return mc, nil
}

func (p *ContainerPool) getOrCreateRunning(ctx context.Context, image string, volumes []VolumeMount, opts *RunOptions) (*ManagedContainer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	requested := ContainerPolicy{Volumes: slices.Clone(volumes)}
	if opts != nil {
		requested.Options = *opts
		requested.Options.Env = cloneStringMap(opts.Env)
		requested.Options.Ports = slices.Clone(opts.Ports)
	}

	p.mu.Lock()
	// Direct pool tests may omit the fixed image; production runners always set
	// it at construction. Even in this compatibility case the first identity is
	// permanent and a second image can never create another environment.
	if p.cfg.Image == "" {
		p.cfg.Image = image
		p.cfg.Policy = requested
	}
	configuredImage, officialImage, configuredPolicy := p.cfg.Image, p.cfg.OfficialImage, p.cfg.Policy
	mc := p.containers[computerKey]
	if mc == nil {
		for _, existing := range p.containers {
			mc = existing
			break
		}
	}
	p.mu.Unlock()
	if image != configuredImage {
		return nil, policyMismatch("Config.Image")
	}
	requestedDigest, err := requested.digest()
	if err != nil {
		return nil, err
	}
	configuredDigest, err := configuredPolicy.digest()
	if err != nil {
		return nil, err
	}
	if requestedDigest != configuredDigest {
		return nil, policyMismatch("ContainerPolicy")
	}
	if mc != nil {
		if err := p.ensureRunning(ctx, mc, &requested); err != nil {
			return nil, err
		}
		return mc, nil
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, fmt.Errorf("container registry is closed")
	}
	if p.recovering != 0 || p.recoveryErr != nil || len(p.containers) != 0 {
		err := fmt.Errorf("computer recovery is incomplete; refusing to create a replacement: %v", p.recoveryErr)
		p.mu.Unlock()
		return nil, err
	}
	p.creating++
	p.mu.Unlock()
	registered := false
	defer func() {
		p.mu.Lock()
		if !registered {
			p.creating--
		}
		p.notifyLocked()
		p.mu.Unlock()
	}()

	labels := containerLabels(p.cfg.Owner)
	labels[imageLabel] = configuredImage
	labels[policyLabel] = configuredDigest
	p.mu.Lock()
	resolved := p.cfg.memoryResolution
	p.cfg.memoryResolution = nil
	p.mu.Unlock()
	if resolved == nil {
		resolved, err = resolveCreationResources(ctx, p.cli, configuredPolicy.Options)
		if err != nil {
			return nil, err
		}
	}
	creationOptions, err := creationResourceOptions(configuredPolicy.Options, resolved, labels)
	if err != nil {
		return nil, err
	}
	var platform *ocispec.Platform
	if officialImage {
		preparedID, _ := ctx.Value(computerCreationImageKey{}).(string)
		if preparedID == "" {
			return nil, errors.New("the official image has not been prepared")
		}
		labels[preparedImageLabel] = preparedID
		platform = &officialImagePlatform
	}
	containerCfg := buildContainerConfig(configuredImage, labels, &creationOptions)
	resp, err := p.cli.ContainerCreate(ctx, containerCfg, buildHostConfig(configuredPolicy.Volumes, &creationOptions), nil, platform, p.cfg.ContainerName)
	if err != nil {
		return nil, fmt.Errorf("failed to create computer container: %w", err)
	}
	mc = &ManagedContainer{
		ID: resp.ID, Image: configuredImage, Status: "starting", policy: &configuredPolicy,
		CreatedAt: time.Now(), LastUsed: time.Now(),
	}
	// The returned ID becomes the sole computer before Start. Any later failure
	// keeps it visible for same-ID reconciliation instead of creating a substitute.
	p.mu.Lock()
	p.containers[computerKey] = mc
	p.creating--
	registered = true
	p.mu.Unlock()
	if officialImage {
		info, err := p.cli.ContainerInspect(ctx, mc.ID)
		if err == nil && !matchesPreparedImage(info) {
			err = policyMismatch("Image")
		}
		if err != nil {
			p.mu.Lock()
			mc.Status = "exited"
			p.mu.Unlock()
			return nil, fmt.Errorf("verify image of new Computer %s before starting: %w", mc.ID, err)
		}
	}
	if err := p.recoverReclaimPolicy(ctx, mc.ID); err != nil {
		p.mu.Lock()
		mc.Status = "exited"
		p.mu.Unlock()
		return nil, err
	}
	startErr := p.cli.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{})
	state, inspectErr := p.reconcile(mc)
	if startErr == nil && inspectErr == nil && state == "running" {
		info, _, policyInspectErr := p.inspectContainer(ctx, mc.ID)
		inspectErr = policyInspectErr
		if inspectErr == nil {
			inspectErr = p.validatePolicy(ctx, info, configuredImage, &configuredPolicy)
		}
	}
	if startErr != nil || inspectErr != nil || state != "running" {
		return nil, fmt.Errorf("failed to start computer container %s; environment retained: %w", resp.ID, errors.Join(startErr, inspectErr, fmt.Errorf("physical state: %s", state)))
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("computer creation completed after caller cancellation; environment retained: %w", ctx.Err())
	}
	log.Printf("[pool] created computer container %s (image: %s)", resp.ID, configuredImage)
	// Any copy on disk belongs to a computer that no longer exists.
	p.removeComputerCA()
	return mc, nil
}

func (p *ContainerPool) Exec(ctx context.Context, containerID string, cmd []string) (stdout, stderr string, exitCode int, err error) {
	return p.execRequest(ctx, containerID, execsupervisor.Request{Args: cmd})
}

func (p *ContainerPool) CopyFile(ctx context.Context, containerID string, content []byte, destPath string) error {
	release, err := p.acquireID(ctx, containerID)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := p.requestContext(ctx)
	defer cancel()
	ctx, timeoutCancel := context.WithTimeout(ctx, cleanupTimeout)
	defer timeoutCancel()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Name: filepath.Base(destPath),
		Mode: 0644,
		Size: int64(len(content)),
	}); err != nil {
		return fmt.Errorf("tar header write failed: %w", err)
	}
	if _, err := tw.Write(content); err != nil {
		return fmt.Errorf("tar content write failed: %w", err)
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("tar close failed: %w", err)
	}

	return p.cli.CopyToContainer(ctx, containerID, filepath.Dir(destPath), &buf, client.CopyToContainerOptions{})
}

func (p *ContainerPool) setBeforeFreeze(hook func(context.Context) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.beforeFreeze = hook
}

func (p *ContainerPool) setFreezeRollback(hook func(context.Context) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.freezeRollback = hook
}

func (p *ContainerPool) setAfterDestroy(hook func(context.Context) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.afterDestroy = hook
}

func (p *ContainerPool) running() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	mc := p.containers[computerKey]
	return mc != nil && mc.Status == "running"
}

func (p *ContainerPool) List() []ContainerInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var result []ContainerInfo
	for _, mc := range p.containers {
		var reclaimed *reclaim.Result
		if mc.reclaimResult != nil {
			copy := *mc.reclaimResult
			reclaimed = &copy
		}
		result = append(result, ContainerInfo{
			ID:        mc.ID,
			Image:     mc.Image,
			Status:    mc.Status,
			CreatedAt: mc.CreatedAt,
			LastUsed:  mc.LastUsed,
			Active:    mc.Active,
			Reclaim:   reclaimed,
		})
	}
	return result
}

func (p *ContainerPool) Stop(ctx context.Context, id string) error {
	mc := p.find(id)
	if mc == nil {
		return fmt.Errorf("container %s not found in pool", id)
	}
	release, err := p.lease(ctx, computerLifecycleLease)
	if err != nil {
		return err
	}
	defer release()
	ctx, done, err := p.operation(ctx)
	if err != nil {
		return err
	}
	defer done()
	if !p.contains(id) {
		return nil // An earlier explicit Stop won the lease.
	}
	// Strictly revalidate ownership even for quarantined/unsafe environments.
	info, err := p.cli.ContainerInspect(ctx, id)
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	if err == nil && (info.ID != id || info.Config == nil || !p.ownsContainer(id, info.Config.Labels)) {
		return fmt.Errorf("refusing to destroy unowned container %s", id)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	p.mu.Lock()
	if mc.Active > 0 {
		active := mc.Active
		p.mu.Unlock()
		return fmt.Errorf("%w (container %s, active tasks: %d)", ErrContainerBusy, id, active)
	}
	// Check and quarantine atomically so a new pin cannot race destruction.
	mc.Status = "quarantined"
	p.cancelReclaimLocked(mc)
	p.mu.Unlock()
	var stopErr error
	// Paused containers cannot be gracefully stopped. Force-remove directly;
	// explicit destruction does not need to wake user processes first.
	if err == nil && info.State != nil && !info.State.Paused {
		stopErr = p.cli.ContainerStop(ctx, id, client.ContainerStopOptions{})
	}
	if removeErr := p.removeLocked(mc); removeErr != nil {
		return errors.Join(stopErr, removeErr)
	}
	p.afterComputerDestroyed(id)
	return nil
}

func (p *ContainerPool) afterComputerDestroyed(id string) {
	p.removeComputerCA()
	p.mu.RLock()
	afterDestroy := p.afterDestroy
	p.mu.RUnlock()
	if afterDestroy != nil {
		// Still under the lifecycle lease: no new computer can be registered
		// before dependents have forgotten the destroyed one.
		hookCtx, cancel := context.WithTimeout(p.ctx, cleanupTimeout)
		defer cancel()
		if err := afterDestroy(hookCtx); err != nil {
			log.Printf("[pool] event=destroy container=%s phase=after_destroy status=failed error=%q", id, err)
		}
	}
}

func (p *ContainerPool) Shutdown(ctx context.Context) {
	p.shutdownMu.Lock()
	defer p.shutdownMu.Unlock()
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		close(p.stopCh)
		p.cancel()
		for _, mc := range p.containers {
			p.cancelReclaimLocked(mc)
		}
		p.notifyLocked()
		p.mu.Unlock()
	})
	// Control EOF cancels supervised requests, not their persistent environment.
	// Reclaim helpers are cancelled but never awaited: kernel reclaim may stall.
	waitCtx, cancel := context.WithTimeout(ctx, 2*cleanupTimeout)
	defer cancel()
	for {
		p.mu.RLock()
		active := p.lifecycle + p.active
		changed := p.changed
		p.mu.RUnlock()
		if active == 0 || waitCtx.Err() != nil {
			break
		}
		select {
		case <-changed:
		case <-waitCtx.Done():
		}
	}
	select {
	case <-p.scannerDone:
	case <-waitCtx.Done():
	}
	// Preserve all registered IDs and unfinished journals for recovery.
}

func (p *ContainerPool) cleanupLoop() {
	defer close(p.scannerDone)
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.cleanup()
		}
	}
}

func (p *ContainerPool) cleanup() {
	p.mu.RLock()
	var idle []*ManagedContainer
	if !p.closed && p.maintenance == nil && p.cfg.IdleTimeout > 0 {
		for _, mc := range p.containers {
			if mc.Active == 0 && mc.Status == "running" && time.Since(mc.LastUsed) > p.cfg.IdleTimeout && p.leases[computerLifecycleLease] == nil {
				idle = append(idle, mc)
			}
		}
	}
	p.mu.RUnlock()
	for _, mc := range idle {
		_ = p.freeze(mc)
	}
}

func (p *ContainerPool) freeze(mc *ManagedContainer) (retErr error) {
	began := time.Now()
	stage := "lease"
	logFailure := func(err error) {
		if err == nil {
			return
		}
		p.mu.RLock()
		state := mc.Status
		p.mu.RUnlock()
		status := "failed"
		if errors.Is(err, context.Canceled) {
			status = "canceled"
		} else if errors.Is(err, context.DeadlineExceeded) {
			status = "timeout"
		}
		log.Printf("[pool] event=freeze container=%s phase=finish state=%s status=%s error=%q duration_ms=%d", mc.ID, state, status, stage, time.Since(began).Milliseconds())
	}
	ctx, cancel := context.WithTimeout(p.ctx, cleanupTimeout)
	defer cancel()
	release, err := p.lease(ctx, computerLifecycleLease)
	if err != nil {
		logFailure(err)
		return err
	}
	defer release()
	stage = "availability"
	ctx, done, err := p.operation(ctx)
	if err != nil {
		logFailure(err)
		return err
	}
	defer done()
	defer func() { logFailure(retErr) }()
	p.mu.Lock()
	if p.closed || p.cfg.IdleTimeout <= 0 || !p.registeredLocked(mc) || mc.Active != 0 || mc.Status != "running" || time.Since(mc.LastUsed) <= p.cfg.IdleTimeout {
		p.mu.Unlock()
		return nil
	}
	// Block raw pins before any filesystem or Docker I/O.
	mc.Status = "freezing"
	idle := time.Since(mc.LastUsed)
	beforeFreeze := p.beforeFreeze
	freezeRollback := p.freezeRollback
	p.mu.Unlock()
	rollbackNeeded := false
	defer func() {
		if retErr == nil || !rollbackNeeded || freezeRollback == nil {
			return
		}
		p.mu.RLock()
		running := p.registeredLocked(mc) && mc.Status == "running"
		p.mu.RUnlock()
		if !running {
			return
		}
		rollbackCtx, rollbackCancel := context.WithTimeout(p.ctx, cleanupTimeout)
		defer rollbackCancel()
		if err := freezeRollback(rollbackCtx); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("restore services after failed freeze: %w", err))
		}
	}()
	log.Printf("[pool] event=freeze container=%s phase=start idle_seconds=%.0f", mc.ID, idle.Seconds())
	if beforeFreeze != nil {
		rollbackNeeded = true
		stage = "before_freeze"
		if err := beforeFreeze(ctx); err != nil {
			p.mu.Lock()
			if mc.Status == "freezing" {
				mc.Status = "running"
			}
			p.mu.Unlock()
			return err
		}
	}
	stage = "execution_journal"
	if pending, err := p.pendingRequests(mc.ID); pending || err != nil {
		p.quarantine(mc.ID)
		return fmt.Errorf("container %s has an unfinished execution journal: %v", mc.ID, err)
	}
	stage = "inspect"
	state, err := p.inspectState(ctx, mc.ID)
	if err != nil {
		_, confirmErr := p.reconcile(mc)
		return errors.Join(err, confirmErr)
	}
	if state == "exited" {
		confirmed, err := p.reconcile(mc)
		if err == nil {
			log.Printf("[pool] event=freeze container=%s phase=finish state=%s status=skipped error=%q duration_ms=%d", mc.ID, confirmed, "container_exited", time.Since(began).Milliseconds())
		}
		return err // Safe stopped IDs are retained for a later same-ID Start.
	}
	stage = "confirm_frozen"
	if state == "running" {
		// Shutdown cancels this bounded context before waiting for lifecycle I/O.
		// Never enqueue a fresh pause after that cancellation.
		if ctx.Err() != nil {
			_, confirmErr := p.reconcile(mc)
			return errors.Join(ctx.Err(), confirmErr)
		}
		err = p.cli.ContainerPause(ctx, mc.ID)
	}
	confirmed, confirmErr := p.reconcile(mc)
	if confirmErr != nil || confirmed != "frozen" {
		return errors.Join(err, confirmErr, fmt.Errorf("container %s did not freeze (%s)", mc.ID, confirmed))
	}
	log.Printf("[pool] event=freeze container=%s phase=finish state=frozen status=ok duration_ms=%d", mc.ID, time.Since(began).Milliseconds())
	p.mu.Lock()
	if !p.closed && mc.Status == "frozen" {
		p.startReclaimLocked(mc)
	}
	p.mu.Unlock()
	return nil
}

func waitReclaimRecovery(ctx context.Context, job *reclaim.Job) error {
	if job == nil || job.Result == nil || job.Done == nil {
		return errors.New("reclaim recovery unavailable; refusing execution")
	}
	var result reclaim.Result
	select {
	case r, ok := <-job.Result:
		if !ok {
			return errors.New("reclaim recovery returned no result; refusing execution")
		}
		result = r
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-job.Done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if (result.Status != "ok" && result.Status != "skipped") || result.Error != "" || !result.PolicyRestored {
		return fmt.Errorf("reclaim recovery unresolved; refusing execution (status=%s policy_restored=%t error=%s)", result.Status, result.PolicyRestored, result.Error)
	}
	return nil
}

func (p *ContainerPool) recoverReclaimPolicy(parent context.Context, id string) error {
	p.mu.Lock()
	run, owner := p.recoverReclaim, p.containerOwner(id)
	if run == nil {
		p.mu.Unlock()
		return parent.Err()
	}
	p.reclaims++
	p.notifyLocked()
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, cleanupTimeout)
	defer cancel()
	job := run(ctx, id, owner)
	go func() {
		if job != nil {
			<-job.Done
		}
		p.mu.Lock()
		p.reclaims--
		p.notifyLocked()
		p.mu.Unlock()
	}()
	return waitReclaimRecovery(ctx, job)
}

// Register cancellation before scheduling so wake can cancel unstarted jobs.
func (p *ContainerPool) startReclaimLocked(mc *ManagedContainer) {
	p.cancelReclaimLocked(mc)
	mc.reclaimEpoch++
	mc.reclaimJob = nil
	if p.reclaim == nil {
		mc.reclaimCancel, mc.reclaimDone = nil, nil
		return
	}
	completed := make(chan struct{})
	mc.reclaimDone = completed
	ctx, cancel := context.WithCancel(p.ctx)
	mc.reclaimCancel = cancel
	epoch, run, owner := mc.reclaimEpoch, p.reclaim, p.containerOwner(mc.ID)
	p.reclaims++
	go func() {
		var job *reclaim.Job
		defer func() {
			if job != nil {
				<-job.Done
			}
			cancel()
			p.mu.Lock()
			if mc.reclaimEpoch == epoch {
				mc.reclaimJob, mc.reclaimCancel, mc.reclaimDone = nil, nil, nil
			}
			close(completed)
			p.reclaims--
			p.notifyLocked()
			p.mu.Unlock()
		}()
		p.mu.Lock()
		if ctx.Err() != nil || mc.reclaimEpoch != epoch || mc.Status != "frozen" || !p.registeredLocked(mc) {
			status := "skipped"
			if ctx.Err() != nil {
				status = "canceled"
			}
			p.notifyLocked()
			p.mu.Unlock()
			log.Printf("[pool] event=reclaim container=%s epoch=%d phase=finish status=%s reason=before_start published=false", mc.ID, epoch, status)
			return
		}
		p.mu.Unlock()
		log.Printf("[pool] event=reclaim container=%s epoch=%d phase=start", mc.ID, epoch)
		job = run(ctx, mc.ID, owner)
		p.mu.Lock()
		if mc.reclaimEpoch == epoch {
			mc.reclaimJob = job
		}
		p.mu.Unlock()
		result := reclaim.Result{Status: "failed", Error: "invalid_helper_result"}
		if job != nil && job.Result != nil {
			if r, ok := <-job.Result; ok {
				result = r
			}
		}
		p.mu.Lock()
		canceled, superseded := ctx.Err() != nil, mc.reclaimEpoch != epoch
		published := !superseded && !canceled && mc.Status == "frozen" && p.registeredLocked(mc)
		if published {
			mc.reclaimResult = &result
		}
		p.notifyLocked()
		p.mu.Unlock()
		memory := ""
		if result.CountersValid {
			memory = fmt.Sprintf(" memory_before_bytes=%d memory_after_bytes=%d memory_reclaimed_bytes=%d", result.BeforeBytes, result.AfterBytes, result.ReclaimedBytes)
		}
		log.Printf("[pool] event=reclaim container=%s epoch=%d phase=finish status=%s method=%q counters_valid=%t policy_restored=%t errno=%d error=%q duration_ms=%d published=%t canceled=%t superseded=%t%s", mc.ID, epoch, result.Status, result.Method, result.CountersValid, result.PolicyRestored, result.Errno, result.Error, result.DurationMS, published, canceled, superseded, memory)
	}()
}

func parseMemory(mem string) (int64, error) {
	if len(mem) == 0 {
		return 0, fmt.Errorf("empty memory string")
	}
	suffix := mem[len(mem)-1]
	numStr := mem[:len(mem)-1]
	var multiplier int64
	switch suffix {
	case 'k', 'K':
		multiplier = 1024
	case 'm', 'M':
		multiplier = 1024 * 1024
	case 'g', 'G':
		multiplier = 1024 * 1024 * 1024
	default:
		numStr = mem
		multiplier = 1
	}
	var num int64
	if _, err := fmt.Sscanf(numStr, "%d", &num); err != nil {
		return 0, fmt.Errorf("invalid memory format: %s", mem)
	}
	return num * multiplier, nil
}

func parseCPUs(cpus string) (int64, error) {
	var val float64
	if _, err := fmt.Sscanf(cpus, "%f", &val); err != nil {
		return 0, fmt.Errorf("invalid cpus format: %s", cpus)
	}
	return int64(val * 1e9), nil
}
