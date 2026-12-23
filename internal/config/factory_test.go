package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func shippingInstallationContext() InstallationContext {
	return InstallationContext{
		ProgramDir: "/usr/local/bin", WorkspaceDir: "/home/agentcomputer/workspace",
		LogDir: "/var/log/agentcomputer", StateDir: "/var/lib/agentcomputer", ConfigDir: "/etc/agentcomputer",
	}
}

func TestFactoryConfigProductDefaults(t *testing.T) {
	factory, err := FactoryConfig(shippingInstallationContext())
	if err != nil {
		t.Fatal(err)
	}
	if factory.Mode != ExecModeDocker || factory.Transport != "http" || factory.HTTP.Addr != "0.0.0.0" || factory.HTTP.Port != 8080 {
		t.Fatal("unexpected product mode or listener defaults")
	}
	if factory.RestrictedExecution.BinaryPath != "/usr/local/bin/confine" || factory.LogFile != "/var/log/agentcomputer/agentcomputer.log" || factory.AuditLogFile != "/var/log/agentcomputer/audit.log" {
		t.Fatal("unexpected helper or log paths")
	}
	if !slices.Contains(factory.RestrictedExecution.ReadonlyPaths, "/etc/alternatives") || slices.Contains(factory.RestrictedExecution.WritablePaths, "/etc/alternatives") {
		t.Fatal("distribution alternatives must be visible read-only")
	}
	if !reflect.DeepEqual(factory.Filesystem.AllowedDirectories, []string{"/home/agentcomputer/workspace", "/var/lib/agentcomputer/computer"}) {
		t.Fatal("product filesystem access changed")
	}
	enabled := true
	wantMCP := map[string]MCPServerCfg{"playwright": {
		Transport: "streamable-http", URL: "http://127.0.0.1:8931/mcp",
		BearerTokenFile: "/var/lib/agentcomputer/computer/api-token",
		Modes:           MCPModes{ExecModeDocker}, Enabled: &enabled,
		InitTimeout: "120s", CallTimeout: "120s", HealthInterval: "30s",
	}}
	if !reflect.DeepEqual(factory.MCPServers, wantMCP) {
		t.Fatalf("product MCP defaults changed: %+v", factory.MCPServers)
	}
	if factory.DockerExecution.CPUs != "" || factory.DockerExecution.Memory != "50%" {
		t.Fatal("new installations must use unlimited CPU and percentage memory")
	}
	legacy, err := Parse([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if legacy.DockerExecution.CPUs != "2" || legacy.DockerExecution.Memory != "2g" {
		t.Fatal("legacy resource defaults must not change")
	}
	if legacy.Mode != ExecModeLocal || legacy.LogFile != "" || legacy.AuditLogFile != "" || legacy.MCPServers != nil || len(legacy.Filesystem.AllowedDirectories) != 1 {
		t.Fatal("legacy migration semantics changed")
	}
}

func TestFactoryConfigDerivesOnlyInstallationPaths(t *testing.T) {
	root := tokenPrivateDir(t)
	layout := InstallationContext{
		ProgramDir: filepath.Join(root, "program"), WorkspaceDir: filepath.Join(root, "workspace"),
		LogDir: filepath.Join(root, "logs"), StateDir: filepath.Join(root, "state"), ConfigDir: filepath.Join(root, "config"),
	}
	cfg, err := FactoryConfig(layout)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ got, want string }{
		{cfg.LogFile, filepath.Join(layout.LogDir, "agentcomputer.log")},
		{cfg.AuditLogFile, filepath.Join(layout.LogDir, "audit.log")},
		{cfg.Auth.TokenPath, filepath.Join(layout.ConfigDir, "token")},
		{cfg.Storage.DatabasePath, filepath.Join(layout.StateDir, "data", "agentcomputer.db")},
		{cfg.Secrets.KeyPath, filepath.Join(layout.ConfigDir, "secrets.key")},
		{cfg.RestrictedExecution.BinaryPath, filepath.Join(layout.ProgramDir, "confine")},
		{cfg.DockerExecution.StateDir, filepath.Join(layout.StateDir, "computer")},
		{cfg.DockerExecution.WorkingDir, computerWorkingDir},
		{cfg.ExecutionSpecs.StateDir, filepath.Join(layout.StateDir, "execution-specs", "state")},
		{cfg.ExecutionSpecs.RuntimeDir, filepath.Join(layout.StateDir, "execution-specs", "runtime")},
		{cfg.MCPServers["playwright"].BearerTokenFile, filepath.Join(cfg.DockerExecution.StateDir, "api-token")},
	} {
		if tc.got != tc.want {
			t.Errorf("path %q, want %q", tc.got, tc.want)
		}
	}
	if cfg.DockerExecution.Volumes[0].HostPath != layout.WorkspaceDir || cfg.DockerExecution.Volumes[0].ContainerPath != computerWorkingDir || cfg.RestrictedExecution.WritablePaths[0] != layout.WorkspaceDir {
		t.Fatal("workspace paths inconsistent")
	}
	if !reflect.DeepEqual(cfg.Filesystem.AllowedDirectories, []string{layout.WorkspaceDir, cfg.DockerExecution.StateDir}) {
		t.Fatal("Computer/workspace file access changed")
	}
	if _, err := os.Stat(layout.StateDir); !os.IsNotExist(err) {
		t.Fatal("constructor created state files")
	}
	other, err := FactoryConfig(layout)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Filesystem.AllowedDirectories[0] = "changed"
	cfg.DockerExecution.Ports[0] = "changed"
	server := cfg.MCPServers["playwright"]
	*server.Enabled = false
	server.Modes[0] = ExecModeLocal
	if other.Filesystem.AllowedDirectories[0] == "changed" || other.DockerExecution.Ports[0] == "changed" || other.DockerExecution.LanguageRuntimes != nil || !other.MCPServers["playwright"].IsEnabled() || other.MCPServers["playwright"].Modes[0] != ExecModeDocker {
		t.Fatal("factory instances share mutable values")
	}
}

func TestFactoryConfigRejectsInvalidLayouts(t *testing.T) {
	for _, field := range []string{"ProgramDir", "WorkspaceDir", "LogDir", "StateDir", "ConfigDir"} {
		for _, path := range []string{"", "relative", "/", "/tmp/../layout"} {
			layout := shippingInstallationContext()
			reflect.ValueOf(&layout).Elem().FieldByName(field).SetString(path)
			if _, err := FactoryConfig(layout); err == nil {
				t.Errorf("accepted %s=%q", field, path)
			}
		}
	}
	layout := shippingInstallationContext()
	layout.WorkspaceDir = "/var/lib/agentcomputer"
	if _, err := FactoryConfig(layout); err == nil {
		t.Fatal("accepted a workspace exposing private database state")
	}
}

func TestStartupLocationInjectionIsTrustedAndImmutable(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Auth.Token = "runtime-only"
	location := StartupLocation{DatabasePath: "/custom/private/box.db", SecretsKeyPath: "/custom/keys/master.key"}
	next, err := InjectStartupLocation(cfg, location)
	if err != nil {
		t.Fatal(err)
	}
	if next.Storage.DatabasePath != location.DatabasePath || next.Secrets.KeyPath != location.SecretsKeyPath || next.Auth.Token != cfg.Auth.Token {
		t.Fatal("startup location not injected")
	}
	if cfg.Storage.DatabasePath != DefaultConfig().Storage.DatabasePath || cfg.Secrets.KeyPath != DefaultConfig().Secrets.KeyPath {
		t.Fatal("injection mutated source")
	}
	next.Filesystem.AllowedDirectories[0] = "/other"
	if cfg.Filesystem.AllowedDirectories[0] == "/other" {
		t.Fatal("injection shares mutable configuration")
	}
	for _, invalid := range []StartupLocation{{}, {DatabasePath: "relative", SecretsKeyPath: location.SecretsKeyPath}, {DatabasePath: location.DatabasePath, SecretsKeyPath: location.DatabasePath}} {
		if _, err := InjectStartupLocation(cfg, invalid); err == nil {
			t.Fatal("invalid startup metadata accepted")
		}
	}
	if _, err := InjectStartupLocation(nil, location); err == nil {
		t.Fatal("nil config accepted")
	}
	business := cfg.Clone()
	business.Storage, business.Secrets = StorageConfig{}, SecretsConfig{}
	if err := Validate(business); err == nil {
		t.Fatal("internal config validated without trusted location")
	}
	if err := Validate(nil); err == nil {
		t.Fatal("nil config validated")
	}
}
