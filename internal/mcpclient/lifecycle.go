package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os/exec"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"agentcomputer/internal/config"

	"github.com/mark3labs/mcp-go/client"
)

const DefaultDrainTimeout = 30 * time.Second

var errAdmissionClosed = errors.New("MCP server admission is closed")

// ErrLifecycleBusy means a mode change could not capture all affected services.
// No mode or service change has been made; the caller can retry.
var ErrLifecycleBusy = errors.New("MCP service lifecycle is busy")

// ErrReconnectChanged means the reviewed definition/admission stopped being
// current before an installed reconnect acquired the service gate.
var ErrReconnectChanged = errors.New("MCP reconnect target changed")
var ErrDrainTimeout = errors.New("MCP service drain budget exhausted")

// serviceLifetime is stable even after deletion. gate serializes updates of one
// service, not calls or other services. mu protects every field except gate.
type serviceLifetime struct {
	gate                                                          chan struct{}
	generation, epoch, catalog                                    uint64
	admission, applicable, updating, draining, deleted, suspended bool
	active                                                        int
	zero                                                          chan struct{}
	connecting                                                    bool
	cancelAttempt                                                 context.CancelFunc
	reclaimPending, retiring                                      bool
	publicationPending, activationPending, policyPending          bool
	closeErr                                                      error
	deferredCleanup                                               *deferredCleanup
	stale                                                         *client.Client
	wakeForDial                                                   bool // one explicitly requested managed reconnect
}

// RuntimeStatus includes deleted tombstones, unlike the configuration list.
// Generation identifies the effective definition/admission policy; connection
// tickets change only for lifecycle changes, not timeout hot updates.
type RuntimeStatus struct {
	Name           string
	Generation     uint64
	Active         int
	AdmissionOpen  bool
	Applicable     bool
	Draining       bool
	Deleted        bool
	Connecting     bool
	Reclaimed      bool
	ReclaimPending bool
	CloseError     string
	State          ServerState
}

// ApplyResult reports independently persistable units. DefinitionApplied is
// false after an aborted replacement, but true for disabled/deleted definitions
// even when their old connection is still draining. Reclaimed means local
// transport/process ownership has been released, not remote business rollback.
type ApplyResult struct {
	RuntimeStatus
	DefinitionApplied bool
	AdmissionApplied  bool
	PolicyApplied     bool
	Activate          func() // Opens the staged generation after its durable checkpoint.
}

type ServerPreview struct {
	RuntimeStatus
	RequiresDrain       bool
	Reconnect           bool
	TargetAdmissionOpen bool
	Delete              bool
}

func cloneDefinition(cfg config.MCPServerCfg) config.MCPServerCfg {
	if cfg.Enabled != nil {
		value := *cfg.Enabled
		cfg.Enabled = &value
	}
	if cfg.Args != nil {
		cfg.Args = append([]string{}, cfg.Args...)
	}
	if cfg.Modes != nil {
		cfg.Modes = append(config.MCPModes{}, cfg.Modes...)
	}
	if cfg.Env != nil {
		env := make(map[string]string, len(cfg.Env))
		for key, value := range cfg.Env {
			env[key] = value
		}
		cfg.Env = env
	}
	return cfg
}

func sameConnection(a, b config.MCPServerCfg) bool {
	return a.Transport == b.Transport && a.Command == b.Command && a.URL == b.URL &&
		a.BearerTokenFile == b.BearerTokenFile && reflect.DeepEqual(a.Args, b.Args) && reflect.DeepEqual(a.Env, b.Env)
}

func (m *MCPClientManager) lifetimeLocked(name string) *serviceLifetime {
	life := m.lifetimes[name]
	if life == nil {
		zero := make(chan struct{})
		close(zero)
		cfg, known := m.configs[name]
		applicable := !known || cfg.AppliesToMode(m.mode)
		life = &serviceLifetime{gate: make(chan struct{}, 1), generation: 1, epoch: 1, catalog: 1,
			zero: zero, admission: !known || cfg.IsEnabled() && applicable, applicable: applicable}
		life.gate <- struct{}{}
		m.lifetimes[name] = life
	}
	return life
}

func (m *MCPClientManager) startSupervisorLocked(name string) *supervisor {
	if s := m.supervisors[name]; s != nil {
		return s
	}
	ctx, cancel := context.WithCancel(m.runCtx)
	s := &supervisor{name: name, m: m, ctx: ctx, stop: cancel,
		cmds: make(chan supervisorCmd, 4), controls: make(chan controlRequest),
		kick: make(chan struct{}, 1), refresh: make(chan struct{}, 1), prepare: make(chan prepareRequest)}
	m.supervisors[name] = s
	m.supWG.Add(1)
	go func() { defer m.supWG.Done(); s.run(ctx) }()
	return s
}

func (m *MCPClientManager) canAdmitLocked(name string, life *serviceLifetime) bool {
	cfg, known := m.configs[name]
	return !m.closed && life.admission && !life.updating && !life.deleted && !life.activationPending &&
		!errors.Is(life.closeErr, errStdioExitUnverified) &&
		(known && cfg.AppliesToMode(m.mode) || !known && m.clients[name] != nil)
}

func (m *MCPClientManager) runtimeLocked(name string, life *serviceLifetime) RuntimeStatus {
	state := StateDisconnected
	if st := m.states[name]; st != nil {
		state = st.state
	}
	pending := life.reclaimPending || life.retiring || life.closeErr != nil
	var closeError string
	if life.closeErr != nil {
		closeError = life.closeErr.Error()
	}
	reclaimed := m.clients[name] == nil && life.active == 0 && !life.connecting &&
		!life.updating && !life.draining && !life.publicationPending && !pending
	return RuntimeStatus{Name: name, Generation: life.generation, Active: life.active,
		AdmissionOpen: m.canAdmitLocked(name, life), Applicable: life.applicable,
		Draining: life.draining, Deleted: life.deleted, Connecting: life.connecting,
		Reclaimed: reclaimed, ReclaimPending: pending, CloseError: closeError, State: state}
}

// StartupCleanupVerified checks for local transport absence before the new
// manager is exposed to callers. previousTransport must come from the last
// effective definition, not Desired or the deny overlay. A prior HTTP client's
// local transport cannot outlive Agent Computer; its upstream session or work may.
func (m *MCPClientManager) StartupCleanupVerified(name, previousTransport string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return previousTransport == "streamable-http" && m.startupDeniedLocked(name)
}

// StdioRetirementEvidence identifies a single process group in one Linux boot
// and PID namespace. It is an internal journal value, not an operation DTO.
type StdioRetirementEvidence struct {
	BootID, PIDNamespace string
	PGID                 int
}

var linuxBootID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (e StdioRetirementEvidence) Valid() bool {
	if e.PGID <= 1 || e.PGID >= 1<<22 || !linuxBootID.MatchString(e.BootID) || e.BootID == "00000000-0000-0000-0000-000000000000" {
		return false
	}
	inode, tick, ok := strings.Cut(e.PIDNamespace, ":")
	ino, errInode := strconv.ParseUint(inode, 10, 32)
	start, errTick := strconv.ParseUint(tick, 10, 64)
	return ok && errInode == nil && errTick == nil && ino > 0 &&
		inode == strconv.FormatUint(ino, 10) && tick == strconv.FormatUint(start, 10)
}

// StartupStdioCleanupVerified requires both the startup deny overlay and
// read-only proof that the process group captured by the prior manager is absent.
func (m *MCPClientManager) StartupStdioCleanupVerified(name string, evidence StdioRetirementEvidence) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.startupDeniedLocked(name) && startupStdioGroupAbsent(evidence)
}

func (m *MCPClientManager) startupDeniedLocked(name string) bool {
	if m.closed || m.runCtx == nil || m.runCtx.Err() != nil {
		return false
	}
	if life := m.lifetimes[name]; life != nil {
		return life.generation == 1 && !life.admission && m.runtimeLocked(name, life).Reclaimed
	}
	_, configured := m.configs[name]
	return !configured && m.clients[name] == nil && m.supervisors[name] == nil
}

// HasOnlyHTTPTransport reports whether the live definition is known HTTP,
// with no stdio handle or unresolved stdio retirement. Settings checks this
// while serializing definition changes, before journaling a permanent denial.
func (m *MCPClientManager) HasOnlyHTTPTransport(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cfg, known := m.configs[name]
	life := m.lifetimes[name]
	wrapper := m.clients[name]
	return known && cfg.Transport == "streamable-http" && life != nil &&
		!errors.Is(life.closeErr, errStdioExitUnverified) && (wrapper == nil || wrapper.cmd == nil)
}

func (m *MCPClientManager) PendingRetirements() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var names []string
	for name, life := range m.lifetimes {
		status := m.runtimeLocked(name, life)
		if (!status.AdmissionOpen || status.ReclaimPending) && !status.Reclaimed {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func (m *MCPClientManager) RuntimeStatus(name string) (RuntimeStatus, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	life := m.lifetimes[name]
	if life == nil {
		return RuntimeStatus{}, false
	}
	return m.runtimeLocked(name, life), true
}

// Count returns active service references, for selected names or all services.
// It includes Computer acquisition, connection preparation, calls and cleanup.
func (m *MCPClientManager) Count(names ...string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	if len(names) == 0 {
		for _, life := range m.lifetimes {
			count += life.active
		}
		return count
	}
	seen := make(map[string]bool)
	for _, name := range names {
		if life := m.lifetimes[name]; life != nil && !seen[name] {
			count += life.active
			seen[name] = true
		}
	}
	return count
}

func (m *MCPClientManager) Preview(name string, cfg *config.MCPServerCfg) (ServerPreview, error) {
	if name == "" {
		return ServerPreview{}, fmt.Errorf("MCP server name is empty")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return ServerPreview{}, errManagerClosed
	}
	old, known := m.configs[name]
	p := ServerPreview{Delete: cfg == nil}
	if life := m.lifetimes[name]; life != nil {
		p.RuntimeStatus = m.runtimeLocked(name, life)
	} else {
		p.Name = name
		p.Reclaimed = true
	}
	if cfg != nil {
		p.TargetAdmissionOpen = cfg.IsEnabled() && cfg.AppliesToMode(m.mode)
		p.Reconnect = p.TargetAdmissionOpen && (!known || !sameConnection(old, *cfg) || !p.AdmissionOpen)
	}
	p.RequiresDrain = p.ReclaimPending || known && (p.Reconnect || !p.TargetAdmissionOpen && p.AdmissionOpen)
	return p, nil
}

func (m *MCPClientManager) admitCall(name string, catalog uint64) (time.Duration, func(), error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0, nil, errManagerClosed
	}
	cfg, known := m.configs[name]
	if !known && m.clients[name] == nil {
		m.mu.Unlock()
		return 0, nil, fmt.Errorf("server %q not connected", name)
	}
	life := m.lifetimeLocked(name)
	if !m.canAdmitLocked(name, life) || (catalog != 0 && life.catalog != catalog) || life.stale != nil {
		m.mu.Unlock()
		return 0, nil, fmt.Errorf("server %q: %w", name, errAdmissionClosed)
	}
	if life.active == 0 {
		life.zero = make(chan struct{})
	}
	life.active++
	timeout := resolveCallTimeout(name, cfg.CallTimeout)
	m.mu.Unlock()
	var once sync.Once
	return timeout, func() {
		once.Do(func() {
			m.mu.Lock()
			life.active--
			if life.active == 0 {
				close(life.zero)
			}
			s := m.supervisors[name]
			stale := life.stale != nil
			m.mu.Unlock()
			if s != nil && stale {
				s.post(cmdCheck)
			}
		})
	}, nil
}

func takeGate(ctx context.Context, life *serviceLifetime) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-life.gate:
		return nil
	}
}

// ApplyServer receives an already-persisted intent. nil deletes the definition.
// It waits for drain/retirement, not upstream health: accepted enabled definitions
// connect asynchronously. Each service has its own reliable lifecycle boundary.
func (m *MCPClientManager) ApplyServer(ctx context.Context, name string, cfg *config.MCPServerCfg) (ApplyResult, error) {
	return m.applyDefinition(ctx, name, cfg, serverApplyOptions{})
}

// ApplyServerWithComputer applies an already-persisted intent and its Computer
// association together. A nil computer explicitly unbinds; a nil cfg deletes
// both. Failed preparation or draining does not switch the live association.
//
// For a disabled, deleted or mode-excluded target, afterDenyPublished (if non-nil)
// runs after calls are denied and tools are withdrawn, but before drain starts.
// It runs outside the manager mutex with the service gate held: it may inspect
// runtime status but must not call back into lifecycle operations for this service.
// If it fails, admission stays closed and no retirement starts. Retry the deny
// with the hook to confirm publication before resuming cleanup.
func (m *MCPClientManager) ApplyServerWithComputer(ctx context.Context, name string, cfg *config.MCPServerCfg, computer ComputerLifecycle, afterDenyPublished func() error) (ApplyResult, error) {
	return m.ApplyServerStaged(ctx, name, cfg, computer, afterDenyPublished, ReplacementHooks{})
}

type ReplacementHooks struct {
	BeforeDrain    func() error
	BeforeRetire   func(RetirementEvidence) error
	HoldActivation bool
}

func (m *MCPClientManager) ApplyServerStaged(ctx context.Context, name string, cfg *config.MCPServerCfg, computer ComputerLifecycle, afterDenyPublished func() error, hooks ReplacementHooks) (ApplyResult, error) {
	return m.applyDefinition(ctx, name, cfg, serverApplyOptions{computer: &computer, afterDenyPublished: afterDenyPublished, replacement: hooks})
}

// RetirementEvidence is obtained after the supervisor and calls have drained.
// A zero value means startup cannot establish local process absence.
type RetirementEvidence struct {
	NoLocalProcess bool
	Stdio          StdioRetirementEvidence
}

func (e RetirementEvidence) VerifyAbsence() bool {
	return e.NoLocalProcess || startupStdioGroupAbsent(e.Stdio)
}

type cleanupJournalKey struct{}

type cleanupObserver struct {
	journal  func(name string) CleanupJournal
	deferred func(name string) func(context.Context, RuntimeStatus)
}

// CleanupJournal is bound to the exact durable denial at capture time. Both
// callbacks run with the service gate held, outside the manager mutex, and must
// not call lifecycle operations for this service.
type CleanupJournal struct {
	RecordStdio     func(context.Context, StdioRetirementEvidence) error
	ConfirmDeferred func(context.Context, RuntimeStatus)
}

// StartWithCleanupJournal captures a journal after a denial is durably
// published. It is retained with that generation if retirement is deferred.
func (m *MCPClientManager) StartWithCleanupJournal(ctx context.Context, servers map[string]config.MCPServerCfg, mode string, capture func(name string) CleanupJournal) {
	m.Start(context.WithValue(ctx, cleanupJournalKey{}, cleanupObserver{journal: capture}), servers, mode)
}

// StartWithDeferredCleanup captures a receipt callback only when retirement is
// deferred. Capture binds the current operation token before returning the callback.
func (m *MCPClientManager) StartWithDeferredCleanup(ctx context.Context, servers map[string]config.MCPServerCfg, mode string, capture func(name string) func(context.Context, RuntimeStatus)) {
	m.Start(context.WithValue(ctx, cleanupJournalKey{}, cleanupObserver{deferred: capture}), servers, mode)
}

type serverApplyOptions struct {
	computer            *ComputerLifecycle // nil preserves the association unless deleting
	afterDenyPublished  func() error
	force, modeChange   bool
	reconnectGeneration *uint64 // installed reconnect: generation check and no Computer wake
	reconnectMaxActive  int
	replacement         ReplacementHooks
}

func (m *MCPClientManager) applyDefinition(ctx context.Context, name string, cfg *config.MCPServerCfg, opts serverApplyOptions) (ApplyResult, error) {
	var candidate *config.MCPServerCfg
	if cfg != nil {
		copy := cloneDefinition(*cfg)
		candidate = &copy
	}
	return m.applyServer(ctx, name, func(config.MCPServerCfg, bool) (*config.MCPServerCfg, error) { return candidate, nil }, opts)
}

func (m *MCPClientManager) applyServer(ctx context.Context, name string, target func(config.MCPServerCfg, bool) (*config.MCPServerCfg, error), opts serverApplyOptions) (ApplyResult, error) {
	if name == "" {
		return ApplyResult{}, fmt.Errorf("MCP server name is empty")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ApplyResult{}, errManagerClosed
	}
	if m.runCtx == nil {
		m.mu.Unlock()
		return ApplyResult{}, fmt.Errorf("MCP manager has not started")
	}
	life := m.lifetimeLocked(name)
	m.mu.Unlock()
	if err := takeGate(ctx, life); err != nil {
		status, _ := m.RuntimeStatus(name)
		return ApplyResult{RuntimeStatus: status}, err
	}
	defer func() { life.gate <- struct{}{} }()
	m.mu.Lock()
	old, known := m.configs[name]
	if expected := opts.reconnectGeneration; expected != nil &&
		(!known || life.generation != *expected || !m.canAdmitLocked(name, life) || m.runtimeLocked(name, life).ReclaimPending) {
		m.mu.Unlock()
		return ApplyResult{}, ErrReconnectChanged
	}
	cfg, err := target(cloneDefinition(old), known)
	if err != nil {
		m.mu.Unlock()
		return ApplyResult{}, err
	}
	return m.applyLocked(ctx, name, life, cfg, opts)
}

// applyLocked takes ownership of mu, with the per-service gate held. modeChange
// means the mode was already committed; closing excluded services is mandatory
// even if the caller canceled between that commit and this step.
func (m *MCPClientManager) applyLocked(ctx context.Context, name string, life *serviceLifetime, cfg *config.MCPServerCfg, opts serverApplyOptions) (ApplyResult, error) {
	if m.closed || m.runCtx.Err() != nil {
		m.mu.Unlock()
		return ApplyResult{}, errManagerClosed
	}
	old, known := m.configs[name]
	open := cfg != nil && cfg.IsEnabled() && cfg.AppliesToMode(m.mode)
	if err := ctx.Err(); err != nil && (!opts.modeChange || open) {
		result := ApplyResult{RuntimeStatus: m.runtimeLocked(name, life)}
		m.mu.Unlock()
		return result, err
	}
	if (life.activationPending || life.policyPending) && (!opts.modeChange || open) {
		result := ApplyResult{RuntimeStatus: m.runtimeLocked(name, life)}
		m.mu.Unlock()
		return result, ErrLifecycleBusy
	}
	if life.publicationPending && (open || opts.afterDenyPublished == nil) {
		result := ApplyResult{RuntimeStatus: m.runtimeLocked(name, life)}
		m.mu.Unlock()
		return result, errors.New("MCP admission denial has not been confirmed")
	}
	if open && life.closeErr != nil && !m.canAdmitLocked(name, life) {
		result, err := ApplyResult{RuntimeStatus: m.runtimeLocked(name, life)}, life.closeErr
		m.mu.Unlock()
		return result, err
	}
	oldComputer := m.computers[name]
	computer := oldComputer
	if cfg == nil {
		computer = nil
	} else if opts.computer != nil {
		computer = *opts.computer
	}
	bindingChanged := (cfg == nil || opts.computer != nil) && !sameComputer(oldComputer, computer)
	connectionChanged := cfg != nil && (!known || !sameConnection(old, *cfg))
	replace := cfg == nil || opts.force || connectionChanged || bindingChanged || open != life.admission ||
		life.reclaimPending || (!open && (opts.afterDenyPublished != nil || life.closeErr != nil))
	if open && replace {
		m.mu.Unlock()
		// Do not run the target process or perform a network handshake during
		// preparation. A missing executable/token leaves an existing server alone.
		if err := prepareDefinition(*cfg, computer); err != nil {
			return ApplyResult{RuntimeStatus: m.mustRuntime(name)}, err
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return ApplyResult{}, errManagerClosed
		}
		if err := ctx.Err(); err != nil {
			m.mu.Unlock()
			return ApplyResult{RuntimeStatus: m.mustRuntime(name)}, err
		}
	}
	if opts.reconnectGeneration != nil {
		// Calls may arrive while preparing local dependencies. Recheck under
		// the same lock that closes admission, without widening the preview.
		status := m.runtimeLocked(name, life)
		if status.Active > opts.reconnectMaxActive || status.ReclaimPending || !status.AdmissionOpen {
			m.mu.Unlock()
			return ApplyResult{RuntimeStatus: status}, ErrReconnectChanged
		}
	}
	var err error
	if !replace {
		if open && opts.replacement.HoldActivation {
			// Keep accepted calls and ongoing initialization on the installed policy until settlement.
			life.policyPending = true
			target, generation := cloneDefinition(*cfg), life.generation
			result := m.appliedLocked(name, life)
			result.Activate = func() { m.activatePolicy(name, life, generation, target) }
			m.mu.Unlock()
			return result, nil
		}
		life.policyPending = false
		refresh := m.applyPolicyLocked(name, life, *cfg)
		result := m.appliedLocked(name, life)
		m.mu.Unlock()
		if refresh != nil {
			signal(refresh.refresh)
		}
		return result, nil
	}
	life.policyPending = false
	oldAdmission, oldDraining, oldSuspended := life.admission, life.draining, life.suspended
	life.admission, life.updating, life.draining = false, true, true
	life.epoch++
	if life.cancelAttempt != nil {
		life.cancelAttempt()
	}
	closing := !open
	if closing {
		m.unregisterLocked(name)
		life.generation++
		life.catalog++
		life.wakeForDial = false
		life.deleted = cfg == nil
		life.reclaimPending = true
		if cfg == nil {
			delete(m.configs, name)
			life.applicable = false
			m.stateLocked(name).state = StateDeleted
		} else {
			m.configs[name] = cloneDefinition(*cfg)
			life.applicable = cfg.AppliesToMode(m.mode)
			if cfg.IsEnabled() {
				m.stateLocked(name).state = StateNotApplicable
			} else {
				m.stateLocked(name).state = StateDisabled
			}
		}
		m.stateLocked(name).attempts = 0
		m.stateLocked(name).nextRetry = time.Time{}
	}
	zero, generation, s := life.zero, life.generation, m.supervisors[name]
	m.mu.Unlock()
	var journal CleanupJournal
	var observer cleanupObserver
	if closing && opts.afterDenyPublished != nil {
		err := opts.afterDenyPublished()
		m.mu.Lock()
		life.publicationPending = err != nil
		if err != nil {
			life.updating, life.draining = false, false
			result := m.appliedLocked(name, life)
			m.mu.Unlock()
			return result, fmt.Errorf("confirm MCP admission denial: %w", err)
		}
		m.mu.Unlock()
		observer, _ = m.runCtx.Value(cleanupJournalKey{}).(cleanupObserver)
		if observer.journal != nil {
			journal = observer.journal(name)
		}
	}
	if !closing && opts.replacement.BeforeDrain != nil {
		err = opts.replacement.BeforeDrain()
	}
	drainCtx, cancel := context.WithTimeout(ctx, DefaultDrainTimeout)
	defer cancel()
	if err == nil {
		select {
		case <-zero:
		case <-drainCtx.Done():
			err = drainCtx.Err()
		}
		if err == nil && s != nil {
			err = s.pause(drainCtx)
		}
		if err == nil {
			err = drainCtx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			err = errors.Join(ErrDrainTimeout, err)
		}
	}
	if err == nil && !closing && opts.replacement.BeforeRetire != nil {
		err = opts.replacement.BeforeRetire(m.retirementEvidence(name, life))
	}
	if err != nil {
		m.mu.Lock()
		life.updating = false
		if closing {
			result := m.appliedLocked(name, life)
			m.mu.Unlock()
			if observer.deferred != nil {
				journal.ConfirmDeferred = observer.deferred(name)
			}
			m.reclaimLater(name, life, generation, zero, computer, bindingChanged, journal)
			return result, err
		}
		// No deferred replacement: restore the old definition and admission now.
		life.admission, life.draining, life.suspended = oldAdmission, oldDraining, oldSuspended
		m.mu.Unlock()
		if s != nil {
			signal(s.kick)
		}
		m.publish(name)
		return ApplyResult{RuntimeStatus: m.mustRuntime(name)}, err
	}
	// Past this point we do not race cancellation with a queued destructive
	// command. Retirement is performed here, and its actual outcome is returned.
	// Keep the cached tools for an installed managed reconnect. A real call
	// can still wake Computer and discover the new catalog if it is now cold.
	preserveTools := opts.reconnectGeneration != nil && computer != nil
	m.recordStdioRetirement(m.runCtx, name, life, journal)
	closeErr := m.retire(name, life, preserveTools)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ApplyResult{}, errManagerClosed
	}
	life.updating, life.draining, life.reclaimPending = false, false, false
	if closing {
		life.activationPending = false
		m.finishDenyLocked(name, life, s, computer, bindingChanged, closeErr)
	} else if closeErr != nil {
		// The old connection was detached but retirement is unverified. Do
		// not open the target or launch a second process over uncertain ownership.
		if preserveTools {
			m.unregisterLocked(name)
			life.catalog++
		}
		m.stateLocked(name).state = StateDisconnected
		result := ApplyResult{RuntimeStatus: m.runtimeLocked(name, life)}
		m.mu.Unlock()
		return result, closeErr
	} else {
		if bindingChanged {
			m.setComputerLocked(name, computer)
		}
		if opts.reconnectGeneration == nil {
			m.configs[name] = cloneDefinition(*cfg)
		}
		life.generation++
		if !preserveTools {
			life.catalog++
		}
		life.admission, life.applicable, life.deleted, life.suspended = true, cfg.AppliesToMode(m.mode), false, false
		life.stale = nil
		life.wakeForDial = opts.force && computer != nil && opts.reconnectGeneration == nil
		st := m.stateLocked(name)
		st.state, st.lastError = StateDisconnected, ""
		if !opts.replacement.HoldActivation && (m.computers[name] == nil || life.wakeForDial) {
			st.state = StateConnecting
		} else if preserveTools && oldSuspended {
			st.state = StateSuspended
		}
		if !preserveTools {
			st.version, st.toolCount, st.skipped = "", 0, nil
		}
		st.connectedAt = time.Time{}
		st.attempts, st.nextRetry = 0, time.Time{}
		life.activationPending = opts.replacement.HoldActivation
		if !life.activationPending && s == nil {
			s = m.startSupervisorLocked(name)
		}
	}
	result := m.appliedLocked(name, life)
	if life.activationPending {
		generation := life.generation
		result.Activate = func() { m.activateReplacement(name, life, generation) }
	}
	m.mu.Unlock()
	if !closing && result.Activate == nil && s != nil {
		signal(s.kick)
	}
	return result, closeErr
}

func (m *MCPClientManager) applyPolicyLocked(name string, life *serviceLifetime, cfg config.MCPServerCfg) *supervisor {
	old := m.configs[name]
	m.configs[name] = cloneDefinition(cfg)
	life.generation++
	life.applicable = cfg.AppliesToMode(m.mode)
	if !cfg.IsEnabled() || !life.applicable {
		if cfg.IsEnabled() {
			m.stateLocked(name).state = StateNotApplicable
		} else {
			m.stateLocked(name).state = StateDisabled
		}
	}
	if old.HealthInterval != cfg.HealthInterval {
		return m.supervisors[name]
	}
	return nil
}

func (m *MCPClientManager) activatePolicy(name string, life *serviceLifetime, generation uint64, cfg config.MCPServerCfg) {
	m.mu.Lock()
	if m.closed || m.runCtx.Err() != nil || !life.policyPending || life.generation != generation {
		m.mu.Unlock()
		return
	}
	life.policyPending = false
	refresh := m.applyPolicyLocked(name, life, cfg)
	m.mu.Unlock()
	if refresh != nil {
		signal(refresh.refresh)
	}
}

func (m *MCPClientManager) activateReplacement(name string, life *serviceLifetime, generation uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.runCtx.Err() != nil || !life.activationPending || life.generation != generation {
		return
	}
	life.activationPending = false
	if m.computers[name] == nil || life.wakeForDial {
		m.stateLocked(name).state = StateConnecting
	}
	signal(m.startSupervisorLocked(name).kick)
}

func (m *MCPClientManager) retirementEvidence(name string, life *serviceLifetime) RetirementEvidence {
	m.mu.RLock()
	wrapper, uncertain := m.clients[name], life.closeErr != nil
	m.mu.RUnlock()
	if uncertain {
		return RetirementEvidence{}
	}
	if wrapper == nil || wrapper.cmd == nil {
		return RetirementEvidence{NoLocalProcess: true}
	}
	stdio, _ := captureStdioRetirementEvidence(wrapper.cmd)
	if !stdio.Valid() {
		return RetirementEvidence{}
	}
	return RetirementEvidence{Stdio: stdio}
}

func (m *MCPClientManager) appliedLocked(name string, life *serviceLifetime) ApplyResult {
	return ApplyResult{RuntimeStatus: m.runtimeLocked(name, life), DefinitionApplied: true, AdmissionApplied: true, PolicyApplied: true}
}

func (m *MCPClientManager) finishDenyLocked(name string, life *serviceLifetime, s *supervisor, computer ComputerLifecycle, bindingChanged bool, closeErr error) {
	life.draining, life.reclaimPending = false, false
	if closeErr == nil && bindingChanged {
		m.setComputerLocked(name, computer)
	}
	if life.deleted && s != nil {
		delete(m.supervisors, name)
		s.stop()
	}
}

func (m *MCPClientManager) mustRuntime(name string) RuntimeStatus {
	status, _ := m.RuntimeStatus(name)
	return status
}

// The gate and supervisor barrier (or a joined supervisor at shutdown) keep
// this handle stable. A missing handle or earlier uncertain close is not proof.
func (m *MCPClientManager) recordStdioRetirement(ctx context.Context, name string, life *serviceLifetime, journal CleanupJournal) {
	if journal.RecordStdio == nil || ctx.Err() != nil {
		return
	}
	m.mu.RLock()
	wrapper := m.clients[name]
	settled := !life.admission && !life.publicationPending && !life.connecting && !life.retiring && life.active == 0 && life.closeErr == nil
	m.mu.RUnlock()
	if !settled || wrapper == nil {
		return
	}
	if evidence, ok := captureStdioRetirementEvidence(wrapper.cmd); ok {
		if err := journal.RecordStdio(ctx, evidence); err != nil {
			// Live retirement still owns the handle. A crash without a durable
			// record will leave this denial pending on the next startup.
			log.Printf("[mcpclient] could not record stdio retirement evidence for %q: %v", name, err)
		}
	}
}

// retire is called with the service gate held and its supervisor paused. No
// active references remain. Closing outside mu leaves unrelated services usable.
func (m *MCPClientManager) retire(name string, life *serviceLifetime, preserveTools bool) error {
	m.mu.Lock()
	wrapper := m.clients[name]
	delete(m.clients, name)
	life.retiring = wrapper != nil
	life.stale = nil
	if !preserveTools {
		m.unregisterLocked(name)
	}
	uncertain := life.closeErr
	m.mu.Unlock()
	if wrapper == nil {
		return uncertain // no client handle is not proof that a prior close succeeded
	}
	err := closeMCPClient(name, wrapper.Client, wrapper.cmd, wrapper.httpTransport, true)
	m.mu.Lock()
	life.retiring = false
	if err != nil {
		life.closeErr = err
	}
	uncertain = life.closeErr
	m.mu.Unlock()
	return uncertain
}

// Retain the journal and installed handle across cancellation of runCtx.
// All fields are guarded by mu.
type deferredCleanup struct {
	generation uint64
	wrapper    *ClientWrapper
	journal    CleanupJournal
	retired    bool // verified by a live reclaimer that raced with Close
}

func (d *deferredCleanup) matches(life *serviceLifetime) bool {
	return d.generation == life.generation && !life.admission && !life.publicationPending
}

func (m *MCPClientManager) reclaimLater(name string, life *serviceLifetime, generation uint64, zero <-chan struct{}, computer ComputerLifecycle, bindingChanged bool, journal CleanupJournal) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	cleanup := &deferredCleanup{generation: generation, wrapper: m.clients[name], journal: journal}
	life.deferredCleanup = cleanup
	m.supWG.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.supWG.Done()
		select {
		case <-zero:
		case <-m.runCtx.Done():
			return
		}
		if takeGate(m.runCtx, life) != nil {
			return
		}
		defer func() { life.gate <- struct{}{} }()
		m.mu.Lock()
		if m.closed || m.runCtx.Err() != nil || !cleanup.matches(life) || !life.reclaimPending {
			m.mu.Unlock()
			return
		}
		s := m.supervisors[name]
		wrapper := m.clients[name]
		m.mu.Unlock()
		if s != nil && s.pause(m.runCtx) != nil {
			return
		}
		m.recordStdioRetirement(m.runCtx, name, life, journal)
		err := m.retire(name, life, false)
		m.mu.Lock()
		m.finishDenyLocked(name, life, s, computer, bindingChanged, err)
		status := m.runtimeLocked(name, life)
		verified := err == nil && cleanup.matches(life) && status.Reclaimed
		if m.closed {
			// Close waits for this worker before collecting proofs. Do not
			// start a receipt write independently of its shutdown deadline.
			cleanup.retired = verified && wrapper != nil && wrapper == cleanup.wrapper
			m.mu.Unlock()
			return
		}
		life.deferredCleanup = nil
		m.mu.Unlock()
		if notify := journal.ConfirmDeferred; verified && notify != nil {
			ctx := m.runCtx
			if wrapper != nil && wrapper == cleanup.wrapper {
				// A completed close of the captured handle remains proof even if
				// the supervisor context was canceled while it was retiring.
				writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupReceiptBudget)
				defer cancel()
				ctx = writeCtx
			}
			notify(ctx, status)
		}
	}()
}

// takeShutdownCleanupLocked claims the gate only for a drained, exactly matched
// receipt. Busy or unverified services still get best-effort connection closes.
func (m *MCPClientManager) takeShutdownCleanupLocked(name string, life *serviceLifetime) bool {
	d := life.deferredCleanup
	if d == nil || d.journal.ConfirmDeferred == nil || d.wrapper == nil || !d.matches(life) || life.active != 0 ||
		life.connecting || life.retiring || life.closeErr != nil {
		return false
	}
	if d.retired {
		if !m.runtimeLocked(name, life).Reclaimed {
			return false
		}
	} else if !life.reclaimPending || m.clients[name] != d.wrapper {
		return false
	}
	select {
	case <-life.gate:
		return true
	default:
		return false
	}
}

func (m *MCPClientManager) reclaimOnShutdown(ctx context.Context, name string, life *serviceLifetime) {
	defer func() { life.gate <- struct{}{} }()
	m.mu.RLock()
	d := life.deferredCleanup
	m.mu.RUnlock()
	var err error
	if !d.retired {
		m.recordStdioRetirement(ctx, name, life, d.journal)
		err = m.retire(name, life, false)
	}
	m.mu.Lock()
	m.finishDenyLocked(name, life, nil, nil, false, err)
	status := m.runtimeLocked(name, life)
	verified := err == nil && d.matches(life) && status.Reclaimed
	life.deferredCleanup = nil
	m.mu.Unlock()
	if verified && ctx.Err() == nil {
		d.journal.ConfirmDeferred(ctx, status)
	}
}

// SetMode applies applicability changes independently and returns per-service
// receipts (including partial success). Leaving a mode is a permanent admission
// closure, not a temporary replacement; a drain timeout must not reopen it.
func (m *MCPClientManager) SetMode(ctx context.Context, mode string) (map[string]ApplyResult, error) {
	return m.setMode(ctx, mode, false)
}

func (m *MCPClientManager) SetModeStaged(ctx context.Context, mode string) (map[string]ApplyResult, error) {
	return m.setMode(ctx, mode, true)
}

func (m *MCPClientManager) setMode(ctx context.Context, mode string, holdActivation bool) (map[string]ApplyResult, error) {
	if mode != config.ExecModeLocal && mode != config.ExecModeDocker && mode != config.ExecModeLocalRestricted {
		return nil, fmt.Errorf("invalid execution mode %q", mode)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errManagerClosed
	}
	if m.runCtx == nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("MCP manager has not started")
	}
	// Capture affected gates before publishing any change. Also detect an
	// apply currently preparing an uncommitted definition for a different mode.
	affected := make(map[string]*serviceLifetime)
	for name, life := range m.lifetimes {
		cfg, known := m.configs[name]
		changed := known && (life.applicable != cfg.AppliesToMode(mode) ||
			life.admission != (cfg.IsEnabled() && cfg.AppliesToMode(mode)))
		select {
		case <-life.gate:
			if changed {
				affected[name] = life
			} else {
				life.gate <- struct{}{}
			}
		default:
			for _, held := range affected {
				held.gate <- struct{}{}
			}
			m.mu.Unlock()
			return nil, ErrLifecycleBusy
		}
	}
	m.mode = mode
	// Enforce departing applicability under the same lock as mode publication,
	// even before the individual cleanup goroutines run.
	for name, life := range affected {
		if !m.configs[name].AppliesToMode(mode) {
			m.unregisterLocked(name)
			if life.cancelAttempt != nil {
				life.cancelAttempt()
			}
		}
	}
	m.mu.Unlock()
	results := make(map[string]ApplyResult)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var errs error
	for name, life := range affected {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { life.gate <- struct{}{} }()
			m.mu.Lock()
			cfg := m.configs[name]
			result, err := m.applyLocked(ctx, name, life, &cfg, serverApplyOptions{modeChange: true, replacement: ReplacementHooks{HoldActivation: holdActivation}})
			mu.Lock()
			defer mu.Unlock()
			results[name] = result
			if err != nil {
				errs = errors.Join(errs, fmt.Errorf("MCP server %q: %w", name, err))
			}
		}()
	}
	wg.Wait()
	return results, errs
}

// ComputerLifecycle is the narrow boundary needed by a managed HTTP MCP.
// Acquire creates or wakes the computer and pins it until release. Running is a
// side-effect-free snapshot used only to decide whether maintenance is allowed.
type ComputerLifecycle interface {
	Acquire(context.Context) (containerID string, release func(), err error)
	Running() bool
}

func sameComputer(a, b ComputerLifecycle) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	// Value implementations need not be comparable. Conservatively drain when
	// we cannot prove the old and proposed associations are the same.
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}

func (m *MCPClientManager) setComputerLocked(name string, computer ComputerLifecycle) {
	if computer == nil {
		delete(m.computers, name)
	} else {
		m.computers[name] = computer
	}
	m.stateLocked(name).containerID = ""
}

// BindComputer is for initial wiring before Start. Use ApplyServerWithComputer
// for live changes so the old binding remains in force until the service drains.
func (m *MCPClientManager) BindComputer(name string, computer ComputerLifecycle) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if name == "" {
		return fmt.Errorf("MCP server name is empty")
	}
	if computer == nil {
		return fmt.Errorf("computer lifecycle for MCP server %q is nil", name)
	}
	if m.closed {
		return errManagerClosed
	}
	if sameComputer(m.computers[name], computer) {
		return nil
	}
	if life := m.lifetimes[name]; life != nil {
		select {
		case <-life.gate:
			defer func() { life.gate <- struct{}{} }()
		default:
			return ErrLifecycleBusy
		}
		if life.active != 0 || life.connecting || life.reclaimPending || life.retiring || life.closeErr != nil {
			return ErrLifecycleBusy
		}
	}
	m.setComputerLocked(name, computer)
	return nil
}

func (m *MCPClientManager) computerFor(name string) ComputerLifecycle {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.computers[name]
}

func (m *MCPClientManager) acquireComputer(ctx context.Context, name string) (func(), error) {
	computer := m.computerFor(name)
	if computer == nil {
		return func() {}, nil
	}
	containerID, release, err := computer.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.stateLocked(name).containerID = containerID
	m.mu.Unlock()
	return release, nil
}

func (m *MCPClientManager) computerNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0, len(m.computers))
	for name := range m.computers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (m *MCPClientManager) SuspendComputers(ctx context.Context) error {
	var result error
	for _, name := range m.computerNames() {
		if err := m.suspendService(ctx, name); err != nil {
			result = errors.Join(result, fmt.Errorf("suspend MCP server %q: %w", name, err))
		}
	}
	return result
}

func (m *MCPClientManager) suspendService(ctx context.Context, name string) error {
	m.mu.Lock()
	life := m.lifetimes[name]
	m.mu.Unlock()
	if life == nil {
		return nil
	}
	if err := takeGate(ctx, life); err != nil {
		return err
	}
	defer func() { life.gate <- struct{}{} }()
	m.mu.Lock()
	s := m.supervisors[name]
	if s == nil || m.computers[name] == nil || !m.canAdmitLocked(name, life) {
		m.mu.Unlock()
		return nil
	}
	life.admission, life.updating, life.draining = false, true, true
	life.epoch++
	if life.cancelAttempt != nil {
		life.cancelAttempt()
	}
	zero := life.zero
	m.mu.Unlock()
	drainCtx, cancel := context.WithTimeout(ctx, DefaultDrainTimeout)
	defer cancel()
	var err error
	select {
	case <-zero:
	case <-drainCtx.Done():
		err = drainCtx.Err()
	}
	if err == nil {
		err = s.pause(drainCtx)
	}
	if err == nil {
		err = drainCtx.Err()
	}
	if err == nil {
		err = m.retire(name, life, true)
	}
	m.mu.Lock()
	life.admission, life.updating, life.draining = true, false, false
	if err == nil {
		life.suspended, life.wakeForDial = true, false
		st := m.stateLocked(name)
		st.state, st.lastError = StateSuspended, ""
	}
	m.mu.Unlock()
	if err != nil {
		signal(s.kick)
	}
	return err
}

// ForgetComputers preserves known tools and the on-demand Pin lifecycle.
func (m *MCPClientManager) ForgetComputers(ctx context.Context) error {
	if err := m.SuspendComputers(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for name := range m.computers {
		m.stateLocked(name).containerID = ""
	}
	return nil
}

func (m *MCPClientManager) ResumeComputers(ctx context.Context) error {
	var result error
	for _, name := range m.computerNames() {
		computer := m.computerFor(name)
		// Maintenance never creates/wakes a stopped Computer.
		if computer == nil || !computer.Running() {
			continue
		}
		if s := m.supervisorFor(name); s != nil && s.allowed() {
			if err := s.prepareConnection(ctx); err != nil {
				result = errors.Join(result, fmt.Errorf("resume MCP server %q: %w", name, err))
			}
		}
	}
	return result
}

// prepareDefinition checks local dependencies without spawning a second stdio
// process. Network handshakes are deliberately deferred until after retirement.
func prepareDefinition(cfg config.MCPServerCfg, computer ComputerLifecycle) error {
	if reason := unusableConfig(cfg); reason != "" {
		return errors.New(reason)
	}
	if cfg.Transport == "stdio" {
		_, err := exec.LookPath(cfg.Command)
		return err
	}
	endpoint, err := url.Parse(cfg.URL)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return errors.New("invalid MCP HTTP endpoint")
	}
	// A managed token is created with the Computer; do not require it for
	// an intentionally cold Computer that will be started by real use.
	if cfg.BearerTokenFile != "" && (computer == nil || computer.Running()) {
		_, err := readBearerToken(cfg.BearerTokenFile)
		return err
	}
	return nil
}
