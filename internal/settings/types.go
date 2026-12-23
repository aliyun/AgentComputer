package settings

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"agentcomputer/internal/config"
)

const PayloadVersion = 1
const DefaultsVersion = "2026-12-02"
const MaxPayloadBytes = 1024 * 1024

type Location struct {
	DatabasePath string
	KeyPath      string
}

func (l Location) Inject(c *config.Config) {
	c.Storage.DatabasePath = l.DatabasePath
	c.Secrets.KeyPath = l.KeyPath
}

type Error struct {
	Status      int              `json:"-"`
	Type        string           `json:"type"`
	Message     string           `json:"message"`
	Field       string           `json:"field,omitempty"`
	OperationID string           `json:"operation_id,omitempty"`
	BlockingMCP []MCPModeBlocker `json:"blocking_mcp,omitempty"`
	Reason      string           `json:"reason,omitempty"`
	// Details names the rejected input for field-level rejections; consoles
	// translate Reason and Details instead of Message.
	Details map[string]string `json:"details,omitempty"`
}

func (e *Error) Error() string { return e.Message }

func problem(status int, kind, message string) *Error {
	return &Error{Status: status, Type: kind, Message: message}
}

func safeError(err error) error {
	var typed *Error
	if errors.As(err, &typed) {
		return typed
	}
	return problem(503, "settings_unavailable", "Settings storage is unavailable; preserve existing files and verify recovery state.")
}

type Field struct {
	Path      string `json:"path"`
	Scope     string `json:"scope"`
	Strategy  string `json:"strategy"`
	Unit      string `json:"unit"`
	Sensitive bool   `json:"sensitive,omitempty"`
	ReadOnly  bool   `json:"readonly,omitempty"`
}

type Request struct {
	BaseRevision   int64                           `json:"base_revision"`
	Scope          string                          `json:"scope"`
	SourceRevision int64                           `json:"source_revision,omitempty"`
	ApplyScope     string                          `json:"apply_scope,omitempty"`
	Changes        map[string]json.RawMessage      `json:"changes,omitempty"`
	Servers        map[string]*config.MCPServerCfg `json:"servers,omitempty"`
	DefaultServers []string                        `json:"default_servers,omitempty"`
	FactoryServers map[string]*config.MCPServerCfg `json:"-"`
	Apply          bool                            `json:"apply"`
	IdempotencyKey string                          `json:"idempotency_key,omitempty"`
	Confirmation   string                          `json:"confirmation,omitempty"`
}

type ApplyRequest struct {
	Revision       int64  `json:"revision"`
	ApplyScope     string `json:"apply_scope,omitempty"`
	IdempotencyKey string `json:"idempotency_key"`
	Confirmation   string `json:"confirmation,omitempty"`
	PreparationID  string `json:"preparation_id,omitempty"`
	ConfirmRebuild bool   `json:"confirm_rebuild,omitempty"`
}

type Change struct {
	Path      string `json:"path"`
	Strategy  string `json:"strategy"`
	Unit      string `json:"unit"`
	Sensitive bool   `json:"sensitive,omitempty"`
}

// Dependency identifies a prerequisite, not a successful availability check.
// Values are fixed codes; no executable paths, URLs or credentials are included.
type Dependency string

const (
	DependencyDocker           Dependency = "docker"
	DependencyComputerLock     Dependency = "computer_state_lock"
	DependencyComputerImage    Dependency = "computer_image"
	DependencyComputerNetwork  Dependency = "computer_network"
	DependencyComputerMCP      Dependency = "computer_mcp_binding"
	DependencyConfine          Dependency = "confine"
	DependencyBubblewrap       Dependency = "bubblewrap"
	DependencyExecutionJournal Dependency = "execution_journal"
	DependencyHTTPListener     Dependency = "http_listener"
	DependencyLogDestination   Dependency = "log_destination"
	DependencyMCPExecutable    Dependency = "mcp_executable"
	DependencyMCPEndpoint      Dependency = "mcp_endpoint"
	DependencyMCPTokenFile     Dependency = "mcp_token_file"
)

type ComputerState string

const (
	ComputerStatePresent    ComputerState = "present"
	ComputerStateRetained   ComputerState = "retained"
	ComputerStateOnDemand   ComputerState = "on_demand"
	ComputerStateUnverified ComputerState = "unverified"
)

type PortConflict string

const (
	PortConflictCurrentListener PortConflict = "target_computer_vs_current_listener"
	PortConflictCurrentComputer PortConflict = "target_listener_vs_current_computer_ports"
	PortConflictWidenedBinding  PortConflict = "target_computer_wildcard_vs_current_binding"
)

type MCPModeBlocker struct {
	Server string `json:"server"`
	Reason string `json:"reason"`
}

type Group struct {
	Key                  string           `json:"key"`
	Units                []string         `json:"units"`
	Strategy             string           `json:"strategy"`
	Warnings             []string         `json:"warnings"`
	Active               int              `json:"active"`
	ComputerID           string           `json:"computer_id,omitempty"`
	Confirmation         bool             `json:"requires_confirmation"`
	RequiredDependencies []Dependency     `json:"required_dependencies,omitempty"`
	AffectedMCP          []string         `json:"affected_mcp,omitempty"`
	BlockingMCP          []MCPModeBlocker `json:"blocking_mcp,omitempty"`
	CurrentMode          string           `json:"current_mode,omitempty"`
	TargetMode           string           `json:"target_mode,omitempty"`
	ComputerState        ComputerState    `json:"computer_state,omitempty"`
	PortConflicts        []PortConflict   `json:"port_conflicts,omitempty"`
}

type Plan struct {
	BaseRevision         int64    `json:"base_revision"`
	SourceRevision       int64    `json:"source_revision,omitempty"`
	Changes              []Change `json:"changes"`
	Groups               []Group  `json:"groups"`
	Confirmation         string   `json:"confirmation"`
	RequiresConfirmation bool     `json:"requires_confirmation,omitempty"`
	PrepareComputer      bool     `json:"prepare_computer,omitempty"`
}

type UnitState struct {
	Unit           string `json:"unit"`
	SourceRevision int64  `json:"source_revision"`
	Status         string `json:"status"`
	Error          string `json:"error,omitempty"`
	// Reason is a stable code consoles translate instead of the Error text;
	// Details carries the rejected input (for mounts: rule, path, conflicts).
	Reason  string            `json:"reason,omitempty"`
	Details map[string]string `json:"details,omitempty"`
}

type Operation struct {
	ID              string               `json:"operation_id"`
	BaseRevision    int64                `json:"base_revision"`
	TargetRevision  int64                `json:"target_revision"`
	Plan            Plan                 `json:"plan"`
	Status          string               `json:"status"`
	Units           []UnitState          `json:"units"`
	Cancelable      bool                 `json:"cancelable"`
	CreatedAt       string               `json:"created_at"`
	UpdatedAt       string               `json:"updated_at"`
	Restart         *RestartOutcome      `json:"restart,omitempty"`
	MCPReconnect    *MCPReconnectOutcome `json:"mcp_reconnect,omitempty"`
	DetailsArchived bool                 `json:"details_archived,omitempty"`
	ArchivedKind    string               `json:"archived_kind,omitempty"`
}

const maxOperationReceiptBytes = 512

// operationReceipt is metadata only. The original key and digest remain in the
// SQL envelope; neither a plan nor an outcome capable of authorizing work is kept.
type operationReceipt struct {
	ID              string `json:"operation_id"`
	BaseRevision    int64  `json:"base_revision"`
	TargetRevision  int64  `json:"target_revision"`
	Status          string `json:"status"`
	Cancelable      bool   `json:"cancelable"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
	DetailsArchived bool   `json:"details_archived"`
	ArchivedKind    string `json:"archived_kind"`
}

func (op Operation) MarshalJSON() ([]byte, error) {
	if op.DetailsArchived {
		return json.Marshal(operationReceipt{op.ID, op.BaseRevision, op.TargetRevision, op.Status, false, op.CreatedAt, op.UpdatedAt, true, op.ArchivedKind})
	}
	type detailedOperation Operation
	return json.Marshal(detailedOperation(op))
}

type View struct {
	Revision             int64                `json:"revision"`
	BootID               string               `json:"boot_id"`
	Generation           uint64               `json:"generation"`
	Desired              json.RawMessage      `json:"desired"`
	Effective            json.RawMessage      `json:"effective"`
	DesiredComputerMCP   []string             `json:"desired_computer_mcp,omitempty"`
	EffectiveComputerMCP []string             `json:"effective_computer_mcp,omitempty"`
	Fields               []Field              `json:"fields"`
	Units                []UnitState          `json:"units"`
	Operation            *Operation           `json:"operation,omitempty"`
	DrainRemaining       *int                 `json:"drain_remaining,omitempty"`
	StorageReady         bool                 `json:"storage_ready"`
	Recovery             bool                 `json:"recovery"`
	RestartAvailable     bool                 `json:"restart_available"`
	Schema               int                  `json:"schema_version"`
	ComputerPreparation  *ComputerPreparation `json:"computer_preparation,omitempty"`
}

type RuntimeState struct {
	Generation        uint64         `json:"generation"`
	Active            map[string]int `json:"active"`
	ComputerExists    bool           `json:"computer_exists"`
	ComputerID        string         `json:"computer_id"`
	MaintenanceBusy   bool           `json:"maintenance_busy"`
	MCPPendingCleanup []string       `json:"mcp_pending_cleanup,omitempty"`
}

var ErrRuntimeUnavailable = errors.New("runtime component unavailable after an irreversible change")
var ErrDrainTimeout = errors.New("runtime drain budget exhausted")

// Progress persists ordinary lifecycle phases. Resource boundaries must use
// ComputerIntent/ComputerReceipt or MCPAdmissionIntent/MCPAdmissionClosed.
// A caller must stop before the side effect if recording its intent fails.
type Progress func(status string, irreversible bool) error

type ModeSupport struct {
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
}

type ModeValidator interface {
	ValidateMode(context.Context, *config.Config) error
}

// CandidateValidator rejects a target before it is confirmed or persisted,
// using the same checks the apply would run. It must be read-only: a preview
// must never touch runtime state.
type CandidateValidator interface {
	ValidateCandidate(context.Context, *config.Config) error
}

type Runtime interface {
	Inspect() RuntimeState
	Apply(context.Context, Group, *config.Config, Progress) error
}

// StagedRuntime holds newly eligible MCP connections until the result commits.
// The returned function settles the attempt and releases its maintenance lease.
type StagedRuntime interface {
	ApplyStaged(context.Context, Group, *config.Config, Progress) (settle func(committed bool), err error)
}

// RuntimeMaintenance optionally exposes the in-process maintenance gate
// without running inventory or dependency probes from a settings write.
type RuntimeMaintenance interface {
	MaintenanceBusy() bool
}

func timestamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }
