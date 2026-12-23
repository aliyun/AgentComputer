package settings

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"agentcomputer/internal/config"
)

func plannerGroup(t *testing.T, plan Plan, key string) Group {
	t.Helper()
	for _, group := range plan.Groups {
		if group.Key == key {
			return group
		}
	}
	t.Fatalf("group %q missing from %+v", key, plan.Groups)
	return Group{}
}

func TestPlannerDescribesRetainedComputerAndAssociatedRequirements(t *testing.T) {
	f := setup(t)
	servers := seedComputerMCP(t, f)
	ctx := context.Background()
	const envValue = "private-computer-env-value"
	req := Request{BaseRevision: 2, Scope: "computer", Changes: map[string]json.RawMessage{
		"docker_execution.env":         raw(map[string]string{"APP_TOKEN": envValue}),
		"docker_execution.template_id": raw(config.DebianComputerTemplateID),
	}}
	preview := func() (Plan, Group) {
		t.Helper()
		plan, err := f.s.Preview(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return plan, plannerGroup(t, plan, "environment")
	}
	absent, group := preview()
	if group.ComputerState != ComputerStateOnDemand || slices.Contains(group.RequiredDependencies, DependencyComputerImage) {
		t.Fatalf("creation should be deferred: %+v", group)
	}
	f.runtime.state.ComputerExists = true
	f.runtime.state.ComputerID = strings.Repeat("a", 64)
	f.runtime.state.Active["mode"] = 2
	f.runtime.state.Active["mcp:alias"] = 1
	f.runtime.state.Active["mcp:sibling"] = 7
	plan, group := preview()
	if group.ComputerState != ComputerStateRetained || group.CurrentMode != config.ExecModeLocal || group.TargetMode != config.ExecModeLocal || group.Active != 3 ||
		!reflect.DeepEqual(group.AffectedMCP, []string{"alias", "gateway"}) || absent.Confirmation != plan.Confirmation {
		t.Fatalf("incorrect impact for a retained resource: %+v", group)
	}
	for _, dependency := range []Dependency{DependencyDocker, DependencyComputerLock, DependencyComputerImage, DependencyComputerMCP, DependencyMCPEndpoint, DependencyMCPTokenFile} {
		if !slices.Contains(group.RequiredDependencies, dependency) {
			t.Errorf("missing %s in %+v", dependency, group.RequiredDependencies)
		}
	}
	body, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{envValue, "APP_TOKEN", "private-custom-network", servers["alias"].URL, servers["alias"].BearerTokenFile, f.loc.DatabasePath} {
		if strings.Contains(string(body), value) {
			t.Errorf("plan leaked a configuration value: %s", body)
		}
	}
	f.runtime.state.ComputerID = "private-runtime-error-not-an-id"
	_, group = preview()
	if group.ComputerState != ComputerStateUnverified || group.ComputerID != string(ComputerStateUnverified) {
		t.Fatalf("runtime inventory should fail closed without leaking raw output: %+v", group)
	}
}

func TestSavedDockerSwitchIncludesComputerPolicyButExcludesUnrelatedChanges(t *testing.T) {
	f := setup(t)
	seedComputerMCP(t, f)
	ctx := context.Background()
	operations := []Request{
		{Scope: "computer", Changes: map[string]json.RawMessage{computerPortsPath: computerHostPorts(18931, 9222, 6080)}},
		{Scope: "system", Changes: map[string]json.RawMessage{"http.port": raw(18080)}},
		{Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"later": {
			Transport: "stdio", Command: "fixture", Modes: config.MCPModes{config.ExecModeDocker},
		}}},
		{Scope: "mode", Changes: map[string]json.RawMessage{"mode": raw(config.ExecModeDocker)}},
	}
	want := []string{"computer_creation", "mcp:alias:connection", "mcp:disabled:connection", "mcp:gateway:connection", "mode"}
	checkModePlan := func(plan Plan, err error) {
		t.Helper()
		if err != nil || len(plan.Groups) != 1 || !slices.Equal(plan.Groups[0].Units, want) || slices.Contains(plan.Groups[0].AffectedMCP, "later") {
			t.Fatalf("Docker switch must group saved Computer policy but exclude unrelated pending changes: %+v, %v", plan, err)
		}
	}
	for i, request := range operations {
		request.BaseRevision, request.IdempotencyKey = int64(i+2), "save-"+request.Scope
		if request.Scope == "mode" {
			direct := request
			direct.Apply = true
			checkModePlan(f.s.Preview(ctx, direct))
		}
		saveConfirmed(t, f, request)
	}
	const revision = 6
	old := f.s.Effective()
	_, err := f.s.PreviewSaved(ctx, revision, "system")
	assertType(t, err, "invalid_scope")
	_, err = f.s.PreviewSaved(ctx, revision-1, "computer")
	assertType(t, err, "revision_conflict")
	_, err = f.s.PreviewSaved(ctx, revision, "computer")
	assertType(t, err, "no_changes")
	_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: revision, ApplyScope: "computer", IdempotencyKey: "apply-computer-in-local"})
	assertType(t, err, "no_changes")
	mode, err := f.s.PreviewSaved(ctx, revision, "mode")
	checkModePlan(mode, err)
	apply := ApplyRequest{Revision: revision, ApplyScope: "mode", IdempotencyKey: "apply-mode"}
	_, err = f.s.ApplySaved(ctx, apply)
	assertType(t, err, "preview_expired")
	apply.Confirmation = mode.Confirmation
	op, err := f.s.ApplySaved(ctx, apply)
	if err != nil {
		t.Fatal(err)
	}
	f.s.worker.Wait()
	running := f.s.Effective()
	if running.Mode != config.ExecModeDocker || running.HTTP != old.HTTP || len(running.MCPServers) != len(old.MCPServers) ||
		running.MCPServers["alias"].URL != "http://127.0.0.1:18931/mcp" || f.s.revision != revision {
		t.Fatalf("switch did not apply only the linked Computer target: %+v", running)
	}
	if retry, err := f.s.ApplySaved(ctx, apply); err != nil || retry.ID != op.ID || retry.Status != "applied" || retry.TargetRevision != revision {
		t.Fatalf("scoped retry did not return the original operation: %+v, %v", retry, err)
	}
}

func TestGlobalSavedPreviewListsOnlyPendingFieldsWithoutValues(t *testing.T) {
	f := setupDocker(t)
	ctx := context.Background()
	const privateEnv = "saved-computer-env-fixture"
	saveConfirmed(t, f, Request{BaseRevision: 1, Scope: "computer", IdempotencyKey: "save-computer", Changes: map[string]json.RawMessage{
		"docker_execution.env": raw(map[string]string{"FIXTURE": privateEnv}),
	}})
	saveConfirmed(t, f, Request{BaseRevision: 2, Scope: "system", IdempotencyKey: "save-listener", Changes: map[string]json.RawMessage{
		"http.port": raw(18080),
	}})
	saveConfirmed(t, f, Request{BaseRevision: 3, Scope: "mcp", IdempotencyKey: "save-mcp", Servers: map[string]*config.MCPServerCfg{
		"later": {Transport: "stdio", Command: "saved-mcp-command-fixture"},
	}})
	plan, err := f.s.PreviewSaved(ctx, 4, "")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, change := range plan.Changes {
		paths = append(paths, change.Path)
		if (change.Path == "docker_execution.env" || change.Path == "mcpServers.later.connection") && !change.Sensitive {
			t.Errorf("missing sensitivity flag for %s", change.Path)
		}
	}
	want := []string{"docker_execution.env", "http.port", "mcpServers.later.admission", "mcpServers.later.connection", "mcpServers.later.policy"}
	if !slices.Equal(paths, want) {
		t.Fatalf("saved preview fields = %v, want %v", paths, want)
	}
	body, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{privateEnv, "saved-mcp-command-fixture", f.loc.DatabasePath} {
		if strings.Contains(string(body), value) {
			t.Fatal("saved preview included a private configuration value")
		}
	}
}

func TestPlannerModeAndV2Dependencies(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	plan, err := f.s.Preview(ctx, Request{BaseRevision: 1, Scope: "mode", Apply: true, Changes: map[string]json.RawMessage{
		"mode": raw(config.ExecModeLocalRestricted),
	}})
	if err != nil {
		t.Fatal(err)
	}
	group := plannerGroup(t, plan, "environment")
	if group.TargetMode != config.ExecModeLocalRestricted || !reflect.DeepEqual(group.RequiredDependencies, []Dependency{DependencyBubblewrap, DependencyConfine}) {
		t.Fatalf("missing restricted mode prerequisites: %+v", group)
	}
	plan, err = f.s.Preview(ctx, Request{BaseRevision: 1, Scope: "execution_specs", Apply: true, Changes: map[string]json.RawMessage{
		"execution_specs.local_restricted.enabled": raw(true),
	}})
	if err != nil {
		t.Fatal(err)
	}
	group = plannerGroup(t, plan, "execution_specs")
	if !reflect.DeepEqual(group.RequiredDependencies, []Dependency{DependencyBubblewrap, DependencyConfine, DependencyExecutionJournal}) {
		t.Fatalf("v2 dependencies must be independent of default mode: %+v", group)
	}
}

func TestPlannerWarnsAboutPortsAgainstEffectiveConfiguration(t *testing.T) {
	ctx := context.Background()
	t.Run("target Computer versus still-live listener", func(t *testing.T) {
		f := setupDocker(t)
		_, err := f.s.Save(ctx, Request{BaseRevision: 1, Scope: "system", Changes: map[string]json.RawMessage{
			"http.port": raw(18080),
		}, IdempotencyKey: "save-listener"})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := f.s.Preview(ctx, Request{BaseRevision: 2, Scope: "computer", Apply: true, Changes: map[string]json.RawMessage{
			computerPortsPath: computerHostPorts(8931, 8080, 6080),
		}})
		if err != nil {
			t.Fatal(err)
		}
		group := plannerGroup(t, plan, "environment")
		if !reflect.DeepEqual(group.PortConflicts, []PortConflict{PortConflictCurrentListener}) || slices.Contains(group.Units, "listener") {
			t.Fatalf("pending HTTP change does not release the current listener: %+v", group)
		}
	})
	t.Run("target listener versus retained Computer ports", func(t *testing.T) {
		f := setup(t)
		_, err := f.s.Save(ctx, Request{BaseRevision: 1, Scope: "computer", Changes: map[string]json.RawMessage{
			computerPortsPath: computerHostPorts(8931, 19222, 6080),
		}, IdempotencyKey: "save-remapped-port"})
		if err != nil {
			t.Fatal(err)
		}
		f.runtime.state.ComputerExists = true
		f.runtime.state.ComputerID = strings.Repeat("a", 64)
		plan, err := f.s.Preview(ctx, Request{BaseRevision: 2, Scope: "system", Apply: true, Changes: map[string]json.RawMessage{
			"http.port": raw(9222),
		}})
		if err != nil {
			t.Fatal(err)
		}
		group := plannerGroup(t, plan, "listener")
		if !reflect.DeepEqual(group.PortConflicts, []PortConflict{PortConflictCurrentComputer}) ||
			group.ComputerState != ComputerStateRetained || !group.Confirmation || group.Strategy != "C" {
			t.Fatalf("pending port removal must not be mistaken for runtime state: %+v", group)
		}
	})
}

func TestPlannerPortOverlapUsesLocalBindingSemantics(t *testing.T) {
	ports := []string{"127.0.0.1:9180:80"}
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{"localhost", true}, {"0.0.0.0", true}, {"[::]", true}, {"127.0.0.1", true},
		{"unknown.invalid", true}, {"127.0.0.2", false}, {"[::1]", false},
	} {
		if got := bindingsOverlapListener(ports, config.HTTPConfig{Addr: tc.addr, Port: 9180}); got != tc.want {
			t.Errorf("%s: overlap=%v, want %v", tc.addr, got, tc.want)
		}
	}
	if widensComputerBinding(ports, []string{"127.0.0.1:9180:81"}) || !widensComputerBinding(ports, []string{"0.0.0.0:9180:80"}) {
		t.Fatal("the current Computer must not be reported as conflicting with an unchanged bind")
	}
}

func TestPlannerValidationReturnsOnlySafeFields(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for _, tc := range []struct {
		field string
		value json.RawMessage
		want  string
	}{
		{"unknown-private-field", raw("private-value"), ""},
		{"mode", raw(config.ExecModeDocker), "mode"},
		{"http.port", raw(-1), "http.port"},
		{"http.port", raw(65536), "http.port"},
		{"http.port", json.RawMessage("8088 true"), "http.port"},
	} {
		_, err := f.s.Preview(ctx, Request{BaseRevision: 1, Scope: "system", Changes: map[string]json.RawMessage{tc.field: tc.value}})
		var invalid *Error
		if !errors.As(err, &invalid) || invalid.Status != 422 || invalid.Field != tc.want {
			t.Errorf("%s: want validation error for %q, got %#v", tc.field, tc.want, invalid)
		}
	}
}

type plannerRuntime struct {
	*testRuntime
	inspections int
	busy        bool
}

func (r *plannerRuntime) Inspect() RuntimeState {
	r.inspections++
	return r.testRuntime.Inspect()
}

func (r *plannerRuntime) MaintenanceBusy() bool { return r.busy }

func TestPlannerSaveOnlyDoesNotInspectOrApplyRuntime(t *testing.T) {
	f := setupDocker(t)
	seedComputerMCP(t, f)
	ctx := context.Background()
	runtime := &plannerRuntime{testRuntime: f.runtime}
	f.s.runtime = runtime
	before := runtime.calls.Load()
	req := Request{BaseRevision: 2, Scope: "computer", IdempotencyKey: "save-only-no-runtime", Changes: map[string]json.RawMessage{
		computerPortsPath: computerHostPorts(18931, 9222, 6080),
	}}
	plan, err := f.s.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	inspections := runtime.inspections
	if inspections != 1 || plannerGroup(t, plan, "environment").ComputerState != ComputerStateOnDemand {
		t.Fatal("expected explicit preview to gather current impact once")
	}
	req.Confirmation = plan.Confirmation
	runtime.busy = true
	_, err = f.s.Save(ctx, req)
	assertType(t, err, "maintenance_busy")
	runtime.busy = false
	// Saving only authorizes the linked target edit, not the earlier runtime
	// observation. More runtime impact needs a fresh PreviewSaved to apply.
	runtime.state.ComputerExists = true
	runtime.state.ComputerID = strings.Repeat("a", 64)
	stale := req
	stale.Changes = map[string]json.RawMessage{computerPortsPath: computerHostPorts(28931, 9222, 6080)}
	_, err = f.s.Save(ctx, stale)
	assertType(t, err, "preview_expired")
	op, err := f.s.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if op.Plan.Confirmation != plan.Confirmation || runtime.inspections != inspections || runtime.calls.Load() != before || op.Status != "pending" ||
		f.s.Desired().MCPServers["alias"].URL != "http://127.0.0.1:18931/mcp" || f.s.Effective().MCPServers["alias"].URL != "http://127.0.0.1:8931/mcp" {
		t.Fatalf("save-only inspected or modified runtime, or lost the linked target: %+v", op)
	}
	_, err = f.s.ApplySaved(ctx, ApplyRequest{Revision: op.TargetRevision, IdempotencyKey: "apply-needs-preview", Confirmation: plan.Confirmation})
	assertType(t, err, "preview_expired")
	saved, err := f.s.PreviewSaved(ctx, op.TargetRevision, "")
	if err != nil {
		t.Fatal(err)
	}
	if group := plannerGroup(t, saved, "environment"); group.ComputerState != ComputerStatePresent || group.ComputerID == "" {
		t.Fatalf("saved-target preview failed to refresh runtime impact: %+v", group)
	}
}
