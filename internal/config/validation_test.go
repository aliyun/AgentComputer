package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func requireValidationField(t *testing.T, err error, field string) {
	t.Helper()
	var validation *ValidationError
	if !errors.As(err, &validation) || validation.Field != field || validation.Message == "" {
		t.Fatalf("want typed validation for %s, got %v", field, err)
	}
}

func TestComputerSemanticValidationIndependentOfExecutionMode(t *testing.T) {
	const private = "PRIVATE_VALIDATION_FIXTURE"
	cases := []struct {
		name, field string
		change      func(*DockerExecConfig)
	}{
		{"empty image", "image", func(c *DockerExecConfig) { c.Image = "" }},
		{"whitespace image", "image", func(c *DockerExecConfig) { c.Image = " \t" }},
		{"malformed image", "image", func(c *DockerExecConfig) { c.Image = "bad image:" + private }},
		{"image NUL", "image", func(c *DockerExecConfig) { c.Image = "image\x00" + private }},
		{"memory negative", "memory", func(c *DockerExecConfig) { c.Memory = "-1g" }},
		{"memory prefix", "memory", func(c *DockerExecConfig) { c.Memory = "12" + private }},
		{"memory fractional", "memory", func(c *DockerExecConfig) { c.Memory = "1.5g" }},
		{"memory zero percentage", "memory", func(c *DockerExecConfig) { c.Memory = "0%" }},
		{"memory negative percentage", "memory", func(c *DockerExecConfig) { c.Memory = "-50%" }},
		{"memory excessive percentage", "memory", func(c *DockerExecConfig) { c.Memory = "100.01%" }},
		{"memory percentage exponent", "memory", func(c *DockerExecConfig) { c.Memory = "1e1%" }},
		{"memory percentage whitespace", "memory", func(c *DockerExecConfig) { c.Memory = "50 %" }},
		{"memory NaN percentage", "memory", func(c *DockerExecConfig) { c.Memory = "NaN%" }},
		{"memory suffix", "memory", func(c *DockerExecConfig) { c.Memory = "1gb" }},
		{"memory integer overflow", "memory", func(c *DockerExecConfig) { c.Memory = "9223372036854775808" }},
		{"memory multiplication overflow", "memory", func(c *DockerExecConfig) { c.Memory = "8589934592g" }},
		{"cpu negative", "cpus", func(c *DockerExecConfig) { c.CPUs = "-0.5" }},
		{"cpu prefix", "cpus", func(c *DockerExecConfig) { c.CPUs = "1" + private }},
		{"cpu NaN", "cpus", func(c *DockerExecConfig) { c.CPUs = "NaN" }},
		{"cpu infinity", "cpus", func(c *DockerExecConfig) { c.CPUs = "+Inf" }},
		{"cpu overflow", "cpus", func(c *DockerExecConfig) { c.CPUs = "9223372036.854776" }},
		{"cpu parse overflow", "cpus", func(c *DockerExecConfig) { c.CPUs = "1e1000" }},
		{"working directory relative", "working_dir", func(c *DockerExecConfig) { c.WorkingDir = private }},
		{"working directory NUL", "working_dir", func(c *DockerExecConfig) { c.WorkingDir = "/" + private + "\x00" }},
		{"env empty key", "env", func(c *DockerExecConfig) { c.Env = map[string]string{"": private} }},
		{"env blank key", "env", func(c *DockerExecConfig) { c.Env = map[string]string{" \t": private} }},
		{"env equals key", "env", func(c *DockerExecConfig) { c.Env = map[string]string{private + "=KEY": private} }},
		{"env NUL key", "env", func(c *DockerExecConfig) { c.Env = map[string]string{private + "\x00": private} }},
		{"env NUL value", "env", func(c *DockerExecConfig) { c.Env = map[string]string{private: private + "\x00"} }},
		{"volume relative source", "volumes", func(c *DockerExecConfig) { c.Volumes[0].HostPath = private }},
		{"volume source colon", "volumes", func(c *DockerExecConfig) { c.Volumes[0].HostPath = "/" + private + ":ro" }},
		{"volume source NUL", "volumes", func(c *DockerExecConfig) { c.Volumes[0].HostPath = "/" + private + "\x00" }},
		{"volume relative destination", "volumes", func(c *DockerExecConfig) { c.Volumes[0].ContainerPath = private }},
		{"volume destination colon", "volumes", func(c *DockerExecConfig) { c.Volumes[0].ContainerPath = "/" + private + ":ro" }},
		{"volume destination NUL", "volumes", func(c *DockerExecConfig) { c.Volumes[0].ContainerPath = "/" + private + "\x00" }},
		{"volume root destination", "volumes", func(c *DockerExecConfig) { c.Volumes[0].ContainerPath = "/work/.." }},
		{"volume cleaned duplicate", "volumes", func(c *DockerExecConfig) {
			c.Volumes = []VolumeMountConfig{{HostPath: "/workspace", ContainerPath: "/work"}, {HostPath: "/workspace", ContainerPath: "/other/../work/"}}
		}},
	}
	for _, mode := range []string{ExecModeLocal, ExecModeLocalRestricted, ExecModeDocker} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				cfg := DefaultConfig()
				cfg.Mode = mode
				tc.change(&cfg.DockerExecution)
				err := Validate(cfg)
				requireValidationField(t, err, "docker_execution."+tc.field)
				if strings.Contains(err.Error(), private) {
					t.Fatal("validation disclosed a submitted value or environment key")
				}
				// Legacy imports and complete settings encoding use the same validator.
				body, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				_, err = Parse(body)
				requireValidationField(t, err, "docker_execution."+tc.field)
				_, err = EncodeBusinessSnapshot(cfg)
				requireValidationField(t, err, "docker_execution."+tc.field)
			})
		}
	}
}

func TestOfficialComputerProtectsRuntimeEnvironmentAndMounts(t *testing.T) {
	cfg := snapshotFixture(t)
	for _, name := range []string{"HOME", "XDG_RUNTIME_DIR", "API_TOKEN", "PATH", "BASH_ENV", "LD_PRELOAD"} {
		cfg.DockerExecution.Env = map[string]string{name: "TEST_SECRET_VALUE"}
		err := Validate(cfg)
		requireValidationField(t, err, "docker_execution.env")
		if strings.Contains(err.Error(), "TEST_SECRET_VALUE") || strings.Contains(err.Error(), name) {
			t.Fatal("validation exposed a submitted environment value")
		}
	}
	cfg.DockerExecution.Env = map[string]string{"PROJECT_SETTING": "allowed"}
	for _, target := range []string{"/run", "/run/custom/../agentcomputer-secrets/api-token", "/run/desktop/xdg", "/home/agentcomputer/.config", "/tmp", "/etc/desktop"} {
		cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: "/workspace", ContainerPath: target}}
		requireValidationField(t, Validate(cfg), "docker_execution.volumes")
	}
	cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: "/workspace", ContainerPath: computerWorkingDir}}
	if err := Validate(cfg); err != nil {
		t.Fatalf("allowed workspace settings rejected: %v", err)
	}
}

func TestComputerValidationPreservesLegacyResourcesAndDefaults(t *testing.T) {
	for _, memory := range []string{"", "0", "0g", "+64k", "1024M", "2G", "1073741824", fmt.Sprint(math.MaxInt64), "8589934591g", "50%", "0.1%", "12.5%", "100%"} {
		for _, cpus := range []string{"", "0", "0.0", "0.5", "1.50", "15e-1", "1e-10", "9223372036"} {
			cfg := DefaultConfig()
			cfg.DockerExecution.Memory, cfg.DockerExecution.CPUs, cfg.DockerExecution.WorkingDir = memory, cpus, ""
			cfg.DockerExecution.Volumes = []VolumeMountConfig{
				{HostPath: "/workspace/./", ContainerPath: "/work/./"},
				{HostPath: "/workspace/./", ContainerPath: "/reference", ReadOnly: true},
			}
			cfg.DockerExecution.Env = map[string]string{"EMPTY": "", "TEXT": "arbitrary=unicode文本"}
			before := cfg.Clone()
			if err := Validate(cfg); err != nil {
				t.Fatalf("legacy resources %q/%q rejected: %v", memory, cpus, err)
			}
			if !reflect.DeepEqual(cfg, before) {
				t.Fatal("validation normalized the saved configuration")
			}
		}
	}
	for _, image := range []string{"alpine", "registry.example.com:5000/team/image:v1", strings.Repeat("a", 64), "alpine@sha256:" + strings.Repeat("a", 64)} {
		cfg := DefaultConfig()
		cfg.DockerExecution.Image = image
		if err := Validate(cfg); err != nil {
			t.Fatalf("valid image reference rejected: %v", err)
		}
	}
	if _, err := Parse([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
}

func TestComputerVolumeRejectsMalformedResolvedHostPath(t *testing.T) {
	const private = "PRIVATE_BIND_PATH"
	root := t.TempDir()
	target, alias := filepath.Join(root, private+":ro"), filepath.Join(root, "alias")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: alias, ContainerPath: "/work"}}
	err := Validate(cfg)
	requireValidationField(t, err, "docker_execution.volumes")
	if strings.Contains(err.Error(), private) {
		t.Fatal("validation disclosed a resolved host path")
	}
}

func TestMCPDurationSemanticValidation(t *testing.T) {
	for _, field := range []string{"call_timeout", "init_timeout", "health_interval"} {
		for _, value := range []string{"", "1ns", "1.5s", "1h30m", "2562047h47m16.854775807s", "0", "0s", "0ns", "-1s", " ", "30", "nonsense", "1sPRIVATE", "2562047h47m16.854775808s"} {
			t.Run(field+"/"+value, func(t *testing.T) {
				for _, transport := range []string{"stdio", "streamable-http"} {
					for _, disabled := range []bool{false, true} {
						server := MCPServerCfg{Transport: transport, Command: "server"}
						if transport == "streamable-http" {
							server.Command, server.URL = "", "https://example.com/mcp"
						}
						if disabled {
							enabled := false
							server.Enabled, server.Modes = &enabled, MCPModes{}
						}
						switch field {
						case "call_timeout":
							server.CallTimeout = value
						case "init_timeout":
							server.InitTimeout = value
						case "health_interval":
							server.HealthInterval = value
						}
						cfg := DefaultConfig()
						cfg.MCPServers = map[string]MCPServerCfg{"server": server}
						err := Validate(cfg)
						valid := value == "" || value == "1ns" || value == "1.5s" || value == "1h30m" || value == "2562047h47m16.854775807s" ||
							field == "health_interval" && (value == "0" || value == "0s" || value == "0ns")
						if valid {
							if err != nil {
								t.Fatalf("valid duration rejected: %v", err)
							}
						} else {
							requireValidationField(t, err, "mcpServers.server."+field)
							if strings.Contains(err.Error(), "PRIVATE") {
								t.Fatal("duration parser echoed submitted data")
							}
						}
					}
				}
			})
		}
	}
}

func TestUploadSizeAndExistingValidationFields(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, size := range []int64{-1, math.MinInt64, 0, 1, math.MaxInt64} {
			cfg := DefaultConfig()
			cfg.Filesystem.Enabled, cfg.Filesystem.MaxUploadSize = enabled, size
			err := Validate(cfg)
			if size < 0 {
				requireValidationField(t, err, "filesystem.max_upload_size")
			} else if err != nil {
				t.Fatalf("valid upload limit rejected: %v", err)
			}
		}
	}
	for _, tc := range []struct {
		field  string
		change func(*Config)
	}{
		{"auth.admin_origin", func(c *Config) { c.Auth.AdminOrigin = "https://user:PRIVATE@example.com" }},
		{"docker_execution.idle_timeout", func(c *Config) { c.DockerExecution.IdleTimeout = "" }},
		{"docker_execution.idle_timeout", func(c *Config) { c.DockerExecution.IdleTimeout = "59s" }},
		{"docker_execution.ports", func(c *Config) { c.DockerExecution.Ports = []string{"PRIVATE"} }},
		{"mode", func(c *Config) { c.Mode = "PRIVATE" }},
		{"transport", func(c *Config) { c.Transport = "PRIVATE" }},
		{"restricted_execution.network", func(c *Config) { c.RestrictedExecution.Network = "PRIVATE" }},
		{"filesystem.allowed_directories", func(c *Config) { c.Filesystem.AllowedDirectories = []string{filepath.Dir(c.Storage.DatabasePath)} }},
		{"docker_execution.volumes", func(c *Config) { c.DockerExecution.Volumes[0].HostPath = filepath.Dir(c.Storage.DatabasePath) }},
		{"log_file", func(c *Config) { c.LogFile = c.Secrets.KeyPath }},
		{"audit_log_file", func(c *Config) { c.AuditLogFile = c.Auth.TokenPath }},
		{"mcpServers.server.bearer_token_file", func(c *Config) {
			c.MCPServers = map[string]MCPServerCfg{"server": {Transport: "streamable-http", URL: "https://example.com/mcp", BearerTokenFile: c.Secrets.KeyPath}}
		}},
		{"mcpServers.server.url", func(c *Config) {
			c.MCPServers = map[string]MCPServerCfg{"server": {Transport: "streamable-http", URL: "http://127.0.0.1:18931/mcp", BearerTokenFile: filepath.Join(c.DockerExecution.StateDir, "api-token")}}
		}},
		{"mcpServers.server.bearer_token_file", func(c *Config) {
			c.Mode = ExecModeDocker
			c.MCPServers = map[string]MCPServerCfg{"server": {Transport: "streamable-http", URL: "http://127.0.0.1:8931/mcp"}}
		}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.change(cfg)
			err := Validate(cfg)
			requireValidationField(t, err, tc.field)
			if strings.Contains(err.Error(), "PRIVATE") {
				t.Fatal("validation echoed submitted data")
			}
		})
	}
}
