package settings

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"agentcomputer/internal/inflight"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/storage"
)

const MCPReconnectScope = "mcp_reconnect"

type MCPReconnectTarget struct {
	BaseRevision int64  `json:"base_revision"`
	Server       string `json:"server"`
}

type MCPReconnectRequest struct {
	MCPReconnectTarget
	IdempotencyKey string `json:"idempotency_key"`
	Confirmation   string `json:"confirmation"`
}

type MCPReconnectOutcome struct {
	Server    string `json:"server"`
	ErrorType string `json:"error_type,omitempty"`
}

// ErrMCPReconnectStale means the intended definition no longer owns the
// lifecycle boundary. No connection was replaced by this operation.
var ErrMCPReconnectStale = errors.New("MCP reconnect target changed")

// MCPReconnectHooks address the installed definition, never a Settings target.
// Inspect is an in-memory snapshot of one service; Reconnect checks the same
// generation under the per-server lifecycle gate before closing admission.
type MCPReconnectHooks struct {
	Context     context.Context
	Gate        *inflight.Gate
	DrainBudget time.Duration
	Inspect     func(name string) (generation uint64, active int, available bool)
	Reconnect   func(ctx context.Context, name string, generation uint64, maxActive int, beforeRetire func(mcpclient.RetirementEvidence) error) (activate func(), err error)
}

func (h MCPReconnectHooks) available() bool {
	return h.Context != nil && h.Context.Err() == nil && h.Gate != nil && h.DrainBudget > 0 && h.Inspect != nil && h.Reconnect != nil
}

func (s *Service) SetMCPReconnectHooks(hooks MCPReconnectHooks) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mcpReconnect = hooks
}

func (s *Service) MCPReconnectAvailable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && !s.recovery && s.db.IsReady() && s.mcpReconnect.available()
}

func (s *Service) PreviewMCPReconnect(target MCPReconnectTarget) (Plan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return Plan{}, err
	}
	plan, _, err := s.planMCPReconnect(target)
	return plan, err
}

func (s *Service) planMCPReconnect(target MCPReconnectTarget) (Plan, uint64, error) {
	if err := s.verifyRevision(target.BaseRevision); err != nil {
		return Plan{}, 0, err
	}
	if target.Server == "" {
		return Plan{}, 0, problem(422, "invalid_mcp_server", "Select one valid MCP service name.")
	}
	if s.recovery || !s.mcpReconnect.available() {
		return Plan{}, 0, problem(409, "reconnect_unavailable", "MCP reconnect is not available in the current runtime.")
	}
	definition, ok := s.effective.MCPServers[target.Server]
	if !ok {
		return Plan{}, 0, problem(404, "mcp_server_not_found", "No running definition exists for this MCP service.")
	}
	_, pending := s.resources["mcp:"+target.Server+":admission"]
	_, replacing := s.resources[mcpReplacementKey(target.Server)]
	if pending || replacing || !definition.IsEnabled() || !definition.AppliesToMode(s.effective.Mode) {
		return Plan{}, 0, problem(409, "reconnect_unavailable", "This MCP service is disabled, not applicable, or awaiting cleanup.")
	}
	generation, active, available := s.mcpReconnect.Inspect(target.Server)
	if !available {
		return Plan{}, 0, problem(409, "reconnect_unavailable", "The running MCP definition is not available for reconnect.")
	}
	confirmation := digest(struct {
		Kind, Boot string
		Target     MCPReconnectTarget
		Generation uint64
		Active     int
	}{MCPReconnectScope, s.bootID, target, generation, active})
	unit := mcpReconnectUnit(target.Server)
	return Plan{
		BaseRevision: target.BaseRevision, Changes: []Change{}, Confirmation: confirmation, RequiresConfirmation: true,
		Groups: []Group{{Key: unit, Units: []string{unit}, Strategy: "R", Active: active, Confirmation: true,
			Warnings: []string{"New requests for this MCP service are paused while existing calls drain."}}},
	}, generation, nil
}

func mcpReconnectUnit(name string) string { return "mcp:" + name + ":reconnect" }

func (s *Service) ReconnectMCP(ctx context.Context, req MCPReconnectRequest) (*Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return nil, err
	}
	if !validIdempotencyKey(req.IdempotencyKey) {
		return nil, problem(422, "invalid_idempotency_key", "Supply an idempotency key before requesting MCP reconnect.")
	}
	hash := digest(struct {
		Kind string
		MCPReconnectRequest
	}{MCPReconnectScope, req})
	if op, err := s.existing(ctx, req.IdempotencyKey, hash); err != nil || op != nil {
		return op, err
	}
	if err := s.verifyRevision(req.BaseRevision); err != nil {
		return nil, err
	}
	if err := s.busyError(); err != nil {
		return nil, err
	}
	hooks := s.mcpReconnect
	if !hooks.available() || s.recovery {
		return nil, problem(409, "reconnect_unavailable", "MCP reconnect is not available in the current runtime.")
	}
	lease := hooks.Gate.Maintenance().TryAcquire()
	if lease == nil {
		return nil, problem(409, "maintenance_busy", "An instance maintenance operation is running.")
	}
	started := false
	defer func() {
		if !started {
			lease.Release()
		}
	}()
	plan, generation, err := s.planMCPReconnect(req.MCPReconnectTarget)
	if err != nil {
		return nil, err
	}
	if req.Confirmation != plan.Confirmation {
		return nil, invalidConfirmation()
	}
	op, err := newOperation(plan, s.revision)
	if err != nil {
		return nil, safeError(err)
	}
	op.MCPReconnect = &MCPReconnectOutcome{Server: req.Server}
	setMCPReconnectPhase(op, "draining", "", "")
	if err := s.db.Write(ctx, func(conn *sql.Conn) error {
		var revision int64
		if err := conn.QueryRowContext(ctx, "SELECT desired_revision FROM settings_meta WHERE singleton=1").Scan(&revision); err != nil {
			return err
		}
		if revision != req.BaseRevision {
			return problem(409, "revision_conflict", "Settings changed; reload and preview again.")
		}
		return insertOperation(ctx, conn, op, req.IdempotencyKey, hash)
	}); err != nil {
		return nil, safeError(err)
	}
	workerCtx, cancel := context.WithCancel(hooks.Context)
	s.active, s.cancel = op, cancel
	s.worker.Add(1)
	started = true
	go s.runMCPReconnect(workerCtx, hooks, op, generation, lease)
	return cloneOperation(op), nil
}

func (s *Service) runMCPReconnect(ctx context.Context, hooks MCPReconnectHooks, op *Operation, generation uint64, lease *inflight.Lease) {
	defer s.worker.Done()
	done := hooks.Gate.Begin()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.cancel()
		s.active, s.cancel = nil, nil
		done()
		lease.Release()
	}()
	if !s.db.IsReady() {
		return // The durable record will be marked interrupted at the next startup.
	}
	workCtx, cancel := context.WithTimeout(ctx, hooks.DrainBudget)
	name, group := op.MCPReconnect.Server, op.Plan.Groups[0]
	var activate func()
	err := workCtx.Err()
	if err == nil {
		activate, err = hooks.Reconnect(workCtx, name, generation, group.Active, func(evidence mcpclient.RetirementEvidence) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := workCtx.Err(); err != nil {
				return err
			}
			b, err := newMCPReplacementBoundary(op, group, name, evidence)
			if err != nil {
				return err
			}
			next := cloneOperation(op)
			setMCPReconnectPhase(next, "applying", "", "")
			return s.writeMCPReplacementIntent(workCtx, op, next, b)
		})
	}
	cancel()

	s.mu.Lock()
	defer s.mu.Unlock()
	b, hasIntent := s.resources[mcpReplacementKey(name)]
	hasIntent = hasIntent && b.opID == op.ID
	applied := err == nil && hasIntent && activate != nil
	next := cloneOperation(op)
	switch {
	case applied:
		setMCPReconnectPhase(next, "applied", "", "")
	case hooks.Context.Err() != nil:
		interruptMCPReconnect(next)
	case hasIntent || errors.Is(err, ErrRuntimeUnavailable):
		setMCPReconnectPhase(next, "unavailable", "reconnect_retirement_unverified", "The old connection could not be safely retired. No replacement was started; inspect service health.")
	case errors.Is(err, ErrMCPReconnectStale):
		setMCPReconnectPhase(next, "failed", "preview_expired", "The running definition or active calls changed. No connection was replaced; preview again.")
	case errors.Is(err, ErrDrainTimeout):
		setMCPReconnectPhase(next, "timed_out", "drain_timeout", "The drain did not complete within its time limit. The previous connection was not replaced.")
	case errors.Is(err, context.Canceled) && ctx.Err() != nil:
		setMCPReconnectPhase(next, "canceled", "reconnect_canceled", "The reconnect was canceled before closing the previous connection.")
	default:
		setMCPReconnectPhase(next, "failed", "reconnect_failed", "The service could not reconnect. Inspect its current status before retrying.")
	}
	persistCtx, stop := context.WithTimeout(context.Background(), storage.BusyTimeout)
	defer stop()
	if err := s.db.Write(persistCtx, func(conn *sql.Conn) error {
		if applied {
			if err := deleteResourceBoundary(persistCtx, conn, b); err != nil {
				return err
			}
		}
		return updateOperation(persistCtx, conn, next)
	}); err != nil {
		if hasIntent {
			s.db.FailClosed()
		}
		return
	}
	*op = *next
	if applied {
		delete(s.resources, b.key)
		activate()
	} else if hasIntent {
		baseline := s.effective.Clone()
		b.overlayMCP(baseline)
		s.effective = baseline
		s.publishMCPReplacementState(b)
		s.generation++
	}
}

func setMCPReconnectPhase(op *Operation, status, kind, message string) {
	op.Status, op.MCPReconnect.ErrorType = status, kind
	op.Cancelable = status == "draining"
	op.Units[0].Status, op.Units[0].Error = status, message
}

func interruptMCPReconnect(op *Operation) {
	setMCPReconnectPhase(op, "interrupted", "reconnect_interrupted", "The process ended without a confirmed reconnect result. The operation was not replayed; inspect the current connection.")
}

func (s *Service) reconcileMCPReconnects(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT `+operationEnvelope+` FROM settings_operations WHERE status IN ('draining','applying') AND json_type(record_json,'$.mcp_reconnect')='object'`)
	if err != nil {
		return err
	}
	var operations []*Operation
	for rows.Next() {
		op, err := decodeOperationRow(rows)
		if err != nil {
			rows.Close()
			return err
		}
		operations = append(operations, op)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, op := range operations {
		interruptMCPReconnect(op)
		if err := updateOperation(ctx, conn, op); err != nil {
			return err
		}
	}
	return nil
}

func validMCPReconnectRecord(op *Operation) bool {
	out := op.MCPReconnect
	if out == nil {
		return true
	}
	if out.Server == "" || op.Restart != nil || op.Cancelable != (op.Status == "draining") || op.BaseRevision != op.TargetRevision ||
		op.Plan.SourceRevision != 0 || !op.Plan.RequiresConfirmation || op.Plan.Confirmation == "" ||
		len(op.Plan.Changes) != 0 || len(op.Plan.Groups) != 1 || len(op.Units) != 1 {
		return false
	}
	unit := mcpReconnectUnit(out.Server)
	g, u := op.Plan.Groups[0], op.Units[0]
	if g.Key != unit || g.Strategy != "R" || !g.Confirmation || len(g.Units) != 1 || g.Units[0] != unit ||
		u.Unit != unit || u.SourceRevision != op.TargetRevision || u.Status != op.Status {
		return false
	}
	switch op.Status {
	case "draining", "applying", "applied":
		return out.ErrorType == "" && u.Error == ""
	case "timed_out", "failed", "unavailable", "interrupted", "canceled":
		return out.ErrorType != "" && u.Error != ""
	default:
		return false
	}
}
