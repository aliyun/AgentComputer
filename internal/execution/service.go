package execution

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/inflight"

	"github.com/google/uuid"
)

type ModeCapability struct {
	Available         bool    `json:"available"`
	UnavailableReason *string `json:"unavailableReason"`
}
type OperationCapability struct {
	Supported             bool   `json:"supported"`
	Enabled               bool   `json:"enabled"`
	DefaultTimeoutSeconds int    `json:"defaultTimeoutSeconds"`
	MaxTimeoutSeconds     int    `json:"maxTimeoutSeconds"`
	StdoutLimitBytes      int    `json:"stdoutLimitBytes"`
	StderrLimitBytes      int    `json:"stderrLimitBytes"`
	Interpreter           string `json:"interpreter,omitempty"`
}
type BackendCapability struct {
	SpecVersion            int                            `json:"specVersion"`
	Supported              bool                           `json:"supported"`
	Enabled                bool                           `json:"enabled"`
	Available              bool                           `json:"available"`
	UnavailableReason      *string                        `json:"unavailableReason"`
	Operations             map[string]OperationCapability `json:"operations"`
	Languages              []string                       `json:"languages"`
	NetworkModes           map[string]ModeCapability      `json:"networkModes"`
	Defaults               Spec                           `json:"defaults"`
	DefaultsRevision       string                         `json:"defaultsRevision"`
	Diagnostics            map[string]any                 `json:"diagnostics"`
	EnvPolicy              map[string]any                 `json:"envPolicy"`
	Lifecycle              map[string]any                 `json:"lifecycle"`
	ManagedProtocolVersion int                            `json:"managedProtocolVersion"`
	Limits                 map[string]int                 `json:"limits"`
}
type Capabilities struct {
	APIVersion int                          `json:"apiVersion"`
	SpecTypes  map[string]BackendCapability `json:"specTypes"`
}

// Dispatcher owns admission until all cleanup facts are confirmed. Residues
// retain both capacity and the in-flight gate after the HTTP handler returns.
type Dispatcher struct {
	mu                  sync.Mutex
	snapshot            snapshot
	backend             *backend
	journal             *journal // durable owner; not a candidate execution backend
	capability          BackendCapability
	startup             *config.Config
	protected           []string
	driver              backendDriver
	generation          uint64
	preparing, closed   bool
	busy                *inflight.Gate
	maximum             int
	active              int
	residues            int
	stopped, unresolved bool
	shutdown            chan struct{}
	changed             chan struct{}
	releases            []func()
}

func newDispatcher(cfg *config.Config, busy *inflight.Gate) *Dispatcher {
	s := makeSnapshot(cfg)
	d := &Dispatcher{snapshot: s, startup: cfg.Clone(), protected: append([]string{}, s.protected...), driver: defaultBackendDriver(), generation: 1, busy: busy, maximum: cfg.ExecutionSpecs.MaxActiveExecutions, shutdown: make(chan struct{}), changed: make(chan struct{})}
	d.capability = policyCapability(s, cfg.ExecutionSpecs.LocalRestricted.Enabled, d.maximum)
	return d
}

func policyCapability(s snapshot, enabled bool, maximum int) BackendCapability {
	operations := map[string]OperationCapability{
		"shell": {Supported: true, Enabled: enabled, DefaultTimeoutSeconds: 120, MaxTimeoutSeconds: 600, StdoutLimitBytes: OutputLimit, StderrLimitBytes: OutputLimit, Interpreter: "/bin/sh"},
		"code":  {Supported: true, Enabled: enabled, DefaultTimeoutSeconds: 30, MaxTimeoutSeconds: 300, StdoutLimitBytes: OutputLimit, StderrLimitBytes: OutputLimit},
	}
	cap := BackendCapability{SpecVersion: 1, Supported: true, Enabled: enabled, Operations: operations, Languages: s.languageNames(), NetworkModes: map[string]ModeCapability{}, Defaults: cloneSpec(s.spec), DefaultsRevision: s.revision, Diagnostics: map[string]any{"filteredMissingDefaultPaths": append([]string{}, s.missing...)}, EnvPolicy: map[string]any{"baseline": "clean", "reservedNames": append([]string{}, ReservedNames...), "reservedPrefixes": append([]string{}, ReservedPrefixes...)}, Lifecycle: map[string]any{"oneShot": true, "cancelOnObservedDisconnect": true}, ManagedProtocolVersion: 1, Limits: map[string]int{
		"bodyLimitBytes": BodyLimit, "sourceLimitBytes": SourceLimit, "pathLimitBytes": 4096, "filesystemListLimit": 256, "envLimit": 64, "envNameLimitBytes": 128, "envValueLimitBytes": 8192, "envLimitBytes": 32768, "policyLimitBytes": 65536, "networkRuleLimit": 256, "portsPerRuleLimit": 32, "denyCidrLimit": 256, "startupTimeoutSeconds": StartupSeconds, "cleanupTimeoutSeconds": CleanupSeconds, "maxActiveExecutions": maximum, "controlFrameLimitBytes": 65536, "heartbeatIntervalSeconds": 1, "heartbeatTimeoutSeconds": 5, "maxResidualRecords": journalRecords, "stateLimitBytes": journalBytes,
	}}
	setUnavailable(&cap, "backend_disabled")
	return cap
}

func NewDispatcher(ctx context.Context, cfg *config.Config, busy *inflight.Gate) *Dispatcher {
	d := newDispatcher(cfg, busy)
	if !d.capability.Enabled {
		return d
	}
	// Startup and re-enable share initialization on the original owner.
	d.backend, d.capability = d.prepareBackend(ctx, cfg, &d.snapshot, d.capability)
	return d
}

func copyCapabilities(cap BackendCapability) Capabilities {
	// Never hand out references to the published snapshot or capability maps.
	data, _ := json.Marshal(Capabilities{APIVersion: 2, SpecTypes: map[string]BackendCapability{Backend: cap}})
	var out Capabilities
	_ = json.Unmarshal(data, &out)
	return out
}

func (d *Dispatcher) capabilityLocked() BackendCapability {
	cap := d.capability
	if cap.Enabled && (d.stopped || d.unresolved) {
		cap.Available = false
		reason := "backend_unavailable"
		if d.unresolved {
			reason = "cleanup_unresolved"
		}
		cap.UnavailableReason = stringPtr(reason)
		cap.NetworkModes = map[string]ModeCapability{}
		for _, mode := range networkModes {
			cap.NetworkModes[mode] = ModeCapability{UnavailableReason: stringPtr(reason)}
		}
	}
	return cap
}

func (d *Dispatcher) Capabilities() Capabilities {
	d.mu.Lock()
	cap := d.capabilityLocked()
	d.mu.Unlock()
	return copyCapabilities(cap)
}

func (d *Dispatcher) notify() { close(d.changed); d.changed = make(chan struct{}) }

func (d *Dispatcher) retainResiduesLocked(count int, release func()) {
	d.residues += count
	d.unresolved = true
	d.releases = append(d.releases, release)
}

func (d *Dispatcher) Execute(ctx context.Context, request *Request) (Result, *APIError) {
	d.mu.Lock()
	resolved, e := d.snapshot.resolve(request)
	if e != nil {
		d.mu.Unlock()
		return Result{}, e
	}
	rejectAdmission := func(status int, code, field string) (Result, *APIError) {
		d.mu.Unlock()
		return Result{}, reject(status, code, field)
	}
	if !d.capability.Enabled {
		return rejectAdmission(503, "backend_disabled", "")
	}
	if d.unresolved {
		return rejectAdmission(503, "cleanup_unresolved", "")
	}
	if d.stopped || !d.capability.Available || d.backend == nil {
		return rejectAdmission(503, "backend_unavailable", "")
	}
	if mode, ok := d.capability.NetworkModes[resolved.EffectiveSpec.Network.Mode]; !ok || !mode.Available {
		return rejectAdmission(503, "network_mode_unavailable", "spec.network.mode")
	}
	if d.active+d.residues >= d.maximum {
		return rejectAdmission(429, "execution_capacity_exceeded", "")
	}
	if ctx.Err() != nil {
		return rejectAdmission(400, "invalid_request", "")
	}
	d.active++
	admitted := time.Now()
	b, shutdown, run := d.backend, d.shutdown, d.driver.execute
	d.notify()
	d.mu.Unlock()
	// The in-flight gate may block; do not hold mu while acquiring it.
	release := d.busy.Begin()
	result, clean, apiErr := run(b, ctx, shutdown, uuid.NewString(), resolved, admitted)
	d.mu.Lock()
	d.active--
	// If a recheck found a poisoned journal while all uncertainty was still
	// accounted as active, preserve ownership even if the last run was clean.
	if clean && !(d.unresolved && d.active == 0 && d.residues == 0) {
		release()
	} else {
		d.retainResiduesLocked(1, release)
	}
	d.notify()
	d.mu.Unlock()
	return result, apiErr
}

// Shutdown stops admission and cancellation is observed by every start gate.
// Its bound includes cleanup and preparation; residues stay durable for restart.
func (d *Dispatcher) Shutdown(ctx context.Context) bool {
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		d.generation++ // a prepared policy must not revive a stopped owner
		close(d.shutdown)
		d.notify()
	}
	for d.active > 0 || d.preparing {
		changed := d.changed
		d.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		}
		d.mu.Lock()
	}
	clean := d.residues == 0 && !d.unresolved
	d.mu.Unlock()
	return clean
}

func (d *Dispatcher) Close() {
	d.mu.Lock()
	if d.closed || d.active != 0 || d.preparing || d.unresolved {
		d.mu.Unlock()
		return
	}
	d.closed = true
	if !d.stopped {
		d.stopped = true
		close(d.shutdown)
	}
	d.generation++
	j := d.journal
	d.notify()
	d.mu.Unlock()
	if j != nil {
		j.close()
	}
}
