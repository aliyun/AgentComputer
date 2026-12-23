package config

import (
	"errors"
	"math"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/go-playground/validator/v10"
)

// ValidationError identifies the configuration field at the validation boundary.
// Message is operator-safe: never include submitted values or underlying parser
// errors (which can contain credentials, environment values or private paths).
// Collection errors identify the editable collection, not a submitted map key.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string { return e.Field + ": " + e.Message }

func invalid(field, message string) error {
	return &ValidationError{Field: field, Message: message}
}

func validateTaggedFields(cfg *Config) error {
	v := validator.New()
	v.RegisterTagNameFunc(func(f reflect.StructField) string {
		return strings.SplitN(f.Tag.Get("json"), ",", 2)[0]
	})
	if err := v.Struct(cfg); err != nil {
		var fields validator.ValidationErrors
		if errors.As(err, &fields) && len(fields) != 0 {
			// Namespace is validator's structured field metadata, with JSON names
			// registered above. Never extract fields or values from err.Error().
			return invalid(strings.TrimPrefix(fields[0].Namespace(), "Config."), "Use a supported value for this field.")
		}
		return errors.New("config validation failed")
	}
	return nil
}

// ValidateOfficialComputer checks that a runtime config exactly matches its
// catalog entry. A resolved config cannot substitute a tag, policy or binding.
func (c DockerExecConfig) ValidateOfficialComputer() error {
	expected := c
	if err := expected.ResolveOfficialComputer(); err != nil {
		return err
	}
	for _, check := range []struct {
		field string
		valid bool
	}{
		{"image", c.Image == expected.Image},
		{"network", c.Network == expected.Network},
		{"working_dir", c.WorkingDir == expected.WorkingDir},
		{"ports", slices.Equal(c.Ports, expected.Ports)},
		{"auto_pull", c.AutoPull == expected.AutoPull},
		{"language_runtimes", c.LanguageRuntimes == nil},
	} {
		if !check.valid {
			return invalid("docker_execution."+check.field, "This field is managed by the official Computer template.")
		}
	}
	return nil
}

func validateComputer(cfg *Config) error {
	c := cfg.DockerExecution
	official := c.TemplateID != "" || c.TemplateVersion != "" || c.HostPorts != (ComputerHostPorts{})
	if official {
		if err := c.ValidateOfficialComputer(); err != nil {
			return err
		}
	} else if cfg.IsDockerMode() || c.Image != "" || c.StateDir != "" || c.Memory != "" || c.CPUs != "" ||
		c.Network != "" || c.WorkingDir != "" || c.AutoPull || len(c.Volumes) != 0 || len(c.Ports) != 0 ||
		len(c.Env) != 0 || len(c.LanguageRuntimes) != 0 {
		// The legacy parser and internal test Config values are not Settings
		// payloads. Only the official codec may read/write Settings snapshots.
		if _, err := reference.ParseAnyReference(c.Image); err != nil {
			return invalid("docker_execution.image", "Enter a valid, nonempty Docker image reference.")
		}
	}
	if !validComputerMemory(c.Memory) {
		return invalid("docker_execution.memory", "Use a percentage greater than 0 and at most 100%, or empty or a nonnegative whole byte count optionally suffixed with k, m or g.")
	}
	if !validComputerCPUs(c.CPUs) {
		return invalid("docker_execution.cpus", "Use empty or a finite nonnegative CPU count within nanocpu range.")
	}
	if c.WorkingDir != "" && (!path.IsAbs(c.WorkingDir) || strings.ContainsRune(c.WorkingDir, 0)) {
		return invalid("docker_execution.working_dir", "Use empty or an absolute container path without NUL characters.")
	}
	if err := validateEnvironment("docker_execution.env", c.Env); err != nil {
		return err
	}
	if official {
		for name := range c.Env {
			switch name {
			case "HOME", "DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS",
				"API_TOKEN", "NOVNC_PASSWORD", "NOVNC_SESSION", "PATH", "BASH_ENV", "ENV", "LD_PRELOAD", "LD_LIBRARY_PATH":
				return invalid("docker_execution.env", "The environment cannot override reserved Computer variables.")
			}
		}
	}
	seen := make(map[string]bool, len(c.Volumes))
	for _, v := range c.Volumes {
		dst := path.Clean(v.ContainerPath)
		if !validComputerMountPath(v.ContainerPath) || dst == "/" || seen[dst] {
			return invalid("docker_execution.volumes", "Volume container paths must be absolute, non-root and unique after cleaning, with neither NUL nor colon characters.")
		}
		if official {
			for _, protected := range []string{"/run/agentcomputer-secrets", "/run/desktop", "/home/agentcomputer/.config/agentcomputer-computer", "/tmp", "/etc/desktop"} {
				if dst == protected || strings.HasPrefix(dst, protected+"/") || strings.HasPrefix(protected, dst+"/") {
					return invalid("docker_execution.volumes", "Volumes cannot cover reserved Computer credential or runtime paths.")
				}
			}
		}
		seen[dst] = true
	}
	return nil
}

func validComputerMountPath(value string) bool {
	return path.IsAbs(value) && !strings.ContainsAny(value, "\x00:")
}

// Keep the accepted resource spellings aligned with the Computer policy, not
// Docker's more permissive parsers. Empty and explicit zero retain unlimited
// legacy semantics. Check overflow before multiplying memory or converting CPUs.
// MemoryPercentage accepts a finite decimal percentage, without changing the
// saved spelling. The runtime resolves it against Docker's total memory.
func MemoryPercentage(value string) (float64, bool) {
	if !strings.HasSuffix(value, "%") || len(value) < 2 {
		return 0, false
	}
	number := strings.TrimSuffix(value, "%")
	for _, ch := range number {
		if (ch < '0' || ch > '9') && ch != '.' {
			return 0, false
		}
	}
	percent, err := strconv.ParseFloat(number, 64)
	return percent, err == nil && !math.IsNaN(percent) && !math.IsInf(percent, 0) && percent > 0 && percent <= 100
}

func validComputerMemory(value string) bool {
	if value == "" {
		return true
	}
	if strings.HasSuffix(value, "%") {
		_, ok := MemoryPercentage(value)
		return ok
	}
	number, multiplier := value, int64(1)
	switch value[len(value)-1] {
	case 'k', 'K':
		number, multiplier = value[:len(value)-1], 1024
	case 'm', 'M':
		number, multiplier = value[:len(value)-1], 1024*1024
	case 'g', 'G':
		number, multiplier = value[:len(value)-1], 1024*1024*1024
	}
	n, err := strconv.ParseInt(number, 10, 64)
	return err == nil && n >= 0 && n <= math.MaxInt64/multiplier
}

func validComputerCPUs(value string) bool {
	if value == "" {
		return true
	}
	n, err := strconv.ParseFloat(value, 64)
	return err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 0 && n*1e9 < float64(math.MaxInt64)
}

func validateEnvironment(field string, env map[string]string) error {
	for name, value := range env {
		if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "=\x00") || strings.ContainsRune(value, 0) {
			return invalid(field, "Environment names must be nonempty without equals or NUL characters; values must not contain NUL characters.")
		}
	}
	return nil
}

func validateMCPDuration(field, value string, allowZero bool) error {
	if value == "" {
		return nil // Only empty uses the manager's default; whitespace is invalid.
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 || d == 0 && !allowZero {
		if allowZero {
			return invalid(field, "Use empty for the default or a valid nonnegative duration; zero disables health checks.")
		}
		return invalid(field, "Use empty for the default or a valid positive duration.")
	}
	return nil
}
