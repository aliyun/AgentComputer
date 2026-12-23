package settings

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"agentcomputer/internal/config"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/storage"
)

const (
	computerBoundaryKey      = "computer_creation"
	mcpStdioEvidencePrefix   = "stdio-v1:"
	mcpStdioEvidenceRequired = mcpStdioEvidencePrefix + "pending"
	mcpCleanupCompleteStatus = "cleanup_complete"
	mcpCleanupPendingMessage = "MCP admission is closed; connection cleanup was not confirmed."
	mcpReplacementKind       = "mcp_replacement"
	mcpReplacementUncertain  = "MCP replacement did not finish. Admission is closed until startup verifies the previous local process is absent."
)

var errMCPCleanupPending = errors.New(mcpCleanupPendingMessage)

type resourceBoundary struct {
	key, opID, group, kind, phase, owner, oldID, replacementID string
	cleanupComplete                                            bool // persisted in the bound operation's admission unit
}

func invalidProgress() error {
	return problem(422, "invalid_progress", "Invalid resource lifecycle checkpoint.")
}

type resourceProgress struct {
	Step, Name, Owner, OldID, ReplacementID string
	Outcome                                 ComputerOutcome
	Retirement                              mcpclient.RetirementEvidence
}

func (p Progress) MCPReplacementIntent(name string, evidence mcpclient.RetirementEvidence) error {
	return p.resource(resourceProgress{Step: "mcp_replacement_intent", Name: name, Retirement: evidence})
}

func mcpReplacementKey(name string) string { return "mcp:" + name + ":replacement" }

func (b resourceBoundary) replacementName() string {
	name, _ := strings.CutPrefix(strings.TrimSuffix(b.key, ":replacement"), "mcp:")
	return name
}

func newMCPReplacementBoundary(op *Operation, group Group, name string, e mcpclient.RetirementEvidence) (resourceBoundary, error) {
	b := resourceBoundary{opID: op.ID, group: group.Key, key: mcpReplacementKey(name), kind: mcpReplacementKind, phase: "intent"}
	switch {
	case e.NoLocalProcess && e.Stdio == (mcpclient.StdioRetirementEvidence{}):
	case !e.NoLocalProcess && e.Stdio.Valid():
		b.owner, b.oldID, b.replacementID = mcpStdioEvidencePrefix+e.Stdio.BootID, e.Stdio.PIDNamespace, strconv.Itoa(e.Stdio.PGID)
	case e == (mcpclient.RetirementEvidence{}):
		b.owner = mcpStdioEvidenceRequired
	default:
		return b, invalidProgress()
	}
	return b, nil
}

func (s *Service) writeMCPReplacementIntent(ctx context.Context, op, next *Operation, b resourceBoundary) error {
	if _, exists := s.resources[b.key]; exists || !validResourceBoundary(b, s.owner, next) {
		return invalidProgress()
	}
	if err := s.db.Write(ctx, func(conn *sql.Conn) error {
		stored, err := readOperation(ctx, conn, op.ID)
		if err != nil || stored.Status != op.Status || !reflect.DeepEqual(stored.Plan, op.Plan) {
			return storage.ErrUnavailable
		}
		if err := updateOperation(ctx, conn, next); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO settings_resource_boundaries(resource_key,operation_id,group_key,kind,phase,owner,old_id,replacement_id)
			VALUES(?,?,?,?,?,?,?,?)`, b.key, b.opID, b.group, b.kind, b.phase, b.owner, b.oldID, b.replacementID)
		return err
	}); err != nil {
		return err
	}
	*op = *next
	s.resources[b.key] = b
	return nil
}

// ResolveStartupMCPReplacements observes absence without replaying a close or
// activating a saved target. Unverified services remain denied at startup.
func (s *Service) ResolveStartupMCPReplacements(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runtime != nil || s.closed {
		return invalidProgress()
	}
	var resolved []resourceBoundary
	for _, b := range s.resources {
		if b.kind != mcpReplacementKind {
			continue
		}
		stdio, _ := b.stdioEvidence()
		evidence := mcpclient.RetirementEvidence{NoLocalProcess: b.noStdioEvidence(), Stdio: stdio}
		if evidence.VerifyAbsence() {
			resolved = append(resolved, b)
		}
	}
	if len(resolved) == 0 {
		return nil
	}
	if err := s.db.Write(ctx, func(conn *sql.Conn) error {
		for _, b := range resolved {
			if err := deleteResourceBoundary(ctx, conn, b); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return safeError(err)
	}
	for _, b := range resolved {
		delete(s.resources, b.key)
	}
	return nil
}

func (p Progress) resource(event resourceProgress) error {
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return p("resource:"+string(body), true)
}

func (p Progress) MCPAdmissionIntent(name string) error {
	return p.resource(resourceProgress{Step: "mcp_intent", Name: name})
}

// MCPLocalRetirementIntent is used when the live manager cannot establish an
// HTTP-only transport. Even an interruption at intent must not be reconciled
// using an older HTTP checkpoint.
func (p Progress) MCPLocalRetirementIntent(name string) error {
	return p.resource(resourceProgress{Step: "mcp_local_retirement_intent", Name: name})
}

// MCPAdmissionClosed acknowledges that denial was published under the service's
// lifecycle lock. It must be called before waiting for old calls to drain.
func (p Progress) MCPAdmissionClosed(name string) error {
	return p.resource(resourceProgress{Step: "mcp_closed", Name: name})
}

// MCPCleanupComplete acknowledges confirmed retirement (or verified absence)
// of the old resource while admission remains closed. A nil Apply error alone
// is not a cleanup receipt.
func (p Progress) MCPCleanupComplete(name string) error {
	return p.resource(resourceProgress{Step: "mcp_cleanup_complete", Name: name})
}

// MCPCleanup identifies the exact denial a later cleanup observation belongs to.
// Keep the token with the observation; do not match late events by name alone.
type MCPCleanup struct {
	Name, OperationID string
}

// PendingMCPCleanups lists known denials for which retirement is unconfirmed.
func (s *Service) PendingMCPCleanups() []MCPCleanup {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pending []MCPCleanup
	if s.requireReady() != nil {
		return pending
	}
	for key, b := range s.resources {
		if name, ok := mcpAdmissionName(key); ok && b.phase == "closed" && !b.cleanupComplete {
			pending = append(pending, MCPCleanup{Name: name, OperationID: b.opID})
		}
	}
	slices.SortFunc(pending, func(a, b MCPCleanup) int { return strings.Compare(a.Name, b.Name) })
	return pending
}

// RecordMCPStdioRetirement pins the settled manager's exact process group to
// the already-published denial. It is not a cleanup receipt and does not
// change public operation or effective state. Never overwrite earlier evidence.
func (s *Service) RecordMCPStdioRetirement(ctx context.Context, receipt MCPCleanup, evidence mcpclient.StdioRetirementEvidence) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return err
	}
	b, ok := s.closedMCPBoundary(receipt.Name, receipt.OperationID)
	if !ok || b.cleanupComplete || (!b.noStdioEvidence() && !b.requiresStdioEvidence()) || !evidence.Valid() {
		return invalidProgress()
	}
	oldOwner := b.owner
	b.owner, b.oldID, b.replacementID = mcpStdioEvidencePrefix+evidence.BootID, evidence.PIDNamespace, strconv.Itoa(evidence.PGID)
	if err := s.db.Write(ctx, func(conn *sql.Conn) error {
		result, err := conn.ExecContext(ctx, `UPDATE settings_resource_boundaries SET owner=?,old_id=?,replacement_id=?
			WHERE resource_key=? AND operation_id=? AND group_key=? AND kind=? AND phase='closed' AND owner=? AND old_id='' AND replacement_id=''`,
			b.owner, b.oldID, b.replacementID, b.key, b.opID, b.group, b.kind, oldOwner)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return storage.ErrUnavailable
		}
		return nil
	}); err != nil {
		return safeIfError(err)
	}
	s.resources[b.key] = b
	return nil
}

// MCPStartupStdioEvidence returns private evidence for the matching denial.
// Required may be true with no usable evidence; do not fall back to HTTP then.
func (s *Service) MCPStartupStdioEvidence(receipt MCPCleanup) (evidence mcpclient.StdioRetirementEvidence, required bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.closedMCPBoundary(receipt.Name, receipt.OperationID)
	if s.requireReady() != nil || !ok || b.cleanupComplete {
		return mcpclient.StdioRetirementEvidence{}, true
	}
	evidence, valid := b.stdioEvidence()
	return evidence, valid || b.requiresStdioEvidence()
}

// ConfirmMCPCleanup persists a later verified retirement or actual no-resource
// observation. Booting with a deny overlay alone is not such an observation.
// This does not reopen admission or apply any other settings.
func (s *Service) ConfirmMCPCleanup(ctx context.Context, receipt MCPCleanup) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return err
	}
	b, ok := s.closedMCPBoundary(receipt.Name, receipt.OperationID)
	if !ok {
		return invalidProgress()
	}
	return safeIfError(s.confirmMCPCleanup(ctx, b))
}

// ComputerIntent must be called after verifying the exact owned ID and before
// issuing any destructive Docker request. An empty ID records verified absence
// before installing a new creation policy. Do not retry an ambiguous removal.
func (p Progress) ComputerIntent(owner, oldID string) error {
	return p.resource(resourceProgress{Step: "computer_intent", Owner: owner, OldID: oldID})
}

type ComputerOutcome string

const (
	// Retained is an explicitly settled result, not a transient observation
	// that the ID was seen after an ambiguous request.
	ComputerRetained    ComputerOutcome = "retained"
	ComputerAbsent      ComputerOutcome = "absent"
	ComputerReplacement ComputerOutcome = "replacement"
)

// ComputerReceipt records a verified result. Leave the intent unresolved for
// an ambiguous result; a replacement receipt requires an exact owned new ID.
func (p Progress) ComputerReceipt(owner, oldID string, outcome ComputerOutcome, replacementID string) error {
	return p.resource(resourceProgress{Step: "computer_receipt", Owner: owner, OldID: oldID, Outcome: outcome, ReplacementID: replacementID})
}

type ComputerRecovery struct {
	OperationID    string
	TargetRevision int64
	Owner          string
	OldID          string
	Outcome        ComputerOutcome // Empty if removal or replacement did not leave a verified receipt.
	ReplacementID  string
	TargetBlocked  bool
}

// ComputerObservation is for a read-only startup inspection. Verified means
// the caller checked known ownership, established uniqueness and ruled out name
// conflicts. OldAbsent requires exact-ID inspection, not just a filtered list.
// PolicyVerified means the observed ID matches the relevant policy and journal
// and is safe to adopt. An empty OwnedID describes verified absence only.
type ComputerObservation struct {
	Owner, OwnedID                      string
	Verified, OldAbsent, PolicyVerified bool
}

type ComputerRecoveryAction string

const (
	ComputerRecoveryUnavailable ComputerRecoveryAction = "unavailable"
	ComputerRecoveryBaseline    ComputerRecoveryAction = "baseline"
	ComputerRecoveryTarget      ComputerRecoveryAction = "target"
)

// Decision never authorizes deletion. Even an exact match of the old ID does
// not settle an intent without a verified receipt; a request may still finish.
func (r ComputerRecovery) Decision(observed ComputerObservation) ComputerRecoveryAction {
	if !observed.Verified || r.Owner != observed.Owner {
		return ComputerRecoveryUnavailable
	}
	oldAbsent := r.OldID == "" || observed.OldAbsent
	switch r.Outcome {
	case ComputerRetained:
		if !oldAbsent && observed.OwnedID == r.OldID && observed.PolicyVerified {
			return ComputerRecoveryBaseline
		}
	case ComputerAbsent:
		if !r.TargetBlocked && oldAbsent && observed.OwnedID == "" {
			return ComputerRecoveryTarget
		}
	case ComputerReplacement:
		if !r.TargetBlocked && oldAbsent && observed.OwnedID == r.ReplacementID && observed.PolicyVerified {
			return ComputerRecoveryTarget
		}
	}
	return ComputerRecoveryUnavailable
}

// ComputerRecovery returns the outstanding durable boundary, if any. When it
// exists, startup must not initialize Computer-dependent admissions using the
// checkpoint unless they have been reconciled. No Docker calls are made here.
func (s *Service) ComputerRecovery(ctx context.Context) (*ComputerRecovery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result *ComputerRecovery
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		b, found := s.resources[computerBoundaryKey]
		if !found {
			return nil
		}
		op, err := readOperation(ctx, tx, b.opID)
		if err != nil || !validResourceBoundary(b, s.owner, op) {
			return storage.ErrUnavailable
		}
		recovery := s.computerRecovery(b, op.TargetRevision)
		result = &recovery
		return nil
	})
	return result, safeIfError(err)
}

func (s *Service) computerRecovery(b resourceBoundary, revision int64) ComputerRecovery {
	r := ComputerRecovery{OperationID: b.opID, TargetRevision: revision, Owner: b.owner, OldID: b.oldID, ReplacementID: b.replacementID}
	if b.phase != "intent" {
		r.Outcome = ComputerOutcome(b.phase)
	}
	// A Computer receipt does not certify the rest of its environment group.
	for _, other := range s.resources {
		if other.kind == mcpReplacementKind && other.opID == b.opID && other.group == b.group {
			r.TargetBlocked = true
			break
		}
	}
	return r
}

// ResolveStartupComputer selects a safe receipt-backed candidate for the next
// StartupConfig call. Activation is still required to commit it. Without this
// check, Computer remains unavailable. No action is selected once active.
func (s *Service) ResolveStartupComputer(observed ComputerObservation) ComputerRecoveryAction {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, found := s.resources[computerBoundaryKey]
	if !found || s.runtime != nil || !s.db.IsReady() {
		return ComputerRecoveryUnavailable
	}
	s.computerResolution = s.computerRecovery(b, 0).Decision(observed)
	return s.computerResolution
}

// ApplyStartupTarget previews the originally authorized environment on top of
// the supplied startup baseline, never the latest Desired. It does not select
// or activate the target; use it for read-only target policy verification.
func (s *Service) ApplyStartupTarget(ctx context.Context, baseline *config.Config) (*config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, found := s.resources[computerBoundaryKey]
	if !found || b.phase != string(ComputerReplacement) && b.phase != string(ComputerAbsent) || baseline == nil || s.runtime != nil || s.computerRecovery(b, 0).TargetBlocked {
		return nil, invalidProgress()
	}
	var candidate *config.Config
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		var err error
		candidate, err = s.mergeComputerTarget(ctx, tx, b, baseline, nil)
		if err == nil {
			for _, boundary := range s.resources {
				boundary.overlayMCP(candidate)
			}
		}
		return err
	})
	return candidate, safeIfError(err)
}

func (s *Service) mergeComputerTarget(ctx context.Context, tx *sql.Tx, b resourceBoundary, baseline *config.Config, units map[string]UnitState) (*config.Config, error) {
	op, err := readOperation(ctx, tx, b.opID)
	if err != nil {
		return nil, err
	}
	group, ok := operationGroup(op, b.group)
	if !ok {
		return nil, storage.ErrUnavailable
	}
	var body []byte
	if err := tx.QueryRowContext(ctx, "SELECT config_json FROM settings_revisions WHERE revision=?", op.TargetRevision).Scan(&body); err != nil {
		return nil, err
	}
	target, err := decode(body, s.location)
	if err != nil {
		return nil, err
	}
	candidate, err := mergeConfigUnits(baseline, target, group.Units, s.location)
	if err != nil {
		return nil, err
	}
	for _, unit := range group.Units {
		if units != nil {
			units[unit] = UnitState{Unit: unit, SourceRevision: op.TargetRevision, Status: "pending"}
		}
	}
	return candidate, nil
}

func (b resourceBoundary) overlayMCP(c *config.Config) {
	name, ok := mcpAdmissionName(b.key)
	if b.kind == mcpReplacementKind {
		name, ok = b.replacementName(), true
	}
	if !ok {
		return
	}
	if b.kind == "removed" {
		delete(c.MCPServers, name)
	} else if entry, ok := c.MCPServers[name]; ok && entry.IsEnabled() {
		closed := false
		entry.Enabled = &closed
		c.MCPServers[name] = entry
	}
}

func (s *Service) overlayStartupResources(ctx context.Context, tx *sql.Tx, c *config.Config, units map[string]UnitState, selectComputer bool) (*config.Config, error) {
	b, hasComputer := s.resources[computerBoundaryKey]
	if hasComputer {
		switch {
		case selectComputer && s.computerResolution == ComputerRecoveryTarget:
			var err error
			c, err = s.mergeComputerTarget(ctx, tx, b, c, units)
			if err != nil {
				return nil, err
			}
		case s.computerResolution != ComputerRecoveryBaseline:
			u := units[computerBoundaryKey]
			u.Status, u.Error = "unavailable", computerUncertain
			units[computerBoundaryKey] = u
		}
	}
	for _, boundary := range s.resources {
		boundary.overlayMCP(c)
	}
	return c, nil
}

func (s *Service) checkStartupMCP(c *config.Config) error {
	for _, b := range s.resources {
		name, ok := mcpAdmissionName(b.key)
		if b.kind == mcpReplacementKind {
			name, ok = b.replacementName(), true
		}
		if entry, exists := c.MCPServers[name]; ok && exists && (b.kind == "removed" || entry.IsEnabled()) {
			return storage.ErrUnavailable
		}
	}
	return nil
}

func (s *Service) skipStartupResourceCheckpoint(unit string) bool {
	if name, ok := mcpAdmissionName(unit); ok {
		if _, blocked := s.resources[mcpReplacementKey(name)]; blocked {
			return true
		}
	}
	b, found := s.resources[unit]
	return found && (b.kind != "computer" || s.computerResolution != ComputerRecoveryTarget)
}

// Startup has enforced the deny overlay before any MCP connection was allowed.
// Record that fact separately from resource cleanup or a successful rebuild.
func (s *Service) reconcileStartupResources(ctx context.Context, conn *sql.Conn) error {
	keys := make([]string, 0, len(s.resources))
	for key := range s.resources {
		keys = append(keys, key)
	}
	slices.Sort(keys) // Reconcile Computer before related MCP cleanup records.
	for _, key := range keys {
		b := s.resources[key]
		op, err := readOperation(ctx, conn, b.opID)
		if err != nil {
			return err
		}
		group, _ := operationGroup(op, b.group)
		if b.kind == "computer" {
			switch s.computerResolution {
			case ComputerRecoveryTarget:
				if s.units[key].SourceRevision != op.TargetRevision {
					return storage.ErrUnavailable
				}
				setGroupStatus(op, group, "applied", "")
			case ComputerRecoveryBaseline:
				setGroupStatus(op, group, "interrupted", "The original Computer was verified and kept; the replacement was not applied.")
			default:
				setGroupStatus(op, group, "unavailable", computerUncertain)
			}
			if s.computerResolution == ComputerRecoveryBaseline || s.computerResolution == ComputerRecoveryTarget {
				if _, err := conn.ExecContext(ctx, "DELETE FROM settings_resource_boundaries WHERE resource_key=?", key); err != nil {
					return err
				}
			}
		} else if b.kind == mcpReplacementKind {
			if op.MCPReconnect != nil {
				continue // Reconnects have their own interrupted outcome.
			}
			setGroupStatus(op, group, "unavailable", mcpReplacementUncertain)
		} else {
			status, message := b.mcpCleanupStatus()
			if err := setMCPResourceStatus(op, b, status, message); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, "UPDATE settings_resource_boundaries SET phase='closed' WHERE resource_key=?", key); err != nil {
				return err
			}
		}
		op.Status = resourceOperationStatus(op.Units)
		op.Cancelable = false
		if err := updateOperation(ctx, conn, op); err != nil {
			return err
		}
	}
	return nil
}

const computerUncertain = "Computer availability could not be verified after an interrupted rebuild. Inspect the owned resource before recovering it."

func (s *Service) publishStartupResourceStates() {
	for key, b := range s.resources {
		if b.kind == "computer" {
			if s.computerResolution == ComputerRecoveryBaseline || s.computerResolution == ComputerRecoveryTarget {
				delete(s.resources, key)
			} else {
				u := s.units[key]
				u.Status, u.Error = "unavailable", computerUncertain
				s.units[key] = u
			}
			continue
		}
		if b.kind == mcpReplacementKind {
			s.publishMCPReplacementState(b)
			continue
		}
		b.phase = "closed"
		s.resources[key] = b
		s.publishMCPResourceState(b)
	}
	s.computerResolution = ""
}

func (s *Service) publishMCPReplacementState(b resourceBoundary) {
	key := "mcp:" + b.replacementName() + ":admission"
	if _, denied := s.resources[key]; denied {
		return
	}
	u := s.units[key]
	u.Unit, u.Status, u.Error = key, "unavailable", mcpReplacementUncertain
	s.units[key] = u
}

func mcpAdmissionName(key string) (string, bool) {
	name, part, valid := ParseMCPUnit(key)
	return name, valid && name != "" && part == "admission"
}

func resourceID(id string) bool {
	if len(id) != 64 || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func operationGroup(op *Operation, key string) (Group, bool) {
	if op.DetailsArchived {
		return Group{}, false
	}
	for _, g := range op.Plan.Groups {
		if g.Key == key {
			return g, true
		}
	}
	return Group{}, false
}

type operationRow interface {
	Scan(...any) error
}

const operationEnvelope = `operation_id,base_revision,target_revision,CASE WHEN length(CAST(record_json AS BLOB))<=1048576 THEN record_json END,status,created_at,updated_at,worker_active,cold_pending,
	json_type(record_json,'$.details_archived') IS NOT NULL`

type operationQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readOperation(ctx context.Context, q operationQueryer, id string) (*Operation, error) {
	return decodeOperationRow(q.QueryRowContext(ctx, "SELECT "+operationEnvelope+" FROM settings_operations WHERE operation_id=?", id))
}

func decodeOperationRow(row operationRow) (*Operation, error) {
	var id, status, created, updated string
	var base, target int64
	var worker, cold, markedArchived bool
	var body []byte
	var op Operation
	if err := row.Scan(&id, &base, &target, &body, &status, &created, &updated, &worker, &cold, &markedArchived); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, storage.ErrUnavailable
	}
	if len(body) > MaxPayloadBytes || json.Unmarshal(body, &op) != nil || op.DetailsArchived != markedArchived ||
		base < 1 || target < base || target-base > 1 || op.ID != id || op.BaseRevision != base || op.TargetRevision != target ||
		op.Status != status || op.CreatedAt != created || op.UpdatedAt != updated || len(id) != 32 || created == "" || updated == "" {
		return nil, storage.ErrUnavailable
	}
	if _, err := hex.DecodeString(id); err != nil {
		return nil, storage.ErrUnavailable
	}
	if op.DetailsArchived {
		// Archived kind is informational, not a restart/reconnect authorization.
		// Require the canonical receipt: no detail fields, unknown keys or duplicates.
		canonical, err := json.Marshal(&op)
		if err != nil || len(body) > maxOperationReceiptBytes || !bytes.Equal(body, canonical) || worker || cold || op.Cancelable || !validArchivedStatus(&op) {
			return nil, storage.ErrUnavailable
		}
	} else if op.ArchivedKind != "" || op.Plan.BaseRevision != base || !validMCPReconnectRecord(&op) ||
		cold != hasPendingCold(&op) || worker && (op.Restart != nil || op.MCPReconnect != nil) {
		return nil, storage.ErrUnavailable
	}
	return &op, nil
}

func validArchivedStatus(op *Operation) bool {
	switch op.ArchivedKind {
	case "settings":
		switch op.Status {
		case "pending", "applied", "failed", "unavailable", "interrupted", "canceled", "superseded", "pending_cleanup":
			return true
		}
	case "restart":
		if op.BaseRevision != op.TargetRevision {
			return false
		}
		switch op.Status {
		case "applied", "failed", "interrupted", "pending_restart":
			return true
		}
	case MCPReconnectScope:
		if op.BaseRevision != op.TargetRevision {
			return false
		}
		switch op.Status {
		case "applied", "failed", "unavailable", "interrupted", "canceled", "timed_out":
			return true
		}
	}
	return false
}

func validateOperations(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT "+operationEnvelope+" FROM settings_operations")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if _, err := decodeOperationRow(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func loadResourceBoundaries(ctx context.Context, tx *sql.Tx, owner string) (map[string]resourceBoundary, error) {
	rows, err := tx.QueryContext(ctx, "SELECT resource_key,operation_id,group_key,kind,phase,owner,old_id,replacement_id FROM settings_resource_boundaries")
	if err != nil {
		return nil, err
	}
	out := map[string]resourceBoundary{}
	for rows.Next() {
		var b resourceBoundary
		if rows.Scan(&b.key, &b.opID, &b.group, &b.kind, &b.phase, &b.owner, &b.oldID, &b.replacementID) != nil {
			rows.Close()
			return nil, storage.ErrUnavailable
		}
		out[b.key] = b
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for key, b := range out {
		op, err := readOperation(ctx, tx, b.opID)
		if err != nil || op.Restart != nil || !validResourceBoundary(b, owner, op) {
			return nil, storage.ErrUnavailable
		}
		if b.kind != "computer" && b.kind != mcpReplacementKind {
			b.cleanupComplete = slices.ContainsFunc(op.Units, func(u UnitState) bool {
				return u.Unit == key && u.SourceRevision == op.TargetRevision && u.Status == mcpCleanupCompleteStatus
			})
			if b.cleanupComplete && b.phase != "closed" {
				return nil, storage.ErrUnavailable
			}
			out[key] = b
		}
	}
	return out, nil
}

func validResourceBoundary(b resourceBoundary, owner string, op *Operation) bool {
	g, ok := operationGroup(op, b.group)
	if !ok || !g.Confirmation || g.Strategy != "R" || op.Plan.Confirmation == "" || op.Cancelable {
		return false
	}
	if b.kind == mcpReplacementKind {
		name := b.replacementName()
		if name == "" || b.key != mcpReplacementKey(name) || b.phase != "intent" || !b.validStdioEvidence() {
			return false
		}
		if op.MCPReconnect != nil {
			return name == op.MCPReconnect.Server && g.Key == mcpReconnectUnit(name) &&
				(op.Status == "applying" || op.Status == "unavailable" || op.Status == "interrupted")
		}
	} else if op.MCPReconnect != nil {
		return false
	}
	for _, key := range g.Units {
		name, _, mcp := ParseMCPUnit(key)
		mcp = mcp && name != ""
		allowed := g.Key == "environment" && (key == "mode" || key == computerBoundaryKey || mcp) || mcp && g.Key == "mcp:"+name
		if !allowed || !slices.ContainsFunc(op.Units, func(unit UnitState) bool {
			return unit.Unit == key && unit.SourceRevision == op.TargetRevision
		}) {
			return false
		}
	}
	if b.kind == "computer" {
		return b.key == computerBoundaryKey && g.Key == "environment" && slices.Contains(g.Units, b.key) && b.owner == owner &&
			(b.oldID == "" || resourceID(b.oldID)) && b.oldID == g.ComputerID && validComputerOutcome(b)
	}
	if b.kind == mcpReplacementKind {
		name := b.replacementName()
		return g.Key == "mcp:"+name || g.Key == "environment" && (slices.Contains(g.AffectedMCP, name) || groupTouchesMCP(g, name))
	}
	name, ok := mcpAdmissionName(b.key)
	return ok && (g.Key == "mcp:"+name || g.Key == "environment") &&
		(slices.Contains(g.Units, b.key) || b.kind == "inapplicable" && slices.Contains(g.Units, "mode")) &&
		(b.kind == "removed" || b.kind == "disabled" || b.kind == "inapplicable") &&
		(b.phase == "intent" || b.phase == "closed") && b.validStdioEvidence()
}

// Only MCP rows use these otherwise-unused private columns for stdio evidence.
// Old rows and live HTTP-only denials use empty fields.
func (b resourceBoundary) noStdioEvidence() bool {
	return b.owner == "" && b.oldID == "" && b.replacementID == ""
}

func (b resourceBoundary) requiresStdioEvidence() bool {
	return b.owner == mcpStdioEvidenceRequired && b.oldID == "" && b.replacementID == ""
}

func (b resourceBoundary) stdioEvidence() (mcpclient.StdioRetirementEvidence, bool) {
	boot, scoped := strings.CutPrefix(b.owner, mcpStdioEvidencePrefix)
	pgid, err := strconv.Atoi(b.replacementID)
	evidence := mcpclient.StdioRetirementEvidence{BootID: boot, PIDNamespace: b.oldID, PGID: pgid}
	return evidence, (b.phase == "closed" || b.kind == mcpReplacementKind && b.phase == "intent") &&
		scoped && err == nil && b.replacementID == strconv.Itoa(pgid) && evidence.Valid()
}

func (b resourceBoundary) validStdioEvidence() bool {
	_, valid := b.stdioEvidence()
	return b.noStdioEvidence() || b.requiresStdioEvidence() || valid
}

func validComputerOutcome(b resourceBoundary) bool {
	switch b.phase {
	case "intent", string(ComputerAbsent):
		return b.replacementID == ""
	case string(ComputerRetained):
		return b.oldID != "" && b.replacementID == ""
	case string(ComputerReplacement):
		return resourceID(b.replacementID) && b.oldID != b.replacementID
	default:
		return false
	}
}

func (s *Service) recordResourceProgress(op *Operation, group Group, candidate *config.Config, p resourceProgress) error {
	b := resourceBoundary{opID: op.ID, group: group.Key, phase: "intent"}
	switch p.Step {
	case "mcp_replacement_intent":
		entry, exists := candidate.MCPServers[p.Name]
		if !exists || !entry.IsEnabled() {
			return invalidProgress()
		}
		b, err := newMCPReplacementBoundary(op, group, p.Name, p.Retirement)
		if err != nil {
			return err
		}
		next := cloneOperation(op)
		next.Status, next.Cancelable = "applying", false
		setGroupStatus(next, group, "applying", "")
		return s.writeMCPReplacementIntent(context.Background(), op, next, b)
	case "mcp_cleanup_complete":
		prior, ok := s.closedMCPBoundary(p.Name, op.ID)
		if !ok || prior.group != group.Key {
			return invalidProgress()
		}
		return s.confirmMCPCleanup(context.Background(), prior)
	case "computer_intent", "computer_receipt":
		b.key, b.kind, b.owner, b.oldID = computerBoundaryKey, "computer", p.Owner, p.OldID
		prior, exists := s.resources[b.key]
		if p.Step == "computer_intent" {
			if exists {
				return problem(409, "computer_recovery_required", computerUncertain)
			}
		} else {
			if !exists || prior != b || p.Outcome == "" || p.Outcome == "intent" {
				return invalidProgress()
			}
			b.phase, b.replacementID = string(p.Outcome), p.ReplacementID
		}
	case "mcp_intent", "mcp_local_retirement_intent", "mcp_closed":
		if p.Name == "" {
			return invalidProgress()
		}
		b.key = "mcp:" + p.Name + ":admission"
		if p.Step == "mcp_closed" {
			prior, exists := s.resources[b.key]
			if !exists || prior.opID != op.ID || prior.group != group.Key || prior.phase != "intent" {
				return invalidProgress()
			}
			b, b.phase = prior, "closed"
		} else {
			if prior, exists := s.resources[b.key]; exists && (prior.opID == op.ID || !prior.cleanupComplete) {
				return invalidProgress()
			}
			if p.Step == "mcp_local_retirement_intent" {
				b.owner = mcpStdioEvidenceRequired
			}
			entry, exists := candidate.MCPServers[p.Name]
			switch {
			case !exists:
				b.kind = "removed"
			case !entry.IsEnabled():
				b.kind = "disabled"
			case !entry.AppliesToMode(candidate.Mode):
				b.kind = "inapplicable"
			default:
				return invalidProgress()
			}
		}
	default:
		return invalidProgress()
	}
	nextOp := *op
	nextOp.Units = slices.Clone(op.Units)
	nextOp.Cancelable = false
	if !validResourceBoundary(b, s.owner, &nextOp) {
		return invalidProgress()
	}
	if b.kind == "computer" {
		nextOp.Status = "applying"
		setGroupStatus(&nextOp, group, "applying", "")
	} else if b.phase == "closed" {
		status, message := b.mcpCleanupStatus()
		if err := setMCPResourceStatus(&nextOp, b, status, message); err != nil {
			return err
		}
	}
	ctx := context.Background()
	previous, hadPrevious := s.resources[b.key]
	if err := s.db.Write(ctx, func(conn *sql.Conn) error {
		stored, err := readOperation(ctx, conn, op.ID)
		if err != nil || stored.TargetRevision != op.TargetRevision || !reflect.DeepEqual(stored.Plan, op.Plan) {
			return storage.ErrUnavailable
		}
		if err := updateOperation(ctx, conn, &nextOp); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO settings_resource_boundaries(resource_key,operation_id,group_key,kind,phase,owner,old_id,replacement_id)
		 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(resource_key) DO UPDATE SET operation_id=excluded.operation_id,group_key=excluded.group_key,
		 kind=excluded.kind,phase=excluded.phase,owner=excluded.owner,old_id=excluded.old_id,replacement_id=excluded.replacement_id`,
			b.key, b.opID, b.group, b.kind, b.phase, b.owner, b.oldID, b.replacementID)
		if err == nil && hadPrevious && previous.opID != b.opID {
			return archiveOperationDetailsByID(ctx, conn, previous.opID)
		}
		return err
	}); err != nil {
		if p.Step == "mcp_closed" || p.Step == "computer_receipt" {
			// The runtime has already crossed the boundary. Do not accept a
			// subsequent apply against a stale in-memory baseline.
			s.db.FailClosed()
		}
		return err
	}
	*op = nextOp
	s.resources[b.key] = b
	if b.kind != "computer" && b.phase == "closed" {
		next := s.effective.Clone()
		b.overlayMCP(next)
		s.effective = next
		s.publishMCPResourceState(b)
		s.generation++
	}
	return nil
}

func (s *Service) closedMCPBoundary(name, operationID string) (resourceBoundary, bool) {
	b, ok := s.resources["mcp:"+name+":admission"]
	return b, ok && name != "" && b.opID == operationID && b.phase == "closed"
}

func (s *Service) confirmMCPCleanup(ctx context.Context, b resourceBoundary) error {
	if b.cleanupComplete {
		return nil
	}
	var nextOp *Operation
	err := s.db.Write(ctx, func(conn *sql.Conn) error {
		var phase string
		if err := conn.QueryRowContext(ctx, `SELECT phase FROM settings_resource_boundaries
			WHERE resource_key=? AND operation_id=? AND group_key=? AND kind=? AND owner=? AND old_id=? AND replacement_id=?`,
			b.key, b.opID, b.group, b.kind, b.owner, b.oldID, b.replacementID).Scan(&phase); err != nil || phase != "closed" {
			return storage.ErrUnavailable
		}
		var err error
		nextOp, err = readOperation(ctx, conn, b.opID)
		if err != nil || !validResourceBoundary(b, s.owner, nextOp) {
			return storage.ErrUnavailable
		}
		if err := setMCPResourceStatus(nextOp, b, mcpCleanupCompleteStatus, ""); err != nil {
			return err
		}
		if s.active == nil || s.active.ID != b.opID {
			nextOp.Status = resourceOperationStatus(nextOp.Units)
		}
		return updateOperation(ctx, conn, nextOp)
	})
	if err != nil {
		return err
	}
	if s.active != nil && s.active.ID == b.opID {
		*s.active = *nextOp
	}
	b.cleanupComplete = true
	s.resources[b.key] = b
	s.publishMCPResourceState(b)
	return nil
}

// A cleanup receipt is not a configuration checkpoint. If it is the only
// unsettled unit, the operation still has a target that was not committed.
func resourceOperationStatus(units []UnitState) string {
	status := operationStatus(units)
	if status == "applied" && slices.ContainsFunc(units, func(u UnitState) bool { return u.Status == mcpCleanupCompleteStatus }) {
		return "pending"
	}
	return status
}

func (b resourceBoundary) mcpCleanupStatus() (string, string) {
	if b.cleanupComplete {
		return mcpCleanupCompleteStatus, ""
	}
	return "pending_cleanup", mcpCleanupPendingMessage
}

func (s *Service) publishMCPResourceState(b resourceBoundary) {
	u := s.units[b.key]
	u.Unit = b.key
	u.Status, u.Error = b.mcpCleanupStatus()
	s.units[b.key] = u
}

func setMCPResourceStatus(op *Operation, b resourceBoundary, status, message string) error {
	for i := range op.Units {
		if op.Units[i].Unit == b.key {
			if op.Units[i].SourceRevision != op.TargetRevision {
				return storage.ErrUnavailable
			}
			op.Units[i].Status, op.Units[i].Error = status, message
			return nil
		}
	}
	if b.kind != "inapplicable" {
		return storage.ErrUnavailable
	}
	// Mode-only ops have no admission projection; still expose cleanup by name.
	op.Units = append(op.Units, UnitState{Unit: b.key, SourceRevision: op.TargetRevision, Status: status, Error: message})
	return nil
}

// MCPAdmissionClosures lists permanent denials that must be recorded
// before publication. A temporary drain for reconnect is not a denial.
func (g Group) MCPAdmissionClosures(old, candidate *config.Config) []string {
	modeChange := slices.Contains(g.Units, "mode") && old.Mode != candidate.Mode
	var names []string
	for name, previous := range old.MCPServers {
		admissionChanged := slices.Contains(g.Units, "mcp:"+name+":admission")
		if !admissionChanged && !modeChange {
			continue
		}
		entry, exists := candidate.MCPServers[name]
		if admissionChanged && (!exists || previous.IsEnabled() && !entry.IsEnabled()) ||
			exists && previous.IsEnabled() && previous.AppliesToMode(old.Mode) && !entry.AppliesToMode(candidate.Mode) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// An earlier unresolved MCP denial must not be superseded by a new apply, even
// if the new target would reopen it. Unrelated groups keep the deny overlay.
func (s *Service) blockedByMCPReplacement(g Group, target *config.Config) bool {
	modeChanged := slices.Contains(g.Units, "mode") && s.effective.Mode != target.Mode
	var associated []string
	if modeChanged && s.effective.IsDockerMode() != target.IsDockerMode() {
		_, associated, _ = config.ComputerMCPAssociations(s.effective)
	}
	for _, b := range s.resources {
		if b.kind != mcpReplacementKind {
			continue
		}
		name := b.replacementName()
		entry, installed := s.effective.MCPServers[name]
		if groupTouchesMCP(g, name) || slices.Contains(g.AffectedMCP, name) ||
			modeChanged && installed && entry.AppliesToMode(s.effective.Mode) != entry.AppliesToMode(target.Mode) || slices.Contains(associated, name) {
			return true
		}
	}
	return false
}

func groupTouchesMCP(g Group, name string) bool {
	return slices.ContainsFunc(g.Units, func(unit string) bool {
		server, _, ok := ParseMCPUnit(unit)
		return ok && server == name
	})
}

func (s *Service) blockedByMCPCleanup(g Group) bool {
	for key, b := range s.resources {
		name, ok := mcpAdmissionName(key)
		if !ok || b.cleanupComplete {
			continue
		}
		if b.kind == "inapplicable" && slices.Contains(g.Units, "mode") || slices.ContainsFunc(g.Units, func(unit string) bool {
			server, _, ok := ParseMCPUnit(unit)
			return ok && server == name
		}) {
			return true
		}
	}
	return false
}

func (s *Service) verifyResourceResult(op *Operation, g Group, expectedClosures []string) error {
	computer, exists := s.resources[computerBoundaryKey]
	if g.Key == "environment" && slices.Contains(g.Units, computerBoundaryKey) && g.ComputerID != "" &&
		(!exists || computer.opID != op.ID || computer.group != g.Key) {
		return ErrRuntimeUnavailable
	}
	if exists && computer.opID == op.ID && computer.group == g.Key &&
		(!validResourceBoundary(computer, s.owner, op) || !computer.completesTarget()) {
		return ErrRuntimeUnavailable
	}
	for _, name := range expectedClosures {
		b, ok := s.closedMCPBoundary(name, op.ID)
		if !ok || b.group != g.Key {
			return invalidProgress()
		}
	}
	for _, b := range s.resources {
		if b.opID == op.ID && b.group == g.Key && b.kind != "computer" && b.kind != mcpReplacementKind {
			if b.phase != "closed" {
				return invalidProgress()
			}
			if !b.cleanupComplete {
				return errMCPCleanupPending
			}
		}
	}
	return nil
}

func (b resourceBoundary) completesTarget() bool {
	return b.phase == string(ComputerAbsent) || b.phase == string(ComputerReplacement)
}

func deleteResourceBoundary(ctx context.Context, conn *sql.Conn, b resourceBoundary) error {
	result, err := conn.ExecContext(ctx, `DELETE FROM settings_resource_boundaries
	 WHERE resource_key=? AND operation_id=? AND group_key=? AND kind=? AND phase=? AND owner=? AND old_id=? AND replacement_id=?`,
		b.key, b.opID, b.group, b.kind, b.phase, b.owner, b.oldID, b.replacementID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return storage.ErrUnavailable
	}
	return archiveOperationDetailsByID(ctx, conn, b.opID)
}

func (s *Service) finishingResources(op *Operation, g Group) []resourceBoundary {
	var out []resourceBoundary
	for key, b := range s.resources {
		own := b.opID == op.ID && b.group == g.Key
		if own && (b.kind == mcpReplacementKind || b.kind == "computer" && b.completesTarget()) ||
			b.cleanupComplete && (own || slices.Contains(g.Units, key)) {
			out = append(out, b)
		}
	}
	return out
}
