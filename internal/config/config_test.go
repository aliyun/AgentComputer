package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Transport != "http" || cfg.Mode != ExecModeLocal || cfg.HTTP.Port != 8080 {
		t.Fatalf("unexpected shared defaults: %+v", cfg)
	}
	computer := cfg.DockerExecution
	const wantImage = "ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop:latest"
	if computer.Image != wantImage || computer.Memory != "2g" || computer.CPUs != "2" || computer.Network != "bridge" {
		t.Fatalf("unexpected computer resource defaults: %+v", computer)
	}
	if computer.IdleTimeout != "3m" || computer.StateDir != "/var/lib/agentcomputer/computer" || computer.WorkingDir != "/home/agentcomputer/workspace" {
		t.Fatalf("unexpected computer path/lifecycle defaults: %+v", computer)
	}
	if len(computer.Volumes) != 1 || computer.Volumes[0].HostPath != "/home/agentcomputer/workspace" || computer.Volumes[0].ContainerPath != "/home/agentcomputer/workspace" {
		t.Fatalf("unexpected workspace mount: %+v", computer.Volumes)
	}
	if len(computer.Ports) != 3 || len(computer.LanguageRuntimes) != 3 || computer.Env == nil {
		t.Fatalf("unexpected computer collection defaults: %+v", computer)
	}
	// Every gateway stays on host loopback until the operator publishes it.
	wantPorts := []string{"127.0.0.1:8931:8931", "127.0.0.1:9222:9222", "127.0.0.1:6080:6080"}
	if !slices.Equal(computer.Ports, wantPorts) {
		t.Fatalf("default ports = %v, want %v", computer.Ports, wantPorts)
	}
	if err := Validate(cfg); err != nil {
		t.Fatalf("default config should be valid: %v", err)
	}
	// Basic network works out of the box: the host stack is shared and the
	// resolver configuration is visible, so commands can resolve names.
	restricted := cfg.RestrictedExecution
	if restricted.Network != "share" || !slices.Equal(restricted.ReadonlyPaths, []string{"/usr", "/bin", "/lib", "/lib64", "/sbin", "/etc/resolv.conf"}) {
		t.Fatalf("unexpected restricted defaults: %+v", restricted)
	}
}

func TestDockerExecutionContract(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = ExecModeDocker
	body, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["mode"]) != `"docker"` || len(fields["docker_execution"]) == 0 {
		t.Fatalf("Docker contract missing from serialized config: %s", body)
	}
	decoded, err := Parse(body)
	if err != nil || !decoded.IsDockerMode() || decoded.DockerExecution.Image != cfg.DockerExecution.Image {
		t.Fatalf("Docker contract did not round trip: %v", err)
	}
}

func TestAdminOriginValidation(t *testing.T) {
	if DefaultConfig().Auth.AdminOrigin != "" {
		t.Fatal("admin origin must default to the listener boundary")
	}
	for _, value := range []string{
		"", "http://localhost", "https://admin.example.com", "https://admin.example.com:8443",
		"http://127.0.0.1:8080", "https://[::1]", "http://[2001:db8::1]:8080", "https://[::ffff:7f00:1]",
		"https://xn--bcher-kva.example", "http://box.test:1", "https://box.test:65535",
	} {
		t.Run("valid_"+value, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"auth": map[string]string{"admin_origin": value}})
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := Parse(raw)
			if err != nil || cfg.Auth.AdminOrigin != value {
				t.Fatalf("valid origin was rejected or normalized: %v", err)
			}
			encoded, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			roundTrip, err := Parse(encoded)
			if err != nil || roundTrip.Auth.AdminOrigin != value || cfg.Clone().Auth.AdminOrigin != value {
				t.Fatalf("origin lost during config round trip: %v", err)
			}
		})
	}
	for _, value := range []string{
		"null", " ", "https://box.test ", " https://box.test", "HTTPS://box.test", "https://BOX.test",
		"//box.test", "ftp://box.test", "https:box.test", "https:///box.test", "https://",
		"https://user@box.test", "https://user:pass@box.test", "https://box.test/", "https://box.test/path",
		"https://box.test?", "https://box.test?x=y", "https://box.test#", "https://box.test#x",
		"https://box.test:", "https://box.test:0", "https://box.test:65536", "https://box.test:-1",
		"https://box.test:abc", "https://box.test:08443", "http://box.test:80", "https://box.test:443",
		"https://:8443", "https://[box.test]", "https://[::1", "https://::1", "https://[fe80::1%25lo0]",
		"https://[0:0:0:0:0:0:0:1]", "https://[2001:0db8::1]", "https://[::ffff:127.0.0.1]",
		"https://box..test", "https://-box.test", "https://box-.test", "https://box_test",
		"https://bücher.example", "https://%62ox.test", "https://box.test\\evil", "https://box.test\n",
		"https://127.1", "https://127.0.0.999", "https://0177.0.0.1", "https://0x7f000001",
		"https://" + strings.Repeat("a", 64) + ".test", "https://" + strings.Repeat("abc.", 64) + "test",
	} {
		t.Run("invalid_"+value, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"auth": map[string]string{"admin_origin": value}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Parse(raw); err == nil || !strings.Contains(err.Error(), "auth.admin_origin") {
				t.Fatalf("expected field-specific Parse error, got %v", err)
			}
			cfg := DefaultConfig()
			cfg.Auth.AdminOrigin = value
			if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "auth.admin_origin") {
				t.Fatalf("expected field-specific Validate error, got %v", err)
			}
		})
	}
	if _, err := Parse([]byte(`{"auth":{"admin_origin":42}}`)); err == nil {
		t.Fatal("non-string admin origin accepted")
	}
}

func TestParseRejectsUnknownAndRetiredFields(t *testing.T) {
	cases := []struct {
		name  string
		raw   string
		field string
	}{
		{"top-level unknown", `{"future":true}`, "future"},
		{"run shell image", `{"docker_execution":{"run_shell_image":"old"}}`, "run_shell_image"},
		{"max containers", `{"docker_execution":{"max_containers":10}}`, "max_containers"},
		{"runtime image", `{"docker_execution":{"language_runtimes":{"python":{"image":"old"}}}}`, "image"},
		{"retired upgrade section", `{"upgrade":{"check_command":"old"}}`, "upgrade"},
		{"retired upgrade switch", `{"upgrade":{"enabled":false}}`, "upgrade"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("expected explicit unknown-field error for %q, got %v", tc.field, err)
			}
		})
	}
}

func TestParseRejectsTrailingJSONAndNull(t *testing.T) {
	for _, raw := range []string{`{} {}`, `{} true`, `{} trailing`, `null`} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("expected %q to fail", raw)
		}
	}
}

func TestParseOverlaysDefaults(t *testing.T) {
	cfg, err := Parse([]byte(`{"mode":"docker","http":{"port":9090}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ExecModeDocker || cfg.HTTP.Port != 9090 || cfg.HTTP.Addr != "0.0.0.0" {
		t.Fatalf("partial config did not overlay defaults: %+v", cfg)
	}
	if cfg.DockerExecution.Image != defaultComputerImage || cfg.DockerExecution.IdleTimeout != "3m" {
		t.Fatalf("computer defaults were lost: %+v", cfg.DockerExecution)
	}
}

func TestIdleTimeoutValidation(t *testing.T) {
	for _, value := range []string{"0s", "1m", "60s", "60000ms", "1m1ns", "3m", "180s", "299s", "5m", "300s", "30m", "1h"} {
		t.Run("valid_"+value, func(t *testing.T) {
			cfg, err := Parse([]byte(`{"docker_execution":{"idle_timeout":"` + value + `"}}`))
			if err != nil {
				t.Fatalf("%s should be valid: %v", value, err)
			}
			if cfg.DockerExecution.IdleTimeout != value {
				t.Fatalf("idle timeout changed from %q to %q", value, cfg.DockerExecution.IdleTimeout)
			}
		})
	}
	for _, value := range []string{"1ns", "1s", "59s", "59.999999999s", "-1s", "not-a-duration"} {
		t.Run("invalid_"+value, func(t *testing.T) {
			_, err := Parse([]byte(`{"docker_execution":{"idle_timeout":"` + value + `"}}`))
			if err == nil || !strings.Contains(err.Error(), "docker_execution.idle_timeout") {
				t.Fatalf("%s should be rejected with an idle timeout error, got %v", value, err)
			}
			if value != "not-a-duration" && !strings.Contains(err.Error(), "at least 1m") {
				t.Fatalf("expected the one-minute minimum in the error, got %v", err)
			}
		})
	}
}

func TestMCPTransportValidation(t *testing.T) {
	valid := map[string]MCPServerCfg{
		"stdio": {
			Transport: "stdio",
			Command:   "npx",
			Args:      []string{"-y", "server"},
			Env:       map[string]string{"LANG": "C"},
		},
		"loopback-http-token": {
			Transport:       "streamable-http",
			URL:             "http://127.0.0.1:8931/mcp",
			BearerTokenFile: "/run/agentcomputer/token",
		},
		"external-https-token": {
			Transport:       "streamable-http",
			URL:             "https://mcp.example.com/mcp",
			BearerTokenFile: "/run/agentcomputer/token",
		},
		"external-http-no-token": {
			Transport: "streamable-http",
			URL:       "http://mcp.example.com/mcp",
		},
	}
	for name, server := range valid {
		t.Run(name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.MCPServers = map[string]MCPServerCfg{name: server}
			if err := Validate(cfg); err != nil {
				t.Fatalf("valid server rejected: %v", err)
			}
		})
	}

	invalid := map[string]MCPServerCfg{
		"missing transport":       {},
		"stdio missing command":   {Transport: "stdio"},
		"stdio url":               {Transport: "stdio", Command: "x", URL: "http://127.0.0.1"},
		"stdio token":             {Transport: "stdio", Command: "x", BearerTokenFile: "/token"},
		"http missing url":        {Transport: "streamable-http"},
		"http bad scheme":         {Transport: "streamable-http", URL: "ftp://example.com/mcp"},
		"http command":            {Transport: "streamable-http", URL: "https://example.com", Command: "x"},
		"http args":               {Transport: "streamable-http", URL: "https://example.com", Args: []string{"x"}},
		"http env":                {Transport: "streamable-http", URL: "https://example.com", Env: map[string]string{"K": "V"}},
		"http URL credentials":    {Transport: "streamable-http", URL: "https://user:secret@example.com/mcp"},
		"http URL fragment":       {Transport: "streamable-http", URL: "https://example.com/mcp#secret"},
		"relative token file":     {Transport: "streamable-http", URL: "http://127.0.0.1/mcp", BearerTokenFile: "token"},
		"external insecure token": {Transport: "streamable-http", URL: "http://example.com/mcp", BearerTokenFile: "/token"},
	}
	for name, server := range invalid {
		t.Run(name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.MCPServers = map[string]MCPServerCfg{"server": server}
			if err := Validate(cfg); err == nil {
				t.Fatal("expected invalid transport combination to fail")
			}
		})
	}
}

func TestMCPModesParsingAndApplicability(t *testing.T) {
	omitted, err := Parse([]byte(`{"mcpServers":{"server":{"transport":"stdio","command":"x"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	server := omitted.MCPServers["server"]
	if server.Modes != nil || !server.AppliesToMode(ExecModeDocker) || !server.AppliesToMode(ExecModeLocal) {
		t.Fatalf("omitted modes should apply everywhere: %#v", server.Modes)
	}

	empty, err := Parse([]byte(`{"mcpServers":{"server":{"transport":"stdio","command":"x","modes":[]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	server = empty.MCPServers["server"]
	if server.Modes == nil || server.AppliesToMode(ExecModeDocker) {
		t.Fatalf("empty modes should apply nowhere: %#v", server.Modes)
	}

	exact, err := Parse([]byte(`{"mcpServers":{"server":{"transport":"stdio","command":"x","modes":["docker"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	server = exact.MCPServers["server"]
	if !server.AppliesToMode(ExecModeDocker) || server.AppliesToMode("Docker") || server.AppliesToMode(ExecModeLocal) {
		t.Fatal("mode applicability was not exact")
	}

	for _, raw := range []string{
		`{"mcpServers":{"server":{"transport":"stdio","command":"x","modes":null}}}`,
		`{"mcpServers":{"server":{"transport":"stdio","command":"x","modes":["invalid"]}}}`,
		`{"mcpServers":{"server":{"transport":"stdio","command":"x","modes":["docker","docker"]}}}`,
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("expected modes config to fail: %s", raw)
		}
	}
}

func TestMCPModesMarshalPreservesSemantics(t *testing.T) {
	for _, tc := range []struct {
		name        string
		modes       MCPModes
		wantPresent bool
	}{
		{name: "omitted", modes: nil, wantPresent: false},
		{name: "empty", modes: MCPModes{}, wantPresent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(MCPServerCfg{Transport: "stdio", Command: "x", Modes: tc.modes})
			if err != nil {
				t.Fatal(err)
			}
			present := strings.Contains(string(encoded), `"modes":[]`)
			if present != tc.wantPresent || strings.Contains(string(encoded), `"modes":null`) {
				t.Fatalf("unexpected modes encoding: %s", encoded)
			}
		})
	}
}

func TestMCPValidationDoesNotExposeTokenInformation(t *testing.T) {
	const secret = "SUPER-SECRET-TOKEN-CONTENT"
	cfg := DefaultConfig()
	cfg.MCPServers = map[string]MCPServerCfg{
		"browser": {
			Transport:       "streamable-http",
			URL:             "http://example.com/mcp",
			BearerTokenFile: secret,
		},
	}
	err := Validate(cfg)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("expected redacted validation error, got %v", err)
	}
}

func TestComputerGatewayAssociation(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Mode = ExecModeDocker
	cfg.DockerExecution.StateDir = t.TempDir()
	cfg.DockerExecution.Ports = nil
	if err := Validate(cfg); err != nil {
		t.Fatalf("Computer without an MCP gateway must remain valid: %v", err)
	}
	canonical := filepath.Join(cfg.DockerExecution.StateDir, "api-token")
	alias := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(canonical, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canonical, alias); err != nil {
		t.Fatal(err)
	}
	cfg.MCPServers = map[string]MCPServerCfg{"gateway": {
		Transport: "streamable-http", URL: "http://127.0.0.1:18931/mcp", BearerTokenFile: alias,
		Modes: MCPModes{ExecModeDocker},
	}}
	if err := Validate(cfg); err == nil {
		t.Fatal("a linked gateway definition without its port must be rejected")
	}
	cfg.DockerExecution.Ports = []string{"127.0.0.1:18931:8931"}
	if err := Validate(cfg); err != nil {
		t.Fatal(err)
	}
	if names, err := ComputerMCPNames(cfg); err != nil || len(names) != 1 || names[0] != "gateway" {
		t.Fatalf("missing Computer association: %v, %v", names, err)
	}
	for _, url := range []string{"http://localhost:18931/mcp", "http://127.0.0.1:18931/mcp/", "http://127.0.0.1:18931/mcp?x=1", "https://127.0.0.1:18931/mcp"} {
		draft := cfg.Clone()
		draft.Mode = ExecModeLocal
		entry := draft.MCPServers["gateway"]
		entry.URL = url
		draft.MCPServers["gateway"] = entry
		if err := Validate(draft); err == nil {
			t.Fatalf("accepted mismatched Computer token endpoint %s while inactive", url)
		}
	}
	for _, ports := range [][]string{{"0.0.0.0:18931:8931"}, {"127.0.0.1:18931:8931", "127.0.0.1:28931:8931"}} {
		if _, err := ComputerMCPEndpoint(ports); err == nil {
			t.Fatalf("accepted invalid Computer gateway ports: %v", ports)
		}
	}
}

func TestComputerMCPAssociationsIncludeInactiveDefinitions(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DockerExecution.StateDir = t.TempDir()
	cfg.DockerExecution.Ports = []string{"127.0.0.1:18931:08931", "127.0.0.2:18931:8932"}
	const endpoint = "http://127.0.0.1:18931/mcp"
	token := filepath.Join(cfg.DockerExecution.StateDir, "api-token")
	sibling := filepath.Join(cfg.DockerExecution.StateDir, "another-token")
	symlink, hardlink := filepath.Join(t.TempDir(), "symlink"), filepath.Join(t.TempDir(), "hardlink")
	for _, path := range []string{token, sibling} {
		if err := os.WriteFile(path, []byte("same content, different files"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(token, symlink); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(token, hardlink); err != nil {
		t.Fatal(err)
	}
	disabled := false
	cfg.MCPServers = map[string]MCPServerCfg{
		"canonical": {Transport: "streamable-http", URL: endpoint, BearerTokenFile: token},
		"symlink":   {Transport: "streamable-http", URL: endpoint, BearerTokenFile: symlink, Modes: MCPModes{ExecModeDocker}},
		"hardlink":  {Transport: "streamable-http", URL: endpoint, BearerTokenFile: hardlink, Modes: MCPModes{}, Enabled: &disabled},
		"sibling":   {Transport: "streamable-http", URL: endpoint, BearerTokenFile: sibling},
		"other-ip":  {Transport: "streamable-http", URL: "http://127.0.0.2:18931/mcp", BearerTokenFile: sibling},
		"other-url": {Transport: "streamable-http", URL: endpoint + "/other", BearerTokenFile: sibling},
	}
	if err := Validate(cfg); err != nil {
		t.Fatalf("generic local MCP on the same endpoint must remain valid: %v", err)
	}
	if names, err := ComputerMCPNames(cfg); err != nil || len(names) != 0 {
		t.Fatalf("local runtime bound Computer MCPs: %v, %v", names, err)
	}
	gotEndpoint, names, err := ComputerMCPAssociations(cfg)
	if err != nil || gotEndpoint != endpoint {
		t.Fatalf("unexpected Computer endpoint %q: %v", gotEndpoint, err)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"canonical", "hardlink", "symlink"}) {
		t.Fatalf("wrong associations: %v", names)
	}
	cfg.Mode = ExecModeDocker
	if err := Validate(cfg); err == nil {
		t.Fatal("docker accepted a different token at the managed endpoint")
	}
	delete(cfg.MCPServers, "sibling")
	names, err = ComputerMCPNames(cfg)
	slices.Sort(names)
	if err != nil || !slices.Equal(names, []string{"canonical", "symlink"}) {
		t.Fatalf("wrong managed docker definitions: %v, %v", names, err)
	}
}

func TestPortValidation(t *testing.T) {
	valid := [][]string{
		nil,
		{},
		{"127.0.0.1:9000:80"},
		{"127.0.0.1:9000:80", "127.0.0.2:9000:81"},
		{"0.0.0.0:1:65535"},
	}
	for _, ports := range valid {
		cfg := DefaultConfig()
		cfg.DockerExecution.Ports = ports
		if err := Validate(cfg); err != nil {
			t.Errorf("valid ports %v rejected: %v", ports, err)
		}
	}

	invalid := [][]string{
		{"9000:80"},
		{"localhost:9000:80"},
		{"[::1]:9000:80"},
		{"127.0.0.1:0:80"},
		{"127.0.0.1:65536:80"},
		{"127.0.0.1:9000:0"},
		{"127.0.0.1:9000:65536"},
		{"127.0.0.1:9000:80", "127.0.0.1:9000:81"},
		{"0.0.0.0:9000:80", "127.0.0.1:9000:81"},
	}
	for _, ports := range invalid {
		cfg := DefaultConfig()
		cfg.DockerExecution.Ports = ports
		if err := Validate(cfg); err == nil {
			t.Errorf("invalid ports %v accepted", ports)
		}
	}
}

func TestPortValidationRejectsHTTPAndNetworkConflicts(t *testing.T) {
	for _, addr := range []string{"0.0.0.0", "127.0.0.1", "localhost", "agentcomputer.internal", "::"} {
		cfg := DefaultConfig()
		cfg.HTTP = HTTPConfig{Addr: addr, Port: 8080}
		cfg.DockerExecution.Ports = []string{"127.0.0.1:8080:80"}
		if err := Validate(cfg); err == nil {
			t.Errorf("expected listener conflict for %q", addr)
		}
	}

	for _, network := range []string{"none", "host", "container:computer"} {
		cfg := DefaultConfig()
		cfg.DockerExecution.Network = network
		if err := Validate(cfg); err == nil {
			t.Errorf("expected ports with network=%q to fail", network)
		}
	}
}

func TestValidateBaseFields(t *testing.T) {
	badMode := DefaultConfig()
	badMode.Mode = "invalid"
	if err := Validate(badMode); err == nil {
		t.Error("expected error for invalid mode")
	}

	restricted := DefaultConfig()
	restricted.Mode = ExecModeLocalRestricted
	if err := Validate(restricted); err != nil {
		t.Errorf("local-restricted should be a valid mode: %v", err)
	}

	badNetwork := DefaultConfig()
	badNetwork.RestrictedExecution.Network = "bridge"
	if err := Validate(badNetwork); err == nil {
		t.Error("expected error for invalid restricted execution network")
	}

	badTransport := DefaultConfig()
	badTransport.Transport = "grpc"
	if err := Validate(badTransport); err == nil {
		t.Error("expected error for invalid transport")
	}
}

func TestConfigHelpers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.HTTP.Addr = "127.0.0.1"
	cfg.HTTP.Port = 1234
	if addr := cfg.ListenAddr(); addr != "127.0.0.1:1234" {
		t.Errorf("unexpected addr %q", addr)
	}

	cfg.Mode = ExecModeDocker
	if !cfg.IsDockerMode() || cfg.IsLocalMode() || cfg.IsLocalRestrictedMode() {
		t.Error("docker mode helpers wrong")
	}
	cfg.Mode = ExecModeLocalRestricted
	if !cfg.IsLocalRestrictedMode() || cfg.IsLocalMode() || cfg.IsDockerMode() {
		t.Error("local-restricted mode helpers wrong")
	}
	cfg.Mode = ExecModeLocal
	if cfg.IsDockerMode() || !cfg.IsLocalMode() || cfg.IsLocalRestrictedMode() {
		t.Error("local mode helpers wrong")
	}
	cfg.Mode = ""
	if !cfg.IsLocalMode() {
		t.Error("empty mode should be local")
	}
	if !cfg.ShouldEnableFilesystem() {
		t.Error("filesystem should be enabled by default")
	}
	cfg.Filesystem.Enabled = false
	if cfg.ShouldEnableFilesystem() {
		t.Error("filesystem should be disabled")
	}
}

func TestDockerExecHelpers(t *testing.T) {
	cfg := DefaultConfig()
	if langs := cfg.DockerExecution.GetSupportedLanguages(); len(langs) != 3 {
		t.Errorf("expected 3 supported languages, got %v", langs)
	}
	rt := cfg.DockerExecution.LanguageRuntimes["python"]
	rt.Enabled = false
	cfg.DockerExecution.LanguageRuntimes["python"] = rt
	if langs := cfg.DockerExecution.GetSupportedLanguages(); len(langs) != 2 {
		t.Errorf("expected 2 supported languages, got %v", langs)
	}
	if cfg.DockerExecution.GetLanguageRuntime("golang") == nil || cfg.DockerExecution.GetLanguageRuntime("python") != nil || cfg.DockerExecution.GetLanguageRuntime("ruby") != nil {
		t.Error("language runtime lookup returned unexpected results")
	}
}

func TestMCPServerCfgIsEnabled(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		label string
		cfg   MCPServerCfg
		want  bool
	}{
		{"unset", MCPServerCfg{}, true},
		{"explicit true", MCPServerCfg{Enabled: &yes}, true},
		{"explicit false", MCPServerCfg{Enabled: &no}, false},
	}
	for _, tc := range cases {
		if got := tc.cfg.IsEnabled(); got != tc.want {
			t.Errorf("%s: expected %v, got %v", tc.label, tc.want, got)
		}
	}
}

func TestMCPServerCfgEnabledRoundTrip(t *testing.T) {
	var cfg MCPServerCfg
	if err := json.Unmarshal([]byte(`{"transport":"stdio","command":"npx"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Enabled != nil {
		t.Errorf("expected Enabled to stay unset, got %v", *cfg.Enabled)
	}
	out, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "enabled") {
		t.Errorf("an unset Enabled was written to disk: %s", out)
	}
	if err := json.Unmarshal([]byte(`{"transport":"stdio","command":"npx","enabled":false}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.IsEnabled() {
		t.Error("expected an explicit false to disable the server")
	}
}
