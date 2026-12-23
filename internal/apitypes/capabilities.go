package apitypes

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// CapabilitiesAPIVersion is the public REST contract major version that
// GET /capabilities describes. It is not a build number.
const CapabilitiesAPIVersion = "v1"

// Feature keys required by api_version v1. A server must report every one of
// them, with an explicit false for anything it does not implement, so that a
// missing required key is a protocol violation rather than "off".
const (
	FeatureShell                 = "shell"
	FeatureCode                  = "code"
	FeatureFiles                 = "files"
	FeatureShellCwd              = "shell.cwd"
	FeatureShellEnv              = "shell.env"
	FeatureCodeCwd               = "code.cwd"
	FeatureCodeEnv               = "code.env"
	FeatureShellStructuredResult = "shell.structured_result"
	FeatureCodeStructuredResult  = "code.structured_result"
)

// requiredFeatures maps each required key to its parent, or "" for a top-level
// capability. A child may never claim more than its parent.
var requiredFeatures = map[string]string{
	FeatureShell:                 "",
	FeatureCode:                  "",
	FeatureFiles:                 "",
	FeatureShellCwd:              FeatureShell,
	FeatureShellEnv:              FeatureShell,
	FeatureCodeCwd:               FeatureCode,
	FeatureCodeEnv:               FeatureCode,
	FeatureShellStructuredResult: FeatureShell,
	FeatureCodeStructuredResult:  FeatureCode,
}

// RequiredFeatures lists the feature keys every v1 response must carry, in a
// stable order.
func RequiredFeatures() []string {
	return []string{
		FeatureShell, FeatureCode, FeatureFiles,
		FeatureShellCwd, FeatureShellEnv, FeatureCodeCwd, FeatureCodeEnv,
		FeatureShellStructuredResult, FeatureCodeStructuredResult,
	}
}

// CapabilitiesResponse is returned by GET /capabilities: an immutable snapshot
// of what this server implements and has enabled, taken at startup. It is not
// a promise that the next call succeeds.
type CapabilitiesResponse struct {
	APIVersion    string                  `json:"api_version"`
	ServerVersion string                  `json:"server_version"`
	Mode          string                  `json:"mode"`
	Features      map[string]FeatureState `json:"features"`
	Limits        CapabilityLimits        `json:"limits"`
}

// UnmarshalJSON requires every top-level key, so that a response without
// limits cannot decode to an all-null CapabilityLimits that happens to match a
// server with everything disabled.
func (c *CapabilitiesResponse) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("capabilities: %w", err)
	}
	if raw == nil {
		return fmt.Errorf("capabilities must be an object")
	}
	for _, key := range []string{"api_version", "server_version", "mode", "features", "limits"} {
		if _, ok := raw[key]; !ok {
			return fmt.Errorf("capabilities: missing %q", key)
		}
	}
	type plain CapabilitiesResponse
	var out plain
	if err := json.Unmarshal(data, &out); err != nil {
		return fmt.Errorf("capabilities: %w", err)
	}
	*c = CapabilitiesResponse(out)
	return nil
}

// FeatureState reports one capability. Supported means the full contract is
// implemented in the current mode; Enabled means it is switched on in this
// instance. Enabled implies Supported.
type FeatureState struct {
	Supported bool `json:"supported"`
	Enabled   bool `json:"enabled"`
}

// UnmarshalJSON requires both keys and JSON booleans: encoding/json cannot
// tell a missing bool from false, and false is a meaningful value here.
func (f *FeatureState) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("feature state: %w", err)
	}
	if raw == nil {
		return fmt.Errorf("feature state must be an object")
	}
	supported, err := strictBool(raw, "supported")
	if err != nil {
		return err
	}
	enabled, err := strictBool(raw, "enabled")
	if err != nil {
		return err
	}
	*f = FeatureState{Supported: supported, Enabled: enabled}
	return nil
}

func strictBool(raw map[string]json.RawMessage, key string) (bool, error) {
	value, ok := raw[key]
	if !ok {
		return false, fmt.Errorf("feature state: missing %q", key)
	}
	switch string(bytes.TrimSpace(value)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("feature state: %q must be a boolean", key)
}

// CapabilityLimits holds the effective limits of each base capability. No
// omitempty: a capability that is not enabled encodes as an explicit null.
type CapabilityLimits struct {
	Shell *ExecLimits `json:"shell"`
	Code  *ExecLimits `json:"code"`
	Files *FileLimits `json:"files"`
}

// UnmarshalJSON requires the shell, code and files keys to be present, since a
// missing key and an explicit null would otherwise both decode to nil.
func (l *CapabilityLimits) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("limits: %w", err)
	}
	if raw == nil {
		return fmt.Errorf("limits must be an object")
	}
	for _, key := range []string{"shell", "code", "files"} {
		if _, ok := raw[key]; !ok {
			return fmt.Errorf("limits: missing %q", key)
		}
	}
	// The alias drops this method, so the fields decode normally.
	type plain CapabilityLimits
	var out plain
	if err := json.Unmarshal(data, &out); err != nil {
		return fmt.Errorf("limits: %w", err)
	}
	*l = CapabilityLimits(out)
	return nil
}

// ExecLimits are the effective budgets of one exec endpoint. Timeouts are in
// whole seconds; output limits are bytes kept per stream before truncation,
// excluding the truncation notice.
type ExecLimits struct {
	DefaultTimeoutSeconds int `json:"default_timeout_seconds"`
	MaxTimeoutSeconds     int `json:"max_timeout_seconds"`
	StdoutMaxBytes        int `json:"stdout_max_bytes"`
	StderrMaxBytes        int `json:"stderr_max_bytes"`
}

// FileLimits are the effective limits of the file endpoints.
// GrepDefaultMaxResults is the default when a grep names no limit, not a cap.
type FileLimits struct {
	TextReadMaxBytes      int64       `json:"text_read_max_bytes"`
	Base64ReadMaxBytes    int64       `json:"base64_read_max_bytes"`
	ReadManyMaxPaths      int         `json:"read_many_max_paths"`
	GrepDefaultMaxResults int         `json:"grep_default_max_results"`
	GrepMaxFileBytes      int64       `json:"grep_max_file_bytes"`
	Upload                UploadLimit `json:"upload"`
}

// UploadLimit bounds the content bytes of an uploaded file part. Exactly one
// form is valid: Unlimited with a nil MaxBytes, or a positive MaxBytes.
type UploadLimit struct {
	Unlimited bool   `json:"unlimited"`
	MaxBytes  *int64 `json:"max_bytes"`
}

// UnmarshalJSON requires both keys, so a missing max_bytes cannot pass for an
// explicit null.
func (u *UploadLimit) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	if raw == nil {
		return fmt.Errorf("upload must be an object")
	}
	for _, key := range []string{"unlimited", "max_bytes"} {
		if _, ok := raw[key]; !ok {
			return fmt.Errorf("upload: missing %q", key)
		}
	}
	unlimited, err := strictBool(raw, "unlimited")
	if err != nil {
		return fmt.Errorf("upload: %q must be a boolean", "unlimited")
	}
	var maxBytes *int64
	if err := json.Unmarshal(raw["max_bytes"], &maxBytes); err != nil {
		return fmt.Errorf("upload: %q must be an integer or null", "max_bytes")
	}
	*u = UploadLimit{Unlimited: unlimited, MaxBytes: maxBytes}
	return nil
}

// Validate checks everything the JSON shape alone cannot: required strings and
// features, the implications between features, and that each limit object is
// present exactly when its capability is enabled and holds sane values. The
// server runs it on its own snapshot at startup and the client on every
// response, so both sides share one definition of a valid snapshot.
func (c *CapabilitiesResponse) Validate() error {
	if c == nil {
		return fmt.Errorf("capabilities: empty response")
	}
	switch {
	case c.APIVersion == "":
		return fmt.Errorf("capabilities: api_version is required")
	case c.APIVersion != CapabilitiesAPIVersion:
		return fmt.Errorf("capabilities: unsupported api_version %q", c.APIVersion)
	case c.ServerVersion == "":
		return fmt.Errorf("capabilities: server_version is required")
	case c.Mode == "":
		return fmt.Errorf("capabilities: mode is required")
	case c.Features == nil:
		return fmt.Errorf("capabilities: features is required")
	}

	for _, key := range RequiredFeatures() {
		state, ok := c.Features[key]
		if !ok {
			return fmt.Errorf("capabilities: missing feature %q", key)
		}
		if state.Enabled && !state.Supported {
			return fmt.Errorf("capabilities: feature %q is enabled but not supported", key)
		}
		parent := requiredFeatures[key]
		if parent == "" {
			continue
		}
		parentState := c.Features[parent]
		if state.Supported && !parentState.Supported {
			return fmt.Errorf("capabilities: feature %q is supported but %q is not", key, parent)
		}
		if state.Enabled && !parentState.Enabled {
			return fmt.Errorf("capabilities: feature %q is enabled but %q is not", key, parent)
		}
	}

	if err := checkPresence("shell", c.Features[FeatureShell].Enabled, c.Limits.Shell != nil); err != nil {
		return err
	}
	if err := checkPresence("code", c.Features[FeatureCode].Enabled, c.Limits.Code != nil); err != nil {
		return err
	}
	if err := checkPresence("files", c.Features[FeatureFiles].Enabled, c.Limits.Files != nil); err != nil {
		return err
	}
	if c.Limits.Shell != nil {
		if err := c.Limits.Shell.validate("shell"); err != nil {
			return err
		}
	}
	if c.Limits.Code != nil {
		if err := c.Limits.Code.validate("code"); err != nil {
			return err
		}
	}
	if c.Limits.Files != nil {
		if err := c.Limits.Files.validate(); err != nil {
			return err
		}
	}
	return nil
}

func checkPresence(name string, enabled, present bool) error {
	switch {
	case enabled && !present:
		return fmt.Errorf("capabilities: limits.%s is null but %s is enabled", name, name)
	case !enabled && present:
		return fmt.Errorf("capabilities: limits.%s must be null when %s is not enabled", name, name)
	}
	return nil
}

func (l *ExecLimits) validate(name string) error {
	fields := []struct {
		key   string
		value int
	}{
		{"default_timeout_seconds", l.DefaultTimeoutSeconds},
		{"max_timeout_seconds", l.MaxTimeoutSeconds},
		{"stdout_max_bytes", l.StdoutMaxBytes},
		{"stderr_max_bytes", l.StderrMaxBytes},
	}
	for _, f := range fields {
		if f.value <= 0 {
			return fmt.Errorf("capabilities: limits.%s.%s must be positive", name, f.key)
		}
	}
	if l.DefaultTimeoutSeconds > l.MaxTimeoutSeconds {
		return fmt.Errorf("capabilities: limits.%s.default_timeout_seconds exceeds max_timeout_seconds", name)
	}
	return nil
}

func (l *FileLimits) validate() error {
	fields := []struct {
		key   string
		value int64
	}{
		{"text_read_max_bytes", l.TextReadMaxBytes},
		{"base64_read_max_bytes", l.Base64ReadMaxBytes},
		{"read_many_max_paths", int64(l.ReadManyMaxPaths)},
		{"grep_default_max_results", int64(l.GrepDefaultMaxResults)},
		{"grep_max_file_bytes", l.GrepMaxFileBytes},
	}
	for _, f := range fields {
		if f.value <= 0 {
			return fmt.Errorf("capabilities: limits.files.%s must be positive", f.key)
		}
	}
	switch upload := l.Upload; {
	case upload.Unlimited && upload.MaxBytes != nil:
		return fmt.Errorf("capabilities: limits.files.upload.max_bytes must be null when unlimited")
	case !upload.Unlimited && upload.MaxBytes == nil:
		return fmt.Errorf("capabilities: limits.files.upload.max_bytes is required when not unlimited")
	case !upload.Unlimited && *upload.MaxBytes <= 0:
		return fmt.Errorf("capabilities: limits.files.upload.max_bytes must be positive")
	}
	return nil
}
