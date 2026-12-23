package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Makefile extracts the literal default image reference for the installer.
const defaultComputerImage = "ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop:latest"

const (
	DefaultComputerTemplateID = "alibaba_cloud_linux_4_desktop"
	DebianComputerTemplateID  = "debian_13_desktop"
	computerPlatform          = "linux/amd64"
	computerLoopback          = "127.0.0.1"
	computerNetwork           = "bridge"
	computerWorkingDir        = "/home/agentcomputer/workspace"
	computerPlaywrightMCPPort = 8931
	computerCDPPort           = 9222
	computerNoVNCPort         = 6080
)

const (
	ExecModeLocal           = "local"
	ExecModeDocker          = "docker"
	ExecModeLocalRestricted = "local-restricted"
)

type Config struct {
	Transport           string                  `json:"transport" validate:"omitempty,oneof=http"`
	Mode                string                  `json:"mode" validate:"omitempty,oneof=local docker local-restricted"`
	LogFile             string                  `json:"log_file"`
	AuditLogFile        string                  `json:"audit_log_file"`
	HTTP                HTTPConfig              `json:"http"`
	Auth                AuthConfig              `json:"auth"`
	Storage             StorageConfig           `json:"storage"`
	Secrets             SecretsConfig           `json:"secrets"`
	DockerExecution     DockerExecConfig        `json:"docker_execution"`
	RestrictedExecution RestrictedExecConfig    `json:"restricted_execution"`
	ExecutionSpecs      ExecutionSpecsConfig    `json:"execution_specs"`
	Filesystem          FilesystemConfig        `json:"filesystem"`
	MCPServers          map[string]MCPServerCfg `json:"mcpServers"`
	// DisabledTools hides tools from the MCP tools/list response and rejects
	// calls to them. Names are the ones clients see, so proxied tools use their
	// prefixed form ("playwright_browser_pdf_save"). The point is the agent's
	// context budget: every listed tool's schema is sent on every request, and a
	// single external server can contribute dozens of tools the user never
	// wants. This does not gate the REST API, which is not what agents consume.
	DisabledTools []string `json:"disabled_tools,omitempty"`
}

// MCPModes preserves the distinction between an omitted modes field (nil,
// meaning every mode) and an empty array (non-nil, meaning no mode). JSON null
// is deliberately not a third spelling for either state.
type MCPModes []string

func (m *MCPModes) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return fmt.Errorf("modes must be omitted or an array, not null")
	}
	var modes []string
	if err := json.Unmarshal(data, &modes); err != nil {
		return err
	}
	*m = modes
	return nil
}

type MCPServerCfg struct {
	Transport       string            `json:"transport"`
	URL             string            `json:"url,omitempty"`
	BearerTokenFile string            `json:"bearer_token_file,omitempty"`
	Modes           MCPModes          `json:"modes,omitempty"`
	Command         string            `json:"command,omitempty"`
	Args            []string          `json:"args,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	// Enabled turns a configured server off without deleting its entry, so its
	// connection settings survive for the next time it is wanted. Unset means
	// enabled.
	Enabled *bool `json:"enabled,omitempty"`
	// CallTimeout bounds a single proxied tool call, e.g. "120s". Empty uses
	// the default.
	CallTimeout string `json:"call_timeout,omitempty"`
	// InitTimeout bounds one connection attempt, e.g. "30s". Empty uses the
	// default.
	InitTimeout string `json:"init_timeout,omitempty"`
	// HealthInterval is how often a connected server is pinged. Empty uses the
	// default; "0s" turns pinging off.
	HealthInterval string `json:"health_interval,omitempty"`
}

// MarshalJSON keeps an explicitly empty modes array on output while still
// omitting a nil Modes value. The ordinary omitempty behavior would collapse
// both states and silently broaden an apply-nowhere server to every mode.
func (c MCPServerCfg) MarshalJSON() ([]byte, error) {
	type alias MCPServerCfg
	wire := struct {
		alias
		Modes *MCPModes `json:"modes,omitempty"`
	}{
		alias: alias(c),
	}
	if c.Modes != nil {
		modes := c.Modes
		wire.Modes = &modes
	}
	return json.Marshal(wire)
}

// IsEnabled reports whether the server should be connected. Unset means yes.
func (c MCPServerCfg) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// AppliesToMode reports whether the server applies to mode using exact mode
// names. An omitted modes field applies everywhere; an empty array nowhere.
func (c MCPServerCfg) AppliesToMode(mode string) bool {
	if c.Modes == nil {
		return true
	}
	for _, candidate := range c.Modes {
		if candidate == mode {
			return true
		}
	}
	return false
}

type HTTPConfig struct {
	Port int    `json:"port"`
	Addr string `json:"addr"`
}

type AuthConfig struct {
	Token       string `json:"-"`
	TokenPath   string `json:"token_path"`
	AdminOrigin string `json:"admin_origin"`
}

type StorageConfig struct {
	DatabasePath string `json:"database_path"`
}

type SecretsConfig struct {
	KeyPath string `json:"key_path"`
}

type ComputerTemplate struct {
	ID       string                 `json:"id"`
	Name     string                 `json:"name"`
	Image    string                 `json:"image"`
	Version  string                 `json:"version"`
	Platform string                 `json:"platform"`
	Default  bool                   `json:"default"`
	Ports    []ComputerTemplatePort `json:"ports"`
}

type ComputerTemplatePort struct {
	Service         string `json:"service"`
	Name            string `json:"name"`
	Protocol        string `json:"protocol"`
	ContainerPort   int    `json:"container_port"`
	DefaultHostPort int    `json:"default_host_port"`
	HostIP          string `json:"host_ip"`
}

// ComputerHostPorts is the entire editable port policy. The service names are
// stable, and every official template provides each service on a fixed port.
type ComputerHostPorts struct {
	PlaywrightMCP int `json:"playwright_mcp"`
	CDP           int `json:"cdp"`
	NoVNC         int `json:"novnc"`
}

func computerTemplatePorts() []ComputerTemplatePort {
	return []ComputerTemplatePort{
		{Service: "playwright_mcp", Name: "Playwright MCP", Protocol: "http", ContainerPort: computerPlaywrightMCPPort, DefaultHostPort: computerPlaywrightMCPPort, HostIP: computerLoopback},
		{Service: "cdp", Name: "CDP", Protocol: "https", ContainerPort: computerCDPPort, DefaultHostPort: computerCDPPort, HostIP: computerLoopback},
		{Service: "novnc", Name: "noVNC", Protocol: "https", ContainerPort: computerNoVNCPort, DefaultHostPort: computerNoVNCPort, HostIP: computerLoopback},
	}
}

func OfficialComputerTemplates() []ComputerTemplate {
	return []ComputerTemplate{
		{
			ID: DefaultComputerTemplateID, Name: "Alibaba Cloud Linux 4 Desktop",
			Image: defaultComputerImage, Version: "latest", Platform: computerPlatform,
			Default: true, Ports: computerTemplatePorts(),
		},
		{
			ID: DebianComputerTemplateID, Name: "Debian 13 Desktop",
			Image: "ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/debian_13_desktop:latest", Version: "latest", Platform: computerPlatform,
			Ports: computerTemplatePorts(),
		},
	}
}

// LookupComputerTemplate looks up the currently offered version by exact ID.
func LookupComputerTemplate(id string) (ComputerTemplate, bool) {
	for _, template := range OfficialComputerTemplates() {
		if template.ID == id {
			return template, true
		}
	}
	return ComputerTemplate{}, false
}

// ResolveComputerTemplate requires the configured tag to match the catalog.
func ResolveComputerTemplate(id, version string) (ComputerTemplate, error) {
	template, ok := LookupComputerTemplate(id)
	if !ok {
		return ComputerTemplate{}, invalid("docker_execution.template_id", "Select an official Computer template.")
	}
	if template.Version != version {
		return ComputerTemplate{}, invalid("docker_execution.template_version", "The selected Computer template image tag is not available.")
	}
	return template, nil
}

func DefaultComputerHostPorts() ComputerHostPorts {
	return ComputerHostPorts{PlaywrightMCP: computerPlaywrightMCPPort, CDP: computerCDPPort, NoVNC: computerNoVNCPort}
}

// Bindings validates all host port numbers and derives the full set of Docker
// mappings. Docker-facing strings are never editable settings.
func (p ComputerHostPorts) Bindings() ([]string, error) {
	host := [...]int{p.PlaywrightMCP, p.CDP, p.NoVNC}
	var bindings []string
	for i, port := range computerTemplatePorts() {
		if host[i] < 1 || host[i] > 65535 {
			return nil, invalid("docker_execution.host_ports", "Host ports must be between 1 and 65535.")
		}
		for j := range i {
			if host[i] == host[j] {
				return nil, invalid("docker_execution.host_ports", "Host ports must be distinct.")
			}
		}
		bindings = append(bindings, fmt.Sprintf("%s:%d:%d", port.HostIP, host[i], port.ContainerPort))
	}
	return bindings, nil
}

// InitializeOfficialComputer installs the default official selection and ports
// over an internal configuration, leaving its editable host policy unchanged.
func InitializeOfficialComputer(c *DockerExecConfig) error {
	template, _ := LookupComputerTemplate(DefaultComputerTemplateID)
	c.TemplateID, c.TemplateVersion = template.ID, template.Version
	c.HostPorts = DefaultComputerHostPorts()
	return c.ResolveOfficialComputer()
}

// ResolveOfficialComputer populates runtime-only fields from the official ID,
// version and host port numbers. Nothing is changed if validation fails.
func (c *DockerExecConfig) ResolveOfficialComputer() error {
	template, err := ResolveComputerTemplate(c.TemplateID, c.TemplateVersion)
	if err != nil {
		return err
	}
	ports, err := c.HostPorts.Bindings()
	if err != nil {
		return err
	}
	c.Image, c.Ports = template.Image, ports
	c.Network, c.WorkingDir = computerNetwork, computerWorkingDir
	c.AutoPull, c.LanguageRuntimes = true, nil
	return nil
}

type DockerExecConfig struct {
	TemplateID       string                     `json:"template_id,omitempty"`
	TemplateVersion  string                     `json:"template_version,omitempty"`
	HostPorts        ComputerHostPorts          `json:"host_ports"`
	Image            string                     `json:"image"`
	Volumes          []VolumeMountConfig        `json:"volumes"`
	AutoPull         bool                       `json:"auto_pull"`
	Memory           string                     `json:"memory"`
	CPUs             string                     `json:"cpus"`
	Network          string                     `json:"network"`
	IdleTimeout      string                     `json:"idle_timeout"`
	StateDir         string                     `json:"state_dir"`
	WorkingDir       string                     `json:"working_dir"`
	Ports            []string                   `json:"ports"`
	Env              map[string]string          `json:"env"`
	LanguageRuntimes map[string]LanguageRuntime `json:"language_runtimes"`
}

type LanguageRuntime struct {
	Command string   `json:"command"`
	FileExt string   `json:"file_ext"`
	RunArgs []string `json:"run_args,omitempty"`
	Enabled bool     `json:"enabled"`
}

// RestrictedExecConfig configures the local-restricted execution mode, which
// runs shell commands and code through the external confine binary: a
// bubblewrap isolation with a mandatory namespace and seccomp baseline.
type RestrictedExecConfig struct {
	BinaryPath    string   `json:"binary_path"`
	BwrapPath     string   `json:"bwrap_path,omitempty"`
	Network       string   `json:"network" validate:"omitempty,oneof=unshare share"`
	ReadonlyPaths []string `json:"readonly_paths"`
	WritablePaths []string `json:"writable_paths"`
	HiddenPaths   []string `json:"hidden_paths,omitempty"`
}

// ExecutionSpecsConfig is independent of the legacy global execution mode.
// Its directories contain private resource ownership records, never results.
// Changes take effect only after restart.
type ExecutionSpecsConfig struct {
	LocalRestricted     ExecutionSpecBackendConfig `json:"local_restricted"`
	StateDir            string                     `json:"state_dir"`
	RuntimeDir          string                     `json:"runtime_dir"`
	MaxActiveExecutions int                        `json:"max_active_executions"`
}

type ExecutionSpecBackendConfig struct {
	Enabled bool `json:"enabled"`
}

type VolumeMountConfig struct {
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
	ReadOnly      bool   `json:"readonly"`
}

type FilesystemConfig struct {
	Enabled            bool     `json:"enabled"`
	AllowedDirectories []string `json:"allowed_directories"`
	// MaxUploadSize caps a single upload in bytes. Zero means unlimited.
	MaxUploadSize int64 `json:"max_upload_size"`
}

// DefaultConfig preserves legacy JSON decoding defaults for offline migration.
// New installations must use FactoryConfig; changing these defaults can silently
// change the meaning of an imported legacy configuration.
func DefaultConfig() *Config {
	return &Config{
		Transport: "http",
		Mode:      ExecModeLocal,
		HTTP: HTTPConfig{
			Port: 8080,
			Addr: "0.0.0.0",
		},
		Auth: AuthConfig{
			TokenPath: "/etc/agentcomputer/token",
		},
		Storage: StorageConfig{DatabasePath: "/var/lib/agentcomputer/data/agentcomputer.db"},
		Secrets: SecretsConfig{KeyPath: "/etc/agentcomputer/secrets.key"},
		DockerExecution: DockerExecConfig{
			Image: defaultComputerImage,
			Volumes: []VolumeMountConfig{
				{
					HostPath:      "/home/agentcomputer/workspace",
					ContainerPath: "/home/agentcomputer/workspace",
					ReadOnly:      false,
				},
			},
			AutoPull:    true,
			Memory:      "2g",
			CPUs:        "2",
			Network:     "bridge",
			IdleTimeout: "3m",
			StateDir:    "/var/lib/agentcomputer/computer",
			WorkingDir:  "/home/agentcomputer/workspace",
			Ports: []string{
				"127.0.0.1:8931:8931",
				"127.0.0.1:9222:9222",
				"127.0.0.1:6080:6080",
			},
			Env: map[string]string{},
			LanguageRuntimes: map[string]LanguageRuntime{
				"python": {
					Command: "python3",
					FileExt: ".py",
					Enabled: true,
				},
				"javascript": {
					Command: "node",
					FileExt: ".js",
					Enabled: true,
				},
				"golang": {
					Command: "go",
					FileExt: ".go",
					RunArgs: []string{"run"},
					Enabled: true,
				},
			},
		},
		// Basic network works out of the box: the host stack is shared and the
		// resolver configuration is visible, so isolated commands resolve names.
		// share is not a security boundary; operators who need isolation set
		// unshare or a request-level restricted policy.
		RestrictedExecution: RestrictedExecConfig{
			BinaryPath:    "confine",
			Network:       "share",
			ReadonlyPaths: []string{"/usr", "/bin", "/lib", "/lib64", "/sbin", "/etc/resolv.conf"},
			WritablePaths: []string{"/home/agentcomputer/workspace"},
		},
		ExecutionSpecs: ExecutionSpecsConfig{
			StateDir:            "/var/lib/agentcomputer/execution-specs/state",
			RuntimeDir:          "/var/lib/agentcomputer/execution-specs/runtime",
			MaxActiveExecutions: 8,
		},
		Filesystem: FilesystemConfig{
			Enabled:            true,
			AllowedDirectories: []string{"/home/agentcomputer/workspace"},
			MaxUploadSize:      100 * 1024 * 1024,
		},
	}
}

// Parse preserves legacy default semantics for offline migration, not Settings decoding.
func Parse(data []byte) (*Config, error) {
	cfg := DefaultConfig()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, fmt.Errorf("config must be a JSON object")
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("config must contain exactly one JSON object")
		}
		return nil, fmt.Errorf("invalid trailing JSON: %w", err)
	}
	if err := Validate(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func Validate(cfg *Config) error {
	if cfg == nil {
		return fmt.Errorf("config must not be nil")
	}
	if err := validateTaggedFields(cfg); err != nil {
		return err
	}
	if cfg.HTTP.Port < 0 || cfg.HTTP.Port > 65535 {
		return invalid("http.port", "Enter an HTTP port between 0 and 65535.")
	}
	if err := validateAdminOrigin(cfg.Auth.AdminOrigin); err != nil {
		return err
	}
	if err := validateComputer(cfg); err != nil {
		return err
	}
	if err := validateStorage(cfg); err != nil {
		return err
	}
	if cfg.Filesystem.MaxUploadSize < 0 {
		return invalid("filesystem.max_upload_size", "Upload size must be nonnegative; zero means unlimited.")
	}
	if err := validateIdleTimeout(cfg.DockerExecution.IdleTimeout); err != nil {
		return err
	}
	if cfg.ExecutionSpecs.MaxActiveExecutions < 1 || cfg.ExecutionSpecs.MaxActiveExecutions > 128 {
		return invalid("execution_specs.max_active_executions", "Must be between 1 and 128.")
	}
	for _, item := range []struct{ field, directory string }{
		{"execution_specs.state_dir", cfg.ExecutionSpecs.StateDir},
		{"execution_specs.runtime_dir", cfg.ExecutionSpecs.RuntimeDir},
	} {
		if !filepath.IsAbs(item.directory) || filepath.Clean(item.directory) == "/" {
			return invalid(item.field, "Execution-spec directories must be absolute non-root paths.")
		}
	}
	state, runtime := filepath.Clean(cfg.ExecutionSpecs.StateDir), filepath.Clean(cfg.ExecutionSpecs.RuntimeDir)
	if state == runtime || strings.HasPrefix(state, runtime+"/") || strings.HasPrefix(runtime, state+"/") {
		return invalid("execution_specs.runtime_dir", "Execution-spec directories must not overlap.")
	}
	for name, server := range cfg.MCPServers {
		if err := validateMCPServer(name, server); err != nil {
			return err
		}
	}
	if err := validatePorts(cfg.DockerExecution.Ports, cfg.DockerExecution.Network, cfg.HTTP); err != nil {
		if cfg.DockerExecution.TemplateID != "" {
			// Official bindings have already been checked for shape and for
			// duplicates. Only the listener conflict remains possible here.
			return invalid("docker_execution.host_ports", "Host ports conflict with the Agent Computer HTTP listener.")
		}
		return err
	}
	_, err := ComputerMCPNames(cfg)
	return err
}

// ComputerMCPNames validates endpoint/token pairing and returns the definitions
// eligible for the managed Computer lifecycle in docker mode.
func ComputerMCPNames(cfg *Config) ([]string, error) {
	_, names, err := computerMCPNames(cfg, true)
	return names, err
}

// ComputerMCPAssociations returns the exact mapped endpoint and definitions that
// use it with the Computer token file, regardless of mode or enabled state.
func ComputerMCPAssociations(cfg *Config) (string, []string, error) {
	return computerMCPNames(cfg, false)
}

func computerMCPNames(cfg *Config, forRuntime bool) (string, []string, error) {
	endpoint, err := ComputerMCPEndpoint(cfg.DockerExecution.Ports)
	if err != nil {
		return "", nil, err
	}
	token := filepath.Join(cfg.DockerExecution.StateDir, "api-token")
	tokenReal, tokenErr := resolveStoragePath(token)
	tokenInfo, _ := os.Stat(token)
	var names []string
	for name, entry := range cfg.MCPServers {
		if entry.Transport != "streamable-http" {
			continue
		}
		usesToken := false
		if entry.BearerTokenFile != "" {
			path, pathErr := resolveStoragePath(entry.BearerTokenFile)
			info, _ := os.Stat(entry.BearerTokenFile)
			usesToken = filepath.Clean(entry.BearerTokenFile) == token ||
				pathErr == nil && tokenErr == nil && path == tokenReal ||
				info != nil && tokenInfo != nil && os.SameFile(info, tokenInfo)
		}
		matches := endpoint != "" && entry.URL == endpoint
		managed := cfg.IsDockerMode() && entry.AppliesToMode(ExecModeDocker)
		if forRuntime && usesToken && !matches {
			return "", nil, invalid("mcpServers."+name+".url", "Must use the matching Computer endpoint and token file.")
		}
		if forRuntime && matches && managed && !usesToken {
			return "", nil, invalid("mcpServers."+name+".bearer_token_file", "Must use the matching Computer endpoint and token file.")
		}
		if matches && usesToken && (!forRuntime || managed) {
			names = append(names, name)
		}
	}
	return endpoint, names, nil
}

func ComputerMCPEndpoint(ports []string) (string, error) {
	endpoint := ""
	for _, port := range ports {
		binding, err := parsePortBinding(port)
		if err != nil {
			return "", err
		}
		if binding.containerPort != computerPlaywrightMCPPort {
			continue
		}
		if endpoint != "" || binding.hostIP.String() != computerLoopback {
			return "", invalid("docker_execution.ports", "May publish the Computer MCP port once, on loopback only.")
		}
		endpoint = "http://" + computerLoopback + ":" + strconv.Itoa(int(binding.hostPort)) + "/mcp"
	}
	return endpoint, nil
}

// Reject rather than normalize: this value is an exact browser Origin boundary.
func validateAdminOrigin(value string) error {
	if value == "" {
		return nil
	}
	originError := invalid("auth.admin_origin", "Must be a canonical http or https origin with a valid hostname and optional port, without credentials, path, query or fragment.")
	origin, err := url.Parse(value)
	if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.Host == "" ||
		origin.User != nil || origin.Opaque != "" || origin.Path != "" || origin.RawPath != "" ||
		origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || origin.RawFragment != "" ||
		value != origin.Scheme+"://"+origin.Host {
		return originError
	}
	host := origin.Hostname()
	if host == "" || host != strings.ToLower(host) {
		return originError
	}
	if strings.HasPrefix(origin.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return originError
		}
		canonical := ip.String()
		if ip.Is4In6() {
			// Web Origins serialize mapped IPv4 as hexadecimal IPv6 groups.
			b := ip.As16()
			canonical = fmt.Sprintf("::ffff:%x:%x", uint16(b[12])<<8|uint16(b[13]), uint16(b[14])<<8|uint16(b[15]))
		}
		if host != canonical {
			return originError
		}
	} else if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil || ip.String() != host {
			return originError
		}
	} else {
		domain := strings.TrimSuffix(host, ".")
		if len(domain) == 0 || len(domain) > 253 {
			return originError
		}
		labels := strings.Split(domain, ".")
		for _, label := range labels {
			if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return originError
			}
			for _, c := range label {
				if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
					return originError
				}
			}
		}
		// Browsers interpret numeric terminal labels as IPv4, not ordinary DNS names.
		last := labels[len(labels)-1]
		numeric := true
		for _, c := range last {
			if c < '0' || c > '9' {
				numeric = false
				break
			}
		}
		if numeric || strings.HasPrefix(last, "0x") {
			return originError
		}
	}
	port := origin.Port()
	authority := host
	if strings.HasPrefix(origin.Host, "[") {
		authority = "[" + host + "]"
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != port ||
			(origin.Scheme == "http" && n == 80) || (origin.Scheme == "https" && n == 443) {
			return originError
		}
		authority += ":" + port
	}
	if origin.Host != authority {
		return originError
	}
	return nil
}

func validateIdleTimeout(value string) error {
	duration, err := time.ParseDuration(value)
	if err != nil {
		return invalid("docker_execution.idle_timeout", "Must be a valid duration.")
	}
	if duration < 0 || duration > 0 && duration < time.Minute {
		return invalid("docker_execution.idle_timeout", "Must be 0 or at least 1m.")
	}
	return nil
}

func validateMCPServer(name string, server MCPServerCfg) error {
	prefix := "mcpServers." + name + "."
	switch server.Transport {
	case "stdio":
		if strings.TrimSpace(server.Command) == "" {
			return invalid(prefix+"command", "Stdio transport requires command.")
		}
		if server.URL != "" {
			return invalid(prefix+"url", "Stdio transport forbids url.")
		}
		if server.BearerTokenFile != "" {
			return invalid(prefix+"bearer_token_file", "Stdio transport forbids bearer_token_file.")
		}
		if err := validateEnvironment(prefix+"env", server.Env); err != nil {
			return err
		}
	case "streamable-http":
		if server.Command != "" {
			return invalid(prefix+"command", "Streamable-http transport forbids command.")
		}
		if len(server.Args) != 0 {
			return invalid(prefix+"args", "Streamable-http transport forbids args.")
		}
		if len(server.Env) != 0 {
			return invalid(prefix+"env", "Streamable-http transport forbids env.")
		}
		parsed, err := url.Parse(server.URL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return invalid(prefix+"url", "Streamable-http transport requires a valid http or https URL.")
		}
		if parsed.User != nil || parsed.Fragment != "" {
			return invalid(prefix+"url", "Streamable-http URL must not contain credentials or a fragment.")
		}
		if server.BearerTokenFile != "" && !filepath.IsAbs(server.BearerTokenFile) {
			return invalid(prefix+"bearer_token_file", "Bearer token file must be an absolute path.")
		}
		if server.BearerTokenFile != "" && parsed.Scheme != "https" && !isLoopbackHost(parsed.Hostname()) {
			return invalid(prefix+"bearer_token_file", "Bearer token file requires HTTPS for non-loopback URLs.")
		}
	default:
		return invalid(prefix+"transport", "Transport must be stdio or streamable-http.")
	}

	seenModes := make(map[string]struct{}, len(server.Modes))
	for _, mode := range server.Modes {
		switch mode {
		case ExecModeDocker, ExecModeLocal, ExecModeLocalRestricted:
		default:
			return invalid(prefix+"modes", "Modes contains an invalid execution mode.")
		}
		if _, exists := seenModes[mode]; exists {
			return invalid(prefix+"modes", "Modes must not contain duplicates.")
		}
		seenModes[mode] = struct{}{}
	}
	for _, duration := range []struct {
		field, value string
		allowZero    bool
	}{
		{"call_timeout", server.CallTimeout, false},
		{"init_timeout", server.InitTimeout, false},
		{"health_interval", server.HealthInterval, true},
	} {
		if err := validateMCPDuration(prefix+duration.field, duration.value, duration.allowZero); err != nil {
			return err
		}
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type portBinding struct {
	hostIP        net.IP
	hostPort      uint16
	containerPort uint16
}

func validatePorts(ports []string, network string, httpCfg HTTPConfig) error {
	if len(ports) != 0 && (network == "none" || network == "host" || strings.HasPrefix(network, "container:")) {
		return invalid("docker_execution.ports", "Ports cannot be used with host, none or container networks.")
	}

	bindings := make([]portBinding, 0, len(ports))
	for _, value := range ports {
		binding, err := parsePortBinding(value)
		if err != nil {
			return err
		}
		for _, existing := range bindings {
			if binding.hostPort == existing.hostPort && ipsOverlap(binding.hostIP, existing.hostIP) {
				return invalid("docker_execution.ports", "Ports contains duplicate or overlapping host bindings.")
			}
		}
		if int(binding.hostPort) == httpCfg.Port && bindingConflictsWithListenAddr(binding.hostIP, httpCfg.Addr) {
			return invalid("docker_execution.ports", "Ports conflicts with the Agent Computer HTTP listener.")
		}
		bindings = append(bindings, binding)
	}
	return nil
}

func parsePortBinding(value string) (portBinding, error) {
	parts := strings.Split(value, ":")
	if len(parts) != 3 {
		return portBinding{}, invalid("docker_execution.ports", "Must use hostIPv4:hostPort:containerPort.")
	}
	hostIP := net.ParseIP(parts[0])
	if hostIP == nil || hostIP.To4() == nil {
		return portBinding{}, invalid("docker_execution.ports", "Must contain an explicit IPv4 host address.")
	}
	hostPort, err := parsePortNumber(parts[1])
	if err != nil {
		return portBinding{}, invalid("docker_execution.ports", "Host ports must be between 1 and 65535.")
	}
	containerPort, err := parsePortNumber(parts[2])
	if err != nil {
		return portBinding{}, invalid("docker_execution.ports", "Container ports must be between 1 and 65535.")
	}
	return portBinding{hostIP: hostIP.To4(), hostPort: hostPort, containerPort: containerPort}, nil
}

func parsePortNumber(value string) (uint16, error) {
	if value == "" {
		return 0, fmt.Errorf("empty port")
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return 0, fmt.Errorf("port is not decimal")
		}
	}
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port == 0 {
		return 0, fmt.Errorf("port is outside 1..65535")
	}
	return uint16(port), nil
}

func ipsOverlap(a, b net.IP) bool {
	return a.IsUnspecified() || b.IsUnspecified() || a.Equal(b)
}

func bindingConflictsWithListenAddr(bindingIP net.IP, listenAddr string) bool {
	if bindingIP.IsUnspecified() {
		return true
	}
	addr := strings.TrimSpace(strings.Trim(listenAddr, "[]"))
	if addr == "" {
		return true
	}
	if strings.EqualFold(strings.TrimSuffix(addr, "."), "localhost") {
		return bindingIP.IsLoopback()
	}
	listenIP := net.ParseIP(addr)
	if listenIP == nil {
		// Resolving a listener hostname here would add configuration-time I/O.
		// Conservatively treat an unknown address as overlapping.
		return true
	}
	if listenIP.IsUnspecified() {
		return true
	}
	listenIPv4 := listenIP.To4()
	return listenIPv4 != nil && bindingIP.Equal(listenIPv4)
}

func (c *Config) ListenAddr() string {
	return fmt.Sprintf("%s:%d", c.HTTP.Addr, c.HTTP.Port)
}

func (c *Config) IsDockerMode() bool {
	return c.Mode == ExecModeDocker
}

func (c *Config) IsLocalRestrictedMode() bool {
	return c.Mode == ExecModeLocalRestricted
}

func (c *Config) IsLocalMode() bool {
	return c.Mode == ExecModeLocal || c.Mode == ""
}

func (c *Config) ShouldEnableFilesystem() bool {
	return c.Filesystem.Enabled
}

func (e *DockerExecConfig) GetSupportedLanguages() []string {
	var languages []string
	for name, rt := range e.LanguageRuntimes {
		if rt.Enabled {
			languages = append(languages, name)
		}
	}
	return languages
}

func (e *DockerExecConfig) GetLanguageRuntime(language string) *LanguageRuntime {
	if rt, ok := e.LanguageRuntimes[language]; ok && rt.Enabled {
		return &rt
	}
	return nil
}
