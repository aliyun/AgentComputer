package settings

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/storage"
)

type Service struct {
	mu                 sync.Mutex
	db                 *storage.DB
	location           Location
	desired            *config.Config
	effective          *config.Config
	revision           int64
	initial            int64
	owner              string
	bootstrap          string
	bootID             string
	generation         uint64
	units              map[string]UnitState
	runtime            Runtime
	active             *Operation
	cancel             context.CancelFunc
	worker             sync.WaitGroup
	closed             bool
	recovery           bool
	resources          map[string]resourceBoundary
	computerResolution ComputerRecoveryAction
	restart            RestartHooks
	mcpReconnect       MCPReconnectHooks
	preparation        *computerPreparation
}

func newID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func New(ctx context.Context, db *storage.DB, l Location) (*Service, error) {
	if db == nil || !db.IsReady() {
		return nil, safeError(storage.ErrUnavailable)
	}
	if err := ValidateStored(ctx, db, l); err != nil {
		return nil, safeError(err)
	}
	// Compact legacy history only after validation, preserving every recovery pin.
	if err := db.Write(ctx, func(conn *sql.Conn) error { return pruneOperationDetails(ctx, conn) }); err != nil {
		return nil, safeError(err)
	}
	id, err := newID()
	if err != nil {
		return nil, safeError(err)
	}
	s := &Service{db: db, location: l, bootID: id, units: map[string]UnitState{}}
	err = db.Read(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT desired_revision,initial_revision,computer_owner,bootstrap_state FROM settings_meta WHERE singleton=1`).Scan(&s.revision, &s.initial, &s.owner, &s.bootstrap); err != nil {
			return err
		}
		var body []byte
		if err := tx.QueryRowContext(ctx, "SELECT config_json FROM settings_revisions WHERE revision=?", s.revision).Scan(&body); err != nil {
			return err
		}
		var err error
		s.desired, err = decode(body, l)
		if err != nil {
			return err
		}
		s.resources, err = loadResourceBoundaries(ctx, tx, s.owner)
		return err
	})
	if err != nil {
		return nil, safeError(err)
	}
	return s, nil
}

func (s *Service) ComputerOwner() string { return s.owner }

func (s *Service) StartupConfig(ctx context.Context) (*config.Config, error) {
	return s.startupConfig(ctx, true)
}

func (s *Service) BaselineConfig(ctx context.Context) (*config.Config, error) {
	return s.startupConfig(ctx, false)
}

func (s *Service) startupConfig(ctx context.Context, includeCold bool) (*config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !includeCold && s.bootstrap != "active" {
		return nil, problem(503, "baseline_unavailable", "No previous activation is available for recovery.")
	}
	units := map[string]UnitState{}
	candidate, err := s.loadStartupConfig(ctx, includeCold, units)
	if err == nil {
		s.units = units
	}
	return candidate, err
}

// loadStartupConfig assembles the same candidate for boot and restart preflight
// without changing the checkpoints or the live unit state. Caller holds s.mu.
func (s *Service) loadStartupConfig(ctx context.Context, includeCold bool, units map[string]UnitState) (*config.Config, error) {
	var candidate *config.Config
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		if s.bootstrap == "activation_pending" {
			var body []byte
			if err := tx.QueryRowContext(ctx, "SELECT config_json FROM settings_revisions WHERE revision=?", s.initial).Scan(&body); err != nil {
				return err
			}
			var err error
			candidate, err = decode(body, s.location)
			return err
		}
		o := map[string]any{"mcpServers": map[string]any{}}
		rows, err := tx.QueryContext(ctx, "SELECT unit_key,source_revision,config_json FROM settings_checkpoints ORDER BY CASE WHEN unit_key LIKE 'mcp:%:admission' THEN 1 ELSE 0 END,unit_key")
		if err != nil {
			return err
		}
		for rows.Next() {
			var key string
			var revision int64
			var body []byte
			if rows.Scan(&key, &revision, &body) != nil || mergeProjection(o, key, body) != nil {
				rows.Close()
				return storage.ErrUnavailable
			}
			units[key] = UnitState{Unit: key, SourceRevision: revision, Status: "pending"}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if !includeCold {
			body, err := json.Marshal(o)
			if err != nil {
				return err
			}
			candidate, err = decode(body, s.location)
			if err == nil {
				candidate, err = s.overlayStartupResources(ctx, tx, candidate, units, false)
			}
			return err
		}
		// The save transaction retires approvals for any changed cold unit (and
		// all approvals at a full restore). A new approval replaces the last one
		// for that unit. No earlier payload is needed to prove continuity.
		authorized, err := loadStoredOperations(ctx, tx, pendingColdOperations)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, op := range authorized {
			var body []byte
			if tx.QueryRowContext(ctx, "SELECT config_json FROM settings_revisions WHERE revision=?", op.TargetRevision).Scan(&body) != nil {
				return storage.ErrUnavailable
			}
			target, err := decode(body, s.location)
			if err != nil {
				return err
			}
			for _, u := range op.Units {
				if u.Status != "pending_restart" {
					continue
				}
				if !coldUnit(u.Unit) || u.SourceRevision != op.TargetRevision || seen[u.Unit] {
					return storage.ErrUnavailable
				}
				seen[u.Unit] = true
				projection, err := project(target, u.Unit)
				if err != nil {
					return storage.ErrUnavailable
				}
				wanted, err := project(s.desired, u.Unit)
				if err != nil {
					return storage.ErrUnavailable
				}
				if string(projection) != string(wanted) {
					continue
				}
				if mergeProjection(o, u.Unit, projection) != nil {
					return storage.ErrUnavailable
				}
				units[u.Unit] = UnitState{Unit: u.Unit, SourceRevision: op.TargetRevision, Status: "pending_restart"}
			}
		}
		body, err := json.Marshal(o)
		if err != nil {
			return err
		}
		candidate, err = decode(body, s.location)
		if err != nil {
			return problem(422, "restart_preflight_failed", "The authorized cold settings conflict with the established baseline. Review the pending settings before restarting.")
		}
		candidate, err = s.overlayStartupResources(ctx, tx, candidate, units, true)
		return err
	})
	if err != nil {
		return nil, safeError(err)
	}
	return candidate, nil
}

const configOperation = `json_type(o.record_json,'$.restart') IS NULL AND json_type(o.record_json,'$.mcp_reconnect') IS NULL`
const pendingColdOperations = `SELECT ` + operationEnvelope + ` FROM settings_operations o WHERE cold_pending=1`

func loadStoredOperations(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query string, args ...any) ([]*Operation, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var operations []*Operation
	for rows.Next() {
		op, err := decodeOperationRow(rows)
		if err != nil {
			return nil, err
		}
		operations = append(operations, op)
	}
	return operations, rows.Err()
}

func hasPendingCold(op *Operation) bool {
	return op.Restart == nil && op.MCPReconnect == nil && slices.ContainsFunc(op.Units, func(u UnitState) bool {
		return u.Status == "pending_restart"
	})
}

func (s *Service) ActivateRecovery(c *config.Config, validator ModeValidator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recovery = true
	s.effective = c.Clone()
	s.runtime = recoveryRuntime{validator: validator}
	s.generation++
	for key, state := range s.units {
		state.Status = "unavailable"
		s.units[key] = state
	}
}

type recoveryRuntime struct{ validator ModeValidator }

func (r recoveryRuntime) ValidateMode(ctx context.Context, c *config.Config) error {
	if r.validator == nil {
		return &Error{Status: 422, Type: "mode_unavailable", Field: "mode", Reason: "mode_support_unverified",
			Message: "Execution mode support has not been verified."}
	}
	return r.validator.ValidateMode(ctx, c)
}

func (recoveryRuntime) Inspect() RuntimeState { return RuntimeState{} }
func (recoveryRuntime) Apply(context.Context, Group, *config.Config, Progress) error {
	return ErrRuntimeUnavailable
}

func writeCheckpoint(ctx context.Context, conn *sql.Conn, c *config.Config, unit string, revision int64) error {
	body, err := project(c, unit)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO settings_checkpoints(unit_key,source_revision,payload_version,config_json,succeeded_at) VALUES(?,?,?,?,?) ON CONFLICT(unit_key) DO UPDATE SET source_revision=excluded.source_revision,payload_version=excluded.payload_version,config_json=excluded.config_json,succeeded_at=excluded.succeeded_at`, unit, revision, PayloadVersion, string(body), timestamp())
	return err
}

func (s *Service) Activate(ctx context.Context, c *config.Config, runtime Runtime) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := config.Validate(c); err != nil {
		return problem(422, "invalid_runtime", "The startup configuration is invalid.")
	}
	if err := s.checkStartupMCP(c); err != nil {
		return safeError(err)
	}
	err := s.db.Write(ctx, func(conn *sql.Conn) error {
		for _, key := range unitKeys(c) {
			if s.skipStartupResourceCheckpoint(key) {
				continue
			}
			revision := s.initial
			if s.bootstrap == "active" {
				u, exists := s.units[key]
				if !exists {
					return storage.ErrUnavailable
				}
				revision = u.SourceRevision
			}
			if err := writeCheckpoint(ctx, conn, c, key, revision); err != nil {
				return err
			}
			s.units[key] = UnitState{Unit: key, SourceRevision: revision, Status: "applied"}
		}
		if _, err := conn.ExecContext(ctx, "UPDATE settings_meta SET bootstrap_state='active' WHERE singleton=1"); err != nil {
			return err
		}
		operations, err := loadStoredOperations(ctx, conn, `SELECT `+operationEnvelope+` FROM settings_operations o WHERE `+snapshotOperation+` AND `+configOperation)
		if err != nil {
			return err
		}
		for _, op := range operations {
			for i := range op.Units {
				u := &op.Units[i]
				switch u.Status {
				case "pending_restart":
					if s.units[u.Unit].SourceRevision == u.SourceRevision {
						u.Status = "applied"
					} else {
						u.Status = "superseded"
					}
				case "preparing", "draining", "applying":
					u.Status = "interrupted"
				case "pending":
					if u.Error == "" {
						u.Status = "interrupted"
					}
				}
			}
			op.Status = resourceOperationStatus(op.Units)
			op.Cancelable = false
			if err := finishConfigOperation(ctx, conn, op); err != nil {
				return err
			}
		}
		if err := s.reconcileStartupResources(ctx, conn); err != nil {
			return err
		}
		if err := s.reconcileMCPReconnects(ctx, conn); err != nil {
			return err
		}
		if err := s.reconcileRestarts(ctx, conn, true); err != nil {
			return err
		}
		return pruneSnapshots(ctx, conn)
	})
	if err != nil {
		return safeError(err)
	}
	s.publishStartupResourceStates()
	s.bootstrap = "active"
	s.effective = c.Clone()
	s.runtime = runtime
	s.generation++
	return nil
}

func (s *Service) Desired() *config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.desired.Clone()
}

func (s *Service) Effective() *config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effective.Clone()
}

func cloneOperation(op *Operation) *Operation {
	if op == nil {
		return nil
	}
	body, _ := json.Marshal(op)
	var out Operation
	json.Unmarshal(body, &out)
	return &out
}

func (s *Service) View(ctx context.Context) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := View{Revision: s.revision, BootID: s.bootID, Generation: s.generation, Fields: Fields(), StorageReady: s.db.IsReady(), Recovery: s.recovery, RestartAvailable: s.restart.available(), Schema: 3, Units: []UnitState{}, Operation: cloneOperation(s.active)}
	if v.StorageReady {
		v.DrainRemaining = s.drainRemaining()
		if p := s.preparation; p != nil && p.Revision == s.revision && time.Now().Before(p.expires) {
			current := p.snapshot()
			v.ComputerPreparation = &current
		}
	}
	var err error
	v.Desired, err = encode(s.desired)
	if err != nil {
		return View{}, safeError(err)
	}
	_, v.DesiredComputerMCP, err = config.ComputerMCPAssociations(s.desired)
	if err != nil {
		return View{}, safeError(err)
	}
	slices.Sort(v.DesiredComputerMCP)
	if s.effective != nil {
		v.Effective, err = encode(s.effective)
		if err != nil {
			return View{}, safeError(err)
		}
		_, v.EffectiveComputerMCP, err = config.ComputerMCPAssociations(s.effective)
		if err != nil {
			return View{}, safeError(err)
		}
		slices.Sort(v.EffectiveComputerMCP)
	}
	pendingCold := s.pendingRestartUnits(ctx)
	keys := unitKeys(s.desired)
	if s.effective != nil {
		keys = append(keys, unitKeys(s.effective)...)
	}
	for key, boundary := range s.resources {
		if _, ok := mcpAdmissionName(key); ok && boundary.phase == "closed" && !boundary.cleanupComplete {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		u := s.units[key]
		if pending, ok := pendingCold[key]; ok {
			u = pending
		}
		u.Unit = key
		if s.effective != nil {
			a, _ := project(s.desired, key)
			b, _ := project(s.effective, key)
			if string(a) != string(b) && u.Status == "applied" || s.manualMCPRetirement(key, s.desired) {
				u.Status = "pending"
			}
		}
		v.Units = append(v.Units, u)
	}
	if v.Operation == nil && s.db.IsReady() {
		err = s.db.Read(ctx, func(tx *sql.Tx) error {
			op, err := decodeOperationRow(tx.QueryRowContext(ctx, "SELECT "+operationEnvelope+" FROM settings_operations ORDER BY rowid DESC LIMIT 1"))
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			v.Operation = op
			return err
		})
	}
	return v, safeIfError(err)
}

func (s *Service) drainRemaining() *int {
	op := s.active
	if op == nil || op.Status != "draining" || op.Restart != nil {
		return nil
	}
	if op.MCPReconnect != nil {
		if inspect := s.mcpReconnect.Inspect; inspect != nil {
			_, n, _ := inspect(op.MCPReconnect.Server)
			return &n
		}
		return nil
	}
	runtime, ok := s.runtime.(interface{ DrainReferences(Group) (int, bool) })
	if !ok {
		return nil
	}
	for _, group := range op.Plan.Groups {
		if slices.ContainsFunc(op.Units, func(unit UnitState) bool {
			return unit.Status == "draining" && slices.Contains(group.Units, unit.Unit)
		}) {
			if n, known := runtime.DrainReferences(group); known {
				return &n
			}
		}
	}
	return nil
}

func safeIfError(err error) error {
	if err == nil {
		return nil
	}
	return safeError(err)
}

func digest(v any) string {
	body, _ := json.Marshal(v)
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:])
}

func updateOperation(ctx context.Context, conn *sql.Conn, op *Operation) error {
	return updateOperationState(ctx, conn, op, true)
}

func finishConfigOperation(ctx context.Context, conn *sql.Conn, op *Operation) error {
	return updateOperationState(ctx, conn, op, false)
}

func updateOperationState(ctx context.Context, conn *sql.Conn, op *Operation, keepWorker bool) error {
	if op.DetailsArchived {
		return storage.ErrUnavailable
	}
	op.UpdatedAt = timestamp()
	body, err := json.Marshal(op)
	if err != nil || len(body) > MaxPayloadBytes {
		return storage.ErrUnavailable
	}
	result, err := conn.ExecContext(ctx, `UPDATE settings_operations SET record_json=?,status=?,updated_at=?,cold_pending=?,
		worker_active=CASE WHEN ? THEN worker_active ELSE 0 END WHERE operation_id=? AND json_extract(record_json,'$.details_archived') IS NOT 1`, string(body), op.Status, op.UpdatedAt, hasPendingCold(op), keepWorker, op.ID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return storage.ErrUnavailable
	}
	return archiveOperationDetailsByID(ctx, conn, op.ID)
}

func operationStatus(units []UnitState) string {
	for _, status := range []string{"unavailable", "interrupted", "failed", "canceled", "pending_cleanup", "pending_restart", "pending", "superseded"} {
		for _, u := range units {
			if u.Status == status {
				return status
			}
		}
	}
	return "applied"
}

func (s *Service) Operation(ctx context.Context, id string) (*Operation, error) {
	if len(id) != 32 {
		return nil, problem(404, "operation_not_found", "Operation not found.")
	}
	var op *Operation
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		var err error
		op, err = readOperation(ctx, tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return problem(404, "operation_not_found", "Operation not found.")
		}
		return err
	})
	return op, safeIfError(err)
}

func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	if s.preparation != nil {
		s.preparation.cancel()
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	s.worker.Wait()
}

func (s *Service) requireReady() error {
	if s.closed || !s.db.IsReady() || s.effective == nil {
		return safeError(storage.ErrUnavailable)
	}
	return nil
}

// Existing modes need no probe unless this plan actually switches execution; requires s.mu.
func (s *Service) validateModeTarget(ctx context.Context, candidate *config.Config, plan Plan, apply bool) error {
	if candidate.Mode == s.effective.Mode {
		return nil
	}
	newSelection := candidate.Mode != s.desired.Mode
	plannedSwitch := apply && slices.ContainsFunc(plan.Groups, func(group Group) bool {
		return slices.Contains(group.Units, "mode")
	})
	if !newSelection && !plannedSwitch {
		return nil
	}
	if validator, ok := s.runtime.(ModeValidator); ok {
		return safeIfError(validator.ValidateMode(ctx, candidate.Clone()))
	}
	return nil
}

func (s *Service) verifyRevision(revision int64) error {
	if revision != s.revision {
		return problem(409, "revision_conflict", fmt.Sprintf("Settings changed; reload revision %d and preview again without discarding your draft.", s.revision))
	}
	return nil
}
