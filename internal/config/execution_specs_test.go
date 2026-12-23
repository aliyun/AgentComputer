package config

import "testing"

func TestExecutionSpecsDefaultsAndSchema(t *testing.T) {
	cfg, e := Parse([]byte(`{}`))
	if e != nil {
		t.Fatal(e)
	}
	if cfg.ExecutionSpecs.LocalRestricted.Enabled || cfg.ExecutionSpecs.MaxActiveExecutions != 8 || cfg.ExecutionSpecs.StateDir == "" || cfg.ExecutionSpecs.RuntimeDir == "" {
		t.Fatal("execution spec defaults incorrect")
	}
	cfg, e = Parse([]byte(`{"mode":"docker","execution_specs":{"local_restricted":{"enabled":true},"state_dir":"/var/lib/agentcomputer/spec-state","runtime_dir":"/var/lib/agentcomputer/spec-runtime","max_active_executions":2}}`))
	if e != nil {
		t.Fatal(e)
	}
	if cfg.Mode != "docker" || !cfg.ExecutionSpecs.LocalRestricted.Enabled || cfg.ExecutionSpecs.MaxActiveExecutions != 2 {
		t.Fatal("backend tied to old mode")
	}
	clone := cfg.Clone()
	clone.ExecutionSpecs.LocalRestricted.Enabled = false
	clone.ExecutionSpecs.StateDir = "/changed"
	if !cfg.ExecutionSpecs.LocalRestricted.Enabled || cfg.ExecutionSpecs.StateDir == "/changed" {
		t.Fatal("clone mutated original")
	}
	for _, body := range []string{
		`{"execution_specs":{"state_dir":"relative"}}`,
		`{"execution_specs":{"state_dir":"/tmp/same","runtime_dir":"/tmp/same/child"}}`,
		`{"execution_specs":{"max_active_executions":0}}`,
		`{"execution_specs":{"max_active_executions":8.1}}`,
		`{"execution_specs":{"local_restricted":{"enabled":true,"fallback":true}}}`,
	} {
		if _, e := Parse([]byte(body)); e == nil {
			t.Fatalf("invalid schema accepted: %s", body)
		}
	}
}
