package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/secrets"
)

// shellRunner and codeRunner describe the minimal executor surface the HTTP
// handlers depend on, which keeps the handlers testable in isolation.
type shellRunner interface {
	RunWithOptions(ctx context.Context, command string, timeout time.Duration, options execopts.Options) (*executor.ExecResult, error)
}

type codeRunner interface {
	RunWithOptions(ctx context.Context, language, code string, timeout time.Duration, options execopts.Options) (*executor.ExecResult, error)
}

// parseExecOptions converts the raw JSON of the optional cwd and env fields into
// execution options. The handlers decode these two fields as json.RawMessage
// next to the embedded apitypes request, where the shallower fields win over
// its typed Cwd/Env: decoding straight into map[string]string would turn
// {"A":null} into {"A":""} instead of rejecting it.
//
// JSON null or an absent field means "not specified". Only type errors and an
// explicit empty cwd are rejected here; the remaining contract checks run in
// the executor, before anything is acquired or started. The returned errors
// never echo the submitted values.
func parseExecOptions(rawCwd, rawEnv json.RawMessage, rawSecrets ...json.RawMessage) (execopts.Options, error) {
	var options execopts.Options
	if raw := bytes.TrimSpace(rawCwd); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if raw[0] != '"' {
			return execopts.Options{}, &execopts.InvalidArgumentError{Field: "cwd", Reason: "expected string"}
		}
		var cwd string
		if err := json.Unmarshal(raw, &cwd); err != nil {
			return execopts.Options{}, &execopts.InvalidArgumentError{Field: "cwd", Reason: "expected string"}
		}
		if cwd == "" {
			return execopts.Options{}, &execopts.InvalidArgumentError{Field: "cwd", Reason: "must not be empty"}
		}
		options.WorkingDir = cwd
	}
	if raw := bytes.TrimSpace(rawEnv); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		var values map[string]json.RawMessage
		if raw[0] != '{' || json.Unmarshal(raw, &values) != nil {
			return execopts.Options{}, &execopts.InvalidArgumentError{Field: "env", Reason: "expected object"}
		}
		if len(values) > 0 {
			options.Env = make(map[string]string, len(values))
		}
		for name, value := range values {
			var s string
			if len(value) == 0 || value[0] != '"' || json.Unmarshal(value, &s) != nil {
				return execopts.Options{}, &execopts.InvalidArgumentError{Field: "env value", Reason: "expected string"}
			}
			options.Env[name] = s
		}
	}
	if len(rawSecrets) > 0 {
		var err error
		options.Secrets, err = execopts.ParseSecretsJSON(rawSecrets[0])
		if err != nil {
			return execopts.Options{}, err
		}
	}
	return options, nil
}

// auditOptions records only whether options were given and their size, never
// the cwd path, env names or env values.
func auditOptions(ctx context.Context, options execopts.Options) {
	audit.Update(ctx, func(e *audit.Event) {
		e.Details["cwd_provided"] = options.WorkingDir != ""
		e.Details["env_count"] = len(options.Env)
		e.Details["env_bytes"] = execopts.EnvBytes(options.Env)
		e.Details["secret_ref_count"] = len(options.Secrets)
	})
}

// rejectInvalidOptions answers 400 for an option error and reports whether it
// did. InvalidArgumentError messages carry only a field and a fixed reason.
func rejectInvalidOptions(w http.ResponseWriter, r *http.Request, err error, sensitive ...bool) bool {
	var safe *secrets.Error
	if errors.As(err, &safe) {
		WriteSecretsError(w, r, safe)
		return true
	}
	var invalid *execopts.InvalidArgumentError
	if !errors.As(err, &invalid) {
		return false
	}
	audit.Outcome(r.Context(), audit.Failure, "invalid_argument")
	if len(sensitive) > 0 && sensitive[0] {
		writeJSON(w, http.StatusBadRequest, struct {
			Error string `json:"error"`
			Type  string `json:"error_type"`
		}{invalid.Error(), "invalid_argument"})
	} else {
		writeJSON(w, http.StatusBadRequest, apitypes.ErrorResponse{Error: invalid.Error()})
	}
	return true
}

func makeShellHandler(exec shellRunner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var wire struct {
			apitypes.ShellRequest
			Cwd     json.RawMessage `json:"cwd"`
			Env     json.RawMessage `json:"env"`
			Secrets json.RawMessage `json:"secrets"`
		}
		input, err := decodeExecRequest(r, &wire, "command")
		if err != nil {
			input.auditSensitiveInput(r.Context())
			writeExecInvalidRequest(w, r, "invalid request body", input.sensitive || input.invalidSecrets)
			return
		}
		req := wire.ShellRequest
		if input.sensitive {
			input.auditSensitiveInput(r.Context())
		} else {
			audit.Input(r.Context(), req.Command)
		}
		audit.Update(r.Context(), func(e *audit.Event) {
			e.Details["timeout_seconds"] = req.Timeout
		})
		options, err := parseExecOptions(wire.Cwd, wire.Env, wire.Secrets)
		if rejectInvalidOptions(w, r, err, input.sensitive) {
			return
		}
		auditOptions(r.Context(), options)
		if req.Command == "" {
			writeExecInvalidRequest(w, r, "command is required", input.sensitive)
			return
		}

		timeout := time.Duration(req.Timeout) * time.Second
		audit.Update(r.Context(), func(e *audit.Event) { e.ExecutionMode = actualExecutionMode(exec) })
		result, err := exec.RunWithOptions(r.Context(), req.Command, timeout, options)
		if err != nil {
			if rejectInvalidOptions(w, r, err, input.sensitive) {
				return
			}
			auditExecError(r.Context(), err)
			if input.sensitive {
				WriteSecretsError(w, r, err)
			} else {
				writeJSON(w, http.StatusInternalServerError, apitypes.ErrorResponse{Error: err.Error()})
			}
			return
		}
		audit.Exec(r.Context(), result.ExitCode, actualExecutionMode(exec))

		writeJSON(w, http.StatusOK, apitypes.ExecResponse{
			Stdout:   result.Stdout,
			Stderr:   result.Stderr,
			ExitCode: result.ExitCode,
		})
	}
}

func makeCodeHandler(exec codeRunner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var wire struct {
			apitypes.CodeRequest
			Cwd     json.RawMessage `json:"cwd"`
			Env     json.RawMessage `json:"env"`
			Secrets json.RawMessage `json:"secrets"`
		}
		input, err := decodeExecRequest(r, &wire, "code")
		if err != nil {
			input.auditSensitiveInput(r.Context())
			writeExecInvalidRequest(w, r, "invalid request body", input.sensitive || input.invalidSecrets)
			return
		}
		req := wire.CodeRequest
		if input.sensitive {
			input.auditSensitiveInput(r.Context())
		} else {
			audit.Input(r.Context(), req.Code)
		}
		audit.Update(r.Context(), func(e *audit.Event) {
			e.Details["language"], e.Details["timeout_seconds"] = req.Language, req.Timeout
		})
		options, err := parseExecOptions(wire.Cwd, wire.Env, wire.Secrets)
		if rejectInvalidOptions(w, r, err, input.sensitive) {
			return
		}
		auditOptions(r.Context(), options)
		if req.Language == "" {
			writeExecInvalidRequest(w, r, "language is required", input.sensitive)
			return
		}
		if req.Code == "" {
			writeExecInvalidRequest(w, r, "code is required", input.sensitive)
			return
		}

		timeout := time.Duration(req.Timeout) * time.Second
		audit.Update(r.Context(), func(e *audit.Event) { e.ExecutionMode = actualExecutionMode(exec) })
		result, err := exec.RunWithOptions(r.Context(), req.Language, req.Code, timeout, options)
		if err != nil {
			if rejectInvalidOptions(w, r, err, input.sensitive) {
				return
			}
			auditExecError(r.Context(), err)
			if input.sensitive {
				WriteSecretsError(w, r, err)
			} else {
				writeJSON(w, http.StatusInternalServerError, apitypes.ErrorResponse{Error: err.Error()})
			}
			return
		}
		audit.Exec(r.Context(), result.ExitCode, actualExecutionMode(exec))

		writeJSON(w, http.StatusOK, apitypes.ExecResponse{
			Stdout:   result.Stdout,
			Stderr:   result.Stderr,
			ExitCode: result.ExitCode,
			Language: req.Language,
		})
	}
}

func writeExecInvalidRequest(w http.ResponseWriter, r *http.Request, message string, secretsRelated bool) {
	if secretsRelated {
		secretError(w, r, http.StatusBadRequest, "invalid_argument", message)
		return
	}
	audit.Outcome(r.Context(), audit.Failure, "invalid_argument")
	writeJSON(w, http.StatusBadRequest, apitypes.ErrorResponse{Error: message})
}

// Later null/empty fields must never erase the original request's sensitivity.
type execRequestInput struct {
	sensitive      bool
	invalidSecrets bool
	sourceBytes    *int
}

func (input execRequestInput) auditSensitiveInput(ctx context.Context) {
	if !input.sensitive && !input.invalidSecrets {
		return
	}
	audit.Update(ctx, func(e *audit.Event) {
		e.InputBytes, e.InputSHA256, e.InputPreview = input.sourceBytes, "", ""
		if input.sensitive {
			e.Details["secret_sensitive"] = true
		}
	})
}

// Capture sensitivity after invalid keys too; cwd/env retain their existing decoding.
func decodeExecRequest(r *http.Request, wire any, sourceField string) (input execRequestInput, err error) {
	fields := make(map[string]json.RawMessage)
	sourceIncomplete := false
	defer func() {
		if !sourceIncomplete {
			input.sourceBytes = execSourceBytes(fields, sourceField)
		}
	}()
	bad := errors.New("invalid request body")
	d := json.NewDecoder(r.Body)
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return input, bad
	}
	seenSecrets := false
	for d.More() {
		t, err = d.Token()
		key, ok := t.(string)
		if err != nil || !ok {
			return input, bad
		}
		// Match encoding/json's Unicode folding, including U+017F.
		isSecrets := strings.EqualFold(key, "secrets")
		if isSecrets {
			input.invalidSecrets = input.invalidSecrets || seenSecrets || key != "secrets"
			seenSecrets = true
		}
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil {
			// The value is incomplete, so it cannot reliably be called empty.
			input.sensitive = input.sensitive || isSecrets
			sourceIncomplete = strings.EqualFold(key, sourceField)
			return input, bad
		}
		if isSecrets {
			input.sensitive = input.sensitive || carriesSecretRefs(raw)
		}
		fields[key] = raw
	}
	if t, err = d.Token(); err != nil || t != json.Delim('}') {
		return input, bad
	}
	if _, err = d.Token(); err != io.EOF {
		return input, bad
	}
	if input.invalidSecrets {
		return input, bad
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return input, bad
	}
	return input, json.Unmarshal(raw, wire)
}

// Mirror map re-encoding order; null preserves strings and invalid sources have no reliable count.
func execSourceBytes(fields map[string]json.RawMessage, sourceField string) *int {
	var count *int
	var lastKey string
	for key, raw := range fields {
		if !strings.EqualFold(key, sourceField) || bytes.Equal(raw, []byte("null")) {
			continue
		}
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return nil
		}
		if count == nil || key > lastKey {
			n := len(text)
			count, lastKey = &n, key
		}
	}
	return count
}

// Malformed nonempty references are sensitive too, even when parsing fails.
func carriesSecretRefs(raw json.RawMessage) bool {
	refs, err := execopts.ParseSecretsJSON(raw)
	return err != nil || len(refs) > 0
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
