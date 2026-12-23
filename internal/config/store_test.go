package config

import (
	"encoding/json"
	"reflect"
	"sync"
	"testing"
)

func populatedConfig() *Config {
	enabled := true
	return &Config{
		Transport:    "http",
		Mode:         ExecModeDocker,
		LogFile:      "/var/log/agentcomputer/service.log",
		AuditLogFile: "/var/log/agentcomputer/audit.log",
		HTTP:         HTTPConfig{Addr: "127.0.0.1", Port: 8080},
		Auth:         AuthConfig{Token: "secret", TokenPath: "/etc/agentcomputer/token"},
		DockerExecution: DockerExecConfig{
			Image:       defaultComputerImage,
			Volumes:     []VolumeMountConfig{{HostPath: "/workspace", ContainerPath: "/workspace"}},
			AutoPull:    true,
			Memory:      "2g",
			CPUs:        "2",
			Network:     "bridge",
			IdleTimeout: "3m",
			StateDir:    "/var/lib/agentcomputer/computer",
			WorkingDir:  "/workspace",
			Ports:       []string{"127.0.0.1:9000:9000"},
			Env:         map[string]string{"DISPLAY": ":1"},
			LanguageRuntimes: map[string]LanguageRuntime{
				"golang": {Command: "go", FileExt: ".go", RunArgs: []string{"run"}, Enabled: true},
			},
		},
		RestrictedExecution: RestrictedExecConfig{
			BinaryPath:    "confine",
			Network:       "unshare",
			ReadonlyPaths: []string{"/usr", "/bin"},
			WritablePaths: []string{"/workspace"},
			HiddenPaths:   []string{"/root"},
		},
		Filesystem: FilesystemConfig{
			Enabled:            true,
			AllowedDirectories: []string{"/workspace"},
		},
		MCPServers: map[string]MCPServerCfg{
			"playwright": {
				Transport:      "stdio",
				Modes:          MCPModes{ExecModeDocker},
				Command:        "docker",
				Args:           []string{"run", "-i"},
				Env:            map[string]string{"K": "V"},
				Enabled:        &enabled,
				CallTimeout:    "120s",
				InitTimeout:    "30s",
				HealthInterval: "30s",
			},
		},
		DisabledTools: []string{"run_code"},
	}
}

// A clone that shares any backing store is worse than no clone at all: it looks
// like copy-on-write while still writing into what other goroutines are
// reading. So every container is written to here, and the original must not
// notice any of it.
func TestClone_SharesNothingWritable(t *testing.T) {
	orig := populatedConfig()
	before, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	c := orig.Clone()

	c.DisabledTools[0] = "changed"
	c.DisabledTools = append(c.DisabledTools, "extra")
	c.Filesystem.AllowedDirectories[0] = "/elsewhere"
	c.DockerExecution.Volumes[0].HostPath = "/elsewhere"
	c.DockerExecution.Ports[0] = "127.0.0.1:9001:9001"
	c.DockerExecution.Env["DISPLAY"] = ":2"
	c.RestrictedExecution.ReadonlyPaths[0] = "/elsewhere"
	c.RestrictedExecution.WritablePaths[0] = "/elsewhere"
	c.RestrictedExecution.HiddenPaths[0] = "/elsewhere"
	c.DockerExecution.LanguageRuntimes["golang"] = LanguageRuntime{Command: "other"}
	c.DockerExecution.LanguageRuntimes["ruby"] = LanguageRuntime{}
	delete(c.MCPServers, "playwright")
	c.MCPServers["new"] = MCPServerCfg{Command: "nope"}

	rt := orig.DockerExecution.LanguageRuntimes["golang"]
	cloneRT := orig.Clone().DockerExecution.LanguageRuntimes["golang"]
	cloneRT.RunArgs[0] = "build"
	if rt.RunArgs[0] != "run" {
		t.Errorf("language runtime RunArgs is shared: original now %v", rt.RunArgs)
	}

	srv := orig.Clone().MCPServers["playwright"]
	srv.Modes[0] = ExecModeLocal
	srv.Args[0] = "attach"
	srv.Env["K"] = "other"
	*srv.Enabled = false

	after, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(before) != string(after) {
		t.Errorf("the original changed under its clone\nbefore: %s\nafter:  %s", before, after)
	}
}

func TestClone_PreservesNilContainers(t *testing.T) {
	c := (&Config{}).Clone()
	if c.MCPServers != nil || c.DisabledTools != nil || c.DockerExecution.Volumes != nil ||
		c.DockerExecution.Ports != nil || c.DockerExecution.Env != nil || c.DockerExecution.LanguageRuntimes != nil {
		t.Errorf("nil containers came back non-nil: %+v", c)
	}
	if (*Config)(nil).Clone() != nil {
		t.Error("cloning nil should stay nil")
	}
}

// A tripwire, not an assertion about the schema. Clone has to name every
// reference-typed field, and a new one added to the struct will otherwise be
// shallow-copied in silence — which is exactly the bug Clone exists to prevent.
func TestCloneCoversEveryField(t *testing.T) {
	for _, want := range []struct {
		typ    any
		fields int
	}{
		{Config{}, 14},
		{StorageConfig{}, 1},
		{SecretsConfig{}, 1},
		{ExecutionSpecsConfig{}, 4},
		{ExecutionSpecBackendConfig{}, 1},
		{DockerExecConfig{}, 15},
		{ComputerHostPorts{}, 3},
		{RestrictedExecConfig{}, 6},
		{FilesystemConfig{}, 3},
		{MCPServerCfg{}, 11},
		{LanguageRuntime{}, 4},
		{VolumeMountConfig{}, 3},
	} {
		typ := reflect.TypeOf(want.typ)
		if got := typ.NumField(); got != want.fields {
			t.Errorf("%s has %d fields, not %d — if the new one is a map, slice or pointer, "+
				"copy it in Config.Clone (store.go) before updating this count",
				typ.Name(), got, want.fields)
		}
	}
}

func TestStore_UpdateSwapsRatherThanMutates(t *testing.T) {
	s := NewStore(populatedConfig())
	before := s.Current()

	after := s.Update(func(c *Config) { c.DisabledTools = append(c.DisabledTools, "run_shell_cmd") })

	if before == after {
		t.Error("Update returned the same pointer; it must publish a copy")
	}
	if s.Current() != after {
		t.Error("Update did not publish what it returned")
	}
	if len(before.DisabledTools) != 1 {
		t.Errorf("the snapshot taken before the update changed: %v", before.DisabledTools)
	}
	if len(after.DisabledTools) != 2 {
		t.Errorf("the update did not apply: %v", after.DisabledTools)
	}
}

// The crash this whole thing exists to prevent: the console renders the Config
// page (marshalling the MCPServers map) while a disable click writes an entry
// into it. Before Store, that was "fatal error: concurrent map iteration and
// map write" — unrecoverable, and not something -race is needed to see.
func TestStore_ConcurrentReadersAndWriters(t *testing.T) {
	s := NewStore(populatedConfig())

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				cfg := s.Current()
				// Marshalled twice: one snapshot has to keep answering the same
				// thing however many writers ran in between.
				first, err := json.Marshal(cfg)
				if err != nil {
					t.Errorf("marshal: %v", err)
					return
				}
				second, err := json.Marshal(cfg)
				if err != nil {
					t.Errorf("marshal: %v", err)
					return
				}
				if string(first) != string(second) {
					t.Error("a snapshot changed while it was being read")
					return
				}
			}
		})
	}
	for w := range 2 {
		wg.Go(func() {
			for i := range 200 {
				name := string(rune('a'+w)) + string(rune('0'+i%10))
				s.Update(func(c *Config) {
					enabled := i%2 == 0
					c.MCPServers[name] = MCPServerCfg{Command: "x", Enabled: &enabled}
					c.DisabledTools = append(c.DisabledTools, name)
				})
			}
		})
	}
	wg.Wait()
}
