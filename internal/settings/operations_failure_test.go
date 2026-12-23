package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"testing"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execution"
)

// applyFailingTools saves a tools change with apply, lets the worker fail on
// cause, and returns the stored operation.
func applyFailingTools(t *testing.T, f *fixture, cause error) *Operation {
	t.Helper()
	f.runtime.apply = func(context.Context, Group, *config.Config, Progress) error { return cause }
	ctx := context.Background()
	view, err := f.s.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{BaseRevision: view.Revision, Scope: "tools", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"sample"})}, Apply: true, IdempotencyKey: "failing-tools"}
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
	stored, err := f.s.Operation(ctx, op.ID)
	if err != nil || stored.Status != "failed" {
		t.Fatalf("expected a failed operation, got %v %v", stored, err)
	}
	return stored
}

func TestFailedApplyLogsTheCause(t *testing.T) {
	f := setup(t)
	cause := errors.New(`invalid execution policy: restricted_execution filesystem defaults: mount "/etc" rejected: contains protected path "/etc/agentcomputer/secrets.key"`)

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	stored := applyFailingTools(t, f, cause)
	out := logs.String()
	for _, want := range []string{"event=apply_failed", "operation=" + stored.ID, "group=tools", cause.Error()} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}

func TestFailedApplyKeepsStructuredRejectionOnTheUnit(t *testing.T) {
	f := setup(t)
	cause := fmt.Errorf("%w: restricted_execution filesystem defaults: %w", errors.New("invalid execution policy"),
		&execution.MountRejected{Path: "/etc", Rule: "protected_path", Conflicts: "/etc/agentcomputer/secrets.key"})
	stored := applyFailingTools(t, f, cause)
	if len(stored.Units) != 1 {
		t.Fatalf("expected one unit, got %+v", stored.Units)
	}
	unit := stored.Units[0]
	if unit.Reason != "invalid_defaults" {
		t.Errorf("reason = %q, want invalid_defaults", unit.Reason)
	}
	want := map[string]string{"rule": "protected_path", "path": "/etc", "conflicts": "/etc/agentcomputer/secrets.key"}
	for key, value := range want {
		if unit.Details[key] != value {
			t.Errorf("details[%s] = %q, want %q", key, unit.Details[key], value)
		}
	}
	if !strings.Contains(unit.Error, `/etc`) || !strings.Contains(unit.Error, `secrets.key`) || strings.Contains(unit.Error, "could not apply the target") {
		t.Errorf("unit error should name the rejected mount, got %q", unit.Error)
	}
}
