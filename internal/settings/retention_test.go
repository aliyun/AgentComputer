package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/storage"
)

func saveForRetention(t *testing.T, s *Service, scope, path string, value any, apply bool) (Request, *Operation) {
	t.Helper()
	ctx := context.Background()
	req := Request{BaseRevision: s.revision, Scope: scope, Changes: map[string]json.RawMessage{path: raw(value)}, Apply: apply, IdempotencyKey: fmt.Sprintf("retention-save-%d", s.revision)}
	if apply {
		plan, err := s.Preview(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		req.Confirmation = plan.Confirmation
	}
	op, err := s.Save(ctx, req)
	if err != nil {
		t.Fatalf("save after revision %d: %v", req.BaseRevision, err)
	}
	s.worker.Wait()
	return req, op
}

func advanceRetention(t *testing.T, s *Service) {
	t.Helper()
	for range recentSnapshotLimit + 2 {
		saveForRetention(t, s, "tools", "disabled_tools", []string{fmt.Sprintf("tool-%d", s.revision)}, false)
	}
}

// extras lists exactly the expected pins outside the recent window, in order.
func assertRetentionWindow(t *testing.T, s *Service, extras ...int64) {
	t.Helper()
	earliest := s.revision - int64(recentSnapshotLimit) + 1
	want := append([]int64{}, extras...)
	for i := earliest; i <= s.revision; i++ {
		want = append(want, i)
	}
	var got []int64
	if err := s.db.Read(context.Background(), func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT revision,parent_revision FROM settings_revisions ORDER BY revision`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var revision int64
			var parent sql.NullInt64
			if err := rows.Scan(&revision, &parent); err != nil {
				return err
			}
			if parent.Valid != (revision > 1) || parent.Valid && parent.Int64 != revision-1 {
				return fmt.Errorf("revision %d lost its original parent: %v", revision, parent)
			}
			got = append(got, revision)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("retained revisions %v, want %v", got, want)
	}
}

func reopenRetention(t *testing.T, f *fixture) *Service {
	t.Helper()
	s, err := New(context.Background(), f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestRetentionBoundsSnapshotsAndDetailsWithoutLosingReceiptsOrSecrets(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	secret, err := f.secrets.Create(ctx, "retention_secret", "old", "unchanged metadata")
	if err != nil {
		t.Fatal(err)
	}
	rotated := "rotated"
	secret, err = f.secrets.Update(ctx, secret.Name, &rotated, nil, secret.ETag)
	if err != nil {
		t.Fatal(err)
	}
	applyReq, oldApplied := saveForRetention(t, f.s, "computer", "docker_execution.idle_timeout", "5m", true)
	saveReq, oldSaved := saveForRetention(t, f.s, "tools", "disabled_tools", []string{"saved-only"}, false)
	_, checkpoint := saveForRetention(t, f.s, "computer", "docker_execution.idle_timeout", "6m", true)
	advanceRetention(t, f.s)
	assertRetentionWindow(t, f.s, 1, checkpoint.TargetRevision)
	assertOperationDetailWindow(t, f.s)

	if err := f.db.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
		if err != nil {
			return err
		}
		defer rows.Close()
		if rows.Next() {
			return errors.New("pruning left a foreign key violation")
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `DELETE FROM settings_revisions WHERE revision=?`, checkpoint.TargetRevision)
		return err
	}); err == nil {
		t.Fatal("checkpoint foreign key did not protect its source")
	}

	s := reopenRetention(t, f)
	startup, err := s.StartupConfig(ctx)
	if err != nil || startup.DockerExecution.IdleTimeout != "6m" {
		t.Fatalf("pruning lost the checkpoint: %+v, %v", startup, err)
	}
	if err := s.Activate(ctx, startup, f.runtime); err != nil {
		t.Fatal(err)
	}
	_, err = s.Preview(ctx, Request{BaseRevision: s.revision, Scope: "restore", SourceRevision: oldSaved.TargetRevision})
	assertType(t, err, "source_revision_not_found")
	if _, err := s.Preview(ctx, Request{BaseRevision: s.revision, Scope: "restore", SourceRevision: checkpoint.TargetRevision}); err != nil {
		t.Fatalf("checkpoint still has a restorable source: %v", err)
	}
	for _, tc := range []struct {
		req    Request
		id     string
		status string
	}{{applyReq, oldApplied.ID, "applied"}, {saveReq, oldSaved.ID, "pending"}} {
		stored, err := s.Operation(ctx, tc.id)
		if err != nil || stored.Status != tc.status {
			t.Fatalf("historical operation unavailable: %+v, %v", stored, err)
		}
		assertArchivedReceipt(t, stored, "settings")
		assertReceiptEnvelope(t, s, tc.req.IdempotencyKey, digest(tc.req), stored)
		replayed, err := s.Save(ctx, tc.req)
		if err != nil || !reflect.DeepEqual(replayed, stored) {
			t.Fatalf("idempotent replay: %+v, %v; want %+v", replayed, err, stored)
		}
	}
	saveReq.Changes["disabled_tools"] = raw([]string{"different"})
	_, err = s.Save(ctx, saveReq)
	assertType(t, err, "idempotency_conflict")
	if s.revision != f.s.revision || f.runtime.calls.Load() != 2 {
		t.Fatal("idempotent replay performed new work")
	}
	if got, err := f.secrets.Get(ctx, secret.Name); err != nil || got != secret {
		t.Fatalf("pruning affected Secret metadata: %+v, %v", got, err)
	}
	got, err := f.secrets.Resolve(ctx, execopts.Options{Secrets: map[string]string{"RETENTION_SECRET": secret.Name}}, execopts.Shell)
	if err != nil || got.Env["RETENTION_SECRET"] != rotated {
		t.Fatal("pruning affected the Secret value", err)
	}
}

func TestRetentionPinsQueuedWorkAndDurableResourceBoundaries(t *testing.T) {
	f := setupDocker(t)
	ctx := context.Background()
	saveForRetention(t, f.s, "tools", "disabled_tools", []string{"work-base"}, false)
	_, queued := saveForRetention(t, f.s, "tools", "disabled_tools", []string{"work-target"}, false)
	// Model a process stopping after the save-and-apply transaction, before the
	// worker records its first phase. Its public status is still "pending".
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE settings_operations SET worker_active=1 WHERE operation_id=?`, queued.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	saveForRetention(t, f.s, "tools", "disabled_tools", []string{"resource-base"}, false)
	f.runtime.apply = func(_ context.Context, g Group, _ *config.Config, p Progress) error {
		if err := p.ComputerIntent(f.s.ComputerOwner(), g.ComputerID); err != nil {
			return err
		}
		return ErrRuntimeUnavailable
	}
	_, bound := saveForRetention(t, f.s, "computer", "docker_execution.memory", "4g", true)
	advanceRetention(t, f.s)
	assertRetentionWindow(t, f.s, 1, queued.BaseRevision, queued.TargetRevision, bound.BaseRevision, bound.TargetRevision)
	assertOperationDetailWindow(t, f.s, queued.ID, bound.ID)
	for _, id := range []string{queued.ID, bound.ID} {
		if op, err := f.s.Operation(ctx, id); err != nil || op.DetailsArchived || len(op.Plan.Groups) == 0 || len(op.Units) == 0 {
			t.Fatalf("protected operation lost details: %+v, %v", op, err)
		}
	}

	s := reopenRetention(t, f)
	if recovery, err := s.ComputerRecovery(ctx); err != nil || recovery == nil || recovery.OperationID != bound.ID {
		t.Fatalf("pruning lost durable resource boundary: %+v, %v", recovery, err)
	}
	startup, err := s.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, startup, f.runtime); err != nil {
		t.Fatal(err)
	}
	assertRetentionWindow(t, s, 1, bound.BaseRevision, bound.TargetRevision)
	assertOperationDetailWindow(t, s, bound.ID)
	if op, err := s.Operation(ctx, queued.ID); err != nil || op.Status != "interrupted" || !op.DetailsArchived {
		t.Fatalf("startup did not settle queued operation: %+v, %v", op, err)
	}
	if op, err := s.Operation(ctx, bound.ID); err != nil || op.Status != "unavailable" {
		t.Fatalf("resource-bound operation not available: %+v, %v", op, err)
	}
	// Historical references are deliberately loose. Validation still must
	// reject a missing payload that a durable resource can require.
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `DELETE FROM settings_revisions WHERE revision=?`, bound.BaseRevision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateStored(ctx, f.db, f.loc); !errors.Is(err, storage.ErrUnavailable) {
		t.Fatalf("missing live operation base accepted: %v", err)
	}
}

func TestRetentionNeverRevivesSupersededColdUnitAfterPruning(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	logPath := filepath.Join(filepath.Dir(f.cfg.DockerExecution.Volumes[0].HostPath), "approved.log")
	req := Request{BaseRevision: 1, Scope: "system", Apply: true, IdempotencyKey: "approve-two-cold-units",
		Changes: map[string]json.RawMessage{"http.port": raw(8081), "log_file": raw(logPath)}}
	op := saveConfirmed(t, f, req)
	f.s.worker.Wait()
	saveForRetention(t, f.s, "system", "http.port", 8082, false)
	saveForRetention(t, f.s, "system", "http.port", 8081, false)
	advanceRetention(t, f.s)
	// The intervening port edits are gone, but the old full snapshot still
	// exists because that operation also authorized an unchanged logging unit.
	assertRetentionWindow(t, f.s, 1, op.TargetRevision)
	assertOperationDetailWindow(t, f.s, op.ID)
	if stored, err := f.s.Operation(ctx, op.ID); err != nil || stored.DetailsArchived || len(stored.Units) == 0 {
		t.Fatalf("cold approval lost details: %+v, %v", stored, err)
	}
	s := reopenRetention(t, f)
	startup, err := s.StartupConfig(ctx)
	if err != nil || startup.HTTP.Port != f.cfg.HTTP.Port || startup.LogFile != logPath {
		t.Fatalf("unexpected cold candidate: %+v, %v", startup, err)
	}
	if s.Desired().HTTP.Port != 8081 {
		t.Fatal("test no longer exercises a matching but unapproved port")
	}
}

func TestRetentionReplacesColdApprovalAndHonorsPrunedRestoreBarrier(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	_, original := saveForRetention(t, f.s, "system", "http.port", 8081, true)
	saveForRetention(t, f.s, "filesystem", "filesystem.enabled", !f.cfg.Filesystem.Enabled, false)
	_, unchanged := saveForRetention(t, f.s, "filesystem", "filesystem.enabled", f.cfg.Filesystem.Enabled, false)
	plan, err := f.s.PreviewSaved(ctx, unchanged.TargetRevision, "")
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := f.s.ApplySaved(ctx, ApplyRequest{Revision: unchanged.TargetRevision, Confirmation: plan.Confirmation, IdempotencyKey: "replace-cold-approval"})
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	advanceRetention(t, f.s)
	assertRetentionWindow(t, f.s, 1, replacement.TargetRevision)
	if op, err := f.s.Operation(ctx, original.ID); err != nil || op.Status != "superseded" {
		t.Fatalf("original approval did not retire: %+v, %v", op, err)
	}
	if candidate, err := f.s.StartupConfig(ctx); err != nil || candidate.HTTP.Port != 8081 {
		t.Fatalf("latest approval did not survive unrelated saves: %+v, %v", candidate, err)
	}

	// Restoring the replacement's snapshot changes tools but not the port.
	// The restore itself still invalidates every previous cold approval.
	saveConfirmed(t, f, Request{BaseRevision: f.s.revision, Scope: "restore", SourceRevision: replacement.TargetRevision, IdempotencyKey: "restore-same-port"})
	advanceRetention(t, f.s)
	assertRetentionWindow(t, f.s, 1)
	s := reopenRetention(t, f)
	if op, err := s.Operation(ctx, replacement.ID); err != nil || op.Status != "superseded" {
		t.Fatalf("restore did not retire old cold approval: %+v, %v", op, err)
	}
	if candidate, err := s.StartupConfig(ctx); err != nil || candidate.HTTP.Port != f.cfg.HTTP.Port || s.Desired().HTTP.Port != 8081 {
		t.Fatalf("pruned restore barrier allowed the old port: %+v, %v", candidate, err)
	}
}

func TestRetentionPinsActiveRestartUntilBootReconciliation(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	req := authorizeRestartPort(t, f, 8081)
	hooks := fakeRestartHooks(inflight.New())
	hooks.Preflight = func(context.Context, *config.Config, *config.Config) RestartCheck { return RestartListenerCheck }
	f.s.SetRestartHooks(hooks)
	op, err := f.s.Restart(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	op, err = f.s.Operation(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Model a previous process's committed handoff, without actually stopping it.
	setRestartPhase(op, "restarting", "", "")
	if err := f.db.Write(ctx, func(conn *sql.Conn) error { return updateOperation(ctx, conn, op) }); err != nil {
		t.Fatal(err)
	}
	advanceRetention(t, f.s)
	var approval string
	if err := f.db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT operation_id FROM settings_operations WHERE idempotency_key='authorize-port'`).Scan(&approval)
	}); err != nil {
		t.Fatal(err)
	}
	assertOperationDetailWindow(t, f.s, approval, op.ID)
	if stored, err := f.s.Operation(ctx, op.ID); err != nil || stored.DetailsArchived || stored.Restart == nil {
		t.Fatalf("live restart lost recovery details: %+v, %v", stored, err)
	}
	s := reopenRetention(t, f)
	candidate, err := s.StartupConfig(ctx)
	if err != nil || candidate.HTTP.Port != 8081 {
		t.Fatal("lost authorized restart target", err)
	}
	if err := s.Activate(ctx, candidate, f.runtime); err != nil {
		t.Fatal(err)
	}
	stored, err := s.Operation(ctx, op.ID)
	if err != nil || stored.Status != "applied" {
		t.Fatalf("boot did not reconcile the live restart: %+v, %v", stored, err)
	}
	assertArchivedReceipt(t, stored, "restart")
	assertOperationDetailWindow(t, s)
}

func TestRetentionLegacyCompactionAndReceiptImmutability(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	_, detailed := saveForRetention(t, f.s, "tools", "disabled_tools", []string{"old"}, false)
	advanceRetention(t, f.s)
	body, err := json.Marshal(detailed)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a legacy database with unbounded, already completed history.
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE settings_operations SET record_json=? WHERE operation_id=?`, string(body), detailed.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s := reopenRetention(t, f) // Backfill must not require runtime activation.
	assertOperationDetailWindow(t, s)
	receipt, err := s.Operation(ctx, detailed.ID)
	if err != nil || receipt.UpdatedAt != detailed.UpdatedAt || receipt.Status != detailed.Status {
		t.Fatalf("backfill changed the final envelope: %+v, %v", receipt, err)
	}
	assertArchivedReceipt(t, receipt, "settings")
	for _, op := range []*Operation{receipt, detailed} {
		if err := f.db.Write(ctx, func(conn *sql.Conn) error { return updateOperation(ctx, conn, op) }); !errors.Is(err, storage.ErrUnavailable) {
			t.Fatalf("receipt or stale detailed copy could restore work: %v", err)
		}
	}
	stored, err := s.Operation(ctx, detailed.ID)
	if err != nil || !reflect.DeepEqual(stored, receipt) {
		t.Fatalf("attempted rewrite changed receipt: %+v, %v", stored, err)
	}
}

func TestRetentionCompactionRollsBackWithFailedSave(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	originalRequest, original := saveForRetention(t, f.s, "tools", "disabled_tools", []string{"first"}, false)
	for range recentOperationLimit - 1 {
		saveForRetention(t, f.s, "tools", "disabled_tools", []string{fmt.Sprintf("tool-%d", f.s.revision)}, false)
	}
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `CREATE TABLE test_receipt_parent(id INTEGER PRIMARY KEY);
		CREATE TABLE test_receipt_fault(id INTEGER REFERENCES test_receipt_parent(id) DEFERRABLE INITIALLY DEFERRED);
		CREATE TRIGGER test_receipt_commit_fault AFTER UPDATE OF record_json ON settings_operations
		WHEN json_extract(NEW.record_json,'$.details_archived')=1
		BEGIN INSERT INTO test_receipt_fault VALUES(1); END;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before := f.s.revision
	req := Request{BaseRevision: before, Scope: "tools", IdempotencyKey: "receipt-commit-fault",
		Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"next"})}}
	if op, err := f.s.Save(ctx, req); op != nil || err == nil || f.db.IsReady() || f.s.revision != before {
		t.Fatalf("failed compaction published a settings save: %+v %v", op, err)
	}
	f.s.Close()
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(f.loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `DROP TRIGGER test_receipt_commit_fault`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	boot, err := s.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, boot, f.runtime); err != nil {
		t.Fatal(err)
	}
	if s.revision != before {
		t.Fatal("failed save became the desired revision after recovery")
	}
	assertRetentionWindow(t, s, 1)
	stored, err := s.Save(ctx, originalRequest)
	if err != nil || !reflect.DeepEqual(stored, original) {
		t.Fatalf("failed save compacted the original operation: %+v %v", stored, err)
	}
	retried, err := s.Save(ctx, req)
	if err != nil || retried.TargetRevision != before+1 {
		t.Fatalf("retry did not commit once after recovery: %+v %v", retried, err)
	}
	assertRetentionWindow(t, s, 1)
	stored, err = s.Save(ctx, originalRequest)
	if err != nil || stored.ID != original.ID || stored.UpdatedAt != original.UpdatedAt {
		t.Fatalf("successful compaction changed the original receipt: %+v %v", stored, err)
	}
	assertArchivedReceipt(t, stored, "settings")
}

func TestRetentionRejectsReceiptsAsRecoveryAuthority(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	_, old := saveForRetention(t, f.s, "tools", "disabled_tools", []string{"old"}, false)
	advanceRetention(t, f.s)
	var original string
	if err := f.db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT record_json FROM settings_operations WHERE operation_id=?`, old.ID).Scan(&original)
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, change string }{
		{"worker", `worker_active=1`},
		{"cold", `cold_pending=1`},
		{"preparing", `status='preparing',record_json=json_set(record_json,'$.status','preparing')`},
		{"restarting", `status='restarting',record_json=json_set(record_json,'$.status','restarting')`},
		{"cold_status", `status='pending_restart',record_json=json_set(record_json,'$.status','pending_restart')`},
		{"plan", `record_json=json_set(record_json,'$.plan',json('{}'))`},
		{"null_plan", `record_json=json_set(record_json,'$.plan',NULL)`},
		{"units", `record_json=json_set(record_json,'$.units',json('[{"unit":"listener","source_revision":2,"status":"pending_restart"}]'))`},
		{"restart", `record_json=json_set(record_json,'$.restart',json('{"boot_id":"old"}'))`},
		{"reconnect", `record_json=json_set(record_json,'$.mcp_reconnect',json('{"server":"old"}'))`},
		{"unknown", `record_json=json_set(record_json,'$.extra_details',json('{}'))`},
		{"cancelable", `record_json=json_set(record_json,'$.cancelable',json('true'))`},
		{"kind", `record_json=json_set(record_json,'$.archived_kind','unknown')`},
		{"envelope", `record_json=json_set(record_json,'$.base_revision',2)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := f.db.Write(ctx, func(conn *sql.Conn) error {
				_, err := conn.ExecContext(ctx, `UPDATE settings_operations SET `+tc.change+` WHERE operation_id=?`, old.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := ValidateStored(ctx, f.db, f.loc); !errors.Is(err, storage.ErrUnavailable) {
				t.Fatalf("forged receipt accepted: %v", err)
			}
			if _, err := f.s.Operation(ctx, old.ID); err == nil {
				t.Fatal("Operation API accepted forged receipt")
			}
			if err := f.db.Write(ctx, func(conn *sql.Conn) error {
				_, err := conn.ExecContext(ctx, `UPDATE settings_operations SET record_json=?,status='pending',worker_active=0,cold_pending=0 WHERE operation_id=?`, original, old.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
	if err := ValidateStored(ctx, f.db, f.loc); err != nil {
		t.Fatal("valid receipt no longer validates", err)
	}
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO settings_resource_boundaries VALUES(?,?,'environment','computer','intent',?,'','')`, computerBoundaryKey, old.ID, f.s.owner)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateStored(ctx, f.db, f.loc); !errors.Is(err, storage.ErrUnavailable) {
		t.Fatalf("receipt authorized resource recovery: %v", err)
	}
}

func assertArchivedReceipt(t *testing.T, op *Operation, kind string) {
	t.Helper()
	if op == nil || !op.DetailsArchived || op.ArchivedKind != kind || op.Cancelable ||
		!reflect.DeepEqual(op.Plan, Plan{}) || op.Units != nil || op.Restart != nil || op.MCPReconnect != nil {
		t.Fatalf("not an honest metadata-only receipt: %+v", op)
	}
	body, err := json.Marshal(op)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(body, &fields) != nil || len(fields) != 9 || len(body) > maxOperationReceiptBytes {
		t.Fatalf("unexpected receipt API shape: %s, %v", body, err)
	}
	for _, field := range []string{"plan", "units", "restart", "mcp_reconnect"} {
		if _, exists := fields[field]; exists {
			t.Fatalf("receipt retained %s: %s", field, body)
		}
	}
}

func assertReceiptEnvelope(t *testing.T, s *Service, key, hash string, op *Operation) {
	t.Helper()
	if err := s.db.Read(t.Context(), func(tx *sql.Tx) error {
		var id, storedHash string
		if err := tx.QueryRowContext(t.Context(), `SELECT operation_id,request_digest FROM settings_operations WHERE idempotency_key=?`, key).Scan(&id, &storedHash); err != nil {
			return err
		}
		if id != op.ID || storedHash != hash {
			return fmt.Errorf("receipt lost original idempotency envelope: %s %s", id, storedHash)
		}
		stored, err := readOperation(t.Context(), tx, id)
		if err == nil && !reflect.DeepEqual(stored, op) {
			return errors.New("receipt no longer matches original revision/status/time envelope")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func assertOperationDetailWindow(t *testing.T, s *Service, extras ...string) {
	t.Helper()
	if err := s.db.Read(t.Context(), func(tx *sql.Tx) error {
		want := map[string]bool{}
		for _, id := range extras {
			want[id] = true
		}
		rows, err := tx.QueryContext(t.Context(), `SELECT operation_id FROM settings_operations ORDER BY rowid DESC LIMIT ?`, recentOperationLimit)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			want[id] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		ops, err := loadStoredOperations(t.Context(), tx, `SELECT `+operationEnvelope+` FROM settings_operations`)
		if err != nil {
			return err
		}
		for _, op := range ops {
			if want[op.ID] == op.DetailsArchived {
				return fmt.Errorf("operation %s archived=%v, want details=%v", op.ID, op.DetailsArchived, want[op.ID])
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func retentionReconnectHooks(calls *atomic.Int32) MCPReconnectHooks {
	return MCPReconnectHooks{
		Context: context.Background(), Gate: inflight.New(), DrainBudget: time.Second,
		Inspect: func(string) (uint64, int, bool) { return 17, 0, true },
		Reconnect: func(_ context.Context, _ string, _ uint64, _ int, intent func(mcpclient.RetirementEvidence) error) (func(), error) {
			calls.Add(1)
			if err := intent(mcpclient.RetirementEvidence{NoLocalProcess: true}); err != nil {
				return nil, err
			}
			return func() {}, nil
		},
	}
}

func TestRetentionBoundsMCPReconnectDetailsWithoutNewRevisions(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	installReconnectTestServer(t, f)
	var calls atomic.Int32
	f.s.SetMCPReconnectHooks(retentionReconnectHooks(&calls))
	var original MCPReconnectRequest
	var final *Operation
	for i := range recentOperationLimit + 2 {
		target := MCPReconnectTarget{BaseRevision: f.s.revision, Server: reconnectTestServer}
		plan, err := f.s.PreviewMCPReconnect(target)
		if err != nil {
			t.Fatal(err)
		}
		req := MCPReconnectRequest{MCPReconnectTarget: target, IdempotencyKey: fmt.Sprintf("retention-reconnect-%d", i), Confirmation: plan.Confirmation}
		op, err := f.s.ReconnectMCP(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		f.s.worker.Wait()
		if i == 0 {
			original = req
			final, err = f.s.Operation(ctx, op.ID)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if f.s.revision != 2 {
		t.Fatal("reconnect unexpectedly created config revisions")
	}
	assertOperationDetailWindow(t, f.s)
	s := reopenRetention(t, f)
	candidate, err := s.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, candidate, f.runtime); err != nil {
		t.Fatal(err)
	}
	op, err := s.ReconnectMCP(ctx, original) // No hooks, stale boot/preview: still the same receipt.
	if err != nil || op.ID != final.ID || op.Status != final.Status || op.CreatedAt != final.CreatedAt || op.UpdatedAt != final.UpdatedAt {
		t.Fatalf("reconnect receipt changed its final envelope: %+v, %v", op, err)
	}
	assertArchivedReceipt(t, op, MCPReconnectScope)
	assertReceiptEnvelope(t, s, original.IdempotencyKey, digest(struct {
		Kind string
		MCPReconnectRequest
	}{MCPReconnectScope, original}), op)
	original.Server = "different-server"
	_, err = s.ReconnectMCP(ctx, original)
	assertType(t, err, "idempotency_conflict")
	if calls.Load() != recentOperationLimit+2 {
		t.Fatal("archived reconnect performed new work")
	}
}

func TestRetentionPinsMCPReconnectResourceDetails(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	installReconnectTestServer(t, f)
	var calls atomic.Int32
	hooks := retentionReconnectHooks(&calls)
	hooks.Reconnect = func(_ context.Context, _ string, _ uint64, _ int, intent func(mcpclient.RetirementEvidence) error) (func(), error) {
		return nil, errors.Join(intent(mcpclient.RetirementEvidence{NoLocalProcess: true}), ErrRuntimeUnavailable)
	}
	f.s.SetMCPReconnectHooks(hooks)
	target := MCPReconnectTarget{BaseRevision: f.s.revision, Server: reconnectTestServer}
	plan, err := f.s.PreviewMCPReconnect(target)
	if err != nil {
		t.Fatal(err)
	}
	op, err := f.s.ReconnectMCP(ctx, MCPReconnectRequest{MCPReconnectTarget: target, Confirmation: plan.Confirmation, IdempotencyKey: "bound-reconnect"})
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	advanceRetention(t, f.s)
	assertOperationDetailWindow(t, f.s, op.ID)
	s := reopenRetention(t, f)
	candidate, err := s.StartupConfig(ctx)
	if err != nil || candidate.MCPServers[reconnectTestServer].IsEnabled() {
		t.Fatalf("startup lost reconnect deny overlay: %+v, %v", candidate, err)
	}
	if err := s.Activate(ctx, candidate, f.runtime); err != nil {
		t.Fatal(err)
	}
	stored, err := s.Operation(ctx, op.ID)
	if err != nil || stored.DetailsArchived || stored.MCPReconnect == nil || stored.Status != "unavailable" {
		t.Fatalf("bound reconnect details lost: %+v, %v", stored, err)
	}
	assertOperationDetailWindow(t, s, op.ID)

	next := reopenRetention(t, f)
	if err := next.ResolveStartupMCPReplacements(ctx); err != nil {
		t.Fatal(err)
	}
	stored, err = next.Operation(ctx, op.ID)
	if err != nil || stored.Status != "unavailable" {
		t.Fatalf("removing the pin changed the reconnect outcome: %+v, %v", stored, err)
	}
	assertArchivedReceipt(t, stored, MCPReconnectScope)
	assertOperationDetailWindow(t, next)
}

func TestRetentionBoundsRestartDetailsWithoutNewRevisions(t *testing.T) {
	for _, status := range []string{"failed", "pending_restart"} {
		t.Run(status, func(t *testing.T) {
			f := setup(t)
			ctx := t.Context()
			original := authorizeRestartPort(t, f, 8081)
			hooks := fakeRestartHooks(inflight.New())
			var calls atomic.Int32
			if status == "failed" {
				hooks.Preflight = func(context.Context, *config.Config, *config.Config) RestartCheck {
					calls.Add(1)
					return RestartListenerCheck
				}
			} else {
				hooks.Drain = func(context.Context) (func(), error) {
					calls.Add(1)
					return func() {}, context.DeadlineExceeded
				}
			}
			f.s.SetRestartHooks(hooks)
			var final *Operation
			for i := range recentOperationLimit + 2 {
				req := original
				req.IdempotencyKey = fmt.Sprintf("retention-restart-%d", i)
				op, err := f.s.Restart(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				f.s.worker.Wait()
				if i == 0 {
					original = req
					final, err = f.s.Operation(ctx, op.ID)
					if err != nil || final.Status != status {
						t.Fatalf("unexpected final restart: %+v, %v", final, err)
					}
				}
			}
			var approval string
			if err := f.db.Read(ctx, func(tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, `SELECT operation_id FROM settings_operations WHERE idempotency_key='authorize-port'`).Scan(&approval)
			}); err != nil {
				t.Fatal(err)
			}
			assertOperationDetailWindow(t, f.s, approval)
			if f.s.revision != 2 {
				t.Fatal("restart attempts unexpectedly created config revisions")
			}
			s := reopenRetention(t, f)
			candidate, err := s.StartupConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Activate(ctx, candidate, f.runtime); err != nil {
				t.Fatal(err)
			}
			op, err := s.Restart(ctx, original) // No restart hooks: durable receipt wins.
			if err != nil || op.ID != final.ID || op.Status != status || op.CreatedAt != final.CreatedAt || op.UpdatedAt != final.UpdatedAt {
				t.Fatalf("restart receipt lost final metadata: %+v, %v", op, err)
			}
			assertArchivedReceipt(t, op, "restart")
			assertReceiptEnvelope(t, s, original.IdempotencyKey, digest(struct {
				Kind string
				RestartRequest
			}{"restart", original}), op)
			original.BootID = "different-boot"
			_, err = s.Restart(ctx, original)
			assertType(t, err, "idempotency_conflict")
			if calls.Load() != recentOperationLimit+2 {
				t.Fatal("archived restart performed new work")
			}
		})
	}
}
