package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// The persistence wire deliberately excludes Storage, Secrets and Auth.Token.
// All business fields are encoded, even false/zero/nil/empty values. Only nil
// MCP modes are omitted: null is invalid and [] must remain apply-nowhere.
// auth.token_path is retained for credential-maintenance ownership, not exposed
// as an ordinary editable setting. This is not the redacted admin API view.
type businessSnapshot struct {
	Transport           string                       `json:"transport"`
	Mode                string                       `json:"mode"`
	LogFile             string                       `json:"log_file"`
	AuditLogFile        string                       `json:"audit_log_file"`
	HTTP                HTTPConfig                   `json:"http"`
	Auth                AuthConfig                   `json:"auth"`
	DockerExecution     snapshotDocker               `json:"docker_execution"`
	RestrictedExecution snapshotRestricted           `json:"restricted_execution"`
	ExecutionSpecs      ExecutionSpecsConfig         `json:"execution_specs"`
	Filesystem          FilesystemConfig             `json:"filesystem"`
	MCPServers          map[string]snapshotMCPServer `json:"mcpServers"`
	DisabledTools       []string                     `json:"disabled_tools"`
}

// Persist only the selected release, editable host policy, and maintenance
// identity. All other Docker fields are derived or live runtime state.
type snapshotDocker struct {
	TemplateID      string              `json:"template_id"`
	TemplateVersion string              `json:"template_version"`
	HostPorts       ComputerHostPorts   `json:"host_ports"`
	Volumes         []VolumeMountConfig `json:"volumes"`
	Memory          string              `json:"memory"`
	CPUs            string              `json:"cpus"`
	IdleTimeout     string              `json:"idle_timeout"`
	StateDir        string              `json:"state_dir"`
	Env             map[string]string   `json:"env"`
}

type snapshotRestricted struct {
	BinaryPath    string   `json:"binary_path"`
	BwrapPath     string   `json:"bwrap_path"`
	Network       string   `json:"network"`
	ReadonlyPaths []string `json:"readonly_paths"`
	WritablePaths []string `json:"writable_paths"`
	HiddenPaths   []string `json:"hidden_paths"`
}

type snapshotMCPServer struct {
	Transport       string            `json:"transport"`
	URL             string            `json:"url"`
	BearerTokenFile string            `json:"bearer_token_file"`
	Modes           MCPModes          `json:"modes,omitempty"`
	Command         string            `json:"command"`
	Args            []string          `json:"args"`
	Env             map[string]string `json:"env"`
	Enabled         *bool             `json:"enabled"`
	CallTimeout     string            `json:"call_timeout"`
	InitTimeout     string            `json:"init_timeout"`
	HealthInterval  string            `json:"health_interval"`
}

func (c snapshotMCPServer) MarshalJSON() ([]byte, error) {
	type alias snapshotMCPServer
	wire := struct {
		alias
		Modes *MCPModes `json:"modes,omitempty"`
	}{alias: alias(c)}
	if c.Modes != nil {
		wire.Modes = &c.Modes
	}
	return json.Marshal(wire)
}

// EncodeBusinessSnapshot serializes a complete, validated runtime Config for
// Settings persistence. Startup location and token contents are never serialized.
// Inline business fields such as execution/MCP env are preserved, not redacted;
// Secret values must remain in the independent Secrets domain.
func EncodeBusinessSnapshot(cfg *Config) ([]byte, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config must not be nil")
	}
	if err := Validate(cfg); err != nil {
		return nil, err
	}
	c := cfg.DockerExecution
	if c.TemplateID == "" { // Validate also serves legacy in-memory callers.
		return nil, invalid("docker_execution.template_id", "Select an official Computer template.")
	}
	wire := businessSnapshot{
		Transport: cfg.Transport, Mode: cfg.Mode,
		LogFile: cfg.LogFile, AuditLogFile: cfg.AuditLogFile,
		HTTP: cfg.HTTP, Auth: cfg.Auth,
		DockerExecution: snapshotDocker{
			TemplateID: c.TemplateID, TemplateVersion: c.TemplateVersion, HostPorts: c.HostPorts,
			Volumes: c.Volumes, Memory: c.Memory, CPUs: c.CPUs, IdleTimeout: c.IdleTimeout,
			StateDir: c.StateDir, Env: c.Env,
		},
		RestrictedExecution: snapshotRestricted(cfg.RestrictedExecution),
		ExecutionSpecs:      cfg.ExecutionSpecs, Filesystem: cfg.Filesystem,
		DisabledTools: cfg.DisabledTools,
	}
	if cfg.MCPServers != nil {
		wire.MCPServers = make(map[string]snapshotMCPServer, len(cfg.MCPServers))
		for name, server := range cfg.MCPServers {
			wire.MCPServers[name] = snapshotMCPServer(server)
		}
	}
	return json.Marshal(wire)
}

// DecodeBusinessSnapshot resolves the official template and tag recorded in the snapshot. It never overlays
// factory defaults or imports previously editable Docker internals.
// Trusted startup location is injected before runtime validation.
func DecodeBusinessSnapshot(data []byte, location StartupLocation) (*Config, error) {
	var wire *businessSnapshot
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return nil, err
	}
	if wire == nil {
		return nil, fmt.Errorf("business snapshot must be a JSON object")
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("business snapshot must contain exactly one JSON object")
	}
	c := wire.DockerExecution
	cfg := &Config{
		Transport: wire.Transport, Mode: wire.Mode,
		LogFile: wire.LogFile, AuditLogFile: wire.AuditLogFile,
		HTTP: wire.HTTP, Auth: wire.Auth,
		DockerExecution: DockerExecConfig{
			TemplateID: c.TemplateID, TemplateVersion: c.TemplateVersion, HostPorts: c.HostPorts,
			Volumes: c.Volumes, Memory: c.Memory, CPUs: c.CPUs, IdleTimeout: c.IdleTimeout,
			StateDir: c.StateDir, Env: c.Env,
		},
		RestrictedExecution: RestrictedExecConfig(wire.RestrictedExecution),
		ExecutionSpecs:      wire.ExecutionSpecs, Filesystem: wire.Filesystem,
		DisabledTools: wire.DisabledTools,
	}
	if err := cfg.DockerExecution.ResolveOfficialComputer(); err != nil {
		return nil, err
	}
	if wire.MCPServers != nil {
		cfg.MCPServers = make(map[string]MCPServerCfg, len(wire.MCPServers))
		for name, server := range wire.MCPServers {
			cfg.MCPServers[name] = MCPServerCfg(server)
		}
	}
	return InjectStartupLocation(cfg, location)
}
