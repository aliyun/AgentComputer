//go:build linux || darwin

package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func await(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition did not become true")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func ownCommand(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			await(t, func() bool {
				ps, err := processTable()
				if err != nil {
					return false
				}
				for _, p := range ps {
					if p.group == cmd.Process.Pid && p.live {
						return false
					}
				}
				return true
			})
		}
	})
}

func TestRunBackgroundExitAndDrain(t *testing.T) {
	for _, redirected := range []bool{false, true} {
		for _, exit := range []int{0, 37} {
			t.Run(fmt.Sprintf("redirected=%t/exit=%d", redirected, exit), func(t *testing.T) {
				temp := t.TempDir()
				release, completed := filepath.Join(temp, "release"), filepath.Join(temp, "completed")
				script := `(
for ((i=0;i<300;i++)); do [ -f "$1" ] && break; sleep 0.01; done
printf '%01048576d' 0
printf '%01048576d' 0 >&2
printf completed > "$2"
)`
				if redirected {
					script += ` > "$2.out" 2> "$2.err"`
				}
				script += fmt.Sprintf(` & printf foreground; printf diagnostic >&2; exit %d`, exit)
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, "bash", "-c", script, "test", release, completed)
				var out, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &stderr
				ownCommand(t, cmd)
				start := time.Now()
				err := Run(cmd)
				if time.Since(start) > time.Second {
					t.Fatal("Run waited for background pipe EOF")
				}
				if exit == 0 && err != nil {
					t.Fatal(err)
				}
				if exit != 0 {
					var ee interface{ ExitCode() int }
					if !errors.As(err, &ee) || ee.ExitCode() != exit {
						t.Fatalf("main exit lost: %v", err)
					}
				}
				cancel() // Executor-style defer must not cancel the surviving child.
				if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
					t.Fatalf("cancel lifetime was not closed: %v", err)
				}
				if out.String() != "foreground" || stderr.String() != "diagnostic" {
					t.Fatalf("foreground output lost: %q / %q", out.String(), stderr.String())
				}
				if err := os.WriteFile(release, nil, 0600); err != nil {
					t.Fatal(err)
				}
				await(t, func() bool {
					// Intentionally read the caller buffers while the child emits;
					// race tests enforce that no drainer writes after Run returns.
					if out.String() != "foreground" || stderr.String() != "diagnostic" {
						t.Fatal("background output mutated a returned buffer")
					}
					return exists(completed)
				})
			})
		}
	}
}

func TestSnapshotCollectsPendingForegroundPrefix(t *testing.T) {
	// No drainer has been scheduled: snapshot must collect already-written
	// foreground data even though the write end remains open.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	s := &capture{reader: r}
	want := strings.Repeat("x", 1024)
	if _, err := io.WriteString(w, want); err != nil {
		t.Fatal(err)
	}
	if got := string(s.snapshot()); got != want {
		t.Fatalf("pending output missing: got %d bytes", len(got))
	}
}

func TestRunContinuousBackgroundBounded(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required")
	}
	dir := t.TempDir()
	release, completed := filepath.Join(dir, "release"), filepath.Join(dir, "completed")
	ready := filepath.Join(dir, "ready")
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-c", `import os,sys,time,pathlib
if os.fork():
    end=time.monotonic()+2
    while not os.path.exists(sys.argv[3]):
        if time.monotonic()>=end:
            os._exit(20)
        time.sleep(0.005)
    os._exit(19)
for _ in range(64):
    os.write(1,b'x'*16384)
    os.write(2,b'y'*16384)
pathlib.Path(sys.argv[3]).write_text('ready')
end=time.monotonic()+3
while time.monotonic()<end and not os.path.exists(sys.argv[1]):
    os.write(1,b'x'*16384)
    os.write(2,b'y'*16384)
pathlib.Path(sys.argv[2]).write_text('drained')
`, release, completed, ready)
	ownCommand(t, cmd)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	start := time.Now()
	err = Run(cmd)
	var ee interface{ ExitCode() int }
	if !errors.As(err, &ee) || ee.ExitCode() != 19 || time.Since(start) > time.Second {
		t.Fatalf("main result delayed or lost: %v", err)
	}
	if out.Len() != captureLimit || stderr.Len() != captureLimit {
		t.Fatalf("capture not bounded: %d / %d", out.Len(), stderr.Len())
	}
	cancel()
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	await(t, func() bool { return exists(completed) })
	if out.Len() != captureLimit || stderr.Len() != captureLimit {
		t.Fatal("capture changed after return")
	}
}

type cancelOnOutput struct {
	output bytes.Buffer
	cancel func()
}

func (w *cancelOnOutput) Write(data []byte) (int, error) {
	w.cancel()
	return w.output.Write(data)
}

func TestRunLateCancellationPreservesMainResult(t *testing.T) {
	for name, run := range map[string]func(*exec.Cmd, func()) error{
		"local": RunWithCleanup, "direct": runDirectWithCleanup,
	} {
		for _, background := range []bool{false, true} {
			for _, exit := range []int{0, 17} {
				t.Run(fmt.Sprintf("%s/background=%t/exit=%d", name, background, exit), func(t *testing.T) {
					dir := t.TempDir()
					release, completed := filepath.Join(dir, "release"), filepath.Join(dir, "completed")
					script := ""
					if background {
						script = `(for ((i=0;i<500;i++)); do [ -f "$1" ] && break; sleep 0.01; done; printf completed > "$2") & `
					}
					script += fmt.Sprintf("printf foreground; exit %d", exit)
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, "bash", "-c", script, "test", release, completed)
					ownCommand(t, cmd)
					var cancelErr error
					output := &cancelOnOutput{cancel: func() {
						// Output reaches the caller only after the main outcome is known,
						// but before Run returns. A surviving helper must reject Cancel.
						cancel()
						cancelErr = cmd.Cancel()
					}}
					cmd.Stdout = output
					cleaned := make(chan struct{})
					err := run(cmd, func() { close(cleaned) })
					if ctx.Err() != context.Canceled || !errors.Is(cancelErr, os.ErrProcessDone) {
						t.Fatalf("late cancellation not rejected: context=%v cancel=%v", ctx.Err(), cancelErr)
					}
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("late cancellation marked the main outcome: %v", err)
					}
					if exit == 0 && err != nil {
						t.Fatal(err)
					}
					if exit != 0 {
						var exitErr interface{ ExitCode() int }
						if !errors.As(err, &exitErr) || exitErr.ExitCode() != exit {
							t.Fatalf("main exit lost: %v", err)
						}
					}
					if output.output.String() != "foreground" {
						t.Fatalf("foreground output lost: %q", output.output.String())
					}
					if background {
						select {
						case <-cleaned:
							t.Fatal("background cleaned before release")
						default:
						}
						if err := os.WriteFile(release, nil, 0600); err != nil {
							t.Fatal(err)
						}
						await(t, func() bool { return exists(completed) })
					}
					select {
					case <-cleaned:
					case <-time.After(4 * time.Second):
						t.Fatal("lifetime cleanup did not finish")
					}
				})
			}
		}
	}
}

func TestRunCancellationMarker(t *testing.T) {
	for name, run := range map[string]func(*exec.Cmd, func()) error{
		"local": RunWithCleanup, "direct": runDirectWithCleanup,
	} {
		for _, preStart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pre-start=%t", name, preStart), func(t *testing.T) {
				ready := filepath.Join(t.TempDir(), "ready")
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cmd := exec.CommandContext(ctx, "bash", "-c", `printf ready > "$1"; exec sleep 30`, "test", ready)
				ownCommand(t, cmd)
				if preStart {
					cancel()
				}
				cleaned := make(chan struct{})
				done := make(chan error, 1)
				go func() { done <- run(cmd, func() { close(cleaned) }) }()
				if !preStart {
					await(t, func() bool { return exists(ready) })
					cancel()
				}
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("accepted cancellation has no marker: %v", err)
					}
					if !preStart {
						var exitErr *exec.ExitError
						if !errors.As(err, &exitErr) {
							t.Fatalf("cancellation lost process exit error: %v", err)
						}
					} else if cmd.Process != nil || exists(ready) {
						t.Fatal("pre-canceled command started")
					}
				case <-time.After(4 * time.Second):
					t.Fatal("cancellation did not finish")
				}
				select {
				case <-cleaned:
				case <-time.After(4 * time.Second):
					t.Fatal("canceled lifetime did not clean up")
				}
			})
		}
	}
}

func TestRunStartFailureCleanup(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		cmd := exec.CommandContext(ctx, "/nonexistent/agentcomputer-command")
		if cancelled {
			cancel()
			cmd = exec.CommandContext(ctx, "bash", "-c", "exit 0")
		}
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		calls := 0
		if err := RunWithCleanup(cmd, func() { calls++ }); err == nil || calls != 1 {
			t.Fatalf("cleanup calls=%d err=%v", calls, err)
		}
		cancel()
	}
}
