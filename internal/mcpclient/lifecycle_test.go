package mcpclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/config"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type lifecycleUpstream struct {
	cfg                                config.MCPServerCfg
	initializes, deletes, pings, calls atomic.Int32
	deleteStatus                       atomic.Int32
}

func newLifecycleUpstream(t *testing.T, tool string, initHook func(*http.Request), callHook func(context.Context), deleteHook ...func(context.Context)) *lifecycleUpstream {
	t.Helper()
	u := &lifecycleUpstream{}
	upstream := server.NewMCPServer(tool, "1", server.WithToolCapabilities(true))
	upstream.AddTool(mcp.NewTool(tool), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		u.calls.Add(1)
		if callHook != nil {
			callHook(ctx)
		}
		return mcp.NewToolResultText(tool), nil
	})
	protocol := server.NewStreamableHTTPServer(upstream)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			u.deletes.Add(1)
			if len(deleteHook) != 0 {
				deleteHook[0](r.Context())
			}
			if status := u.deleteStatus.Load(); status != 0 {
				w.WriteHeader(int(status))
				return
			}
		}
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"method":"initialize"`)) {
				u.initializes.Add(1)
				if initHook != nil {
					initHook(r)
				}
			}
			if bytes.Contains(body, []byte(`"method":"ping"`)) {
				u.pings.Add(1)
			}
		}
		protocol.ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)
	u.cfg = config.MCPServerCfg{Transport: "streamable-http", URL: h.URL, HealthInterval: "0s"}
	return u
}

func newLifecycleManager(t *testing.T, defs map[string]config.MCPServerCfg, capture ...func(string) func(context.Context, RuntimeStatus)) (*MCPClientManager, *server.MCPServer) {
	t.Helper()
	m := NewManager()
	agg := server.NewMCPServer("proxy", "1", server.WithToolCapabilities(true))
	m.RegisterToolsToServer(agg)
	if len(capture) != 0 {
		m.StartWithDeferredCleanup(context.Background(), defs, config.ExecModeLocal, capture[0])
	} else {
		m.Start(context.Background(), defs)
	}
	t.Cleanup(m.Close)
	return m, agg
}

func waitLifecycle(t *testing.T, check func() bool, detail string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", detail)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitLifecycleSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not reach its barrier")
	}
}

func blockedTool() (func(context.Context), <-chan struct{}, func()) {
	entered, release := make(chan struct{}), make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	return func(ctx context.Context) {
		enterOnce.Do(func() { close(entered) })
		select {
		case <-release:
		case <-ctx.Done():
		}
	}, entered, func() { releaseOnce.Do(func() { close(release) }) }
}

func startProxyCall(h server.ToolHandlerFunc) <-chan *mcp.CallToolResult {
	done := make(chan *mcp.CallToolResult, 1)
	go func() { result, _ := h(context.Background(), mcp.CallToolRequest{}); done <- result }()
	return done
}

func expectProxyResult(t *testing.T, done <-chan *mcp.CallToolResult, wantError bool) {
	t.Helper()
	select {
	case result := <-done:
		if result == nil || result.IsError != wantError {
			t.Fatalf("unexpected call response: %+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call never returned")
	}
}

func TestApplyServerDrainsWithoutAffectingOtherServices(t *testing.T) {
	for _, action := range []string{"disable", "replace", "delete"} {
		t.Run(action, func(t *testing.T) {
			hook, entered, release := blockedTool()
			old := newLifecycleUpstream(t, "old", nil, hook)
			next := newLifecycleUpstream(t, "next", nil, nil)
			other := newLifecycleUpstream(t, "other", nil, nil)
			m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"managed": old.cfg, "other": other.cfg})
			defer release()
			awaitTool(t, agg, "managed_old", true)
			awaitTool(t, agg, "other_other", true)
			before := m.mustRuntime("managed")
			h := agg.GetTool("managed_old").Handler
			call := startProxyCall(h)
			waitLifecycleSignal(t, entered)
			var cfg *config.MCPServerCfg
			switch action {
			case "disable":
				copy := old.cfg
				copy.Enabled = boolPtr(false)
				cfg = &copy
			case "replace":
				cfg = &next.cfg
			}
			p, err := m.Preview("managed", cfg)
			if err != nil || !p.RequiresDrain || p.Active != 1 || m.Count("managed", "managed", "other") != 1 {
				t.Fatalf("unexpected preview: %+v (%v)", p, err)
			}
			result := make(chan ApplyResult, 1)
			applyErr := make(chan error, 1)
			go func() {
				out, err := m.ApplyServer(context.Background(), "managed", cfg)
				result <- out
				applyErr <- err
			}()
			waitLifecycle(t, func() bool { st := m.mustRuntime("managed"); return st.Draining && !st.AdmissionOpen }, "closed admission")
			expectProxyResult(t, startProxyCall(h), true)
			expectProxyResult(t, startProxyCall(agg.GetTool("other_other").Handler), false)
			if old.deletes.Load() != 0 || next.initializes.Load() != 0 || other.initializes.Load() != 1 {
				t.Fatal("drain closed the old session, connected the target early, or affected another server")
			}
			release()
			expectProxyResult(t, call, false)
			out := <-result
			if err := <-applyErr; err != nil || !out.DefinitionApplied || !out.AdmissionApplied || !out.PolicyApplied || !out.Reclaimed || out.Generation <= before.Generation || out.Active != 0 {
				t.Fatalf("unexpected apply result: %+v (%v)", out, err)
			}
			if old.deletes.Load() != 1 || old.calls.Load() != 1 {
				t.Fatal("old connection was not reclaimed exactly once or call was replayed")
			}
			awaitTool(t, agg, "managed_old", false)
			if action == "replace" {
				awaitTool(t, agg, "managed_next", true)
				if next.initializes.Load() != 1 {
					t.Fatal("replacement initialized more than once")
				}
			}
			if action == "delete" {
				if !out.Deleted || len(m.Statuses()) != 1 {
					t.Fatalf("delete did not remove definition: %+v", out)
				}
				added, err := m.ApplyServer(context.Background(), "managed", &old.cfg)
				if err != nil || added.Generation <= out.Generation {
					t.Fatalf("re-add did not advance generation: %+v (%v)", added, err)
				}
				awaitTool(t, agg, "managed_old", true)
				expectProxyResult(t, startProxyCall(h), true) // old registry dispatch cannot cross incarnations
			}
		})
	}
}

func TestStagedReplacementWaitsForResultBeforeStarting(t *testing.T) {
	old := newLifecycleUpstream(t, "old", nil, nil)
	next := newLifecycleUpstream(t, "next", nil, nil)
	m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": old.cfg})
	awaitTool(t, agg, "x_old", true)
	oldHandler := agg.GetTool("x_old").Handler
	intentErr := errors.New("retirement intent was not stored")
	apply := func(intent func(RetirementEvidence) error) (ApplyResult, error) {
		return m.ApplyServerStaged(t.Context(), "x", &next.cfg, nil, nil, ReplacementHooks{
			BeforeRetire: intent, HoldActivation: true,
		})
	}
	if _, err := apply(func(e RetirementEvidence) error {
		if !e.NoLocalProcess || old.deletes.Load() != 0 || m.mustRuntime("x").AdmissionOpen {
			t.Fatal("retirement intent did not precede closing the old session")
		}
		return intentErr
	}); !errors.Is(err, intentErr) {
		t.Fatal(err)
	}
	expectProxyResult(t, startProxyCall(oldHandler), false)
	result, err := apply(func(e RetirementEvidence) error {
		if !e.NoLocalProcess || old.deletes.Load() != 0 || next.initializes.Load() != 0 {
			t.Fatal("a session changed before recording intent")
		}
		return nil
	})
	if err != nil || result.Activate == nil || result.AdmissionOpen || result.Connecting || old.deletes.Load() != 1 || next.initializes.Load() != 0 {
		t.Fatalf("unexpected uncommitted replacement: %+v (%v)", result, err)
	}
	awaitTool(t, agg, "x_old", false)
	expectProxyResult(t, startProxyCall(oldHandler), true)
	if _, err := m.ApplyServer(t.Context(), "x", &next.cfg); !errors.Is(err, ErrLifecycleBusy) {
		t.Fatalf("another lifecycle attempt crossed the result barrier: %v", err)
	}
	result.Activate()
	result.Activate()
	awaitTool(t, agg, "x_next", true)
	if old.deletes.Load() != 1 || next.initializes.Load() != 1 || old.calls.Load() != 1 {
		t.Fatal("staged replacement repeated a session or replayed a call")
	}
}

func TestStagedModeOpeningWaitsForResult(t *testing.T) {
	u := newLifecycleUpstream(t, "docker", nil, nil)
	u.cfg.Modes = config.MCPModes{config.ExecModeDocker}
	m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": u.cfg})
	results, err := m.SetModeStaged(t.Context(), config.ExecModeDocker)
	result := results["x"]
	if err != nil || result.Activate == nil || result.AdmissionOpen || result.Connecting || u.initializes.Load() != 0 {
		t.Fatalf("mode opened admission before settlement: %+v (%v)", result, err)
	}
	result.Activate()
	awaitTool(t, agg, "x_docker", true)
	if u.initializes.Load() != 1 {
		t.Fatal("mode opening initialized more than one session")
	}
}

func TestApplyServerDrainTimeout(t *testing.T) {
	for _, action := range []string{"replace", "disable", "delete", "mode"} {
		t.Run(action, func(t *testing.T) {
			hook, entered, release := blockedTool()
			old := newLifecycleUpstream(t, "old", nil, hook)
			old.cfg.Modes = config.MCPModes{config.ExecModeLocal}
			next := newLifecycleUpstream(t, "next", nil, nil)
			m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": old.cfg})
			defer release()
			awaitTool(t, agg, "x_old", true)
			before := m.mustRuntime("x")
			h := agg.GetTool("x_old").Handler
			call := startProxyCall(h)
			waitLifecycleSignal(t, entered)
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			var out ApplyResult
			var err error
			switch action {
			case "replace":
				out, err = m.ApplyServer(ctx, "x", &next.cfg)
			case "disable":
				out, err = m.SetEnabledContext(ctx, "x", false)
			case "delete":
				out, err = m.ApplyServer(ctx, "x", nil)
			case "mode":
				var results map[string]ApplyResult
				results, err = m.SetMode(ctx, config.ExecModeDocker)
				out = results["x"]
			}
			if !errors.Is(err, context.DeadlineExceeded) || out.Reclaimed || out.Active != 1 || old.deletes.Load() != 0 {
				t.Fatalf("did not honor drain deadline: %+v (%v)", out, err)
			}
			if action == "replace" {
				if out.DefinitionApplied || out.Draining || !out.AdmissionOpen || out.Generation != before.Generation {
					t.Fatalf("replacement did not roll back: %+v", out)
				}
			} else {
				if !out.DefinitionApplied || !out.AdmissionApplied || !out.ReclaimPending || out.AdmissionOpen {
					t.Fatalf("closure was not committed: %+v", out)
				}
				awaitTool(t, agg, "x_old", false)
				expectProxyResult(t, startProxyCall(h), true)
			}
			release()
			expectProxyResult(t, call, false)
			if action == "replace" {
				expectProxyResult(t, startProxyCall(h), false)
				if old.deletes.Load() != 0 || next.initializes.Load() != 0 {
					t.Fatal("timed-out replacement ran later")
				}
			} else {
				waitLifecycle(t, func() bool { st := m.mustRuntime("x"); return st.Reclaimed && !st.ReclaimPending }, "automatic retirement")
				st := m.mustRuntime("x")
				if st.AdmissionOpen || st.Generation != out.Generation || old.deletes.Load() != 1 || old.initializes.Load() != 1 {
					t.Fatalf("bad deferred retirement: %+v", st)
				}
			}
		})
	}
}

func TestApplyServerEmptyStartAndLateOldGeneration(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	old := newLifecycleUpstream(t, "old", func(*http.Request) { enteredOnce.Do(func() { close(entered) }); <-release }, nil)
	next := newLifecycleUpstream(t, "next", nil, nil)
	m, agg := newLifecycleManager(t, nil)
	defer unblock()
	added, err := m.ApplyServer(context.Background(), "first", &old.cfg)
	if err != nil || !added.DefinitionApplied || !added.AdmissionOpen {
		t.Fatalf("first definition: %+v (%v)", added, err)
	}
	waitLifecycleSignal(t, entered)
	m.mu.RLock()
	oldTicket := m.lifetimes["first"].epoch
	m.mu.RUnlock()
	deleted, err := m.ApplyServer(context.Background(), "first", nil)
	if err != nil || !deleted.Deleted || !deleted.Reclaimed {
		t.Fatalf("delete during connect: %+v (%v)", deleted, err)
	}
	readded, err := m.ApplyServer(context.Background(), "first", &next.cfg)
	if err != nil || readded.Generation <= deleted.Generation {
		t.Fatalf("re-add: %+v (%v)", readded, err)
	}
	unblock()
	if err := m.connectGeneration(context.Background(), "first", oldTicket, false); !errors.Is(err, errAdmissionClosed) {
		t.Fatalf("old ticket can still connect: %v", err)
	}
	awaitTool(t, agg, "first_next", true)
	if agg.GetTool("first_old") != nil || old.initializes.Load() != 1 {
		t.Fatal("old generation was republished")
	}
}

func TestApplyServerHotTimeoutPolicies(t *testing.T) {
	hook, entered, release := blockedTool()
	u := newLifecycleUpstream(t, "work", nil, hook)
	u.cfg.CallTimeout = "5s"
	m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": u.cfg})
	defer release()
	awaitTool(t, agg, "x_work", true)
	before := statusOf(t, m, "x").ConnectedAt
	h := agg.GetTool("x_work").Handler
	old := startProxyCall(h)
	waitLifecycleSignal(t, entered)
	cfg := u.cfg
	cfg.CallTimeout, cfg.InitTimeout, cfg.HealthInterval = "40ms", "10ms", "5ms"
	out, err := m.ApplyServer(context.Background(), "x", &cfg)
	if err != nil || !out.PolicyApplied || out.Active != 1 || !out.AdmissionOpen {
		t.Fatalf("hot update: %+v (%v)", out, err)
	}
	expectProxyResult(t, startProxyCall(h), true)
	select {
	case <-old:
		t.Fatal("an existing call inherited the new timeout")
	default:
	}
	waitLifecycle(t, func() bool { return u.pings.Load() > 0 }, "new health timer")
	cfg.HealthInterval = "0s"
	if _, err := m.ApplyServer(context.Background(), "x", &cfg); err != nil {
		t.Fatal(err)
	}
	release()
	expectProxyResult(t, old, false)
	if !statusOf(t, m, "x").ConnectedAt.Equal(before) || u.initializes.Load() != 1 || u.deletes.Load() != 0 {
		t.Fatal("policy update reconnected the service")
	}
}

func TestStagedHotPolicyWaitsForDurableActivation(t *testing.T) {
	for _, activate := range []bool{false, true} {
		t.Run(fmt.Sprintf("activate=%t", activate), func(t *testing.T) {
			hook, entered, release := blockedTool()
			u := newLifecycleUpstream(t, "work", nil, hook)
			u.cfg.CallTimeout = "5s"
			other := newLifecycleUpstream(t, "other", nil, nil)
			m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": u.cfg, "other": other.cfg})
			defer release()
			awaitTool(t, agg, "x_work", true)
			awaitTool(t, agg, "other_other", true)
			before := m.mustRuntime("x")
			h := agg.GetTool("x_work").Handler
			accepted := startProxyCall(h)
			waitLifecycleSignal(t, entered)
			cfg := u.cfg
			cfg.CallTimeout, cfg.InitTimeout, cfg.HealthInterval = "40ms", "10ms", "5ms"
			out, err := m.ApplyServerStaged(t.Context(), "x", &cfg, nil, nil, ReplacementHooks{HoldActivation: true})
			if err != nil || out.Activate == nil || !out.PolicyApplied || out.Active != 1 || !out.AdmissionOpen {
				t.Fatalf("stage: %+v (%v)", out, err)
			}
			checkTimeout := func(want time.Duration) {
				t.Helper()
				timeout, done, err := m.admitCall("x", 0)
				if err != nil {
					t.Fatal(err)
				}
				done()
				if timeout != want {
					t.Fatalf("new call timeout=%s, want %s", timeout, want)
				}
			}
			checkTimeout(5 * time.Second)
			if m.mustRuntime("x").Generation != before.Generation || u.pings.Load() != 0 {
				t.Fatal("staged policy changed the live generation or health timer")
			}
			if _, err := m.ApplyServer(t.Context(), "x", &cfg); !errors.Is(err, ErrLifecycleBusy) {
				t.Fatalf("pending policy accepted a competing update: %v", err)
			}
			expectProxyResult(t, startProxyCall(agg.GetTool("other_other").Handler), false)
			cfg.CallTimeout = "1ns"
			if activate {
				out.Activate()
				out.Activate()
				checkTimeout(40 * time.Millisecond)
				if m.mustRuntime("x").Generation != before.Generation+1 {
					t.Fatal("activation was not exactly once")
				}
				expectProxyResult(t, startProxyCall(h), true)
				waitLifecycle(t, func() bool { return u.pings.Load() > 0 }, "committed health timer")
			} else {
				checkTimeout(5 * time.Second)
			}
			select {
			case <-accepted:
				t.Fatal("an admitted call inherited the staged timeout")
			default:
			}
			release()
			expectProxyResult(t, accepted, false)
			if u.initializes.Load() != 1 || u.deletes.Load() != 0 {
				t.Fatal("staged hot policy reconnected the service")
			}
		})
	}
}

func TestApplyServerHotInitTimeoutKeepsExistingAttempt(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(fmt.Sprintf("staged=%t", staged), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			var attempts atomic.Int32
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			u := newLifecycleUpstream(t, "work", func(r *http.Request) {
				if attempts.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
					}
				} else {
					<-r.Context().Done()
				}
			}, nil)
			u.cfg.InitTimeout = "5s"
			m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": u.cfg})
			defer unblock()
			waitLifecycleSignal(t, entered)
			cfg := u.cfg
			cfg.InitTimeout = "25ms"
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			out, err := m.ApplyServerStaged(ctx, "x", &cfg, nil, nil, ReplacementHooks{HoldActivation: staged})
			if err != nil || !out.PolicyApplied || !out.Connecting || (out.Activate != nil) != staged {
				t.Fatalf("init update waited on or interrupted the handshake: %+v (%v)", out, err)
			}
			if staged {
				installed, _ := m.configFor("x")
				if installed.InitTimeout != "5s" {
					t.Fatal("unsettled initialization policy became installed")
				}
				out.Activate()
			}
			// The original handshake must outlast the newly installed 25ms budget.
			<-time.After(100 * time.Millisecond)
			unblock()
			awaitTool(t, agg, "x_work", true)
			if u.initializes.Load() != 1 {
				t.Fatal("existing attempt was replaced")
			}
			if _, err := m.ReconnectContext(context.Background(), "x"); err != nil {
				t.Fatal(err)
			}
			deadline := time.After(2 * time.Second)
			for {
				if statusOf(t, m, "x").Attempts > 0 {
					break
				}
				select {
				case <-deadline:
					t.Fatal("next attempt did not adopt the shorter init budget")
				case <-time.After(5 * time.Millisecond):
				}
			}
		})
	}
}

func TestStagedClosedPolicyDoesNotBlockSubsequentModeApply(t *testing.T) {
	u := newLifecycleUpstream(t, "work", nil, nil)
	u.cfg.Modes = config.MCPModes{config.ExecModeLocal}
	m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": u.cfg})
	awaitTool(t, agg, "x_work", true)
	if _, err := m.SetModeStaged(t.Context(), config.ExecModeDocker); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		out, err := m.ApplyServerStaged(t.Context(), "x", &u.cfg, nil, nil, ReplacementHooks{HoldActivation: true})
		if err != nil || out.Activate != nil || out.AdmissionOpen || !out.Reclaimed {
			t.Fatalf("closed policy left an activation hold: %+v (%v)", out, err)
		}
	}
	opened, err := m.SetModeStaged(t.Context(), config.ExecModeLocal)
	if err != nil || opened["x"].Activate == nil {
		t.Fatalf("reopening mode: %+v (%v)", opened, err)
	}
	if _, done, err := m.admitCall("x", 0); err == nil {
		done()
		t.Fatal("reopening admitted calls before settlement")
	}
	opened["x"].Activate()
	awaitTool(t, agg, "x_work", true)
	if u.initializes.Load() != 2 || u.deletes.Load() != 1 {
		t.Fatal("closed policy touched the retired upstream")
	}
}

func TestStagedHotPolicyCannotReviveAClosedMode(t *testing.T) {
	u := newLifecycleUpstream(t, "work", nil, nil)
	u.cfg.CallTimeout = "5s"
	u.cfg.Modes = config.MCPModes{config.ExecModeLocal}
	m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": u.cfg})
	awaitTool(t, agg, "x_work", true)
	cfg := u.cfg
	cfg.CallTimeout, cfg.HealthInterval = "40ms", "5ms"
	out, err := m.ApplyServerStaged(t.Context(), "x", &cfg, nil, nil, ReplacementHooks{HoldActivation: true})
	if err != nil || out.Activate == nil {
		t.Fatalf("stage: %+v (%v)", out, err)
	}
	closed, err := m.SetModeStaged(t.Context(), config.ExecModeDocker)
	if err != nil || closed["x"].AdmissionOpen || !closed["x"].Reclaimed {
		t.Fatalf("closing mode: %+v (%v)", closed, err)
	}
	out.Activate()
	out.Activate()
	installed, _ := m.configFor("x")
	if installed.CallTimeout != "5s" || installed.HealthInterval != "0s" || m.mustRuntime("x").AdmissionOpen {
		t.Fatal("stale activation restored an uncommitted policy or reopened the closed mode")
	}
	opened, err := m.SetModeStaged(t.Context(), config.ExecModeLocal)
	if err != nil || opened["x"].Activate == nil {
		t.Fatalf("reopening mode: %+v (%v)", opened, err)
	}
	opened["x"].Activate()
	awaitTool(t, agg, "x_work", true)
	if u.initializes.Load() != 2 || u.deletes.Load() != 1 || u.pings.Load() != 0 {
		t.Fatal("reopening did not retain the installed policy and exact session lifecycle")
	}
}

func TestApplyStdioPreparesAndReapsBeforeReplacement(t *testing.T) {
	cfg := helperCfg()
	m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": cfg})
	awaitTool(t, agg, "x_echo", true)
	m.mu.RLock()
	old := m.clients["x"].cmd
	m.mu.RUnlock()
	invalid := cfg
	invalid.Command = "/this-path-does-not-exist/mcp"
	out, err := m.ApplyServer(context.Background(), "x", &invalid)
	if err == nil || out.DefinitionApplied || !out.AdmissionOpen || agg.GetTool("x_echo") == nil {
		t.Fatalf("failed preflight changed live stdio: %+v (%v)", out, err)
	}
	cfg.Env["REPLACEMENT"] = "1"
	out, err = m.ApplyServer(context.Background(), "x", &cfg)
	if err != nil || !out.Reclaimed || old.ProcessState == nil {
		t.Fatalf("replacement returned before old stdio was reaped: %+v (%v)", out, err)
	}
	awaitTool(t, agg, "x_echo", true)
	m.mu.RLock()
	newProcess := m.clients["x"].cmd
	m.mu.RUnlock()
	if old.Process.Pid == newProcess.Process.Pid {
		t.Fatal("replacement did not start a new process")
	}
}

type stoppedComputer struct{ recordingComputer }

func (*stoppedComputer) Running() bool { return false }

func TestApplyManagedDoesNotWakeStoppedComputer(t *testing.T) {
	u := newLifecycleUpstream(t, "work", nil, nil)
	m, agg := newLifecycleManager(t, nil)
	computer := &stoppedComputer{}
	if err := m.BindComputer("x", computer); err != nil {
		t.Fatal(err)
	}
	out, err := m.ApplyServer(context.Background(), "x", &u.cfg)
	if err != nil || !out.DefinitionApplied {
		t.Fatalf("managed definition: %+v (%v)", out, err)
	}
	if err := m.ResumeComputers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if computer.acquires.Load() != 0 || u.initializes.Load() != 0 {
		t.Fatal("maintenance woke a stopped Computer")
	}
	if _, err := m.ReconnectContext(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	awaitTool(t, agg, "x_work", true)
	if computer.acquires.Load() != 1 {
		t.Fatal("explicit reconnect did not acquire one Computer Pin")
	}
	expectProxyResult(t, startProxyCall(agg.GetTool("x_work").Handler), false)
	if computer.active.Load() != 0 || computer.acquires.Load() != 2 {
		t.Fatal("real call did not hold and release its own Pin")
	}
}

func TestReconnectInstalledNeverWakesComputer(t *testing.T) {
	u := newLifecycleUpstream(t, "work", nil, nil)
	m, agg := newLifecycleManager(t, nil)
	computer := &onDemandComputer{}
	computer.running.Store(true)
	if err := m.BindComputer("x", computer); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := m.ApplyServer(ctx, "x", &u.cfg); err != nil {
		t.Fatal(err)
	}
	awaitTool(t, agg, "x_work", true)
	if err := m.SuspendComputers(ctx); err != nil {
		t.Fatal(err)
	}
	computer.running.Store(false)
	before := m.mustRuntime("x")
	out, err := m.ReconnectInstalled(ctx, "x", before.Generation, 0, nil)
	if err != nil || !out.DefinitionApplied || out.State != StateSuspended || agg.GetTool("x_work") == nil {
		t.Fatalf("cold reconnect: %+v (%v)", out, err)
	}
	if _, err := m.ReconnectInstalled(ctx, "x", before.Generation, 0, nil); !errors.Is(err, ErrReconnectChanged) {
		t.Fatalf("stale generation: %v", err)
	}
	// Shut down the supervisor before reading counters so a queued legacy wake
	// could not be mistaken for a later ComputerReady or a real tool call.
	m.Close()
	if computer.acquires.Load() != 0 || u.initializes.Load() != 1 {
		t.Fatal("installed reconnect woke a stopped Computer or attempted a second handshake")
	}
}

func TestReconnectInstalledRejectsExpandedImpactAndDoesNotReplayTimeout(t *testing.T) {
	u := newLifecycleUpstream(t, "work", nil, nil)
	other := newLifecycleUpstream(t, "other", nil, nil)
	m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": u.cfg, "other": other.cfg})
	awaitTool(t, agg, "x_work", true)
	awaitTool(t, agg, "other_other", true)
	before := m.mustRuntime("x")
	_, release, err := m.admitCall("x", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := m.ReconnectInstalled(context.Background(), "x", before.Generation, 0, nil); !errors.Is(err, ErrReconnectChanged) {
		t.Fatalf("expanded impact: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	out, err := m.ReconnectInstalled(ctx, "x", before.Generation, 1, func() error {
		t.Fatal("timed-out drain tried to retire the connection")
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || out.DefinitionApplied || !out.AdmissionOpen {
		t.Fatalf("drain timeout: %+v (%v)", out, err)
	}
	release()
	if m.mustRuntime("x").Generation != before.Generation || u.deletes.Load() != 0 || other.deletes.Load() != 0 || other.initializes.Load() != 1 || agg.GetTool("x_work") == nil {
		t.Fatal("timeout changed the installed connection or its unrelated neighbor")
	}
	boundaryErr := errors.New("retirement not authorized")
	out, err = m.ReconnectInstalled(context.Background(), "x", before.Generation, 0, func() error { return boundaryErr })
	if !errors.Is(err, boundaryErr) || !out.AdmissionOpen || out.Generation != before.Generation || u.deletes.Load() != 0 || agg.GetTool("x_work") == nil {
		t.Fatalf("refused retirement changed the old connection: %+v (%v)", out, err)
	}
	out, err = m.ReconnectInstalled(context.Background(), "x", before.Generation, 0, nil)
	if err != nil || !out.DefinitionApplied || out.Generation == before.Generation || u.deletes.Load() != 1 {
		t.Fatalf("explicit reconnect did not retire the installed connection: %+v (%v)", out, err)
	}
	awaitTool(t, agg, "x_work", true)
	if u.initializes.Load() != 2 || other.deletes.Load() != 0 || other.initializes.Load() != 1 || agg.GetTool("other_other") == nil {
		t.Fatal("successful reconnect did not limit the effect to the selected service")
	}
}

func TestApplyServerWithComputerPreparesProposedBinding(t *testing.T) {
	u := newLifecycleUpstream(t, "work", nil, nil)
	m, agg := newLifecycleManager(t, nil)
	cold := &stoppedComputer{}
	cfg := u.cfg
	cfg.BearerTokenFile = filepath.Join(t.TempDir(), "token")
	ctx := context.Background()
	out, err := m.ApplyServerWithComputer(ctx, "x", &cfg, cold, nil)
	if err != nil || !out.DefinitionApplied || m.computerFor("x") != cold || cold.acquires.Load() != 0 {
		t.Fatalf("a cold target must not require a token or wake: %+v (%v)", out, err)
	}
	writeToken := func() {
		if err := os.WriteFile(cfg.BearerTokenFile, []byte("fake-token"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeToken()
	if _, err := m.ReconnectContext(ctx, "x"); err != nil {
		t.Fatal(err)
	}
	awaitTool(t, agg, "x_work", true)
	h := agg.GetTool("x_work").Handler
	if err := os.Remove(cfg.BearerTokenFile); err != nil {
		t.Fatal(err)
	}
	out, err = m.ApplyServerWithComputer(ctx, "x", &cfg, nil, nil)
	if !errors.Is(err, os.ErrNotExist) || out.DefinitionApplied || !out.AdmissionOpen || m.computerFor("x") != cold || u.deletes.Load() != 0 {
		t.Fatalf("target preflight must validate the unmanaged token and leave the old binding alone: %+v (%v)", out, err)
	}
	expectProxyResult(t, startProxyCall(h), false)
	acquires := cold.acquires.Load()
	writeToken()
	out, err = m.ApplyServerWithComputer(ctx, "x", &cfg, nil, func() error {
		return errors.New("a temporary admission pause must not invoke the deny hook")
	})
	if err != nil || !out.DefinitionApplied || m.computerFor("x") != nil || u.deletes.Load() != 1 {
		t.Fatalf("binding-only change did not replace the connection: %+v (%v)", out, err)
	}
	awaitTool(t, agg, "x_work", true)
	expectProxyResult(t, startProxyCall(h), true)
	expectProxyResult(t, startProxyCall(agg.GetTool("x_work").Handler), false)
	if st := statusOf(t, m, "x"); st.Associated || st.ContainerID != "" || cold.acquires.Load() != acquires {
		t.Fatalf("unmanaged call retained or acquired the old Computer: %+v", st)
	}
}

func TestApplyServerWithComputerDrainAbortsBindingChange(t *testing.T) {
	hook, entered, release := blockedTool()
	u := newLifecycleUpstream(t, "work", nil, hook)
	m, agg := newLifecycleManager(t, nil)
	defer release()
	old, next := &recordingComputer{}, &recordingComputer{}
	if _, err := m.ApplyServerWithComputer(context.Background(), "x", &u.cfg, old, nil); err != nil {
		t.Fatal(err)
	}
	awaitTool(t, agg, "x_work", true)
	h := agg.GetTool("x_work").Handler
	call := startProxyCall(h)
	waitLifecycleSignal(t, entered)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := m.ApplyServerWithComputer(ctx, "x", &u.cfg, next, nil)
		finished <- err
	}()
	waitLifecycle(t, func() bool { return m.mustRuntime("x").Draining }, "binding drain")
	if m.computerFor("x") != old || old.active.Load() != 1 || next.acquires.Load() != 0 {
		t.Fatal("binding or in-flight Pin switched before drain")
	}
	cancel()
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled drain, got %v", err)
	}
	if !m.mustRuntime("x").AdmissionOpen || m.computerFor("x") != old || u.deletes.Load() != 0 {
		t.Fatal("canceled replacement changed the old session or binding")
	}
	release()
	expectProxyResult(t, call, false)
	expectProxyResult(t, startProxyCall(h), false)
	if _, err := m.ApplyServerWithComputer(context.Background(), "x", &u.cfg, next, nil); err != nil {
		t.Fatal(err)
	}
	awaitTool(t, agg, "x_work", true)
	expectProxyResult(t, startProxyCall(agg.GetTool("x_work").Handler), false)
	if m.computerFor("x") != next || old.acquires.Load() != 2 || next.acquires.Load() != 1 {
		t.Fatal("replacement calls did not switch to the new Computer")
	}
}

func TestApplyServerWithComputerConfirmsDeleteBeforeRetiring(t *testing.T) {
	callHook, callEntered, finishCall := blockedTool()
	u := newLifecycleUpstream(t, "work", nil, callHook)
	m, agg := newLifecycleManager(t, nil)
	defer finishCall()
	old := &recordingComputer{}
	ctx := context.Background()
	if _, err := m.ApplyServerWithComputer(ctx, "x", &u.cfg, old, nil); err != nil {
		t.Fatal(err)
	}
	awaitTool(t, agg, "x_work", true)
	h := agg.GetTool("x_work").Handler
	inFlight := startProxyCall(h)
	waitLifecycleSignal(t, callEntered)
	drainCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	hookEntered, hookRelease := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(hookRelease) }) }
	defer release()
	finished := make(chan error, 1)
	go func() {
		_, err := m.ApplyServerWithComputer(drainCtx, "x", nil, nil, func() error {
			st := m.mustRuntime("x") // would deadlock if the hook held m.mu
			if st.AdmissionOpen || !st.Deleted || !st.ReclaimPending || agg.GetTool("x_work") != nil {
				t.Errorf("hook saw unverified denial: %+v", st)
			}
			close(hookEntered)
			<-hookRelease
			return nil
		})
		finished <- err
	}()
	waitLifecycleSignal(t, hookEntered)
	expectProxyResult(t, startProxyCall(h), true)
	if u.deletes.Load() != 0 || m.computerFor("x") != old {
		t.Fatal("retired or unbound before publication was confirmed")
	}
	if _, err := m.SetMode(ctx, config.ExecModeDocker); !errors.Is(err, ErrLifecycleBusy) {
		t.Fatalf("publication did not hold the lifecycle gate: %v", err)
	}
	cancel()
	release()
	if err := <-finished; !errors.Is(err, context.Canceled) || !m.mustRuntime("x").ReclaimPending || m.computerFor("x") != old || old.active.Load() != 1 {
		t.Fatalf("verified delete did not defer retirement with the old Pin intact: %v", err)
	}
	finishCall()
	expectProxyResult(t, inFlight, false)
	waitLifecycle(t, func() bool { return m.mustRuntime("x").Reclaimed }, "deferred binding retirement")
	if m.computerFor("x") != nil || u.deletes.Load() != 1 {
		t.Fatal("deferred delete did not drop the old binding and session")
	}
	if _, err := m.ApplyServer(ctx, "x", &u.cfg); err != nil {
		t.Fatal(err)
	}
	awaitTool(t, agg, "x_work", true)
	expectProxyResult(t, startProxyCall(agg.GetTool("x_work").Handler), false)
	if old.acquires.Load() != 1 {
		t.Fatal("re-adding a deleted name woke the old Computer")
	}
}

func TestApplyServerWithComputerFailedPublicationRequiresRetry(t *testing.T) {
	u := newLifecycleUpstream(t, "work", nil, nil)
	m, agg := newLifecycleManager(t, nil)
	ctx := context.Background()
	old := &recordingComputer{}
	if _, err := m.ApplyServerWithComputer(ctx, "x", &u.cfg, old, nil); err != nil {
		t.Fatal(err)
	}
	awaitTool(t, agg, "x_work", true)
	disabled := u.cfg
	disabled.Enabled = boolPtr(false)
	journalErr := errors.New("journal unavailable")
	out, err := m.ApplyServerWithComputer(ctx, "x", &disabled, nil, func() error { return journalErr })
	if !errors.Is(err, journalErr) || !out.AdmissionApplied || out.AdmissionOpen || !out.ReclaimPending || out.Reclaimed {
		t.Fatalf("failed confirmation did not leave admission denied and cleanup pending: %+v (%v)", out, err)
	}
	if _, err := m.ApplyServer(ctx, "x", &u.cfg); err == nil {
		t.Fatal("unconfirmed denial was reopened")
	}
	if _, err := m.ApplyServer(ctx, "x", &disabled); err == nil || u.deletes.Load() != 0 || m.computerFor("x") != old {
		t.Fatal("unconfirmed denial was retired or switched bindings")
	}
	var confirmed bool
	out, err = m.ApplyServerWithComputer(ctx, "x", &disabled, nil, func() error {
		confirmed = !m.mustRuntime("x").AdmissionOpen && u.deletes.Load() == 0
		return nil
	})
	if !confirmed || err != nil || !out.Reclaimed || u.deletes.Load() != 1 || m.computerFor("x") != nil {
		t.Fatalf("retry did not confirm before reclaiming: %+v (%v)", out, err)
	}
}

func TestApplyServerWithComputerStagesBindingBeforeModeChange(t *testing.T) {
	old := newLifecycleUpstream(t, "old", nil, nil)
	next := newLifecycleUpstream(t, "next", nil, nil)
	m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": old.cfg})
	awaitTool(t, agg, "x_old", true)
	ctx := context.Background()
	cold := &stoppedComputer{}
	cfg := next.cfg
	cfg.Modes = config.MCPModes{config.ExecModeDocker}
	cfg.BearerTokenFile = filepath.Join(t.TempDir(), "not-created-yet")
	out, err := m.ApplyServerWithComputer(ctx, "x", &cfg, cold, nil)
	if err != nil || !out.Reclaimed || out.AdmissionOpen || m.computerFor("x") != cold {
		t.Fatalf("target binding was not staged while excluded: %+v (%v)", out, err)
	}
	results, err := m.SetMode(ctx, config.ExecModeDocker)
	if out = results["x"]; err != nil || !out.AdmissionOpen || cold.acquires.Load() != 0 || next.initializes.Load() != 0 {
		t.Fatalf("mode did not validate against the new cold binding: %+v (%v)", out, err)
	}
	awaitTool(t, agg, "x_old", false)
}

func TestDeferredCleanupNotifiesOnlyTheRetiredDenialGeneration(t *testing.T) {
	hook, entered, release := blockedTool()
	u := newLifecycleUpstream(t, "work", nil, hook)
	type notification struct {
		operation string
		status    RuntimeStatus
	}
	notified := make(chan notification, 2)
	var operation string
	capture := func(name string) func(context.Context, RuntimeStatus) {
		if name != "x" || operation == "" {
			t.Fatalf("capture ran before denial publication: %q (%q)", name, operation)
		}
		token := operation
		return func(_ context.Context, status RuntimeStatus) { notified <- notification{token, status} }
	}
	m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": u.cfg}, capture)
	defer release()
	awaitTool(t, agg, "x_work", true)
	h := agg.GetTool("x_work").Handler
	call := startProxyCall(h)
	waitLifecycleSignal(t, entered)
	// Exercise two pending generations to prove a waiter cannot report cleanup
	// for a superseded one even when the same old call unblocks both waiters.
	var latest ApplyResult
	for _, id := range []string{"first", "second"} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		result, err := m.ApplyServerWithComputer(ctx, "x", nil, nil, func() error {
			operation = id
			return nil
		})
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || result.Reclaimed || !result.ReclaimPending || result.AdmissionOpen {
			t.Fatalf("expected a denied generation with deferred cleanup: %+v (%v)", result, err)
		}
		latest = result
	}
	operation = "unrelated"
	select {
	case event := <-notified:
		t.Fatalf("cleanup was reported with a live call: %+v", event)
	default:
	}
	expectProxyResult(t, startProxyCall(h), true)
	release()
	expectProxyResult(t, call, false)
	select {
	case event := <-notified:
		if event.operation != "second" || event.status.Generation != latest.Generation || event.status.AdmissionOpen || !event.status.Reclaimed || u.deletes.Load() != 1 {
			t.Fatalf("invalid deferred cleanup proof: %+v", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("verified retirement did not notify its operation")
	}
	m.Close() // wait for both generation waiters before checking for extra events
	select {
	case event := <-notified:
		t.Fatalf("duplicate or superseded cleanup proof: %+v", event)
	default:
	}
}

func TestCloseVerifiesDeferredStdioAfterManagerCancellation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		unverified  bool
		unmatched   bool
		wantReceipt bool
	}{
		{name: "reaped", wantReceipt: true},
		{name: "missing process handle", unverified: true},
		{name: "unmatched generation", unmatched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withCloseTimeout(t, 3*time.Second)
			managerCtx, cancelManager := context.WithCancel(t.Context())
			defer cancelManager()
			m := NewManager()
			t.Cleanup(m.Close)
			type proof struct {
				status RuntimeStatus
				err    error
			}
			notified := make(chan proof, 2)
			m.StartWithDeferredCleanup(managerCtx, map[string]config.MCPServerCfg{"x": helperCfg()}, config.ExecModeLocal,
				func(string) func(context.Context, RuntimeStatus) {
					return func(ctx context.Context, status RuntimeStatus) {
						notified <- proof{status, ctx.Err()}
					}
				})
			awaitState(t, m, "x", StateConnected)
			m.mu.Lock()
			cmd := m.clients["x"].cmd
			if tc.unverified {
				m.clients["x"].cmd = nil
			}
			m.mu.Unlock()
			_, release, err := m.admitCall("x", 0)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			// Cancel after publication but before drain, then stop the manager
			// before releasing the final reference so live reaping cannot win.
			applyCtx, cancelApply := context.WithCancel(t.Context())
			defer cancelApply()
			out, err := m.ApplyServerWithComputer(applyCtx, "x", nil, nil, func() error {
				cancelApply()
				return nil
			})
			if !errors.Is(err, context.Canceled) || !out.ReclaimPending || out.AdmissionOpen {
				t.Fatalf("expected a deferred denial: %+v (%v)", out, err)
			}
			cancelManager()
			if tc.unmatched {
				m.mu.Lock()
				m.lifetimes["x"].generation++
				m.mu.Unlock()
			}
			release()
			m.Close()
			select {
			case p := <-notified:
				if !tc.wantReceipt || p.err != nil || !p.status.Reclaimed || p.status.AdmissionOpen || p.status.Generation != out.Generation || cmd.ProcessState == nil {
					t.Fatalf("unexpected shutdown proof: %+v (%v)", p.status, p.err)
				}
			default:
				if tc.wantReceipt {
					t.Fatal("shutdown returned without reporting verified retirement")
				}
				if status := m.mustRuntime("x"); !status.ReclaimPending || status.Reclaimed || status.AdmissionOpen {
					t.Fatalf("unverified cleanup did not remain pending: %+v", status)
				}
			}
			select {
			case p := <-notified:
				t.Fatalf("duplicate shutdown proof: %+v", p)
			default:
			}
		})
	}
}

func TestCloseJoinsInProgressDeferredRetirement(t *testing.T) {
	for _, failed := range []bool{false, true} {
		name := "verified"
		if failed {
			name = "failed session close"
		}
		t.Run(name, func(t *testing.T) {
			deleteHook, closing, finishClose := blockedTool()
			u := newLifecycleUpstream(t, "work", nil, nil, deleteHook)
			if failed {
				u.deleteStatus.Store(http.StatusServiceUnavailable)
			}
			notified := make(chan RuntimeStatus, 1)
			m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": u.cfg}, func(string) func(context.Context, RuntimeStatus) {
				return func(ctx context.Context, status RuntimeStatus) {
					if ctx.Err() == nil {
						notified <- status
					}
				}
			})
			defer finishClose()
			awaitTool(t, agg, "x_work", true)
			_, release, err := m.admitCall("x", 0)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			applyCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			out, err := m.ApplyServerWithComputer(applyCtx, "x", nil, nil, func() error {
				cancel()
				return nil
			})
			if !errors.Is(err, context.Canceled) || !out.ReclaimPending {
				t.Fatalf("expected deferred cleanup: %+v (%v)", out, err)
			}
			release()
			waitLifecycleSignal(t, closing)
			done := make(chan struct{})
			go func() {
				m.Close()
				close(done)
			}()
			waitLifecycle(t, func() bool {
				m.mu.RLock()
				defer m.mu.RUnlock()
				return m.closed
			}, "shutdown to start")
			finishClose()
			waitLifecycleSignal(t, done)
			select {
			case status := <-notified:
				if failed || !status.Reclaimed || status.Generation != out.Generation {
					t.Fatalf("unexpected shutdown proof: %+v", status)
				}
			default:
				if status := m.mustRuntime("x"); !failed || !status.ReclaimPending || status.CloseError == "" {
					t.Fatalf("missing proof or failed close was not retained: %+v", status)
				}
			}
			if u.deletes.Load() != 1 {
				t.Fatalf("session was closed %d times", u.deletes.Load())
			}
		})
	}
}

func TestStartupCleanupRequiresKnownSafeTransportAndClosedAdmission(t *testing.T) {
	hook, entered, release := blockedTool()
	u := newLifecycleUpstream(t, "work", nil, hook)
	previous, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"deleted": u.cfg})
	defer release()
	awaitTool(t, agg, "deleted_work", true)
	inFlight := startProxyCall(agg.GetTool("deleted_work").Handler)
	waitLifecycleSignal(t, entered)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	result, err := previous.ApplyServer(ctx, "deleted", nil)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || !result.Deleted || !result.ReclaimPending {
		t.Fatalf("expected pending cleanup before restart: %+v (%v)", result, err)
	}
	// Stop the background reclaimer before releasing the last call. Its
	// verification must not carry over into the manager created at startup.
	previous.stopAll()
	release()
	expectProxyResult(t, inFlight, false)
	previous.Close()
	oldDeletes := u.deletes.Load()

	closedHTTP := u.cfg
	closedHTTP.Enabled = boolPtr(false)
	closedStdio := helperCfg()
	closedStdio.Enabled = boolPtr(false)
	m := NewManager()
	t.Cleanup(m.Close)
	if m.StartupCleanupVerified("deleted", "streamable-http") {
		t.Fatal("a manager that has not started cannot prove startup absence")
	}
	m.Start(context.Background(), map[string]config.MCPServerCfg{
		"disabled": closedHTTP, "stdio": closedStdio, "open": u.cfg,
	})
	for _, tc := range []struct {
		name, priorTransport string
		want                 bool
	}{
		{"disabled", "streamable-http", true},
		{"deleted", "streamable-http", true},
		{"open", "streamable-http", false},
		{"stdio", "stdio", false},
		{"disabled", "stdio", false}, // previous definition may differ from the new one
		{"deleted", "stdio", false},
		{"deleted", "", false},
	} {
		if got := m.StartupCleanupVerified(tc.name, tc.priorTransport); got != tc.want {
			t.Errorf("startup proof for %q with previous %q: got %v, want %v", tc.name, tc.priorTransport, got, tc.want)
		}
	}
	if u.deletes.Load() != oldDeletes {
		t.Fatal("startup reconciliation attempted to terminate a prior session without ownership")
	}
}

func TestApplyServerDenialReportsUncertainSessionClose(t *testing.T) {
	for _, action := range []string{"disable", "delete/deferred"} {
		t.Run(action, func(t *testing.T) {
			hook, entered, release := blockedTool()
			u := newLifecycleUpstream(t, "work", nil, hook)
			u.deleteStatus.Store(http.StatusServiceUnavailable)
			notified := make(chan RuntimeStatus, 1)
			captured := false
			m, agg := newLifecycleManager(t, map[string]config.MCPServerCfg{"x": u.cfg}, func(string) func(context.Context, RuntimeStatus) {
				captured = true
				return func(_ context.Context, status RuntimeStatus) { notified <- status }
			})
			defer release()
			awaitTool(t, agg, "x_work", true)
			var target *config.MCPServerCfg
			ctx := context.Background()
			if action == "disable" {
				disabled := u.cfg
				disabled.Enabled = boolPtr(false)
				target = &disabled
			} else {
				call := startProxyCall(agg.GetTool("x_work").Handler)
				waitLifecycleSignal(t, entered)
				cancellable, cancel := context.WithCancel(ctx)
				out, err := m.ApplyServerWithComputer(cancellable, "x", nil, nil, func() error {
					cancel()
					return nil
				})
				if !errors.Is(err, context.Canceled) || out.Reclaimed || !out.ReclaimPending || !out.Deleted {
					t.Fatalf("unexpected deferred delete receipt: %+v (%v)", out, err)
				}
				release()
				expectProxyResult(t, call, false)
				waitLifecycle(t, func() bool { return !m.mustRuntime("x").Draining }, "deferred close result")
				if !captured {
					t.Fatal("the timeout did not capture the pending denial")
				}
			}
			for range 2 {
				out, err := m.ApplyServer(ctx, "x", target)
				if err == nil || out.CloseError == "" || !out.DefinitionApplied || out.AdmissionOpen || out.Reclaimed || !out.ReclaimPending || u.deletes.Load() != 1 {
					t.Fatalf("unverified close appeared reclaimed: %+v (%v)", out, err)
				}
			}
			select {
			case proof := <-notified:
				t.Fatalf("a failed close produced a cleanup receipt: %+v", proof)
			default:
			}
		})
	}
}
