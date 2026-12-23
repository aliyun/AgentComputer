package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/execopts"

	"github.com/moby/moby/client"
)

func TestCompletionOutput(t *testing.T) {
	const token = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	for _, size := range []int{0, 1, 100, 65536, 100000} {
		for _, code := range []int{0, 125, 137, 255} {
			for _, chunk := range []int{1, 7, 4096, 200000} {
				t.Run(fmt.Sprintf("size=%d/code=%d/chunk=%d", size, code, chunk), func(t *testing.T) {
					text := strings.Repeat("x", size)
					data := []byte(text + execsupervisor.Completion(token, code))
					output := execsupervisor.NewOutput(token)
					for offset := 0; offset < len(data); offset += chunk {
						part := data[offset:min(offset+chunk, len(data))]
						if n, err := output.Stderr.Write(part); n != len(part) || err != nil {
							t.Fatalf("did not consume all output: %d, %v", n, err)
						}
					}
					_, got, confirmed := output.Finish(code)
					if !confirmed || got != text[:min(len(text), 65536)] {
						t.Fatalf("receipt/output mismatch: confirmed=%v length=%d", confirmed, len(got))
					}
				})
			}
		}
	}
	for _, test := range []struct {
		name, input, want string
	}{
		{"missing", "stderr without newline", "stderr without newline"},
		{"wrong exit code", "error" + execsupervisor.Completion(token, 125), "error"},
		{"wrong nonce", execsupervisor.Completion("OTHER", 0), execsupervisor.Completion("OTHER", 0)},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := execsupervisor.NewOutput(token)
			_, _ = output.Stderr.Write([]byte(test.input))
			if _, got, confirmed := output.Finish(0); confirmed || got != test.want {
				t.Fatalf("incorrect receipt handling: %q, %v", got, confirmed)
			}
		})
	}
}

func TestSecretSensitivitySurvivesPrivateRequestAndBackgroundCleanup(t *testing.T) {
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	for _, code := range []bool{false, true} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			logs.Reset()
			started := make(chan string, 1)
			f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
			d := newTestDockerRunner(t, f)
			done := make(chan executionResult, 1)
			go func() {
				options := execopts.Options{Env: map[string]string{"KEY": "TEST_ONLY_PRIVATE_OUTPUT"}, SecretSensitive: true}
				var result executionResult
				if code {
					result.stdout, result.stderr, result.exitCode, result.err = d.RunCode(context.Background(), "img", "source", "python3", ".py", nil, nil, nil, options)
				} else {
					result.stdout, result.stderr, result.exitCode, result.err = d.RunBashCommand(context.Background(), "img", "script", nil, nil, options)
				}
				done <- result
			}()
			id := awaitDocker(t, started)
			request := f.snapshot().Execs[id].Request
			if !request.SecretSensitive || !strings.Contains(strings.Join(request.Env, "\n"), "KEY=TEST_ONLY_PRIVATE_OUTPUT") {
				t.Fatal("private request lost classification or per-request environment")
			}
			f.backgroundExec(id, "TEST_ONLY_PRIVATE_OUTPUT", "TEST_ONLY_PRIVATE_OUTPUT", 9)
			result := awaitDocker(t, done)
			if result.err != nil || result.exitCode != 9 || result.stdout != "TEST_ONLY_PRIVATE_OUTPUT" || result.stderr != "TEST_ONLY_PRIVATE_OUTPUT" {
				t.Fatal("caller output was redacted or changed")
			}
			f.finishExec(id, "late output", "TEST_ONLY_PRIVATE_OUTPUT", 9, errors.New("TEST_ONLY_PRIVATE_ERROR_CHAIN"))
			awaitPoolIdle(t, d.pool, false)
			if strings.Contains(logs.String(), "TEST_ONLY_") || !strings.Contains(logs.String(), "event=background_cleanup_failed") || !strings.Contains(logs.String(), "secret_sensitive=true") {
				t.Fatal("sensitive background cleanup leaked raw output/error or lost classification")
			}
		})
	}
}

func TestBackgroundRequestsShareEnvironmentCapacity(t *testing.T) {
	started := make(chan string, 2)
	f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
	r := newTestDockerRunner(t, f)
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, _, _, err := r.RunBashCommand(context.Background(), "image", "sleep 1 &", nil, nil, execopts.Options{})
			results <- err
		}()
	}
	ids := []string{awaitDocker(t, started), awaitDocker(t, started)}
	for _, id := range ids {
		f.backgroundExec(id, "", "", 0)
	}
	for range 2 {
		if err := awaitDocker(t, results); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.pool.List()) != 1 || f.snapshot().CreateCalls != 1 {
		t.Fatal("background requests must share the same-image environment")
	}
	if _, _, _, err := r.RunBashCommand(context.Background(), "other-image", "true", nil, nil, execopts.Options{}); err == nil {
		t.Fatal("background environment must count toward capacity")
	}
	for _, id := range ids {
		f.finishExec(id, "", "", 0, nil)
	}
	awaitPoolIdle(t, r.pool, false)
	if len(r.pool.List()) != 1 || len(f.snapshot().RemoveCalls) != 0 {
		t.Fatal("completed requests must retain the persistent environment")
	}
}

func TestExecMissingReceiptQuarantinesWithoutKillingActiveRequest(t *testing.T) {
	for _, code := range []int{0, 125, 137} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			started := make(chan string, 1)
			f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
			p := NewContainerPool(f, PoolConfig{})
			defer p.Shutdown(context.Background())
			mc, release, err := p.acquire(context.Background(), "image", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			done := make(chan error, 1)
			go func() {
				_, _, _, err := p.Exec(context.Background(), mc.ID, []string{"true"})
				done <- err
			}()
			id := awaitDocker(t, started)
			f.mu.Lock()
			f.execs[id].Request.Token = "" // Simulate a killed/failed supervisor, not user exit.
			f.mu.Unlock()
			f.finishExec(id, "", "", code, nil)
			if err := awaitDocker(t, done); err == nil || !strings.Contains(err.Error(), "confirm request cleanup") {
				t.Fatalf("missing receipt accepted: %v", err)
			}
			p.cleanup()
			if p.List()[0].Status != "quarantined" || len(f.snapshot().RemoveCalls) != 0 {
				t.Fatal("unconfirmed cleanup must quarantine but preserve active references")
			}
			if _, err := p.GetOrCreate(context.Background(), "image", nil, nil); err == nil {
				t.Fatal("quarantined environment accepted a request")
			}
			release()
			p.cleanup()
			if len(p.List()) != 1 || p.List()[0].Status != "quarantined" || len(f.snapshot().RemoveCalls) != 0 {
				t.Fatal("quarantined environment must be retained after draining")
			}
		})
	}
}

// Wait on registry transitions, not elapsed sleeps, including explicit removal.
func awaitPoolIdle(t *testing.T, p *ContainerPool, removed bool) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		p.mu.RLock()
		active := p.creating + p.active
		ready := active == 0 && (!removed || len(p.containers) == 0)
		changed := p.changed
		p.mu.RUnlock()
		if ready {
			return
		}
		select {
		case <-changed:
		case <-timer.C:
			t.Fatal("background lifecycle did not release registry references")
		}
	}
}

func TestBackgroundHandoffRetainsEnvironmentUntilConfirmedCleanup(t *testing.T) {
	for _, code := range []bool{false, true} {
		t.Run(fmt.Sprintf("code=%v", code), func(t *testing.T) {
			started := make(chan string, 1)
			f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
			d := newTestDockerRunner(t, f)
			p := d.pool
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			done := make(chan executionResult, 1)
			go func() { done <- executeTestRequest(ctx, d, code) }()
			id := awaitDocker(t, started)
			record := f.snapshot().Execs[id]
			f.backgroundExec(id, "main stdout", "main stderr", 17)
			result := awaitDocker(t, done)
			if result.err != nil || result.exitCode != 17 || result.stdout != "main stdout" || result.stderr != "main stderr" {
				t.Fatalf("main did not return its snapshot/code before descendants: %+v", result)
			}
			if code {
				<-ctx.Done()
			} else {
				cancel()
			}
			p.mu.Lock()
			for _, mc := range p.containers {
				if mc.Active != 1 || mc.Status != "running" {
					active, status := mc.Active, mc.Status
					p.mu.Unlock()
					t.Fatalf("handoff lost active pin: active=%d status=%s", active, status)
				}
				mc.LastUsed = time.Now().Add(-2 * p.cfg.IdleTimeout)
			}
			p.mu.Unlock()
			p.cleanup()
			snapshot := f.snapshot()
			if !snapshot.Execs[id].Running || snapshot.Execs[id].CloseWriteCalls != 0 || len(snapshot.PauseCalls) != 0 || len(snapshot.RemoveCalls) != 0 || len(snapshot.StopCalls) != 0 {
				t.Fatalf("caller cancellation/deadline or idle reaper killed background: %+v", snapshot)
			}
			if pending, err := p.pendingRequests(record.ContainerID); !pending || err != nil {
				t.Fatalf("background lost journal: %v %v", pending, err)
			}
			infos, err := d.ListContainers(context.Background())
			if err != nil || len(infos) != 1 || infos[0].ID != record.ContainerID {
				t.Fatalf("background not visible: %+v %v", infos, err)
			}
			if !ownedContainer(f.createConfig.Labels, p.cfg.Owner) {
				t.Fatal("persistent owner labels changed")
			}

			inspecting, allowInspect := make(chan struct{}), make(chan struct{})
			f.mu.Lock()
			f.inspectHook = func(ctx context.Context, _ string) (client.ExecInspectResult, error) {
				close(inspecting)
				select {
				case <-allowInspect:
					return client.ExecInspectResult{ExitCode: 17}, nil
				case <-ctx.Done():
					return client.ExecInspectResult{}, ctx.Err()
				}
			}
			f.mu.Unlock()
			f.finishExec(id, strings.Repeat("late stdout", 10000), strings.Repeat("late stderr", 10000), 17, nil)
			awaitDocker(t, inspecting)
			p.cleanup()
			if pending, err := p.pendingRequests(record.ContainerID); !pending || err != nil || len(f.snapshot().RemoveCalls) != 0 {
				t.Fatal("released before Docker confirmed final receipt")
			}
			close(allowInspect)
			awaitPoolIdle(t, p, false)
			if pending, err := p.pendingRequests(record.ContainerID); pending || err != nil {
				t.Fatalf("final journal not completed: %v %v", pending, err)
			}
			if len(p.List()) != 1 || p.List()[0].Status != "running" || len(f.snapshot().RemoveCalls) != 0 {
				t.Fatal("legitimate background quarantined or environment removed")
			}
		})
	}
}

func TestDrainBackgroundExecsWaitsForNaturalShellCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan string, 1)
		f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
		d := newTestDockerRunner(t, f)
		done := make(chan executionResult, 1)
		go func() { done <- executeTestRequest(t.Context(), d, false) }()
		id := awaitDocker(t, started)
		f.backgroundExec(id, "main", "", 0)
		if r := awaitDocker(t, done); r.err != nil || r.stdout != "main" {
			t.Fatalf("shell did not hand off: %+v", r)
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := d.DrainBackgroundExecs(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("drain treated a live background shell as idle: %v", err)
		}
		snapshot := f.snapshot()
		record := snapshot.Execs[id]
		if !record.Running || record.CloseWriteCalls != 0 || len(snapshot.StopCalls)+len(snapshot.RemoveCalls) != 0 {
			t.Fatalf("timed-out drain interrupted the shell: %+v", snapshot)
		}

		inspecting, allowInspect := make(chan struct{}), make(chan struct{})
		f.mu.Lock()
		f.inspectHook = func(ctx context.Context, _ string) (client.ExecInspectResult, error) {
			close(inspecting)
			select {
			case <-allowInspect:
				return client.ExecInspectResult{}, nil
			case <-ctx.Done():
				return client.ExecInspectResult{}, ctx.Err()
			}
		}
		f.mu.Unlock()
		f.finishExec(id, "late output", "", 0, nil)
		awaitDocker(t, inspecting)
		drained := make(chan error, 1)
		go func() { drained <- d.DrainBackgroundExecs(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-drained:
			close(allowInspect)
			t.Fatalf("drain returned before final inspection: %v", err)
		default:
		}
		close(allowInspect)
		if err := awaitDocker(t, drained); err != nil {
			t.Fatal(err)
		}
		if pending, err := d.pool.pendingRequests(record.ContainerID); pending || err != nil || d.pool.List()[0].Active != 0 {
			t.Fatalf("drain returned before releasing the journal and pin: pending=%v err=%v", pending, err)
		}
		if err := d.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if s := f.snapshot(); s.Execs[id].CloseWriteCalls != 0 || len(s.StopCalls)+len(s.RemoveCalls) != 0 {
			t.Fatalf("drain followed by shutdown interrupted the shell: %+v", s)
		}
	})
}

func TestBackgroundShutdownCancelsAndDrains(t *testing.T) {
	started := make(chan string, 1)
	f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
	d := newTestDockerRunner(t, f)
	done := make(chan executionResult, 1)
	go func() { done <- executeTestRequest(context.Background(), d, true) }()
	id := awaitDocker(t, started)
	f.backgroundExec(id, "done", "", 0)
	if result := awaitDocker(t, done); result.err != nil {
		t.Fatal(result.err)
	}
	if err := d.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot := f.snapshot()
	exec := snapshot.Execs[id]
	if exec.Running || exec.CloseWriteCalls != 1 || exec.InspectCalls == 0 || len(snapshot.RemoveCalls) != 0 || len(d.pool.List()) != 1 || d.pool.List()[0].Active != 0 {
		t.Fatalf("shutdown failed to cancel and drain background: %+v", snapshot)
	}
	if pending, err := d.pool.pendingRequests(exec.ContainerID); pending || err != nil {
		t.Fatalf("shutdown journal leak: %v %v", pending, err)
	}
}

func TestBackgroundFailureQuarantinesWithoutKillingSibling(t *testing.T) {
	for _, failure := range []string{"receipt", "inspect", "transport"} {
		t.Run(failure, func(t *testing.T) {
			started := make(chan string, 2)
			f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
			d := newTestDockerRunner(t, f)
			p := d.pool
			background := make(chan executionResult, 1)
			go func() { background <- executeTestRequest(context.Background(), d, true) }()
			id := awaitDocker(t, started)
			f.backgroundExec(id, "main", "", 7)
			if result := awaitDocker(t, background); result.err != nil || result.exitCode != 7 {
				t.Fatalf("main: %+v", result)
			}
			peer := make(chan executionResult, 1)
			go func() { peer <- executeTestRequest(context.Background(), d, false) }()
			peerID := awaitDocker(t, started)
			f.mu.Lock()
			if failure == "inspect" {
				f.execInspectErr = errFake
			} else {
				f.execs[id].Request.Token = ""
			}
			f.mu.Unlock()
			var readErr error
			if failure == "transport" {
				readErr = errFake
			}
			f.finishExec(id, "late", "no cleanup", 7, readErr)
			// Wait until only the peer's preparation/execution pins remain.
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			for {
				p.mu.RLock()
				mc := p.containers[computerKey]
				ready := mc != nil && mc.Status == "quarantined" && mc.Active == 1
				changed := p.changed
				p.mu.RUnlock()
				if ready {
					break
				}
				select {
				case <-changed:
				case <-timer.C:
					t.Fatal("unconfirmed background not quarantined/released")
				}
			}
			p.cleanup()
			if pending, err := p.pendingRequests(f.snapshot().Execs[id].ContainerID); !pending || err != nil {
				t.Fatal("missing final receipt cleared journal")
			}
			snapshot := f.snapshot()
			if !snapshot.Execs[peerID].Running || snapshot.Execs[peerID].CloseWriteCalls != 0 || len(snapshot.RemoveCalls) != 0 {
				t.Fatal("background failure killed sibling")
			}
			if _, _, _, err := d.RunBashCommand(context.Background(), "img", "true", nil, nil, execopts.Options{}); err == nil {
				t.Fatal("quarantine accepted new work")
			}
			f.mu.Lock()
			f.execInspectErr = nil
			f.mu.Unlock()
			f.finishExec(peerID, "peer", "", 0, nil)
			if result := awaitDocker(t, peer); result.err != nil || result.stdout != "peer" {
				t.Fatalf("peer failed: %+v", result)
			}
			p.cleanup()
			if len(p.List()) != 1 || p.List()[0].Status != "quarantined" || len(f.snapshot().RemoveCalls) != 0 {
				t.Fatal("quarantine must be retained after peer drained")
			}
		})
	}
}

func TestBackgroundAndForegroundCancellationAreIsolated(t *testing.T) {
	started := make(chan string, 3)
	f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
	d := newTestDockerRunner(t, f)
	bg := make(chan executionResult, 1)
	go func() { bg <- executeTestRequest(context.Background(), d, true) }()
	bgID := awaitDocker(t, started)
	f.backgroundExec(bgID, "background", "", 3)
	if result := awaitDocker(t, bg); result.err != nil || result.exitCode != 3 {
		t.Fatalf("background: %+v", result)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	peer := make(chan executionResult, 1)
	go func() { peer <- executeTestRequest(ctx, d, false) }()
	peerID := awaitDocker(t, started)
	cancel()
	if result := awaitDocker(t, peer); !errors.Is(result.err, context.Canceled) {
		t.Fatalf("peer: %+v", result)
	}
	snapshot := f.snapshot()
	background, foreground := snapshot.Execs[bgID], snapshot.Execs[peerID]
	if !background.Running || background.CloseWriteCalls != 0 || foreground.CloseWriteCalls != 1 {
		t.Fatal("cancel crossed exec boundary")
	}
	if background.ContainerID != foreground.ContainerID {
		t.Fatal("persistent environment replaced")
	}
	f.finishExec(bgID, "late", "", 3, nil)
	awaitPoolIdle(t, d.pool, false)
	if len(f.snapshot().RemoveCalls)+len(f.snapshot().StopCalls) != 0 {
		t.Fatalf("incorrect lifecycle removals: %+v", f.snapshot())
	}
}

func TestForegroundStopRefusesWhileExecuting(t *testing.T) {
	for _, code := range []bool{false, true} {
		t.Run(fmt.Sprintf("code=%v", code), func(t *testing.T) {
			started := make(chan string, 1)
			f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
			d := newTestDockerRunner(t, f)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan executionResult, 1)
			go func() { done <- executeTestRequest(ctx, d, code) }()
			id := awaitDocker(t, started)
			containerID := f.snapshot().Execs[id].ContainerID
			journalDir := d.pool.journalDir(containerID)
			select {
			case result := <-done:
				t.Fatalf("foreground request did not block: %+v", result)
			default:
			}
			if err := d.StopContainer(context.Background(), containerID); !errors.Is(err, ErrContainerBusy) {
				t.Fatalf("Stop during foreground execution: %v", err)
			}
			infos, snapshot := d.pool.List(), f.snapshot()
			exec := snapshot.Execs[id]
			if len(infos) != 1 || infos[0].ID != containerID || infos[0].Status != "running" || infos[0].Active != 1 ||
				!exec.Running || exec.CloseWriteCalls != 0 || len(snapshot.StopCalls)+len(snapshot.RemoveCalls) != 0 ||
				snapshot.States[containerID] == nil || !snapshot.States[containerID].Running {
				t.Fatalf("busy Stop interrupted foreground execution: %+v; %+v", infos, snapshot)
			}
			if pending, err := d.pool.pendingRequests(containerID); !pending || err != nil {
				t.Fatalf("busy Stop deleted foreground journal: pending=%v err=%v", pending, err)
			}
			f.finishExec(id, "finished", "", 7, nil)
			if result := awaitDocker(t, done); result.err != nil || result.exitCode != 7 || result.stdout != "finished" || result.stderr != "" {
				t.Fatalf("foreground request failed after rejected Stop: %+v", result)
			}
			awaitPoolIdle(t, d.pool, false)
			if pending, err := d.pool.pendingRequests(containerID); pending || err != nil {
				t.Fatalf("completed foreground journal leaked: pending=%v err=%v", pending, err)
			}
			if err := d.StopContainer(context.Background(), containerID); err != nil {
				t.Fatalf("Stop after foreground completion: %v", err)
			}
			if snapshot := f.snapshot(); len(d.pool.List()) != 0 || len(snapshot.StopCalls) != 1 || len(snapshot.RemoveCalls) != 1 {
				t.Fatalf("drained Stop did not destroy exactly once: %+v", snapshot)
			}
			if _, err := os.Stat(journalDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Stop leaked foreground journal directory: %v", err)
			}
		})
	}
}

func TestBackgroundStopRefusesUntilDrained(t *testing.T) {
	started := make(chan string, 1)
	f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
	d := newTestDockerRunner(t, f)
	done := make(chan executionResult, 1)
	go func() { done <- executeTestRequest(context.Background(), d, true) }()
	id := awaitDocker(t, started)
	f.backgroundExec(id, "main", "", 0)
	if result := awaitDocker(t, done); result.err != nil || result.exitCode != 0 || result.stdout != "main" {
		t.Fatalf("background main request: %+v", result)
	}
	containerID := f.snapshot().Execs[id].ContainerID
	journalDir := d.pool.journalDir(containerID)
	if err := d.StopContainer(context.Background(), "foreign"); err == nil || errors.Is(err, ErrContainerBusy) {
		t.Fatalf("foreign container was not rejected as unowned: %v", err)
	}
	if err := d.StopContainer(context.Background(), containerID); !errors.Is(err, ErrContainerBusy) {
		t.Fatalf("Stop after background main request returned: %v", err)
	}
	infos, snapshot := d.pool.List(), f.snapshot()
	exec := snapshot.Execs[id]
	if len(infos) != 1 || infos[0].ID != containerID || infos[0].Status != "running" || infos[0].Active != 1 ||
		!exec.Running || exec.CloseWriteCalls != 0 || len(snapshot.StopCalls)+len(snapshot.RemoveCalls) != 0 ||
		snapshot.States[containerID] == nil || !snapshot.States[containerID].Running {
		t.Fatalf("busy Stop interrupted background execution: %+v; %+v", infos, snapshot)
	}
	if pending, err := d.pool.pendingRequests(containerID); !pending || err != nil {
		t.Fatalf("busy Stop deleted background journal: pending=%v err=%v", pending, err)
	}
	f.finishExec(id, "late output", "", 0, nil)
	awaitPoolIdle(t, d.pool, false)
	if pending, err := d.pool.pendingRequests(containerID); pending || err != nil {
		t.Fatalf("background completion leaked journal: pending=%v err=%v", pending, err)
	}
	if err := d.StopContainer(context.Background(), containerID); err != nil {
		t.Fatalf("Stop after background completion: %v", err)
	}
	awaitPoolIdle(t, d.pool, true)
	f.mu.Lock()
	conn := f.execs[id].conn
	f.mu.Unlock()
	conn.mu.Lock()
	closed := conn.closed
	conn.mu.Unlock()
	snapshot = f.snapshot()
	if !closed || snapshot.Execs[id].Running || snapshot.Execs[id].InspectCalls == 0 ||
		len(snapshot.StopCalls) != 1 || len(snapshot.RemoveCalls) != 1 {
		t.Fatalf("Stop leaked attachment or repeated destruction: %+v", snapshot)
	}
	if _, err := os.Stat(journalDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stop leaked background journal directory: %v", err)
	}
}

func TestBackgroundHandoffWinsCancellationDuringWrite(t *testing.T) {
	for range 20 {
		ctx, cancel := context.WithCancel(context.Background())
		f := &fakeDocker{attachBlocking: true}
		f.onRequest = func(id string, _ execsupervisor.Request) {
			f.backgroundExec(id, "main", "", 11)
			f.mu.Lock()
			conn := f.execs[id].conn
			f.mu.Unlock()
			<-conn.drained
			cancel()
		}
		d := newTestDockerRunner(t, f)
		done := make(chan executionResult, 1)
		go func() { done <- executeTestRequest(ctx, d, false) }()
		result := awaitDocker(t, done)
		cancel()
		if result.err != nil || result.exitCode != 11 || result.stdout != "main" {
			t.Fatalf("queued handoff lost to cancellation: %+v", result)
		}
		for id, record := range f.snapshot().Execs {
			if !record.Running || record.CloseWriteCalls != 0 {
				t.Fatalf("cancellation stopped handed-off background: %+v", record)
			}
			f.finishExec(id, "", "", 11, nil)
		}
		awaitPoolIdle(t, d.pool, false)
	}
}

func TestBackgroundHandoffCancellationRace(t *testing.T) {
	started := make(chan string, 1)
	f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
	d := newTestDockerRunner(t, f)
	for range 20 {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan executionResult, 1)
		go func() { done <- executeTestRequest(ctx, d, false) }()
		id := awaitDocker(t, started)
		emitted := make(chan struct{})
		go func() { f.backgroundExec(id, "main", "", 11); close(emitted) }()
		cancel()
		result := awaitDocker(t, done)
		awaitDocker(t, emitted)
		if result.err == nil {
			if result.exitCode != 11 {
				t.Fatalf("lost main exit: %+v", result)
			}
			f.finishExec(id, "late", "", 11, nil)
		} else if !errors.Is(result.err, context.Canceled) || result.exitCode != 137 {
			t.Fatalf("unexpected cancellation result: %+v", result)
		}
		awaitPoolIdle(t, d.pool, false)
		if pending, err := d.pool.pendingRequests(f.snapshot().Execs[id].ContainerID); pending || err != nil {
			t.Fatalf("handoff race leaked journal: %v %v", pending, err)
		}
	}
	if err := d.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, exec := range f.snapshot().Execs {
		if exec.Running || exec.InspectCalls == 0 {
			t.Fatalf("handoff race leaked exec: %+v", exec)
		}
	}
}

func TestForegroundCompletionWinsCancellationDuringInspect(t *testing.T) {
	for _, code := range []bool{false, true} {
		for _, status := range []int{0, 17, 124, 137} {
			t.Run(fmt.Sprintf("code=%v/status=%d", code, status), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				f := &fakeDocker{execInspectCode: status, attachStdout: "user stdout", attachStderr: "user stderr"}
				d := newTestDockerRunner(t, f)
				f.inspectHook = func(inspectCtx context.Context, id string) (client.ExecInspectResult, error) {
					record := f.snapshot().Execs[id]
					if record.Running || record.ExitCode != status || record.CloseWriteCalls != 0 {
						t.Fatalf("request did not finish naturally before inspect: %+v", record)
					}
					if pending, err := d.pool.pendingRequests(record.ContainerID); !pending || err != nil {
						t.Fatalf("journal cleared before inspect: pending=%v err=%v", pending, err)
					}
					cancel()
					if err := inspectCtx.Err(); err != nil {
						t.Fatalf("caller cancellation interrupted independent inspect: %v", err)
					}
					return client.ExecInspectResult{ExitCode: record.ExitCode}, nil
				}
				result := executeTestRequest(ctx, d, code)
				if ctx.Err() != context.Canceled || result.err != nil || result.exitCode != status ||
					result.stdout != f.attachStdout || result.stderr != f.attachStderr {
					t.Fatalf("late cancellation overwrote user result: %+v; context=%v", result, ctx.Err())
				}
				awaitPoolIdle(t, d.pool, false)
				for _, record := range f.snapshot().Execs {
					if record.Running || record.CloseWriteCalls != 0 || record.InspectCalls != 1 {
						t.Fatalf("late cancellation triggered control cleanup: %+v", record)
					}
					if pending, err := d.pool.pendingRequests(record.ContainerID); pending || err != nil {
						t.Fatalf("confirmed completion retained journal: pending=%v err=%v", pending, err)
					}
				}
				if infos := d.pool.List(); len(infos) != 1 || infos[0].Status != "running" || infos[0].Active != 0 {
					t.Fatalf("late cancellation quarantined or retained pin: %+v", infos)
				}
			})
		}
	}
}

func TestExecPreservesReservedUserExitCodes(t *testing.T) {
	for _, code := range []int{125, 137} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			f := &fakeDocker{execInspectCode: code, attachStderr: "agentcomputer-exec: user text"}
			p := NewContainerPool(f, PoolConfig{})
			defer p.Shutdown(context.Background())
			mc, err := p.GetOrCreate(context.Background(), "image", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, stderr, actual, err := p.Exec(context.Background(), mc.ID, []string{"command"})
			if err != nil || actual != code || stderr != f.attachStderr || p.List()[0].Status != "running" {
				t.Fatalf("user exit confused with supervisor failure: %d %q %v", actual, stderr, err)
			}
		})
	}
}
