package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func snapshotFixture(t *testing.T) *Config {
	t.Helper()
	cfg := populatedConfig()
	if err := InitializeOfficialComputer(&cfg.DockerExecution); err != nil {
		t.Fatal(err)
	}
	cfg.DockerExecution.Env = map[string]string{"CUSTOM": "fixture"}
	defaults := DefaultConfig()
	cfg.Storage, cfg.Secrets, cfg.ExecutionSpecs = defaults.Storage, defaults.Secrets, defaults.ExecutionSpecs
	cfg.Auth.AdminOrigin = "https://admin.example.com"
	cfg.Auth.Token = "TEST_ONLY_RUNTIME_TOKEN_NEVER_PERSIST"
	cfg.RestrictedExecution.BwrapPath = "/usr/bin/bwrap"
	cfg.ExecutionSpecs.LocalRestricted.Enabled = true
	cfg.ExecutionSpecs.MaxActiveExecutions = 3
	cfg.Filesystem.MaxUploadSize = 12
	cfg.MCPServers["http"] = MCPServerCfg{
		Transport: "streamable-http", URL: "https://example.com/mcp",
		BearerTokenFile: "/private/mcp/token", Modes: MCPModes{},
		CallTimeout: "1s", InitTimeout: "2s", HealthInterval: "0s",
	}
	cfg.MCPServers["all"] = MCPServerCfg{Transport: "stdio", Command: "legacy-server"}
	return cfg
}

func TestBusinessSnapshotFullRoundTripAndSensitiveExclusion(t *testing.T) {
	cfg := snapshotFixture(t)
	before := cfg.Clone()
	data, err := EncodeBusinessSnapshot(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, sensitive := range []string{`"storage"`, `"secrets"`, `"token"`, cfg.Storage.DatabasePath, cfg.Secrets.KeyPath, cfg.Auth.Token} {
		if strings.Contains(string(data), sensitive) {
			t.Fatalf("snapshot contains excluded value %q", sensitive)
		}
	}
	location := StartupLocation{DatabasePath: cfg.Storage.DatabasePath, SecretsKeyPath: cfg.Secrets.KeyPath}
	decoded, err := DecodeBusinessSnapshot(data, location)
	if err != nil {
		t.Fatal(err)
	}
	want := cfg.Clone()
	want.Auth.Token = ""
	if !reflect.DeepEqual(want, decoded) {
		t.Fatalf("business field lost during roundtrip\nwant: %+v\ngot: %+v", want, decoded)
	}
	if !reflect.DeepEqual(before, cfg) {
		t.Fatal("encoding mutated runtime config")
	}
	if decoded.Auth.TokenPath != cfg.Auth.TokenPath {
		t.Fatal("credential-maintenance token path lost")
	}
	// Future fields cannot silently be omitted by the persistence projection.
	var wire map[string]any
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	assertSnapshotFieldCoverage(t, reflect.ValueOf(cfg).Elem(), wire, "Config")
}

func assertSnapshotFieldCoverage(t *testing.T, value reflect.Value, wire any, path string) {
	t.Helper()
	switch value.Kind() {
	case reflect.Struct:
		object, ok := wire.(map[string]any)
		if !ok {
			t.Fatalf("%s missing object", path)
		}
		for i := range value.NumField() {
			field := value.Type().Field(i)
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name == "-" || path == "Config" && (name == "storage" || name == "secrets") {
				continue
			}
			if path == "Config.docker_execution" {
				switch name {
				case "image", "ports", "auto_pull", "network", "working_dir", "language_runtimes":
					if _, exists := object[name]; exists {
						t.Fatalf("runtime field %q was persisted", name)
					}
					continue
				}
			}
			if name == "modes" && value.Field(i).IsNil() {
				if _, exists := object[name]; exists {
					t.Fatal("nil MCP modes must be omitted, never null")
				}
				continue
			}
			child, exists := object[name]
			if !exists {
				t.Fatalf("%s.%s not encoded; update snapshot projection", path, name)
			}
			assertSnapshotFieldCoverage(t, value.Field(i), child, path+"."+name)
		}
	case reflect.Map:
		if value.IsNil() {
			if wire != nil {
				t.Fatalf("%s nil map changed", path)
			}
			return
		}
		object, ok := wire.(map[string]any)
		if !ok {
			t.Fatalf("%s missing map", path)
		}
		iter := value.MapRange()
		for iter.Next() {
			assertSnapshotFieldCoverage(t, iter.Value(), object[iter.Key().String()], path+"["+iter.Key().String()+"]")
		}
	case reflect.Slice:
		if value.IsNil() {
			if wire != nil {
				t.Fatalf("%s nil list changed", path)
			}
			return
		}
		array, ok := wire.([]any)
		if !ok || len(array) != value.Len() {
			t.Fatalf("%s list changed", path)
		}
		for i := range value.Len() {
			assertSnapshotFieldCoverage(t, value.Index(i), array[i], path+"[]")
		}
	}
}

func TestBusinessSnapshotPreservesNilAndEmptyContainers(t *testing.T) {
	for _, empty := range []bool{false, true} {
		cfg := snapshotFixture(t)
		cfg.Auth.Token = ""
		cfg.DockerExecution.Volumes = nil
		cfg.DockerExecution.Env = nil
		cfg.Filesystem.AllowedDirectories = nil
		cfg.RestrictedExecution.ReadonlyPaths, cfg.RestrictedExecution.WritablePaths, cfg.RestrictedExecution.HiddenPaths = nil, nil, nil
		cfg.DisabledTools, cfg.MCPServers = nil, nil
		if empty {
			cfg.DockerExecution.Volumes = []VolumeMountConfig{}
			cfg.DockerExecution.Env = map[string]string{}
			cfg.Filesystem.AllowedDirectories = []string{}
			cfg.RestrictedExecution.ReadonlyPaths, cfg.RestrictedExecution.WritablePaths, cfg.RestrictedExecution.HiddenPaths = []string{}, []string{}, []string{}
			cfg.DisabledTools, cfg.MCPServers = []string{}, map[string]MCPServerCfg{}
		}
		data, err := EncodeBusinessSnapshot(cfg)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeBusinessSnapshot(data, StartupLocation{cfg.Storage.DatabasePath, cfg.Secrets.KeyPath})
		if err != nil || !reflect.DeepEqual(cfg, decoded) {
			t.Fatalf("nil/empty containers changed (empty=%v): %v", empty, err)
		}
		var wire map[string]any
		if err := json.Unmarshal(data, &wire); err != nil {
			t.Fatal(err)
		}
		assertSnapshotFieldCoverage(t, reflect.ValueOf(cfg).Elem(), wire, "Config")
	}
	for _, empty := range []bool{false, true} {
		cfg := snapshotFixture(t)
		cfg.Auth.Token = ""
		server := MCPServerCfg{Transport: "stdio", Command: "server"}
		if empty {
			server.Args, server.Env, server.Modes = []string{}, map[string]string{}, MCPModes{}
		}
		cfg.MCPServers = map[string]MCPServerCfg{"server": server}
		data, err := EncodeBusinessSnapshot(cfg)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeBusinessSnapshot(data, StartupLocation{cfg.Storage.DatabasePath, cfg.Secrets.KeyPath})
		if err != nil || !reflect.DeepEqual(cfg, decoded) {
			t.Fatalf("nested nil/empty containers changed: %v", err)
		}
		if decoded.MCPServers["server"].AppliesToMode(ExecModeDocker) == empty {
			t.Fatal("nil/empty modes applicability changed")
		}
	}
}

func TestBusinessSnapshotNeverOverlaysCurrentDefaults(t *testing.T) {
	data := []byte(`{"docker_execution":{"template_id":"debian_13_desktop","template_version":"latest","host_ports":{"playwright_mcp":18931,"cdp":19222,"novnc":16080},"idle_timeout":"0s"},"execution_specs":{"state_dir":"/private/spec-state","runtime_dir":"/private/spec-runtime","max_active_executions":1}}`)
	location := StartupLocation{DatabasePath: "/private/database/old.db", SecretsKeyPath: "/private/keys/old.key"}
	cfg, err := DecodeBusinessSnapshot(data, location)
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.DockerExecution
	if cfg.Mode != "" || cfg.Transport != "" || cfg.HTTP.Port != 0 || cfg.LogFile != "" || cfg.Auth.TokenPath != "" || d.Memory != "" || cfg.Filesystem.Enabled || cfg.MCPServers != nil || d.LanguageRuntimes != nil {
		t.Fatal("sparse snapshot inherited mutable release defaults")
	}
	template, _ := LookupComputerTemplate(DebianComputerTemplateID)
	if d.TemplateVersion != "latest" || d.Image != template.Image || d.Network != "bridge" || d.WorkingDir != computerWorkingDir || !reflect.DeepEqual(d.Ports, []string{"127.0.0.1:18931:8931", "127.0.0.1:19222:9222", "127.0.0.1:16080:6080"}) {
		t.Fatalf("wrong resolved Computer: %+v", d)
	}
	_, err = DecodeBusinessSnapshot([]byte(strings.Replace(string(data), `"template_version":"latest",`, "", 1)), location)
	requireValidationField(t, err, "docker_execution.template_version")
	if cfg.Storage.DatabasePath != location.DatabasePath || cfg.Secrets.KeyPath != location.SecretsKeyPath {
		t.Fatal("trusted location lost")
	}
	if _, err := DecodeBusinessSnapshot([]byte(`{}`), location); err == nil {
		t.Fatal("missing required execution fields were filled with defaults")
	}
}

func TestOfficialComputerCatalog(t *testing.T) {
	templates := OfficialComputerTemplates()
	if len(templates) != 2 || templates[0].ID != "alibaba_cloud_linux_4_desktop" || !templates[0].Default || templates[1].ID != "debian_13_desktop" || templates[1].Default {
		t.Fatalf("wrong official selection: %+v", templates)
	}
	wantPorts := []ComputerTemplatePort{
		{Service: "playwright_mcp", Name: "Playwright MCP", Protocol: "http", ContainerPort: 8931, DefaultHostPort: 8931, HostIP: "127.0.0.1"},
		{Service: "cdp", Name: "CDP", Protocol: "https", ContainerPort: 9222, DefaultHostPort: 9222, HostIP: "127.0.0.1"},
		{Service: "novnc", Name: "noVNC", Protocol: "https", ContainerPort: 6080, DefaultHostPort: 6080, HostIP: "127.0.0.1"},
	}
	for _, template := range templates {
		if template.Name == "" || template.Platform != "linux/amd64" || !reflect.DeepEqual(template.Ports, wantPorts) {
			t.Fatalf("wrong service contract for %s: %+v", template.ID, template)
		}
		wantImage := "ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/" + template.ID + ":latest"
		if template.Version != "latest" || template.Image != wantImage {
			t.Fatalf("wrong official tag for %s: version=%q image=%q", template.ID, template.Version, template.Image)
		}
		resolved, err := ResolveComputerTemplate(template.ID, template.Version)
		if err != nil || !reflect.DeepEqual(resolved, template) {
			t.Fatalf("could not resolve published template %s: %v", template.ID, err)
		}
	}
	templates[0].Ports[0].ContainerPort = 1
	if !reflect.DeepEqual(OfficialComputerTemplates()[0].Ports, wantPorts) || !reflect.DeepEqual(templates[1].Ports, wantPorts) {
		t.Fatal("catalog shares mutable ports")
	}
	_, err := ResolveComputerTemplate("alibaba_cloud_linux_4_base", "latest")
	requireValidationField(t, err, "docker_execution.template_id")
	for _, template := range templates {
		// The historical release tag is not the supported template version.
		_, err := ResolveComputerTemplate(template.ID, "v20261214")
		requireValidationField(t, err, "docker_execution.template_version")
	}
}

func TestBusinessSnapshotRejectsComputerInternals(t *testing.T) {
	cfg := snapshotFixture(t)
	data, err := EncodeBusinessSnapshot(cfg)
	if err != nil {
		t.Fatal(err)
	}
	location := StartupLocation{cfg.Storage.DatabasePath, cfg.Secrets.KeyPath}
	for _, field := range []string{
		`"image":"custom:latest"`, `"network":"host"`, `"working_dir":"/malicious"`,
		`"ports":["0.0.0.0:8931:8931"]`, `"auto_pull":false`, `"language_runtimes":null`,
		`"manifest_digest":"sha256:custom"`, `"platform":"linux/arm64"`,
	} {
		bad := strings.Replace(string(data), `"docker_execution":{`, `"docker_execution":{`+field+`,`, 1)
		if _, err := DecodeBusinessSnapshot([]byte(bad), location); err == nil {
			t.Fatalf("accepted template internal %s", field)
		}
	}
	for _, ports := range []string{
		`{"playwright_mcp":0,"cdp":9222,"novnc":6080}`,
		`{"playwright_mcp":8931,"cdp":65536,"novnc":6080}`,
		`{"playwright_mcp":8931,"cdp":8931,"novnc":6080}`,
		`{"playwright_mcp":8080,"cdp":9222,"novnc":6080}`,
		`{"playwright_mcp":8931,"cdp":9222,"novnc":null}`,
		`null`,
	} {
		bad := strings.Replace(string(data), `{"playwright_mcp":8931,"cdp":9222,"novnc":6080}`, ports, 1)
		_, err := DecodeBusinessSnapshot([]byte(bad), location)
		requireValidationField(t, err, "docker_execution.host_ports")
	}
	if _, err := EncodeBusinessSnapshot(DefaultConfig()); err == nil {
		t.Fatal("legacy config could be persisted as an official snapshot")
	}
	cfg.DockerExecution.Image = "custom:latest"
	_, err = EncodeBusinessSnapshot(cfg)
	requireValidationField(t, err, "docker_execution.image")
	if err := cfg.DockerExecution.ResolveOfficialComputer(); err != nil {
		t.Fatal(err)
	}
	cfg.DockerExecution.Ports[0] = "0.0.0.0:8931:8931"
	_, err = EncodeBusinessSnapshot(cfg)
	requireValidationField(t, err, "docker_execution.ports")
}

func TestBusinessSnapshotStrictDecodeAndInjectedValidation(t *testing.T) {
	cfg := snapshotFixture(t)
	data, err := EncodeBusinessSnapshot(cfg)
	if err != nil {
		t.Fatal(err)
	}
	location := StartupLocation{DatabasePath: cfg.Storage.DatabasePath, SecretsKeyPath: cfg.Secrets.KeyPath}
	for _, suffix := range []string{`"storage":{"database_path":"/attacker/box.db"}`, `"secrets":{"key_path":"/attacker/key"}`, `"future":true`} {
		bad := append([]byte(`{`+suffix+`,`), data[1:]...)
		if _, err := DecodeBusinessSnapshot(bad, location); err == nil {
			t.Fatalf("unknown/sensitive field accepted: %s", suffix)
		}
	}
	for _, bad := range [][]byte{
		[]byte(`null`), []byte(`[]`), append(append([]byte{}, data...), []byte(` {}`)...),
		append(append([]byte{}, data...), []byte(` trailing`)...),
		[]byte(strings.Replace(string(data), `"modes":[]`, `"modes":null`, 1)),
		[]byte(strings.Replace(string(data), `"auth":{`, `"auth":{"token":"do-not-import",`, 1)),
	} {
		if _, err := DecodeBusinessSnapshot(bad, location); err == nil {
			t.Fatal("invalid snapshot accepted")
		}
	}
	if _, err := DecodeBusinessSnapshot(data, StartupLocation{}); err == nil {
		t.Fatal("snapshot validated without trusted location")
	}
	// The injected database location, not a default or old location, protects paths.
	if _, err := DecodeBusinessSnapshot(data, StartupLocation{DatabasePath: "/workspace/agentcomputer.db", SecretsKeyPath: location.SecretsKeyPath}); err == nil {
		t.Fatal("injected database exposed through persisted filesystem/volume paths")
	}
	if _, err := EncodeBusinessSnapshot(nil); err == nil {
		t.Fatal("nil runtime config encoded")
	}
	cfg.Storage = StorageConfig{}
	if _, err := EncodeBusinessSnapshot(cfg); err == nil {
		t.Fatal("runtime config encoded without injected location")
	}
}
