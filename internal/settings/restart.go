package settings

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"reflect"
	"sort"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/storage"
)

type RestartRequest struct {
	Revision       int64  `json:"revision"`
	BootID         string `json:"boot_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

type RestartOutcome struct {
	BootID             string `json:"boot_id"`
	ResultBootID       string `json:"result_boot_id,omitempty"`
	ListenerChanged    bool   `json:"listener_changed"`
	AdminOriginChanged bool   `json:"admin_origin_changed"`
	ErrorType          string `json:"error_type,omitempty"`
	Message            string `json:"message,omitempty"`
}

// RestartCheck identifies preflight failures without serializing system errors.
type RestartCheck string

const (
	RestartConfigCheck   RestartCheck = "config"
	RestartAuthCheck     RestartCheck = "auth"
	RestartListenerCheck RestartCheck = "listener"
	RestartLogCheck      RestartCheck = "logging"
	RestartRuntimeCheck  RestartCheck = "runtime"
)

// RestartHooks are installed only when a process manager has opted into replacing
// this process after graceful exit. Stop requests that exit; Drain prevents new
// work until its release function runs. A successful stop keeps admission closed
// and the shared lease held for the remainder of the process lifetime.
type RestartHooks struct {
	Context     context.Context
	Maintenance *inflight.Maintenance
	Preflight   func(context.Context, *config.Config, *config.Config) RestartCheck
	Drain       func(context.Context) (release func(), err error)
	DrainBudget time.Duration
	Stop        func() error
}

func (h RestartHooks) available() bool {
	return h.Context != nil && h.Context.Err() == nil && h.Maintenance != nil && h.Preflight != nil && h.Drain != nil && h.DrainBudget > 0 && h.Stop != nil
}

func (s *Service) SetRestartHooks(hooks RestartHooks) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restart = hooks
}

func changedColdUnits(current, candidate *config.Config, units map[string]UnitState) []UnitState {
	out := []UnitState{}
	for key, unit := range units {
		if unit.Status != "pending_restart" {
			continue
		}
		before, _ := project(current, key)
		after, _ := project(candidate, key)
		if !bytes.Equal(before, after) {
			out = append(out, unit)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Unit < out[j].Unit })
	return out
}

func restartPlan(revision int64, current, candidate *config.Config, units []UnitState) Plan {
	plan := Plan{BaseRevision: revision, Changes: []Change{}, Groups: []Group{}}
	before, _ := object(current)
	after, _ := object(candidate)
	for _, u := range units {
		group := Group{Key: u.Unit, Units: []string{u.Unit}, Strategy: "C", Warnings: []string{}}
		plan.Groups = append(plan.Groups, group)
		for _, field := range fields {
			if field.Unit == u.Unit && !reflect.DeepEqual(getPath(before, field.Path), getPath(after, field.Path)) {
				plan.Changes = append(plan.Changes, Change{Path: field.Path, Unit: field.Unit, Strategy: field.Strategy, Sensitive: field.Sensitive})
			}
		}
	}
	return plan
}

func (s *Service) pendingRestartUnits(ctx context.Context) map[string]UnitState {
	if s.effective == nil || !s.db.IsReady() {
		return nil
	}
	for _, key := range unitKeys(s.desired) {
		if !coldUnit(key) {
			continue
		}
		wanted, _ := project(s.desired, key)
		effective, _ := project(s.effective, key)
		if bytes.Equal(wanted, effective) {
			continue
		}
		units := map[string]UnitState{}
		candidate, err := s.loadStartupConfig(ctx, true, units)
		if err != nil {
			return nil // Keep Settings available to repair an invalid candidate.
		}
		pending := map[string]UnitState{}
		for _, unit := range changedColdUnits(s.effective, candidate, units) {
			pending[unit.Unit] = unit
		}
		return pending
	}
	return nil
}

func (s *Service) Restart(ctx context.Context, req RestartRequest) (*Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return nil, err
	}
	if !validIdempotencyKey(req.IdempotencyKey) {
		return nil, problem(422, "invalid_idempotency_key", "Supply an idempotency key before requesting a restart.")
	}
	hash := digest(struct {
		Kind string
		RestartRequest
	}{"restart", req})
	if op, err := s.existing(ctx, req.IdempotencyKey, hash); err != nil || op != nil {
		return op, err
	}
	hooks := s.restart
	if !hooks.available() {
		return nil, problem(409, "restart_unmanaged", "Restart the service using your process manager or maintenance procedure.")
	}
	if s.bootID != req.BootID {
		return nil, problem(409, "boot_conflict", "The service has restarted; reload Settings before trying again.")
	}
	if err := s.verifyRevision(req.Revision); err != nil {
		return nil, err
	}
	if s.active != nil {
		e := problem(409, "maintenance_busy", "Wait for the current settings or restart operation to finish.")
		e.OperationID = s.active.ID
		return nil, e
	}
	lease := hooks.Maintenance.TryAcquire()
	if lease == nil {
		return nil, problem(409, "maintenance_busy", "An instance maintenance operation is running.")
	}
	started := false
	defer func() {
		if !started {
			lease.Release()
		}
	}()
	units := map[string]UnitState{}
	candidate, err := s.loadStartupConfig(ctx, true, units)
	if err != nil {
		return nil, err
	}
	targets := changedColdUnits(s.effective, candidate, units)
	if len(targets) == 0 {
		return nil, problem(409, "no_pending_restart", "No authorized cold settings are pending. Apply and confirm the saved settings first.")
	}
	op, err := newOperation(restartPlan(s.revision, s.effective, candidate, targets), s.revision)
	if err != nil {
		return nil, safeError(err)
	}
	op.Restart = &RestartOutcome{BootID: s.bootID, ListenerChanged: candidate.ListenAddr() != s.effective.ListenAddr(), AdminOriginChanged: candidate.Auth.AdminOrigin != s.effective.Auth.AdminOrigin}
	op.Units = targets
	setRestartPhase(op, "preparing", "", "")
	if err := s.db.Write(ctx, func(conn *sql.Conn) error { return insertOperation(ctx, conn, op, req.IdempotencyKey, hash) }); err != nil {
		return nil, safeError(err)
	}
	workerCtx, cancel := context.WithCancel(hooks.Context)
	s.active, s.cancel = op, cancel
	s.worker.Add(1)
	started = true
	go s.runRestart(workerCtx, hooks, op, s.effective.Clone(), candidate, lease)
	return cloneOperation(op), nil
}

func setRestartPhase(op *Operation, status, kind, message string) {
	op.Status = status
	op.Restart.ErrorType, op.Restart.Message = kind, message
	for i := range op.Units {
		op.Units[i].Status, op.Units[i].Error = status, message
	}
}

func (s *Service) persistRestartPhase(op *Operation, status, kind, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	setRestartPhase(op, status, kind, message)
	ctx, cancel := context.WithTimeout(context.Background(), storage.BusyTimeout)
	defer cancel()
	return s.db.Write(ctx, func(conn *sql.Conn) error { return updateOperation(ctx, conn, op) })
}

func (s *Service) runRestart(ctx context.Context, hooks RestartHooks, op *Operation, current, candidate *config.Config, lease *inflight.Lease) {
	defer s.worker.Done()
	var release func()
	handoff := false
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.cancel()
		s.cancel = nil
		if !handoff {
			if release != nil {
				release()
			}
			lease.Release()
			s.active = nil
		}
	}()
	interrupted := func() bool {
		if ctx.Err() == nil {
			return false
		}
		_ = s.persistRestartPhase(op, "interrupted", "shutdown_interrupted", "The process was already shutting down; no restart was requested.")
		return true
	}
	if interrupted() {
		return
	}
	preflightCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	check := hooks.Preflight(preflightCtx, current, candidate)
	preflightErr := preflightCtx.Err()
	cancel()
	if interrupted() {
		return
	}
	if check != "" || preflightErr != nil {
		message := "The authorized startup configuration failed preflight. No restart was requested."
		kind := "restart_preflight_failed"
		switch check {
		case RestartAuthCheck:
			kind, message = "restart_auth_unavailable", "The startup authentication file is missing or unsafe. No restart was requested."
		case RestartListenerCheck:
			kind, message = "restart_listener_unavailable", "The new listener could not be bound while the current service is running. Check the target address and port or arrange manual maintenance."
		case RestartLogCheck:
			kind, message = "restart_log_unavailable", "A startup log destination is unsafe or not writable. No restart was requested."
		case RestartRuntimeCheck:
			kind, message = "restart_runtime_unavailable", "A startup execution dependency failed preflight. No restart was requested."
		}
		_ = s.persistRestartPhase(op, "failed", kind, message)
		return
	}
	if s.persistRestartPhase(op, "draining", "", "") != nil {
		return
	}
	drainCtx, stopDrain := context.WithTimeout(ctx, hooks.DrainBudget)
	var err error
	release, err = hooks.Drain(drainCtx)
	if err == nil {
		err = drainCtx.Err()
	}
	stopDrain()
	if interrupted() {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		_ = s.persistRestartPhase(op, "pending_restart", "drain_timeout", "In-flight work did not finish within the drain budget. Admission resumed; nothing was stopped. Retry explicitly when the service is idle.")
		return
	}
	if err != nil || release == nil {
		_ = s.persistRestartPhase(op, "failed", "restart_drain_failed", "The service could not safely drain in-flight work. No restart was requested.")
		return
	}
	if s.persistRestartPhase(op, "restarting", "", "") != nil || interrupted() || !s.db.IsReady() {
		return
	}
	if hooks.Stop() != nil {
		_ = s.persistRestartPhase(op, "failed", "restart_stop_failed", "The process could not request graceful shutdown. Check the process manager before retrying.")
		return
	}
	handoff = true
}

// RecordRestartBootFailure records that a replacement boot could not activate
// the target. It does not consume the original cold authorization.
func (s *Service) RecordRestartBootFailure(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return safeIfError(s.db.Write(ctx, func(conn *sql.Conn) error {
		if err := s.reconcileMCPReconnects(ctx, conn); err != nil {
			return err
		}
		return s.reconcileRestarts(ctx, conn, false)
	}))
}

func (s *Service) reconcileRestarts(ctx context.Context, conn *sql.Conn, activated bool) error {
	rows, err := conn.QueryContext(ctx, `SELECT `+operationEnvelope+` FROM settings_operations WHERE status IN ('preparing','draining','restarting') AND json_type(record_json,'$.restart') = 'object'`)
	if err != nil {
		return err
	}
	var ops []*Operation
	for rows.Next() {
		op, err := decodeOperationRow(rows)
		if err != nil || op.Restart == nil || op.Restart.BootID == "" || len(op.Units) == 0 {
			rows.Close()
			return storage.ErrUnavailable
		}
		for _, u := range op.Units {
			if !coldUnit(u.Unit) || u.SourceRevision < 1 || u.SourceRevision > op.TargetRevision {
				rows.Close()
				return storage.ErrUnavailable
			}
		}
		if op.Restart.BootID != s.bootID {
			ops = append(ops, op)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, op := range ops {
		op.Restart.ResultBootID = s.bootID
		switch {
		case op.Status != "restarting":
			setRestartPhase(op, "interrupted", "restart_interrupted", "The previous process ended before the restart was committed.")
		case !activated:
			setRestartPhase(op, "failed", "restart_activation_failed", "The replacement boot could not activate the target. Inspect recovery or service logs.")
		default:
			op.Status = "applied"
			for i := range op.Units {
				u := &op.Units[i]
				current := s.units[u.Unit]
				if current.Status == "applied" && current.SourceRevision == u.SourceRevision {
					u.Status = "applied"
				} else {
					u.Status, u.Error = "superseded", "The replacement boot did not activate this target revision."
					op.Status = "failed"
					op.Restart.ErrorType, op.Restart.Message = "restart_target_not_applied", "The service restarted, but not all requested targets were activated."
				}
			}
		}
		if err := updateOperation(ctx, conn, op); err != nil {
			return err
		}
	}
	return nil
}
