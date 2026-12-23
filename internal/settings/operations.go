package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"reflect"
	"slices"
	"strings"

	"agentcomputer/internal/config"
	"agentcomputer/internal/storage"
)

func (s *Service) existing(ctx context.Context, key, hash string) (*Operation, error) {
	var op *Operation
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		var stored, id string
		err := tx.QueryRowContext(ctx, "SELECT request_digest,operation_id FROM settings_operations WHERE idempotency_key=?", key).Scan(&stored, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if stored != hash {
			return problem(409, "idempotency_conflict", "This idempotency key was already used for a different request.")
		}
		op, err = readOperation(ctx, tx, id)
		return err
	})
	return op, safeIfError(err)
}

func insertOperation(ctx context.Context, conn *sql.Conn, op *Operation, key, hash string) error {
	return insertOperationRecord(ctx, conn, op, key, hash, false)
}

func insertOperationRecord(ctx context.Context, conn *sql.Conn, op *Operation, key, hash string, workerActive bool) error {
	if op.DetailsArchived {
		return storage.ErrUnavailable
	}
	body, err := json.Marshal(op)
	if err != nil || len(body) > MaxPayloadBytes {
		return storage.ErrUnavailable
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO settings_operations(operation_id,idempotency_key,request_digest,base_revision,target_revision,record_json,status,created_at,updated_at,worker_active,cold_pending)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, op.ID, key, hash, op.BaseRevision, op.TargetRevision, string(body), op.Status, op.CreatedAt, op.UpdatedAt, workerActive, hasPendingCold(op))
	if err != nil {
		return err
	}
	// Only the row displaced by this insertion can newly age out of the window.
	return archiveOperationDetails(ctx, conn, `AND rowid=(SELECT rowid FROM settings_operations ORDER BY rowid DESC LIMIT 1 OFFSET ?)`, recentOperationLimit)
}

func newOperation(plan Plan, target int64) (*Operation, error) {
	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := timestamp()
	op := &Operation{ID: id, BaseRevision: plan.BaseRevision, TargetRevision: target, Plan: plan, Status: "pending", Units: []UnitState{}, CreatedAt: now, UpdatedAt: now}
	for _, g := range plan.Groups {
		for _, key := range g.Units {
			op.Units = append(op.Units, UnitState{Unit: key, SourceRevision: target, Status: "pending"})
		}
	}
	return op, nil
}

func (s *Service) Save(ctx context.Context, req Request) (*Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return nil, err
	}
	if !validIdempotencyKey(req.IdempotencyKey) {
		return nil, problem(422, "invalid_idempotency_key", "Supply an idempotency key before submitting settings.")
	}
	hash := digest(req)
	if op, err := s.existing(ctx, req.IdempotencyKey, hash); err != nil || op != nil {
		return op, err
	}
	if req.ApplyScope != "" {
		return nil, problem(422, "invalid_scope", "An apply scope is only supported for saved settings.")
	}
	var c *config.Config
	var plan Plan
	if req.Scope == "restore" {
		candidate, preview, err := s.planRestore(ctx, req)
		if err != nil {
			return nil, err
		}
		c, plan = candidate, preview
	} else {
		if req.SourceRevision != 0 {
			return nil, unexpectedSourceRevision()
		}
		candidate, selected, err := s.candidate(req)
		if err != nil {
			return nil, err
		}
		c, plan = candidate, s.makePlan(candidate, selected, s.revision)
		plan.RequiresConfirmation = plan.RequiresConfirmation || len(req.DefaultServers) != 0
	}
	if err := s.validateCandidate(ctx, c, plan); err != nil {
		return nil, err
	}
	if req.Apply {
		if plan.PrepareComputer {
			return nil, problem(409, "computer_preparation_required", "Save the target and prepare the official image before applying.")
		}
		if err := modePlanError(plan); err != nil {
			return nil, err
		}
	}
	// Restore planning already validates its save-only mode selection.
	if req.Scope != "restore" {
		if err := s.validateModeTarget(ctx, c, plan, req.Apply); err != nil {
			return nil, err
		}
	}
	if err := s.busyError(); err != nil {
		return nil, err
	}
	disableApplication := req.Apply && req.Scope == "mcp" && slices.ContainsFunc(plan.Groups, func(group Group) bool {
		return slices.ContainsFunc(group.Units, func(unit string) bool {
			name, part, mcp := ParseMCPUnit(unit)
			entry, present := c.MCPServers[name]
			current, running := s.effective.MCPServers[name]
			return mcp && part == "admission" && (!present || !entry.IsEnabled()) && (s.manualMCPRetirement(unit, c) || running && current.IsEnabled())
		})
	})
	if len(plan.Changes) == 0 && !disableApplication {
		return nil, problem(422, "no_changes", "There are no unsaved changes in this group.")
	}
	if (plan.RequiresConfirmation || req.Apply && confirmationRequired(plan)) && req.Confirmation != plan.Confirmation {
		return nil, invalidConfirmation()
	}
	// Derived cross-group changes must be explicitly included in the preview confirmation, even for save-only requests.
	for _, change := range plan.Changes {
		if req.Scope != "mcp" && strings.HasPrefix(change.Path, "mcpServers.") && req.Confirmation != plan.Confirmation {
			return nil, invalidConfirmation()
		}
	}
	body, err := encode(c)
	if err != nil {
		return nil, safeError(err)
	}
	op, err := newOperation(plan, s.revision+1)
	if err != nil {
		return nil, safeError(err)
	}
	// Changes tracks Desired-to-Desired field changes, including fields outside
	// the apply groups. The groups instead compare with Effective and cannot
	// establish whether an approval survived this save.
	changedCold := map[string]bool{}
	for _, change := range plan.Changes {
		if coldUnit(change.Unit) {
			changedCold[change.Unit] = true
		}
	}
	err = s.db.Write(ctx, func(conn *sql.Conn) error {
		var current int64
		if err := conn.QueryRowContext(ctx, "SELECT desired_revision FROM settings_meta WHERE singleton=1").Scan(&current); err != nil {
			return err
		}
		if current != req.BaseRevision {
			return problem(409, "revision_conflict", "Settings changed; reload the baseline and preview your draft again.")
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO settings_revisions(revision,parent_revision,payload_version,config_json,created_at,source) VALUES(?,?,?,?,?,?)`, op.TargetRevision, current, PayloadVersion, string(body), op.CreatedAt, req.Scope); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE settings_meta SET desired_revision=? WHERE singleton=1", op.TargetRevision); err != nil {
			return err
		}
		// A save-only restore starts a new authorization boundary even for
		// cold units whose values the restore did not change.
		if len(changedCold) != 0 || req.Scope == "restore" {
			if err := supersedeColdOperations(ctx, conn, "", func(unit string) bool {
				return req.Scope == "restore" || changedCold[unit]
			}); err != nil {
				return err
			}
		}
		if err := insertOperationRecord(ctx, conn, op, req.IdempotencyKey, hash, req.Apply && s.runtime != nil); err != nil {
			return err
		}
		return pruneSnapshots(ctx, conn)
	})
	if err != nil {
		return nil, safeError(err)
	}
	s.desired = c
	s.revision = op.TargetRevision
	if s.preparation != nil {
		s.preparation.cancel()
		s.preparation = nil
	}
	if req.Apply {
		if err := s.startLocked(op, c, ""); err != nil {
			return cloneOperation(op), nil
		}
	}
	return cloneOperation(op), nil
}

func (s *Service) ApplySaved(ctx context.Context, req ApplyRequest) (*Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return nil, err
	}
	if !validIdempotencyKey(req.IdempotencyKey) {
		return nil, problem(422, "invalid_idempotency_key", "Supply an idempotency key before applying settings.")
	}
	hash := digest(req)
	if op, err := s.existing(ctx, req.IdempotencyKey, hash); err != nil || op != nil {
		return op, err
	}
	if err := s.verifyRevision(req.Revision); err != nil {
		return nil, err
	}
	plan, err := s.planSaved(req.ApplyScope)
	if err != nil {
		return nil, err
	}
	if err := modePlanError(plan); err != nil {
		return nil, err
	}
	if err := s.validateModeTarget(ctx, s.desired, plan, true); err != nil {
		return nil, err
	}
	if err := s.busyError(); err != nil {
		return nil, err
	}
	imageID, err := s.verifyComputerPreparation(plan, req)
	if err != nil {
		return nil, err
	}
	if !plan.PrepareComputer && (plan.RequiresConfirmation || confirmationRequired(plan)) && req.Confirmation != plan.Confirmation {
		return nil, invalidConfirmation()
	}
	op, err := newOperation(plan, s.revision)
	if err != nil {
		return nil, safeError(err)
	}
	if err := s.db.Write(ctx, func(conn *sql.Conn) error {
		return insertOperationRecord(ctx, conn, op, req.IdempotencyKey, hash, s.runtime != nil)
	}); err != nil {
		return nil, safeError(err)
	}
	if imageID != "" {
		s.preparation = nil
	}
	s.startLocked(op, s.desired, imageID)
	return cloneOperation(op), nil
}

func (s *Service) startLocked(op *Operation, target *config.Config, imageID string) error {
	if s.runtime == nil {
		return problem(503, "runtime_unavailable", "The runtime is not ready for settings application.")
	}
	ctx, cancel := context.WithCancel(context.Background())
	if imageID != "" {
		ctx = context.WithValue(ctx, imagePreparationKey{}, imageID)
	}
	s.active = op
	s.cancel = cancel
	op.Cancelable = true
	s.worker.Add(1)
	go s.run(ctx, op, target.Clone())
	return nil
}

func (s *Service) persist(op *Operation) error {
	return s.db.Write(context.Background(), func(conn *sql.Conn) error { return updateOperation(context.Background(), conn, op) })
}

// Supersession is durable at the point of the Desired change, before an
// intervening snapshot can be pruned. Re-approval uses the same mechanism to
// keep at most one pending approval per cold unit.
func supersedeColdOperations(ctx context.Context, conn *sql.Conn, exceptID string, matches func(string) bool) error {
	ops, err := loadStoredOperations(ctx, conn, pendingColdOperations+` AND operation_id<>?`, exceptID)
	if err != nil {
		return err
	}
	for _, op := range ops {
		changed := false
		for i := range op.Units {
			u := &op.Units[i]
			if u.Status == "pending_restart" && matches(u.Unit) {
				u.Status, u.Error = "superseded", ""
				changed = true
			}
		}
		if changed {
			op.Status = resourceOperationStatus(op.Units)
			if err := updateOperation(ctx, conn, op); err != nil {
				return err
			}
		}
	}
	return nil
}

func setGroupStatus(op *Operation, group Group, status, message string) {
	setGroupUnits(op, group, func(u *UnitState) {
		u.Status, u.Error, u.Reason, u.Details = status, message, "", nil
	})
}

// rejectionDetail is implemented by validation errors that can name the exact
// input they refused, so a stored unit can explain itself without the generic
// component message.
type rejectionDetail interface {
	error
	Rejection() (rule, path, conflicts string)
}

// rejectionOf converts a wrapped validation error into the unit reason and
// details consoles translate. It reports false for errors that carry no detail.
func rejectionOf(err error) (reason string, details map[string]string, message string, ok bool) {
	var detail rejectionDetail
	if !errors.As(err, &detail) {
		return "", nil, "", false
	}
	rule, path, conflicts := detail.Rejection()
	details = map[string]string{"rule": rule}
	if path != "" {
		details["path"] = path
	}
	if conflicts != "" {
		details["conflicts"] = conflicts
	}
	return "invalid_defaults", details, "The target was rejected: " + detail.Error(), true
}

func setGroupUnits(op *Operation, group Group, apply func(*UnitState)) {
	selected := map[string]bool{}
	for _, unit := range group.Units {
		selected[unit] = true
	}
	for i := range op.Units {
		if selected[op.Units[i].Unit] {
			if _, mcp := mcpAdmissionName(op.Units[i].Unit); mcp {
				if op.Units[i].Status == "pending_cleanup" || op.Units[i].Status == mcpCleanupCompleteStatus {
					// Only resource checkpoints can advance these independently
					// published facts.
					continue
				}
			}
			apply(&op.Units[i])
		}
	}
}

func (s *Service) run(ctx context.Context, op *Operation, target *config.Config) {
	defer s.worker.Done()
	defer func() {
		s.mu.Lock()
		if s.cancel != nil {
			s.cancel()
		}
		s.active, s.cancel = nil, nil
		s.mu.Unlock()
	}()
	for _, group := range op.Plan.Groups {
		s.mu.Lock()
		if !s.db.IsReady() {
			s.mu.Unlock()
			return
		}
		if ctx.Err() != nil {
			setGroupStatus(op, group, "canceled", "The application attempt was canceled; saved targets were not reverted.")
			op.Status = "canceled"
			op.Cancelable = false
			s.persist(op)
			s.mu.Unlock()
			continue
		}
		if group.Strategy == "C" {
			setGroupStatus(op, group, "pending_restart", "")
			op.Status = "pending_restart"
			writeCtx := context.Background()
			if err := s.db.Write(writeCtx, func(conn *sql.Conn) error {
				// Authorize only while this target is still Desired. Otherwise a
				// stale worker could publish after the save that invalidated it.
				var current int64
				if err := conn.QueryRowContext(writeCtx, `SELECT desired_revision FROM settings_meta WHERE singleton=1`).Scan(&current); err != nil {
					return err
				}
				if current != op.TargetRevision {
					return storage.ErrUnavailable
				}
				if err := supersedeColdOperations(writeCtx, conn, op.ID, func(unit string) bool {
					return slices.Contains(group.Units, unit)
				}); err != nil {
					return err
				}
				return updateOperation(writeCtx, conn, op)
			}); err != nil {
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			continue
		}
		if slices.Contains(group.Units, "mode") {
			blockers := s.modeMCPBlockers(target, s.inspectPlanRuntime())
			if err := MCPModeError(blockers); err != nil {
				setGroupStatus(op, group, "failed", err.Error())
				op.Status = resourceOperationStatus(op.Units)
				persistErr := s.persist(op)
				s.mu.Unlock()
				if persistErr != nil {
					return
				}
				continue
			}
		}
		computerBlocked := group.Key == "environment" || group.Key == "computer_languages"
		_, computerUnresolved := s.resources[computerBoundaryKey]
		blockedStatus, blockedMessage := "", ""
		if computerUnresolved && computerBlocked {
			blockedStatus, blockedMessage = "unavailable", computerUncertain
		} else if s.blockedByMCPReplacement(group, target) {
			blockedStatus, blockedMessage = "unavailable", mcpReplacementUncertain
		} else if s.blockedByMCPCleanup(group) {
			blockedStatus, blockedMessage = "pending_cleanup", "A previous MCP denial or cleanup is unconfirmed. Confirm cleanup before applying changes to the affected server."
		}
		if blockedStatus != "" {
			setGroupStatus(op, group, blockedStatus, blockedMessage)
			op.Status = resourceOperationStatus(op.Units)
			persistErr := s.persist(op)
			s.mu.Unlock()
			if persistErr != nil {
				return
			}
			continue
		}
		op.Status = "preparing"
		setGroupStatus(op, group, "preparing", "")
		if err := s.persist(op); err != nil {
			s.mu.Unlock()
			return
		}
		candidate, err := mergeConfigUnits(s.effective, target, group.Units, s.location)
		if err != nil {
			setGroupStatus(op, group, "failed", "This group conflicts with the running configuration; apply its dependent changes together.")
			op.Status = "failed"
			persistErr := s.persist(op)
			s.mu.Unlock()
			if persistErr != nil {
				return
			}
			continue
		}
		for key, boundary := range s.resources {
			if !slices.Contains(group.Units, key) {
				boundary.overlayMCP(candidate)
			}
		}
		// Validate only this group's merged target before any runtime effects.
		if err := s.validateModeTarget(ctx, candidate, Plan{Groups: []Group{group}}, true); err != nil {
			setGroupStatus(op, group, "failed", err.Error())
			op.Status = resourceOperationStatus(op.Units)
			persistErr := s.persist(op)
			s.mu.Unlock()
			if persistErr != nil {
				return
			}
			continue
		}
		expectedClosures := group.MCPAdmissionClosures(s.effective, candidate)
		runtime := s.runtime
		acceptProgress := true
		s.mu.Unlock()
		progress := func(status string, irreversible bool) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if !acceptProgress {
				return invalidProgress()
			}
			if !s.db.IsReady() {
				return storage.ErrUnavailable
			}
			if ctx.Err() != nil && op.Cancelable {
				return ctx.Err()
			}
			if body, ok := strings.CutPrefix(status, "resource:"); ok {
				var event resourceProgress
				if !irreversible || len(body) > 2048 || json.Unmarshal([]byte(body), &event) != nil {
					return invalidProgress()
				}
				return s.recordResourceProgress(op, group, candidate, event)
			}
			if status != "preparing" && status != "draining" && status != "applying" || irreversible && group.Strategy == "R" {
				return invalidProgress()
			}
			if irreversible {
				op.Cancelable = false
			}
			op.Status = status
			setGroupStatus(op, group, status, "")
			return s.persist(op)
		}
		var settle func(bool)
		if staged, ok := runtime.(StagedRuntime); ok {
			settle, err = staged.ApplyStaged(ctx, group, candidate, progress)
		} else {
			err = runtime.Apply(ctx, group, candidate, progress)
		}
		s.mu.Lock()
		acceptProgress = false
		if !s.db.IsReady() {
			if settle != nil {
				settle(false)
			}
			s.mu.Unlock()
			return
		}
		if err == nil {
			err = s.verifyResourceResult(op, group, expectedClosures)
		}
		if err != nil {
			persistErr := s.finishFailedGroup(op, group, err)
			if settle != nil {
				settle(false)
			}
			s.mu.Unlock()
			if persistErr != nil {
				return
			}
			continue
		}
		err = s.finishAppliedGroup(op, group, target, candidate)
		if settle != nil {
			settle(err == nil)
		}
		s.mu.Unlock()
		if err != nil {
			return
		}
	}
	s.mu.Lock()
	op.Status = resourceOperationStatus(op.Units)
	op.Cancelable = false
	writeCtx := context.Background()
	_ = s.db.Write(writeCtx, func(conn *sql.Conn) error {
		if err := finishConfigOperation(writeCtx, conn, op); err != nil {
			return err
		}
		return pruneSnapshots(writeCtx, conn)
	})
	s.mu.Unlock()
}

// finishFailedGroup leaves the effective projections and checkpoints alone.
// The only Computer boundary it can consume is a verified retained receipt.
func (s *Service) finishFailedGroup(op *Operation, group Group, applyErr error) error {
	status := "failed"
	message := "The component could not apply the target; inspect runtime health before retrying."
	switch {
	case errors.Is(applyErr, ErrRuntimeUnavailable):
		status, message = "unavailable", "The previous environment is unavailable after a component change. Inspect the resource and explicitly retry or recover it."
	case errors.Is(applyErr, ErrDrainTimeout):
		status, message = "pending", "Existing work did not finish within the drain budget. No replacement is scheduled automatically."
	case errors.Is(applyErr, context.DeadlineExceeded):
		message = "The component timed out while preparing or applying the target; inspect runtime health before retrying."
	case errors.Is(applyErr, context.Canceled):
		status, message = "canceled", "The application attempt was canceled; saved targets were not reverted."
	case errors.Is(applyErr, errMCPCleanupPending):
		status, message = "pending", mcpCleanupPendingMessage
	}
	b, found := s.resources[computerBoundaryKey]
	ownsComputer := found && b.opID == op.ID && b.group == group.Key
	retained := ownsComputer && b.phase == string(ComputerRetained) && validResourceBoundary(b, s.owner, op)
	if retained {
		status, message = "failed", "The original Computer was verified and kept; the replacement was not applied. Explicitly retry to apply the saved target."
	} else if ownsComputer {
		status, message = "unavailable", computerUncertain
	}

	var replacements []resourceBoundary
	for _, boundary := range s.resources {
		if boundary.kind == mcpReplacementKind && boundary.opID == op.ID && boundary.group == group.Key {
			replacements = append(replacements, boundary)
		}
	}
	if len(replacements) != 0 && !ownsComputer {
		status, message = "unavailable", mcpReplacementUncertain
	}
	reason, details := "", map[string]string(nil)
	if status == "failed" {
		if r, d, m, ok := rejectionOf(applyErr); ok {
			reason, details, message = r, d, m
		}
	}
	// Operators get the full error chain here; the stored unit carries only the
	// structured detail resolved above.
	log.Printf("[settings] event=apply_failed operation=%s group=%s units=%s status=%s error=%s",
		op.ID, group.Key, strings.Join(group.Units, ","), status, strings.ReplaceAll(applyErr.Error(), "\n", " "))
	nextOp := *op
	nextOp.Units = slices.Clone(op.Units)
	setGroupUnits(&nextOp, group, func(u *UnitState) {
		u.Status, u.Error, u.Reason, u.Details = status, message, reason, details
	})
	nextOp.Status = resourceOperationStatus(nextOp.Units)
	ctx := context.Background()
	if err := s.db.Write(ctx, func(conn *sql.Conn) error {
		if retained {
			stored, err := readOperation(ctx, conn, op.ID)
			if err != nil || stored.TargetRevision != op.TargetRevision || !reflect.DeepEqual(stored.Plan, op.Plan) || !validResourceBoundary(b, s.owner, stored) {
				return storage.ErrUnavailable
			}
			if err := deleteResourceBoundary(ctx, conn, b); err != nil {
				return err
			}
		}
		return updateOperation(ctx, conn, &nextOp)
	}); err != nil {
		if !op.Cancelable {
			s.db.FailClosed()
		}
		return err
	}
	*op = nextOp
	if retained {
		delete(s.resources, b.key)
	} else if ownsComputer {
		u := s.units[b.key]
		u.Status, u.Error = status, message
		s.units[b.key] = u
	}
	if len(replacements) != 0 {
		baseline := s.effective.Clone()
		for _, boundary := range replacements {
			boundary.overlayMCP(baseline)
			s.publishMCPReplacementState(boundary)
		}
		s.effective = baseline
		s.generation++
	}
	return nil
}

func (s *Service) finishAppliedGroup(op *Operation, group Group, target, candidate *config.Config) error {
	finished := s.finishingResources(op, group)
	nextOp := *op
	nextOp.Units = slices.Clone(op.Units)
	setGroupStatus(&nextOp, group, "applied", "")
	ctx := context.Background()
	err := s.db.Write(ctx, func(conn *sql.Conn) error {
		for _, b := range finished {
			if err := deleteResourceBoundary(ctx, conn, b); err != nil {
				return err
			}
			if b.kind != "computer" && b.kind != mcpReplacementKind && b.opID == op.ID && b.group == group.Key {
				status := "applied"
				if slices.ContainsFunc(op.Plan.Groups, func(other Group) bool {
					return other.Key != group.Key && slices.Contains(other.Units, b.key)
				}) {
					// A mode-only closure did not apply a separately planned
					// change to the server's admission definition.
					status = "pending"
				}
				if err := setMCPResourceStatus(&nextOp, b, status, ""); err != nil {
					return err
				}
			}
		}
		for _, unit := range group.Units {
			if err := writeCheckpoint(ctx, conn, target, unit, op.TargetRevision); err != nil {
				return err
			}
		}
		nextOp.Status = resourceOperationStatus(nextOp.Units)
		return updateOperation(ctx, conn, &nextOp)
	})
	if err != nil {
		// Resource publication cannot be rolled back by a failed result transaction.
		s.db.FailClosed()
		return err
	}
	*op = nextOp
	for _, b := range finished {
		delete(s.resources, b.key)
		if b.kind != "computer" && b.kind != mcpReplacementKind {
			u := s.units[b.key]
			u.Status, u.Error = "applied", ""
			s.units[b.key] = u
		}
	}
	for _, unit := range group.Units {
		s.units[unit] = UnitState{Unit: unit, SourceRevision: op.TargetRevision, Status: "applied"}
	}
	s.effective = candidate.Clone()
	s.generation++
	return nil
}

func (s *Service) Cancel(ctx context.Context, id string) (*Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil || s.active.ID != id {
		return nil, problem(409, "operation_not_cancelable", "This operation is not running or has already completed.")
	}
	if !s.active.Cancelable {
		return nil, problem(409, "operation_not_cancelable", "An irreversible step has started; inspect the operation result instead.")
	}
	s.cancel()
	return cloneOperation(s.active), nil
}
