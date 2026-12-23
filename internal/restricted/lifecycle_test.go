package restricted

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/config"
)

func TestSupervisorGetsTimeToCleanUpAfterTimeout(t *testing.T) {
	root := t.TempDir()
	marker, ready := filepath.Join(root, "reaped"), filepath.Join(root, "ready")
	stub := writeStub(t, `while [ $# -gt 0 ]; do
 case "$1" in --workdir) dir="$2"; shift 2;; --timeout) exit 99;; *) shift;; esac
done
cat >/dev/null
printf ready > '`+ready+`'
sleep 1
printf reaped > '`+marker+`'
printf 'confine: IsolationTimeout\n' >&2
exit 124
`)
	r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: stub})
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(context.Background(), Request{Script: "sleep 99", Timeout: time.Second})
		done <- err
	}()
	startup := time.NewTimer(5 * time.Second)
	defer startup.Stop()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("execution ended before ready: %v", err)
		case <-startup.C:
			t.Fatal("stub not ready")
		case <-time.After(10 * time.Millisecond):
		}
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup exceeded its grace period")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("confine killed before cleanup: %v", err)
	}
}

func TestRestrictedTimeoutOriginSurvivesCleanup(t *testing.T) {
	for _, executionTimeout := range []bool{false, true} {
		t.Run(fmt.Sprint(executionTimeout), func(t *testing.T) {
			stub := writeStub(t, "cat >/dev/null\nexec sleep 30\n")
			r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: stub})
			timeout, callerBudget := time.Minute, 100*time.Millisecond
			if executionTimeout {
				timeout, callerBudget = 100*time.Millisecond, 500*time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), callerBudget)
			defer cancel()
			_, err := r.Run(ctx, Request{Script: "ignored", Timeout: timeout})
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrExecutionTimeout) != executionTimeout || !strings.Contains(err.Error(), "did not confirm request cleanup") {
				t.Fatalf("timeout origin or cleanup diagnostic lost: %v", err)
			}
		})
	}
}

func TestCancelledRestrictedRunCleansStagedSource(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	ready := filepath.Join(t.TempDir(), "ready")
	stub := writeStub(t, `cat >/dev/null
printf 'started\n'
printf 'before cancellation\n' >&2
printf ready > '`+ready+`'
exec sleep 30
`)
	r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: stub})
	cause := errors.New("caller stopped request")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	type outcome struct {
		result *Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := r.Run(ctx, Request{Script: "ignored", Files: map[string]string{"code.py": strings.Repeat("# source\n", 20000)}})
		done <- outcome{res, err}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stub not ready")
		}
		<-time.After(10 * time.Millisecond)
	}
	cancel(cause)
	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) || !errors.Is(got.err, cause) {
			t.Fatal(got.err)
		}
		if got.result == nil || got.result.Stdout != "started\n" || got.result.Stderr != "before cancellation\n" || got.result.ExitCode != -1 {
			t.Fatalf("cancelled run lost captured output or exit status: %+v", got.result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel blocked")
	}
	dirs, _ := filepath.Glob(filepath.Join(temp, "agentcomputer-run-*"))
	if len(dirs) != 0 {
		t.Fatalf("workdir leaked: %v", dirs)
	}
}

func TestTimeoutRoundsUp(t *testing.T) {
	if timeoutSeconds(1500*time.Millisecond) != 2 {
		t.Fatal("timeout must not expire early")
	}
	if OuterTimeout(time.Second) <= time.Second {
		t.Fatal("outer timeout races confine")
	}
}
