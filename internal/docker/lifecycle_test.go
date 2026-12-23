package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/execopts"

	"github.com/moby/moby/client"
)

type cancellationDocker struct {
	fakeDocker
}

func (f *cancellationDocker) ContainerRemove(ctx context.Context, id string, opts client.ContainerRemoveOptions) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("cleanup must have deadline")
	}
	return f.fakeDocker.ContainerRemove(ctx, id, opts)
}

func TestRunningPersistentCancellationKeepsContainer(t *testing.T) {
	attached := make(chan string, 1)
	f := &cancellationDocker{fakeDocker: fakeDocker{
		attachBlocking: true, attachStdout: "partial stdout", attachStderr: "partial stderr",
		onRequest: func(id string, _ execsupervisor.Request) { attached <- id },
	}}
	p := NewContainerPool(f, PoolConfig{})
	defer p.Shutdown(context.Background())
	d := &DockerRunner{cli: f, pool: p}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan executionResult, 1)
	go func() { done <- executeTestRequest(ctx, d, false) }()
	id := awaitDocker(t, attached)
	before := p.List()[0]
	// An already-cancelled request must not start work or disturb this exec.
	cancelled, cancelOther := context.WithCancel(context.Background())
	cancelOther()
	_, _, _, err := d.RunBashCommand(cancelled, "img", "true", nil, nil, execopts.Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-execution cancellation: %v", err)
	}
	cancel()
	result := awaitDocker(t, done)
	if !errors.Is(result.err, context.Canceled) || result.exitCode != 137 ||
		result.stdout != "partial stdout" || result.stderr != "partial stderr" {
		t.Fatalf("lost partial output or cancellation: %+v", result)
	}
	snapshot := f.snapshot()
	if len(snapshot.RemoveCalls)+len(snapshot.StopCalls) != 0 {
		t.Fatalf("request cancellation killed the shared environment: %+v", snapshot)
	}
	exec := snapshot.Execs[id]
	if exec.CloseWriteCalls != 1 || exec.Running || exec.InspectCalls == 0 {
		t.Fatalf("cancellation must half-close and confirm exec termination: %+v", exec)
	}
	if got := p.List(); len(got) != 1 || got[0].ID != before.ID || got[0].Status != "running" || !got[0].LastUsed.After(before.LastUsed) {
		t.Fatalf("cancellation must release a reusable environment: %+v", got)
	}
	f.mu.Lock()
	f.attachBlocking, f.onRequest = false, nil
	f.mu.Unlock()
	if _, _, _, err := d.RunBashCommand(context.Background(), "img", "true", nil, nil, execopts.Options{}); err != nil {
		t.Fatalf("environment was not reusable: %v", err)
	}
	if f.snapshot().CreateCalls != 1 {
		t.Fatal("cancellation recreated the environment")
	}
}

func TestFailedRemovalQuarantinesContainer(t *testing.T) {
	f := &fakeDocker{removeErr: errFake}
	p := NewContainerPool(f, PoolConfig{})
	defer p.Shutdown(context.Background())
	mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.retire(mc.ID); err == nil {
		t.Fatal("expected failed cleanup")
	}
	if _, err := p.GetOrCreate(context.Background(), "img", nil, nil); err == nil {
		t.Fatal("must not reuse orphaned exec container")
	}
	if f.createCalls != 1 {
		t.Fatal("must not create while failed removal remains")
	}
}

func TestLeaseCancellationDoesNotAffectOtherImage(t *testing.T) {
	p := NewContainerPool(&fakeDocker{}, PoolConfig{})
	defer p.Shutdown(context.Background())
	release, err := p.lease(context.Background(), "create:first")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.lease(ctx, "create:first"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	other, err := p.lease(context.Background(), "create:other")
	if err != nil {
		t.Fatal(err)
	}
	other()
}

func TestRunningCancellationKeepsEnvironmentAndCleansSource(t *testing.T) {
	for _, code := range []bool{false, true} {
		for _, deadline := range []bool{false, true} {
			t.Run(fmt.Sprintf("code=%v/deadline=%v", code, deadline), func(t *testing.T) {
				temp := t.TempDir()
				t.Setenv("TMPDIR", temp)
				started := make(chan string, 1)
				f := &cancellationDocker{fakeDocker: fakeDocker{
					attachBlocking: true, attachStdout: "partial stdout\n", attachStderr: "partial stderr\n",
					onRequest: func(id string, _ execsupervisor.Request) { started <- id },
				}}
				p := NewContainerPool(f, PoolConfig{Owner: "test-owner"})
				defer p.Shutdown(context.Background())
				d := &DockerRunner{cli: f, pool: p}
				mc, err := p.GetOrCreate(context.Background(), "img", nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				// The deadline tests a running request, not copying the supervisor binary.
				if _, err := p.ensureSupervisor(context.Background(), mc.ID); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				wantErr := context.Canceled
				if deadline {
					cancel()
					ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
					wantErr = context.DeadlineExceeded
				}
				defer cancel()
				done := make(chan executionResult, 1)
				go func() { done <- executeTestRequest(ctx, d, code) }()
				id := awaitDocker(t, started)
				if !deadline {
					cancel()
				}
				select {
				case result := <-done:
					if !errors.Is(result.err, wantErr) || result.exitCode != 137 ||
						result.stdout != "partial stdout\n" || result.stderr != "partial stderr\n" {
						t.Fatalf("lost partial output or cancellation: %+v", result)
					}
				case <-time.After(time.Second):
					t.Fatal("wait ignored cancellation")
				}
				snapshot := f.snapshot()
				exec := snapshot.Execs[id]
				if len(snapshot.RemoveCalls)+len(snapshot.StopCalls) != 0 || exec.Running || exec.CloseWriteCalls != 1 || exec.InspectCalls == 0 || len(p.List()) != 1 || p.List()[0].Status != "running" {
					t.Fatalf("cancellation must clean the request and retain its environment: %+v", snapshot)
				}
				files, _ := os.ReadDir(temp)
				if len(files) != 0 {
					t.Fatalf("source leaked: %v", files)
				}
			})
		}
	}
}

type executionResult struct {
	stdout, stderr string
	exitCode       int
	err            error
}

func executeTestRequest(ctx context.Context, d *DockerRunner, code bool) executionResult {
	var result executionResult
	if code {
		result.stdout, result.stderr, result.exitCode, result.err = d.RunCode(ctx, "img", "source", "python3", ".py", nil, nil, nil, execopts.Options{})
	} else {
		result.stdout, result.stderr, result.exitCode, result.err = d.RunBashCommand(ctx, "img", "sleep 99", nil, nil, execopts.Options{})
	}
	return result
}

func TestOutputErrorsPreserveResult(t *testing.T) {
	for _, code := range []bool{false, true} {
		for _, cancelled := range []bool{false, true} {
			for _, copyFailure := range []bool{false, true} {
				t.Run(fmt.Sprintf("code=%v/cancelled=%v/copy=%v", code, cancelled, copyFailure), func(t *testing.T) {
					started := make(chan string, 1)
					f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
					d := newTestDockerRunner(t, f)
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					done := make(chan executionResult, 1)
					go func() { done <- executeTestRequest(ctx, d, code) }()
					id := awaitDocker(t, started)
					wantOut, wantErrOut := "", ""
					if copyFailure {
						wantOut, wantErrOut = "saved stdout", "saved stderr"
					} else {
						f.mu.Lock()
						f.execInspectErr = errFake
						f.mu.Unlock()
					}
					if cancelled {
						f.mu.Lock()
						f.attachStdout, f.attachStderr, f.cancelReadErr = wantOut, wantErrOut, errFake
						f.mu.Unlock()
						cancel()
					} else {
						var readErr error
						if copyFailure {
							readErr = errFake
						}
						f.finishExec(id, wantOut, wantErrOut, 7, readErr)
					}
					result := awaitDocker(t, done)
					wantExit := 1
					if cancelled {
						wantExit = 137
					}
					if !errors.Is(result.err, errFake) || (cancelled && !errors.Is(result.err, context.Canceled)) ||
						result.stdout != wantOut || result.stderr != wantErrOut || result.exitCode != wantExit {
						t.Fatalf("lost stream error, partial output or cancellation: %+v", result)
					}
					infos := d.pool.List()
					wantStatus := "running"
					if !copyFailure {
						wantStatus = "quarantined"
					}
					if len(f.snapshot().RemoveCalls) != 0 || len(infos) != 1 || infos[0].Status != wantStatus {
						t.Fatal("output error removed the environment or lost quarantine")
					}
					d.pool.cleanup()
					if !copyFailure && (len(d.pool.List()) != 1 || d.pool.List()[0].Status != "quarantined" || len(f.snapshot().RemoveCalls) != 0) {
						t.Fatal("unconfirmed cleanup must remain quarantined after draining")
					}
				})
			}
		}
	}
}

func TestExecClosesBlockedReaderAtDeadline(t *testing.T) {
	started := make(chan string, 1)
	f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
	d := newTestDockerRunner(t, f)
	mc, release, err := d.pool.acquire(context.Background(), "img", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Archive the race binary before starting the blocked-output deadline.
	_, err = d.pool.ensureSupervisor(context.Background(), mc.ID)
	release()
	if err != nil {
		t.Fatal(err)
	}
	timeoutCause := errors.New("execution budget exhausted")
	ctx, cancel := context.WithTimeoutCause(context.Background(), 100*time.Millisecond, timeoutCause)
	defer cancel()
	done := make(chan executionResult, 1)
	go func() { done <- executeTestRequest(ctx, d, false) }()
	id := awaitDocker(t, started)
	result := awaitDocker(t, done)
	if !errors.Is(result.err, context.DeadlineExceeded) || !errors.Is(result.err, timeoutCause) || result.exitCode != 137 {
		t.Fatalf("lost deadline: %+v", result)
	}
	f.mu.Lock()
	conn := f.execs[id].conn
	f.mu.Unlock()
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if !conn.closed || !conn.writeClosed {
		t.Fatal("deadline did not half-close and close blocked output transport")
	}
}

func TestIdleCleanupSkipsActiveExecution(t *testing.T) {
	f := &fakeDocker{}
	p := NewContainerPool(f, PoolConfig{IdleTimeout: time.Hour})
	defer p.Shutdown(context.Background())
	mc, release, err := p.acquire(context.Background(), "img", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	second, err := p.pin(mc.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	stale := time.Now().Add(-2 * time.Hour)
	p.mu.Lock()
	mc.LastUsed = stale
	p.mu.Unlock()
	p.cleanup()
	if len(f.snapshot().PauseCalls)+len(f.snapshot().RemoveCalls) != 0 || !p.List()[0].LastUsed.Equal(stale) {
		t.Fatal("cleanup must neither remove nor refresh an active environment")
	}
	beforeRelease := time.Now()
	release()
	release() // Releases are idempotent, not exclusive execution locks.
	p.mu.RLock()
	active, used := mc.Active, mc.LastUsed
	p.mu.RUnlock()
	if active != 1 || used.Before(beforeRelease) {
		t.Fatalf("release must drop one reference and refresh LastUsed: active=%d used=%v", active, used)
	}
	second()
	p.cleanup()
	if len(f.snapshot().RemoveCalls) != 0 {
		t.Fatal("freshly released environment treated as idle")
	}
	p.mu.Lock()
	active = mc.Active
	mc.LastUsed = stale
	p.mu.Unlock()
	if active != 0 {
		t.Fatalf("active reference leaked: %d", active)
	}
	p.cleanup()
	if len(f.snapshot().RemoveCalls) != 0 || len(f.snapshot().PauseCalls) != 1 || p.List()[0].Status != "frozen" {
		t.Fatal("idle container not frozen and retained")
	}
}

// Channels, rather than elapsed sleeps, establish each concurrency milestone.
func awaitDocker[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for docker barrier")
		var zero T
		return zero
	}
}

func TestPersistentMixedRequestsExceedEnvironmentLimit(t *testing.T) {
	const count = 12
	attached := make(chan string, count)
	f := &fakeDocker{
		attachBlocking: true,
		onRequest:      func(id string, _ execsupervisor.Request) { attached <- id },
		copyFromFiles: map[string][]byte{
			computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
		},
	}
	p := NewContainerPool(f, PoolConfig{IdleTimeout: time.Hour, StateDir: t.TempDir()})
	defer p.Shutdown(context.Background())
	d := &DockerRunner{cli: f, pool: p}
	start := make(chan struct{})
	results := make([]chan executionResult, count)
	cancels := make([]context.CancelFunc, count)
	commands := make([]string, count)
	for i := range count {
		ctx, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel
		defer cancel()
		results[i] = make(chan executionResult, 1)
		commands[i] = fmt.Sprintf("printf 'request-%02d\\n'", i)
		if i%2 == 1 {
			commands[i] = fmt.Sprintf("# request-%02d\nprint('quotes: \\\" and $HOME')\n", i)
		}
		go func() {
			<-start
			var result executionResult
			if i%2 == 0 {
				result.stdout, result.stderr, result.exitCode, result.err = d.RunBashCommand(ctx, "shared", commands[i], nil, nil, execopts.Options{})
			} else {
				result.stdout, result.stderr, result.exitCode, result.err = d.RunCode(ctx, "shared", commands[i], "python3", ".py", []string{"-u"}, nil, nil, execopts.Options{})
			}
			results[i] <- result
		}()
	}
	close(start)
	// None can complete before the barrier opens, so reaching all twelve proves
	// The singleton lifecycle lease does not serialize executions once running.
	for range count {
		awaitDocker(t, attached)
	}
	snapshot := f.snapshot()
	if snapshot.CreateCalls != 1 || snapshot.CopyCalls != 1 || len(snapshot.Execs) != count {
		t.Fatalf("expected one environment/helper and twelve independent execs: %+v", snapshot)
	}
	infos := p.List()
	if len(infos) != 1 {
		t.Fatalf("expected one shared environment: %+v", infos)
	}
	ids := make([]string, count)
	for id, exec := range snapshot.Execs {
		if !exec.Attached || !exec.Running || exec.CloseWriteCalls != 0 || exec.ContainerID != infos[0].ID {
			t.Fatalf("exec did not remain independently attached: %+v", exec)
		}
		opts := exec.Options
		if !opts.AttachStdin || !opts.AttachStdout || !opts.AttachStderr || opts.TTY || len(opts.Cmd) != 2 ||
			!strings.HasPrefix(opts.Cmd[0], "/tmp/.agentcomputer-exec-") || opts.Cmd[1] != execsupervisor.Argument {
			t.Fatalf("expected private supervisor with open stdin: %+v", opts)
		}
		request := exec.Request
		if request.Deadline.IsZero() || len(exec.Payload) == 0 || exec.Payload[len(exec.Payload)-1] != '\n' {
			t.Fatalf("missing request framing/deadline: %+v", exec)
		}
		command := request.Args[len(request.Args)-1]
		if len(request.Files) != 0 {
			command = request.Files["script.py"]
			if len(request.Files) != 1 || !slices.Equal(request.Args, []string{"python3", "-u", "@agentcomputer-file:script.py"}) {
				t.Fatalf("source or interpreter args crossed requests: %+v", request)
			}
		} else if !slices.Equal(request.Args[:2], []string{"bash", "-c"}) {
			t.Fatalf("shell command missing from stdin request: %+v", request)
		}
		index := slices.Index(commands, command)
		if index < 0 || ids[index] != "" {
			t.Fatalf("missing, duplicate or corrupted request: %+v", request)
		}
		ids[index] = id
	}
	stale := time.Now().Add(-2 * time.Hour)
	p.mu.Lock()
	mc := p.containers[computerKey]
	active := mc.Active
	mc.LastUsed = stale
	p.mu.Unlock()
	if active < count {
		t.Fatalf("concurrent requests were not all pinned: %d", active)
	}
	p.cleanup()
	if len(f.snapshot().PauseCalls)+len(f.snapshot().RemoveCalls) != 0 || !p.List()[0].LastUsed.Equal(stale) {
		t.Fatal("cleanup removed or refreshed active requests")
	}
	// Cancel a code request while shell and code siblings remain attached.
	const cancelled = 1
	beforeRelease := time.Now()
	cancels[cancelled]()
	result := awaitDocker(t, results[cancelled])
	if !errors.Is(result.err, context.Canceled) || result.exitCode != 137 {
		t.Fatalf("cancelled request: %+v", result)
	}
	for i := range count {
		if i == cancelled {
			continue
		}
		select {
		case result := <-results[i]:
			t.Fatalf("cancelling one request ended sibling %d: %+v", i, result)
		default:
		}
	}
	p.cleanup()
	snapshot = f.snapshot()
	if len(snapshot.RemoveCalls)+len(snapshot.StopCalls) != 0 {
		t.Fatal("cancellation or cleanup killed the shared container")
	}
	for i, id := range ids {
		if i == cancelled {
			continue
		}
		f.finishExec(id, fmt.Sprintf("stdout-%02d", i), fmt.Sprintf("stderr-%02d", i), i%3, nil)
	}
	for i := range count {
		if i == cancelled {
			continue
		}
		result := awaitDocker(t, results[i])
		if result.err != nil || result.exitCode != i%3 || result.stdout != fmt.Sprintf("stdout-%02d", i) || result.stderr != fmt.Sprintf("stderr-%02d", i) {
			t.Fatalf("crossed output/exit status for request %d: %+v", i, result)
		}
	}
	p.mu.RLock()
	active, lastUsed := mc.Active, mc.LastUsed
	p.mu.RUnlock()
	if active != 0 || lastUsed.Before(beforeRelease) {
		t.Fatalf("references or idle clock not released: active=%d lastUsed=%v", active, lastUsed)
	}
	for _, exec := range f.snapshot().Execs {
		if exec.Running || exec.InspectCalls == 0 {
			t.Fatalf("returned without confirming exec termination: %+v", exec)
		}
		wantClose := 0
		if exec.ID == ids[cancelled] {
			wantClose = 1
		}
		if exec.CloseWriteCalls != wantClose {
			t.Fatalf("control EOF affected the wrong request: %+v", exec)
		}
	}
	p.cleanup()
	if len(p.List()) != 1 || len(f.snapshot().RemoveCalls) != 0 {
		t.Fatal("recently used shared environment was removed")
	}
	if _, err := p.GetOrCreate(context.Background(), "different-image", nil, nil); err == nil {
		t.Fatal("fixed computer image accepted a runtime override")
	}
}

func TestDifferentImageCannotCreateSecondComputer(t *testing.T) {
	f := &fakeDocker{}
	p := NewContainerPool(f, PoolConfig{Image: "computer:1"})
	defer p.Shutdown(context.Background())
	first, err := p.GetOrCreate(context.Background(), "computer:1", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := p.GetOrCreate(context.Background(), "other:1", nil, nil); err == nil || second != nil {
		t.Fatalf("runtime image override created another computer: %+v, %v", second, err)
	}
	if got := p.List(); len(got) != 1 || got[0].ID != first.ID || f.snapshot().CreateCalls != 1 {
		t.Fatalf("fixed computer identity changed: %+v", got)
	}
}

type leaseWaitContext struct {
	context.Context
	selecting chan struct{}
	once      sync.Once
}

func (ctx *leaseWaitContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.selecting) })
	return ctx.Context.Done()
}

func TestPersistentShutdownCancelsActiveAndWaitingRequests(t *testing.T) {
	const count = 3
	attached := make(chan string, count)
	f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { attached <- id }}
	p := NewContainerPool(f, PoolConfig{})
	defer p.Shutdown(context.Background())
	d := &DockerRunner{cli: f, pool: p}
	results := make(chan executionResult, count)
	for i := range count {
		go func() { results <- executeTestRequest(context.Background(), d, i%2 == 1) }()
	}
	for range count {
		awaitDocker(t, attached)
	}
	// Hold only a lifecycle lease, not an execution lock.
	release, err := p.lease(context.Background(), "create:waiting")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	waiting := make(chan error, 1)
	waitCtx := &leaseWaitContext{Context: context.Background(), selecting: make(chan struct{})}
	go func() {
		_, _, _, err := d.RunBashCommand(waitCtx, "waiting", "true", nil, nil, execopts.Options{})
		waiting <- err
	}()
	// Done is evaluated by lease's select after its waiter reference is added.
	awaitDocker(t, waitCtx.selecting)
	shutdown := make(chan struct{})
	go func() { p.Shutdown(context.Background()); close(shutdown) }()
	if err := awaitDocker(t, waiting); err == nil {
		t.Fatal("shutdown failed to wake/refuse lifecycle waiter")
	}
	for range count {
		result := awaitDocker(t, results)
		if !errors.Is(result.err, context.Canceled) || result.exitCode != 137 {
			t.Fatalf("shutdown did not cancel an active request: %+v", result)
		}
	}
	awaitDocker(t, shutdown)
	snapshot := f.snapshot()
	if len(snapshot.RemoveCalls) != 0 || len(p.List()) != 1 || p.List()[0].Status != "running" || p.List()[0].Active != 0 {
		t.Fatalf("shutdown must retain the environment after draining: %+v", snapshot)
	}
	for _, exec := range snapshot.Execs {
		if exec.Running || exec.CloseWriteCalls != 1 || exec.InspectCalls == 0 {
			t.Fatalf("shutdown removed before supervisor termination: %+v", exec)
		}
	}
	if _, err := p.GetOrCreate(context.Background(), "img", nil, nil); err == nil {
		t.Fatal("shutdown registry accepted new work")
	}
}

func TestPersistentCancellationWaitsForInspectBeforeRelease(t *testing.T) {
	attached, inspecting := make(chan string, 1), make(chan struct{})
	stopped := make(chan struct{})
	var once sync.Once
	allowStopped := func() { once.Do(func() { close(stopped) }) }
	defer allowStopped()
	attempt := 0
	f := &fakeDocker{
		attachBlocking: true,
		onRequest:      func(id string, _ execsupervisor.Request) { attached <- id },
		inspectHook: func(ctx context.Context, id string) (client.ExecInspectResult, error) {
			attempt++
			if attempt == 1 {
				return client.ExecInspectResult{Running: true}, nil
			}
			close(inspecting)
			select {
			case <-stopped:
				return client.ExecInspectResult{ExitCode: 137}, nil
			case <-ctx.Done():
				return client.ExecInspectResult{}, ctx.Err()
			}
		},
	}
	p := NewContainerPool(f, PoolConfig{IdleTimeout: time.Hour})
	defer p.Shutdown(context.Background())
	d := &DockerRunner{cli: f, pool: p}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan executionResult, 1)
	go func() { done <- executeTestRequest(ctx, d, false) }()
	id := awaitDocker(t, attached)
	stale := time.Now().Add(-2 * time.Hour)
	p.mu.Lock()
	p.containers[computerKey].LastUsed = stale
	p.mu.Unlock()
	cancel()
	awaitDocker(t, inspecting)
	select {
	case result := <-done:
		t.Fatalf("request returned before Docker confirmed termination: %+v", result)
	default:
	}
	p.cleanup()
	if len(f.snapshot().PauseCalls)+len(f.snapshot().RemoveCalls) != 0 || !p.List()[0].LastUsed.Equal(stale) {
		t.Fatal("inspect phase lost its active reference or refreshed LastUsed early")
	}
	allowStopped()
	result := awaitDocker(t, done)
	if !errors.Is(result.err, context.Canceled) || result.exitCode != 137 {
		t.Fatalf("lost cancellation after inspect: %+v", result)
	}
	if f.snapshot().Execs[id].InspectCalls != 2 || !p.List()[0].LastUsed.After(stale) {
		t.Fatal("did not poll running exec and release after termination")
	}
}

func TestPersistentFailuresDoNotKillSibling(t *testing.T) {
	for _, failure := range []string{"attach", "output copy", "inspect", "exec create"} {
		t.Run(failure, func(t *testing.T) {
			attached := make(chan string, 2)
			f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { attached <- id }}
			p := NewContainerPool(f, PoolConfig{})
			defer p.Shutdown(context.Background())
			d := &DockerRunner{cli: f, pool: p}
			peer := make(chan executionResult, 1)
			go func() { peer <- executeTestRequest(context.Background(), d, false) }()
			peerID := awaitDocker(t, attached)
			f.mu.Lock()
			switch failure {
			case "attach":
				f.attachErr = errFake
			case "inspect":
				f.execInspectErr = errFake
			case "exec create":
				f.execCreateErr = errFake
			}
			f.mu.Unlock()
			failed := make(chan executionResult, 1)
			go func() {
				var result executionResult
				result.stdout, result.stderr, result.exitCode, result.err = d.RunCode(context.Background(), "img", "source", "python3", ".py", nil, nil, nil, execopts.Options{})
				failed <- result
			}()
			if failure == "output copy" || failure == "inspect" {
				id := awaitDocker(t, attached)
				var readErr error
				if failure == "output copy" {
					readErr = errFake
				}
				f.finishExec(id, "failed request stdout", "failed request stderr", 0, readErr)
			}
			result := awaitDocker(t, failed)
			if !errors.Is(result.err, errFake) {
				t.Fatalf("injected failure lost: %+v", result)
			}
			if (failure == "output copy" || failure == "inspect") &&
				(result.stdout != "failed request stdout" || result.stderr != "failed request stderr") {
				t.Fatalf("partial output lost on failure: %+v", result)
			}
			f.mu.Lock()
			f.copyErr, f.attachErr, f.execInspectErr, f.execCreateErr = nil, nil, nil, nil
			f.mu.Unlock()
			p.cleanup()
			if failure == "inspect" {
				p.mu.RLock()
				mc := p.containers[computerKey]
				status, active := mc.Status, mc.Active
				p.mu.RUnlock()
				if status == "running" || active == 0 {
					t.Fatal("unconfirmed termination must quarantine without dropping sibling references")
				}
				if _, err := p.GetOrCreate(context.Background(), "img", nil, nil); err == nil {
					t.Fatal("quarantined environment accepted work while sibling was active")
				}
			}
			snapshot := f.snapshot()
			if len(snapshot.StopCalls)+len(snapshot.RemoveCalls) != 0 || !snapshot.Execs[peerID].Running || snapshot.Execs[peerID].CloseWriteCalls != 0 {
				t.Fatalf("request failure interrupted sibling: %+v", snapshot)
			}
			select {
			case result := <-peer:
				t.Fatalf("sibling exited before its own completion: %+v", result)
			default:
			}
			f.finishExec(peerID, "sibling stdout", "sibling stderr", 7, nil)
			result = awaitDocker(t, peer)
			if result.err != nil || result.exitCode != 7 || result.stdout != "sibling stdout" || result.stderr != "sibling stderr" {
				t.Fatalf("failure leaked into sibling result: %+v", result)
			}
			if failure == "inspect" {
				p.cleanup()
				if len(f.snapshot().RemoveCalls) != 0 || len(p.List()) != 1 || p.List()[0].Status != "quarantined" {
					t.Fatal("drained quarantined environment must remain registered")
				}
			}
		})
	}
}
