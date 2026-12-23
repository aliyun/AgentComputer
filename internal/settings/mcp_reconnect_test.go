package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/storage"
)

const reconnectTestServer = "reconnect-test"

func installReconnectTestServer(t *testing.T, f *fixture) *config.MCPServerCfg {
	t.Helper()
	ctx := context.Background()
	definition := &config.MCPServerCfg{Transport: "stdio", Command: "running-command"}
	req := Request{BaseRevision: 1, Scope: "mcp", Apply: true, IdempotencyKey: "install-reconnect-test-server", Servers: map[string]*config.MCPServerCfg{reconnectTestServer: definition}}
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	op, err := f.s.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	if stored, err := f.s.Operation(ctx, op.ID); err != nil || stored.Status != "applied" {
		t.Fatalf("install: %+v %v", stored, err)
	}
	return definition
}

type stagedTestRuntime struct {
	*testRuntime
	stage func(context.Context, Group, *config.Config, Progress) (func(bool), error)
}

func (r stagedTestRuntime) ApplyStaged(ctx context.Context, g Group, c *config.Config, p Progress) (func(bool), error) {
	return r.stage(ctx, g, c, p)
}

func TestMCPResultCommitFailureDoesNotReleaseStagedConnection(t *testing.T) {
	for _, route := range []string{"settings", "reconnect"} {
		t.Run(route, func(t *testing.T) {
			ctx := t.Context()
			f := setupPendingWith(t, func(c *config.Config) {
				c.MCPServers = map[string]config.MCPServerCfg{reconnectTestServer: {Transport: "stdio", Command: "running-command"}}
			})
			var activationCount atomic.Int32
			var settled atomic.Bool
			activate := func() { activationCount.Add(1) }
			evidence := mcpclient.RetirementEvidence{NoLocalProcess: true}
			runtime := stagedTestRuntime{testRuntime: f.runtime, stage: func(_ context.Context, _ Group, _ *config.Config, p Progress) (func(bool), error) {
				err := p.MCPReplacementIntent(reconnectTestServer, evidence)
				return func(committed bool) {
					settled.Store(true)
					if committed {
						activate()
					}
				}, err
			}}
			if err := f.s.Activate(ctx, f.cfg, runtime); err != nil {
				t.Fatal(err)
			}
			if err := f.db.Write(ctx, func(conn *sql.Conn) error {
				_, err := conn.ExecContext(ctx, `CREATE TABLE test_mcp_commit_fault (
					revision INTEGER REFERENCES settings_revisions(revision) DEFERRABLE INITIALLY DEFERRED
				); CREATE TRIGGER test_mcp_result_fault AFTER DELETE ON settings_resource_boundaries WHEN OLD.kind='mcp_replacement'
				BEGIN INSERT INTO test_mcp_commit_fault VALUES(-1); END;`)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var op *Operation
			if route == "settings" {
				op = saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mcp", Apply: true, IdempotencyKey: "failed-result", Servers: map[string]*config.MCPServerCfg{
					reconnectTestServer: {Transport: "stdio", Command: "target-command"},
				}})
			} else {
				f.s.SetMCPReconnectHooks(MCPReconnectHooks{
					Context: ctx, Gate: inflight.New(), DrainBudget: time.Second,
					Inspect: func(string) (uint64, int, bool) { return 17, 0, true },
					Reconnect: func(_ context.Context, _ string, _ uint64, _ int, record func(mcpclient.RetirementEvidence) error) (func(), error) {
						return activate, record(evidence)
					},
				})
				target := MCPReconnectTarget{1, reconnectTestServer}
				plan, err := f.s.PreviewMCPReconnect(target)
				if err != nil {
					t.Fatal(err)
				}
				op, err = f.s.ReconnectMCP(ctx, MCPReconnectRequest{target, "failed-result", plan.Confirmation})
				if err != nil {
					t.Fatal(err)
				}
			}
			f.s.worker.Wait()
			if f.db.IsReady() || activationCount.Load() != 0 || route == "settings" && !settled.Load() || f.s.Effective().MCPServers[reconnectTestServer].Command != "running-command" {
				t.Fatal("failed result COMMIT released a new connection or changed the checkpoint")
			}
			if err := f.db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := storage.Open(f.loc.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err := reopened.Read(ctx, func(tx *sql.Tx) error {
				var count int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings_resource_boundaries WHERE resource_key=? AND operation_id=? AND phase='intent'`, mcpReplacementKey(reconnectTestServer), op.ID).Scan(&count); err != nil {
					return err
				}
				stored, err := readOperation(ctx, tx, op.ID)
				if err == nil && (count != 1 || stored.Status != "applying" || stored.Cancelable) {
					t.Errorf("intent and operation did not survive the failed result atomically: %d %+v", count, stored)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMCPReconnectReplayAfterLostResponseLeavesSettingsUntouched(t *testing.T) {
	f := setup(t)
	installReconnectTestServer(t, f)
	ctx, loseResponse := context.WithCancel(context.Background())
	defer loseResponse()
	_, err := f.s.Save(ctx, Request{BaseRevision: 2, Scope: "mcp", IdempotencyKey: "pending-definition", Servers: map[string]*config.MCPServerCfg{
		reconnectTestServer: {Transport: "stdio", Command: "pending-command"}, "desired-only": {Transport: "stdio", Command: "not-installed"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.s.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gate := inflight.New()
	entered, release := make(chan struct{}), make(chan struct{})
	var calls, active atomic.Int32
	active.Store(1)
	f.s.SetMCPReconnectHooks(MCPReconnectHooks{
		Context: context.Background(), Gate: gate, DrainBudget: time.Second,
		Inspect: func(string) (uint64, int, bool) { return 17, int(active.Load()), true },
		Reconnect: func(worker context.Context, name string, generation uint64, active int, beforeRetire func(mcpclient.RetirementEvidence) error) (func(), error) {
			calls.Add(1)
			if name != reconnectTestServer || generation != 17 || active != 1 || !gate.Maintenance().Busy() ||
				f.s.Effective().MCPServers[name].Command != "running-command" {
				t.Error("reconnect did not target the installed definition under shared maintenance")
			}
			v, err := f.s.View(worker)
			if err != nil || v.Operation == nil {
				t.Errorf("no active operation before effect: %+v %v", v.Operation, err)
			} else if op, err := f.s.Operation(worker, v.Operation.ID); err != nil || op.Status != "draining" {
				t.Errorf("effect lacked durable intent: %+v %v", op, err)
			}
			close(entered)
			select {
			case <-release:
				return func() {}, beforeRetire(mcpclient.RetirementEvidence{NoLocalProcess: true})
			case <-worker.Done():
				return nil, worker.Err()
			}
		},
	})
	if _, err := f.s.PreviewMCPReconnect(MCPReconnectTarget{3, "desired-only"}); err == nil {
		t.Fatal("preview accepted a pending, never-installed definition")
	}
	target := MCPReconnectTarget{3, reconnectTestServer}
	plan, err := f.s.PreviewMCPReconnect(target)
	if err != nil || len(plan.Changes) != 0 || len(plan.Groups) != 1 || !plan.RequiresConfirmation {
		t.Fatalf("preview: %+v %v", plan, err)
	}
	req := MCPReconnectRequest{target, "response-lost", plan.Confirmation}
	accepted, err := f.s.ReconnectMCP(ctx, req)
	if err != nil || accepted.BaseRevision != 3 || accepted.TargetRevision != 3 || !accepted.Cancelable {
		t.Fatalf("submit: %+v %v", accepted, err)
	}
	loseResponse()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("reconnect did not reach runtime")
	}
	replay, err := f.s.ReconnectMCP(context.Background(), req)
	if err != nil || replay.ID != accepted.ID || replay.Status != "draining" {
		t.Fatalf("in-flight replay: %+v %v", replay, err)
	}
	_, err = f.s.Save(context.Background(), Request{BaseRevision: 3, Scope: "tools", IdempotencyKey: "concurrent-save"})
	assertType(t, err, "maintenance_busy")
	for _, remaining := range []int32{1, 0} {
		active.Store(remaining)
		view, err := f.s.View(context.Background())
		if err != nil || view.DrainRemaining == nil || *view.DrainRemaining != int(remaining) || !reflect.DeepEqual(view.Operation.Plan, plan) {
			t.Fatalf("reconnect drain with %d remaining: %+v, %v", remaining, view, err)
		}
	}
	close(release)
	f.s.worker.Wait()
	after, err := f.s.View(context.Background())
	if err != nil || before.Revision != after.Revision || before.Generation != after.Generation ||
		!reflect.DeepEqual(before.Desired, after.Desired) || !reflect.DeepEqual(before.Effective, after.Effective) || !reflect.DeepEqual(before.Units, after.Units) || f.runtime.calls.Load() != 1 {
		t.Fatal("reconnect edited Settings, changed checkpoints, or applied pending settings")
	}
	// The original receipt is authoritative even after the revision changes.
	if _, err := f.s.Save(context.Background(), Request{BaseRevision: 3, Scope: "tools", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"execute_shell"})}, IdempotencyKey: "new-revision"}); err != nil {
		t.Fatal(err)
	}
	replay, err = f.s.ReconnectMCP(context.Background(), req)
	if err != nil || replay.ID != accepted.ID || replay.Status != "applied" || calls.Load() != 1 || gate.Maintenance().Busy() {
		t.Fatalf("terminal replay: %+v %v calls=%d", replay, err, calls.Load())
	}
	req.Server = "different"
	_, err = f.s.ReconnectMCP(context.Background(), req)
	assertType(t, err, "idempotency_conflict")
}

func TestMCPReconnectConfirmationRevisionAndTimeout(t *testing.T) {
	f := setup(t)
	installReconnectTestServer(t, f)
	ctx := context.Background()
	active := 1
	var calls atomic.Int32
	gate := inflight.New()
	f.s.SetMCPReconnectHooks(MCPReconnectHooks{
		Context: ctx, Gate: gate, DrainBudget: 50 * time.Millisecond,
		Inspect: func(string) (uint64, int, bool) { return 17, active, true },
		Reconnect: func(ctx context.Context, _ string, _ uint64, _ int, _ func(mcpclient.RetirementEvidence) error) (func(), error) {
			calls.Add(1)
			<-ctx.Done()
			return nil, ErrDrainTimeout
		},
	})
	target := MCPReconnectTarget{2, reconnectTestServer}
	plan, err := f.s.PreviewMCPReconnect(target)
	if err != nil {
		t.Fatal(err)
	}
	req := MCPReconnectRequest{target, "timeout", ""}
	_, err = f.s.ReconnectMCP(ctx, req)
	assertType(t, err, "preview_expired")
	req.Confirmation = plan.Confirmation
	req.BaseRevision = 1
	_, err = f.s.ReconnectMCP(ctx, req)
	assertType(t, err, "revision_conflict")
	req.BaseRevision = 2
	active++
	_, err = f.s.ReconnectMCP(ctx, req)
	assertType(t, err, "preview_expired")
	active--
	held := gate.Maintenance().TryAcquire()
	_, err = f.s.ReconnectMCP(ctx, req)
	held.Release()
	assertType(t, err, "maintenance_busy")
	if calls.Load() != 0 {
		t.Fatal("rejected request reached the runtime")
	}
	op, err := f.s.ReconnectMCP(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	timed, err := f.s.ReconnectMCP(ctx, req)
	if err != nil || timed.ID != op.ID || timed.Status != "timed_out" || timed.MCPReconnect.ErrorType != "drain_timeout" || calls.Load() != 1 {
		t.Fatalf("timeout replay: %+v %v calls=%d", timed, err, calls.Load())
	}
}

func TestMCPReconnectCancelBeforeRetirement(t *testing.T) {
	for _, before := range []bool{true, false} {
		name := "applying"
		if before {
			name = "draining"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			installReconnectTestServer(t, f)
			ctx := t.Context()
			entered := make(chan error, 1)
			release := make(chan struct{})
			f.s.SetMCPReconnectHooks(MCPReconnectHooks{
				Context: ctx, Gate: inflight.New(), DrainBudget: 2 * time.Second,
				Inspect: func(string) (uint64, int, bool) { return 17, 0, true },
				Reconnect: func(ctx context.Context, _ string, _ uint64, _ int, retire func(mcpclient.RetirementEvidence) error) (func(), error) {
					var err error
					evidence := mcpclient.RetirementEvidence{NoLocalProcess: true}
					if !before {
						err = retire(evidence)
					}
					entered <- err
					select {
					case <-release:
						if before {
							err = retire(evidence)
						}
						return func() {}, err
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				},
			})
			target := MCPReconnectTarget{2, reconnectTestServer}
			plan, err := f.s.PreviewMCPReconnect(target)
			if err != nil {
				t.Fatal(err)
			}
			req := MCPReconnectRequest{target, "cancel-test", plan.Confirmation}
			op, err := f.s.ReconnectMCP(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-entered:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("reconnect did not reach expected phase")
			}
			stored, err := f.s.Operation(ctx, op.ID)
			if err != nil || stored.Status != name || stored.Cancelable != before {
				t.Fatalf("phase not durable: %+v, %v", stored, err)
			}
			_, err = f.s.Cancel(ctx, op.ID)
			if before {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				assertType(t, err, "operation_not_cancelable")
			}
			close(release)
			f.s.worker.Wait()
			want := "applied"
			if before {
				want = "canceled"
			}
			replay, err := f.s.ReconnectMCP(ctx, req)
			if err != nil || replay.ID != op.ID || replay.Status != want || replay.Cancelable {
				t.Fatalf("result not durable: %+v, %v", replay, err)
			}
		})
	}
}

func TestMCPReconnectStartupDoesNotReplayDurableIntent(t *testing.T) {
	for _, phase := range []string{"draining", "applying"} {
		t.Run(phase, func(t *testing.T) { testMCPReconnectStartup(t, phase) })
	}
}

func testMCPReconnectStartup(t *testing.T, phase string) {
	f := setup(t)
	installReconnectTestServer(t, f)
	ctx := context.Background()
	var calls atomic.Int32
	hooks := MCPReconnectHooks{
		Context: ctx, Gate: inflight.New(), DrainBudget: time.Second,
		Inspect: func(string) (uint64, int, bool) { return 17, 0, true },
		Reconnect: func(_ context.Context, _ string, _ uint64, _ int, retire func(mcpclient.RetirementEvidence) error) (func(), error) {
			calls.Add(1)
			return func() {}, retire(mcpclient.RetirementEvidence{NoLocalProcess: true})
		},
	}
	f.s.SetMCPReconnectHooks(hooks)
	target := MCPReconnectTarget{2, reconnectTestServer}
	plan, err := f.s.PreviewMCPReconnect(target)
	if err != nil {
		t.Fatal(err)
	}
	// Model the process ending after committing intent, before recording the effect.
	op, err := newOperation(plan, 2)
	if err != nil {
		t.Fatal(err)
	}
	op.MCPReconnect = &MCPReconnectOutcome{Server: reconnectTestServer}
	setMCPReconnectPhase(op, phase, "", "")
	req := MCPReconnectRequest{target, "crashed", plan.Confirmation}
	hash := digest(struct {
		Kind string
		MCPReconnectRequest
	}{MCPReconnectScope, req})
	if err := f.db.Write(ctx, func(conn *sql.Conn) error { return insertOperation(ctx, conn, op, req.IdempotencyKey, hash) }); err != nil {
		t.Fatal(err)
	}
	f.s.Close()
	next, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.SetMCPReconnectHooks(hooks)
	candidate, err := next.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Activate(ctx, candidate, f.runtime); err != nil {
		t.Fatal(err)
	}
	replay, err := next.ReconnectMCP(ctx, req)
	if err != nil || replay.ID != op.ID || replay.Status != "interrupted" || replay.MCPReconnect.ErrorType != "reconnect_interrupted" || calls.Load() != 0 {
		t.Fatalf("interrupted replay: %+v %v calls=%d", replay, err, calls.Load())
	}
	_, err = next.ReconnectMCP(ctx, MCPReconnectRequest{target, "different-key-old-boot", plan.Confirmation})
	assertType(t, err, "preview_expired")
}
