package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"agentcomputer/internal/apitypes"
)

var secretNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,127}$`)

// ValidateSecretName never includes submitted content in its error.
func ValidateSecretName(name string) error {
	if !secretNamePattern.MatchString(name) {
		return errors.New("secret name must match [a-z][a-z0-9_-]{0,127}")
	}
	return nil
}

func ValidateSecretValue(value string) error {
	if len(value) < 1 || len(value) > 8192 || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return errors.New("secret value must be 1 to 8192 UTF-8 bytes without NUL")
	}
	return nil
}

func ValidateSecretDescription(description string) error {
	if !utf8.ValidString(description) || len(description) > 1024 {
		return errors.New("secret description must be at most 1024 UTF-8 bytes")
	}
	return nil
}

// ValidateSecretETag accepts one strong quoted tag, not a wildcard or tag list.
func ValidateSecretETag(tag string) error {
	if len(tag) < 3 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return errors.New("If-Match must be one exact strong ETag")
	}
	for _, ch := range []byte(tag[1 : len(tag)-1]) {
		if ch < 0x21 || ch == '"' || ch == 0x7f {
			return errors.New("If-Match must be one exact strong ETag")
		}
	}
	return nil
}

func safeSecretErrorType(value string) string {
	switch value {
	case "invalid_argument", "forbidden", "secret_not_found", "secret_already_exists", "secret_limit_exceeded", "secret_version_conflict", "request_too_large", "secrets_unavailable":
		return value
	}
	return ""
}

// SecretTransportError preserves the underlying transport identity without
// copying its potentially sensitive text into management error output.
// Go's existing transport cannot prove whether a write reached the server.
type SecretTransportError struct {
	Op             string
	OutcomeUnknown bool
	err            error
}

func (e *SecretTransportError) Error() string {
	if e.OutcomeUnknown {
		return e.Op + ": transport failed; outcome unknown; verify before writing again"
	}
	return e.Op + ": transport failed"
}
func (e *SecretTransportError) Unwrap() error { return e.err }

func (c *Client) CheckSecrets(ctx context.Context) error {
	return c.checkFeatures(ctx, []string{"secrets"})
}

// CreateSecret stores a value once and returns only metadata.
func (c *Client) CreateSecret(ctx context.Context, name, value, description string) (*apitypes.SecretInfo, error) {
	if err := ValidateSecretName(name); err != nil {
		return nil, err
	}
	if err := ValidateSecretValue(value); err != nil {
		return nil, err
	}
	if err := ValidateSecretDescription(description); err != nil {
		return nil, err
	}
	body := struct {
		Name        string `json:"name"`
		Value       string `json:"value"`
		Description string `json:"description"`
	}{name, value, description}
	return c.secretInfo(ctx, request{method: http.MethodPost, path: "/secrets", body: body, sensitive: true})
}

func (c *Client) ListSecrets(ctx context.Context) ([]apitypes.SecretInfo, error) {
	if err := c.CheckSecrets(ctx); err != nil {
		return nil, err
	}
	req := request{method: http.MethodGet, path: "/secrets", sensitive: true}
	resp, err := c.do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Items []apitypes.SecretInfo `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, &SecretTransportError{Op: "GET /secrets", err: err}
	}
	if out.Items == nil || len(out.Items) > 1000 {
		return nil, errors.New("invalid secret metadata list response")
	}
	for _, info := range out.Items {
		if !validSecretMetadata(info) {
			return nil, errors.New("invalid secret metadata list response")
		}
	}
	return out.Items, nil
}

func (c *Client) GetSecret(ctx context.Context, name string) (*apitypes.SecretInfo, error) {
	if err := ValidateSecretName(name); err != nil {
		return nil, err
	}
	return c.secretInfo(ctx, request{method: http.MethodGet, path: "/secrets/" + name, sensitive: true})
}

// UpdateSecret omits nil fields; description pointing to "" clears the description.
// An empty ifMatch explicitly opts out of concurrency protection.
func (c *Client) UpdateSecret(ctx context.Context, name string, value, description *string, ifMatch string) (*apitypes.SecretInfo, error) {
	if err := ValidateSecretName(name); err != nil {
		return nil, err
	}
	if value == nil && description == nil {
		return nil, errors.New("update requires value or description")
	}
	if value != nil {
		if err := ValidateSecretValue(*value); err != nil {
			return nil, err
		}
	}
	if description != nil {
		if err := ValidateSecretDescription(*description); err != nil {
			return nil, err
		}
	}
	headers, err := secretMatchHeaders(ifMatch)
	if err != nil {
		return nil, err
	}
	body := struct {
		Value       *string `json:"value,omitempty"`
		Description *string `json:"description,omitempty"`
	}{value, description}
	return c.secretInfo(ctx, request{method: http.MethodPatch, path: "/secrets/" + name, body: body, headers: headers, sensitive: true})
}

func (c *Client) DeleteSecret(ctx context.Context, name, ifMatch string) error {
	if err := ValidateSecretName(name); err != nil {
		return err
	}
	headers, err := secretMatchHeaders(ifMatch)
	if err != nil {
		return err
	}
	if err := c.CheckSecrets(ctx); err != nil {
		return err
	}
	resp, err := c.do(ctx, request{method: http.MethodDelete, path: "/secrets/" + name, headers: headers, sensitive: true})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return errors.New("invalid secret delete response; outcome unknown; verify before writing again")
	}
	return nil
}

func secretMatchHeaders(tag string) (http.Header, error) {
	h := make(http.Header)
	if tag != "" {
		if err := ValidateSecretETag(tag); err != nil {
			return nil, err
		}
		h.Set("If-Match", tag)
	}
	return h, nil
}

func (c *Client) secretInfo(ctx context.Context, req request) (*apitypes.SecretInfo, error) {
	if err := c.CheckSecrets(ctx); err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out apitypes.SecretInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return nil, &SecretTransportError{Op: req.method + " " + req.path, OutcomeUnknown: req.method != http.MethodGet, err: err}
	}
	if header := resp.Header.Get("ETag"); header != "" {
		if out.ETag != "" && out.ETag != header {
			return nil, errors.New("inconsistent secret ETag response; verify before writing again")
		}
		out.ETag = header
	}
	if !validSecretMetadata(out) {
		return nil, errors.New("invalid secret metadata response; verify before writing again")
	}
	return &out, nil
}

func validSecretMetadata(info apitypes.SecretInfo) bool {
	return info.ID != "" && info.Version >= 1 && ValidateSecretName(info.Name) == nil &&
		ValidateSecretETag(info.ETag) == nil && info.CreatedAt != "" && info.UpdatedAt != "" &&
		ValidateSecretDescription(info.Description) == nil
}
