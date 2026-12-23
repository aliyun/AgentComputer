package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentcomputer/internal/config"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// withHealthTimeout shortens the per-ping deadline for one test. Safe because
// nothing in this package runs in parallel.
func withHealthTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	saved := healthTimeout
	healthTimeout = d
	t.Cleanup(func() { healthTimeout = saved })
}

// killChild kills the child process behind a connected server, without going
// through the manager: the point is to simulate a server that dies on its own,
// leaving Agent Computer holding a client nobody is listening to.
func killChild(t *testing.T, m *MCPClientManager, name string) {
	t.Helper()

	m.mu.RLock()
	w := m.clients[name]
	m.mu.RUnlock()

	if w == nil || w.cmd == nil || w.cmd.Process == nil {
		t.Fatalf("no child process to kill for %q", name)
	}
	if err := w.cmd.Process.Kill(); err != nil {
		t.Fatalf("killing the child of %q: %v", name, err)
	}
}

// The whole point of the health check: a server that dies while nobody is
// calling it has to be noticed and replaced, not discovered by the next agent
// that tries to use it.
func TestSupervisor_ReconnectsAfterTheChildDies(t *testing.T) {
	withHealthTimeout(t, 300*time.Millisecond)

	cfg := helperCfg()
	cfg.HealthInterval = "30ms"

	m := NewManager()
	defer m.Close()

	m.Start(context.Background(), map[string]config.MCPServerCfg{"helper": cfg})
	first := awaitState(t, m, "helper", StateConnected).ConnectedAt

	killChild(t, m, "helper")

	st := awaitStatus(t, m, "helper", func(s ServerStatus) bool {
		return s.State == StateConnected && s.ConnectedAt.After(first)
	}, "a replacement connection")

	if st.Attempts != 0 || !st.NextRetry.IsZero() {
		t.Errorf("a server that recovered is still shown as retrying: %+v", st)
	}
}

// A server that is up must be left alone. Pinging it every interval should
// change nothing at all — a health check that occasionally decides a working
// server is dead is worse than no health check.
func TestSupervisor_HealthyServerIsLeftAlone(t *testing.T) {
	cfg := helperCfg()
	cfg.HealthInterval = "20ms"

	m := NewManager()
	defer m.Close()

	m.Start(context.Background(), map[string]config.MCPServerCfg{"helper": cfg})
	first := awaitState(t, m, "helper", StateConnected).ConnectedAt

	// Long enough for a couple of dozen pings at 20ms.
	time.Sleep(500 * time.Millisecond)

	st := statusOf(t, m, "helper")
	if st.State != StateConnected || !st.ConnectedAt.Equal(first) {
		t.Errorf("a healthy server was reconnected under its own health check: %+v", st)
	}
	if st.Attempts != 0 || st.LastError != "" {
		t.Errorf("a healthy server accumulated failures: %+v", st)
	}
}

// The reason retrying exists: a server may simply not be there yet — a launcher
// still installing, a socket not yet bound. Agent Computer has to keep trying and pick
// it up when it appears, and then forget the outage ever happened.
func TestSupervisor_RetriesUntilTheServerAppears(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ready")
	script := filepath.Join(dir, "server.sh")

	// Fails outright until the marker exists, then becomes the helper server.
	body := fmt.Sprintf("#!/bin/sh\n[ -f %q ] || exit 1\nexec %q\n", marker, os.Args[0])
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("writing the helper script: %v", err)
	}

	m := NewManager()
	defer m.Close()

	m.Start(context.Background(), map[string]config.MCPServerCfg{
		"late": {Transport: "stdio", Command: script, Env: map[string]string{"MCPCLIENT_HELPER": "1"}},
	})

	down := awaitStatus(t, m, "late",
		func(s ServerStatus) bool { return s.Attempts >= 2 }, "a second failed attempt")
	if down.State != StateDisconnected || down.NextRetry.IsZero() {
		t.Errorf("expected a disconnected server with a retry scheduled, got %+v", down)
	}

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatalf("creating the marker: %v", err)
	}

	up := awaitState(t, m, "late", StateConnected)
	if up.Attempts != 0 || !up.NextRetry.IsZero() {
		t.Errorf("the retry ramp survived a success, so the next outage would start part-way up it: %+v", up)
	}
	if up.LastError != "" {
		t.Errorf("expected the failure to be forgotten once connected, got %q", up.LastError)
	}
}

// Switching a server off has to stop the retrying too. Otherwise "disabled" is
// a label on a goroutine that is still dialling every few seconds.
func TestSupervisor_DisableStopsTheRetryLoop(t *testing.T) {
	m := NewManager()
	defer m.Close()

	m.Start(context.Background(), map[string]config.MCPServerCfg{
		"broken": {Transport: "stdio", Command: "this-command-truly-does-not-exist-zzz"},
	})
	awaitStatus(t, m, "broken",
		func(s ServerStatus) bool { return s.Attempts > 0 }, "a recorded failed attempt")

	if err := m.SetEnabled("broken", false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	awaitState(t, m, "broken", StateDisabled)

	// Comfortably more than backoffMax, so a loop still running would have gone
	// round at least twice by now.
	time.Sleep(3 * backoffMax)

	st := statusOf(t, m, "broken")
	if st.State != StateDisabled {
		t.Errorf("expected the server to stay %q, got %q", StateDisabled, st.State)
	}
	if st.Attempts != 0 || !st.NextRetry.IsZero() {
		t.Errorf("a disabled server is still being retried: %+v", st)
	}
}

// Shutdown must not wait on the retry ramp. A server that is down is the case
// where Close is most likely to be called, and a supervisor sitting in a 60s
// backoff timer must not hold the process open for it.
func TestClose_ReturnsWhileAServerIsRetrying(t *testing.T) {
	saved := backoffMax
	backoffMax = 30 * time.Second
	defer func() { backoffMax = saved }()

	m := NewManager()
	m.Start(context.Background(), map[string]config.MCPServerCfg{
		"broken": {Transport: "stdio", Command: "this-command-truly-does-not-exist-zzz"},
	})
	awaitStatus(t, m, "broken",
		func(s ServerStatus) bool { return !s.NextRetry.IsZero() }, "a scheduled retry")

	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		m.Close()
		done <- time.Since(start)
	}()

	select {
	case took := <-done:
		if took > shutdownBudget {
			t.Errorf("Close took %s, past its own %s budget", took, shutdownBudget)
		}
	case <-time.After(shutdownBudget + 2*time.Second):
		t.Fatal("Close is waiting out the retry backoff instead of cancelling it")
	}
}

// Close has to be safe to call on a manager whose supervisors are running but
// which never got a connection up, and safe to call twice.
func TestClose_IsIdempotent(t *testing.T) {
	m := NewManager()
	m.Start(context.Background(), map[string]config.MCPServerCfg{"helper": helperCfg()})
	awaitState(t, m, "helper", StateConnected)

	m.Close()
	m.Close()
}

func TestAnswered(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		// The case this function exists for: plenty of servers never
		// implemented ping. Treating their refusal as death would reconnect
		// them on every health check forever.
		{"method not found", mcp.ErrMethodNotFound, true},
		{"some other JSON-RPC error", errors.New("internal error"), true},
		{"transport failure", &transport.Error{Err: errors.New("broken pipe")}, false},
		{"wrapped transport failure", fmt.Errorf("ping: %w", &transport.Error{Err: errors.New("EOF")}), false},
		{"silence", context.DeadlineExceeded, false},
		{"shutting down", context.Canceled, false},
	}
	for _, c := range cases {
		if got := answered(c.err); got != c.want {
			t.Errorf("answered(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestBackoffFor(t *testing.T) {
	saved, savedMax := backoffMin, backoffMax
	backoffMin, backoffMax = time.Second, 60*time.Second
	defer func() { backoffMin, backoffMax = saved, savedMax }()

	// Jitter is ±20%, so each attempt is checked against a band rather than a
	// value. The bands are the un-jittered ramp: 1s, 2s, 4s, … capped at 60s.
	for _, c := range []struct{ attempt, base int }{
		{1, 1}, {2, 2}, {3, 4}, {4, 8}, {7, 60}, {40, 60},
	} {
		base := time.Duration(c.base) * time.Second
		lo, hi := time.Duration(float64(base)*0.8), time.Duration(float64(base)*1.2)
		got := backoffFor(c.attempt)
		if got < lo || got > hi {
			t.Errorf("backoffFor(%d) = %s, want within [%s, %s]", c.attempt, got, lo, hi)
		}
	}

	// A zeroth attempt is not meant to happen, but returning 0 would turn the
	// retry timer into a spin loop, so it must not.
	if got := backoffFor(0); got <= 0 {
		t.Errorf("backoffFor(0) = %s, want a positive wait", got)
	}
}

func TestShouldWarn(t *testing.T) {
	// Loud while it is still news, then once every ten attempts: a server left
	// down overnight writes a handful of lines, not thousands.
	want := map[int]bool{1: true, 2: true, 3: true, 4: false, 9: false, 10: true, 11: false, 20: true}
	for attempt, expect := range want {
		if got := shouldWarn(attempt); got != expect {
			t.Errorf("shouldWarn(%d) = %v, want %v", attempt, got, expect)
		}
	}
}

func TestHealthInterval(t *testing.T) {
	m := NewManager()
	s := &supervisor{name: "srv", m: m}

	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"", defaultHealthInterval},
		{"45s", 45 * time.Second},
		// Zero is a real answer here — "never ping this one" — unlike a call
		// timeout, where it would mean "give the call no time at all".
		{"0s", 0},
		{"nonsense", defaultHealthInterval},
		{"-5s", defaultHealthInterval},
	}
	for _, c := range cases {
		m.remember("srv", config.MCPServerCfg{Transport: "stdio", Command: "x", HealthInterval: c.raw})
		if got := s.healthInterval(); got != c.want {
			t.Errorf("healthInterval(%q) = %s, want %s", c.raw, got, c.want)
		}
	}
}
