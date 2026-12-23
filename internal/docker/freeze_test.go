package docker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/docker/reclaim"
	"agentcomputer/internal/execopts"

	"github.com/moby/moby/api/types/container"
)

// Standard log is process-wide, so log-capturing tests must not run in parallel.
type freezeLogCapture struct {
	mu      sync.Mutex
	lines   []string
	changed chan struct{}
	check   func()
}

func captureFreezeLogs(t *testing.T, p *ContainerPool) *freezeLogCapture {
	t.Helper()
	c := &freezeLogCapture{changed: make(chan struct{}, 1)}
	c.check = func() {
		// Bound lock regressions so the logger and test cleanup can still finish.
		listed := make(chan struct{})
		go func() { _ = p.List(); close(listed) }()
		select {
		case <-listed:
		case <-time.After(5 * time.Second):
			t.Error("log writer could not call List: registry mutex held during logging")
		}
	}
	previous := log.Writer()
	log.SetOutput(c)
	t.Cleanup(func() { log.SetOutput(previous) })
	return c
}

func (c *freezeLogCapture) Write(b []byte) (int, error) {
	c.check()
	c.mu.Lock()
	c.lines = append(c.lines, strings.TrimSpace(string(b)))
	c.mu.Unlock()
	select {
	case c.changed <- struct{}{}:
	default:
	}
	return len(b), nil
}

func (c *freezeLogCapture) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func hasFreezeLogFields(line string, want ...string) bool {
	fields := " " + line + " "
	for _, field := range want {
		if !strings.Contains(fields, " "+field+" ") {
			return false
		}
	}
	return true
}

func assertFreezeLogFields(t *testing.T, line string, want ...string) {
	t.Helper()
	if !hasFreezeLogFields(line, want...) {
		t.Fatalf("log missing fields %q: %s", want, line)
	}
}

func assertFreezeLogDuration(t *testing.T, line string) {
	t.Helper()
	for _, field := range strings.Fields(line) {
		if value, ok := strings.CutPrefix(field, "duration_ms="); ok {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 {
				t.Fatalf("invalid duration: %s", line)
			}
			return
		}
	}
	t.Fatalf("missing duration: %s", line)
}

func (c *freezeLogCapture) event(t *testing.T, event string, count int) []string {
	t.Helper()
	var lines []string
	for _, line := range c.snapshot() {
		if hasFreezeLogFields(line, "event="+event) {
			lines = append(lines, line)
		}
	}
	if len(lines) != count {
		t.Fatalf("want %d %s logs, got %q", count, event, lines)
	}
	return lines
}

func (c *freezeLogCapture) wait(t *testing.T, fields ...string) string {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		for _, line := range c.snapshot() {
			if hasFreezeLogFields(line, fields...) {
				return line
			}
		}
		select {
		case <-c.changed:
		case <-deadline.C:
			t.Fatalf("timed out waiting for log %q; got %q", fields, c.snapshot())
		}
	}
}

func newFreezePool(t *testing.T) (*fakeDocker, *ContainerPool, *ManagedContainer) {
	t.Helper()
	f := &fakeDocker{copyFromFiles: map[string][]byte{
		computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
	}}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", StateDir: t.TempDir(), IdleTimeout: time.Hour})
	t.Cleanup(func() { p.Shutdown(context.Background()) })
	mc, err := p.GetOrCreate(context.Background(), "image", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return f, p, mc
}

func makeIdle(p *ContainerPool, mc *ManagedContainer) {
	p.mu.Lock()
	mc.LastUsed = time.Now().Add(-2 * p.cfg.IdleTimeout)
	p.mu.Unlock()
}

func assertRetained(t *testing.T, f *fakeDocker, p *ContainerPool, id, status string) {
	t.Helper()
	infos, calls := p.List(), f.snapshot()
	if len(infos) != 1 || infos[0].ID != id || infos[0].Status != status || calls.CreateCalls != 1 || len(calls.RemoveCalls)+len(calls.StopCalls) != 0 {
		t.Fatalf("environment not retained as %s: %+v; %+v", status, infos, calls)
	}
}

func mockReclaim(run func(context.Context, string, string) reclaim.Result) func(context.Context, string, string) *reclaim.Job {
	return func(ctx context.Context, id, owner string) *reclaim.Job {
		result, done := make(chan reclaim.Result, 1), make(chan struct{})
		go func() {
			defer close(done)
			result <- run(ctx, id, owner)
			close(result)
		}()
		return &reclaim.Job{Result: result, Done: done}
	}
}

type reclaimHostDocker struct{ fakeDocker }

func (*reclaimHostDocker) DaemonHost() string { return "unix:///var/run/docker.sock" }

func TestFreezeHookFailureRestoresRunningState(t *testing.T) {
	f, p, mc := newFreezePool(t)
	var rollbacks atomic.Int32
	p.setBeforeFreeze(func(context.Context) error { return errors.New("suspend failed") })
	p.setFreezeRollback(func(context.Context) error {
		rollbacks.Add(1)
		return nil
	})
	makeIdle(p, mc)
	if err := p.freeze(mc); err == nil || !strings.Contains(err.Error(), "suspend failed") {
		t.Fatalf("unexpected freeze result: %v", err)
	}
	assertRetained(t, f, p, mc.ID, "running")
	if calls := f.snapshot(); len(calls.PauseCalls) != 0 {
		t.Fatalf("container paused after hook failure: %+v", calls)
	}
	if rollbacks.Load() != 1 {
		t.Fatalf("freeze rollback calls = %d, want 1", rollbacks.Load())
	}
	got, release, err := p.acquire(context.Background(), "image", nil, nil)
	if err != nil || got.ID != mc.ID {
		t.Fatalf("computer unavailable after hook failure: %+v, %v", got, err)
	}
	release()
}

func TestFreezePauseFailureRestoresSuspendedServices(t *testing.T) {
	f, p, mc := newFreezePool(t)
	var rollbacks atomic.Int32
	p.setBeforeFreeze(func(context.Context) error { return nil })
	p.setFreezeRollback(func(context.Context) error {
		rollbacks.Add(1)
		return nil
	})
	f.mu.Lock()
	f.pauseErr = errors.New("pause failed")
	f.mu.Unlock()
	makeIdle(p, mc)
	if err := p.freeze(mc); err == nil || !strings.Contains(err.Error(), "pause failed") {
		t.Fatalf("unexpected freeze result: %v", err)
	}
	assertRetained(t, f, p, mc.ID, "running")
	if rollbacks.Load() != 1 {
		t.Fatalf("freeze rollback calls = %d, want 1", rollbacks.Load())
	}
}

func TestFreezeDoesNotRollbackServicesUnlessComputerRemainsRunning(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*fakeDocker, string)
		wantErr bool
		status  string
	}{
		{name: "frozen", prepare: func(*fakeDocker, string) {}, status: "frozen"},
		{name: "exited", prepare: func(f *fakeDocker, id string) { f.setState(id, "exited") }, status: "exited"},
		{name: "quarantined", prepare: func(f *fakeDocker, _ string) {
			f.mu.Lock()
			f.containerInspectErr = errors.New("inspect failed")
			f.mu.Unlock()
		}, wantErr: true, status: "quarantined"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, p, mc := newFreezePool(t)
			var rollbacks atomic.Int32
			p.setBeforeFreeze(func(context.Context) error { return nil })
			p.setFreezeRollback(func(context.Context) error {
				rollbacks.Add(1)
				return nil
			})
			test.prepare(f, mc.ID)
			makeIdle(p, mc)
			err := p.freeze(mc)
			if (err != nil) != test.wantErr {
				t.Fatalf("freeze error = %v, want error %v", err, test.wantErr)
			}
			assertRetained(t, f, p, mc.ID, test.status)
			if rollbacks.Load() != 0 {
				t.Fatalf("freeze rollback calls = %d, want 0", rollbacks.Load())
			}
		})
	}
}

func TestFreezeRunnerWiresReclaimer(t *testing.T) {
	f := &reclaimHostDocker{}
	withFakeClient(t, f)
	d, err := NewDockerRunner(context.Background(), PoolConfig{Owner: "test-owner", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Shutdown(context.Background())
	if d.pool.reclaim == nil || d.pool.recoverReclaim == nil {
		t.Fatal("concrete daemon host did not initialize reclaim and recovery")
	}
}

func TestFreezeLogRetainsEnvironmentAndCapacity(t *testing.T) {
	f, p, mc := newFreezePool(t)
	logs := captureFreezeLogs(t, p)
	p.mu.Lock()
	p.reclaim = mockReclaim(func(context.Context, string, string) reclaim.Result {
		return reclaim.Result{Status: "ok", CountersValid: true, ReclaimedBytes: 60, BeforeBytes: 100, AfterBytes: 40}
	})
	p.mu.Unlock()
	created := mc.CreatedAt
	// A normal running reuse and a non-idle scan are silent.
	if _, err := p.GetOrCreate(context.Background(), "image", nil, nil); err != nil {
		t.Fatal(err)
	}
	p.cleanup()
	if lines := logs.snapshot(); len(lines) != 0 {
		t.Fatalf("running reuse logged a transition: %q", lines)
	}
	makeIdle(p, mc)
	p.cleanup()
	logs.wait(t, "event=reclaim", "phase=finish", "epoch=1")
	p.cleanup()
	if err := p.freeze(mc); err != nil {
		t.Fatal(err)
	}
	assertRetained(t, f, p, mc.ID, "frozen")
	if calls := f.snapshot(); len(calls.PauseCalls) != 1 || !calls.States[mc.ID].Paused {
		t.Fatalf("freeze not physically confirmed: %+v", calls)
	}
	if _, err := p.GetOrCreate(context.Background(), "another-image", nil, nil); err == nil {
		t.Fatal("frozen environment must consume capacity")
	}
	got, unpin, err := p.acquire(context.Background(), "image", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != mc.ID || !got.CreatedAt.Equal(created) || p.List()[0].Active != 1 {
		t.Fatal("wake replaced environment or did not pin")
	}
	unpin()
	assertRetained(t, f, p, mc.ID, "running")
	if len(f.snapshot().UnpauseCalls) != 1 || f.snapshot().States[mc.ID].Paused {
		t.Fatal("wake was not physically confirmed")
	}
	if _, err := p.GetOrCreate(context.Background(), "image", nil, nil); err != nil {
		t.Fatal(err)
	}
	p.Shutdown(context.Background())
	p.cleanup()
	assertRetained(t, f, p, mc.ID, "running")
	for _, event := range []string{"freeze", "reclaim", "resume"} {
		lines := logs.event(t, event, 2)
		assertFreezeLogFields(t, lines[0], "container="+mc.ID, "phase=start")
		assertFreezeLogFields(t, lines[1], "container="+mc.ID, "phase=finish", "status=ok")
		assertFreezeLogDuration(t, lines[1])
	}
	assertFreezeLogFields(t, logs.event(t, "freeze", 2)[1], "state=frozen")
	for _, line := range logs.event(t, "resume", 2) {
		assertFreezeLogFields(t, line, "action=unpause", "from=frozen")
	}
	assertFreezeLogFields(t, logs.event(t, "resume", 2)[1], "state=running")
	// The whole freeze/reclaim cycle finishes before the wake in this scenario.
	lines := logs.snapshot()
	if len(lines) != 7 {
		t.Fatalf("duplicate lifecycle logs: %q", lines)
	}
	for i, event := range []string{"freeze", "freeze", "reclaim", "reclaim", "resume", "resume", "ready"} {
		assertFreezeLogFields(t, lines[i], "event="+event)
	}
	assertFreezeLogFields(t, lines[6], "container="+mc.ID, "phase=wake_probe", "status=ok")
	assertFreezeLogDuration(t, lines[6])
}

func TestDockerRunnerPinComputerFrozenDoesNotWake(t *testing.T) {
	f, p, mc := newFreezePool(t)
	makeIdle(p, mc)
	p.cleanup()
	d := &DockerRunner{cli: f, pool: p}
	before := f.snapshot()
	release, err := d.PinComputer(mc.ID)
	if err == nil || release != nil {
		if release != nil {
			release()
		}
		t.Fatal("PinComputer accepted a frozen computer")
	}
	assertRetained(t, f, p, mc.ID, "frozen")
	after := f.snapshot()
	if len(after.UnpauseCalls) != 0 || len(after.StartCalls) != len(before.StartCalls) || after.CopyFromCalls != before.CopyFromCalls || p.List()[0].Active != 0 {
		t.Fatal("PinComputer woke or pinned a frozen computer")
	}
}

func TestDockerRunnerPinComputerBlocksIdleFreezeUntilRelease(t *testing.T) {
	f, p, mc := newFreezePool(t)
	d := &DockerRunner{cli: f, pool: p}
	release, err := d.PinComputer(mc.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	makeIdle(p, mc)
	p.cleanup()
	assertRetained(t, f, p, mc.ID, "running")
	if p.List()[0].Active != 1 || len(f.snapshot().PauseCalls) != 0 {
		t.Fatal("desktop pin did not prevent idle freeze")
	}
	release()
	release() // Disconnect cleanup may be called more than once.
	if p.List()[0].Active != 0 {
		t.Fatal("desktop release leaked or underflowed the pin")
	}
	p.cleanup()
	assertRetained(t, f, p, mc.ID, "running")
	makeIdle(p, mc)
	p.cleanup()
	assertRetained(t, f, p, mc.ID, "frozen")
	if len(f.snapshot().PauseCalls) != 1 || len(f.snapshot().UnpauseCalls) != 0 {
		t.Fatal("release did not restore idle freezing")
	}
}

func TestDockerRunnerWakeComputerWaitsForHealthAndReleasesSameID(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	finishProbe := func() { once.Do(func() { close(unblock) }) }
	defer finishProbe()
	f, p, mc, probes := frozenComputer(t, func(ctx context.Context, _ string, _ []string) (string, int) {
		close(entered)
		select {
		case <-unblock:
			return "healthy", 0
		case <-ctx.Done():
			return "cancelled", 1
		}
	})
	d := &DockerRunner{cli: f, pool: p}
	created, before := mc.CreatedAt, f.snapshot()
	done := make(chan error, 1)
	go func() { done <- d.WakeComputer(context.Background(), mc.ID) }()
	awaitDocker(t, entered)
	select {
	case err := <-done:
		t.Fatalf("WakeComputer returned before health check completed: %v", err)
	default:
	}
	finishProbe()
	if err := awaitDocker(t, done); err != nil {
		t.Fatal(err)
	}
	assertRetained(t, f, p, mc.ID, "running")
	after := f.snapshot()
	if probes.Load() != 1 || len(after.UnpauseCalls) != 1 || after.UnpauseCalls[0] != mc.ID || len(after.StartCalls) != len(before.StartCalls) || after.CopyFromCalls != before.CopyFromCalls || !mc.CreatedAt.Equal(created) {
		t.Fatal("WakeComputer replaced or restarted the ID, or bypassed its health check")
	}
	if p.List()[0].Active != 0 {
		t.Fatal("WakeComputer leaked its temporary pin")
	}
	p.cleanup()
	assertRetained(t, f, p, mc.ID, "running")
	makeIdle(p, mc)
	p.cleanup()
	assertRetained(t, f, p, mc.ID, "frozen")
}

func TestDockerRunnerDesktopMethodsUnknownIDDoNotCreate(t *testing.T) {
	f := &fakeDocker{}
	d := newTestDockerRunner(t, f)
	if err := d.WakeComputer(context.Background(), "!invalid-container-name!"); err == nil {
		t.Fatal("WakeComputer accepted an unknown ID")
	}
	if release, err := d.PinComputer("!invalid-container-name!"); err == nil || release != nil {
		if release != nil {
			release()
		}
		t.Fatal("PinComputer accepted an unknown ID")
	}
	calls := f.snapshot()
	if len(d.pool.List()) != 0 || calls.CreateCalls != 0 || len(calls.StartCalls)+len(calls.UnpauseCalls) != 0 {
		t.Fatal("existing-only desktop methods created or woke a replacement computer")
	}
}

func TestFreezeDirectIDAccessWakesAndPins(t *testing.T) {
	for _, operation := range []string{"exec", "copy"} {
		t.Run(operation, func(t *testing.T) {
			f, p, mc := newFreezePool(t)
			makeIdle(p, mc)
			p.cleanup()
			entered, unblock := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(unblock) }) }
			defer release()
			f.mu.Lock()
			if operation == "copy" {
				f.copyHook = func(ctx context.Context, _ string) error {
					close(entered)
					select {
					case <-unblock:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			} else {
				f.onRequest = func(_ string, _ execsupervisor.Request) { close(entered); <-unblock }
			}
			f.mu.Unlock()
			done := make(chan error, 1)
			go func() {
				if operation == "copy" {
					done <- p.CopyFile(context.Background(), mc.ID, []byte("preserve me"), "/tmp/source")
					return
				}
				_, _, _, err := p.Exec(context.Background(), mc.ID, []string{"true"})
				done <- err
			}()
			awaitDocker(t, entered)
			makeIdle(p, mc)
			p.cleanup()
			if p.List()[0].Active != 1 || len(f.snapshot().PauseCalls) != 1 || len(f.snapshot().UnpauseCalls) != 1 {
				t.Fatal("direct ID access bypassed wake/pin")
			}
			release()
			if err := awaitDocker(t, done); err != nil {
				t.Fatal(err)
			}
			assertRetained(t, f, p, mc.ID, "running")
			if p.List()[0].Active != 0 {
				t.Fatal("direct ID access leaked a pin")
			}
		})
	}
}

func TestFreezeConcurrentWakeDoesNotSerializeExecutions(t *testing.T) {
	f, p, mc := newFreezePool(t)
	makeIdle(p, mc)
	p.cleanup()
	const count = 16
	attached := make(chan string, count)
	f.mu.Lock()
	f.attachBlocking = true
	f.onRequest = func(id string, _ execsupervisor.Request) { attached <- id }
	f.mu.Unlock()
	d := &DockerRunner{cli: f, pool: p}
	start, done := make(chan struct{}), make(chan error, count)
	for i := range count {
		go func() {
			<-start
			var err error
			if i%2 == 0 {
				_, _, _, err = p.Exec(context.Background(), mc.ID, []string{"true"})
			} else {
				_, _, _, err = d.RunBashCommand(context.Background(), "image", "true", nil, nil, execopts.Options{})
			}
			done <- err
		}()
	}
	close(start)
	ids := make([]string, count)
	for i := range ids {
		ids[i] = awaitDocker(t, attached)
	}
	if len(f.snapshot().UnpauseCalls) != 1 || p.List()[0].Active != count {
		t.Fatalf("concurrent wake duplicated or executions serialized: %+v", f.snapshot())
	}
	for _, id := range ids {
		f.finishExec(id, "", "", 0, nil)
	}
	for range count {
		if err := awaitDocker(t, done); err != nil {
			t.Fatal(err)
		}
	}
	assertRetained(t, f, p, mc.ID, "running")
}

func TestFreezeAndWakeLogReconcilePartialAPISuccess(t *testing.T) {
	const secret = "docker-api-secret /private/docker.sock token=do-not-log"
	for _, action := range []string{"freeze", "unpause", "start"} {
		for _, physicalSuccess := range []bool{false, true} {
			for _, apiError := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/physical=%v/api-error=%v", action, physicalSuccess, apiError), func(t *testing.T) {
					f, p, mc := newFreezePool(t)
					makeIdle(p, mc)
					from, target, event, stage := "running", "frozen", "freeze", "confirm_frozen"
					switch action {
					case "unpause":
						p.cleanup()
						from, target, event, stage = "frozen", "running", "resume", "confirm_running"
					case "start":
						f.setState(mc.ID, "exited")
						from, target, event, stage = "exited", "running", "resume", "confirm_running"
					}
					logs := captureFreezeLogs(t, p)
					hook := func(ctx context.Context, id string) error {
						if _, ok := ctx.Deadline(); !ok {
							t.Error("mutation must be bounded")
						}
						// Start must already be written when the Docker API is entered.
						assertFreezeLogFields(t, logs.event(t, event, 1)[0], "phase=start")
						if physicalSuccess {
							state := "running"
							if action == "freeze" {
								state = "paused"
							}
							f.setState(id, state)
						}
						if apiError {
							return errors.New(secret)
						}
						return nil
					}
					f.mu.Lock()
					switch action {
					case "freeze":
						f.pauseHook = hook
					case "unpause":
						f.unpauseHook = hook
					case "start":
						f.startHook = hook
					}
					f.mu.Unlock()
					var err error
					if action == "freeze" {
						err = p.freeze(mc)
					} else {
						var release func()
						release, err = p.acquireID(context.Background(), mc.ID)
						if release != nil {
							release()
						}
					}
					if (err == nil) != physicalSuccess {
						t.Fatalf("API response overrode physical state: %v", err)
					}
					state, status := from, "failed"
					if physicalSuccess {
						state, status = target, "ok"
					}
					assertRetained(t, f, p, mc.ID, state)
					lines := logs.event(t, event, 2)
					assertFreezeLogFields(t, lines[0], "container="+mc.ID, "phase=start")
					assertFreezeLogFields(t, lines[1], "container="+mc.ID, "phase=finish", "state="+state, "status="+status)
					assertFreezeLogDuration(t, lines[1])
					if !physicalSuccess {
						assertFreezeLogFields(t, lines[1], "error="+strconv.Quote(stage))
					}
					if action != "freeze" {
						for _, line := range lines {
							assertFreezeLogFields(t, line, "action="+action, "from="+from)
						}
					}
					if text := strings.Join(logs.snapshot(), "\n"); strings.Contains(text, "docker-api-secret") || strings.Contains(text, "/private/docker.sock") || strings.Contains(text, "do-not-log") {
						t.Fatalf("raw Docker API error leaked: %s", text)
					}
				})
			}
		}
	}
}

func TestFreezeWakeLogCancellationUsesIndependentInspect(t *testing.T) {
	f, p, mc := newFreezePool(t)
	makeIdle(p, mc)
	p.cleanup()
	logs := captureFreezeLogs(t, p)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var confirmed atomic.Bool
	f.mu.Lock()
	f.unpauseHook = func(_ context.Context, id string) error {
		f.setState(id, "running")
		cancel()
		return context.Canceled
	}
	f.containerInspectHook = func(inspectCtx context.Context, id string) (container.InspectResponse, error) {
		if inspectCtx.Err() != nil {
			t.Error("inspection inherited caller cancellation")
		}
		if _, ok := inspectCtx.Deadline(); !ok {
			t.Error("inspection is unbounded")
		}
		if ctx.Err() != nil {
			confirmed.Store(true)
		}
		f.mu.Lock()
		info := *f.physicalLocked(id)
		state := *info.State
		info.State = &state
		f.mu.Unlock()
		return info, nil
	}
	f.mu.Unlock()
	if release, err := p.acquireID(ctx, mc.ID); !errors.Is(err, context.Canceled) || release != nil {
		t.Fatalf("cancelled caller was pinned: %v", err)
	}
	if !confirmed.Load() {
		t.Fatal("ambiguous wake was not independently inspected")
	}
	assertRetained(t, f, p, mc.ID, "running")
	unpin, err := p.acquireID(context.Background(), mc.ID)
	if err != nil {
		t.Fatal(err)
	}
	unpin()
	if len(f.snapshot().UnpauseCalls) != 1 {
		t.Fatal("confirmed wake repeated unpause")
	}
	lines := logs.event(t, "resume", 2)
	assertFreezeLogFields(t, lines[0], "action=unpause", "phase=start", "from=frozen")
	assertFreezeLogFields(t, lines[1], "action=unpause", "phase=finish", "state=running", "status=canceled", `error="caller_context"`)
	assertFreezeLogDuration(t, lines[1])
}

func TestFreezePhysicalExitMissingAndUnsafe(t *testing.T) {
	for _, state := range []string{"exited", "missing", "dead", "restarting", "foreign", "oom"} {
		t.Run(state, func(t *testing.T) {
			f, p, mc := newFreezePool(t)
			if state == "foreign" || state == "oom" {
				f.mu.Lock()
				if state == "foreign" {
					f.physicalLocked(mc.ID).Config.Labels = containerLabels("someone-else")
				} else {
					f.physicalLocked(mc.ID).State.OOMKilled = true
				}
				f.mu.Unlock()
			} else {
				f.setState(mc.ID, state)
			}
			got, err := p.GetOrCreate(context.Background(), "image", nil, nil)
			if state == "exited" {
				if err != nil || got.ID != mc.ID || len(f.snapshot().StartCalls) != 2 {
					t.Fatalf("safe exit did not restart same ID: %v", err)
				}
				assertRetained(t, f, p, mc.ID, "running")
			} else {
				if err == nil {
					t.Fatal("unsafe/missing environment accepted work")
				}
				assertRetained(t, f, p, mc.ID, "quarantined")
				if _, err := p.GetOrCreate(context.Background(), "image", nil, nil); err == nil {
					t.Fatal("quarantine reused")
				}
				if _, err := p.GetOrCreate(context.Background(), "other", nil, nil); err == nil {
					t.Fatal("quarantine lost capacity accounting")
				}
			}
			p.cleanup()
			p.Shutdown(context.Background())
			if len(p.List()) != 1 || len(f.snapshot().RemoveCalls) != 0 {
				t.Fatal("physical failure deleted environment")
			}
		})
	}
}

func TestFreezeSafeExitedStartFailureRetainsID(t *testing.T) {
	for _, partialSuccess := range []bool{false, true} {
		t.Run(fmt.Sprint(partialSuccess), func(t *testing.T) {
			f, p, mc := newFreezePool(t)
			f.setState(mc.ID, "exited")
			f.mu.Lock()
			f.startHook = func(_ context.Context, id string) error {
				if partialSuccess {
					f.setState(id, "running")
				}
				return errFake
			}
			f.mu.Unlock()
			_, err := p.GetOrCreate(context.Background(), "image", nil, nil)
			if (err == nil) != partialSuccess {
				t.Fatalf("start reconciliation: %v", err)
			}
			status := "exited"
			if partialSuccess {
				status = "running"
			}
			assertRetained(t, f, p, mc.ID, status)
		})
	}
}

func TestFreezePendingJournalRefusesAllReuse(t *testing.T) {
	for _, physical := range []string{"running", "paused", "exited"} {
		t.Run(physical, func(t *testing.T) {
			f, p, mc := newFreezePool(t)
			if _, err := p.beginRequest(mc.ID, "unfinished"); err != nil {
				t.Fatal(err)
			}
			f.setState(mc.ID, physical)
			makeIdle(p, mc)
			p.cleanup()
			if _, _, _, err := p.Exec(context.Background(), mc.ID, []string{"true"}); err == nil {
				t.Fatal("journal bypassed by Exec")
			}
			if err := p.CopyFile(context.Background(), mc.ID, nil, "/tmp/a"); err == nil {
				t.Fatal("journal bypassed by CopyFile")
			}
			if _, err := p.GetOrCreate(context.Background(), "image", nil, nil); err == nil {
				t.Fatal("journal bypassed by acquire")
			}
			p.Shutdown(context.Background())
			assertRetained(t, f, p, mc.ID, "quarantined")
			calls := f.snapshot()
			if len(calls.PauseCalls)+len(calls.UnpauseCalls) != 0 || len(calls.StartCalls) != 1 {
				t.Fatal("pending journal allowed physical transition")
			}
			if pending, err := p.pendingRequests(mc.ID); !pending || err != nil {
				t.Fatal("unfinished journal lost")
			}
		})
	}
}

func TestFreezeRecoveryPausedAndDuplicate(t *testing.T) {
	labels := containerLabels("test-owner")
	labels[imageLabel] = "image"
	f := &fakeDocker{listResult: []container.Summary{
		{ID: "paused", Image: "image", State: "paused", Labels: labels},
		{ID: "duplicate", Image: "image", State: "running", Labels: labels},
	}}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", Image: "image"})
	defer p.Shutdown(context.Background())
	if err := p.RecoverExisting(context.Background()); err == nil {
		t.Fatal("multiple computer candidates were silently selected")
	}
	for _, info := range p.List() {
		if info.Status != "quarantined" {
			t.Fatalf("candidate was adopted: %+v", info)
		}
	}
	if len(p.List()) != 2 || len(f.snapshot().RemoveCalls) != 0 {
		t.Fatal("conflicting recovery candidates were not retained")
	}
	if _, err := p.GetOrCreate(context.Background(), "image", nil, nil); err == nil || f.snapshot().CreateCalls != 0 {
		t.Fatal("conflict created or selected a replacement computer")
	}
}

func TestFreezePartialRecoveryCannotCreateUnknownReplacement(t *testing.T) {
	labelsA, labelsB := containerLabels("test-owner"), containerLabels("test-owner")
	labelsA[imageLabel], labelsB[imageLabel] = "a", "b"
	f := &fakeDocker{listResult: []container.Summary{
		{ID: "a-id", Image: "a", State: "paused", Labels: labelsA},
		{ID: "b-id", Image: "b", State: "running", Labels: labelsB},
	}}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", Image: "a"})
	defer p.Shutdown(context.Background())
	f.containerInspectHook = func(context.Context, string) (container.InspectResponse, error) {
		return container.InspectResponse{}, context.Canceled
	}
	if err := p.RecoverExisting(context.Background()); err == nil {
		t.Fatal("conflicting recovery unexpectedly succeeded")
	}
	if got := p.List(); len(got) != 2 || got[0].Status != "quarantined" || got[1].Status != "quarantined" {
		t.Fatalf("recovery did not retain every candidate: %+v", got)
	}
	if _, err := p.GetOrCreate(context.Background(), "a", nil, nil); err == nil || f.snapshot().CreateCalls != 0 {
		t.Fatal("partial recovery created replacement for unknown owned IDs")
	}
}

func TestFreezeStopWaitsForPauseAndForceRemoves(t *testing.T) {
	f, p, mc := newFreezePool(t)
	entered, unblock := make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.pauseHook = func(ctx context.Context, id string) error {
		close(entered)
		select {
		case <-unblock:
			f.setState(id, "paused")
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Unlock()
	makeIdle(p, mc)
	frozen := make(chan error, 1)
	go func() { frozen <- p.freeze(mc) }()
	awaitDocker(t, entered)
	if _, err := p.pin(mc.ID); err == nil {
		t.Fatal("pin accepted freezing state")
	}
	stop := make(chan error, 1)
	waitCtx := &leaseWaitContext{Context: context.Background(), selecting: make(chan struct{})}
	go func() { stop <- p.Stop(waitCtx, mc.ID) }()
	awaitDocker(t, waitCtx.selecting)
	if len(f.snapshot().RemoveCalls) != 0 {
		t.Fatal("Stop bypassed freeze lease")
	}
	close(unblock)
	if err := awaitDocker(t, frozen); err != nil {
		t.Fatal(err)
	}
	if err := awaitDocker(t, stop); err != nil {
		t.Fatal(err)
	}
	if len(p.List()) != 0 || len(f.snapshot().RemoveCalls) != 1 || len(f.snapshot().StopCalls)+len(f.snapshot().UnpauseCalls) != 0 {
		t.Fatal("frozen Stop must explicitly force-remove")
	}
	f.mu.Lock()
	force := f.removeOptions[0].Force
	f.mu.Unlock()
	if !force {
		t.Fatal("paused removal was not forced")
	}
}

func TestFreezeShutdownCancelsScannerAndPreservesPartialPause(t *testing.T) {
	f, p, mc := newFreezePool(t)
	entered := make(chan struct{})
	f.mu.Lock()
	f.pauseHook = func(ctx context.Context, id string) error {
		close(entered)
		<-ctx.Done()
		f.setState(id, "paused") // Docker completed the operation despite cancellation.
		return ctx.Err()
	}
	f.mu.Unlock()
	makeIdle(p, mc)
	cleaned := make(chan struct{})
	go func() { p.cleanup(); close(cleaned) }()
	awaitDocker(t, entered)
	shutdown := make(chan struct{})
	go func() { p.Shutdown(context.Background()); close(shutdown) }()
	awaitDocker(t, shutdown)
	awaitDocker(t, cleaned)
	select {
	case <-p.scannerDone:
	default:
		t.Fatal("scanner not stopped")
	}
	assertRetained(t, f, p, mc.ID, "frozen")
	p.cleanup()
	if len(f.snapshot().PauseCalls) != 1 {
		t.Fatal("scanner paused after shutdown")
	}
}

func TestFreezeLogInspectFailureQuarantinesWithoutReplacement(t *testing.T) {
	const secret = "docker-inspect-secret /private/daemon token=do-not-log"
	for _, action := range []string{"freeze", "unpause", "start"} {
		for _, beforeAPI := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/before-api=%v", action, beforeAPI), func(t *testing.T) {
				f, p, mc := newFreezePool(t)
				makeIdle(p, mc)
				if action == "unpause" {
					p.cleanup()
				} else if action == "start" {
					f.setState(mc.ID, "exited")
				}
				logs := captureFreezeLogs(t, p)
				sensitiveErr := fmt.Errorf("%s: %w", secret, errFake)
				hook := func(_ context.Context, id string) error {
					state := "running"
					if action == "freeze" {
						state = "paused"
					}
					f.setState(id, state)
					f.mu.Lock()
					f.containerInspectErr = sensitiveErr
					f.mu.Unlock()
					return sensitiveErr
				}
				f.mu.Lock()
				if beforeAPI {
					f.containerInspectErr = sensitiveErr
				}
				switch action {
				case "freeze":
					f.pauseHook = hook
				case "unpause":
					f.unpauseHook = hook
				case "start":
					f.startHook = hook
				}
				f.mu.Unlock()
				var err error
				event, stage, count := "freeze", "confirm_frozen", 2
				if action == "freeze" {
					err = p.freeze(mc)
				} else {
					_, err = p.acquireID(context.Background(), mc.ID)
					event, stage = "resume", "confirm_running"
					if beforeAPI {
						count = 1 // No unpause/start was attempted.
					}
				}
				if beforeAPI {
					stage = "inspect"
				}
				if !errors.Is(err, errFake) {
					t.Fatalf("lost inspection failure: %v", err)
				}
				lines := logs.event(t, event, count)
				finish := lines[len(lines)-1]
				assertFreezeLogFields(t, finish, "phase=finish", "status=failed", "state=quarantined", "error="+strconv.Quote(stage))
				assertFreezeLogDuration(t, finish)
				if event == "resume" {
					loggedAction := action
					if beforeAPI {
						loggedAction = "check"
					}
					assertFreezeLogFields(t, finish, "action="+loggedAction)
				}
				if text := strings.Join(logs.snapshot(), "\n"); strings.Contains(text, "docker-inspect-secret") || strings.Contains(text, "/private/daemon") || strings.Contains(text, "do-not-log") {
					t.Fatalf("raw Docker inspection error leaked: %s", text)
				}
				assertRetained(t, f, p, mc.ID, "quarantined")
				f.mu.Lock()
				f.containerInspectErr = nil
				f.mu.Unlock()
				if _, err := p.GetOrCreate(context.Background(), "image", nil, nil); err == nil {
					t.Fatal("uncertain environment was silently reused")
				}
				p.cleanup()
				assertRetained(t, f, p, mc.ID, "quarantined")
			})
		}
	}
}

func TestFreezeWakeWaiterCancellationIsIsolated(t *testing.T) {
	f, p, mc := newFreezePool(t)
	makeIdle(p, mc)
	p.cleanup()
	entered, unblock := make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.unpauseHook = func(ctx context.Context, id string) error {
		close(entered)
		select {
		case <-unblock:
			f.setState(id, "running")
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Unlock()
	first := make(chan error, 1)
	go func() {
		release, err := p.acquireID(context.Background(), mc.ID)
		if release != nil {
			release()
		}
		first <- err
	}()
	awaitDocker(t, entered)
	if _, err := p.pin(mc.ID); err == nil {
		t.Fatal("pin accepted waking state")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waitCtx := &leaseWaitContext{Context: ctx, selecting: make(chan struct{})}
	second := make(chan error, 1)
	go func() { _, err := p.acquireID(waitCtx, mc.ID); second <- err }()
	awaitDocker(t, waitCtx.selecting)
	cancel()
	if err := awaitDocker(t, second); !errors.Is(err, context.Canceled) {
		t.Fatalf("lease waiter did not cancel: %v", err)
	}
	close(unblock)
	if err := awaitDocker(t, first); err != nil {
		t.Fatal(err)
	}
	assertRetained(t, f, p, mc.ID, "running")
	if len(f.snapshot().UnpauseCalls) != 1 {
		t.Fatal("waiter issued another unpause")
	}
}

func TestFreezeStopWinsBeforeIdleScan(t *testing.T) {
	f, p, mc := newFreezePool(t)
	entered, unblock := make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.stopHook = func(ctx context.Context, id string) error {
		close(entered)
		select {
		case <-unblock:
			f.setState(id, "exited")
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Unlock()
	makeIdle(p, mc)
	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop(context.Background(), mc.ID) }()
	awaitDocker(t, entered)
	p.cleanup()
	if len(f.snapshot().PauseCalls) != 0 {
		t.Fatal("scanner paused explicit Stop")
	}
	frozen := make(chan error, 1)
	go func() { frozen <- p.freeze(mc) }()
	close(unblock)
	if err := awaitDocker(t, stopped); err != nil {
		t.Fatal(err)
	}
	if err := awaitDocker(t, frozen); err != nil {
		t.Fatal(err)
	}
	if len(p.List()) != 0 || len(f.snapshot().RemoveCalls) != 1 || len(f.snapshot().PauseCalls) != 0 {
		t.Fatal("stale idle candidate acted after removal")
	}
}

func TestFreezeShutdownDuringWakeRetainsSameID(t *testing.T) {
	f, p, mc := newFreezePool(t)
	makeIdle(p, mc)
	p.cleanup()
	entered := make(chan struct{})
	f.mu.Lock()
	f.unpauseHook = func(ctx context.Context, id string) error {
		close(entered)
		<-ctx.Done()
		f.setState(id, "running")
		return ctx.Err()
	}
	f.mu.Unlock()
	woke := make(chan error, 1)
	go func() {
		release, err := p.acquireID(context.Background(), mc.ID)
		if release != nil {
			release()
		}
		woke <- err
	}()
	awaitDocker(t, entered)
	stopped := make(chan struct{})
	go func() { p.Shutdown(context.Background()); close(stopped) }()
	if err := awaitDocker(t, woke); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown did not cancel wake: %v", err)
	}
	awaitDocker(t, stopped)
	assertRetained(t, f, p, mc.ID, "running")
	if p.List()[0].Active != 0 {
		t.Fatal("shutdown wake leaked pin")
	}
}

func TestFreezeShutdownBeforePauseDoesNotIssuePause(t *testing.T) {
	f, p, mc := newFreezePool(t)
	entered := make(chan struct{})
	var calls atomic.Int32
	f.mu.Lock()
	f.containerInspectHook = func(ctx context.Context, id string) (container.InspectResponse, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-ctx.Done()
		}
		// First response arrives after shutdown, before scanner's Pause call.
		return container.InspectResponse{ID: id, State: fakeState("running"), Config: &container.Config{Labels: containerLabels(p.cfg.Owner)}}, nil
	}
	f.mu.Unlock()
	makeIdle(p, mc)
	finished := make(chan struct{})
	go func() { p.cleanup(); close(finished) }()
	awaitDocker(t, entered)
	p.Shutdown(context.Background())
	awaitDocker(t, finished)
	assertRetained(t, f, p, mc.ID, "running")
	if len(f.snapshot().PauseCalls) != 0 {
		t.Fatal("scanner issued Pause after shutdown")
	}
}

func TestFreezeQueuedStopShutdownRace(t *testing.T) {
	f, p, mc := newFreezePool(t)
	entered := make(chan struct{})
	f.mu.Lock()
	f.pauseHook = func(ctx context.Context, id string) error {
		close(entered)
		<-ctx.Done()
		f.setState(id, "paused")
		return ctx.Err()
	}
	f.mu.Unlock()
	makeIdle(p, mc)
	frozen := make(chan struct{})
	go func() { p.cleanup(); close(frozen) }()
	awaitDocker(t, entered)
	waitCtx := &leaseWaitContext{Context: context.Background(), selecting: make(chan struct{})}
	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop(waitCtx, mc.ID) }()
	awaitDocker(t, waitCtx.selecting)
	p.Shutdown(context.Background())
	if err := awaitDocker(t, stopped); err == nil {
		t.Fatal("queued Stop survived shutdown")
	}
	awaitDocker(t, frozen)
	assertRetained(t, f, p, mc.ID, "frozen")
}

func TestFreezeDoesNotHoldGlobalMutexOverDockerIO(t *testing.T) {
	f, p, mc := newFreezePool(t)
	entered, unblock := make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.pauseHook = func(ctx context.Context, id string) error {
		close(entered)
		select {
		case <-unblock:
			f.setState(id, "paused")
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Unlock()
	makeIdle(p, mc)
	frozen := make(chan error, 1)
	go func() { frozen <- p.freeze(mc) }()
	awaitDocker(t, entered)
	listed := make(chan []ContainerInfo, 1)
	go func() { listed <- p.List() }()
	if got := awaitDocker(t, listed); len(got) != 1 || got[0].ID != mc.ID {
		t.Fatalf("registry read blocked or changed during Docker I/O: %+v", got)
	}
	close(unblock)
	if err := awaitDocker(t, frozen); err != nil {
		t.Fatal(err)
	}
	if len(p.List()) != 1 {
		t.Fatal("freeze replaced the singleton computer")
	}
}

func TestFreezeActivePhysicalExitCannotRestart(t *testing.T) {
	f, p, mc := newFreezePool(t)
	release, err := p.acquireID(context.Background(), mc.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	f.setState(mc.ID, "exited")
	if _, err := p.GetOrCreate(context.Background(), "image", nil, nil); err == nil {
		t.Fatal("active exited environment restarted")
	}
	assertRetained(t, f, p, mc.ID, "quarantined")
	if len(f.snapshot().StartCalls) != 1 || p.List()[0].Active != 1 {
		t.Fatal("physical exit dropped active work or restarted")
	}
}

func TestFreezeShutdownBoundedWhenDaemonIgnoresCancellation(t *testing.T) {
	f, p, mc := newFreezePool(t)
	entered, unblock := make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.pauseHook = func(_ context.Context, id string) error {
		close(entered)
		<-unblock
		f.setState(id, "paused")
		return nil
	}
	f.mu.Unlock()
	makeIdle(p, mc)
	finished := make(chan struct{})
	go func() { p.cleanup(); close(finished) }()
	awaitDocker(t, entered)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	p.Shutdown(ctx)
	if ctx.Err() == nil {
		t.Fatal("shutdown did not await in-flight pause within its budget")
	}
	if len(f.snapshot().RemoveCalls) != 0 || len(p.List()) != 1 {
		t.Fatal("bounded shutdown destroyed in-flight environment")
	}
	close(unblock)
	awaitDocker(t, finished)
	assertRetained(t, f, p, mc.ID, "frozen")
	p.cleanup()
	if len(f.snapshot().PauseCalls) != 1 {
		t.Fatal("closed scanner issued another pause")
	}
}

func TestFreezeFailedCreationRetainsOriginalID(t *testing.T) {
	f := &fakeDocker{startErr: errFake, removeErr: errFake}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", Image: "image"})
	if _, err := p.GetOrCreate(context.Background(), "image", nil, nil); err == nil {
		t.Fatal("failed creation succeeded")
	}
	if got := p.List(); len(got) != 1 || got[0].ID != "created-container-0001" {
		t.Fatalf("failed start lost its original ID: %+v", got)
	}
	if _, err := p.GetOrCreate(context.Background(), "image", nil, nil); err == nil {
		t.Fatal("failed start accepted work without reconciling the original ID")
	}
	if _, err := p.GetOrCreate(context.Background(), "other", nil, nil); err == nil {
		t.Fatal("failed start allowed a runtime image replacement")
	}
	p.cleanup()
	p.Shutdown(context.Background())
	if len(f.snapshot().RemoveCalls) != 0 || f.snapshot().CreateCalls != 1 || len(p.List()) != 1 {
		t.Fatal("failed original ID was automatically removed or replaced")
	}
}

func TestFreezeShutdownRetainsNeverServedCreation(t *testing.T) {
	entered := make(chan struct{})
	f := &fakeDocker{startHook: func(ctx context.Context, _ string) error { close(entered); <-ctx.Done(); return ctx.Err() }}
	p := NewContainerPool(f, PoolConfig{Owner: "test-owner", Image: "image"})
	created := make(chan error, 1)
	go func() { _, err := p.GetOrCreate(context.Background(), "image", nil, nil); created <- err }()
	awaitDocker(t, entered)
	p.Shutdown(context.Background())
	if err := awaitDocker(t, created); err == nil {
		t.Fatal("cancelled creation succeeded")
	}
	if got := p.List(); len(got) != 1 || got[0].ID != "created-container-0001" || len(f.snapshot().RemoveCalls) != 0 {
		t.Fatalf("shutdown did not retain the known original ID: %+v", got)
	}
}

func TestFreezeLogReclaimResults(t *testing.T) {
	for _, tc := range []struct {
		name, status, code string
		before, after      uint64
		reclaimed          string // Empty means the counters are not valid.
	}{
		{"ok-positive", "ok", "", 100, 40, "60"},
		{"ok-zero", "ok", "", 0, 0, "0"},
		{"ok-negative", "ok", "", 40, 100, "0"},
		{"ok-counters-unavailable", "ok", "", 100, 40, ""},
		{"failed-valid-counters", "failed", "reclaim_failed", 100, 40, "60"},
		{"partial", "partial", "reclaim_partial", 100, 40, "60"},
		{"skipped", "skipped", "", 100, 100, "0"},
		{"busy", "busy", "", 100, 40, ""},
		{"unsupported", "unsupported", "invalid_cgroup", 100, 40, ""},
		{"timeout", "timeout", "deadline_exceeded", 100, 40, ""},
		{"permission_denied", "permission_denied", "access_denied", 100, 40, ""},
		{"failed", "failed", "reclaim_failed", 100, 40, ""},
		{"canceled", "canceled", "canceled", 100, 40, ""},
		{"partial_counters_unavailable", "partial", "partial_counters_unavailable", 100, 40, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p, mc := newFreezePool(t)
			logs := captureFreezeLogs(t, p)
			result := reclaim.Result{
				Status: tc.status, Error: tc.code, DurationMS: 17,
				BeforeBytes: tc.before, AfterBytes: tc.after,
				SwapBeforeBytes: 999, SwapAfterBytes: 111,
				Method: "native", CountersValid: tc.reclaimed != "", PolicyRestored: true, Errno: 5,
			}
			if tc.reclaimed != "" {
				result.ReclaimedBytes, _ = strconv.ParseUint(tc.reclaimed, 10, 64)
			}
			p.mu.Lock()
			p.reclaim = mockReclaim(func(context.Context, string, string) reclaim.Result {
				return result
			})
			p.mu.Unlock()
			makeIdle(p, mc)
			p.cleanup()
			// Cache publication precedes logging, so wait for the writer notification.
			finish := logs.wait(t, "event=reclaim", "epoch=1", "phase=finish")
			assertFreezeLogFields(t, finish, "container="+mc.ID, "status="+tc.status, "error="+strconv.Quote(tc.code), "duration_ms=17", "published=true", "canceled=false", "superseded=false", `method="native"`, "policy_restored=true", "errno=5", fmt.Sprintf("counters_valid=%t", result.CountersValid))
			if tc.reclaimed != "" {
				assertFreezeLogFields(t, finish,
					fmt.Sprintf("memory_before_bytes=%d", tc.before),
					fmt.Sprintf("memory_after_bytes=%d", tc.after),
					"memory_reclaimed_bytes="+tc.reclaimed)
			} else if strings.Contains(finish, "memory_") {
				t.Fatalf("invalid counters logged: %s", finish)
			}
			if strings.Contains(strings.ToLower(strings.Join(logs.snapshot(), "\n")), "swap") {
				t.Fatalf("swap counters must never be logged: %q", logs.snapshot())
			}
			p.cleanup()
			lines := logs.event(t, "reclaim", 2)
			assertFreezeLogFields(t, lines[0], "container="+mc.ID, "epoch=1", "phase=start")
			if got := p.List()[0].Reclaim; got == nil || *got != result {
				t.Fatalf("logging changed reclaim publication: %+v", got)
			}
			assertRetained(t, f, p, mc.ID, "frozen")
		})
	}
}

func awaitReclaimResult(t *testing.T, p *ContainerPool, status string) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		p.mu.RLock()
		ready := false
		for _, mc := range p.containers {
			ready = mc.reclaimResult != nil && mc.reclaimResult.Status == status
		}
		changed := p.changed
		p.mu.RUnlock()
		if ready {
			return
		}
		select {
		case <-changed:
		case <-deadline.C:
			t.Fatal("reclaim result not published")
		}
	}
}

func TestFreezeReclaimLogCancelDoesNotBlockWakeOrPublishOldEpoch(t *testing.T) {
	f, p, mc := newFreezePool(t)
	logs := captureFreezeLogs(t, p)
	started := make(chan context.Context, 2)
	finishOld := make(chan struct{})
	var once sync.Once
	releaseOld := func() { once.Do(func() { close(finishOld) }) }
	defer releaseOld()
	var calls atomic.Int32
	p.mu.Lock()
	p.reclaim = mockReclaim(func(ctx context.Context, id, owner string) reclaim.Result {
		if id != mc.ID || owner != p.cfg.Owner {
			t.Error("wrong reclaim ownership")
		}
		n := calls.Add(1)
		started <- ctx
		if n == 1 {
			<-finishOld
			return reclaim.Result{Status: "partial", Error: "reclaim_partial", CountersValid: true, ReclaimedBytes: 25, BeforeBytes: 100, AfterBytes: 75}
		}
		return reclaim.Result{Status: "ok", CountersValid: true, ReclaimedBytes: 50, BeforeBytes: 100, AfterBytes: 50}
	})
	p.mu.Unlock()
	makeIdle(p, mc)
	p.cleanup()
	first := awaitDocker(t, started)
	// A helper deliberately ignoring cancellation must not own a pin/lease.
	wake := make(chan error, 1)
	go func() {
		release, err := p.acquireID(context.Background(), mc.ID)
		if release != nil {
			release()
		}
		wake <- err
	}()
	if err := awaitDocker(t, wake); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.Done():
	default:
		t.Fatal("wake did not cancel reclaim immediately")
	}
	makeIdle(p, mc)
	p.cleanup()
	awaitDocker(t, started)
	awaitReclaimResult(t, p, "ok")
	newFinish := logs.wait(t, "event=reclaim", "epoch=2", "phase=finish")
	assertFreezeLogFields(t, newFinish, "status=ok", "published=true", "canceled=false", "superseded=false", "memory_reclaimed_bytes=50")
	releaseOld()
	oldFinish := logs.wait(t, "event=reclaim", "epoch=1", "phase=finish")
	assertFreezeLogFields(t, oldFinish, "status=partial", `error="reclaim_partial"`, "published=false", "canceled=true", "superseded=true", "memory_before_bytes=100", "memory_after_bytes=75", "memory_reclaimed_bytes=25")
	for _, line := range []string{oldFinish, newFinish} {
		assertFreezeLogDuration(t, line)
	}
	lines := logs.event(t, "reclaim", 4)
	assertFreezeLogFields(t, lines[0], "epoch=1", "phase=start")
	assertFreezeLogFields(t, lines[1], "epoch=2", "phase=start")
	// Observe the old completion after the new freeze has published its result.
	p.mu.Lock()
	epoch := mc.reclaimEpoch
	p.mu.Unlock()
	if epoch != 2 {
		t.Fatalf("freeze epochs: %d", epoch)
	}
	release, err := p.acquireID(context.Background(), mc.ID)
	if err != nil {
		t.Fatal(err)
	}
	release()
	infos := p.List()
	if infos[0].Reclaim == nil || infos[0].Reclaim.Status != "ok" {
		t.Fatalf("stale result overwrote next freeze: %+v", infos)
	}
	infos[0].Reclaim.Status = "mutated copy"
	if p.List()[0].Reclaim.Status != "ok" {
		t.Fatal("List exposed mutable reclaim state")
	}
	assertRetained(t, f, p, mc.ID, "running")
}

func TestFreezeReclaimLogCancellationAtLaunch(t *testing.T) {
	_, p, mc := newFreezePool(t)
	logs := captureFreezeLogs(t, p)
	var calls atomic.Int32
	p.mu.Lock()
	p.reclaim = mockReclaim(func(ctx context.Context, _, _ string) reclaim.Result {
		calls.Add(1)
		<-ctx.Done()
		return reclaim.Result{Status: "cancelled"}
	})
	// Cancellation is installed synchronously, even if the goroutine has not run.
	mc.Status = "frozen"
	p.startReclaimLocked(mc)
	p.cancelReclaimLocked(mc)
	p.mu.Unlock()
	finish := logs.wait(t, "event=reclaim", "epoch=1", "phase=finish")
	assertFreezeLogFields(t, finish, "container="+mc.ID, "status=canceled", "reason=before_start", "published=false")
	logs.event(t, "reclaim", 1) // A canceled launch must not invent a start.
	if strings.Contains(finish, "memory_") || strings.Contains(finish, "swap") {
		t.Fatalf("unstarted reclaim logged counters: %s", finish)
	}
	p.Shutdown(context.Background())
	if calls.Load() != 0 || p.List()[0].Active != 0 || p.List()[0].Reclaim != nil {
		t.Fatal("cancelled launch published a result or pinned the environment")
	}
}

func TestFreezeLogShutdownDoesNotWaitForReclaimHelper(t *testing.T) {
	f, p, mc := newFreezePool(t)
	logs := captureFreezeLogs(t, p)
	entered, unblock := make(chan context.Context, 1), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(unblock) }) }
	defer release()
	p.mu.Lock()
	p.reclaim = mockReclaim(func(ctx context.Context, _, _ string) reclaim.Result {
		entered <- ctx
		<-unblock
		return reclaim.Result{Status: "canceled", Error: "canceled", BeforeBytes: 100}
	})
	p.mu.Unlock()
	makeIdle(p, mc)
	p.cleanup()
	ctx := awaitDocker(t, entered)
	stopped := make(chan struct{})
	go func() { p.Shutdown(context.Background()); close(stopped) }()
	awaitDocker(t, stopped)
	select {
	case <-ctx.Done():
	default:
		t.Fatal("shutdown did not cancel helper")
	}
	assertRetained(t, f, p, mc.ID, "frozen")
	release()
	finish := logs.wait(t, "event=reclaim", "epoch=1", "phase=finish")
	assertFreezeLogFields(t, finish, "status=canceled", `error="canceled"`, "published=false", "canceled=true", "superseded=false")
	assertFreezeLogDuration(t, finish)
	if strings.Contains(finish, "memory_") || strings.Contains(finish, "swap") {
		t.Fatalf("canceled reclaim logged invalid counters: %s", finish)
	}
	assertFreezeLogFields(t, logs.event(t, "reclaim", 2)[0], "epoch=1", "phase=start")
}
