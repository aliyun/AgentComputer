//go:build linux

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
	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/execopts"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == execsupervisor.Argument {
		os.Exit(execsupervisor.Main())
	}
	os.Exit(m.Run())
}

func supervisedRunner(t *testing.T) *Runner {
	t.Helper()
	binary := os.Getenv("AGENT_COMPUTER_TEST_CONFINE")
	if binary == "" {
		t.Log("transport-only test; set AGENT_COMPUTER_TEST_CONFINE and AGENT_COMPUTER_TEST_BWRAP for real isolation")
		binary = filepath.Join(t.TempDir(), "confine")
		stub := `#!/bin/sh
while [ $# -gt 0 ]; do
  case "$1" in --workdir) dir="$2"; shift 2;; *) shift;; esac
done
cd "$dir" || exit 125
script=$(cat)
exec /bin/sh -c "$script"
`
		if err := os.WriteFile(binary, []byte(stub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var ro []string
	for _, path := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc/alternatives"} {
		if _, err := os.Stat(path); err == nil {
			ro = append(ro, path)
		}
	}
	return newTestRunner(t, config.RestrictedExecConfig{
		BinaryPath: binary, BwrapPath: os.Getenv("AGENT_COMPUTER_TEST_BWRAP"), ReadonlyPaths: ro,
	})
}

// Advertise the already-expired wire deadline while the caller remains live
// until the transport reaches its barrier. This avoids a startup timing race.
type expiredSupervisorDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c expiredSupervisorDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }

func TestRestrictedExpiredDeadlineWithLateReader(t *testing.T) {
	for _, size := range []int{16, 2 * 1024 * 1024} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			r := supervisedRunner(t)
			root := t.TempDir()
			r.rwPaths = append(r.rwPaths, root)
			ready, release := supervisorBarrier(t), supervisorBarrier(t)
			binary := filepath.Join(t.TempDir(), "delayed-confine")
			// The real staged supervisor cannot open the request FIFO until released.
			script := fmt.Sprintf("#!/bin/sh\nprintf r > '%s'\nIFS= read -r release < '%s'\nexec '%s' \"$@\"\n", ready.Name(), release.Name(), r.binary)
			if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			r.binary = binary
			dir := filepath.Join(root, "run")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(root, "user-body-started")
			req := Request{
				Script: fmt.Sprintf("printf started > '%s'", marker),
				Files:  map[string]string{"code.py": "test-only staged source"},
				Options: execopts.Options{Env: map[string]string{
					"TEST_ONLY_LARGE": strings.Repeat("x", size),
				}},
			}
			if err := stageFiles(dir, req.Files); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadDir("/proc/self/fd")
			if err != nil {
				t.Fatal(err)
			}
			caller, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			ctx := expiredSupervisorDeadlineContext{Context: caller, deadline: time.Now().Add(-time.Second)}
			guard, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			type outcome struct {
				result *Result
				err    error
				clean  error
			}
			done := make(chan outcome, 1)
			go func() {
				var cleanErr error
				result, err := r.runSupervised(ctx, req, dir, func() { cleanErr = os.RemoveAll(dir) })
				done <- outcome{result, err, cleanErr}
			}()
			awaitSupervisorBarrier(t, guard, ready)
			cause := errors.New("test caller stopped before reader rendezvous")
			cancel(cause)
			grace := time.NewTimer(2 * time.Second)
			defer grace.Stop()
			if _, err := release.Write([]byte("go\n")); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-done:
				// A missing/mismatched Completion would add the cleanup diagnostic.
				// The real supervisor must decode the entire frame and return 124,
				// not run the body or require the fallback to kill an orphaned reader.
				if got.result == nil || got.result.ExitCode != -1 || got.result.Stdout != "" || got.result.Stderr != "" || !errors.Is(got.err, context.Canceled) || !errors.Is(got.err, cause) || strings.Contains(got.err.Error(), "did not confirm") || strings.Contains(got.err.Error(), "write supervisor") || got.clean != nil {
					t.Fatalf("expired request/receipt cleanup: result=%+v error=%v cleanup=%v", got.result, got.err, got.clean)
				}
			case <-grace.C:
				t.Fatal("late supervisor did not confirm cleanup in the original grace")
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expired deadline started the user body: %v", err)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("request source survived cleanup: %v", err)
			}
			after, err := os.ReadDir("/proc/self/fd")
			if err != nil || len(after) != len(before) {
				t.Fatalf("supervisor descriptors leaked: before=%d after=%d error=%v", len(before), len(after), err)
			}
		})
	}
}

func TestRestrictedBackgroundSurvivesAndKeepsFiles(t *testing.T) {
	r := supervisedRunner(t)
	root := t.TempDir()
	r.rwPaths = append(r.rwPaths, root)
	for _, redirect := range []string{"", ">/dev/null 2>&1"} {
		t.Run(fmt.Sprintf("redirect=%q", redirect), func(t *testing.T) {
			marker := filepath.Join(root, "done")
			os.Remove(marker)
			script := fmt.Sprintf("(sleep 0.5; cat data.txt > '%s'; sleep 0.2) %s & printf '%%s' \"$PWD\"; exit 17", marker, redirect)
			ctx, cancel := context.WithCancel(context.Background())
			start := time.Now()
			result, err := r.Run(ctx, Request{Script: script, Files: map[string]string{"data.txt": "retained"}, Timeout: 300 * time.Millisecond})
			cancel()
			if err != nil || result.ExitCode != 17 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if time.Since(start) > 450*time.Millisecond {
				t.Fatal("response waited for background process")
			}
			dir := result.Stdout
			if _, err := os.Stat(filepath.Join(dir, "data.txt")); err != nil {
				t.Fatalf("source removed while background is running: %v", err)
			}
			until := time.Now().Add(4 * time.Second)
			for {
				if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
					break
				}
				if time.Now().After(until) {
					t.Fatal("background environment was not cleaned")
				}
				<-time.After(10 * time.Millisecond)
			}
			data, err := os.ReadFile(marker)
			if err != nil || string(data) != "retained" {
				t.Fatalf("background did not outlive response/deadline: %q %v", data, err)
			}
		})
	}
}

func TestRestrictedCancellationStillStopsDescendants(t *testing.T) {
	r := supervisedRunner(t)
	root := t.TempDir()
	r.rwPaths = append(r.rwPaths, root)
	marker, ready := filepath.Join(root, "escaped"), filepath.Join(root, "ready")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(ctx, Request{Script: fmt.Sprintf("(sleep 0.7; printf escaped > '%s') & printf ready > '%s'; wait", marker, ready), Timeout: 10 * time.Second})
		done <- err
	}()
	until := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("execution ended before ready: %v", err)
		default:
		}
		if time.Now().After(until) {
			t.Fatal("execution was not ready")
		}
		<-time.After(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	<-time.After(800 * time.Millisecond)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled descendant wrote marker: %v", err)
	}
}

func TestRestrictedIsolationStillAppliesToBackground(t *testing.T) {
	if os.Getenv("AGENT_COMPUTER_TEST_CONFINE") == "" {
		t.Skip("real confine and bubblewrap are required to verify isolation")
	}
	r := supervisedRunner(t)
	root := t.TempDir()
	r.rwPaths = append(r.rwPaths, root)
	marker := filepath.Join(root, "namespace")
	hostNamespace, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`(sleep 0.5
 test ! -e /etc/shadow || exit 1
 mode=
 while read -r key value rest; do
   if [ "$key" = 'Seccomp:' ]; then mode=$value; fi
 done < /proc/self/status
 test "$mode" = 2 || exit 1
 readlink /proc/self/ns/pid > '%s') & printf main`, marker)
	result, err := r.Run(context.Background(), Request{Script: script, Timeout: 300 * time.Millisecond})
	if err != nil || result.ExitCode != 0 || result.Stdout != "main" {
		t.Fatalf("result=%+v error=%v", result, err)
	}
	until := time.Now().Add(4 * time.Second)
	for {
		data, err := os.ReadFile(marker)
		if err == nil && len(data) != 0 {
			if strings.TrimSpace(string(data)) == hostNamespace {
				t.Fatal("background process escaped its PID namespace")
			}
			break
		}
		if time.Now().After(until) {
			t.Fatal("background isolation checks did not complete")
		}
		<-time.After(10 * time.Millisecond)
	}
}
