package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execution"
)

type candidateValidatorRuntime struct {
	*testRuntime
	validations atomic.Int32
	validate    func(context.Context, *config.Config) error
}

func (r *candidateValidatorRuntime) ValidateCandidate(ctx context.Context, c *config.Config) error {
	r.validations.Add(1)
	if r.validate != nil {
		return r.validate(ctx, c)
	}
	return nil
}

func TestPreviewAndSaveRejectProtectedMountBeforeAnythingIsPersisted(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	rejected := &execution.MountRejected{Path: "/etc", Rule: "protected_path", Conflicts: "/etc/agentcomputer/secrets.key"}
	runtime := &candidateValidatorRuntime{testRuntime: f.runtime, validate: func(context.Context, *config.Config) error {
		return fmt.Errorf("%w: restricted_execution filesystem defaults: %w", errors.New("invalid execution policy"), rejected)
	}}
	if err := f.s.Activate(ctx, f.cfg, runtime); err != nil {
		t.Fatal(err)
	}
	view, err := f.s.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{BaseRevision: view.Revision, Scope: "restricted", Changes: map[string]json.RawMessage{"restricted_execution.readonly_paths": raw([]string{"/usr", "/etc"})}, Apply: true, IdempotencyKey: "reject-protected-mount"}
	for name, call := range map[string]func() error{
		"preview": func() error { _, err := f.s.Preview(ctx, req); return err },
		"save":    func() error { _, err := f.s.Save(ctx, req); return err },
	} {
		err := call()
		var e *Error
		if !errors.As(err, &e) || e.Status != 422 || e.Type != "invalid_filesystem" || e.Field != "restricted_execution.readonly_paths" || e.Reason != "invalid_defaults" {
			t.Fatalf("%s: want a field-level invalid_filesystem rejection, got %v", name, err)
		}
		if e.Details["path"] != "/etc" || e.Details["rule"] != "protected_path" || e.Details["conflicts"] != "/etc/agentcomputer/secrets.key" || !strings.Contains(e.Message, "secrets.key") {
			t.Errorf("%s: rejection lost its detail: %+v", name, e)
		}
	}
	after, err := f.s.View(ctx)
	if err != nil || after.Revision != view.Revision {
		t.Fatalf("a rejected target was persisted: revision %d -> %d (%v)", view.Revision, after.Revision, err)
	}
	if runtime.validations.Load() != 2 {
		t.Errorf("validator ran %d times, want 2", runtime.validations.Load())
	}
}

func TestCandidateValidationPassesTypedErrorsThroughAndSkipsUnrelatedPlans(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	typed := &Error{Status: 422, Type: "invalid_policy", Message: "execution_specs.max_active_executions is out of range"}
	runtime := &candidateValidatorRuntime{testRuntime: f.runtime, validate: func(context.Context, *config.Config) error { return typed }}
	if err := f.s.Activate(ctx, f.cfg, runtime); err != nil {
		t.Fatal(err)
	}
	view, err := f.s.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Preview(ctx, Request{BaseRevision: view.Revision, Scope: "execution_specs", Changes: map[string]json.RawMessage{"execution_specs.max_active_executions": raw(4)}}); !errors.Is(err, typed) {
		t.Fatalf("typed validator error must pass through, got %v", err)
	}
	if _, err := f.s.Preview(ctx, Request{BaseRevision: view.Revision, Scope: "tools", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"sample"})}}); err != nil {
		t.Fatal(err)
	}
	if runtime.validations.Load() != 1 {
		t.Errorf("validator ran for an unrelated plan: %d", runtime.validations.Load())
	}
}
