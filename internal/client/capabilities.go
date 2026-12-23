package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/execopts"
)

// maxCapabilitiesAge caps how long a discovered snapshot is trusted, whatever
// the server's Cache-Control allows.
const maxCapabilitiesAge = 60 * time.Second

// Reasons a CapabilityError reports.
const (
	// CapabilityUnsupported: the server reports the feature as not implemented.
	CapabilityUnsupported = "unsupported"
	// CapabilityDisabled: implemented, but switched off on this instance.
	CapabilityDisabled = "disabled"
	// CapabilityUnknown: the server did not report the feature, or has no
	// /capabilities endpoint at all. Unknown is not the same as unsupported,
	// but an older server ignores cwd and env silently, so it is not safe to
	// send them either.
	CapabilityUnknown = "unknown"
)

// ErrCapabilityUnavailable matches every *CapabilityError through errors.Is.
var ErrCapabilityUnavailable = errors.New("capability unavailable")

// CapabilityError reports that a request used an option the server has not
// confirmed it honours, so nothing was sent. The message names the feature and
// the reason only, never the cwd or env content.
type CapabilityError struct {
	// Feature is the capability key, e.g. "shell.cwd".
	Feature string
	// Reason is CapabilityUnsupported, CapabilityDisabled or CapabilityUnknown.
	Reason string
	// Err is the discovery failure behind an unknown, such as the *APIError of
	// a 404 from a server that predates /capabilities. It is nil otherwise.
	Err error
}

func (e *CapabilityError) Error() string {
	switch e.Reason {
	case CapabilityUnsupported:
		return fmt.Sprintf("the server does not support %s", e.Feature)
	case CapabilityDisabled:
		return fmt.Sprintf("%s is disabled on the server", e.Feature)
	}
	msg := fmt.Sprintf("the server did not confirm support for %s", e.Feature)
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *CapabilityError) Is(target error) bool { return target == ErrCapabilityUnavailable }
func (e *CapabilityError) Unwrap() error        { return e.Err }

// Capabilities fetches what the server implements and enables. It is a read
// with no side effects, so a request that never reached the server is retried.
//
// It always asks the server: the cache that Shell, Code and CheckExecOptions
// share is neither read nor written here, so a caller diagnosing a server sees
// its current answer.
func (c *Client) Capabilities(ctx context.Context) (*apitypes.CapabilitiesResponse, error) {
	caps, _, err := c.fetchCapabilities(ctx)
	return caps, err
}

// fetchCapabilities returns a validated snapshot and how long it may be reused.
func (c *Client) fetchCapabilities(ctx context.Context, sensitive ...bool) (*apitypes.CapabilitiesResponse, time.Duration, error) {
	req := request{method: http.MethodGet, path: "/capabilities", retry: true}
	if len(sensitive) > 0 {
		req.sensitive = sensitive[0]
	}
	resp, err := c.do(ctx, req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	var caps apitypes.CapabilitiesResponse
	if err := json.NewDecoder(resp.Body).Decode(&caps); err != nil {
		if req.sensitive {
			return nil, 0, errors.New("invalid capability response")
		}
		return nil, 0, fmt.Errorf("decode %s %s response: %w", req.method, req.path, err)
	}
	if err := caps.Validate(); err != nil {
		if req.sensitive {
			return nil, 0, errors.New("invalid capability response")
		}
		return nil, 0, fmt.Errorf("%s %s: invalid response: %w", req.method, req.path, err)
	}
	return &caps, cacheLifetime(resp.Header), nil
}

// cacheLifetime is how long a response may be reused: the server's max-age
// less the Age a cache in between has already spent, never more than
// maxCapabilitiesAge. No max-age, no-store or no-cache means not at all.
func cacheLifetime(h http.Header) time.Duration {
	maxAge := -1
	for _, value := range h.Values("Cache-Control") {
		for _, directive := range strings.Split(value, ",") {
			directive = strings.ToLower(strings.TrimSpace(directive))
			switch {
			case directive == "no-store", directive == "no-cache":
				return 0
			case strings.HasPrefix(directive, "max-age="):
				n, err := strconv.Atoi(strings.Trim(strings.TrimPrefix(directive, "max-age="), `"`))
				if err != nil || n < 0 {
					return 0
				}
				maxAge = n
			}
		}
	}
	if maxAge <= 0 {
		return 0
	}
	lifetime := time.Duration(maxAge) * time.Second
	if age := h.Get("Age"); age != "" {
		n, err := strconv.Atoi(strings.TrimSpace(age))
		if err != nil || n < 0 {
			return 0
		}
		lifetime -= time.Duration(n) * time.Second
	}
	if lifetime > maxCapabilitiesAge {
		lifetime = maxCapabilitiesAge
	}
	if lifetime < 0 {
		return 0
	}
	return lifetime
}

// cachedCapabilities serves a fresh snapshot from this client's cache or asks
// the server. Only a validated success is cached. A failed refresh never falls
// back to an expired snapshot: an expired answer is not evidence about the
// server running now.
//
// Concurrent first checks may each ask the server; that is cheaper than the
// coordination needed to prevent it.
func (c *Client) cachedCapabilities(ctx context.Context, sensitive ...bool) (*apitypes.CapabilitiesResponse, error) {
	c.capMu.Lock()
	if c.caps != nil && c.now().Before(c.capsExpire) {
		caps := c.caps
		c.capMu.Unlock()
		return caps, nil
	}
	c.caps = nil
	c.capMu.Unlock()

	caps, lifetime, err := c.fetchCapabilities(ctx, sensitive...)
	if err != nil {
		return nil, err
	}
	if lifetime > 0 {
		c.capMu.Lock()
		c.caps, c.capsExpire = caps, c.now().Add(lifetime)
		c.capMu.Unlock()
	}
	return caps, nil
}

// CheckExecOptions validates cwd and env for kind and confirms the server will
// honour them, without running anything. It is for callers with a side effect
// to perform before executing — agc stages a long script on the server first —
// and shares its cache with Shell and Code. Execution reuses the answer only
// while it is cacheable and fresh; otherwise it asks the server again.
//
// A nil cwd and an empty env need no check and return nil without a request.
// Local validation fails with *execopts.InvalidArgumentError; a capability the
// server does not confirm fails with *CapabilityError; a failed discovery
// returns that failure unchanged, except that a 404 becomes an unknown
// capability.
func (c *Client) CheckExecOptions(ctx context.Context, kind execopts.Kind, cwd *string, env map[string]string, secrets ...map[string]string) error {
	options, err := prepareExecOptions(kind, cwd, env, secrets...)
	if err != nil {
		return err
	}
	return c.checkExecOptions(ctx, kind, options)
}

// prepareExecOptions applies the same contract the server enforces, so a bad
// option fails here instead of after a round trip, and returns a copy the
// caller can no longer mutate. It is an early warning: the server's own
// validation still decides.
func prepareExecOptions(kind execopts.Kind, cwd *string, env map[string]string, secrets ...map[string]string) (execopts.Options, error) {
	// execopts treats an empty WorkingDir as "not specified"; on the wire an
	// explicit empty cwd is an error, so reject it before that distinction is
	// lost.
	if cwd != nil && *cwd == "" {
		return execopts.Options{}, &execopts.InvalidArgumentError{Field: "cwd", Reason: "must not be empty"}
	}
	options := execopts.Options{Env: env}
	if len(secrets) > 0 {
		options.Secrets = secrets[0]
	}
	if cwd != nil {
		options.WorkingDir = *cwd
	}
	return execopts.ValidateAndClone(options, kind)
}

func (c *Client) checkExecOptions(ctx context.Context, kind execopts.Kind, options execopts.Options) error {
	if options.Empty() {
		return nil
	}
	prefix := "shell."
	if kind == execopts.Code {
		prefix = "code."
	}
	var needed []string
	if !c.assumeExecOptions {
		if options.WorkingDir != "" {
			needed = append(needed, prefix+"cwd")
		}
		if len(options.Env) > 0 {
			needed = append(needed, prefix+"env")
		}
	}
	if len(options.Secrets) > 0 {
		needed = append(needed, prefix+"secrets")
	}
	return c.checkFeatures(ctx, needed)
}

func (c *Client) checkFeatures(ctx context.Context, needed []string) error {
	if len(needed) == 0 {
		return nil
	}
	sensitive := false
	for _, key := range needed {
		sensitive = sensitive || strings.Contains(key, "secrets")
	}
	caps, err := c.cachedCapabilities(ctx, sensitive)
	if err != nil {
		if apiErr, ok := AsAPIError(err); ok && apiErr.StatusCode == http.StatusNotFound {
			return &CapabilityError{Feature: needed[0], Reason: CapabilityUnknown, Err: err}
		}
		return err
	}
	for _, feature := range needed {
		state, ok := caps.Features[feature]
		switch {
		case !ok:
			return &CapabilityError{Feature: feature, Reason: CapabilityUnknown}
		case !state.Supported:
			return &CapabilityError{Feature: feature, Reason: CapabilityUnsupported}
		case !state.Enabled:
			return &CapabilityError{Feature: feature, Reason: CapabilityDisabled}
		}
	}
	return nil
}

// wireOptions puts validated options back into request form: the cloned Env,
// and a Cwd that points at a copy rather than the caller's string.
func wireOptions(options execopts.Options) (*string, map[string]string) {
	if options.WorkingDir == "" {
		return nil, options.Env
	}
	cwd := options.WorkingDir
	return &cwd, options.Env
}
