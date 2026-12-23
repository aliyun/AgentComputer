package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/execopts"
)

// fakeCapsServer answers /capabilities from a configurable snapshot and
// records every request, so a test can assert both what was sent and what was
// not.
type fakeCapsServer struct {
	t *testing.T

	mu           sync.Mutex
	status       int    // capabilities status; 0 means 200
	cacheControl string // capabilities Cache-Control; "" means the server default
	age          string
	body         string // raw capabilities body overriding caps
	caps         apitypes.CapabilitiesResponse
	paths        []string
	execBodies   []string
}

func validCaps() apitypes.CapabilitiesResponse {
	on := apitypes.FeatureState{Supported: true, Enabled: true}
	return apitypes.CapabilitiesResponse{
		APIVersion:    "v1",
		ServerVersion: "test",
		Mode:          "local",
		Features: map[string]apitypes.FeatureState{
			apitypes.FeatureShell:                 on,
			apitypes.FeatureCode:                  on,
			apitypes.FeatureFiles:                 {Supported: true},
			apitypes.FeatureShellCwd:              on,
			apitypes.FeatureShellEnv:              on,
			apitypes.FeatureCodeCwd:               on,
			apitypes.FeatureCodeEnv:               on,
			apitypes.FeatureShellStructuredResult: {},
			apitypes.FeatureCodeStructuredResult:  {},
		},
		Limits: apitypes.CapabilityLimits{
			Shell: &apitypes.ExecLimits{DefaultTimeoutSeconds: 120, MaxTimeoutSeconds: 600, StdoutMaxBytes: 1, StderrMaxBytes: 1},
			Code:  &apitypes.ExecLimits{DefaultTimeoutSeconds: 30, MaxTimeoutSeconds: 300, StdoutMaxBytes: 1, StderrMaxBytes: 1},
		},
	}
}

func newFakeCapsServer(t *testing.T) *fakeCapsServer {
	return &fakeCapsServer{t: t, caps: validCaps()}
}

func (f *fakeCapsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.URL.Path)
	switch r.URL.Path {
	case "/api/v1/capabilities":
		if f.status != 0 && f.status != http.StatusOK {
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(f.t, w, f.status, apitypes.ErrorResponse{Error: "nope"})
			return
		}
		cc := f.cacheControl
		if cc == "" {
			cc = "private, max-age=60"
		}
		w.Header().Set("Cache-Control", cc)
		if f.age != "" {
			w.Header().Set("Age", f.age)
		}
		if f.body != "" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, f.body)
			return
		}
		writeJSON(f.t, w, http.StatusOK, f.caps)
	case "/api/v1/exec/shell", "/api/v1/exec/code":
		body, _ := io.ReadAll(r.Body)
		f.execBodies = append(f.execBodies, string(body))
		writeJSON(f.t, w, http.StatusOK, apitypes.ExecResponse{Stdout: "ok"})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeCapsServer) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.paths {
		if p == path {
			n++
		}
	}
	return n
}

func (f *fakeCapsServer) lastExecBody() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.execBodies) == 0 {
		f.t.Fatal("no exec request was sent")
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(f.execBodies[len(f.execBodies)-1]), &body); err != nil {
		f.t.Fatal(err)
	}
	return body
}

func (f *fakeCapsServer) setFeature(key string, state apitypes.FeatureState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.caps.Features[key] = state
}

// fakeClock is the injectable clock for cache expiry.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newCapsClient(t *testing.T, f *fakeCapsServer, opts Options) (*Client, *fakeClock) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	opts.BaseURL, opts.Token = srv.URL, "secret"
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c.now = clock.Now
	return c, clock
}

func strPtr(s string) *string { return &s }

const (
	capsPath  = "/api/v1/capabilities"
	shellPath = "/api/v1/exec/shell"
	codePath  = "/api/v1/exec/code"
)

func TestExecWithoutOptionsSkipsDiscovery(t *testing.T) {
	f := newFakeCapsServer(t)
	c, _ := newCapsClient(t, f, Options{})
	ctx := context.Background()
	if _, err := c.Shell(ctx, apitypes.ShellRequest{Command: "true", Env: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Code(ctx, apitypes.CodeRequest{Language: "python", Code: "pass"}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(capsPath); n != 0 {
		t.Errorf("discovery requests = %d, want 0", n)
	}
	// The body is what it was before cwd/env existed: no cwd or env keys.
	body := f.lastExecBody()
	if _, ok := body["cwd"]; ok {
		t.Errorf("body has cwd: %v", body)
	}
	if _, ok := body["env"]; ok {
		t.Errorf("body has env: %v", body)
	}
	f.mu.Lock()
	first := f.execBodies[0]
	f.mu.Unlock()
	if strings.TrimSpace(first) != `{"command":"true","timeout":0}` {
		t.Errorf("shell body = %s", first)
	}
}

func TestExecOptionsSentWhenSupported(t *testing.T) {
	f := newFakeCapsServer(t)
	c, _ := newCapsClient(t, f, Options{})
	env := map[string]string{"LIST": "a,b", "EQ": "x=y"}
	if _, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "pwd", Cwd: strPtr("/tmp"), Env: env}); err != nil {
		t.Fatal(err)
	}
	body := f.lastExecBody()
	if body["cwd"] != "/tmp" {
		t.Errorf("cwd = %v", body["cwd"])
	}
	gotEnv, _ := body["env"].(map[string]any)
	if gotEnv["LIST"] != "a,b" || gotEnv["EQ"] != "x=y" {
		t.Errorf("env = %v", body["env"])
	}
	if n := f.count(capsPath); n != 1 {
		t.Errorf("discovery requests = %d, want 1", n)
	}
}

func TestExecOptionsLocalValidation(t *testing.T) {
	const secret = "s3cret-value"
	cases := []struct {
		name string
		run  func(*Client) error
	}{
		{"empty cwd", func(c *Client) error {
			_, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Cwd: strPtr("")})
			return err
		}},
		{"relative cwd", func(c *Client) error {
			_, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Cwd: strPtr("rel/" + secret)})
			return err
		}},
		{"bad name", func(c *Client) error {
			_, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Env: map[string]string{"1" + secret: "x"}})
			return err
		}},
		{"PWD", func(c *Client) error {
			_, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Env: map[string]string{"PWD": secret}})
			return err
		}},
		{"code TMPDIR", func(c *Client) error {
			_, err := c.Code(context.Background(), apitypes.CodeRequest{Language: "python", Code: "pass", Env: map[string]string{"TMPDIR": secret}})
			return err
		}},
		{"value too long", func(c *Client) error {
			_, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Env: map[string]string{"A": strings.Repeat("x", execopts.MaxEnvValueBytes+1)}})
			return err
		}},
		{"check empty cwd", func(c *Client) error {
			return c.CheckExecOptions(context.Background(), execopts.Shell, strPtr(""), nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCapsServer(t)
			c, _ := newCapsClient(t, f, Options{})
			err := tc.run(c)
			var invalid *execopts.InvalidArgumentError
			if !errors.As(err, &invalid) {
				t.Fatalf("err = %v, want *execopts.InvalidArgumentError", err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error echoes the submitted value: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.paths) != 0 {
				t.Errorf("requests sent: %v", f.paths)
			}
		})
	}
}

// TMPDIR is reserved for code only, so the same env passes for shell.
func TestExecOptionsReservedNamesArePerEndpoint(t *testing.T) {
	f := newFakeCapsServer(t)
	c, _ := newCapsClient(t, f, Options{})
	if _, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Env: map[string]string{"TMPDIR": "/x"}}); err != nil {
		t.Fatalf("shell TMPDIR rejected: %v", err)
	}
}

func TestExecOptionsCapabilityRefused(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*fakeCapsServer)
		reason  string
		feature string
	}{
		{"unsupported", func(f *fakeCapsServer) {
			f.setFeature(apitypes.FeatureShellCwd, apitypes.FeatureState{})
		}, CapabilityUnsupported, "shell.cwd"},
		{"disabled", func(f *fakeCapsServer) {
			f.setFeature(apitypes.FeatureShellEnv, apitypes.FeatureState{Supported: true})
		}, CapabilityDisabled, "shell.env"},
		// A missing key is unknown; TestExecOptionsMissingFeatureIsUnknown
		// covers it, because a valid v1 snapshot always carries these keys.
		{"no endpoint", func(f *fakeCapsServer) { f.status = http.StatusNotFound }, CapabilityUnknown, "shell.cwd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCapsServer(t)
			tc.mutate(f)
			c, _ := newCapsClient(t, f, Options{})
			_, err := c.Shell(context.Background(), apitypes.ShellRequest{
				Command: "true", Cwd: strPtr("/tmp"), Env: map[string]string{"A": "secret-env-value"},
			})
			var capErr *CapabilityError
			if !errors.As(err, &capErr) || !errors.Is(err, ErrCapabilityUnavailable) {
				t.Fatalf("err = %v, want CapabilityError", err)
			}
			if capErr.Reason != tc.reason || capErr.Feature != tc.feature {
				t.Errorf("got %s/%s, want %s/%s", capErr.Feature, capErr.Reason, tc.feature, tc.reason)
			}
			if strings.Contains(err.Error(), "secret-env-value") || strings.Contains(err.Error(), "/tmp") {
				t.Errorf("error leaks options: %v", err)
			}
			if tc.reason == CapabilityUnknown {
				apiErr, ok := AsAPIError(err)
				if !ok || apiErr.StatusCode != http.StatusNotFound {
					t.Errorf("404 not preserved: %v", err)
				}
			}
			if n := f.count(shellPath); n != 0 {
				t.Errorf("exec requests = %d, want 0", n)
			}
		})
	}
}

// A key the snapshot does not carry is unknown, not false. Required keys are
// enforced by Validate, so this is reached only for keys a later contract adds;
// exercise it through checkExecOptions with a snapshot missing the key.
func TestExecOptionsMissingFeatureIsUnknown(t *testing.T) {
	f := newFakeCapsServer(t)
	c, clock := newCapsClient(t, f, Options{})
	caps := validCaps()
	delete(caps.Features, apitypes.FeatureCodeEnv)
	c.caps, c.capsExpire = &caps, clock.Now().Add(time.Minute)

	err := c.CheckExecOptions(context.Background(), execopts.Code, nil, map[string]string{"A": "b"})
	var capErr *CapabilityError
	if !errors.As(err, &capErr) || capErr.Reason != CapabilityUnknown || capErr.Feature != "code.env" || capErr.Err != nil {
		t.Fatalf("err = %#v", err)
	}
}

func TestExecOptionsDiscoveryErrorsKeepTheirClass(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeCapsServer)
		check func(*testing.T, error)
	}{
		{"unauthorized", func(f *fakeCapsServer) { f.status = http.StatusUnauthorized }, func(t *testing.T, err error) {
			if !IsUnauthorized(err) || errors.Is(err, ErrCapabilityUnavailable) {
				t.Errorf("err = %v, want plain 401", err)
			}
		}},
		{"unavailable", func(f *fakeCapsServer) { f.status = http.StatusServiceUnavailable }, func(t *testing.T, err error) {
			apiErr, ok := AsAPIError(err)
			if !ok || apiErr.StatusCode != 503 || errors.Is(err, ErrCapabilityUnavailable) {
				t.Errorf("err = %v, want plain 503", err)
			}
		}},
		{"protocol violation", func(f *fakeCapsServer) { f.body = `{"api_version":"v1"}` }, func(t *testing.T, err error) {
			if err == nil || errors.Is(err, ErrCapabilityUnavailable) {
				t.Errorf("err = %v, want protocol error", err)
			}
			if _, ok := AsAPIError(err); ok {
				t.Errorf("protocol error reported as API error: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCapsServer(t)
			tc.setup(f)
			c, _ := newCapsClient(t, f, Options{})
			_, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Cwd: strPtr("/tmp")})
			tc.check(t, err)
			if n := f.count(shellPath); n != 0 {
				t.Errorf("exec requests = %d, want 0", n)
			}
		})
	}
}

func TestExecOptionsCheckedPerEndpoint(t *testing.T) {
	f := newFakeCapsServer(t)
	f.setFeature(apitypes.FeatureCodeCwd, apitypes.FeatureState{})
	c, _ := newCapsClient(t, f, Options{})
	ctx := context.Background()
	if _, err := c.Shell(ctx, apitypes.ShellRequest{Command: "pwd", Cwd: strPtr("/tmp")}); err != nil {
		t.Fatalf("shell: %v", err)
	}
	_, err := c.Code(ctx, apitypes.CodeRequest{Language: "python", Code: "pass", Cwd: strPtr("/tmp")})
	var capErr *CapabilityError
	if !errors.As(err, &capErr) || capErr.Feature != "code.cwd" || capErr.Reason != CapabilityUnsupported {
		t.Fatalf("code err = %v", err)
	}
	// code.env is still on, so env alone goes through.
	if _, err := c.Code(ctx, apitypes.CodeRequest{Language: "python", Code: "pass", Env: map[string]string{"A": "b"}}); err != nil {
		t.Fatalf("code env: %v", err)
	}
	if n := f.count(codePath); n != 1 {
		t.Errorf("code exec requests = %d, want 1", n)
	}
}

func TestCapabilitiesCache(t *testing.T) {
	shell := func(c *Client) error {
		_, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Cwd: strPtr("/tmp")})
		return err
	}

	t.Run("reused within max-age", func(t *testing.T) {
		f := newFakeCapsServer(t)
		c, clock := newCapsClient(t, f, Options{})
		for range 3 {
			if err := shell(c); err != nil {
				t.Fatal(err)
			}
			clock.Advance(19 * time.Second)
		}
		if n := f.count(capsPath); n != 1 {
			t.Errorf("discovery requests = %d, want 1", n)
		}
		clock.Advance(4 * time.Second) // 61s after the fetch
		if err := shell(c); err != nil {
			t.Fatal(err)
		}
		if n := f.count(capsPath); n != 2 {
			t.Errorf("discovery requests after expiry = %d, want 2", n)
		}
	})

	t.Run("capped at sixty seconds", func(t *testing.T) {
		f := newFakeCapsServer(t)
		f.cacheControl = "private, max-age=3600"
		c, clock := newCapsClient(t, f, Options{})
		_ = shell(c)
		clock.Advance(61 * time.Second)
		_ = shell(c)
		if n := f.count(capsPath); n != 2 {
			t.Errorf("discovery requests = %d, want 2", n)
		}
	})

	t.Run("shorter max-age less Age", func(t *testing.T) {
		f := newFakeCapsServer(t)
		f.cacheControl = "private, max-age=10"
		f.age = "4"
		c, clock := newCapsClient(t, f, Options{})
		_ = shell(c)
		clock.Advance(5 * time.Second)
		_ = shell(c)
		if n := f.count(capsPath); n != 1 {
			t.Errorf("within 6s lifetime: discovery requests = %d, want 1", n)
		}
		clock.Advance(2 * time.Second)
		_ = shell(c)
		if n := f.count(capsPath); n != 2 {
			t.Errorf("after 6s lifetime: discovery requests = %d, want 2", n)
		}
	})

	for _, cc := range []string{"no-store", "private, no-cache, max-age=60", "private"} {
		t.Run("not cached: "+cc, func(t *testing.T) {
			f := newFakeCapsServer(t)
			f.cacheControl = cc
			c, _ := newCapsClient(t, f, Options{})
			_ = shell(c)
			_ = shell(c)
			if n := f.count(capsPath); n != 2 {
				t.Errorf("discovery requests = %d, want 2", n)
			}
		})
	}

	t.Run("failure not cached", func(t *testing.T) {
		f := newFakeCapsServer(t)
		f.status = http.StatusServiceUnavailable
		c, _ := newCapsClient(t, f, Options{})
		if err := shell(c); err == nil {
			t.Fatal("expected an error")
		}
		f.mu.Lock()
		f.status = 0
		f.mu.Unlock()
		if err := shell(c); err != nil {
			t.Fatalf("after recovery: %v", err)
		}
		if n := f.count(capsPath); n != 2 {
			t.Errorf("discovery requests = %d, want 2", n)
		}
	})

	t.Run("failed refresh does not reuse the expired snapshot", func(t *testing.T) {
		f := newFakeCapsServer(t)
		c, clock := newCapsClient(t, f, Options{})
		if err := shell(c); err != nil {
			t.Fatal(err)
		}
		clock.Advance(61 * time.Second)
		f.mu.Lock()
		f.status = http.StatusServiceUnavailable
		f.mu.Unlock()
		if err := shell(c); err == nil {
			t.Fatal("expired snapshot was reused after a failed refresh")
		}
		if n := f.count(shellPath); n != 1 {
			t.Errorf("exec requests = %d, want 1", n)
		}
	})
}

func TestAssumeExecOptionsSkipsDiscovery(t *testing.T) {
	f := newFakeCapsServer(t)
	f.status = http.StatusNotFound
	c, _ := newCapsClient(t, f, Options{AssumeExecOptions: true})
	if _, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "pwd", Cwd: strPtr("/tmp"), Env: map[string]string{"A": "b"}}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(capsPath); n != 0 {
		t.Errorf("discovery requests = %d, want 0", n)
	}
	if f.lastExecBody()["cwd"] != "/tmp" {
		t.Error("cwd not sent")
	}
	// Local validation still applies.
	_, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "pwd", Cwd: strPtr("rel")})
	var invalid *execopts.InvalidArgumentError
	if !errors.As(err, &invalid) {
		t.Errorf("err = %v, want local validation error", err)
	}
}

func TestCheckExecOptionsSharesCache(t *testing.T) {
	f := newFakeCapsServer(t)
	c, _ := newCapsClient(t, f, Options{})
	ctx := context.Background()
	if err := c.CheckExecOptions(ctx, execopts.Shell, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := f.count(capsPath); n != 0 {
		t.Errorf("empty options asked the server %d times", n)
	}
	if err := c.CheckExecOptions(ctx, execopts.Shell, strPtr("/tmp"), map[string]string{"A": "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Shell(ctx, apitypes.ShellRequest{Command: "pwd", Cwd: strPtr("/tmp")}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(capsPath); n != 1 {
		t.Errorf("discovery requests = %d, want 1", n)
	}
	if n := f.count(shellPath); n != 1 {
		t.Errorf("exec requests = %d, want 1", n)
	}
}

// The request is built from a copy of env taken at validation time, so a
// caller mutating its map afterwards cannot change what was validated.
func TestExecOptionsEnvIsCopied(t *testing.T) {
	env := map[string]string{"A": "before"}
	options, err := prepareExecOptions(execopts.Shell, nil, env)
	if err != nil {
		t.Fatal(err)
	}
	env["A"] = "mutated"
	env["PWD"] = "/nope"
	_, sent := wireOptions(options)
	if sent["A"] != "before" || len(sent) != 1 {
		t.Errorf("env sent = %v", sent)
	}
}

func TestCapabilitiesAlwaysFetches(t *testing.T) {
	f := newFakeCapsServer(t)
	c, _ := newCapsClient(t, f, Options{})
	for range 2 {
		caps, err := c.Capabilities(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if caps.Mode != "local" || !caps.Features[apitypes.FeatureShellCwd].Enabled {
			t.Errorf("caps = %+v", caps)
		}
	}
	if n := f.count(capsPath); n != 2 {
		t.Errorf("discovery requests = %d, want 2", n)
	}
	if c.caps != nil {
		t.Error("Capabilities wrote the shared cache")
	}
}

func TestCapabilitiesRejectsProtocolViolation(t *testing.T) {
	for _, body := range []string{
		`{}`,
		`not json`,
		`{"api_version":"v2","server_version":"x","mode":"local","features":{},"limits":{"shell":null,"code":null,"files":null}}`,
	} {
		f := newFakeCapsServer(t)
		f.body = body
		c, _ := newCapsClient(t, f, Options{})
		if _, err := c.Capabilities(context.Background()); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestCacheLifetime(t *testing.T) {
	for _, tc := range []struct {
		cc, age string
		want    time.Duration
	}{
		{"private, max-age=60", "", 60 * time.Second},
		{"private, max-age=120", "", 60 * time.Second},
		{"max-age=30", "10", 20 * time.Second},
		{"max-age=30", "40", 0},
		{"max-age=30", "bogus", 0},
		{"max-age=abc", "", 0},
		{"", "", 0},
		{"no-store", "", 0},
		{"NO-CACHE, max-age=60", "", 0},
	} {
		h := http.Header{}
		if tc.cc != "" {
			h.Set("Cache-Control", tc.cc)
		}
		if tc.age != "" {
			h.Set("Age", tc.age)
		}
		if got := cacheLifetime(h); got != tc.want {
			t.Errorf("Cache-Control %q Age %q: lifetime = %v, want %v", tc.cc, tc.age, got, tc.want)
		}
	}
}
