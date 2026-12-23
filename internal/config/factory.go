package config

import (
	"fmt"
	"path/filepath"
)

// InstallationContext describes an installation layout, not business overrides.
// ProgramDir contains the bundled confine/helper binaries. StateDir is the
// service state root; Computer, database and execution-specs use separate children.
// ConfigDir contains the authentication token and the independent Secrets key.
// The installer must provision private directories; this constructor does no I/O
// other than the existing configuration path validation.
type InstallationContext struct {
	ProgramDir   string
	WorkspaceDir string
	LogDir       string
	StateDir     string
	ConfigDir    string
}

// StartupLocation is trusted, read-only startup metadata. It must come from the
// installer/startup arguments, never from a Settings revision or restore payload.
type StartupLocation struct {
	DatabasePath   string
	SecretsKeyPath string
}

// Validate checks the startup paths without opening or creating either file.
func (l StartupLocation) Validate() error {
	return validateStoragePaths(&Config{
		Storage: StorageConfig{DatabasePath: l.DatabasePath},
		Secrets: SecretsConfig{KeyPath: l.SecretsKeyPath},
	})
}

// InjectStartupLocation clones a business configuration, replaces any embedded
// location, and validates the assembled runtime configuration. Neither input is
// mutated. Validate still requires both storage paths on an internal Config.
func InjectStartupLocation(cfg *Config, location StartupLocation) (*Config, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config must not be nil")
	}
	next := cfg.Clone()
	next.Storage = StorageConfig{DatabasePath: location.DatabasePath}
	next.Secrets = SecretsConfig{KeyPath: location.SecretsKeyPath}
	if err := Validate(next); err != nil {
		return nil, err
	}
	return next, nil
}

// FactoryConfig is the sole product-default constructor for explicit new
// installations (and restore-default drafts). DefaultConfig/Parse retain the
// legacy decoding defaults for offline migration and must not initialize Settings.
func FactoryConfig(layout InstallationContext) (*Config, error) {
	for _, directory := range []string{layout.ProgramDir, layout.WorkspaceDir, layout.LogDir, layout.StateDir, layout.ConfigDir} {
		if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory || directory == "/" {
			return nil, fmt.Errorf("installation directories must be clean absolute non-root paths")
		}
	}

	// Product defaults are explicit here; legacy decoding and installed snapshots
	// retain their original resource policy.
	cfg := DefaultConfig()
	if err := InitializeOfficialComputer(&cfg.DockerExecution); err != nil {
		return nil, err
	}
	cfg.Mode = ExecModeDocker
	cfg.DockerExecution.CPUs = ""
	cfg.DockerExecution.Memory = "50%"
	cfg.LogFile = filepath.Join(layout.LogDir, "agentcomputer.log")
	cfg.AuditLogFile = filepath.Join(layout.LogDir, "audit.log")
	cfg.Auth.TokenPath = filepath.Join(layout.ConfigDir, "token")
	cfg.DockerExecution.StateDir = filepath.Join(layout.StateDir, "computer")
	cfg.DockerExecution.Volumes = []VolumeMountConfig{{HostPath: layout.WorkspaceDir, ContainerPath: cfg.DockerExecution.WorkingDir}}
	cfg.RestrictedExecution.BinaryPath = filepath.Join(layout.ProgramDir, "confine")
	// Distro runtime symlinks under /usr/bin can resolve through /etc/alternatives.
	cfg.RestrictedExecution.ReadonlyPaths = append(cfg.RestrictedExecution.ReadonlyPaths, "/etc/alternatives")
	cfg.RestrictedExecution.WritablePaths = []string{layout.WorkspaceDir}
	cfg.ExecutionSpecs.StateDir = filepath.Join(layout.StateDir, "execution-specs", "state")
	cfg.ExecutionSpecs.RuntimeDir = filepath.Join(layout.StateDir, "execution-specs", "runtime")
	cfg.Filesystem.AllowedDirectories = []string{layout.WorkspaceDir, cfg.DockerExecution.StateDir}
	endpoint, err := ComputerMCPEndpoint(cfg.DockerExecution.Ports)
	if err != nil {
		return nil, err
	}
	enabled := true
	cfg.MCPServers = map[string]MCPServerCfg{
		"playwright": {
			Transport:       "streamable-http",
			URL:             endpoint,
			BearerTokenFile: filepath.Join(cfg.DockerExecution.StateDir, "api-token"),
			Modes:           MCPModes{ExecModeDocker},
			Enabled:         &enabled,
			InitTimeout:     "120s",
			CallTimeout:     "120s",
			HealthInterval:  "30s",
		},
	}
	return InjectStartupLocation(cfg, StartupLocation{
		DatabasePath:   filepath.Join(layout.StateDir, "data", "agentcomputer.db"),
		SecretsKeyPath: filepath.Join(layout.ConfigDir, "secrets.key"),
	})
}
