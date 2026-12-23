package docker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/docker/execsupervisor"

	"github.com/moby/moby/api/types/container"
)

// staleHealth is what Docker reports after unpause: the monitor marked the
// paused container unhealthy and has not probed since.
func staleHealth(lastProbe time.Time) *container.Health {
	return &container.Health{Status: "unhealthy", Log: []*container.HealthcheckResult{
		{Start: lastProbe.Add(-time.Second), End: lastProbe, ExitCode: 0, Output: "ok"},
	}}
}

// frozenComputer creates a healthy computer with an exported CA, then freezes
// it with an old LastUsed so that idle cleanup would refreeze a stale wake.
func frozenComputer(t *testing.T, probe func(context.Context, string, []string) (string, int)) (*fakeDocker, *ContainerPool, *ManagedContainer, *atomic.Int32) {
	t.Helper()
	f := &fakeDocker{copyFromFiles: map[string][]byte{
		computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
	}}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: t.TempDir(), IdleTimeout: time.Hour})
	t.Cleanup(func() { p.Shutdown(context.Background()) })
	mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	lastProbe := time.Now().Add(-time.Hour)
	f.setState(mc.ID, "paused")
	setTestComputerHealth(f, mc.ID, staleHealth(lastProbe))
	probes := &atomic.Int32{}
	f.mu.Lock()
	f.unpauseHook = func(ctx context.Context, id string) error {
		f.setState(id, "running")
		setTestComputerHealth(f, id, staleHealth(lastProbe))
		return ctx.Err()
	}
	f.healthProbe = func(ctx context.Context, id string, cmd []string) (string, int) {
		probes.Add(1)
		if len(cmd) != 1 || cmd[0] != "/usr/local/bin/desktop-healthcheck" {
			t.Errorf("probe ran %q instead of the image health check", cmd)
		}
		return probe(ctx, id, cmd)
	}
	f.mu.Unlock()
	p.mu.Lock()
	mc.Status = "frozen"
	mc.LastUsed = time.Now().Add(-2 * time.Hour)
	p.mu.Unlock()
	return f, p, mc, probes
}

func shortenWakeProbeBudget(t *testing.T, budget time.Duration) {
	previous := wakeProbeBudget
	wakeProbeBudget = budget
	t.Cleanup(func() { wakeProbeBudget = previous })
}

func TestWakeProbeTrustsContainerOverStaleDockerHealth(t *testing.T) {
	f, p, mc, probes := frozenComputer(t, func(context.Context, string, []string) (string, int) { return "", 0 })
	copies := f.snapshot().CopyFromCalls

	release, err := p.acquireID(context.Background(), mc.ID)
	if err != nil {
		t.Fatalf("stale Docker health rejected a woken computer: %v", err)
	}
	release()
	if probes.Load() != 1 || len(f.snapshot().UnpauseCalls) != 1 {
		t.Fatalf("wake must unpause once and probe once: probes=%d unpause=%d", probes.Load(), len(f.snapshot().UnpauseCalls))
	}
	if f.snapshot().CopyFromCalls != copies {
		t.Fatal("waking an unpaused computer exported its CA again")
	}

	// Until Docker probes again, the verified wake stands without another exec.
	if _, err := p.GetOrCreate(context.Background(), "img", nil, nil); err != nil {
		t.Fatalf("verified wake was rejected while Docker health was still stale: %v", err)
	}
	if probes.Load() != 1 {
		t.Fatal("verified wake probed again before Docker refreshed its status")
	}

	// A fresh Docker result is authoritative again.
	setTestComputerHealth(f, mc.ID, &container.Health{Status: "unhealthy", FailingStreak: 3, Log: []*container.HealthcheckResult{
		{Start: time.Now(), End: time.Now(), ExitCode: 1, Output: "chrome is not RUNNING"},
	}})
	if _, err := p.GetOrCreate(context.Background(), "img", nil, nil); err == nil || !strings.Contains(err.Error(), `Docker health status is "unhealthy"`) {
		t.Fatalf("a fresh unhealthy Docker result was ignored: %v", err)
	}
	setTestComputerHealth(f, mc.ID, &container.Health{Status: "healthy"})
	if _, err := p.GetOrCreate(context.Background(), "img", nil, nil); err != nil {
		t.Fatal(err)
	}
	if probes.Load() != 1 || f.snapshot().CopyFromCalls != copies {
		t.Fatal("a running computer must rely on Docker health without probes or CA export")
	}
	assertRetained(t, f, p, mc.ID, "running")
	assertComputerReadinessReleased(t, p)
}

func assertReadinessLogsWithoutDiagnostics(t *testing.T, logs *freezeLogCapture, phase, status string, diagnostics ...string) {
	t.Helper()
	found := false
	for _, line := range logs.snapshot() {
		for _, diagnostic := range diagnostics {
			if strings.Contains(line, diagnostic) {
				t.Fatalf("readiness logged caller diagnostics: %s", line)
			}
		}
		if strings.Contains(line, "event=ready") {
			if strings.Contains(line, "error=") {
				t.Fatalf("readiness log must omit the error field: %s", line)
			}
			if hasFreezeLogFields(line, "phase="+phase, "status="+status) {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("missing readiness log for phase=%s status=%s: %v", phase, status, logs.snapshot())
	}
}

func TestWakeProbeFailureKeepsEnvironmentAndAdvisesConsole(t *testing.T) {
	shortenWakeProbeBudget(t, 300*time.Millisecond)
	const fakeSecret = "wake-probe-test-secret-value"
	const probeOutput = "chrome                           FATAL     Exited too quickly " + fakeSecret + "\n"
	var healthy atomic.Bool
	f, p, mc, probes := frozenComputer(t, func(context.Context, string, []string) (string, int) {
		if healthy.Load() {
			return "", 0
		}
		return probeOutput, 1
	})
	logs := captureFreezeLogs(t, p)
	copies, starts := f.snapshot().CopyFromCalls, len(f.snapshot().StartCalls)

	// Both direct pool callers and the execution/API path retain the real probe
	// diagnostic; operational logs must not copy it, even on a subsequent request.
	for _, caller := range []string{"acquireID", "runRequest"} {
		var err error
		if caller == "acquireID" {
			var release func()
			release, err = p.acquireID(context.Background(), mc.ID)
			if release != nil {
				release()
				t.Fatal("a computer failing its health check after waking was accepted")
			}
		} else {
			runner := &DockerRunner{pool: p, fixedPolicy: true}
			stdout, stderr, code, runErr := runner.runRequest(context.Background(), "img", nil, nil, execsupervisor.Request{Args: []string{"true"}})
			err = runErr
			if stdout != "" || stderr != "" || code != 1 {
				t.Fatalf("readiness failure executed the request: stdout=%q stderr=%q code=%d", stdout, stderr, code)
			}
		}
		var wakeErr *wakeHealthError
		if !errors.As(err, &wakeErr) {
			t.Fatalf("%s persistent probe failure lost its guidance: %v", caller, err)
		}
		message := err.Error()
		for _, want := range []string{mc.ID, "exit code 1", strings.TrimSpace(probeOutput), "Destroy it from the admin console", "next execution will create a new computer"} {
			if !strings.Contains(message, want) {
				t.Fatalf("%s failure message misses %q: %s", caller, want, message)
			}
		}
		if strings.Contains(message, "docker") || strings.Contains(message, "is not ready") {
			t.Fatalf("failure message must only point to the console: %s", message)
		}
		assertReadinessLogsWithoutDiagnostics(t, logs, "wake_probe", "failed", fakeSecret, "chrome", "FATAL", "exit code 1", wakeErr.detail, message, "Destroy it from the admin console")
	}
	if probes.Load() < 2 {
		t.Fatalf("health probe was not retried within the wake budget: %d", probes.Load())
	}
	assertRetained(t, f, p, mc.ID, "running")
	if len(f.snapshot().StartCalls) != starts {
		t.Fatal("failed wake restarted the computer")
	}

	// The wake refreshed LastUsed, so idle cleanup must not refreeze at once.
	pauses := len(f.snapshot().PauseCalls)
	p.cleanup()
	if len(f.snapshot().PauseCalls) != pauses {
		t.Fatal("a just-woken computer was refrozen using its pre-freeze idle time")
	}

	// Docker has still not probed, so the next request probes again.
	healthy.Store(true)
	release, err := p.acquireID(context.Background(), mc.ID)
	if err != nil {
		t.Fatalf("recovered computer was not usable: %v", err)
	}
	release()
	if f.snapshot().CopyFromCalls != copies {
		t.Fatal("recovered wake exported the CA again")
	}
	assertRetained(t, f, p, mc.ID, "running")
	assertComputerReadinessReleased(t, p)
}

func TestComputerReadinessLogsOmitErrorChain(t *testing.T) {
	for _, test := range []struct {
		name, phase, status string
		cause               error
	}{
		{name: "inspect failure", phase: "health", status: "failed"},
		{name: "inspect cancellation", phase: "health", status: "canceled", cause: context.Canceled},
		{name: "inspect deadline", phase: "health", status: "timeout", cause: context.DeadlineExceeded},
		{name: "CA export failure", phase: "export_ca", status: "failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const fakeSecret = "readiness-error-chain-test-secret-value"
			secretErr := errors.New(fakeSecret)
			injectedErr := fmt.Errorf("Docker readiness test diagnostic: %w", errors.Join(secretErr, test.cause))
			f, p, mc, _ := frozenComputer(t, func(context.Context, string, []string) (string, int) { return "", 0 })
			f.setState(mc.ID, "running")
			setTestComputerHealth(f, mc.ID, &container.Health{Status: "healthy"})
			p.mu.Lock()
			mc.Status = "running"
			mc.caExported = false
			p.mu.Unlock()
			f.mu.Lock()
			if test.phase == "health" {
				f.containerInspectErr = injectedErr
			} else {
				f.copyFromErr = injectedErr
			}
			f.mu.Unlock()
			logs := captureFreezeLogs(t, p)

			err := p.ensureComputerReady(context.Background(), mc)
			if !errors.Is(err, secretErr) || (test.cause != nil && !errors.Is(err, test.cause)) {
				t.Fatalf("readiness lost the caller error chain: %v", err)
			}
			if !strings.Contains(err.Error(), injectedErr.Error()) || !strings.Contains(err.Error(), "environment retained") {
				t.Fatalf("readiness lost caller diagnostics: %v", err)
			}
			assertReadinessLogsWithoutDiagnostics(t, logs, test.phase, test.status, fakeSecret, "Docker readiness test diagnostic", injectedErr.Error(), err.Error(), "environment retained")
			assertRetained(t, f, p, mc.ID, "running")
			assertComputerReadinessReleased(t, p)
		})
	}
}

func TestWakeProbeHungProbeAndCancellation(t *testing.T) {
	hang := func(ctx context.Context, _ string, _ []string) (string, int) {
		<-ctx.Done()
		return "", 1
	}

	t.Run("budget bounds a hung probe", func(t *testing.T) {
		shortenWakeProbeBudget(t, 200*time.Millisecond)
		f, p, mc, _ := frozenComputer(t, hang)
		began := time.Now()
		_, err := p.acquireID(context.Background(), mc.ID)
		var wakeErr *wakeHealthError
		if !errors.As(err, &wakeErr) || time.Since(began) > 5*time.Second {
			t.Fatalf("hung probe was not bounded by the wake budget: %v after %s", err, time.Since(began))
		}
		assertRetained(t, f, p, mc.ID, "running")
		assertComputerReadinessReleased(t, p)
	})

	t.Run("caller cancellation is not a health failure", func(t *testing.T) {
		f, p, mc, _ := frozenComputer(t, hang)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := p.acquireID(ctx, mc.ID)
		var wakeErr *wakeHealthError
		if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &wakeErr) {
			t.Fatalf("caller deadline was reported as a failed computer: %v", err)
		}
		assertRetained(t, f, p, mc.ID, "running")
		assertComputerReadinessReleased(t, p)
	})
}

func TestWakeProbeStopsWhenComputerStops(t *testing.T) {
	var f *fakeDocker
	f, p, mc, probes := frozenComputer(t, func(_ context.Context, id string, _ []string) (string, int) {
		f.setState(id, "exited")
		return "", 137
	})
	starts := len(f.snapshot().StartCalls)
	began := time.Now()
	_, err := p.acquireID(context.Background(), mc.ID)
	if err == nil || !strings.Contains(err.Error(), "stopped running") || time.Since(began) > 5*time.Second {
		t.Fatalf("probe kept waiting on a stopped computer: %v", err)
	}
	if probes.Load() != 1 {
		t.Fatalf("stopped computer was probed again: %d", probes.Load())
	}
	if calls := f.snapshot(); len(calls.StartCalls) != starts || len(calls.RemoveCalls)+len(calls.StopCalls) != 0 {
		t.Fatalf("stopped computer was restarted or removed by the wake: %+v", calls)
	}
}
