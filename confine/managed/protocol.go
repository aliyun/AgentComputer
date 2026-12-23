// Package managed defines the private, versioned service/owner wire protocol.
// It is pure Go and does not start processes or allocate execution resources.
package managed

import (
	"bytes"
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/aliyun/AgentComputer/confine/network/policy"
)

const (
	ProtocolVersion         = 1
	MaxSpecBytes            = 512 * 1024
	MaxFrameBytes           = 64 * 1024
	HeartbeatSeconds        = 1
	HeartbeatTimeoutSeconds = 5
	StartupTimeoutSeconds   = 15
	CleanupTimeoutSeconds   = 10
)

type Filesystem struct {
	ReadOnly  []string `json:"readOnly"`
	ReadWrite []string `json:"readWrite"`
	Hidden    []string `json:"hidden"`
}

type Network struct {
	Mode   string          `json:"mode"`
	Policy json.RawMessage `json:"policy,omitempty"`
}

type EffectiveSpec struct {
	Type       string     `json:"type"`
	Filesystem Filesystem `json:"filesystem"`
	Network    Network    `json:"network"`
}

type Workload struct {
	Argv []string          `json:"argv"`
	Cwd  string            `json:"cwd"`
	Env  map[string]string `json:"env"`
}

type Spec struct {
	ProtocolVersion        int           `json:"protocolVersion"`
	ExecutionID            string        `json:"executionId"`
	Backend                string        `json:"backend"`
	EffectiveSpec          EffectiveSpec `json:"effectiveSpec"`
	Workdir                string        `json:"workdir"`
	StagingDir             string        `json:"stagingDir"`
	ControlDir             string        `json:"controlDir"`
	BwrapPath              string        `json:"bwrapPath"`
	ExecutionTimeoutMillis int64         `json:"executionTimeoutMillis"`
	Workload               Workload      `json:"workload"`
	// Zero/omitted means pin the corresponding absolute path in the owner.
	// If supplied, all three must be supplied as inherited FDs 4, 5, and 6.
	WorkdirFD    int `json:"workdirFD,omitempty"`
	StagingFD    int `json:"stagingFD,omitempty"`
	ControlDirFD int `json:"controlDirFD,omitempty"`
	// Journal management roots are guards, never workload mounts. Standalone
	// owners may omit this group; services supply all four with inherited FDs 7/8.
	StateDir     string `json:"stateDir,omitempty"`
	RuntimeDir   string `json:"runtimeDir,omitempty"`
	StateDirFD   int    `json:"stateDirFD,omitempty"`
	RuntimeDirFD int    `json:"runtimeDirFD,omitempty"`
}

type Message struct {
	Type              string  `json:"type"`
	ProtocolVersion   int     `json:"protocolVersion"`
	ExecutionID       string  `json:"executionId"`
	Started           *bool   `json:"started"`
	ExitCode          *int    `json:"exitCode"`
	TerminationReason string  `json:"terminationReason"`
	ErrorCode         *string `json:"errorCode"`
	CleanupComplete   bool    `json:"cleanupComplete"`
}

var invalidSpec = errors.New("managed_spec_invalid")
var invalidMessage = errors.New("control_protocol_invalid")
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var errorCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func validString(s string, max int, empty bool) bool {
	return (empty || s != "") && len(s) <= max && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func validPath(s string) bool { return validString(s, 4096, false) && strings.HasPrefix(s, "/") }

// ValidateEnv rejects engine-managed names without expanding any values.
func ValidateEnv(env map[string]string) error {
	if env == nil || len(env) > 64 {
		return invalidSpec
	}
	total := 0
	for name, value := range env {
		if len(name) > 128 || !envName.MatchString(name) || !validString(value, 8192, true) {
			return invalidSpec
		}
		switch name {
		case "PATH", "HOME", "PWD", "TMPDIR", "GOTMPDIR", "GOCACHE", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy", "ENV", "BASH_ENV":
			return invalidSpec
		}
		if strings.HasPrefix(name, "LD_") || strings.HasPrefix(name, "DYLD_") {
			return invalidSpec
		}
		total += len(name) + len(value) + 2
	}
	if total > 32768 {
		return invalidSpec
	}
	return nil
}

func object(data []byte, allowed, required []string) (map[string]json.RawMessage, error) {
	fields, err := policy.StrictObjectLimit(data, allowed, MaxSpecBytes)
	if err != nil {
		return nil, invalidSpec
	}
	for _, name := range required {
		raw, ok := fields[name]
		if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil, invalidSpec
		}
	}
	return fields, nil
}

func ParseEffectiveSpec(data []byte) (EffectiveSpec, error) {
	var spec EffectiveSpec
	fields, err := object(data, []string{"type", "filesystem", "network"}, []string{"type", "filesystem", "network"})
	if err != nil {
		return spec, invalidSpec
	}
	if _, err = object(fields["filesystem"], []string{"readOnly", "readWrite", "hidden"}, []string{"readOnly", "readWrite", "hidden"}); err != nil {
		return spec, invalidSpec
	}
	netFields, err := object(fields["network"], []string{"mode", "policy"}, []string{"mode"})
	if err != nil || json.Unmarshal(data, &spec) != nil || spec.Type != "local-restricted" {
		return spec, invalidSpec
	}
	seen := map[string]bool{}
	for _, list := range [][]string{spec.Filesystem.ReadOnly, spec.Filesystem.ReadWrite, spec.Filesystem.Hidden} {
		if list == nil || len(list) > 256 {
			return spec, invalidSpec
		}
		for _, p := range list {
			if !validPath(p) || seen[path.Clean(p)] {
				return spec, invalidSpec
			}
			seen[path.Clean(p)] = true
		}
	}
	switch spec.Network.Mode {
	case "unshare", "share":
		if _, ok := netFields["policy"]; ok {
			return spec, invalidSpec
		}
	case "restricted":
		if _, err := policy.Parse(spec.Network.Policy); err != nil {
			return spec, invalidSpec
		}
	default:
		return spec, invalidSpec
	}
	return spec, nil
}

// ParseSpec requires the complete effective wire shape; there is no defaults
// merge, type coercion, unknown-field tolerance, or null-as-omission here.
func ParseSpec(data []byte) (Spec, error) {
	var spec Spec
	required := []string{"protocolVersion", "executionId", "backend", "effectiveSpec", "workdir", "stagingDir", "controlDir", "bwrapPath", "executionTimeoutMillis", "workload"}
	managementFields := []string{"stateDir", "runtimeDir", "stateDirFD", "runtimeDirFD"}
	allowed := append(append([]string(nil), required...), "workdirFD", "stagingFD", "controlDirFD")
	allowed = append(allowed, managementFields...)
	fields, err := object(data, allowed, required)
	if err != nil {
		return spec, invalidSpec
	}
	managementCount := 0
	for _, name := range managementFields {
		if raw, ok := fields[name]; ok {
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return spec, invalidSpec
			}
			managementCount++
		}
	}
	if managementCount != 0 && managementCount != len(managementFields) {
		return spec, invalidSpec
	}
	workloadFields, err := object(fields["workload"], []string{"argv", "cwd", "env"}, []string{"argv", "cwd", "env"})
	if err != nil {
		return spec, invalidSpec
	}
	var envFields map[string]json.RawMessage
	if json.Unmarshal(workloadFields["env"], &envFields) != nil || envFields == nil {
		return spec, invalidSpec
	}
	for _, raw := range envFields {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return spec, invalidSpec
		}
	}
	var args []json.RawMessage
	if json.Unmarshal(workloadFields["argv"], &args) != nil {
		return spec, invalidSpec
	}
	for _, raw := range args {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return spec, invalidSpec
		}
	}
	if json.Unmarshal(data, &spec) != nil {
		return spec, invalidSpec
	}
	effective, err := ParseEffectiveSpec(fields["effectiveSpec"])
	if err != nil {
		return spec, invalidSpec
	}
	spec.EffectiveSpec = effective
	if spec.ProtocolVersion != 1 || spec.Backend != "local-restricted" || !validString(spec.ExecutionID, 128, false) || spec.ExecutionTimeoutMillis <= 0 || spec.ExecutionTimeoutMillis > 600000 {
		return spec, invalidSpec
	}
	for _, p := range []string{spec.Workdir, spec.StagingDir, spec.ControlDir, spec.BwrapPath, spec.Workload.Cwd} {
		if !validPath(p) {
			return spec, invalidSpec
		}
	}
	if (spec.WorkdirFD != 0 || spec.StagingFD != 0 || spec.ControlDirFD != 0) && (spec.WorkdirFD != 4 || spec.StagingFD != 5 || spec.ControlDirFD != 6) {
		return spec, invalidSpec
	}
	for _, name := range []string{"workdirFD", "stagingFD", "controlDirFD"} {
		if raw, ok := fields[name]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return spec, invalidSpec
		}
	}
	if managementCount != 0 && (!validPath(spec.StateDir) || !validPath(spec.RuntimeDir) || spec.StateDirFD != 7 || spec.RuntimeDirFD != 8) {
		return spec, invalidSpec
	}
	if len(spec.Workload.Argv) == 0 || len(spec.Workload.Argv) > 256 || !validPath(spec.Workload.Argv[0]) {
		return spec, invalidSpec
	}
	total := 0
	for _, arg := range spec.Workload.Argv {
		if !validString(arg, 256*1024, true) {
			return spec, invalidSpec
		}
		total += len(arg) + 1
	}
	if total > 256*1024 || ValidateEnv(spec.Workload.Env) != nil {
		return spec, invalidSpec
	}
	return spec, nil
}

func NewMessage(kind, id string) Message {
	return Message{Type: kind, ProtocolVersion: ProtocolVersion, ExecutionID: id}
}

// ParseMessage accepts minimal non-final frames, but final nullable facts must
// be explicit. Direction and sequencing are enforced by the channel's owner.
func ParseMessage(data []byte) (Message, error) {
	var msg Message
	// The newline delimiter is part of the transport's 64KiB frame budget.
	if len(data)+1 > MaxFrameBytes {
		return msg, invalidMessage
	}
	fields, err := policy.StrictObject(data, []string{"type", "protocolVersion", "executionId", "started", "exitCode", "terminationReason", "errorCode", "cleanupComplete"})
	if err != nil || json.Unmarshal(data, &msg) != nil || msg.ProtocolVersion != 1 || !validString(msg.ExecutionID, 128, false) {
		return msg, invalidMessage
	}
	for _, name := range []string{"type", "protocolVersion", "executionId"} {
		if bytes.Equal(fields[name], []byte("null")) {
			return msg, invalidMessage
		}
	}
	for _, name := range []string{"terminationReason", "cleanupComplete"} {
		if raw, ok := fields[name]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return msg, invalidMessage
		}
	}
	switch msg.Type {
	case "ready", "start", "heartbeat":
	case "started":
		if msg.Started == nil || !*msg.Started {
			return msg, invalidMessage
		}
	case "cancel":
		if msg.TerminationReason != "execution_timeout" && msg.TerminationReason != "client_disconnected" && msg.TerminationReason != "server_shutdown" {
			return msg, invalidMessage
		}
	case "exited":
		if msg.Started == nil || !*msg.Started || msg.ExitCode == nil || *msg.ExitCode < 0 || *msg.ExitCode > 255 || msg.CleanupComplete || msg.ErrorCode != nil {
			return msg, invalidMessage
		}
		switch msg.TerminationReason {
		case "natural_exit", "execution_timeout", "client_disconnected", "server_shutdown", "engine_failure":
		default:
			return msg, invalidMessage
		}
	case "finished":
		for _, name := range []string{"started", "exitCode", "terminationReason", "errorCode", "cleanupComplete"} {
			if _, ok := fields[name]; !ok {
				return msg, invalidMessage
			}
		}
		if bytes.Equal(fields["cleanupComplete"], []byte("null")) || bytes.Equal(fields["terminationReason"], []byte("null")) {
			return msg, invalidMessage
		}
		switch msg.TerminationReason {
		case "natural_exit", "execution_timeout", "client_disconnected", "server_shutdown", "setup_failed", "engine_failure":
		default:
			return msg, invalidMessage
		}
		if msg.Started != nil && !*msg.Started && msg.ExitCode != nil {
			return msg, invalidMessage
		}
		if msg.ExitCode != nil && (msg.Started == nil || !*msg.Started || *msg.ExitCode < 0 || *msg.ExitCode > 255) {
			return msg, invalidMessage
		}
		if msg.TerminationReason == "natural_exit" && (msg.Started == nil || !*msg.Started || msg.ExitCode == nil) {
			return msg, invalidMessage
		}
		if msg.TerminationReason == "setup_failed" && (msg.Started == nil || *msg.Started || msg.ErrorCode == nil) {
			return msg, invalidMessage
		}
		if (msg.Started == nil || msg.TerminationReason == "engine_failure") && msg.ErrorCode == nil {
			return msg, invalidMessage
		}
		if !msg.CleanupComplete && (msg.ErrorCode == nil || *msg.ErrorCode != "cleanup_incomplete") {
			return msg, invalidMessage
		}
		if msg.CleanupComplete && msg.ErrorCode != nil && *msg.ErrorCode == "cleanup_incomplete" {
			return msg, invalidMessage
		}
	default:
		return msg, invalidMessage
	}
	if msg.ErrorCode != nil && !errorCode.MatchString(*msg.ErrorCode) {
		return msg, invalidMessage
	}
	return msg, nil
}
