// Package execopts holds the per-request execution options accepted by the
// public REST exec endpoints: an optional working directory and environment
// overrides for one user process and its descendants.
//
// It is a leaf package on purpose. The executor, the restricted runner, the
// docker runner and the exec supervisor all pass these options along, and a
// shared dependency below all of them keeps them from importing one another.
// Nothing here touches the process-wide working directory or environment.
//
// The client side links it too: internal/client and agc validate options with
// the same rules before sending them. It must therefore keep depending on the
// standard library only, which internal/client/boundary_test.go enforces.
package execopts

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Contract limits for request options. Values above a limit are rejected, never
// truncated.
const (
	MaxWorkingDirBytes = 4096
	MaxEnvNameBytes    = 128
	MaxEnvValueBytes   = 8192
	MaxEnvCount        = 64
	// MaxEnvTotalBytes bounds sum(len(name)+1+len(value)+1) over all entries,
	// counting the '=' separator and the terminating NUL of each entry.
	MaxEnvTotalBytes = 32768
)

// Kind is the internal execution kind an option set is validated for. It is
// not a wire parameter.
type Kind int

const (
	Shell Kind = iota
	Code
)

// Options are the normalized per-request options. An empty WorkingDir means
// "not specified": keep the mode's default directory. A nil or empty Env adds
// no overrides; it never clears the inherited environment.
type Options struct {
	WorkingDir string
	Env        map[string]string
	Secrets    map[string]string
	// SecretSensitive survives resolution and private backend handoff. It is not
	// a user option or a value matcher; it forbids raw output in service logs.
	SecretSensitive bool
}

// Empty reports whether the options request no change at all.
func (o Options) Empty() bool {
	return o.WorkingDir == "" && len(o.Env) == 0 && len(o.Secrets) == 0
}

// InvalidArgumentError reports a rejected option. It carries only the field and
// a fixed reason, never the submitted value, so it is safe to return to the
// caller and to log.
type InvalidArgumentError struct {
	Field  string
	Reason string
}

func (e *InvalidArgumentError) Error() string {
	return "invalid " + e.Field + ": " + e.Reason
}

func invalid(field, reason string) error {
	return &InvalidArgumentError{Field: field, Reason: reason}
}

// reservedForCode lists variables owned by the code executor's staging and
// caches. Docker mode overrides them unconditionally, so accepting a request
// value would claim an override that never takes effect.
var reservedForCode = []string{"GOCACHE", "GOTMPDIR", "TMPDIR"}

// ValidateAndClone checks the options against the contract for kind and returns
// a copy that owns its Env map. Callers must not mutate options.Env while this
// runs; after it returns the copy is never shared with the caller.
func ValidateAndClone(options Options, kind Kind) (Options, error) {
	if options.WorkingDir != "" {
		if err := ValidateWorkingDir(options.WorkingDir); err != nil {
			return Options{}, err
		}
	}
	if len(options.Env)+len(options.Secrets) > MaxEnvCount {
		return Options{}, invalid("env", fmt.Sprintf("at most %d variables are allowed", MaxEnvCount))
	}
	if total := EnvBytes(options.Env); total > MaxEnvTotalBytes {
		return Options{}, invalid("env", fmt.Sprintf("total size exceeds %d bytes", MaxEnvTotalBytes))
	}
	var env map[string]string
	if len(options.Env) > 0 {
		env = make(map[string]string, len(options.Env))
	}
	for name, value := range options.Env {
		if err := validateEnvName(name, kind); err != nil {
			return Options{}, err
		}
		if !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 {
			return Options{}, invalid("env value", "must be valid UTF-8 without NUL")
		}
		if len(value) > MaxEnvValueBytes {
			return Options{}, invalid("env value", fmt.Sprintf("exceeds %d bytes", MaxEnvValueBytes))
		}
		env[name] = value
	}
	var refs map[string]string
	if len(options.Secrets) > 0 {
		refs = make(map[string]string, len(options.Secrets))
	}
	for name, ref := range options.Secrets {
		if err := validateEnvName(name, kind); err != nil {
			return Options{}, err
		}
		if _, exists := options.Env[name]; exists {
			return Options{}, invalid("secrets", "target conflicts with env")
		}
		if err := ValidateSecretName(ref); err != nil {
			return Options{}, err
		}
		refs[name] = ref
	}
	return Options{WorkingDir: options.WorkingDir, Env: env, Secrets: refs,
		SecretSensitive: options.SecretSensitive || len(refs) > 0}, nil
}

// ValidateWorkingDir checks a non-empty working directory: an absolute POSIX
// path, valid UTF-8, without NUL, within the byte limit. The path is taken
// literally: no trimming, home expansion or variable substitution.
func ValidateWorkingDir(dir string) error {
	switch {
	case dir == "":
		return invalid("cwd", "must not be empty")
	case len(dir) > MaxWorkingDirBytes:
		return invalid("cwd", fmt.Sprintf("exceeds %d bytes", MaxWorkingDirBytes))
	case !utf8.ValidString(dir) || strings.IndexByte(dir, 0) >= 0:
		return invalid("cwd", "must be valid UTF-8 without NUL")
	case !strings.HasPrefix(dir, "/"):
		return invalid("cwd", "must be an absolute path")
	}
	return nil
}

func validateEnvName(name string, kind Kind) error {
	if name == "" || len(name) > MaxEnvNameBytes {
		return invalid("env name", fmt.Sprintf("must be 1 to %d bytes", MaxEnvNameBytes))
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		letter := c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		if !letter && (i == 0 || c < '0' || c > '9') {
			return invalid("env name", "must match [A-Za-z_][A-Za-z0-9_]*")
		}
	}
	if name == "PWD" {
		return invalid("env name", "PWD is reserved; use cwd")
	}
	if kind == Code {
		for _, reserved := range reservedForCode {
			if name == reserved {
				return invalid("env name", reserved+" is reserved for code execution")
			}
		}
	}
	return nil
}

// EnvBytes is the contract size of env: name, '=', value and a NUL per entry.
func EnvBytes(env map[string]string) int {
	total := 0
	for name, value := range env {
		total += len(name) + 1 + len(value) + 1
	}
	return total
}

// EnvList renders overrides as NAME=value entries sorted by name.
func EnvList(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	list := make([]string, 0, len(names))
	for _, name := range names {
		list = append(list, name+"="+env[name])
	}
	return list
}

// MergeEnv returns a new environment: base with its duplicates resolved to the
// last value, then overrides replacing or extending it, sorted by name. Neither
// input is modified. Entries of base without '=' are kept unchanged.
func MergeEnv(base []string, overrides map[string]string) []string {
	values := make(map[string]string, len(base)+len(overrides))
	var malformed []string
	for _, entry := range base {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			malformed = append(malformed, entry)
			continue
		}
		values[name] = value
	}
	for name, value := range overrides {
		values[name] = value
	}
	merged := EnvList(values)
	if merged == nil {
		merged = []string{}
	}
	return append(merged, malformed...)
}

// WithPWD returns env with PWD set to dir when dir is non-empty, and env
// unchanged otherwise. HOME is deliberately left alone.
func WithPWD(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	result := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, "PWD=") {
			result = append(result, entry)
		}
	}
	return append(result, "PWD="+dir)
}
