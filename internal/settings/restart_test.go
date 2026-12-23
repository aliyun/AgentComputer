package settings

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/inflight"
)

func authorizeRestartPort(t *testing.T, f *fixture, port int) RestartRequest {
	t.Helper()
	ctx := context.Background()
	view, err := f.s.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{BaseRevision: view.Revision, Scope: "system", Changes: map[string]json.RawMessage{"http.port": raw(port)}, Apply: true, IdempotencyKey: "authorize-port"}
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
	return RestartRequest{Revision: op.TargetRevision, BootID: view.BootID, IdempotencyKey: "one-restart"}
}

func fakeRestartHooks(gate *inflight.Gate) RestartHooks {
	return RestartHooks{
		Context: context.Background(), Maintenance: gate.Maintenance(), DrainBudget: time.Second,
		Preflight: func(context.Context, *config.Config, *config.Config) RestartCheck { return "" },
		Drain:     func(context.Context) (func(), error) { return func() {}, nil },
		Stop:      func() error { return nil },
	}
}

func TestRestartOnlyUsesAuthorizedTargetsAndNewBoot(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	req := authorizeRestartPort(t, f, 8081)
	saved, err := f.s.Save(ctx, Request{BaseRevision: req.Revision, Scope: "system", Changes: map[string]json.RawMessage{"audit_log_file": raw("/not-authorized.log")}, IdempotencyKey: "unconfirmed-log"})
	if err != nil {
		t.Fatal(err)
	}
	req.Revision = saved.TargetRevision
	gate := inflight.New()
	hooks := fakeRestartHooks(gate)
	var calls atomic.Int32
	observed := make(chan [2]*config.Config, 1)
	hooks.Preflight = func(_ context.Context, current, next *config.Config) RestartCheck {
		observed <- [2]*config.Config{current, next}
		return ""
	}
	hooks.Stop = func() error { calls.Add(1); return nil }
	_, err = f.s.Restart(ctx, req)
	assertType(t, err, "restart_unmanaged")
	f.s.SetRestartHooks(hooks)
	before, err := f.s.View(ctx)
	if err != nil || !before.RestartAvailable {
		t.Fatal(before, err)
	}
	var pending bool
	for _, u := range before.Units {
		if u.Unit == "listener" && u.Status == "pending_restart" {
			pending = true
		}
	}
	if !pending {
		t.Fatal("unrelated save hid authorized pending cold target")
	}
	competing := gate.Maintenance().TryAcquire()
	_, err = f.s.Restart(ctx, req)
	assertType(t, err, "maintenance_busy")
	competing.Release()
	old := req
	old.BootID = "wrong-boot"
	_, err = f.s.Restart(ctx, old)
	assertType(t, err, "boot_conflict")
	old = req
	old.Revision--
	_, err = f.s.Restart(ctx, old)
	assertType(t, err, "revision_conflict")
	if calls.Load() != 0 {
		t.Fatal("rejected restart requested process shutdown")
	}
	op, err := f.s.Restart(ctx, req)
	if err != nil || op.Status != "preparing" || !op.Restart.ListenerChanged || len(op.Units) != 1 || op.Units[0].SourceRevision != 2 {
		t.Fatalf("unexpected accepted operation: %+v %v", op, err)
	}
	f.s.worker.Wait()
	select {
	case check := <-observed:
		if check[0].HTTP.Port != 8080 || check[1].HTTP.Port != 8081 || check[1].AuditLogFile != f.cfg.AuditLogFile {
			t.Fatal("preflight considered an unapproved snapshot")
		}
	default:
		t.Fatal("stop ran without preflight")
	}
	stored, err := f.s.Restart(ctx, req)
	if err != nil || stored.ID != op.ID || stored.Status != "restarting" || stored.Restart.ResultBootID != "" || calls.Load() != 1 {
		t.Fatalf("old boot claimed a result or repeated shutdown: %+v %v", stored, err)
	}
	if !gate.Maintenance().Busy() {
		t.Fatal("maintenance lease was dropped before the process exited")
	}
	_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: req.Revision, IdempotencyKey: "apply-during-restart"})
	assertType(t, err, "maintenance_busy")

	f.s.Close()
	next, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	candidate, err := next.StartupConfig(ctx)
	if err != nil || candidate.HTTP.Port != 8081 {
		t.Fatal(candidate, err)
	}
	if err := next.Activate(ctx, candidate, &testRuntime{}); err != nil {
		t.Fatal(err)
	}
	view, err := next.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stored, err = next.Restart(ctx, req) // same request can be reconciled even without hooks on this boot
	if err != nil || stored.ID != op.ID || stored.Status != "applied" || stored.Restart.ResultBootID != view.BootID || view.BootID == req.BootID || stored.Units[0].Status != "applied" {
		t.Fatalf("missing verified new-boot result: %+v %v", stored, err)
	}
	old = req
	old.Revision++
	_, err = next.Restart(ctx, old)
	assertType(t, err, "idempotency_conflict")
}

func TestRestartRejectsSaveOnlyAndSupersededAuthorization(t *testing.T) {
	ctx := context.Background()
	for _, supersede := range []bool{false, true} {
		f := setup(t)
		view, err := f.s.View(ctx)
		if err != nil {
			t.Fatal(err)
		}
		req := RestartRequest{BootID: view.BootID, Revision: view.Revision, IdempotencyKey: "restart-unconfirmed"}
		if supersede {
			req = authorizeRestartPort(t, f, 8081)
		}
		op, err := f.s.Save(ctx, Request{BaseRevision: req.Revision, Scope: "system", Changes: map[string]json.RawMessage{"http.port": raw(8082)}, IdempotencyKey: "save-only-port"})
		if err != nil {
			t.Fatal(err)
		}
		req.Revision = op.TargetRevision
		hooks := fakeRestartHooks(inflight.New())
		hooks.Stop = func() error { t.Error("unconfirmed change requested shutdown"); return nil }
		f.s.SetRestartHooks(hooks)
		_, err = f.s.Restart(ctx, req)
		assertType(t, err, "no_pending_restart")
		if !supersede {
			continue
		}
		op, err = f.s.Save(ctx, Request{BaseRevision: req.Revision, Scope: "system", Changes: map[string]json.RawMessage{"http.port": raw(8081)}, IdempotencyKey: "save-only-back-to-approved-value"})
		if err != nil {
			t.Fatal(err)
		}
		req.Revision = op.TargetRevision
		view, err = f.s.View(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, unit := range view.Units {
			if unit.Unit == "listener" && unit.Status == "pending_restart" {
				t.Fatal("save-only edit revived stale restart authorization")
			}
		}
		_, err = f.s.Restart(ctx, req)
		assertType(t, err, "no_pending_restart")
		next, err := New(ctx, f.db, f.loc)
		if err != nil {
			t.Fatal(err)
		}
		defer next.Close()
		candidate, err := next.StartupConfig(ctx)
		if err != nil || candidate.HTTP.Port != f.s.Effective().HTTP.Port || next.Desired().HTTP.Port != 8081 {
			t.Fatal("ordinary startup revived stale approval or discarded desired settings", err)
		}
		plan, err := f.s.PreviewSaved(ctx, req.Revision, "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: req.Revision, Confirmation: plan.Confirmation, IdempotencyKey: "reapprove-restored-value"})
		if err != nil {
			t.Fatal(err)
		}
		f.s.worker.Wait()
		candidate, err = next.StartupConfig(ctx)
		if err != nil || candidate.HTTP.Port != 8081 {
			t.Fatal("fresh approval did not authorize startup", err)
		}
	}
}

func TestRestartFailuresDoNotRequestShutdownOrConsumeAuthorization(t *testing.T) {
	for _, tc := range []struct{ name, code, status string }{
		{"preflight", "restart_listener_unavailable", "failed"},
		{"timeout", "drain_timeout", "pending_restart"},
		{"drain failure", "restart_drain_failed", "failed"},
		{"stop failure", "restart_stop_failed", "failed"},
		{"storage unavailable", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := setup(t)
			req := authorizeRestartPort(t, f, 8081)
			gate := inflight.New()
			hooks := fakeRestartHooks(gate)
			var drain, release, stop atomic.Int32
			hooks.DrainBudget = 20 * time.Millisecond
			hooks.Preflight = func(context.Context, *config.Config, *config.Config) RestartCheck {
				if tc.name == "preflight" {
					return RestartListenerCheck
				}
				return ""
			}
			hooks.Drain = func(ctx context.Context) (func(), error) {
				drain.Add(1)
				switch tc.name {
				case "timeout":
					<-ctx.Done()
					return nil, ctx.Err()
				case "drain failure":
					return nil, errors.New("private raw failure")
				case "storage unavailable":
					f.db.FailClosed()
				}
				return func() { release.Add(1) }, nil
			}
			hooks.Stop = func() error { stop.Add(1); return errors.New("private raw failure") }
			f.s.SetRestartHooks(hooks)
			op, err := f.s.Restart(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			f.s.worker.Wait()
			var wantStop, wantRelease int32
			if tc.name == "stop failure" {
				wantStop = 1
			}
			if tc.name == "stop failure" || tc.name == "storage unavailable" {
				wantRelease = 1
			}
			if stop.Load() != wantStop || release.Load() != wantRelease || gate.Maintenance().Busy() || tc.name == "preflight" && drain.Load() != 0 {
				t.Fatalf("unexpected effects: stop %d, release %d, drain %d", stop.Load(), release.Load(), drain.Load())
			}
			if tc.name == "storage unavailable" {
				return
			}
			stored, err := f.s.Operation(ctx, op.ID)
			if err != nil || stored.Status != tc.status || stored.Restart.ErrorType != tc.code || strings.Contains(stored.Restart.Message, "private") {
				t.Fatalf("unexpected restart outcome: %+v %v", stored, err)
			}
			next, err := New(ctx, f.db, f.loc)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			candidate, err := next.StartupConfig(ctx)
			if err != nil || candidate.HTTP.Port != 8081 || f.s.Effective().HTTP.Port != 8080 {
				t.Fatal("failure changed the running config or consumed original cold authorization", err)
			}
		})
	}
}

func TestRestartRecoveryBootRecordsFailure(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	req := authorizeRestartPort(t, f, 8081)
	f.s.SetRestartHooks(fakeRestartHooks(inflight.New()))
	op, err := f.s.Restart(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	if err := f.s.RecordRestartBootFailure(ctx); err != nil {
		t.Fatal(err)
	}
	stored, err := f.s.Operation(ctx, op.ID)
	if err != nil || stored.Status != "restarting" {
		t.Fatal("current boot recorded an outcome", stored, err)
	}
	next, err := New(ctx, f.db, f.loc)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := next.RecordRestartBootFailure(ctx); err != nil {
		t.Fatal(err)
	}
	baseline, err := next.BaselineConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next.ActivateRecovery(baseline, nil)
	view, err := next.View(ctx)
	if err != nil || !view.Recovery || baseline.HTTP.Port != 8080 {
		t.Fatal(view, err)
	}
	stored, err = next.Operation(ctx, op.ID)
	if err != nil || stored.Status != "failed" || stored.Restart.ErrorType != "restart_activation_failed" || stored.Restart.ResultBootID != view.BootID {
		t.Fatalf("replacement recovery was reported as success: %+v %v", stored, err)
	}
}
