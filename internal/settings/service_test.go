package settings

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/storage"
)

type testRuntime struct {
	calls atomic.Int32
	state RuntimeState
	apply func(context.Context, Group, *config.Config, Progress) error
}

func (r *testRuntime) Inspect() RuntimeState { return r.state }
func (r *testRuntime) Apply(ctx context.Context, g Group, c *config.Config, p Progress) error {
	r.calls.Add(1)
	if r.apply != nil {
		return r.apply(ctx, g, c, p)
	}
	return p("applying", false)
}

type fixture struct {
	s       *Service
	db      *storage.DB
	secrets *secrets.Service
	cfg     *config.Config
	loc     Location
	runtime *testRuntime
}

func setup(t *testing.T) *fixture {
	t.Helper()
	return activateFixture(t, setupPending(t))
}

func setupDocker(t *testing.T) *fixture {
	t.Helper()
	return activateFixture(t, setupPendingDocker(t))
}

func setupPendingDocker(t *testing.T) *fixture {
	t.Helper()
	return setupPendingWith(t, func(c *config.Config) { c.Mode = config.ExecModeDocker })
}

func activateFixture(t *testing.T, f *fixture) *fixture {
	t.Helper()
	candidate, err := f.s.StartupConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.Activate(context.Background(), candidate, f.runtime); err != nil {
		t.Fatal(err)
	}
	return f
}

func setupPending(t *testing.T) *fixture {
	t.Helper()
	return setupPendingWith(t, nil)
}

func setupPendingWith(t *testing.T, change func(*config.Config)) *fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"data", "keys", "workspace", "computer", "execution-state", "execution-runtime"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	l := Location{DatabasePath: filepath.Join(root, "data", "settings.db"), KeyPath: filepath.Join(root, "keys", "master.key")}
	if err := secrets.Initialize(l.DatabasePath, l.KeyPath, false); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(l.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	secretService, err := secrets.New(db, l.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	c, err := config.FactoryConfig(config.InstallationContext{
		ProgramDir: filepath.Join(root, "bin"), WorkspaceDir: filepath.Join(root, "workspace"),
		LogDir: filepath.Join(root, "logs"), StateDir: root, ConfigDir: filepath.Join(root, "keys"),
	})
	if err != nil {
		t.Fatal(err)
	}
	l.Inject(c)
	c.Mode = config.ExecModeLocal
	c.MCPServers = nil
	c.DockerExecution.Memory = "2g"
	c.Filesystem.AllowedDirectories = []string{filepath.Join(root, "workspace")}
	c.RestrictedExecution.WritablePaths = []string{filepath.Join(root, "workspace")}
	c.ExecutionSpecs.StateDir = filepath.Join(root, "execution-state")
	c.ExecutionSpecs.RuntimeDir = filepath.Join(root, "execution-runtime")
	if change != nil {
		change(c)
	}
	if err := db.Migrate(context.Background(), []storage.Migration{InitialMigration(c, "existing-computer-owner", "test-import")}); err != nil {
		t.Fatal(err)
	}
	s, err := New(context.Background(), db, l)
	if err != nil {
		t.Fatal(err)
	}
	r := &testRuntime{state: RuntimeState{Active: map[string]int{}}}
	f := &fixture{s: s, db: db, secrets: secretService, cfg: c, loc: l, runtime: r}
	t.Cleanup(func() { s.Close(); db.Close() })
	return f
}

func computerHostPorts(playwright, cdp, novnc int) json.RawMessage {
	return raw(config.ComputerHostPorts{PlaywrightMCP: playwright, CDP: cdp, NoVNC: novnc})
}

func raw(v any) json.RawMessage {
	body, _ := json.Marshal(v)
	return body
}

func assertType(t *testing.T, err error, kind string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Type != kind {
		t.Fatalf("expected %s, got %v", kind, err)
	}
}

func TestSaveOnlyDoesNotActivateOnStartup(t *testing.T) {
	f := setup(t)
	op, err := f.s.Save(context.Background(), Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}, IdempotencyKey: "save-computer-only"})
	if err != nil || op.TargetRevision != 2 || op.Status != "pending" {
		t.Fatalf("save: %#v %v", op, err)
	}
	if f.runtime.calls.Load() != 0 || f.s.Effective().DockerExecution.Memory != "2g" {
		t.Fatal("save unexpectedly applied")
	}
	restarted, err := New(context.Background(), f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := restarted.StartupConfig(context.Background())
	if err != nil || candidate.DockerExecution.Memory != "2g" || restarted.Desired().DockerExecution.Memory != "4g" {
		t.Fatalf("startup activated unconfirmed desired: %#v %v", candidate, err)
	}
}

func TestHotApplyAndIndependentUnitCheckpoint(t *testing.T) {
	f := setup(t)
	_, err := f.s.Save(context.Background(), Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.template_id": raw(config.DebianComputerTemplateID)}, IdempotencyKey: "saved-template"})
	if err != nil {
		t.Fatal(err)
	}
	req := Request{BaseRevision: 2, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.idle_timeout": raw("5m")}, Apply: true, IdempotencyKey: "hot-idle"}
	op, err := f.s.Save(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	stored, err := f.s.Operation(context.Background(), op.ID)
	if err != nil || stored.Status != "applied" {
		t.Fatalf("result: %#v %v", stored, err)
	}
	if f.s.Effective().DockerExecution.Image != f.cfg.DockerExecution.Image || f.s.Effective().DockerExecution.IdleTimeout != "5m" {
		t.Fatal("hot update checkpointed unrelated creation policy")
	}
	restarted, err := New(context.Background(), f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	c, err := restarted.StartupConfig(context.Background())
	if err != nil || c.DockerExecution.Image != f.cfg.DockerExecution.Image || c.DockerExecution.IdleTimeout != "5m" {
		t.Fatalf("recovery lost unit projection: %#v %v", c, err)
	}
}

func TestIdempotentSaveSurvivesRevisionChangeAndRestart(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	req := Request{BaseRevision: 1, Scope: "tools", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"run_code"})}, Apply: true, IdempotencyKey: "lost-response"}
	op, err := f.s.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	again, err := f.s.Save(ctx, req)
	if err != nil || again.ID != op.ID || again.Status != "applied" || f.runtime.calls.Load() != 1 {
		t.Fatalf("duplicate save: %#v %v calls=%d", again, err, f.runtime.calls.Load())
	}
	later, err := f.s.Save(ctx, Request{BaseRevision: op.TargetRevision, Scope: "system", Changes: map[string]json.RawMessage{"http.port": raw(18080)}, IdempotencyKey: "later-save"})
	if err != nil || later.TargetRevision != op.TargetRevision+1 {
		t.Fatalf("save before reopening: %+v %v", later, err)
	}
	f.s.Close()
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(f.loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	restarted, err := New(ctx, db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	candidate, err := restarted.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &testRuntime{}
	if err := restarted.Activate(ctx, candidate, runtime); err != nil {
		t.Fatal(err)
	}
	again, err = restarted.Save(ctx, req)
	restarted.worker.Wait()
	if err != nil || again.ID != op.ID || again.TargetRevision != op.TargetRevision || again.Status != "applied" || runtime.calls.Load() != 0 {
		t.Fatalf("retry after reopening: %+v %v calls=%d", again, err, runtime.calls.Load())
	}
	view, err := restarted.View(ctx)
	if err != nil || view.Revision != later.TargetRevision || view.Operation == nil || view.Operation.ID != later.ID {
		t.Fatalf("historical retry changed the current revision or operation: %+v %v", view.Operation, err)
	}
	req.Changes["disabled_tools"] = raw([]string{"run_shell_cmd"})
	_, err = restarted.Save(ctx, req)
	assertType(t, err, "idempotency_conflict")
	req.IdempotencyKey = "another-request"
	_, err = restarted.Save(ctx, req)
	assertType(t, err, "revision_conflict")
}

func TestConfirmationBindsImpactAndTarget(t *testing.T) {
	f := setupDocker(t)
	req := Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}, Apply: true, IdempotencyKey: "rebuild"}
	plan, err := f.s.Preview(context.Background(), req)
	if err != nil || !confirmationRequired(plan) {
		t.Fatal(plan, err)
	}
	req.Confirmation = plan.Confirmation
	f.runtime.state.ComputerExists = true
	_, err = f.s.Save(context.Background(), req)
	assertType(t, err, "preview_expired")
	if f.s.revision != 1 || f.runtime.calls.Load() != 0 {
		t.Fatal("expired preview had side effects")
	}
	plan, err = f.s.Preview(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	if _, err = f.s.Save(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	if f.s.Effective().DockerExecution.Memory != "4g" {
		t.Fatal("confirmed rebuild not applied")
	}
}

type drainTestRuntime struct {
	*testRuntime
	remaining atomic.Int32
}

func (r *drainTestRuntime) DrainReferences(g Group) (int, bool) {
	return int(r.remaining.Load()), g.Key == "environment"
}

func TestSettingsViewReportsLiveDrainWithoutChangingPreview(t *testing.T) {
	f := setupPendingDocker(t)
	ctx := t.Context()
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	runtime := &drainTestRuntime{testRuntime: f.runtime}
	runtime.state.Active["computer_creation"] = 2
	runtime.remaining.Store(2)
	runtime.apply = func(ctx context.Context, _ Group, _ *config.Config, p Progress) error {
		if err := p("draining", false); err != nil {
			return err
		}
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	candidate, err := f.s.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.Activate(ctx, candidate, runtime); err != nil {
		t.Fatal(err)
	}
	req := Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}, Apply: true, IdempotencyKey: "live-drain"}
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	op, err := f.s.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not enter drain")
	}
	for _, remaining := range []int32{2, 1, 0} {
		runtime.remaining.Store(remaining)
		view, err := f.s.View(ctx)
		if err != nil || view.Operation == nil || view.Operation.ID != op.ID || view.Operation.Status != "draining" ||
			view.DrainRemaining == nil || *view.DrainRemaining != int(remaining) || !reflect.DeepEqual(view.Operation.Plan, plan) {
			t.Fatalf("draining view for %d remaining: %+v, %v", remaining, view, err)
		}
	}
	finish()
	f.s.worker.Wait()
	view, err := f.s.View(ctx)
	if err != nil || view.DrainRemaining != nil || view.Operation == nil || view.Operation.Status != "applied" || !reflect.DeepEqual(view.Operation.Plan, plan) {
		t.Fatalf("completed view: %+v, %v", view, err)
	}
}

func TestAuthorizedColdChangeRestoresButUnconfirmedOtherGroupDoesNot(t *testing.T) {
	f := setup(t)
	req := Request{BaseRevision: 1, Scope: "system", Changes: map[string]json.RawMessage{"http.port": raw(8081)}, Apply: true, IdempotencyKey: "cold-port"}
	plan, err := f.s.Preview(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	op, err := f.s.Save(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	stored, err := f.s.Operation(context.Background(), op.ID)
	if err != nil || stored.Status != "pending_restart" || f.s.Effective().HTTP.Port != 8080 {
		t.Fatal(stored, err)
	}
	_, err = f.s.Save(context.Background(), Request{BaseRevision: 2, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("8g")}, IdempotencyKey: "unconfirmed-memory"})
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := New(context.Background(), f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := restarted.StartupConfig(context.Background())
	if err != nil || candidate.HTTP.Port != 8081 || candidate.DockerExecution.Memory != "2g" {
		t.Fatal(candidate, err)
	}
}

func TestSettingsAndSecretsVersionsRemainIndependent(t *testing.T) {
	f := setup(t)
	secret, err := f.secrets.Create(context.Background(), "db_password", "secret-not-in-settings", "test")
	if err != nil {
		t.Fatal(err)
	}
	identity := f.db.DatabaseID()
	_, err = f.s.Save(context.Background(), Request{BaseRevision: 1, Scope: "tools", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"run_code"})}, IdempotencyKey: "independent-secret"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.secrets.Get(context.Background(), secret.Name)
	if err != nil || info.ETag != secret.ETag || identity != f.db.DatabaseID() {
		t.Fatalf("secret changed: %#v %v", info, err)
	}
	v, err := f.s.View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(v)
	if strings.Contains(string(body), "secret-not-in-settings") || strings.Contains(string(body), f.loc.DatabasePath) || strings.Contains(string(body), f.loc.KeyPath) {
		t.Fatal("settings DTO exposed secrets or startup locations")
	}
}

type observedWriteContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *observedWriteContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

func TestSettingsAndSecretsWaitForSharedWriter(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	secret, err := f.secrets.Create(ctx, "db_password", "before", "shared writer")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	locked := make(chan error, 1)
	go func() {
		locked <- f.db.Write(ctx, func(*sql.Conn) error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-entered:
	case err := <-locked:
		t.Fatalf("could not hold shared writer: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	settingsCtx := &observedWriteContext{Context: ctx, entered: make(chan struct{})}
	secretCtx := &observedWriteContext{Context: ctx, entered: make(chan struct{})}
	saved, rotated := make(chan error, 1), make(chan error, 1)
	go func() {
		op, err := f.s.Save(settingsCtx, Request{BaseRevision: 1, Scope: "tools", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"run_code"})}, IdempotencyKey: "shared-writer"})
		if err == nil && op.TargetRevision != 2 {
			err = errors.New("unexpected target revision")
		}
		saved <- err
	}()
	go func() {
		value := "after"
		info, err := f.secrets.Update(secretCtx, secret.Name, &value, nil, secret.ETag)
		if err == nil && (info.ID != secret.ID || info.Version != secret.Version+1 || info.ETag == secret.ETag) {
			err = errors.New("unexpected secret version after rotation")
		}
		rotated <- err
	}()
	for _, observed := range []<-chan struct{}{settingsCtx.entered, secretCtx.entered} {
		select {
		case <-observed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for _, result := range []<-chan error{saved, rotated} {
		select {
		case err := <-result:
			t.Fatalf("write finished while the shared writer was held: %v", err)
		default:
		}
	}
	if before, err := f.secrets.Get(ctx, secret.Name); err != nil || before != secret {
		t.Fatal("snapshot read did not retain the old Secret during contention", err)
	}
	if err := f.db.Read(ctx, func(tx *sql.Tx) error {
		var revision int64
		if err := tx.QueryRowContext(ctx, "SELECT desired_revision FROM settings_meta").Scan(&revision); err != nil {
			return err
		}
		if revision != 1 {
			return errors.New("settings revision changed while the shared writer was held")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	close(release)
	for _, result := range []<-chan error{locked, saved, rotated} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if !reflect.DeepEqual(f.s.Desired().DisabledTools, []string{"run_code"}) || len(f.s.Effective().DisabledTools) != 0 {
		t.Fatal("save did not update only Desired")
	}
	resolved, err := f.secrets.Resolve(ctx, execopts.Options{Secrets: map[string]string{"EXAMPLE_KEY": secret.Name}}, execopts.Shell)
	if err != nil || resolved.Env["EXAMPLE_KEY"] != "after" {
		t.Fatal("future Secret resolution did not see the concurrent rotation", err)
	}
}

func TestSettingsTimeoutDistinguishesPreparationFromDrain(t *testing.T) {
	for _, tc := range []struct {
		name, wantStatus, message string
		err                       error
	}{
		{"prepare", "failed", "preparing or applying", context.DeadlineExceeded},
		{"drain", "pending", "drain budget", errors.Join(ErrDrainTimeout, context.DeadlineExceeded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupDocker(t)
			f.runtime.apply = func(_ context.Context, _ Group, _ *config.Config, p Progress) error {
				if errors.Is(tc.err, ErrDrainTimeout) {
					if err := p("draining", false); err != nil {
						return err
					}
				}
				return tc.err
			}
			op := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "computer", Apply: true, IdempotencyKey: "timeout-" + tc.name,
				Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}})
			f.s.worker.Wait()
			stored, err := f.s.Operation(t.Context(), op.ID)
			if err != nil || stored.Status != tc.wantStatus || stored.Cancelable || len(stored.Units) != 1 || !strings.Contains(stored.Units[0].Error, tc.message) {
				t.Fatalf("incorrect timeout classification: %+v (%v)", stored, err)
			}
			if f.s.Desired().DockerExecution.Memory != "4g" || f.s.Effective().DockerExecution.Memory != "2g" || f.runtime.calls.Load() != 1 {
				t.Fatal("timeout installed or automatically retried the target")
			}
		})
	}
}

func TestCancelAndBusyDoNotRevertDesired(t *testing.T) {
	f := setup(t)
	entered := make(chan struct{})
	f.runtime.apply = func(ctx context.Context, _ Group, _ *config.Config, p Progress) error {
		if err := p("draining", false); err != nil {
			return err
		}
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	req := Request{BaseRevision: 1, Scope: "tools", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"run_code"})}, Apply: true, IdempotencyKey: "cancel-test"}
	op, err := f.s.Save(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}
	_, err = f.s.Save(context.Background(), Request{BaseRevision: 2, Scope: "tools", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{})}, IdempotencyKey: "while-busy"})
	assertType(t, err, "maintenance_busy")
	if _, err := f.s.Cancel(context.Background(), op.ID); err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	stored, err := f.s.Operation(context.Background(), op.ID)
	if err != nil || stored.Status != "canceled" || len(f.s.Desired().DisabledTools) != 1 || len(f.s.Effective().DisabledTools) != 0 {
		t.Fatal(stored, err)
	}
}

func TestFirstActivationCheckpointsInitialRevisionInsteadOfDesired(t *testing.T) {
	f := setupPending(t)
	ctx := context.Background()
	target := f.cfg.Clone()
	target.DockerExecution.Memory = "4g"
	body, err := encode(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `INSERT INTO settings_revisions (revision,parent_revision,payload_version,config_json,created_at,source) VALUES(2,1,?,?,?,'computer')`, PayloadVersion, string(body), timestamp()); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, "UPDATE settings_meta SET desired_revision=2")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	if _, err := before.BaselineConfig(ctx); err == nil {
		t.Fatal("pending activation unexpectedly had a baseline")
	}
	candidate, err := before.StartupConfig(ctx)
	if err != nil || candidate.DockerExecution.Memory != f.cfg.DockerExecution.Memory || before.Desired().DockerExecution.Memory != "4g" {
		t.Fatal("first startup did not separate initial configuration from desired", err)
	}
	if err := before.Activate(ctx, candidate, f.runtime); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Read(ctx, func(tx *sql.Tx) error {
		var count, wrongRev int
		err := tx.QueryRowContext(ctx, "SELECT count(*),count(CASE WHEN source_revision!=1 THEN 1 END) FROM settings_checkpoints").Scan(&count, &wrongRev)
		if err != nil || count != len(unitKeys(f.cfg)) || wrongRev != 0 {
			t.Fatalf("initial checkpoint set: count=%d wrong_revision=%d err=%v", count, wrongRev, err)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	baseline, err := after.BaselineConfig(ctx)
	if err != nil || baseline.DockerExecution.Memory != f.cfg.DockerExecution.Memory || after.Desired().DockerExecution.Memory != "4g" {
		t.Fatal("restart did not preserve the established initial baseline and desired revision", err)
	}
}

func TestMissingCheckpointCannotUseInitialOrDesired(t *testing.T) {
	f := setup(t)
	if err := f.db.Write(context.Background(), func(c *sql.Conn) error {
		_, err := c.ExecContext(context.Background(), "DELETE FROM settings_checkpoints WHERE unit_key='computer_creation'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := New(context.Background(), f.db, f.loc); err == nil {
		t.Fatal("missing checkpoint silently fell back")
	}
}

func TestMCPModeSemanticsAndProjectionReset(t *testing.T) {
	f := setup(t)
	c := f.cfg.Clone()
	disabled := false
	c.MCPServers = map[string]config.MCPServerCfg{"example": {Transport: "stdio", Command: "example", Modes: config.MCPModes{}, Enabled: &disabled, Args: []string{"", "with spaces,commas"}}}
	body, err := encode(c)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decode(body, f.loc)
	if err != nil || decoded.MCPServers["example"].Modes == nil || len(decoded.MCPServers["example"].Modes) != 0 {
		t.Fatal(decoded, err)
	}
	o, _ := object(c)
	c.MCPServers = map[string]config.MCPServerCfg{"example": {Transport: "stdio", Command: "example"}}
	for _, part := range []string{"admission", "connection", "policy"} {
		p, _ := project(c, "mcp:example:"+part)
		if err := mergeProjection(o, "mcp:example:"+part, p); err != nil {
			t.Fatal(err)
		}
	}
	body, _ = json.Marshal(o)
	decoded, err = decode(body, f.loc)
	if err != nil || !decoded.MCPServers["example"].IsEnabled() || decoded.MCPServers["example"].Modes != nil || len(decoded.MCPServers["example"].Args) != 0 {
		t.Fatal("projection retained removed fields", decoded, err)
	}
}

func saveConfirmed(t *testing.T, f *fixture, req Request) *Operation {
	t.Helper()
	ctx := context.Background()
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	op, err := f.s.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func TestImportedMCPNamesKeepExactIdentityAcrossBootAndRestore(t *testing.T) {
	const name, other = "provider:region.v1", "provider"
	definition := config.MCPServerCfg{Transport: "stdio", Command: "legacy-program"}
	f := setupPendingWith(t, func(c *config.Config) {
		c.MCPServers = map[string]config.MCPServerCfg{name: definition, other: definition}
	})
	ctx := context.Background()
	initial, err := f.s.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.Activate(ctx, initial, f.runtime); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.Preview(ctx, Request{BaseRevision: 1, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"new:service": &definition}})
	assertType(t, err, "invalid_server_name")
	f.runtime.state.Active["mcp:"+name], f.runtime.state.Active["mcp:"+other] = 1, 7
	f.runtime.apply = func(_ context.Context, group Group, _ *config.Config, p Progress) error {
		if group.Active != 1 || !reflect.DeepEqual(group.AffectedMCP, []string{name}) {
			return errors.New("plan targeted the wrong MCP service")
		}
		if err := p.MCPAdmissionIntent(name); err != nil {
			return err
		}
		if err := p.MCPAdmissionClosed(name); err != nil {
			return err
		}
		return ErrDrainTimeout
	}
	op := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mcp", Apply: true, IdempotencyKey: "remove-imported-service",
		Servers: map[string]*config.MCPServerCfg{name: nil}})
	f.s.worker.Wait()
	stored, err := f.s.Operation(ctx, op.ID)
	if err != nil || stored.Status != "pending_cleanup" {
		t.Fatal(stored, err)
	}
	restarted, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	baseline, err := restarted.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(baseline.MCPServers, map[string]config.MCPServerCfg{other: definition}) {
		t.Fatalf("incorrect recovered MCP servers: %+v", baseline.MCPServers)
	}
	if err := restarted.Activate(ctx, baseline, f.runtime); err != nil {
		t.Fatal(err)
	}
	if got := restarted.PendingMCPCleanups(); !reflect.DeepEqual(got, []MCPCleanup{{Name: name, OperationID: op.ID}}) {
		t.Fatalf("incorrect pending cleanup: %+v", got)
	}
	restore := Request{BaseRevision: 2, SourceRevision: 1, Scope: "restore", IdempotencyKey: "restore-imported-service"}
	preview, err := restarted.Preview(ctx, restore)
	if err != nil {
		t.Fatal(err)
	}
	restore.Confirmation = preview.Confirmation
	if _, err := restarted.Save(ctx, restore); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restarted.Desired().MCPServers, initial.MCPServers) || !reflect.DeepEqual(restarted.Effective().MCPServers, baseline.MCPServers) {
		t.Fatal("history restore lost the legacy definition or reopened admission")
	}
}

func TestMCPBoundaryKeepsDenialAcrossBoot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		phase   string
		removed bool
	}{
		{"saved only", "saved", false},
		{"interrupted before publishing denial", "intent", true},
		{"cleanup timed out", "closed", false},
		{"nil result without a cleanup receipt", "closed-without-receipt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			initial := config.MCPServerCfg{Transport: "stdio", Command: "local-fixture"}
			seed := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": &initial}, Apply: true, IdempotencyKey: "seed-mcp"})
			f.s.worker.Wait()
			if op, err := f.s.Operation(ctx, seed.ID); err != nil || op.Status != "applied" {
				t.Fatal(op, err)
			}
			disabled := false
			next := &config.MCPServerCfg{Transport: "stdio", Command: "local-fixture", Enabled: &disabled}
			if tc.removed {
				next = nil
			}
			f.runtime.apply = func(_ context.Context, _ Group, _ *config.Config, p Progress) error {
				if err := p.MCPAdmissionIntent("example"); err != nil {
					return err
				}
				if !f.s.Effective().MCPServers["example"].IsEnabled() {
					return errors.New("intent alone changed live admission")
				}
				if strings.HasPrefix(tc.phase, "closed") {
					if err := p.MCPAdmissionClosed("example"); err != nil {
						return err
					}
				}
				if tc.phase == "closed-without-receipt" {
					return nil
				}
				return ErrDrainTimeout
			}
			op := saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": next}, Apply: tc.phase != "saved", IdempotencyKey: "deny-mcp"})
			f.s.worker.Wait()
			if strings.HasPrefix(tc.phase, "closed") {
				stored, err := f.s.Operation(ctx, op.ID)
				entry, present := f.s.Effective().MCPServers["example"]
				if err != nil || stored.Status != "pending_cleanup" || present == tc.removed || present && entry.IsEnabled() {
					t.Fatal(stored, err)
				}
			}
			// Checkpoints are last successful snapshots, not a durable denial.
			var checkpointRevision int64
			if err := f.db.Read(ctx, func(tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, `SELECT source_revision FROM settings_checkpoints WHERE unit_key='mcp:example:admission'`).Scan(&checkpointRevision)
			}); err != nil || checkpointRevision != 2 {
				t.Fatal(checkpointRevision, err)
			}
			for i := 0; i < 2; i++ {
				restarted, err := New(ctx, f.db, f.loc)
				if err != nil {
					t.Fatal(err)
				}
				candidate, err := restarted.StartupConfig(ctx)
				if err != nil {
					t.Fatal(err)
				}
				entry, present := candidate.MCPServers["example"]
				if present == tc.removed || present && entry.IsEnabled() != (tc.phase == "saved") {
					t.Fatalf("boot %d restored the wrong admission: %+v", i, candidate.MCPServers)
				}
				if err := restarted.Activate(ctx, candidate, &testRuntime{}); err != nil {
					t.Fatal(err)
				}
				pending := restarted.PendingMCPCleanups()
				if tc.phase != "saved" {
					want := MCPCleanup{Name: "example", OperationID: op.ID}
					if len(pending) != 1 || pending[0] != want {
						t.Fatal("startup inferred cleanup from the deny overlay", pending)
					}
					stored, err := restarted.Operation(ctx, op.ID)
					if err != nil || stored.Status != "pending_cleanup" {
						t.Fatal(stored, err)
					}
				} else if len(pending) != 0 {
					t.Fatal("saving created a cleanup boundary", pending)
				}
				restarted.Close()
			}
		})
	}
}

func TestRemovedMCPRemainsInCurrentProjectionUntilCleanupIsConfirmed(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	const key = "mcp:example:admission"
	initial := config.MCPServerCfg{Transport: "stdio", Command: "local-fixture"}
	saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": &initial}, Apply: true, IdempotencyKey: "seed"})
	f.s.worker.Wait()
	assertProjection := func(s *Service, status string) View {
		t.Helper()
		view, err := s.View(ctx)
		if err != nil {
			t.Fatal(err)
		}
		matches := 0
		for _, u := range view.Units {
			if u.Unit == key {
				matches++
				if u.Status != status {
					t.Fatalf("%s status = %q, want %q", key, u.Status, status)
				}
			}
		}
		if (status == "" && matches != 0) || (status != "" && matches != 1) {
			t.Fatalf("%s appeared %d times with expected status %q", key, matches, status)
		}
		return view
	}
	remove := Request{BaseRevision: 2, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": nil}, IdempotencyKey: "save-removal"}
	saveConfirmed(t, f, remove)
	assertProjection(f.s, "pending")
	f.runtime.apply = func(_ context.Context, _ Group, _ *config.Config, p Progress) error {
		if err := p.MCPAdmissionIntent("example"); err != nil {
			return err
		}
		if err := p.MCPAdmissionClosed("example"); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	plan, err := f.s.PreviewSaved(ctx, 3, "")
	if err != nil {
		t.Fatal(err)
	}
	denial, err := f.s.ApplySaved(ctx, ApplyRequest{Revision: 3, Confirmation: plan.Confirmation, IdempotencyKey: "apply-removal"})
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	later := saveConfirmed(t, f, Request{BaseRevision: 3, Scope: "system", IdempotencyKey: "later", Changes: map[string]json.RawMessage{"http.port": raw(18080)}})
	if view := assertProjection(f.s, "pending_cleanup"); view.Operation == nil || view.Operation.ID != later.ID {
		t.Fatal("the cleanup must not depend on being the latest operation")
	}
	restarted, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	candidate, err := restarted.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Activate(ctx, candidate, &testRuntime{}); err != nil {
		t.Fatal(err)
	}
	assertProjection(restarted, "pending_cleanup")
	if err := restarted.ConfirmMCPCleanup(ctx, MCPCleanup{Name: "example", OperationID: denial.ID}); err != nil {
		t.Fatal(err)
	}
	assertProjection(restarted, "")
	if op, err := restarted.Operation(ctx, denial.ID); err != nil || op.Status == "applied" || !slices.ContainsFunc(op.Units, func(u UnitState) bool { return u.Unit == key && u.Status == mcpCleanupCompleteStatus }) {
		t.Fatal("cleanup receipt must remain separate from applying the configuration", op, err)
	}
}

func TestMCPCleanupReceiptDoesNotApplyOtherFailedUnits(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "complete apply"
		if partial {
			name = "partial apply"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			const key = "mcp:example:admission"
			initial := config.MCPServerCfg{Transport: "stdio", Command: "local-fixture"}
			saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": &initial}, Apply: true, IdempotencyKey: "seed-cleanup"})
			f.s.worker.Wait()
			f.runtime.apply = func(_ context.Context, _ Group, _ *config.Config, p Progress) error {
				if err := p.MCPAdmissionIntent("example"); err != nil {
					return err
				}
				if err := p.MCPCleanupComplete("example"); err == nil {
					t.Error("cleanup before admission closed was accepted")
				}
				if err := p.MCPAdmissionClosed("example"); err != nil {
					return err
				}
				if err := p.MCPCleanupComplete("other"); err == nil {
					t.Error("cleanup for an unrelated server was accepted")
				}
				if err := p.MCPCleanupComplete("example"); err != nil {
					return err
				}
				if partial {
					return errors.New("another projection failed")
				}
				return nil
			}
			disabled := false
			next := initial
			next.Enabled, next.CallTimeout = &disabled, "17s"
			op := saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": &next}, Apply: true, IdempotencyKey: "verify-mcp-cleanup"})
			f.s.worker.Wait()
			wantStatus, wantTimeout := "applied", next.CallTimeout
			if partial {
				wantStatus, wantTimeout = "failed", initial.CallTimeout
			}
			if stored, err := f.s.Operation(ctx, op.ID); err != nil || stored.Status != wantStatus || len(f.s.PendingMCPCleanups()) != 0 {
				t.Fatal(stored, err)
			}
			if entry := f.s.Effective().MCPServers["example"]; entry.IsEnabled() || entry.CallTimeout != wantTimeout {
				t.Fatal("unexpected live projection", entry)
			}
			restarted, err := New(ctx, f.db, f.loc)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			candidate, err := restarted.StartupConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if entry := candidate.MCPServers["example"]; entry.IsEnabled() || entry.CallTimeout != wantTimeout {
				t.Fatal("unexpected restart projection", entry)
			}
			if err := restarted.Activate(ctx, candidate, &testRuntime{}); err != nil {
				t.Fatal(err)
			}
			b, exists := restarted.resources[key]
			if exists != partial || exists && !b.cleanupComplete || len(restarted.PendingMCPCleanups()) != 0 {
				t.Fatal("startup lost cleanup evidence or the partial denial", b, exists)
			}
		})
	}
}

func TestMCPPendingCleanupBlocksReopenUntilVerified(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	initial := config.MCPServerCfg{Transport: "stdio", Command: "local-fixture"}
	saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": &initial}, Apply: true, IdempotencyKey: "seed-reopen"})
	f.s.worker.Wait()
	f.runtime.apply = func(_ context.Context, _ Group, _ *config.Config, p Progress) error {
		if err := p.MCPAdmissionIntent("example"); err != nil {
			return err
		}
		if err := p.MCPAdmissionClosed("example"); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	disabled := false
	next := initial
	next.Enabled = &disabled
	denial := saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": &next}, Apply: true, IdempotencyKey: "disable-reopen"})
	f.s.worker.Wait()
	blocked := saveConfirmed(t, f, Request{BaseRevision: 3, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": &initial}, Apply: true, IdempotencyKey: "blocked-reopen"})
	f.s.worker.Wait()
	if stored, err := f.s.Operation(ctx, blocked.ID); err != nil || stored.Status != "pending_cleanup" || f.runtime.calls.Load() != 2 {
		t.Fatal(stored, err, "calls", f.runtime.calls.Load())
	}

	restarted, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	candidate, err := restarted.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Activate(ctx, candidate, &testRuntime{}); err != nil {
		t.Fatal(err)
	}
	assertType(t, restarted.ConfirmMCPCleanup(ctx, MCPCleanup{Name: "example", OperationID: blocked.ID}), "invalid_progress")
	pending := restarted.PendingMCPCleanups()
	if len(pending) != 1 || pending[0] != (MCPCleanup{Name: "example", OperationID: denial.ID}) {
		t.Fatal(pending)
	}
	// This models a later actual no-resource observation, not merely a boot.
	if err := restarted.ConfirmMCPCleanup(ctx, pending[0]); err != nil {
		t.Fatal(err)
	}
	if restarted.Effective().MCPServers["example"].IsEnabled() || len(restarted.PendingMCPCleanups()) != 0 {
		t.Fatal("confirming retirement should not reopen admission")
	}
	if stored, err := restarted.Operation(ctx, denial.ID); err != nil || len(stored.Units) != 1 || stored.Units[0].Status != mcpCleanupCompleteStatus || stored.Status == "applied" {
		t.Fatal("cleanup proof was not recorded separately from configuration success", stored, err)
	}
	plan, err := restarted.PreviewSaved(ctx, 4, "")
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := restarted.ApplySaved(ctx, ApplyRequest{Revision: 4, Confirmation: plan.Confirmation, IdempotencyKey: "verified-reopen"})
	if err != nil {
		t.Fatal(err)
	}
	restarted.worker.Wait()
	if stored, err := restarted.Operation(ctx, reopened.ID); err != nil || stored.Status != "applied" || !restarted.Effective().MCPServers["example"].IsEnabled() {
		t.Fatal(stored, err)
	}
}

func TestModeMCPBlockersRespectDefinitionsAndComputerDependencies(t *testing.T) {
	disabled := false
	for _, test := range []struct {
		name    string
		entry   config.MCPServerCfg
		managed bool
		want    bool
	}{
		{"docker-only", config.MCPServerCfg{Modes: config.MCPModes{config.ExecModeDocker}}, false, true},
		{"already-inapplicable", config.MCPServerCfg{Modes: config.MCPModes{config.ExecModeLocalRestricted}}, false, true},
		{"all-modes", config.MCPServerCfg{}, false, false},
		{"empty-modes", config.MCPServerCfg{Modes: config.MCPModes{}}, false, true},
		{"disabled", config.MCPServerCfg{Modes: config.MCPModes{config.ExecModeDocker}, Enabled: &disabled}, false, false},
		{"managed-all-modes", config.MCPServerCfg{Transport: "streamable-http"}, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := config.DefaultConfig()
			current.Mode = config.ExecModeDocker
			entry := test.entry
			if test.managed {
				current.DockerExecution.Ports = []string{"127.0.0.1:18931:8931"}
				entry.URL = "http://127.0.0.1:18931/mcp"
				entry.BearerTokenFile = filepath.Join(current.DockerExecution.StateDir, "api-token")
			}
			current.MCPServers = map[string]config.MCPServerCfg{"dependency": entry}
			target := current.Clone()
			target.Mode = config.ExecModeLocal
			blockers := ModeMCPBlockers(current, target, nil)
			if (len(blockers) != 0) != test.want || test.want && blockers[0] != (MCPModeBlocker{Server: "dependency", Reason: "enabled"}) {
				t.Fatal(blockers)
			}
			entry.Enabled = &disabled
			target.MCPServers["dependency"] = entry
			if test.want && len(ModeMCPBlockers(current, target, nil)) == 0 {
				t.Fatal("disabling only in the candidate bypassed the installed dependency")
			}
		})
	}
}

func TestModeSwitchRequiresAppliedDisableAndVerifiedRetirement(t *testing.T) {
	f := setupPendingWith(t, func(c *config.Config) {
		c.Mode = config.ExecModeDocker
		c.MCPServers = map[string]config.MCPServerCfg{"browser": {Transport: "streamable-http", URL: "http://127.0.0.1:18931/mcp", Modes: config.MCPModes{config.ExecModeDocker}}}
	})
	ctx := context.Background()
	if err := f.s.Activate(ctx, f.cfg, f.runtime); err != nil {
		t.Fatal(err)
	}
	mode := Request{BaseRevision: 1, Scope: "mode", Apply: true, IdempotencyKey: "blocked-mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeLocal)}}
	plan, err := f.s.Preview(ctx, mode)
	if err != nil || len(plan.Groups) != 1 || !reflect.DeepEqual(plan.Groups[0].BlockingMCP, []MCPModeBlocker{{Server: "browser", Reason: "enabled"}}) {
		t.Fatal(plan, err)
	}
	mode.Confirmation = plan.Confirmation
	_, err = f.s.Save(ctx, mode)
	assertType(t, err, "mcp_mode_blocked")
	if f.s.revision != 1 || f.runtime.calls.Load() != 0 || !f.s.Effective().MCPServers["browser"].IsEnabled() {
		t.Fatal("blocked apply changed state")
	}
	mode.Apply = false
	mode.IdempotencyKey = "save-mode-only"
	saveConfirmed(t, f, mode)
	entry := f.cfg.MCPServers["browser"]
	disabled := false
	entry.Enabled = &disabled
	saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"browser": &entry}, IdempotencyKey: "save-disable-only"})
	for _, scope := range []string{"mode", ""} {
		preview, err := f.s.PreviewSaved(ctx, 3, scope)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: 3, ApplyScope: scope, Confirmation: preview.Confirmation, IdempotencyKey: "blocked-saved-" + scope})
		assertType(t, err, "mcp_mode_blocked")
	}
	f.runtime.apply = func(_ context.Context, _ Group, _ *config.Config, p Progress) error {
		if err := p.MCPAdmissionIntent("browser"); err != nil {
			return err
		}
		if err := p.MCPAdmissionClosed("browser"); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	op := saveConfirmed(t, f, Request{BaseRevision: 3, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"browser": &entry}, Apply: true, IdempotencyKey: "apply-disable"})
	f.s.worker.Wait()
	if f.s.Effective().MCPServers["browser"].IsEnabled() || len(f.s.PendingMCPCleanups()) != 1 {
		t.Fatal("disable did not leave pending retirement")
	}
	preview, err := f.s.PreviewSaved(ctx, 4, "mode")
	if err != nil || !reflect.DeepEqual(preview.Groups[0].BlockingMCP, []MCPModeBlocker{{Server: "browser", Reason: "pending_cleanup"}}) {
		t.Fatal(preview, err)
	}
	_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: 4, ApplyScope: "mode", Confirmation: preview.Confirmation, IdempotencyKey: "blocked-cleanup"})
	assertType(t, err, "mcp_mode_blocked")
	if err := f.s.ConfirmMCPCleanup(ctx, MCPCleanup{Name: "browser", OperationID: op.ID}); err != nil {
		t.Fatal(err)
	}
	f.runtime.apply = nil
	preview, err = f.s.PreviewSaved(ctx, 4, "mode")
	if err != nil || len(preview.Groups[0].BlockingMCP) != 0 {
		t.Fatal(preview, err)
	}
	_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: 4, ApplyScope: "mode", Confirmation: preview.Confirmation, IdempotencyKey: "mode-after-cleanup"})
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	if f.s.Effective().Mode != config.ExecModeLocal || f.s.Effective().MCPServers["browser"].IsEnabled() {
		t.Fatal("switch revived disabled MCP")
	}
	saveConfirmed(t, f, Request{BaseRevision: 4, Scope: "mode", Apply: true, IdempotencyKey: "return-docker", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}})
	f.s.worker.Wait()
	if f.s.Effective().Mode != config.ExecModeDocker || f.s.Effective().MCPServers["browser"].IsEnabled() || f.s.Desired().MCPServers["browser"].IsEnabled() {
		t.Fatal("returning to docker enabled MCP")
	}
}

func TestModeSwitchChecksLiveRetirementAndSubmissionAgain(t *testing.T) {
	f := setupPendingWith(t, func(c *config.Config) {
		c.Mode = config.ExecModeDocker
		disabled := false
		c.MCPServers = map[string]config.MCPServerCfg{"browser": {Transport: "streamable-http", URL: "http://127.0.0.1:18931/mcp", Modes: config.MCPModes{config.ExecModeDocker}, Enabled: &disabled}}
	})
	ctx := context.Background()
	if err := f.s.Activate(ctx, f.cfg, f.runtime); err != nil {
		t.Fatal(err)
	}
	req := Request{BaseRevision: 1, Scope: "mode", Apply: true, IdempotencyKey: "retirement-race", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeLocal)}}
	plan, err := f.s.Preview(ctx, req)
	if err != nil || len(plan.Groups[0].BlockingMCP) != 0 {
		t.Fatal(plan, err)
	}
	req.Confirmation = plan.Confirmation
	f.runtime.state.MCPPendingCleanup = []string{"browser"}
	_, err = f.s.Save(ctx, req)
	assertType(t, err, "mcp_mode_blocked")
	if f.s.revision != 1 || f.runtime.calls.Load() != 0 {
		t.Fatal("stale preview bypassed retirement")
	}
	preview, err := f.s.Preview(ctx, req)
	if err != nil || !reflect.DeepEqual(preview.Groups[0].BlockingMCP, []MCPModeBlocker{{Server: "browser", Reason: "pending_cleanup"}}) {
		t.Fatal(preview, err)
	}
}

func TestModeWorkerRechecksDependenciesBeforeRuntimeSideEffects(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	op := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}, IdempotencyKey: "saved-mode-for-worker"})
	f.runtime.state.MCPPendingCleanup = []string{"retiring"}
	f.s.mu.Lock()
	err := f.s.startLocked(op, f.s.desired, "")
	f.s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	stored, err := f.s.Operation(ctx, op.ID)
	if err != nil || stored.Status != "failed" || f.runtime.calls.Load() != 0 || f.s.Effective().Mode != f.cfg.Mode {
		t.Fatal("worker bypassed dependency check", stored, err)
	}
}

func TestLegacyAutomaticDenialRequiresManualDisableBeforeModeSwitch(t *testing.T) {
	f := setupPendingWith(t, func(c *config.Config) {
		c.MCPServers = map[string]config.MCPServerCfg{"browser": {Transport: "stdio", Command: "fixture-browser", Modes: config.MCPModes{config.ExecModeLocal}}}
	})
	ctx := context.Background()
	if err := f.s.Activate(ctx, f.cfg, f.runtime); err != nil {
		t.Fatal(err)
	}
	op := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeLocalRestricted)}, IdempotencyKey: "legacy-denial"})
	f.s.mu.Lock()
	for _, step := range []string{"mcp_intent", "mcp_closed", "mcp_cleanup_complete"} {
		if err := f.s.recordResourceProgress(op, op.Plan.Groups[0], f.s.desired, resourceProgress{Step: step, Name: "browser"}); err != nil {
			f.s.mu.Unlock()
			t.Fatal(err)
		}
	}
	f.s.mu.Unlock()
	disabled := false
	entry := f.cfg.MCPServers["browser"]
	entry.Enabled = &disabled
	saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"browser": &entry}, IdempotencyKey: "legacy-save-disable"})
	view, err := f.s.View(ctx)
	if err != nil || !slices.ContainsFunc(view.Units, func(unit UnitState) bool { return unit.Unit == "mcp:browser:admission" && unit.Status == "pending" }) {
		t.Fatal("legacy disabled target has no explicit application entry", view.Units, err)
	}
	preview, err := f.s.PreviewSaved(ctx, 3, "mode")
	if err != nil || !reflect.DeepEqual(preview.Groups[0].BlockingMCP, []MCPModeBlocker{{Server: "browser", Reason: "pending_disable"}}) {
		t.Fatal(preview, err)
	}
	_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: 3, ApplyScope: "mode", Confirmation: preview.Confirmation, IdempotencyKey: "legacy-blocked-switch"})
	assertType(t, err, "mcp_mode_blocked")
	preview, err = f.s.PreviewSaved(ctx, 3, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: 3, Confirmation: preview.Confirmation, IdempotencyKey: "legacy-combined-disable-switch"})
	assertType(t, err, "mcp_mode_blocked")
	op = saveConfirmed(t, f, Request{BaseRevision: 3, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"browser": &entry}, Changes: nil, Apply: true, IdempotencyKey: "legacy-apply-disable"})
	f.s.worker.Wait()
	stored, err := f.s.Operation(ctx, op.ID)
	if err != nil || stored.Status != "applied" || f.s.Effective().Mode != config.ExecModeLocal {
		t.Fatal(stored, err)
	}
	view, err = f.s.View(ctx)
	if err != nil || !slices.ContainsFunc(view.Units, func(unit UnitState) bool { return unit.Unit == "mcp:browser:admission" && unit.Status == "applied" }) {
		t.Fatal("explicit disable did not settle its pending projection", view.Units, err)
	}
	_, err = f.s.Save(ctx, Request{BaseRevision: 4, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"browser": &entry}, Apply: true, IdempotencyKey: "legacy-noop-disabled"})
	assertType(t, err, "no_changes")
	preview, err = f.s.PreviewSaved(ctx, 4, "mode")
	if err != nil || len(preview.Groups[0].BlockingMCP) != 0 {
		t.Fatal(preview, err)
	}
	_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: 4, ApplyScope: "mode", Confirmation: preview.Confirmation, IdempotencyKey: "legacy-safe-switch"})
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	if f.s.Effective().Mode != config.ExecModeLocalRestricted || f.s.Effective().MCPServers["browser"].IsEnabled() {
		t.Fatal("legacy denial was automatically reopened")
	}
}

func TestInterruptedModeChangeKeepsMCPInapplicable(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	localOnly := config.MCPServerCfg{Transport: "stdio", Command: "local-fixture", Modes: config.MCPModes{config.ExecModeLocal}}
	saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": &localOnly}, Apply: true, IdempotencyKey: "local-only-mcp"})
	f.s.worker.Wait()
	op := saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeLocalRestricted)}, IdempotencyKey: "legacy-mode-away"})
	// Model an interrupted denial written before mode switches required explicit disable.
	f.s.mu.Lock()
	err := f.s.recordResourceProgress(op, op.Plan.Groups[0], f.s.desired, resourceProgress{Step: "mcp_intent", Name: "example"})
	f.s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	baseline, err := restarted.StartupConfig(ctx)
	if err != nil || baseline.Mode != config.ExecModeLocal || baseline.MCPServers["example"].IsEnabled() {
		t.Fatal("the unchanged mode revived an inapplicable MCP", baseline, err)
	}
	unsafe := baseline.Clone()
	unsafe.MCPServers["example"] = localOnly
	if err := restarted.Activate(ctx, unsafe, f.runtime); err == nil {
		t.Fatal("startup accepted a config that reopens denied admission")
	}
	if err := restarted.Activate(ctx, baseline, f.runtime); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptedComputerIntentDoesNotReplayDelete(t *testing.T) {
	f := setupDocker(t)
	ctx := context.Background()
	oldID := strings.Repeat("a", 64)
	f.runtime.state.ComputerID, f.runtime.state.ComputerExists = oldID, true
	var deletes atomic.Int32
	f.runtime.apply = func(_ context.Context, g Group, _ *config.Config, p Progress) error {
		if err := p.ComputerIntent(f.s.ComputerOwner(), g.ComputerID); err != nil {
			return err
		}
		deletes.Add(1)
		if err := p.ComputerReceipt(f.s.ComputerOwner(), strings.Repeat("b", 64), ComputerRetained, ""); err == nil {
			t.Error("a receipt for a different Computer settled the intent")
		}
		return errors.New("could not verify deletion")
	}
	op := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}, Apply: true, IdempotencyKey: "ambiguous-delete"})
	f.s.worker.Wait()
	livePlan, err := f.s.PreviewSaved(ctx, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	liveRetry, err := f.s.ApplySaved(ctx, ApplyRequest{Revision: 2, Confirmation: livePlan.Confirmation, IdempotencyKey: "live-retry-ambiguous-delete"})
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	if stored, err := f.s.Operation(ctx, liveRetry.ID); err != nil || stored.Status != "unavailable" || f.runtime.calls.Load() != 1 {
		t.Fatal("unresolved intent allowed a live retry", stored, err)
	}
	restarted, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	recovery, err := restarted.ComputerRecovery(ctx)
	if err != nil || recovery == nil || recovery.OperationID != op.ID || recovery.TargetRevision != 2 || recovery.Owner != f.s.ComputerOwner() || recovery.OldID != oldID || recovery.Outcome != "" {
		t.Fatal(recovery, err)
	}
	if action := restarted.ResolveStartupComputer(ComputerObservation{Owner: recovery.Owner, OwnedID: oldID, Verified: true, PolicyVerified: true}); action != ComputerRecoveryUnavailable {
		t.Fatalf("same old ID did not settle an ambiguous request; got %s", action)
	}
	if action := restarted.ResolveStartupComputer(ComputerObservation{Owner: recovery.Owner, OldAbsent: true, Verified: true}); action != ComputerRecoveryUnavailable {
		t.Fatalf("absence alone did not settle an ambiguous request; got %s", action)
	}
	candidate, err := restarted.StartupConfig(ctx)
	if err != nil || candidate.DockerExecution.Memory != f.cfg.DockerExecution.Memory {
		t.Fatal(candidate, err)
	}
	if err := restarted.Activate(ctx, candidate, f.runtime); err != nil {
		t.Fatal(err)
	}
	view, err := restarted.View(ctx)
	if err != nil || view.Operation.Status != "unavailable" {
		t.Fatal(view.Operation, err)
	}
	found := false
	for _, unit := range view.Units {
		found = found || unit.Unit == computerBoundaryKey && unit.Status == "unavailable"
	}
	if !found {
		t.Fatal("Computer was not marked unavailable")
	}
	plan, err := restarted.PreviewSaved(ctx, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	retry, err := restarted.ApplySaved(ctx, ApplyRequest{Revision: 2, Confirmation: plan.Confirmation, IdempotencyKey: "retry-ambiguous-delete"})
	if err != nil {
		t.Fatal(err)
	}
	restarted.worker.Wait()
	if stored, err := restarted.Operation(ctx, retry.ID); err != nil || stored.Status != "unavailable" || deletes.Load() != 1 || f.runtime.calls.Load() != 1 {
		t.Fatal(stored, err, "delete count", deletes.Load())
	}
}

func TestVerifiedRetainedComputerAllowsOnlyExplicitRetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"runtime error", context.DeadlineExceeded},
		{"runtime returns nil", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupDocker(t)
			ctx := context.Background()
			oldID, newID := strings.Repeat("a", 64), strings.Repeat("b", 64)
			f.runtime.state.ComputerID, f.runtime.state.ComputerExists = oldID, true
			f.runtime.apply = func(_ context.Context, g Group, _ *config.Config, p Progress) error {
				if err := p.ComputerIntent(f.s.ComputerOwner(), g.ComputerID); err != nil {
					return err
				}
				if err := p.ComputerReceipt(f.s.ComputerOwner(), g.ComputerID, ComputerRetained, ""); err != nil {
					return err
				}
				boundary, err := f.s.ComputerRecovery(ctx)
				if err != nil || boundary == nil || boundary.Outcome != ComputerRetained {
					t.Error("retained receipt was not durable before the runtime returned", boundary, err)
				}
				return tc.err
			}
			op := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}, Apply: true, IdempotencyKey: "retained-computer"})
			f.s.worker.Wait()
			if stored, err := f.s.Operation(ctx, op.ID); err != nil || stored.Status != "failed" || stored.Cancelable {
				t.Fatal(stored, err)
			}
			if boundary, err := f.s.ComputerRecovery(ctx); err != nil || boundary != nil {
				t.Fatal(boundary, err)
			}
			if f.s.Effective().DockerExecution.Memory != "2g" || f.s.Desired().DockerExecution.Memory != "4g" || f.runtime.calls.Load() != 1 {
				t.Fatal("a failed rebuild changed the running policy, reverted Desired, or was replayed")
			}
			restarted, err := New(ctx, f.db, f.loc)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			candidate, err := restarted.StartupConfig(ctx)
			if err != nil || candidate.DockerExecution.Memory != "2g" {
				t.Fatal(candidate, err)
			}
			if boundary, err := restarted.ComputerRecovery(ctx); err != nil || boundary != nil {
				t.Fatal(boundary, err)
			}

			f.runtime.apply = func(_ context.Context, g Group, _ *config.Config, p Progress) error {
				if err := p.ComputerIntent(f.s.ComputerOwner(), g.ComputerID); err != nil {
					return err
				}
				return p.ComputerReceipt(f.s.ComputerOwner(), g.ComputerID, ComputerReplacement, newID)
			}
			plan, err := f.s.PreviewSaved(ctx, 2, "")
			if err != nil {
				t.Fatal(err)
			}
			retry, err := f.s.ApplySaved(ctx, ApplyRequest{Revision: 2, Confirmation: plan.Confirmation, IdempotencyKey: "explicit-retained-retry"})
			if err != nil {
				t.Fatal(err)
			}
			f.s.worker.Wait()
			if stored, err := f.s.Operation(ctx, retry.ID); err != nil || stored.Status != "applied" || f.s.Effective().DockerExecution.Memory != "4g" || f.runtime.calls.Load() != 2 {
				t.Fatal(stored, err, "calls", f.runtime.calls.Load())
			}
		})
	}
}

func TestRetainedComputerFinalizationCommitFailureIsAtomic(t *testing.T) {
	f := setupDocker(t)
	ctx := context.Background()
	secret, err := f.secrets.Create(ctx, "fixture_secret", "unchanged", "")
	if err != nil {
		t.Fatal(err)
	}
	f.runtime.state.ComputerID, f.runtime.state.ComputerExists = strings.Repeat("a", 64), true
	// The trigger succeeds inside the transaction, but its deferred violation
	// makes COMMIT fail after the DELETE and operation UPDATE both ran.
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `CREATE TABLE test_commit_parent(id INTEGER PRIMARY KEY);
		 CREATE TABLE test_commit_fault(id INTEGER REFERENCES test_commit_parent(id) DEFERRABLE INITIALLY DEFERRED);
		 CREATE TRIGGER test_retained_commit_fault AFTER DELETE ON settings_resource_boundaries WHEN OLD.phase='retained'
		 BEGIN INSERT INTO test_commit_fault VALUES(1); END;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.runtime.apply = func(_ context.Context, g Group, _ *config.Config, p Progress) error {
		if err := p.ComputerIntent(f.s.ComputerOwner(), g.ComputerID); err != nil {
			return err
		}
		if err := p.ComputerReceipt(f.s.ComputerOwner(), g.ComputerID, ComputerRetained, ""); err != nil {
			return err
		}
		return errors.New("old Computer was retained")
	}
	op := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}, Apply: true, IdempotencyKey: "retained-commit-fault"})
	f.s.worker.Wait()
	if f.db.IsReady() || f.s.Effective().DockerExecution.Memory != "2g" || f.s.resources[computerBoundaryKey].phase != string(ComputerRetained) {
		t.Fatal("failed COMMIT allowed application or cleared the in-memory boundary")
	}
	_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: 2, IdempotencyKey: "not-ready"})
	assertType(t, err, "settings_unavailable")
	_, err = f.s.Operation(ctx, op.ID)
	assertType(t, err, "settings_unavailable")
	if f.runtime.calls.Load() != 1 {
		t.Fatal("failed COMMIT let another attempt run")
	}
	_, readErr := f.secrets.Get(ctx, secret.Name)
	_, writeErr := f.secrets.Create(ctx, "another_secret", "never-persisted", "")
	for _, err := range []error{readErr, writeErr} {
		if status, kind, _ := secrets.SafeError(err); status != 503 || kind != "secrets_unavailable" {
			t.Fatalf("failed Settings COMMIT did not stop Secrets operations: %v", err)
		}
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(f.loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	recoveredSecrets, err := secrets.New(db, f.loc.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := recoveredSecrets.Get(ctx, secret.Name); err != nil || info.ETag != secret.ETag {
		t.Fatal("shared storage recovery did not preserve the Secret metadata", info, err)
	}
	if _, err := recoveredSecrets.Get(ctx, "another_secret"); err == nil {
		t.Fatal("a rejected Secret write was persisted")
	}
	if err := db.Read(ctx, func(tx *sql.Tx) error {
		var phase string
		if err := tx.QueryRowContext(ctx, "SELECT phase FROM settings_resource_boundaries WHERE resource_key=? AND operation_id=?", computerBoundaryKey, op.ID).Scan(&phase); err != nil {
			return err
		}
		stored, err := readOperation(ctx, tx, op.ID)
		if err == nil && (phase != string(ComputerRetained) || stored.Status != "applying") {
			t.Errorf("operation and boundary did not roll back together: %s, %s", phase, stored.Status)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVerifiedComputerReceiptRecoversOriginalTargetNotDesired(t *testing.T) {
	f := setupDocker(t)
	ctx := context.Background()
	oldID, replacement := strings.Repeat("a", 64), strings.Repeat("b", 64)
	f.runtime.state.ComputerID, f.runtime.state.ComputerExists = oldID, true
	f.runtime.apply = func(_ context.Context, g Group, _ *config.Config, p Progress) error {
		if err := p.ComputerIntent(f.s.ComputerOwner(), g.ComputerID); err != nil {
			return err
		}
		if err := p.ComputerReceipt(f.s.ComputerOwner(), g.ComputerID, ComputerReplacement, replacement); err != nil {
			return err
		}
		return ErrRuntimeUnavailable // Lost before the full environment checkpoint.
	}
	op := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}, Apply: true, IdempotencyKey: "verified-replacement"})
	f.s.worker.Wait()
	saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("8g")}, IdempotencyKey: "unconfirmed-replacement"})
	restarted, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	recovery, err := restarted.ComputerRecovery(ctx)
	if err != nil || recovery == nil || recovery.Outcome != ComputerReplacement || recovery.ReplacementID != replacement {
		t.Fatal(recovery, err)
	}
	baseline, err := restarted.StartupConfig(ctx)
	if err != nil || baseline.DockerExecution.Memory != "2g" {
		t.Fatal(baseline, err)
	}
	target, err := restarted.ApplyStartupTarget(ctx, baseline)
	if err != nil || target.DockerExecution.Memory != "4g" {
		t.Fatal(target, err)
	}
	observation := ComputerObservation{Owner: recovery.Owner, OwnedID: replacement, Verified: true, OldAbsent: true}
	if action := restarted.ResolveStartupComputer(observation); action != ComputerRecoveryUnavailable {
		t.Fatal(action)
	}
	observation.PolicyVerified = true
	if action := restarted.ResolveStartupComputer(observation); action != ComputerRecoveryTarget {
		t.Fatal(action)
	}
	target, err = restarted.StartupConfig(ctx)
	if err != nil || target.DockerExecution.Memory != "4g" || restarted.Desired().DockerExecution.Memory != "8g" {
		t.Fatal(target, err)
	}
	if err := restarted.Activate(ctx, target, f.runtime); err != nil {
		t.Fatal(err)
	}
	if stored, err := restarted.Operation(ctx, op.ID); err != nil || stored.Status != "applied" || f.runtime.calls.Load() != 1 {
		t.Fatal(stored, err)
	}
	if boundary, err := restarted.ComputerRecovery(ctx); err != nil || boundary != nil {
		t.Fatal(boundary, err)
	}
	if _, err := New(ctx, f.db, f.loc); err != nil {
		t.Fatal(err)
	}
}

func TestComputerRecoveryWaitsForSameGroupMCPRetirement(t *testing.T) {
	for _, absent := range []bool{false, true} {
		t.Run(fmt.Sprintf("local-process-absent=%t", absent), func(t *testing.T) {
			ctx := t.Context()
			f := setupDocker(t)
			servers := seedComputerMCP(t, f)
			previousCalls := f.runtime.calls.Load()
			oldID, newID := strings.Repeat("a", 64), strings.Repeat("b", 64)
			f.runtime.state.ComputerID, f.runtime.state.ComputerExists = oldID, true
			f.runtime.apply = func(_ context.Context, g Group, _ *config.Config, p Progress) error {
				if err := p.ComputerIntent(f.s.ComputerOwner(), g.ComputerID); err != nil {
					return err
				}
				if err := p.ComputerReceipt(f.s.ComputerOwner(), g.ComputerID, ComputerReplacement, newID); err != nil {
					return err
				}
				if err := p.MCPReplacementIntent("alias", mcpclient.RetirementEvidence{NoLocalProcess: absent}); err != nil {
					t.Error(err)
					return err
				}
				return ErrRuntimeUnavailable
			}
			op := saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "computer", Changes: map[string]json.RawMessage{
				computerPortsPath: computerHostPorts(18931, 9222, 6080),
			}, Apply: true, IdempotencyKey: "computer-receipt-with-mcp-intent"})
			f.s.worker.Wait()
			reopened, err := New(ctx, f.db, f.loc)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err := reopened.ResolveStartupMCPReplacements(ctx); err != nil {
				t.Fatal(err)
			}
			recovery, err := reopened.ComputerRecovery(ctx)
			if err != nil || recovery == nil || recovery.TargetBlocked == absent || recovery.ReplacementID != newID {
				t.Fatal(recovery, err)
			}
			wantDecision, wantStatus := ComputerRecoveryUnavailable, "unavailable"
			wantURL := servers["alias"].URL
			wantComputerRevision, wantMCPRevision := int64(1), int64(2)
			if absent {
				wantDecision, wantStatus = ComputerRecoveryTarget, "applied"
				wantURL, wantComputerRevision, wantMCPRevision = "http://127.0.0.1:18931/mcp", 3, 3
			}
			observation := ComputerObservation{Owner: recovery.Owner, OwnedID: newID, Verified: true, OldAbsent: true, PolicyVerified: true}
			if got := reopened.ResolveStartupComputer(observation); got != wantDecision {
				t.Fatalf("verified container alone did not establish group status: %s", got)
			}
			candidate, err := reopened.StartupConfig(ctx)
			if err != nil || candidate.MCPServers["alias"].URL != wantURL || candidate.MCPServers["alias"].IsEnabled() != absent {
				t.Fatal(candidate, err)
			}
			recoveryRuntime := &testRuntime{}
			if err := reopened.Activate(ctx, candidate, recoveryRuntime); err != nil {
				t.Fatal(err)
			}
			stored, err := reopened.Operation(ctx, op.ID)
			if err != nil || stored.Status != wantStatus || stored.Cancelable || f.runtime.calls.Load() != previousCalls+1 || recoveryRuntime.calls.Load() != 0 {
				t.Fatal(stored, err)
			}
			for unit, want := range map[string]int64{"computer_creation": wantComputerRevision, "mcp:alias:connection": wantMCPRevision} {
				if state := reopened.units[unit]; state.SourceRevision != want {
					t.Fatalf("wrong checkpoint for %s: %+v", unit, state)
				}
			}
		})
	}
}

const computerCrashPhaseEnv = "AGENT_COMPUTER_TEST_COMPUTER_CRASH_PHASE"

func TestComputerResourceSubprocessInterruption(t *testing.T) {
	if phase := os.Getenv(computerCrashPhaseEnv); phase != "" {
		runComputerCrashChild(t, phase)
		return
	}
	oldID, replacementID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, tc := range []struct {
		phase, ownedID, diskStatus, bootStatus, unitStatus, memory string
		hasBoundary                                                bool
		outcome                                                    ComputerOutcome
		checkpoint                                                 int64
	}{
		{"before-intent", oldID, "preparing", "interrupted", "pending", "2g", false, "", 1},
		{"intent", "", "applying", "unavailable", "unavailable", "2g", true, "", 1},
		{"receipt", replacementID, "applying", "unavailable", "unavailable", "2g", true, ComputerReplacement, 1},
		{"checkpoint", replacementID, "applied", "applied", "applied", "4g", false, "", 2},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			ctx := context.Background()
			f := setupDocker(t)
			owner := f.s.ComputerOwner()
			f.s.Close()
			if err := f.db.Close(); err != nil {
				t.Fatal(err)
			}
			// A file in the isolated fixture stands in for the exact owned ID;
			// an empty file means absence. Neither process contacts Docker.
			if err := os.WriteFile(computerCrashResourcePath(f.loc), []byte(oldID), 0600); err != nil {
				t.Fatal(err)
			}
			killComputerCrashChild(t, f.loc, tc.phase)
			id, err := os.ReadFile(computerCrashResourcePath(f.loc))
			if err != nil || string(id) != tc.ownedID {
				t.Fatalf("simulated owned ID after interruption = %q, want %q: %v", id, tc.ownedID, err)
			}
			reopen := func() (*storage.DB, *Service) {
				db, err := storage.Open(f.loc.DatabasePath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				s, err := New(ctx, db, f.loc)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(s.Close)
				return db, s
			}
			db, restarted := reopen()
			var opID string
			if err := db.Read(ctx, func(tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, `SELECT operation_id FROM settings_operations WHERE idempotency_key=?`, tc.phase).Scan(&opID)
			}); err != nil {
				t.Fatal(err)
			}
			assertOperation := func(s *Service, id, status string, cancelable bool) {
				t.Helper()
				op, err := s.Operation(ctx, id)
				if err != nil || op.TargetRevision != 2 || op.Status != status || op.Cancelable != cancelable ||
					len(op.Units) != 1 || op.Units[0].Unit != computerBoundaryKey || op.Units[0].Status != status || op.Units[0].SourceRevision != 2 {
					t.Fatalf("operation %s, want %s (cancelable=%t): %+v, %v", id, status, cancelable, op, err)
				}
			}
			assertOperation(restarted, opID, tc.diskStatus, tc.phase == "before-intent")
			assertComputerCrashCheckpoint(t, db, tc.checkpoint)
			var wantRecovery *ComputerRecovery
			if tc.hasBoundary {
				wantRecovery = &ComputerRecovery{OperationID: opID, TargetRevision: 2, Owner: owner, OldID: oldID, Outcome: tc.outcome}
				if tc.outcome == ComputerReplacement {
					wantRecovery.ReplacementID = replacementID
				}
			}
			assertRecovery := func(s *Service, want *ComputerRecovery) {
				t.Helper()
				if got, err := s.ComputerRecovery(ctx); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("durable recovery = %+v, want %+v: %v", got, want, err)
				}
			}
			assertRecovery(restarted, wantRecovery)
			observed := ComputerObservation{Owner: owner, OwnedID: string(id), Verified: true, OldAbsent: string(id) != oldID}
			if tc.hasBoundary {
				// Exact absence cannot settle intent. An exact replacement ID
				// without policy verification cannot settle a receipt either.
				if got := restarted.ResolveStartupComputer(observed); got != ComputerRecoveryUnavailable {
					t.Fatalf("insufficient evidence selected %s", got)
				}
			}
			runtime := &testRuntime{state: RuntimeState{ComputerID: string(id), ComputerExists: len(id) != 0}}
			activate := func(s *Service, wantMemory, wantDesired string) {
				t.Helper()
				candidate, err := s.StartupConfig(ctx)
				if err != nil || candidate.DockerExecution.Memory != wantMemory {
					t.Fatalf("startup candidate = %+v, want memory %s: %v", candidate, wantMemory, err)
				}
				if err := s.Activate(ctx, candidate, runtime); err != nil {
					t.Fatal(err)
				}
				s.worker.Wait()
				if s.Effective().DockerExecution.Memory != wantMemory || s.Desired().DockerExecution.Memory != wantDesired || runtime.calls.Load() != 0 {
					t.Fatal("startup replayed the interrupted apply or selected the wrong policy")
				}
			}
			activate(restarted, tc.memory, "4g")
			assertOperation(restarted, opID, tc.bootStatus, false)
			assertRecovery(restarted, wantRecovery)
			assertComputerCrashCheckpoint(t, db, tc.checkpoint)
			view, err := restarted.View(ctx)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(view.Units, func(u UnitState) bool { return u.Unit == computerBoundaryKey })
			if i == -1 {
				t.Fatal("Computer unit missing from startup view")
			}
			if unit := view.Units[i]; unit.SourceRevision != tc.checkpoint || unit.Status != tc.unitStatus {
				t.Fatalf("Computer unit = %+v, want %s at revision %d", unit, tc.unitStatus, tc.checkpoint)
			}
			switch tc.phase {
			case "intent":
				plan, err := restarted.PreviewSaved(ctx, 2, "")
				if err != nil {
					t.Fatal(err)
				}
				retry, err := restarted.ApplySaved(ctx, ApplyRequest{Revision: 2, Confirmation: plan.Confirmation, IdempotencyKey: "retry-after-kill"})
				if err != nil {
					t.Fatal(err)
				}
				restarted.worker.Wait()
				assertOperation(restarted, retry.ID, "unavailable", false)
				if runtime.calls.Load() != 0 {
					t.Fatal("an explicit apply replayed unresolved Computer work")
				}
			case "receipt":
				// A later verified boot may adopt only the bound target, not a
				// newer save-only revision, and still must not call Apply.
				newer := saveConfirmed(t, &fixture{s: restarted}, Request{BaseRevision: 2, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("8g")}, IdempotencyKey: "newer-save-only"})
				if newer.TargetRevision != 3 || newer.Status != "pending" {
					t.Fatalf("unexpected save-only operation: %+v", newer)
				}
				restarted.Close()
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				db, restarted = reopen()
				assertRecovery(restarted, wantRecovery)
				observed.PolicyVerified = true
				if got := restarted.ResolveStartupComputer(observed); got != ComputerRecoveryTarget {
					t.Fatalf("verified receipt selected %s", got)
				}
				activate(restarted, "4g", "8g")
				assertOperation(restarted, opID, "applied", false)
				assertRecovery(restarted, nil)
				assertComputerCrashCheckpoint(t, db, 2)
			}
		})
	}
}

func assertComputerCrashCheckpoint(t *testing.T, db *storage.DB, want int64) {
	t.Helper()
	ctx := context.Background()
	var got int64
	if err := db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT source_revision FROM settings_checkpoints WHERE unit_key=?`, computerBoundaryKey).Scan(&got)
	}); err != nil || got != want {
		t.Fatalf("durable Computer checkpoint = %d, want %d: %v", got, want, err)
	}
}

func computerCrashResourcePath(loc Location) string {
	return filepath.Join(filepath.Dir(loc.DatabasePath), "simulated-computer-id")
}

func killComputerCrashChild(t *testing.T, loc Location, phase string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestComputerResourceSubprocessInterruption$")
	cmd.Env = append(os.Environ(), computerCrashPhaseEnv+"="+phase, "AGENT_COMPUTER_TEST_COMPUTER_CRASH_DB="+loc.DatabasePath, "AGENT_COMPUTER_TEST_COMPUTER_CRASH_KEY="+loc.KeyPath)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	ready, signal, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	cmd.ExtraFiles = []*os.File{signal}
	// Leave stdin open without sending any bytes. The child cannot return
	// from the boundary or run cleanup while the parent waits for its marker.
	hold, err := cmd.StdinPipe()
	if err != nil {
		signal.Close()
		t.Fatal(err)
	}
	defer hold.Close()
	err = cmd.Start()
	signal.Close()
	if err != nil {
		t.Fatal(err)
	}
	marker, readErr := bufio.NewReader(ready).ReadString('\n')
	killErr := cmd.Process.Kill() // Only the disposable child started above.
	waitErr := cmd.Wait()
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if ctx.Err() != nil || readErr != nil || marker != phase+"\n" || killErr != nil || !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("child did not reach %s and die by SIGKILL: marker=%q read=%v kill=%v wait=%v context=%v\n%s", phase, marker, readErr, killErr, waitErr, ctx.Err(), &output)
	}
}

func runComputerCrashChild(t *testing.T, phase string) {
	loc := Location{DatabasePath: os.Getenv("AGENT_COMPUTER_TEST_COMPUTER_CRASH_DB"), KeyPath: os.Getenv("AGENT_COMPUTER_TEST_COMPUTER_CRASH_KEY")}
	signal := os.NewFile(3, "computer-crash-boundary") // Inherited from the test parent.
	defer signal.Close()
	pause := func() error {
		if _, err := fmt.Fprintln(signal, phase); err != nil {
			return err
		}
		var release [1]byte
		_, err := os.Stdin.Read(release[:])
		return fmt.Errorf("child was released without being killed: %v", err)
	}
	ctx := context.Background()
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(ctx, db, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runtime := &testRuntime{state: RuntimeState{ComputerID: strings.Repeat("a", 64), ComputerExists: true}}
	runtime.apply = func(_ context.Context, g Group, _ *config.Config, p Progress) (err error) {
		defer func() {
			if err != nil {
				t.Error(err)
			}
		}()
		if g.Key != "environment" || g.ComputerID != runtime.state.ComputerID {
			return fmt.Errorf("unexpected apply group: %+v", g)
		}
		if phase == "before-intent" {
			return pause()
		}
		if err := p.ComputerIntent(s.ComputerOwner(), g.ComputerID); err != nil {
			return err
		}
		if err := os.WriteFile(computerCrashResourcePath(loc), nil, 0600); err != nil {
			return err
		}
		if phase == "intent" {
			return pause()
		}
		replacementID := strings.Repeat("b", 64)
		if err := os.WriteFile(computerCrashResourcePath(loc), []byte(replacementID), 0600); err != nil {
			return err
		}
		if err := p.ComputerReceipt(s.ComputerOwner(), g.ComputerID, ComputerReplacement, replacementID); err != nil {
			return err
		}
		if phase == "receipt" {
			return pause()
		}
		return nil
	}
	candidate, err := s.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, candidate, runtime); err != nil {
		t.Fatal(err)
	}
	op := saveConfirmed(t, &fixture{s: s}, Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}, Apply: true, IdempotencyKey: phase})
	s.worker.Wait()
	if phase != "checkpoint" {
		t.Fatalf("worker returned before interruption at %s", phase)
	}
	if stored, err := s.Operation(ctx, op.ID); err != nil || stored.Status != "applied" {
		t.Fatalf("worker did not finish the checkpoint: %+v, %v", stored, err)
	}
	assertComputerCrashCheckpoint(t, db, 2)
	t.Fatal(pause())
}

func TestMissingOperationPreventsComputerIntent(t *testing.T) {
	f := setupDocker(t)
	ctx := context.Background()
	f.runtime.state.ComputerID, f.runtime.state.ComputerExists = strings.Repeat("a", 64), true
	entered, resume := make(chan struct{}), make(chan struct{})
	defer close(resume)
	progressResult := make(chan error, 1)
	f.runtime.apply = func(_ context.Context, g Group, _ *config.Config, p Progress) error {
		close(entered)
		<-resume
		err := p.ComputerIntent(f.s.ComputerOwner(), g.ComputerID)
		progressResult <- err
		return err
	}
	op := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}, Apply: true, IdempotencyKey: "missing-operation"})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Computer apply did not reach the runtime")
	}
	if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "DELETE FROM settings_operations WHERE operation_id=?", op.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	resume <- struct{}{}
	if err := <-progressResult; !errors.Is(err, storage.ErrUnavailable) {
		t.Fatalf("an unrecorded operation was allowed to cross the resource boundary: %v", err)
	}
}

func TestInvalidBoundOperationFailsClosedAtStartup(t *testing.T) {
	t.Run("invalid group", func(t *testing.T) { testInvalidBoundOperation(t, false) })
	t.Run("missing operation", func(t *testing.T) { testInvalidBoundOperation(t, true) })
}

func testInvalidBoundOperation(t *testing.T, missing bool) {
	t.Helper()
	f := setupDocker(t)
	ctx := context.Background()
	f.runtime.state.ComputerID, f.runtime.state.ComputerExists = strings.Repeat("a", 64), true
	f.runtime.apply = func(_ context.Context, g Group, _ *config.Config, p Progress) error {
		if err := p.ComputerIntent(f.s.ComputerOwner(), g.ComputerID); err != nil {
			return err
		}
		return ErrRuntimeUnavailable
	}
	op := saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}, Apply: true, IdempotencyKey: "corrupt-operation"})
	f.s.worker.Wait()
	if missing {
		// A normal storage handle enforces the foreign key. Only corrupt the
		// disposable fixture to exercise the startup dangling-record check.
		external, err := sql.Open("sqlite", "file:"+f.loc.DatabasePath+"?mode=rw")
		if err != nil {
			t.Fatal(err)
		}
		defer external.Close()
		if _, err := external.ExecContext(ctx, "DELETE FROM settings_operations WHERE operation_id=?", op.ID); err != nil {
			t.Fatal(err)
		}
	} else if err := f.db.Write(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE settings_operations SET record_json=json_set(record_json,'$.plan.groups',json('[]')) WHERE operation_id=?`, op.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := New(ctx, f.db, f.loc); err == nil {
		t.Fatal("corrupt operation was ignored at startup")
	}
}

func seedComputerMCP(t *testing.T, f *fixture) map[string]*config.MCPServerCfg {
	t.Helper()
	stateDir := f.cfg.DockerExecution.StateDir
	token := filepath.Join(stateDir, "api-token")
	alias := filepath.Join(t.TempDir(), "token-alias")
	sibling := filepath.Join(stateDir, "other-token")
	for _, path := range []string{token, sibling} {
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(token, alias); err != nil {
		t.Fatal(err)
	}
	const endpoint = "http://127.0.0.1:8931/mcp"
	disabled := false
	servers := map[string]*config.MCPServerCfg{
		"alias":      {Transport: "streamable-http", URL: endpoint, BearerTokenFile: alias},
		"disabled":   {Transport: "streamable-http", URL: endpoint, BearerTokenFile: token, Enabled: &disabled, Modes: config.MCPModes{config.ExecModeDocker}},
		"gateway":    {Transport: "streamable-http", URL: endpoint, BearerTokenFile: token},
		"sibling":    {Transport: "streamable-http", URL: endpoint + "?fixture=sibling", BearerTokenFile: sibling},
		"other_port": {Transport: "streamable-http", URL: "http://127.0.0.1:9222/mcp", BearerTokenFile: sibling},
	}
	saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mcp", Servers: servers, Apply: true, IdempotencyKey: "seed-computer-mcp"})
	f.s.worker.Wait()
	if len(f.s.Effective().MCPServers) != len(servers) {
		t.Fatal("failed to apply fixture MCP definitions")
	}
	return servers
}

func TestComputerPortRemapOnlyDerivesExactAssociations(t *testing.T) {
	f := setupDocker(t)
	ctx := context.Background()
	servers := seedComputerMCP(t, f)
	req := Request{BaseRevision: 2, Scope: "computer", Changes: map[string]json.RawMessage{
		computerPortsPath: computerHostPorts(8931, 19222, 6080),
	}, IdempotencyKey: "remap-computer-mcp"}
	plan, err := f.s.Preview(ctx, req)
	if err != nil || len(plan.Changes) != 1 || plan.Changes[0].Path != computerPortsPath {
		t.Fatalf("unrelated port change rewrote an MCP definition: %+v, %v", plan, err)
	}

	// Keep all fixed loopback bindings while remapping the Playwright host port.
	ports := []string{"127.0.0.1:18931:8931", "127.0.0.1:19222:9222", "127.0.0.1:6080:6080"}
	req.Changes[computerPortsPath] = computerHostPorts(18931, 19222, 6080)
	plan, err = f.s.Preview(ctx, req)
	wantUnits := []string{"computer_creation", "mcp:alias:connection", "mcp:disabled:connection", "mcp:gateway:connection"}
	if err != nil || len(plan.Changes) != 4 || len(plan.Groups) != 1 || plan.Groups[0].Key != "environment" || !reflect.DeepEqual(plan.Groups[0].Units, wantUnits) {
		t.Fatalf("expected one exact environment group: %+v, %v", plan, err)
	}
	_, err = f.s.Save(ctx, req)
	assertType(t, err, "preview_expired")
	if f.s.revision != 2 {
		t.Fatal("unconfirmed cross-group change was saved")
	}
	req.Confirmation = plan.Confirmation
	if _, err := f.s.Save(ctx, req); err != nil {
		t.Fatal(err)
	}
	desired := f.s.Desired()
	for name, original := range servers {
		want := *original
		if name == "alias" || name == "disabled" || name == "gateway" {
			want.URL = "http://127.0.0.1:18931/mcp"
		}
		if got := desired.MCPServers[name]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", name, got, want)
		}
	}
	if f.s.Effective().MCPServers["alias"].URL != servers["alias"].URL {
		t.Fatal("save-only changed the runtime")
	}

	// Applying a later edit to the same creation unit must take the saved
	// connections along, even though the request itself doesn't change ports.
	apply := Request{BaseRevision: 3, Scope: "computer", Changes: map[string]json.RawMessage{
		"docker_execution.memory": raw("4g"),
	}, Apply: true, IdempotencyKey: "apply-creation-with-saved-remap"}
	plan, err = f.s.Preview(ctx, apply)
	if err != nil || len(plan.Changes) != 1 || len(plan.Groups) != 1 || !reflect.DeepEqual(plan.Groups[0].Units, wantUnits) {
		t.Fatalf("saved association missing from creation apply: %+v, %v", plan, err)
	}
	op := saveConfirmed(t, f, apply)
	f.s.worker.Wait()
	if stored, err := f.s.Operation(ctx, op.ID); err != nil || stored.Status != "applied" {
		t.Fatalf("joint apply: %+v, %v", stored, err)
	}
	effective := f.s.Effective()
	if !reflect.DeepEqual(effective.DockerExecution.Ports, ports) || !reflect.DeepEqual(effective.MCPServers, desired.MCPServers) {
		t.Fatal("port mappings and exact MCP definitions were not applied together")
	}
}

func TestComputerPortRemovalIsRefusedEvenWithAssociatedDefinitions(t *testing.T) {
	f := setup(t)
	seedComputerMCP(t, f)
	before := f.s.Desired()
	for _, tc := range []struct {
		path  string
		value any
		kind  string
	}{
		{"docker_execution.ports", []string{"127.0.0.1:9222:9222"}, "invalid_field"},
		{computerPortsPath, map[string]int{"cdp": 9222, "novnc": 6080}, "invalid_settings"},
	} {
		req := Request{BaseRevision: 2, Scope: "computer", IdempotencyKey: "remove-computer-mcp-port", Changes: map[string]json.RawMessage{
			tc.path: raw(tc.value),
		}, Servers: map[string]*config.MCPServerCfg{"alias": nil, "disabled": nil, "gateway": nil}}
		_, err := f.s.Preview(t.Context(), req)
		assertType(t, err, tc.kind)
		_, err = f.s.Save(t.Context(), req)
		assertType(t, err, tc.kind)
	}
	if f.s.revision != 2 || !reflect.DeepEqual(f.s.Desired(), before) {
		t.Fatal("refused port removal altered associated MCP definitions")
	}
}

func TestComputerPortConflictsDoNotDeriveAnAssociation(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	seedComputerMCP(t, f)
	for _, ports := range []json.RawMessage{
		computerHostPorts(18931, 18931, 6080), // Overlapping host bindings.
		computerHostPorts(8080, 9222, 6080),   // Agent Computer HTTP listener conflict.
		computerHostPorts(65536, 9222, 6080),  // Outside the host port range.
	} {
		req := Request{BaseRevision: 2, Scope: "computer", Changes: map[string]json.RawMessage{computerPortsPath: ports}}
		_, err := f.s.Preview(ctx, req)
		assertType(t, err, "invalid_settings")
	}
	if f.s.Desired().MCPServers["alias"].URL != "http://127.0.0.1:8931/mcp" {
		t.Fatal("invalid mappings changed the saved definition")
	}
}

func TestComputerConfirmationTracksOnlyAffectedMCPActivity(t *testing.T) {
	f := setupDocker(t)
	ctx := context.Background()
	seedComputerMCP(t, f)
	req := Request{BaseRevision: 2, Scope: "computer", Changes: map[string]json.RawMessage{
		"docker_execution.memory": raw("4g"),
	}, Apply: true, IdempotencyKey: "confirm-computer-impact"}
	preview := func() Plan {
		t.Helper()
		plan, err := f.s.Preview(ctx, req)
		if err != nil || len(plan.Groups) != 1 || plan.Groups[0].Key != "environment" || !reflect.DeepEqual(plan.Groups[0].Units, []string{"computer_creation"}) {
			t.Fatalf("expected unchanged associations to affect only the impact: %+v, %v", plan, err)
		}
		return plan
	}
	initial := preview()
	f.runtime.state.Active["mcp:sibling"] = 3
	f.runtime.state.Active["mcp:other_port"] = 4
	f.runtime.state.Active["filesystem"] = 5
	f.runtime.state.Generation++
	if unrelated := preview(); unrelated.Confirmation != initial.Confirmation || unrelated.Groups[0].Active != 0 {
		t.Fatal("unrelated runtime activity invalidated the preview")
	}
	f.runtime.state.Active["mcp:alias"] = 1
	expanded := preview()
	if expanded.Confirmation == initial.Confirmation || expanded.Groups[0].Active != 1 {
		t.Fatal("additional work on the aliased Computer gateway did not invalidate the preview")
	}
	req.Confirmation = initial.Confirmation
	_, err := f.s.Save(ctx, req)
	assertType(t, err, "preview_expired")
	f.runtime.state.Active["mcp:alias"] = 0
	f.runtime.state.Active["mcp:gateway"] = 1
	moved := preview()
	if moved.Confirmation == expanded.Confirmation || moved.Groups[0].Active != expanded.Groups[0].Active {
		t.Fatal("confirmation did not bind per-service impact")
	}
	req.Confirmation = moved.Confirmation
	f.runtime.state.Active["mcp:sibling"]++
	if _, err := f.s.Save(ctx, req); err != nil {
		t.Fatalf("unrelated activity blocked a confirmed save: %v", err)
	}
	f.s.worker.Wait()
}

type computerPreparingRuntime struct {
	*testRuntime
	preparations atomic.Int32
	prepare      func(context.Context, *config.Config, func(docker.ImagePreparationUpdate)) (string, error)
}

func (r *computerPreparingRuntime) PrepareComputerImage(ctx context.Context, cfg *config.Config, report func(docker.ImagePreparationUpdate)) (string, error) {
	r.preparations.Add(1)
	return r.prepare(ctx, cfg, report)
}

func setupComputerPreparation(t *testing.T, prepare func(context.Context, *config.Config, func(docker.ImagePreparationUpdate)) (string, error)) (*fixture, *computerPreparingRuntime, Request) {
	t.Helper()
	f := setupPendingDocker(t)
	f.runtime.state.ComputerExists = true
	f.runtime.state.ComputerID = strings.Repeat("a", 64)
	r := &computerPreparingRuntime{testRuntime: f.runtime, prepare: prepare}
	candidate, err := f.s.StartupConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.Activate(t.Context(), candidate, r); err != nil {
		t.Fatal(err)
	}
	return f, r, Request{BaseRevision: 1, Scope: "computer", IdempotencyKey: "save-official-template", Changes: map[string]json.RawMessage{
		"docker_execution.template_id": raw(config.DebianComputerTemplateID),
	}}
}

func saveComputerPreparationTarget(t *testing.T, f *fixture, req Request) ApplyRequest {
	t.Helper()
	op := saveConfirmed(t, f, req)
	plan, err := f.s.PreviewSaved(t.Context(), op.TargetRevision, "computer")
	if err != nil || !plan.PrepareComputer {
		t.Fatalf("saved Computer plan did not require preparation: %+v, %v", plan, err)
	}
	return ApplyRequest{Revision: op.TargetRevision, ApplyScope: "computer", Confirmation: plan.Confirmation, IdempotencyKey: "prepare-official-template"}
}

func startComputerPreparation(t *testing.T, f *fixture, req ApplyRequest) ComputerPreparation {
	t.Helper()
	p, err := f.s.PrepareComputer(t.Context(), req)
	if err != nil || p.ID == "" || p.Status != "checking" || !p.HasComputer {
		t.Fatalf("preparation did not start for retained Computer: %+v, %v", p, err)
	}
	return p
}

func TestComputerRebuildRequiresPreparationAndFinalConfirmation(t *testing.T) {
	ctx := t.Context()
	template, _ := config.LookupComputerTemplate(config.DebianComputerTemplateID)
	imageID := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(t.Name())))
	f, runtime, draft := setupComputerPreparation(t, func(_ context.Context, cfg *config.Config, _ func(docker.ImagePreparationUpdate)) (string, error) {
		if cfg.DockerExecution.TemplateID != template.ID || cfg.DockerExecution.TemplateVersion != "latest" || cfg.DockerExecution.Image != template.Image {
			t.Errorf("preparer did not receive the selected official template: %+v", cfg.DockerExecution)
		}
		return imageID, nil
	})
	assertUntouched := func(revision int64) {
		t.Helper()
		if f.s.revision != revision || runtime.calls.Load() != 0 || f.s.Effective().DockerExecution.TemplateID != config.DefaultComputerTemplateID {
			t.Fatal("Computer policy changed or runtime apply was invoked without final confirmation")
		}
	}
	direct := draft
	direct.Apply = true
	plan, err := f.s.Preview(ctx, direct)
	if err != nil || !plan.PrepareComputer {
		t.Fatalf("direct apply preview did not require preparation: %+v, %v", plan, err)
	}
	direct.Confirmation = plan.Confirmation
	_, err = f.s.Save(ctx, direct)
	assertType(t, err, "computer_preparation_required")
	assertUntouched(1)
	if runtime.preparations.Load() != 0 {
		t.Fatal("direct apply started image preparation")
	}

	prepare := saveComputerPreparationTarget(t, f, draft)
	apply := prepare
	apply.IdempotencyKey = "confirm-official-template"
	apply.ConfirmRebuild = true
	_, err = f.s.ApplySaved(ctx, apply)
	assertType(t, err, "computer_preparation_required")
	assertUntouched(2)

	p := startComputerPreparation(t, f, prepare)
	f.s.worker.Wait()
	ready, err := f.s.ComputerPreparation(p.ID, false)
	if err != nil || ready.Status != "ready" {
		t.Fatalf("prepared image was not ready: %+v, %v", ready, err)
	}
	repeated, err := f.s.PrepareComputer(ctx, prepare)
	if err != nil || repeated != ready || runtime.preparations.Load() != 1 {
		t.Fatalf("idempotent preparation retry did not return the same receipt: %+v, %v", repeated, err)
	}
	apply.PreparationID, apply.ConfirmRebuild = p.ID, false
	_, err = f.s.ApplySaved(ctx, apply)
	assertType(t, err, "computer_rebuild_confirmation_required")
	assertUntouched(2)

	oldID := runtime.state.ComputerID
	runtime.apply = func(ctx context.Context, g Group, cfg *config.Config, progress Progress) error {
		if PreparedComputerImage(ctx) != imageID || g.ComputerID != oldID || cfg.DockerExecution.TemplateID != template.ID || cfg.DockerExecution.TemplateVersion != "latest" {
			t.Errorf("apply did not use the approved image and Computer: %+v, image=%q", g, PreparedComputerImage(ctx))
		}
		owner := f.s.ComputerOwner()
		if err := progress.ComputerIntent(owner, oldID); err != nil {
			return err
		}
		return progress.ComputerReceipt(owner, oldID, ComputerReplacement, strings.Repeat("b", 64))
	}
	apply.ConfirmRebuild = true
	op, err := f.s.ApplySaved(ctx, apply)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	_, err = f.s.ComputerPreparation(p.ID, false)
	assertType(t, err, "preparation_not_found")
	replayed, err := f.s.ApplySaved(ctx, apply)
	if err != nil || replayed.ID != op.ID || replayed.Status != "applied" || runtime.calls.Load() != 1 || f.s.Effective().DockerExecution.TemplateID != template.ID {
		t.Fatalf("confirmed apply did not settle exactly once: %+v, %v", replayed, err)
	}
	apply.ConfirmRebuild = false
	_, err = f.s.ApplySaved(ctx, apply)
	assertType(t, err, "idempotency_conflict")
}

func TestComputerPreparationRetainsProgressUntilVerificationFinishes(t *testing.T) {
	pulling, verifying, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	next := make(chan struct{})
	var advance, complete sync.Once
	proceed := func() { advance.Do(func() { close(next) }) }
	finalize := func() { complete.Do(func() { close(finish) }) }
	imageID := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(t.Name())))
	f, runtime, draft := setupComputerPreparation(t, func(ctx context.Context, _ *config.Config, report func(docker.ImagePreparationUpdate)) (string, error) {
		report(docker.ImagePreparationUpdate{Phase: "pulling"})
		report(docker.ImagePreparationUpdate{Layer: docker.ImagePullLayer{ID: "aaaaaaaaaaaa", Status: "downloading", Current: 32, Total: 128}})
		report(docker.ImagePreparationUpdate{Layer: docker.ImagePullLayer{ID: "aaaaaaaaaaaa", Status: "downloading", Current: 64}})
		report(docker.ImagePreparationUpdate{Layer: docker.ImagePullLayer{ID: "bbbbbbbbbbbb", Status: "cached"}})
		close(pulling)
		select {
		case <-next:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		report(docker.ImagePreparationUpdate{Layer: docker.ImagePullLayer{ID: "aaaaaaaaaaaa", Status: "complete"}})
		report(docker.ImagePreparationUpdate{Phase: "verifying"})
		close(verifying)
		select {
		case <-finish:
			return imageID, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	defer proceed()
	defer finalize()
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("image preparation did not reach the expected stage")
		}
	}
	req := saveComputerPreparationTarget(t, f, draft)
	started := startComputerPreparation(t, f, req)
	wait(pulling)
	view, err := f.s.View(t.Context())
	if err != nil || view.ComputerPreparation == nil || view.ComputerPreparation.ID != started.ID || view.ComputerPreparation.Status != "pulling" {
		t.Fatalf("settings did not expose the active preparation: %+v, %v", view.ComputerPreparation, err)
	}
	first := view.ComputerPreparation.Progress
	if first == nil || first.ObservedLayers != 2 || first.CompletedLayers != 1 || first.Layers[0].Current != 64 || first.Layers[0].Total != 128 {
		t.Fatalf("unexpected progress snapshot: %+v", first)
	}
	proceed()
	wait(verifying)
	resumed, err := f.s.ComputerPreparation(started.ID, false)
	if err != nil || resumed.Status != "verifying" || resumed.Progress == nil || resumed.Progress.CompletedLayers != 2 || first.Layers[0].Status != "downloading" {
		t.Fatalf("unexpected verification snapshot after reopening: %+v, %v", resumed, err)
	}
	apply := req
	apply.IdempotencyKey, apply.PreparationID, apply.ConfirmRebuild = "confirm-progress", started.ID, true
	_, err = f.s.ApplySaved(t.Context(), apply)
	assertType(t, err, "computer_preparation_required")
	req.IdempotencyKey = "another-preparation"
	_, err = f.s.PrepareComputer(t.Context(), req)
	assertType(t, err, "preparation_active")
	finalize()
	f.s.worker.Wait()
	ready, err := f.s.ComputerPreparation(started.ID, false)
	if err != nil || ready.Status != "ready" || runtime.preparations.Load() != 1 || runtime.calls.Load() != 0 {
		t.Fatalf("verification did not settle without applying: %+v, %v", ready, err)
	}
	apply.ConfirmRebuild = false
	_, err = f.s.ApplySaved(t.Context(), apply)
	assertType(t, err, "computer_rebuild_confirmation_required")
}

func TestComputerPreparationCannotApplyAfterInventoryChangeFailureOrCancel(t *testing.T) {
	for _, scenario := range []string{"changed Computer", "pull failed", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			const privateError = "private registry failure"
			pullStarted := make(chan struct{})
			pullCanceled := make(chan struct{})
			f, runtime, draft := setupComputerPreparation(t, func(ctx context.Context, _ *config.Config, report func(docker.ImagePreparationUpdate)) (string, error) {
				report(docker.ImagePreparationUpdate{Phase: "pulling"})
				close(pullStarted)
				switch scenario {
				case "pull failed":
					return "", errors.New(privateError)
				case "canceled":
					<-ctx.Done()
					close(pullCanceled)
					return "", ctx.Err()
				default:
					return "sha256:" + strings.Repeat("b", 64), nil
				}
			})
			prepare := saveComputerPreparationTarget(t, f, draft)
			p := startComputerPreparation(t, f, prepare)
			if scenario == "canceled" {
				select {
				case <-pullStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("preparation did not start pulling")
				}
				pulling, err := f.s.ComputerPreparation(p.ID, false)
				if err != nil || pulling.Status != "pulling" {
					t.Fatalf("pull state was not visible: %+v, %v", pulling, err)
				}
				canceled, err := f.s.ComputerPreparation(p.ID, true)
				if err != nil || canceled.Status != "canceled" {
					t.Fatalf("cancel failed: %+v, %v", canceled, err)
				}
				select {
				case <-pullCanceled:
				case <-time.After(5 * time.Second):
					t.Fatal("cancel did not reach the pull worker")
				}
			}
			f.s.worker.Wait()
			result, err := f.s.ComputerPreparation(p.ID, false)
			want := map[string]string{"changed Computer": "ready", "pull failed": "failed", "canceled": "canceled"}[scenario]
			if err != nil || result.Status != want || strings.Contains(result.Error, privateError) || want == "failed" && result.Error == "" {
				t.Fatalf("unexpected preparation result: %+v, %v", result, err)
			}
			if scenario == "changed Computer" {
				runtime.state.ComputerID = strings.Repeat("c", 64)
			}
			apply := prepare
			apply.IdempotencyKey, apply.PreparationID, apply.ConfirmRebuild = "confirm-official-template", p.ID, true
			_, err = f.s.ApplySaved(t.Context(), apply)
			assertType(t, err, "computer_preparation_required")
			if runtime.calls.Load() != 0 || f.s.Effective().DockerExecution.TemplateID != config.DefaultComputerTemplateID {
				t.Fatal("invalid preparation reached runtime apply")
			}
		})
	}
}

func TestFieldCoverage(t *testing.T) {
	c := setup(t).cfg
	o, err := object(c)
	if err != nil {
		t.Fatal(err)
	}
	covered := map[string]bool{}
	for _, f := range fields {
		covered[f.Path] = true
	}
	var walk func(string, map[string]any)
	walk = func(prefix string, values map[string]any) {
		for name, value := range values {
			path := prefix + name
			if path == "mcpServers" {
				continue
			}
			if covered[path] {
				delete(covered, path)
				continue
			}
			if children, ok := value.(map[string]any); ok {
				walk(path+".", children)
			} else {
				t.Errorf("missing field metadata for %s", path)
			}
		}
	}
	walk("", o)
	if len(covered) != 0 {
		t.Errorf("field metadata is not backed by business settings: %v", covered)
	}
	if len(o) != 12 {
		t.Fatalf("business top-level fields changed: %d", len(o))
	}
}
