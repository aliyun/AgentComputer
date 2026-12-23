package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/fstypes"
)

// APIError is the single error shape this package reports for any failed call.
//
// The server speaks two dialects: the file endpoints answer with
// {success, message, data:{error_type, ...}} while the exec and languages
// endpoints answer with {error, error_type}, where error_type is optional.
// Callers should not have to know which endpoint they hit to read a failure,
// so both are normalized here.
type APIError struct {
	// Op is the call that failed, e.g. "POST /exec/shell".
	Op string
	// StatusCode is the HTTP status.
	StatusCode int
	// Message is the server's explanation, or the status text when it gave none.
	Message string
	// Type is the server's optional error classification, from a top-level
	// error_type or the file envelope's data. It is not limited to the fstypes
	// constants: execution can report "secret_not_found" or "secrets_unavailable".
	Type fstypes.ErrorType
	// ErrnoName is the POSIX name of the underlying syscall failure, when the
	// server identified one.
	ErrnoName string
	// Path is the path the failure concerns, for file operations.
	Path string
	// Retryable is the server's own advice that waiting may help — a full disk
	// or an exhausted descriptor table.
	Retryable bool
	// Body holds the response when it matched neither dialect, truncated.
	Body string
	// OutcomeUnknown is true for a Secrets management write receiving 5xx.
	OutcomeUnknown bool
}

func (e *APIError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d", e.Op, e.StatusCode)
	if text := http.StatusText(e.StatusCode); text != "" {
		fmt.Fprintf(&b, " %s", text)
	}
	if e.Message != "" {
		fmt.Fprintf(&b, ": %s", e.Message)
	}
	if e.ErrnoName != "" {
		fmt.Fprintf(&b, " (%s)", e.ErrnoName)
	}
	return b.String()
}

// errorEnvelope covers both server dialects at once. Data stays raw so a
// success payload, which shares the envelope, is never mistaken for error data.
type errorEnvelope struct {
	Error     string            `json:"error"`
	ErrorType fstypes.ErrorType `json:"error_type"`
	Success   bool              `json:"success"`
	Message   string            `json:"message"`
	Data      json.RawMessage   `json:"data"`
}

func (c *Client) decodeError(req request, resp *http.Response) *APIError {
	defer resp.Body.Close()

	apiErr := &APIError{
		Op:         req.method + " " + req.path,
		StatusCode: resp.StatusCode,
	}

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+1))
	if readErr != nil && len(body) == 0 && !req.sensitive {
		apiErr.Message = fmt.Sprintf("could not read error response: %v", readErr)
		return apiErr
	}
	truncated := len(body) > maxErrorBody
	if truncated {
		body = body[:maxErrorBody]
	}

	if req.sensitive {
		var env struct {
			ErrorType string `json:"error_type"`
		}
		_ = json.Unmarshal(body, &env)
		apiErr.Type = fstypes.ErrorType(safeSecretErrorType(env.ErrorType))
		apiErr.Message = "secret management request failed"
		apiErr.OutcomeUnknown = req.method != http.MethodGet && resp.StatusCode >= 500
		if apiErr.OutcomeUnknown {
			apiErr.Message += "; outcome unknown; verify before writing again"
		}
		return apiErr
	}

	var env errorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		apiErr.Body = strings.TrimSpace(string(body))
		if truncated {
			apiErr.Body += "..."
		}
		apiErr.Message = apiErr.Body
		return apiErr
	}

	apiErr.Type = env.ErrorType
	switch {
	case env.Error != "":
		apiErr.Message = env.Error
	case env.Message != "":
		apiErr.Message = env.Message
	}

	if len(env.Data) > 0 {
		var data apitypes.FileErrorData
		if err := json.Unmarshal(env.Data, &data); err == nil {
			apiErr.Type = data.ErrorType
			apiErr.ErrnoName = data.ErrnoName
			apiErr.Path = data.Path
			apiErr.Retryable = data.Retryable
		}
	}

	if apiErr.Message == "" {
		apiErr.Message = strings.TrimSpace(string(body))
	}
	return apiErr
}

// AsAPIError extracts the API error from a chain, for callers that want to
// branch on the status or the classification.
func AsAPIError(err error) (*APIError, bool) {
	var e *APIError
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// IsNotFound reports whether err is a missing path. It is the one classification
// common enough in a CLI to deserve a helper: "create it if absent" would
// otherwise be a three-line type assertion at every call site.
func IsNotFound(err error) bool {
	e, ok := AsAPIError(err)
	return ok && (e.Type == fstypes.TypeNotFound || e.StatusCode == http.StatusNotFound)
}

// IsUnauthorized reports whether err is a rejected or missing token, which the
// CLI turns into a reminder of where a token can come from.
func IsUnauthorized(err error) bool {
	e, ok := AsAPIError(err)
	return ok && e.StatusCode == http.StatusUnauthorized
}
