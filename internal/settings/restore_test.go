package settings

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/storage"
)

func saveRestoreFixtureValue(t *testing.T, f *fixture, base int64, scope, field string, value any, key string, apply bool) *Operation {
	t.Helper()
	ctx := context.Background()
	req := Request{BaseRevision: base, Scope: scope, Changes: map[string]json.RawMessage{field: raw(value)}, Apply: apply, IdempotencyKey: key}
	if apply {
		plan, err := f.s.Preview(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		req.Confirmation = plan.Confirmation
	}
	op, err := f.s.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	return op
}

func TestHistoricalModeRestoreCannotBypassEnabledMCPDependency(t *testing.T) {
	f := setupPendingWith(t, func(c *config.Config) {
		c.Mode = config.ExecModeDocker
		c.MCPServers = map[string]config.MCPServerCfg{"browser": {
			Transport: "streamable-http", URL: "http://127.0.0.1:19999/mcp", Modes: config.MCPModes{config.ExecModeDocker},
		}}
	})
	ctx := context.Background()
	if err := f.s.Activate(ctx, f.cfg, f.runtime); err != nil {
		t.Fatal(err)
	}
	saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeLocal)}, IdempotencyKey: "restore-source-local"})
	saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}, IdempotencyKey: "restore-current-docker"})
	req := Request{BaseRevision: 3, Scope: "restore", SourceRevision: 2, IdempotencyKey: "restore-blocked-local"}
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	blocked := false
	for _, group := range plan.Groups {
		blocked = blocked || reflect.DeepEqual(group.BlockingMCP, []MCPModeBlocker{{Server: "browser", Reason: "enabled"}})
	}
	if !blocked {
		t.Fatal("historical mode preview omitted the enabled dependency", plan)
	}
	req.Apply = true
	_, err = f.s.Save(ctx, req)
	assertType(t, err, "invalid_restore_request")
	req.Apply = false
	op := saveConfirmed(t, f, req)
	for _, scope := range []string{"", "mode"} {
		preview, err := f.s.PreviewSaved(ctx, op.TargetRevision, scope)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: op.TargetRevision, ApplyScope: scope, Confirmation: preview.Confirmation, IdempotencyKey: "apply-restored-" + scope})
		assertType(t, err, "mcp_mode_blocked")
	}
	if f.s.revision != 4 || f.s.Effective().Mode != config.ExecModeDocker || !f.s.Effective().MCPServers["browser"].IsEnabled() || f.runtime.calls.Load() != 0 {
		t.Fatal("historical restore bypassed mode dependency enforcement")
	}
}

func TestOfflineRestorePreservesSettingsBaselineAndSecrets(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	info, err := f.secrets.Create(ctx, "example_key", "first", "retained metadata")
	if err != nil {
		t.Fatal(err)
	}
	value := "rotated"
	info, err = f.secrets.Update(ctx, info.Name, &value, nil, info.ETag)
	if err != nil {
		t.Fatal(err)
	}
	saveRestoreFixtureValue(t, f, 1, "tools", "disabled_tools", []string{"effective"}, "backup-effective", true)
	draft := saveRestoreFixtureValue(t, f, 2, "tools", "disabled_tools", []string{"saved-only"}, "backup-draft", false)
	dbID, owner := f.db.DatabaseID(), f.s.ComputerOwner()
	f.s.Close()
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}

	backupDir := filepath.Join(filepath.Dir(f.loc.DatabasePath), "backup")
	if err := os.Mkdir(backupDir, 0700); err != nil {
		t.Fatal(err)
	}
	backup, backupKey := filepath.Join(backupDir, "backup"), filepath.Join(backupDir, "matching-key")
	if err := secrets.BackupOffline(ctx, f.loc.DatabasePath, f.loc.KeyPath, backup); err != nil {
		t.Fatal(err)
	}
	if err := secrets.BackupKeyOffline(f.loc.DatabasePath, f.loc.KeyPath, backupKey); err != nil {
		t.Fatal(err)
	}
	wrongKey := filepath.Join(backupDir, "incorrect-key")
	if err := storage.CreatePrivateFile(wrongKey, bytes.Repeat([]byte{0x1a}, 32)); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(filepath.Dir(f.loc.DatabasePath), "restore")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	loc := Location{DatabasePath: filepath.Join(root, "restored.db"), KeyPath: filepath.Join(root, "restored.key")}
	if err := secrets.RestoreOffline(ctx, backup, wrongKey, loc.DatabasePath, loc.KeyPath); err == nil {
		t.Fatal("restore accepted a nonmatching key")
	}
	for _, path := range []string{loc.DatabasePath, loc.KeyPath, loc.DatabasePath + ".initialized"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("rejected source wrote target data", err)
		}
	}
	if err := secrets.RestoreOffline(ctx, backup, backupKey, loc.DatabasePath, loc.KeyPath); err != nil {
		t.Fatal(err)
	}
	if err := secrets.RestoreOffline(ctx, backup, backupKey, loc.DatabasePath, loc.KeyPath); err == nil {
		t.Fatal("restore accepted a nonempty target")
	}
	marker, err := os.ReadFile(loc.DatabasePath + ".initialized")
	if err != nil || string(marker) != dbID {
		t.Fatal("restore did not write the original database identity marker", err)
	}
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.DatabaseID() != dbID {
		t.Fatal("restore changed shared database identity")
	}
	restoredSecrets, err := secrets.New(db, loc.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := restoredSecrets.Get(ctx, info.Name)
	if err != nil || metadata != info {
		t.Fatal("restore changed secret metadata or version", err)
	}
	resolved, err := restoredSecrets.Resolve(ctx, execopts.Options{Secrets: map[string]string{"EXAMPLE_KEY": info.Name}}, execopts.Shell)
	if err != nil || resolved.Env["EXAMPLE_KEY"] != value {
		t.Fatal("restored Secret cannot resolve its backed up value", err)
	}
	s, err := New(ctx, db, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	candidate, err := s.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, candidate, f.runtime); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.Effective().DisabledTools, []string{"effective"}) || !reflect.DeepEqual(s.Desired().DisabledTools, []string{"saved-only"}) || s.ComputerOwner() != owner {
		t.Fatal("restore merged saved-only fields into the boot baseline or changed the owner")
	}
	if s.Effective().Storage.DatabasePath != loc.DatabasePath || s.Effective().Secrets.KeyPath != loc.KeyPath {
		t.Fatal("restore did not use the new trusted startup location")
	}
	stored, err := s.Operation(ctx, draft.ID)
	if err != nil || stored.TargetRevision != 3 || stored.Status != draft.Status {
		t.Fatal("restore lost the original save-only operation", err)
	}

	backupDB, err := storage.Open(backup)
	if err != nil {
		t.Fatal(err)
	}
	if err := backupDB.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "DELETE FROM settings_checkpoints WHERE unit_key='tools'")
		return err
	}); err != nil {
		backupDB.Close()
		t.Fatal(err)
	}
	if err := backupDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := secrets.RestoreOffline(ctx, backup, backupKey, filepath.Join(root, "incomplete.db"), filepath.Join(root, "incomplete.key")); err == nil {
		t.Fatal("restore accepted a backup with missing established Settings checkpoints")
	}
}

func TestHistoryRestoreConfirmsExactSourceAndImpactAndAppliesSeparately(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for i, tools := range [][]string{{"first"}, {"running"}, {"first"}, {"draft"}} {
		saveRestoreFixtureValue(t, f, int64(i+1), "tools", "disabled_tools", tools, fmt.Sprintf("seed-%d", i), i == 1)
	}
	before, err := f.s.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Scope: "restore", BaseRevision: 5, SourceRevision: 2, IdempotencyKey: "restore-first"}
	preview, err := f.s.Preview(ctx, req)
	if err != nil || preview.SourceRevision != 2 || preview.BaseRevision != 5 || !preview.RequiresConfirmation || len(preview.Changes) != 1 || preview.Changes[0].Strategy != "H" {
		t.Fatalf("wrong preview: %+v %v", preview, err)
	}
	_, err = f.s.Save(ctx, req)
	assertType(t, err, "preview_expired")
	req.Confirmation = preview.Confirmation
	sameContent := req
	sameContent.SourceRevision = 4
	_, err = f.s.Save(ctx, sameContent)
	assertType(t, err, "preview_expired")
	f.runtime.state.Active["tools"] = 3
	_, err = f.s.Save(ctx, req)
	assertType(t, err, "preview_expired")
	if f.s.revision != 5 || f.runtime.calls.Load() != 1 {
		t.Fatal("a rejected restore saved or applied changes")
	}
	preview, err = f.s.Preview(ctx, req)
	if err != nil || len(preview.Groups) != 1 || preview.Groups[0].Active != 3 {
		t.Fatalf("fresh preview missed current impact: %+v %v", preview, err)
	}
	req.Confirmation = preview.Confirmation
	op, err := f.s.Save(ctx, req)
	if err != nil || op.TargetRevision != 6 || op.BaseRevision != 5 || op.Plan.SourceRevision != 2 || op.Status != "pending" || op.Cancelable {
		t.Fatalf("wrong save result: %+v %v", op, err)
	}
	after, err := f.s.View(ctx)
	if err != nil || after.Generation != before.Generation || !bytes.Equal(after.Effective, before.Effective) || f.runtime.calls.Load() != 1 || !reflect.DeepEqual(f.s.Desired().DisabledTools, []string{"first"}) {
		t.Fatal("restore should only publish a new Desired revision", err)
	}

	reopened, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	running, err := reopened.StartupConfig(ctx)
	if err != nil || !reflect.DeepEqual(running.DisabledTools, []string{"running"}) {
		t.Fatalf("restart used unconfirmed Desired: %v", err)
	}
	if err := reopened.Activate(ctx, running, f.runtime); err != nil {
		t.Fatal(err)
	}
	retry, err := reopened.Save(ctx, req)
	if err != nil || retry.ID != op.ID || retry.TargetRevision != 6 {
		t.Fatalf("retry did not return original save: %+v %v", retry, err)
	}
	_, err = reopened.Save(ctx, sameContent)
	assertType(t, err, "idempotency_conflict")
	req.IdempotencyKey = "new-key"
	_, err = reopened.Save(ctx, req)
	assertType(t, err, "revision_conflict")
	req.BaseRevision = 6
	_, err = reopened.Preview(ctx, req)
	assertType(t, err, "no_changes")
	_, err = reopened.Save(ctx, req)
	assertType(t, err, "no_changes")
	plan, err := reopened.PreviewSaved(ctx, 6, "")
	if err != nil || plan.Confirmation == preview.Confirmation || len(plan.Groups) != 1 {
		t.Fatalf("wrong apply preview: %+v %v", plan, err)
	}
	applied, err := reopened.ApplySaved(ctx, ApplyRequest{Revision: 6, IdempotencyKey: "apply-restored-target", Confirmation: plan.Confirmation})
	if err != nil || applied.ID == op.ID || applied.TargetRevision != 6 {
		t.Fatalf("wrong apply operation: %+v %v", applied, err)
	}
	reopened.worker.Wait()
	if f.runtime.calls.Load() != 2 || !reflect.DeepEqual(reopened.Effective().DisabledTools, []string{"first"}) {
		t.Fatal("explicit apply did not activate the restored target")
	}
}

func TestHistoryRestoreDoesNotReviveHistoricalColdApproval(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	saveRestoreFixtureValue(t, f, 1, "system", "http.port", 8081, "approve-old-port", true)
	saveRestoreFixtureValue(t, f, 2, "system", "http.port", 8082, "save-different-port", false)
	req := Request{Scope: "restore", BaseRevision: 3, SourceRevision: 2, IdempotencyKey: "restore-old-port"}
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	op, err := f.s.Save(ctx, req)
	if err != nil || f.s.Desired().HTTP.Port != 8081 {
		t.Fatal("historical port not saved", err)
	}
	if len(f.s.pendingRestartUnits(ctx)) != 0 {
		t.Fatal("restore revived restart eligibility without explicit apply")
	}
	startup, err := f.s.StartupConfig(ctx)
	if err != nil || startup.HTTP.Port != f.cfg.HTTP.Port {
		t.Fatal("historical approval leaked into startup", err)
	}
	apply := ApplyRequest{Revision: op.TargetRevision, IdempotencyKey: "apply-restored-port", Confirmation: req.Confirmation}
	_, err = f.s.ApplySaved(ctx, apply)
	assertType(t, err, "preview_expired")
	fresh, err := f.s.PreviewSaved(ctx, apply.Revision, "")
	if err != nil {
		t.Fatal(err)
	}
	apply.Confirmation = fresh.Confirmation
	if _, err = f.s.ApplySaved(ctx, apply); err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	startup, err = f.s.StartupConfig(ctx)
	if err != nil || startup.HTTP.Port != 8081 || f.s.Effective().HTTP.Port != f.cfg.HTTP.Port {
		t.Fatal("cold apply did not authorize the next startup only", err)
	}
}

func TestHistoryRestorePreservesCredentialsIdentityAndSnapshots(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	secret, err := f.secrets.Create(ctx, "example_key", "old-secret", "retained metadata")
	if err != nil {
		t.Fatal(err)
	}
	saveRestoreFixtureValue(t, f, 1, "tools", "disabled_tools", []string{"old-setting"}, "save-old-setting", false)
	legacy := f.s.Desired()
	root := filepath.Dir(f.cfg.DockerExecution.StateDir)
	legacy.Auth.TokenPath = filepath.Join(root, "previous-auth-token")
	legacy.Auth.Token = "unpersisted-auth-token"
	legacy.DockerExecution.StateDir = filepath.Join(root, "previous-computer")
	legacy.ExecutionSpecs.StateDir = filepath.Join(root, "previous-execution-state")
	legacy.ExecutionSpecs.RuntimeDir = filepath.Join(root, "previous-execution-runtime")
	legacy.MCPServers = map[string]config.MCPServerCfg{"historic": {Transport: "stdio", Command: "historic-command", Env: map[string]string{"EXAMPLE": "historic-env-value"}}}
	original, err := encode(legacy)
	if err != nil {
		t.Fatal(err)
	}
	// Test fixture only: model a historical snapshot from before an identity
	// change performed offline. The restore must keep the current identity.
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "UPDATE settings_revisions SET config_json=? WHERE revision=2", string(original))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	view, err := f.s.Save(ctx, Request{Scope: "mcp", BaseRevision: 2, Servers: map[string]*config.MCPServerCfg{"current": {Transport: "stdio", Command: "current-command"}}, IdempotencyKey: "save-current-mcp"})
	if err != nil {
		t.Fatal(err)
	}
	rotated := "current-secret"
	secret, err = f.secrets.Update(ctx, secret.Name, &rotated, nil, secret.ETag)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext := func() string {
		t.Helper()
		var out string
		if err := f.db.Read(ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, "SELECT hex(nonce)||hex(ciphertext) FROM secrets WHERE name=?", secret.Name).Scan(&out)
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	sealed, dbID, owner := ciphertext(), f.db.DatabaseID(), f.s.ComputerOwner()
	key, err := os.ReadFile(f.loc.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Scope: "restore", BaseRevision: view.TargetRevision, SourceRevision: 2, IdempotencyKey: "restore-identity"}
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	op, err := f.s.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range plan.Changes {
		if change.Unit == "identity" {
			t.Fatal("identity change was in the restore plan")
		}
	}
	body := string(raw(op))
	for _, private := range []string{f.loc.DatabasePath, f.loc.KeyPath, legacy.Auth.TokenPath, legacy.DockerExecution.StateDir, "historic-command", "historic-env-value", rotated} {
		if strings.Contains(body, private) {
			t.Fatal("restore result leaked private configuration")
		}
	}
	desired := f.s.Desired()
	oldIdentity, _ := project(f.cfg, "identity")
	newIdentity, _ := project(desired, "identity")
	if !bytes.Equal(oldIdentity, newIdentity) || desired.Storage.DatabasePath != f.loc.DatabasePath || desired.Secrets.KeyPath != f.loc.KeyPath || f.db.DatabaseID() != dbID || f.s.ComputerOwner() != owner {
		t.Fatal("restore changed the instance or startup location")
	}
	if !reflect.DeepEqual(desired.MCPServers, legacy.MCPServers) {
		t.Fatal("restore failed to add and remove historical MCP definitions")
	}
	currentSecret, err := f.secrets.Get(ctx, secret.Name)
	if err != nil || currentSecret != secret || ciphertext() != sealed {
		t.Fatal("restore mutated the current Secret", err)
	}
	keyAfter, err := os.ReadFile(f.loc.KeyPath)
	if err != nil || !bytes.Equal(keyAfter, key) {
		t.Fatal("restore changed the key file", err)
	}
	var source string
	var historical []byte
	var parent int64
	if err := f.db.Read(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, "SELECT config_json FROM settings_revisions WHERE revision=2").Scan(&historical); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, "SELECT source,parent_revision FROM settings_revisions WHERE revision=?", op.TargetRevision).Scan(&source, &parent)
	}); err != nil || source != "restore" || parent != req.BaseRevision || !bytes.Equal(original, historical) {
		t.Fatal("restore did not append an immutable revision from the current parent", err)
	}
}

func TestHistoryRestoreRevalidatesSourceDirectoryAgainstCurrentLocation(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	alias := filepath.Join(filepath.Dir(f.cfg.DockerExecution.StateDir), "previous-workspace-alias")
	if err := os.Symlink(f.cfg.DockerExecution.Volumes[0].HostPath, alias); err != nil {
		t.Fatal(err)
	}
	saveRestoreFixtureValue(t, f, 1, "filesystem", "filesystem.allowed_directories", []string{alias}, "remember-alias", false)
	saveRestoreFixtureValue(t, f, 2, "filesystem", "filesystem.allowed_directories", f.cfg.Filesystem.AllowedDirectories, "drop-alias", false)
	req := Request{Scope: "restore", BaseRevision: 3, SourceRevision: 2, IdempotencyKey: "restore-alias"}
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(f.loc.DatabasePath), alias); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.Save(ctx, req)
	assertType(t, err, "invalid_restore_target")
	if strings.Contains(err.Error(), alias) || strings.Contains(err.Error(), filepath.Dir(f.loc.DatabasePath)) || f.s.revision != 3 {
		t.Fatal("restore exposed or accepted a protected source directory")
	}
	_, err = f.s.Preview(ctx, req)
	assertType(t, err, "invalid_restore_target")
}

func TestHistoryRestoreRejectsInvalidRequestAndUnavailableSource(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	// Model sparse retained history without mutating a committed snapshot.
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `INSERT INTO settings_revisions(revision,parent_revision,payload_version,config_json,created_at,source)
			SELECT 3,1,payload_version,config_json,created_at,'tools' FROM settings_revisions WHERE revision=1`); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, "UPDATE settings_meta SET desired_revision=3")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	startup, err := s.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, startup, f.runtime); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, kind string
		source     int64
		apply      bool
		changes    map[string]json.RawMessage
		servers    map[string]*config.MCPServerCfg
	}{
		{name: "missing", kind: "invalid_source_revision"},
		{name: "negative", kind: "invalid_source_revision", source: -1},
		{name: "current", kind: "invalid_source_revision", source: 3},
		{name: "future", kind: "invalid_source_revision", source: 4},
		{name: "unavailable", kind: "source_revision_not_found", source: 2},
		{name: "apply", kind: "invalid_restore_request", source: 1, apply: true},
		{name: "inline-changes", kind: "invalid_restore_request", source: 1, changes: map[string]json.RawMessage{"http.port": raw(8081)}},
		{name: "inline-servers", kind: "invalid_restore_request", source: 1, servers: map[string]*config.MCPServerCfg{}},
		{name: "same-content", kind: "no_changes", source: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{Scope: "restore", BaseRevision: 3, SourceRevision: tc.source, Changes: tc.changes, Servers: tc.servers, Apply: tc.apply, IdempotencyKey: tc.name}
			_, err := s.Preview(ctx, req)
			assertType(t, err, tc.kind)
			_, err = s.Save(ctx, req)
			assertType(t, err, tc.kind)
		})
	}
	view, err := s.View(ctx)
	if err != nil || view.Revision != 3 || view.Operation != nil || f.runtime.calls.Load() != 0 {
		t.Fatal("rejected requests modified the instance", err)
	}
}

func TestModeSupportHistoryRestoreRevalidatesNewSelection(t *testing.T) {
	f, runtime := setupModeValidator(t, config.ExecModeLocal)
	ctx := t.Context()
	saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mode", IdempotencyKey: "history-docker", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}})
	saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "mode", IdempotencyKey: "history-local", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeLocal)}})
	req := Request{BaseRevision: 3, Scope: "restore", SourceRevision: 2, IdempotencyKey: "restore-mode-support"}
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	runtime.unavailable.Store(true)
	_, err = f.s.Save(ctx, req)
	assertModeUnavailable(t, err)
	_, err = f.s.Preview(ctx, req)
	assertModeUnavailable(t, err)
	if f.s.revision != 3 || f.s.Desired().Mode != config.ExecModeLocal || f.s.Effective().Mode != config.ExecModeLocal || runtime.calls.Load() != 0 {
		t.Fatal("restore installed an unsupported historical selection")
	}
	runtime.unavailable.Store(false)
	plan, err = f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	op, err := f.s.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	runtime.unavailable.Store(true)
	probes := runtime.validations.Load()
	if retry, err := f.s.Save(ctx, req); err != nil || retry.ID != op.ID || runtime.validations.Load() != probes {
		t.Fatal("restore receipt did not precede fresh capability validation", retry, err)
	}
	for _, scope := range []string{"", "mode"} {
		_, err := f.s.PreviewSaved(ctx, 4, scope)
		assertModeUnavailable(t, err)
		_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: 4, ApplyScope: scope, IdempotencyKey: "unsupported-restored-" + scope})
		assertModeUnavailable(t, err)
	}
	if f.s.revision != 4 || f.s.Desired().Mode != config.ExecModeDocker || f.s.Effective().Mode != config.ExecModeLocal || runtime.calls.Load() != 0 {
		t.Fatal("restored target was automatically applied or changed after losing support")
	}
}

func TestModeSupportHistoryRestoreAllowsExistingModes(t *testing.T) {
	for _, kind := range []string{"effective-rollback", "same-desired"} {
		t.Run(kind, func(t *testing.T) {
			f, runtime := setupModeValidator(t, config.ExecModeLocalRestricted)
			ctx := t.Context()
			saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mode", IdempotencyKey: "history-new-mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}})
			req := Request{BaseRevision: 2, Scope: "restore", SourceRevision: 1, IdempotencyKey: "restore-existing-mode"}
			wanted := config.ExecModeLocalRestricted
			if kind == "same-desired" {
				saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "tools", IdempotencyKey: "history-first-tools", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"run_code"})}})
				saveConfirmed(t, f, Request{BaseRevision: 3, Scope: "tools", IdempotencyKey: "history-second-tools", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"run_shell_cmd"})}})
				req.BaseRevision, req.SourceRevision = 4, 3
				wanted = config.ExecModeDocker
			}
			runtime.unavailable.Store(true)
			probes := runtime.validations.Load()
			plan, err := f.s.Preview(ctx, req)
			if err != nil {
				t.Fatal("historical existing mode was revalidated", err)
			}
			req.Confirmation = plan.Confirmation
			op, err := f.s.Save(ctx, req)
			if err != nil || op.TargetRevision != req.BaseRevision+1 || runtime.validations.Load() != probes || f.s.Desired().Mode != wanted || f.s.Effective().Mode != config.ExecModeLocalRestricted || runtime.calls.Load() != 0 {
				t.Fatal("restore blocked or applied an existing unsupported mode", op, err)
			}
		})
	}
}
