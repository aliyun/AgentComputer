package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/settings"

	"golang.org/x/sys/unix"
)

// wireManagedSettingsRestart is never enabled by Settings, an environment
// variable or an HTTP request. The supervisor explicitly opts in at startup.
func wireManagedSettingsRestart(enabled bool, ctx context.Context, stop context.CancelFunc, service *settings.Service, listener net.Listener, busy *inflight.Gate, drainComputer func(context.Context) error) func(http.Handler) http.Handler {
	if !enabled {
		return func(h http.Handler) http.Handler { return h }
	}
	admission := &restartAdmission{busy: busy, drainComputer: drainComputer}
	service.SetRestartHooks(settings.RestartHooks{
		Context: ctx, Maintenance: busy.Maintenance(), DrainBudget: settingsDrainTimeout,
		Preflight: func(ctx context.Context, current, candidate *config.Config) settings.RestartCheck {
			return preflightSettingsRestart(ctx, listener, current, candidate)
		},
		Drain: admission.drain,
		// Use the existing graceful server shutdown path; never signal another
		// process, invoke systemctl, or arrange an unverified re-exec.
		Stop: func() error { stop(); return nil },
	})
	return admission.guard
}

func (r *settingsRuntime) drainComputerBackground(ctx context.Context) error {
	// Restart owns the shared maintenance lease, so Settings cannot swap the
	// runner. Read the retained runner even if the current mode hides Computer.
	r.mu.Lock()
	runner := r.runner
	r.mu.Unlock()
	if runner == nil {
		return nil
	}
	computer, ok := runner.(*docker.DockerRunner)
	if !ok || computer == nil {
		return errors.New("cannot drain the current Computer runner")
	}
	return computer.DrainBackgroundExecs(ctx)
}

func preflightSettingsRestart(ctx context.Context, running net.Listener, current, candidate *config.Config) settings.RestartCheck {
	if candidate.Transport != "http" || config.Validate(candidate) != nil {
		return settings.RestartConfigCheck
	}
	if _, err := config.ReadToken(candidate.Auth.TokenPath); err != nil {
		return settings.RestartAuthCheck
	}
	// An ephemeral port cannot give the replacement boot a stable endpoint.
	if candidate.HTTP.Port < 1 || candidate.HTTP.Port > 65535 {
		return settings.RestartListenerCheck
	}
	if candidate.ListenAddr() == current.ListenAddr() {
		// An origin-only or logging change must not try to rebind our own socket.
		if running == nil {
			return settings.RestartListenerCheck
		}
	} else {
		addr := candidate.ListenAddr()
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return settings.RestartListenerCheck
		}
		// Local-only probe: no DNS lookup of a submitted hostname.
		if _, err := netip.ParseAddr(host); host != "" && err != nil {
			return settings.RestartListenerCheck
		}
		lc := net.ListenConfig{}
		probe, err := lc.Listen(ctx, "tcp", addr)
		if err != nil {
			return settings.RestartListenerCheck
		}
		_ = probe.Close()
	}
	// Validate above rejects log aliases that overlap private files or storage.
	for _, path := range []string{candidate.LogFile, candidate.AuditLogFile} {
		if path != "" && !restartLogWritable(path) {
			return settings.RestartLogCheck
		}
	}
	if candidate.IsLocalRestrictedMode() || candidate.ExecutionSpecs.LocalRestricted.Enabled {
		// Discovery only: do not run the candidate binary, start containers, or
		// pull images in the live process. Startup owns the actual self-check.
		if _, err := restricted.ResolveDependencies(candidate.RestrictedExecution); err != nil {
			return settings.RestartRuntimeCheck
		}
	}
	return ""
}

// Check without creating logs, touching their contents, or changing the logger.
func restartLogWritable(path string) bool {
	info, err := os.Stat(path)
	if err == nil {
		return info.Mode().IsRegular() && unix.Access(path, unix.W_OK) == nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	// A dangling symlink is not a creatable log location.
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err == nil {
			return info.IsDir() && unix.Access(dir, unix.W_OK|unix.X_OK) == nil
		}
		if !errors.Is(err, os.ErrNotExist) || dir == filepath.Dir(dir) {
			return false
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
}

// The outer HTTP boundary rejects new admissions without blocking nested
// in-flight gate readers of already accepted requests. The shared gate is
// frozen only after all counted HTTP handlers return (including their cleanup).
type restartAdmission struct {
	busy          *inflight.Gate
	drainComputer func(context.Context) error
	mu            sync.Mutex
	active        int
	idle          chan struct{} // non-nil only while admission is closed
}

func (a *restartAdmission) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		if r.Method == http.MethodPost && path == "/admin/api/restart" ||
			r.Method == http.MethodGet && (path == "/admin/api/settings" || path == "/admin/api/settings/" || strings.HasPrefix(path, "/admin/api/settings/operations/")) {
			// Restart retries and authenticated status polling must remain usable
			// during drain. None of these handlers take a business gate reader.
			next.ServeHTTP(w, r)
			return
		}
		a.mu.Lock()
		if a.idle != nil {
			a.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"type":"restart_draining","message":"The service is draining for a restart. Retry shortly."}}`))
			return
		}
		a.active++
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.active--
			if a.active == 0 && a.idle != nil {
				close(a.idle)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (a *restartAdmission) drain(ctx context.Context) (func(), error) {
	a.mu.Lock()
	if a.idle != nil {
		a.mu.Unlock()
		return nil, errors.New("admission is already closed")
	}
	idle := make(chan struct{})
	a.idle = idle
	if a.active == 0 {
		close(idle)
	}
	a.mu.Unlock()
	reopen := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.idle = nil
	}
	select {
	case <-idle:
	case <-ctx.Done():
		reopen()
		return nil, ctx.Err()
	}
	// Accepted handlers have either finished or registered their background
	// handoffs. Wait only for those execs, without freezing the shared gate or
	// putting the Computer into rebuild maintenance.
	if a.drainComputer != nil {
		if err := a.drainComputer(ctx); err != nil {
			reopen()
			return nil, err
		}
	}
	// Gate readers may outlive the HTTP response (e.g. unresolved managed
	// execution cleanup). Never stop unless all shared work actually drained.
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		if a.busy.Freeze(0) {
			return sync.OnceFunc(func() { a.busy.Unfreeze(); reopen() }), nil
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	reopen()
	return nil, ctx.Err()
}
