package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"agentcomputer/internal/config"
)

func assertCandidateValidation(t *testing.T, err error, field string, private ...string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Status != 422 || e.Type != "invalid_settings" || e.Field != field {
		t.Fatalf("want field-localized 422 for %s, got %+v (%v)", field, e, err)
	}
	body, marshalErr := json.Marshal(e)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	for _, value := range private {
		if value != "" && (strings.Contains(string(body), value) || strings.Contains(err.Error(), value)) {
			t.Fatal("validation error disclosed a submitted value, environment key or private path")
		}
	}
}

func TestInvalidCandidatesCannotSaveOrApplyWithoutComputer(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	const private = "PRIVATE_CANDIDATE_FIXTURE"
	if f.runtime.state.ComputerExists || f.s.Effective().Mode != config.ExecModeLocal {
		t.Fatal("fixture must have genuinely absent Computer in local mode")
	}
	beforeDesired, beforeEffective := f.s.Desired(), f.s.Effective()
	cases := []struct {
		scope, field string
		value        any
		server       *config.MCPServerCfg
	}{
		{"computer", "docker_execution.template_id", "", nil},
		{"computer", "docker_execution.template_id", "unknown-template-" + private, nil},
		{"computer", "docker_execution.memory", "1g" + private, nil},
		{"computer", "docker_execution.memory", "8589934592g", nil},
		{"computer", "docker_execution.cpus", "NaN", nil},
		{"computer", "docker_execution.cpus", "-1", nil},
		{"computer", "docker_execution.cpus", "1e100", nil},
		{"computer", "docker_execution.host_ports", map[string]int{"playwright_mcp": 8931, "cdp": 8931, "novnc": 6080}, nil},
		{"computer", "docker_execution.env", map[string]string{private + "=KEY": private}, nil},
		{"computer", "docker_execution.env", map[string]string{private: private + "\x00"}, nil},
		{"computer", "docker_execution.volumes", []config.VolumeMountConfig{{HostPath: "/workspace", ContainerPath: private}}, nil},
		{"computer", "docker_execution.volumes", []config.VolumeMountConfig{{HostPath: "/workspace:ro", ContainerPath: "/workspace"}}, nil},
		{"computer", "docker_execution.volumes", []config.VolumeMountConfig{{HostPath: "/workspace", ContainerPath: "/"}}, nil},
		{"computer", "docker_execution.volumes", []config.VolumeMountConfig{{HostPath: "/workspace", ContainerPath: "/work"}, {HostPath: "/workspace", ContainerPath: "/other/../work/"}}, nil},
		{"computer", "docker_execution.idle_timeout", "", nil},
		{"computer", "docker_execution.idle_timeout", "59s", nil},
		{"computer", "docker_execution.idle_timeout", private, nil},
		{"system", "auth.admin_origin", "https://user:" + private + "@example.com", nil},
		{"filesystem", "filesystem.max_upload_size", -1, nil},
		{"filesystem", "filesystem.allowed_directories", []string{filepath.Dir(f.loc.DatabasePath)}, nil},
		{"computer", "docker_execution.volumes", []config.VolumeMountConfig{{HostPath: filepath.Dir(f.loc.DatabasePath), ContainerPath: "/workspace"}}, nil},
		{"system", "log_file", f.loc.KeyPath, nil},
		{"system", "audit_log_file", f.loc.DatabasePath, nil},
		{"mcp", "mcpServers.fixture.call_timeout", nil, &config.MCPServerCfg{Transport: "stdio", Command: "fixture", CallTimeout: "0s"}},
		{"mcp", "mcpServers.fixture.init_timeout", nil, &config.MCPServerCfg{Transport: "stdio", Command: "fixture", InitTimeout: "-1s"}},
		{"mcp", "mcpServers.fixture.health_interval", nil, &config.MCPServerCfg{Transport: "stdio", Command: "fixture", HealthInterval: private}},
		{"mcp", "mcpServers.fixture.call_timeout", nil, &config.MCPServerCfg{Transport: "streamable-http", URL: "https://example.com/mcp", CallTimeout: "2562047h47m16.854775808s"}},
		{"mcp", "mcpServers.fixture.bearer_token_file", nil, &config.MCPServerCfg{Transport: "streamable-http", URL: "https://example.com/mcp", BearerTokenFile: f.loc.KeyPath}},
		{"mcp", "mcpServers.fixture.url", nil, &config.MCPServerCfg{Transport: "streamable-http", URL: "http://127.0.0.1:18931/mcp", BearerTokenFile: filepath.Join(f.cfg.DockerExecution.StateDir, "api-token")}},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%d/%s", i, tc.field), func(t *testing.T) {
			for _, apply := range []bool{false, true} {
				req := Request{BaseRevision: 1, Scope: tc.scope, Apply: apply, IdempotencyKey: fmt.Sprintf("invalid-%d-%t", i, apply)}
				if tc.server != nil {
					req.Servers = map[string]*config.MCPServerCfg{"fixture": tc.server}
				} else {
					req.Changes = map[string]json.RawMessage{tc.field: raw(tc.value)}
				}
				_, err := f.s.Preview(ctx, req)
				assertCandidateValidation(t, err, tc.field, private, f.loc.DatabasePath, f.loc.KeyPath)
				_, err = f.s.Save(ctx, req)
				assertCandidateValidation(t, err, tc.field, private, f.loc.DatabasePath, f.loc.KeyPath)
			}
		})
	}
	f.s.worker.Wait()
	if f.runtime.calls.Load() != 0 || f.s.revision != 1 || !reflect.DeepEqual(f.s.Desired(), beforeDesired) || !reflect.DeepEqual(f.s.Effective(), beforeEffective) {
		t.Fatal("an invalid candidate mutated desired/effective settings or invoked runtime apply")
	}
	if err := f.db.Read(ctx, func(tx *sql.Tx) error {
		var revisions, operations int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM settings_revisions`).Scan(&revisions); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM settings_operations`).Scan(&operations); err != nil {
			return err
		}
		if revisions != 1 || operations != 0 {
			t.Fatalf("invalid requests persisted revisions/operations: %d/%d", revisions, operations)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestComputerRejectsLegacyRuntimeFields(t *testing.T) {
	f := setup(t)
	const private = "private-custom-runtime"
	before := f.s.Desired()
	for path, value := range map[string]any{
		"docker_execution.image":             "example.invalid/computer:" + private,
		"docker_execution.auto_pull":         false,
		"docker_execution.network":           private,
		"docker_execution.working_dir":       "/" + private,
		"docker_execution.language_runtimes": map[string]any{"python": map[string]any{"command": private, "file_ext": ".py"}},
		"docker_execution.template_version":  private,
	} {
		t.Run(path, func(t *testing.T) {
			req := Request{BaseRevision: 1, Scope: "computer", IdempotencyKey: path, Changes: map[string]json.RawMessage{path: raw(value)}}
			_, previewErr := f.s.Preview(t.Context(), req)
			_, saveErr := f.s.Save(t.Context(), req)
			for _, err := range []error{previewErr, saveErr} {
				assertType(t, err, "invalid_field")
				if strings.Contains(err.Error(), private) {
					t.Fatal("rejection leaked the submitted runtime value")
				}
			}
		})
	}
	if f.s.revision != 1 || f.runtime.calls.Load() != 0 || !reflect.DeepEqual(f.s.Desired(), before) {
		t.Fatal("refused runtime edits altered Settings")
	}
}

func TestCandidateTypeErrorsUseSubmittedFieldBoundary(t *testing.T) {
	f := setup(t)
	const private = "PRIVATE_NESTED_KEY_FIXTURE"
	cases := []struct {
		scope, field string
		value        json.RawMessage
	}{
		{"system", "auth.admin_origin", raw(42)},
		{"system", "http.port", raw("8080")},
		{"system", "http.port", json.RawMessage(`9223372036854775808`)},
		{"system", "http.port", raw(1.5)},
		{"computer", "docker_execution.memory", raw(123)},
		{"computer", "docker_execution.idle_timeout", raw(true)},
		{"computer", "docker_execution.env", raw([]string{private})},
		{"computer", "docker_execution.env", raw(map[string]any{private: 123})},
		{"computer", "docker_execution.env", raw(map[string]any{private: nil})},
		{"computer", "docker_execution.volumes", raw(map[string]string{private: private})},
		{"computer", "docker_execution.volumes", raw([]any{map[string]any{"host_path": "/workspace", "container_path": 123, private: private}})},
		{"computer", "docker_execution.volumes", raw([]any{map[string]any{"host_path": "/workspace", "container_path": "/workspace", "readonly": "false"}})},
		{"computer", "docker_execution.volumes", raw([]any{map[string]any{"host_path": "/workspace", "container_path": "/workspace", "readonly": nil}})},
		{"computer", "docker_execution.volumes", raw([]any{map[string]any{"host_path": "/workspace", "container_path": "/workspace", private: private}})},
		{"computer", "docker_execution.host_ports", raw(map[string]any{"playwright_mcp": "8931", "cdp": 9222, "novnc": 6080})},
		{"computer", "docker_execution.host_ports", raw(map[string]any{"playwright_mcp": 8931, "cdp": 9222, "novnc": 6080, private: private})},
		{"filesystem", "filesystem.max_upload_size", raw("100")},
		{"filesystem", "filesystem.allowed_directories", raw([]any{123, private})},
		{"tools", "disabled_tools", raw([]any{123, private})},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%d/%s", i, tc.field), func(t *testing.T) {
			req := Request{BaseRevision: 1, Scope: tc.scope, Changes: map[string]json.RawMessage{tc.field: tc.value}, IdempotencyKey: fmt.Sprintf("invalid-type-%d", i)}
			_, err := f.s.Preview(t.Context(), req)
			assertCandidateValidation(t, err, tc.field, private)
			_, err = f.s.Save(t.Context(), req)
			assertCandidateValidation(t, err, tc.field, private)
		})
	}
	// Never infer a field from a parser message, even if it looks field-specific.
	e := candidateValidationError(fmt.Errorf("auth.admin_origin: %s", private))
	if e.Field != "" || strings.Contains(e.Message, private) {
		t.Fatal("untyped error text was parsed or exposed")
	}
}

func TestCandidateProtectedAliasIsLocalizedWithoutDisclosingPath(t *testing.T) {
	f := setup(t)
	alias := filepath.Join(t.TempDir(), "private-path-alias")
	if err := os.Symlink(filepath.Dir(f.loc.DatabasePath), alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		scope, field string
		value        any
	}{
		{"filesystem", "filesystem.allowed_directories", []string{filepath.Join(alias, "not-created")}},
		{"computer", "docker_execution.volumes", []config.VolumeMountConfig{{HostPath: filepath.Join(alias, "not-created"), ContainerPath: "/workspace"}}},
		{"system", "log_file", filepath.Join(alias, "not-created")},
	} {
		_, err := f.s.Preview(t.Context(), Request{BaseRevision: 1, Scope: tc.scope, Changes: map[string]json.RawMessage{tc.field: raw(tc.value)}})
		assertCandidateValidation(t, err, tc.field, alias, f.loc.DatabasePath)
	}
}

func TestCandidateKeepsDefaultAndZeroDurationSemantics(t *testing.T) {
	f := setup(t)
	for _, idle := range []string{"0", "0s", "1m", "60s"} {
		c, _, err := f.s.candidate(Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{
			"docker_execution.idle_timeout": raw(idle),
			"docker_execution.memory":       raw(""),
			"docker_execution.cpus":         raw("0"),
		}})
		if err != nil || c.DockerExecution.IdleTimeout != idle || c.DockerExecution.Memory != "" || c.DockerExecution.CPUs != "0" || c.DockerExecution.WorkingDir != f.cfg.DockerExecution.WorkingDir {
			t.Fatalf("valid Computer values rejected or changed: %v", err)
		}
	}
	for _, health := range []string{"", "0", "0s", "30s"} {
		definition := &config.MCPServerCfg{Transport: "stdio", Command: "fixture", HealthInterval: health}
		c, _, err := f.s.candidate(Request{BaseRevision: 1, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"fixture": definition}})
		if err != nil || !reflect.DeepEqual(c.MCPServers["fixture"], *definition) {
			t.Fatalf("MCP empty/default or zero health semantics changed: %v", err)
		}
	}
	c, _, err := f.s.candidate(Request{BaseRevision: 1, Scope: "filesystem", Changes: map[string]json.RawMessage{"filesystem.max_upload_size": raw(0)}})
	if err != nil || c.Filesystem.MaxUploadSize != 0 {
		t.Fatalf("zero upload limit must remain unlimited: %v", err)
	}
}

// Legacy testRuntime remains separate to exercise runtimes without a mode validator.
type modeValidatorRuntime struct {
	*testRuntime
	validations atomic.Int32
	unavailable atomic.Bool
	validate    func(context.Context, *config.Config) error
}

var _ ModeValidator = (*modeValidatorRuntime)(nil)

func unavailableModeError() *Error {
	return &Error{Status: 422, Type: "mode_unavailable", Field: "mode", Reason: "docker_unavailable",
		Message: "The selected execution mode is unavailable on this host."}
}

func (r *modeValidatorRuntime) ValidateMode(ctx context.Context, c *config.Config) error {
	r.validations.Add(1)
	if r.validate != nil {
		return r.validate(ctx, c)
	}
	if r.unavailable.Load() {
		return unavailableModeError()
	}
	return nil
}

type modeValidatorStagedRuntime struct {
	*modeValidatorRuntime
	stagedCalls atomic.Int32
}

func (r *modeValidatorStagedRuntime) ApplyStaged(ctx context.Context, g Group, c *config.Config, p Progress) (func(bool), error) {
	r.stagedCalls.Add(1)
	return nil, r.Apply(ctx, g, c, p)
}

func setupModeValidator(t *testing.T, mode string) (*fixture, *modeValidatorRuntime) {
	t.Helper()
	f := setupPendingWith(t, func(c *config.Config) { c.Mode = mode })
	r := &modeValidatorRuntime{testRuntime: f.runtime}
	if err := f.s.Activate(t.Context(), f.cfg, r); err != nil {
		t.Fatal(err)
	}
	return f, r
}

func assertModeUnavailable(t *testing.T, err error) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Status != 422 || e.Type != "mode_unavailable" || e.Field != "mode" || e.Reason != "docker_unavailable" {
		t.Fatalf("want typed mode availability error with a safe reason, got %+v (%v)", e, err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw(e), &wire); err != nil || wire["reason"] != e.Reason || wire["field"] != "mode" {
		t.Fatalf("mode error lost its public reason or field: %+v (%v)", wire, err)
	}
}

func TestModeSupportRecoveryUsesValidatorWithoutActivatingExecution(t *testing.T) {
	f, runtime := setupModeValidator(t, config.ExecModeLocal)
	f.s.ActivateRecovery(f.cfg, runtime)
	runtime.unavailable.Store(true)
	req := Request{BaseRevision: 1, Scope: "mode", IdempotencyKey: "recovery-mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}}
	_, err := f.s.Preview(t.Context(), req)
	assertModeUnavailable(t, err)
	_, err = f.s.Save(t.Context(), req)
	assertModeUnavailable(t, err)
	if f.s.revision != 1 || runtime.calls.Load() != 0 || f.s.Effective().Mode != config.ExecModeLocal {
		t.Fatal("recovery validation changed configuration or started execution")
	}
	runtime.unavailable.Store(false)
	saveConfirmed(t, f, req)
	view, err := f.s.View(t.Context())
	if err != nil || !view.Recovery || f.s.Desired().Mode != config.ExecModeDocker || f.s.Effective().Mode != config.ExecModeLocal || runtime.calls.Load() != 0 {
		t.Fatal("supported recovery save activated execution", err)
	}
	f.s.ActivateRecovery(f.cfg, nil)
	req.BaseRevision, req.Changes = 2, map[string]json.RawMessage{"mode": raw(config.ExecModeLocalRestricted)}
	_, err = f.s.Preview(t.Context(), req)
	var problem *Error
	if !errors.As(err, &problem) || problem.Type != "mode_unavailable" || problem.Reason != "mode_support_unverified" {
		t.Fatal("unverified recovery selection was allowed", err)
	}
}

func TestModeSupportRejectsNewSelectionsBeforePersistence(t *testing.T) {
	root := t.TempDir()
	factory, err := config.FactoryConfig(config.InstallationContext{
		ProgramDir: filepath.Join(root, "bin"), WorkspaceDir: filepath.Join(root, "workspace"),
		LogDir: filepath.Join(root, "logs"), StateDir: filepath.Join(root, "state"), ConfigDir: filepath.Join(root, "config"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defaultInitial := config.ExecModeLocal
	if factory.Mode == defaultInitial {
		defaultInitial = config.ExecModeDocker
	}
	defaults, err := DefaultValues(factory, "mode")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, initial string
		changes       map[string]json.RawMessage
	}{
		{"docker", config.ExecModeLocal, map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}},
		{"restricted", config.ExecModeLocal, map[string]json.RawMessage{"mode": raw(config.ExecModeLocalRestricted)}},
		{"factory-default", defaultInitial, defaults},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, runtime := setupModeValidator(t, tc.initial)
			runtime.unavailable.Store(true)
			beforeDesired, beforeEffective := f.s.Desired(), f.s.Effective()
			for _, apply := range []bool{false, true} {
				req := Request{BaseRevision: 1, Scope: "mode", Changes: tc.changes, Apply: apply, IdempotencyKey: fmt.Sprintf("unsupported-%t", apply)}
				_, err := f.s.Preview(t.Context(), req)
				assertModeUnavailable(t, err)
				_, err = f.s.Save(t.Context(), req)
				assertModeUnavailable(t, err)
			}
			if f.s.revision != 1 || runtime.calls.Load() != 0 || !reflect.DeepEqual(f.s.Desired(), beforeDesired) || !reflect.DeepEqual(f.s.Effective(), beforeEffective) {
				t.Fatal("unsupported selections mutated existing configuration or invoked runtime effects")
			}
			if err := f.db.Read(t.Context(), func(tx *sql.Tx) error {
				var revisions, operations int
				if err := tx.QueryRowContext(t.Context(), "SELECT count(*) FROM settings_revisions").Scan(&revisions); err != nil {
					return err
				}
				if err := tx.QueryRowContext(t.Context(), "SELECT count(*) FROM settings_operations").Scan(&operations); err != nil {
					return err
				}
				if revisions != 1 || operations != 0 {
					t.Fatalf("unsupported selection persisted revisions/operations: %d/%d", revisions, operations)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestModeSupportRechecksSaveAfterPreview(t *testing.T) {
	for _, apply := range []bool{false, true} {
		t.Run(fmt.Sprintf("apply=%t", apply), func(t *testing.T) {
			f, runtime := setupModeValidator(t, config.ExecModeLocal)
			req := Request{BaseRevision: 1, Scope: "mode", Apply: apply, IdempotencyKey: "fresh-save-probe", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}}
			plan, err := f.s.Preview(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			req.Confirmation = plan.Confirmation
			runtime.unavailable.Store(true)
			_, err = f.s.Save(t.Context(), req)
			assertModeUnavailable(t, err)
			if runtime.validations.Load() != 2 || f.s.revision != 1 || runtime.calls.Load() != 0 || f.s.Desired().Mode != config.ExecModeLocal || f.s.Effective().Mode != config.ExecModeLocal {
				t.Fatal("save reused preview capabilities or changed configuration on rejection")
			}
		})
	}
}

func TestModeSupportSavedTargetsAndScopes(t *testing.T) {
	f, runtime := setupModeValidator(t, config.ExecModeLocal)
	ctx := t.Context()
	seed := Request{BaseRevision: 1, Scope: "mode", IdempotencyKey: "supported-saved-mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}}
	seedPlan, err := f.s.Preview(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	seed.Confirmation = seedPlan.Confirmation
	saved := saveConfirmed(t, f, seed)
	saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "computer", IdempotencyKey: "saved-computer", Changes: map[string]json.RawMessage{"docker_execution.memory": raw("4g")}})
	saveConfirmed(t, f, Request{BaseRevision: 3, Scope: "restricted", IdempotencyKey: "saved-restricted", Changes: map[string]json.RawMessage{"restricted_execution.network": raw("unshare")}})
	previews := map[string]Plan{}
	for _, scope := range []string{"", "mode"} {
		plan, err := f.s.PreviewSaved(ctx, 4, scope)
		if err != nil {
			t.Fatal(err)
		}
		previews[scope] = plan
	}
	runtime.unavailable.Store(true)
	for _, scope := range []string{"", "mode"} {
		_, err := f.s.PreviewSaved(ctx, 4, scope)
		assertModeUnavailable(t, err)
		_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: 4, ApplyScope: scope, IdempotencyKey: "unsupported-saved-" + scope, Confirmation: previews[scope].Confirmation})
		assertModeUnavailable(t, err)
	}
	// Selecting the existing Desired mode for persistence is not a new choice;
	// explicitly planning to apply that same saved target is still a switch.
	same := Request{BaseRevision: 4, Scope: "mode", Changes: seed.Changes, IdempotencyKey: "same-desired"}
	if _, err := f.s.Preview(ctx, same); err != nil {
		t.Fatal("same Desired mode was revalidated for a save-only preview", err)
	}
	_, err = f.s.Save(ctx, same)
	assertType(t, err, "no_changes")
	same.Apply = true
	_, err = f.s.Preview(ctx, same)
	assertModeUnavailable(t, err)
	_, err = f.s.Save(ctx, same)
	assertModeUnavailable(t, err)
	probes := runtime.validations.Load()
	if retry, err := f.s.Save(ctx, seed); err != nil || retry.ID != saved.ID || runtime.validations.Load() != probes {
		t.Fatal("save-only receipt lost priority over revision and capability validation", retry, err)
	}
	// Neither a new unrelated edit nor a scoped saved application publishes mode.
	op := saveConfirmed(t, f, Request{BaseRevision: 4, Scope: "tools", Apply: true, IdempotencyKey: "unrelated-edit", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"run_code"})}})
	f.s.worker.Wait()
	if stored, err := f.s.Operation(ctx, op.ID); err != nil || stored.Status != "applied" {
		t.Fatal(stored, err)
	}
	_, err = f.s.PreviewSaved(ctx, 5, "computer")
	assertType(t, err, "no_changes") // Creation policy stays pending until Docker is applied.
	plan, err := f.s.PreviewSaved(ctx, 5, "restricted")
	if err != nil {
		t.Fatal("unrelated saved scope was blocked by unsupported Desired", err)
	}
	op, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: 5, ApplyScope: "restricted", IdempotencyKey: "unrelated-saved-restricted", Confirmation: plan.Confirmation})
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	if stored, err := f.s.Operation(ctx, op.ID); err != nil || stored.Status != "applied" {
		t.Fatal(stored, err)
	}
	if runtime.validations.Load() != probes || f.s.Desired().Mode != config.ExecModeDocker || f.s.Effective().Mode != config.ExecModeLocal || f.s.Effective().DockerExecution.Memory != f.cfg.DockerExecution.Memory || f.s.Effective().RestrictedExecution.Network != "unshare" {
		t.Fatal("unrelated edits or scoped workers probed or published the unsupported saved mode")
	}
}

func TestModeSupportPreservesUnsupportedExistingModes(t *testing.T) {
	for _, mode := range []string{config.ExecModeLocal, config.ExecModeLocalRestricted, config.ExecModeDocker} {
		t.Run(mode, func(t *testing.T) {
			f, runtime := setupModeValidator(t, mode)
			runtime.unavailable.Store(true)
			ctx := t.Context()
			before := f.s.Desired()
			if err := f.s.Activate(ctx, f.cfg, runtime); err != nil {
				t.Fatal("existing activation was blocked by capabilities", err)
			}
			if _, err := f.s.View(ctx); err != nil {
				t.Fatal(err)
			}
			for _, apply := range []bool{false, true} {
				req := Request{BaseRevision: 1, Scope: "mode", Apply: apply, IdempotencyKey: fmt.Sprintf("existing-%t", apply), Changes: map[string]json.RawMessage{"mode": raw(mode)}}
				if _, err := f.s.Preview(ctx, req); err != nil {
					t.Fatal("same-mode preview was blocked", err)
				}
				_, err := f.s.Save(ctx, req)
				assertType(t, err, "no_changes")
			}
			if !reflect.DeepEqual(f.s.Desired(), before) || !reflect.DeepEqual(f.s.Effective(), before) {
				t.Fatal("unsupported existing configuration was automatically mutated")
			}
			saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "tools", IdempotencyKey: "existing-unrelated-save", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"run_code"})}})
			plan, err := f.s.PreviewSaved(ctx, 2, "")
			if err != nil {
				t.Fatal("global unrelated plan was blocked", err)
			}
			if _, err := f.s.ApplySaved(ctx, ApplyRequest{Revision: 2, IdempotencyKey: "existing-unrelated-apply", Confirmation: plan.Confirmation}); err != nil {
				t.Fatal(err)
			}
			f.s.worker.Wait()
			saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "tools", Apply: true, IdempotencyKey: "existing-unrelated-save-apply", Changes: map[string]json.RawMessage{"disabled_tools": raw([]string{"run_shell_cmd"})}})
			f.s.worker.Wait()
			startup, err := f.s.StartupConfig(ctx)
			if err != nil || startup.Mode != mode || f.s.Desired().Mode != mode || f.s.Effective().Mode != mode || runtime.validations.Load() != 0 || runtime.calls.Load() != 2 {
				t.Fatal("existing unsupported mode was revalidated or automatically changed", err)
			}
		})
	}
}

func TestModeSupportAllowsRollbackToUnsupportedEffectiveMode(t *testing.T) {
	for _, apply := range []bool{false, true} {
		t.Run(fmt.Sprintf("apply=%t", apply), func(t *testing.T) {
			f, runtime := setupModeValidator(t, config.ExecModeLocalRestricted)
			saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "mode", IdempotencyKey: "draft-mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}})
			runtime.unavailable.Store(true)
			probes := runtime.validations.Load()
			saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "mode", Apply: apply, IdempotencyKey: "rollback-existing-mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeLocalRestricted)}})
			f.s.worker.Wait()
			if f.s.revision != 3 || f.s.Desired().Mode != config.ExecModeLocalRestricted || f.s.Effective().Mode != config.ExecModeLocalRestricted || runtime.validations.Load() != probes || runtime.calls.Load() != 0 {
				t.Fatal("rollback to the actual mode was blocked or unnecessarily reapplied")
			}
		})
	}
}

func TestModeSupportWorkerRechecksBeforeRuntimeEffectsAndReplaysReceipt(t *testing.T) {
	for _, kind := range []string{"save", "saved-global", "saved-mode", "staged"} {
		t.Run(kind, func(t *testing.T) {
			f, runtime := setupModeValidator(t, config.ExecModeLocal)
			staged := &modeValidatorStagedRuntime{modeValidatorRuntime: runtime}
			if kind == "staged" {
				f.s.runtime = staged
			}
			ctx := t.Context()
			req := Request{BaseRevision: 1, Scope: "mode", Apply: true, IdempotencyKey: "worker-capability-race", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}}
			var applyReq ApplyRequest
			var plan Plan
			var err error
			if strings.HasPrefix(kind, "saved-") {
				req.Apply = false
				saveConfirmed(t, f, req)
				scope := ""
				if kind == "saved-mode" {
					scope = "mode"
				}
				plan, err = f.s.PreviewSaved(ctx, 2, scope)
				applyReq = ApplyRequest{Revision: 2, ApplyScope: scope, IdempotencyKey: "saved-worker-capability-race"}
			} else {
				plan, err = f.s.Preview(ctx, req)
			}
			if err != nil {
				t.Fatal(err)
			}
			// Allow the submit-time probe, then fail the independent worker probe.
			allowThrough := runtime.validations.Load() + 1
			runtime.validate = func(context.Context, *config.Config) error {
				if runtime.validations.Load() > allowThrough {
					return unavailableModeError()
				}
				return nil
			}
			var op *Operation
			if applyReq.IdempotencyKey != "" {
				applyReq.Confirmation = plan.Confirmation
				op, err = f.s.ApplySaved(ctx, applyReq)
			} else {
				req.Confirmation = plan.Confirmation
				op, err = f.s.Save(ctx, req)
			}
			if err != nil {
				t.Fatal(err)
			}
			f.s.worker.Wait()
			stored, err := f.s.Operation(ctx, op.ID)
			if err != nil || stored.Status != "failed" || len(stored.Units) != 1 || stored.Units[0].Error != unavailableModeError().Message || stored.Cancelable {
				t.Fatalf("worker capability rejection was not durable: %+v (%v)", stored, err)
			}
			if runtime.calls.Load() != 0 || staged.stagedCalls.Load() != 0 || f.s.Desired().Mode != config.ExecModeDocker || f.s.Effective().Mode != config.ExecModeLocal || f.s.units["mode"].SourceRevision != 1 || len(f.s.resources) != 0 {
				t.Fatal("worker availability rejection caused runtime effects, mutation or checkpoints")
			}
			probes := runtime.validations.Load()
			var retry *Operation
			if applyReq.IdempotencyKey != "" {
				retry, err = f.s.ApplySaved(ctx, applyReq)
			} else {
				retry, err = f.s.Save(ctx, req)
			}
			if err != nil || retry.ID != op.ID || retry.Status != "failed" || runtime.validations.Load() != probes {
				t.Fatal("idempotent replay revalidated or retried an existing operation", retry, err)
			}
			if applyReq.IdempotencyKey != "" {
				conflict := applyReq
				conflict.Revision++
				_, err = f.s.ApplySaved(ctx, conflict)
			} else {
				conflict := req
				conflict.Changes = map[string]json.RawMessage{"mode": raw(config.ExecModeLocalRestricted)}
				_, err = f.s.Save(ctx, conflict)
			}
			assertType(t, err, "idempotency_conflict")
			if runtime.validations.Load() != probes || runtime.calls.Load() != 0 {
				t.Fatal("an idempotency conflict probed capabilities or retried runtime effects")
			}
		})
	}
}

func TestModeSupportWorkerValidatesMergedGroupCandidate(t *testing.T) {
	f, runtime := setupModeValidator(t, config.ExecModeLocal)
	ctx := t.Context()
	const draftBinary = "unapproved-confine"
	saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "restricted", IdempotencyKey: "unrelated-program-draft", Changes: map[string]json.RawMessage{"restricted_execution.binary_path": raw(draftBinary)}})
	req := Request{BaseRevision: 2, Scope: "mode", Apply: true, IdempotencyKey: "merged-mode-candidate", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeLocalRestricted)}}
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	allowThrough := runtime.validations.Load() + 1
	var checked atomic.Bool
	runtime.validate = func(_ context.Context, c *config.Config) error {
		if runtime.validations.Load() <= allowThrough {
			return nil
		}
		checked.Store(true)
		if c.Mode != config.ExecModeLocalRestricted || c.RestrictedExecution.BinaryPath != f.cfg.RestrictedExecution.BinaryPath {
			return unavailableModeError()
		}
		// Validators cannot mutate the actual candidate they are checking.
		c.Mode = config.ExecModeDocker
		return nil
	}
	req.Confirmation = plan.Confirmation
	op, err := f.s.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	stored, err := f.s.Operation(ctx, op.ID)
	if err != nil || stored.Status != "applied" || !checked.Load() || runtime.calls.Load() != 1 || f.s.Effective().Mode != config.ExecModeLocalRestricted || f.s.Effective().RestrictedExecution.BinaryPath != f.cfg.RestrictedExecution.BinaryPath || f.s.Desired().RestrictedExecution.BinaryPath != draftBinary {
		t.Fatal("worker did not validate its actual merged candidate or leaked validator mutation", stored, err)
	}
}

func TestModeSupportPreservesMCPBlockerPrecedenceOnApply(t *testing.T) {
	f := setupPendingWith(t, func(c *config.Config) {
		c.Mode = config.ExecModeDocker
		c.MCPServers = map[string]config.MCPServerCfg{"browser": {Transport: "stdio", Command: "fixture", Modes: config.MCPModes{config.ExecModeDocker}}}
	})
	runtime := &modeValidatorRuntime{testRuntime: f.runtime}
	ctx := t.Context()
	if err := f.s.Activate(ctx, f.cfg, runtime); err != nil {
		t.Fatal(err)
	}
	req := Request{BaseRevision: 1, Scope: "mode", Apply: true, IdempotencyKey: "mcp-before-mode-support", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeLocal)}}
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	runtime.unavailable.Store(true)
	probes := runtime.validations.Load()
	_, err = f.s.Save(ctx, req)
	assertType(t, err, "mcp_mode_blocked")
	if runtime.validations.Load() != probes {
		t.Fatal("Save probed mode support before reporting existing MCP blockers")
	}
	runtime.unavailable.Store(false)
	req.Apply = false
	op := saveConfirmed(t, f, req)
	runtime.unavailable.Store(true)
	probes = runtime.validations.Load()
	for _, scope := range []string{"", "mode"} {
		_, err := f.s.ApplySaved(ctx, ApplyRequest{Revision: 2, ApplyScope: scope, IdempotencyKey: "mcp-before-saved-support-" + scope})
		assertType(t, err, "mcp_mode_blocked")
	}
	f.s.mu.Lock()
	err = f.s.startLocked(op, f.s.desired, "")
	f.s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	stored, err := f.s.Operation(ctx, op.ID)
	if err != nil || stored.Status != "failed" || runtime.validations.Load() != probes || runtime.calls.Load() != 0 || f.s.Effective().Mode != config.ExecModeDocker {
		t.Fatal("mode validation displaced MCP blockers or worker side-effect prevention", stored, err)
	}
}
