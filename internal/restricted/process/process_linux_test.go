//go:build linux

package process

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentcomputer/internal/docker/execsupervisor"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == execsupervisor.Argument {
		if os.Getenv("AGENT_COMPUTER_TEST_NO_RECEIPT") == "1" {
			os.Exit(0)
		}
		os.Exit(execsupervisor.Main())
	}
	os.Exit(m.Run())
}

func TestParseProcStatIgnoresZombies(t *testing.T) {
	for _, state := range []string{"R", "S", "T", "Z", "X", "x"} {
		fields := []string{state, "1", "123"}
		for len(fields) < 19 {
			fields = append(fields, "0")
		}
		fields = append(fields, "987")
		p, ok := parseProcStat(123, "123 (a name with ) parentheses) "+strings.Join(fields, " "))
		wantLive := state == "R" || state == "S" || state == "T"
		if !ok || p.pid != 123 || p.parent != 1 || p.group != 123 || p.start != 987 || p.live != wantLive {
			t.Fatalf("state=%s info=%+v valid=%t", state, p, ok)
		}
	}
	if _, ok := parseProcStat(123, "123 (truncated) S 1 2"); ok {
		t.Fatal("malformed stat accepted")
	}
}

func TestCancellationReachesSeparateSession(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for real setsid child")
	}
	ready := filepath.Join(t.TempDir(), "ready")
	sentinel := filepath.Join(t.TempDir(), "sentinel")
	script := `import subprocess,sys,time,pathlib
subprocess.Popen([sys.executable,"-c","import time,pathlib; time.sleep(0.8); pathlib.Path("+repr(sys.argv[2])+").write_text('escaped')"], start_new_session=True)
pathlib.Path(sys.argv[1]).write_text('ready')
time.sleep(30)
`
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-c", script, ready, sentinel)
	done := make(chan error, 1)
	go func() { done <- Run(cmd) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not ready")
		}
		<-time.After(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel blocked")
	}
	<-time.After(time.Second)
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatal("new-session child escaped")
	}
	// Supervisor itself is synchronously reaped.
	if _, err := os.Stat("/proc/" + strconv.Itoa(cmd.Process.Pid)); !os.IsNotExist(err) {
		t.Fatal("supervisor not reaped")
	}
}

func TestLocalSupervisorForegroundResult(t *testing.T) {
	for _, code := range []int{0, 29, 125} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "printf exact; printf diagnostic >&2; exit "+strconv.Itoa(code))
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		calls := 0
		err := RunWithCleanup(cmd, func() { calls++ })
		cancel()
		if code == 0 && err != nil {
			t.Fatal(err)
		}
		if code != 0 {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != code {
				t.Fatalf("foreground should retain exec.ExitError: %v", err)
			}
		}
		if calls != 1 || out.String() != "exact" || stderr.String() != "diagnostic" || cmd.ProcessState == nil {
			t.Fatalf("cleanup=%d stdout=%q stderr=%q state=%v", calls, out.String(), stderr.String(), cmd.ProcessState)
		}
	}
}

func TestLocalSupervisorPreservesEnvironmentAndDirectory(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `printf '%s|%s|%s' "$PWD" "$ONLY_FOR_REQUEST" "${HOME-unset}"`)
	cmd.Dir = dir
	cmd.Env = []string{"ONLY_FOR_REQUEST=exact"}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := Run(cmd); err != nil {
		t.Fatal(err)
	}
	if want := dir + "|exact|unset"; out.String() != want {
		t.Fatalf("environment/directory changed: %q, want %q", out.String(), want)
	}
}

func TestLocalSupervisorHelperStartFailureCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "exit 0")
	cmd.Dir = filepath.Join(t.TempDir(), "missing")
	calls := 0
	err := RunWithCleanup(cmd, func() { calls++ })
	var exit interface{ ExitCode() int }
	if err == nil || errors.As(err, &exit) || calls != 1 || cmd.Process != nil {
		t.Fatalf("helper Start failure: err=%v cleanup=%d process=%v", err, calls, cmd.Process)
	}
}

func TestLocalSupervisorMissingReceiptFailsClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sentinel := filepath.Join(t.TempDir(), "must-not-run")
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `touch "$1"`, "test", sentinel)
	// The helper sees only this process's environment, so the fault switch is
	// set here rather than on cmd.Env (which now reaches only the target).
	t.Setenv("AGENT_COMPUTER_TEST_NO_RECEIPT", "1")
	calls := 0
	err := RunWithCleanup(cmd, func() { calls++ })
	if err == nil || !strings.Contains(err.Error(), "did not confirm cleanup") || exists(sentinel) || calls != 0 {
		t.Fatalf("missing dispatch must not fall back or claim cleanup: err=%v cleanup=%d", err, calls)
	}
}

// Request variables reach the target only: a variable that would change the
// helper's behaviour must not, and an empty Env must stay empty.
func TestLocalSupervisorSeparatesHelperAndTargetEnvironment(t *testing.T) {
	for _, env := range [][]string{{}, {"AGENT_COMPUTER_TEST_NO_RECEIPT=1"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `printf '%s|%s' "${HOME-unset}" "${AGENT_COMPUTER_TEST_NO_RECEIPT-unset}"`)
		cmd.Env = env
		var out bytes.Buffer
		cmd.Stdout = &out
		err := Run(cmd)
		cancel()
		if err != nil {
			t.Fatalf("env=%q: %v", env, err)
		}
		want := "unset|unset"
		if len(env) != 0 {
			want = "unset|1"
		}
		if out.String() != want {
			t.Fatalf("env=%q: target saw %q, want %q", env, out.String(), want)
		}
	}
}

func TestLocalSupervisorResolvesRelativeDirOnce(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "child")
	// A second resolution inside child would land in child/child.
	if err := os.MkdirAll(filepath.Join(child, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(parent)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/pwd", "-P")
	cmd.Dir = "child"
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := Run(cmd); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(child)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != resolved {
		t.Fatalf("pwd = %q, want %q", got, resolved)
	}
}

func TestLocalSupervisorLargeForegroundBeforeBackground(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required")
	}
	for iteration := 0; iteration < 4; iteration++ {
		dir := t.TempDir()
		release := filepath.Join(dir, "release")
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		cmd := exec.CommandContext(ctx, python, "-c", `import os,sys,time
os.write(1,b'a'*63001)
os.write(2,b'b'*63001)
if os.fork():
    os._exit(17)
end=time.monotonic()+2
while not os.path.exists(sys.argv[1]) and time.monotonic()<end:
    time.sleep(0.01)
os.write(1,b'late stdout')
os.write(2,b'late stderr')
`, release)
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		cleaned := make(chan struct{})
		err := RunWithCleanup(cmd, func() { close(cleaned) })
		cancel()
		var exit interface{ ExitCode() int }
		if !errors.As(err, &exit) || exit.ExitCode() != 17 {
			t.Fatalf("main exit lost: %v", err)
		}
		if out.String() != strings.Repeat("a", 63001) || stderr.String() != strings.Repeat("b", 63001) {
			t.Fatalf("foreground truncated/reordered: stdout=%d stderr=%d", out.Len(), stderr.Len())
		}
		if err := os.WriteFile(release, nil, 0600); err != nil {
			t.Fatal(err)
		}
		select {
		case <-cleaned:
		case <-time.After(3 * time.Second):
			t.Fatal("background not cleaned")
		}
		if out.String() != strings.Repeat("a", 63001) || stderr.String() != strings.Repeat("b", 63001) {
			t.Fatal("background mutated returned output")
		}
	}
}

func TestRunDirectKeepsTransportStreamsRaw(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	file, err := os.CreateTemp(t.TempDir(), "stream")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	cmd := exec.CommandContext(ctx, "/bin/sh")
	cmd.Stdin = strings.NewReader("printf raw\n")
	cmd.Stdout = file
	if err := RunDirect(cmd); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file.Name())
	if err != nil || string(data) != "raw" || cmd.Args[0] != "/bin/sh" {
		t.Fatalf("transport changed: %q %v args=%v", data, err, cmd.Args)
	}
}

func TestLocalSupervisorClearsWaitDelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	dir := t.TempDir()
	release, completed := filepath.Join(dir, "release"), filepath.Join(dir, "completed")
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `(i=0; while [ ! -f "$1" ] && [ "$i" -lt 300 ]; do i=$((i+1)); sleep 0.01; done; printf done > "$2") & exit 21`, "test", release, completed)
	cmd.WaitDelay = 20 * time.Millisecond
	cleaned := make(chan struct{})
	err := RunWithCleanup(cmd, func() { close(cleaned) })
	var exit interface{ ExitCode() int }
	if !errors.As(err, &exit) || exit.ExitCode() != 21 || cmd.WaitDelay != 0 {
		t.Fatalf("handoff=%v WaitDelay=%v", err, cmd.WaitDelay)
	}
	cancel()
	select {
	case <-cleaned:
		t.Fatal("deferred cancel killed the background lifetime")
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cleaned:
	case <-time.After(3 * time.Second):
		t.Fatal("helper did not finish")
	}
	if !exists(completed) {
		t.Fatal("WaitDelay killed background work")
	}
}

func TestLocalSupervisorCancellationFallback(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required")
	}
	dir := t.TempDir()
	ready, sentinel := filepath.Join(dir, "ready"), filepath.Join(dir, "sentinel")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-c", `import os,pathlib,signal,sys,time
if os.fork()==0:
    os.setsid()
    time.sleep(3)
    pathlib.Path(sys.argv[2]).write_text('escaped')
    os._exit(0)
os.kill(os.getppid(),signal.SIGSTOP)
pathlib.Path(sys.argv[1]).touch()
time.sleep(10)
`, ready, sentinel)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	done := make(chan error, 1)
	go func() { done <- Run(cmd) }()
	await(t, func() bool { return exists(ready) })
	// Only this request's stopped helper and its descendants are signaled.
	t.Cleanup(func() {
		if cmd.Process.Signal(syscall.Signal(0)) == nil {
			killDescendants(cmd.Process.Pid)
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "did not confirm cleanup") {
			t.Fatalf("forced helper exit must preserve cancellation without claiming cleanup: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("stopped helper defeated cancellation fallback")
	}
	<-time.After(1100 * time.Millisecond)
	if exists(sentinel) {
		t.Fatal("separate-session descendant survived fallback")
	}
}
