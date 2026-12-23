// Package client is a Go SDK for the Agent Computer REST API, and the transport the
// agc command line is built on.
//
// It deliberately depends on nothing but the standard library and the two wire
// type packages, internal/apitypes and internal/fstypes. Reaching for
// internal/api instead would drag internal/executor and internal/docker in
// behind it, linking the Docker SDK into a binary that only speaks HTTP; see
// the boundary test in boundary_test.go.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/version"
)

// APIPrefix is where cmd/server mounts the REST router.
const APIPrefix = "/api/v1"

const (
	// defaultTimeout bounds a call the caller gave no deadline of its own. It
	// is generous because it also covers file transfers over a slow link; the
	// exec methods override it, since a shell command may legitimately run for
	// ten minutes.
	defaultTimeout = 2 * time.Minute

	// execDeadlineMargin is added to the execution timeout a caller asks the
	// server for, so the HTTP deadline outlives the command and the caller sees
	// the server's own timeout report rather than a severed connection.
	execDeadlineMargin = 30 * time.Second

	// maxErrorBody bounds how much of an unrecognised error body is kept for
	// the message, so a server returning an HTML page cannot flood the terminal.
	maxErrorBody = 4 << 10

	// retryAttempts counts total tries, not retries, and applies only to reads
	// whose request never reached the server. See do.
	retryAttempts = 3
	retryBackoff  = 250 * time.Millisecond
)

// Options configures a Client. Only BaseURL is required.
type Options struct {
	// BaseURL is the server root, with or without the /api/v1 suffix and with
	// or without a scheme: "10.0.0.1:8080" and "https://box/api/v1" both work.
	BaseURL string
	// Token is the bearer token. Every endpoint but /health requires it.
	Token string
	// Timeout bounds a single call that the caller's context does not already
	// bound. Zero selects defaultTimeout; a negative value means no timeout.
	Timeout time.Duration
	// HTTPClient replaces the client New would otherwise build.
	HTTPClient *http.Client
	// AssumeExecOptions declares that every server this client reaches honours
	// the cwd and env fields, so Shell and Code send them without asking
	// /capabilities first. An older server silently ignores both fields and runs
	// the command in its default directory; set this only for a pinned deployment.
	AssumeExecOptions bool
}

// Client talks to one Agent Computer server. It is safe for concurrent use.
type Client struct {
	baseURL   string
	token     string
	timeout   time.Duration
	userAgent string
	http      *http.Client

	assumeExecOptions bool
	// now is the clock the capabilities cache reads; tests replace it.
	now func() time.Time

	// capMu guards the capabilities snapshot shared by Shell, Code and
	// CheckExecOptions. It is per client: never persisted or shared, so a new
	// address or token starts from nothing.
	capMu      sync.Mutex
	caps       *apitypes.CapabilitiesResponse
	capsExpire time.Time
}

// New builds a Client. It fails only on an unusable BaseURL; nothing is dialed
// here, so a wrong address surfaces on the first call.
func New(opts Options) (*Client, error) {
	base, err := normalizeBaseURL(opts.BaseURL)
	if err != nil {
		return nil, err
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		// No Timeout here on purpose: it would cap every call at one value,
		// including an exec the caller asked the server to run for ten minutes.
		// Deadlines are per call, applied in do.
		httpClient = &http.Client{}
	}

	timeout := opts.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}

	return &Client{
		baseURL:   base,
		token:     opts.Token,
		timeout:   timeout,
		userAgent: "agc/" + version.Version,
		http:      httpClient,

		assumeExecOptions: opts.AssumeExecOptions,
		now:               time.Now,
	}, nil
}

// BaseURL reports the normalized API root, so a caller can show the user which
// server it actually resolved to.
func (c *Client) BaseURL() string { return c.baseURL }

// normalizeBaseURL fills in the pieces a user typing an address by hand tends to
// leave out: the scheme, and the /api/v1 prefix. Appending the prefix
// unconditionally would produce /api/v1/api/v1 for anyone who pasted a full API
// URL, which is why it is only added when absent.
func normalizeBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("server address is required")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid server address %q: %w", raw, err)
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid server address %q: no host", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("invalid server address %q: scheme must be http or https", raw)
	}

	u.Path = strings.TrimSuffix(u.Path, "/")
	if !strings.HasSuffix(u.Path, APIPrefix) {
		u.Path += APIPrefix
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// request describes one call. It exists so do can own the deadline, the auth
// header, the retry decision and the error decoding in one place.
type request struct {
	method string
	// path is relative to the API root, e.g. "/exec/shell".
	path  string
	query url.Values
	// body is the JSON payload, or nil for none.
	body any
	// rawBody streams a body that is not JSON. It cannot be retried.
	rawBody     io.Reader
	contentType string
	// retry allows a replay when the request never reached the server. Set it
	// only for operations with no side effects: replaying a shell command or a
	// file write could run it twice.
	retry bool
	// deadline overrides the client default when non-zero.
	deadline time.Duration
	// anonymous skips the Authorization header, for /health.
	anonymous bool
	// noRedirect prevents execution replay and bypassing capability checks at
	// a different target, independently of sensitive response handling.
	noRedirect bool
	// sensitive management calls never retain body snippets or follow redirects.
	sensitive bool
	headers   http.Header
}

// do performs the call and returns the response with its body still open, so a
// download does not have to be buffered. A non-2xx status is converted to an
// *APIError and the body is closed.
func (c *Client) do(ctx context.Context, req request) (*http.Response, error) {
	var payload []byte
	if req.body != nil {
		var err error
		payload, err = json.Marshal(req.body)
		if err != nil {
			return nil, fmt.Errorf("encode %s request: %w", req.path, err)
		}
	}

	timeout := c.timeout
	if req.deadline > 0 {
		timeout = req.deadline
	}
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}
	// The deadline has to outlive do, because the caller reads the body after it
	// returns. Releasing it here with a defer would cancel a read that has not
	// happened yet — invisible for a small response the transport had already
	// buffered, fatal for a large one or a download.
	release := func() {
		if cancel != nil {
			cancel()
		}
	}

	attempts := 1
	if req.retry && req.rawBody == nil && !req.sensitive {
		attempts = retryAttempts
	}

	var lastErr error
	for attempt := range attempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				release()
				return nil, lastErr
			case <-time.After(retryBackoff * time.Duration(attempt)):
			}
		}

		httpReq, err := c.newHTTPRequest(ctx, req, payload)
		if err != nil {
			release()
			return nil, err
		}

		httpClient := c.http
		if req.noRedirect || req.sensitive {
			copyClient := *c.http
			copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			if req.sensitive {
				// A caller-owned cookie jar must not add ambient session credentials.
				copyClient.Jar = nil
			}
			httpClient = &copyClient
		}
		resp, err := httpClient.Do(httpReq)
		if err != nil {
			// Only a request that never got a response is safe to replay, and
			// only when the caller has not given up: a cancelled context is
			// the caller's decision, not a transport fault.
			lastErr = fmt.Errorf("%s %s: %w", req.method, req.path, err)
			if req.sensitive {
				lastErr = &SecretTransportError{Op: req.method + " " + req.path, OutcomeUnknown: req.method != http.MethodGet, err: err}
			}
			if ctx.Err() != nil {
				release()
				return nil, lastErr
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			apiErr := c.decodeError(req, resp)
			release()
			return nil, apiErr
		}

		if cancel != nil {
			resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
		}
		return resp, nil
	}

	release()
	return nil, lastErr
}

// cancelOnClose keeps a request's deadline alive until its body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func (c *Client) newHTTPRequest(ctx context.Context, req request, payload []byte) (*http.Request, error) {
	target := c.baseURL + req.path
	if len(req.query) > 0 {
		target += "?" + req.query.Encode()
	}

	var body io.Reader
	switch {
	case req.rawBody != nil:
		body = req.rawBody
	case payload != nil:
		body = bytes.NewReader(payload)
	}

	httpReq, err := http.NewRequestWithContext(ctx, req.method, target, body)
	if err != nil {
		return nil, fmt.Errorf("build %s %s request: %w", req.method, req.path, err)
	}

	for name, values := range req.headers {
		httpReq.Header[name] = append([]string(nil), values...)
	}
	httpReq.Header.Set("User-Agent", c.userAgent)
	httpReq.Header.Set("Accept", "application/json")
	if !req.anonymous && c.token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.token)
	}
	switch {
	case req.contentType != "":
		httpReq.Header.Set("Content-Type", req.contentType)
	case payload != nil:
		httpReq.Header.Set("Content-Type", "application/json")
	}
	return httpReq, nil
}

// doJSON performs the call and decodes the response body into out. Pass a nil
// out to discard it.
func (c *Client) doJSON(ctx context.Context, req request, out any) error {
	resp, err := c.do(ctx, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s %s response: %w", req.method, req.path, err)
	}
	return nil
}
