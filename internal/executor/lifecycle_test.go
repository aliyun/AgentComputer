package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/restricted"
)

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("child did not become ready")
		case <-tick.C:
		}
	}
}

func TestLocalCancellationKillsBackgroundChildren(t *testing.T) {
	for _, code := range []bool{false, true} {
		t.Run(fmt.Sprint("code=", code), func(t *testing.T) {
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			ready, sentinel := filepath.Join(temp, "ready"), filepath.Join(temp, "sentinel")
			script := fmt.Sprintf("(sleep 0.7; printf escaped > %s) & printf started; printf diagnostic >&2; printf ready > %s; wait", shellQuote(sentinel), shellQuote(ready))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan *ExecResult, 1)
			go func() {
				var res *ExecResult
				if code {
					e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"test": {Command: "bash", FileExt: ".sh"}}}
					res, _ = e.Run(ctx, "test", script, time.Minute)
				} else {
					res, _ = (&ShellExecutor{}).Run(ctx, script, time.Minute)
				}
				done <- res
			}()
			waitForFile(t, ready)
			start := time.Now()
			cancel()
			select {
			case res := <-done:
				if res.ExitCode != -1 || res.Stdout != "started" || !strings.HasSuffix(res.Stderr, "\ndiagnostic") || !strings.Contains(res.Stderr, context.Canceled.Error()) {
					t.Fatalf("cancelled execution lost confirmed output: %+v", res)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("cancellation blocked on inherited output pipes")
			}
			if time.Since(start) > 2*time.Second {
				t.Fatal("slow cancellation")
			}
			// The delayed write must remain absent after the child's original deadline.
			<-time.After(900 * time.Millisecond)
			if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
				t.Fatalf("background write survived cancellation: %v", err)
			}
			paths, _ := filepath.Glob(filepath.Join(temp, "code-*"))
			if len(paths) != 0 {
				t.Fatalf("source leaked: %v", paths)
			}
		})
	}
}

type completedCancellingRunner struct {
	mockRunner
	cancel context.CancelFunc
}

func (m *completedCancellingRunner) RunBashCommand(ctx context.Context, image, command string, volumes []docker.VolumeMount, opts *docker.RunOptions, execution execopts.Options) (string, string, int, error) {
	stdout, stderr, code, err := m.mockRunner.RunBashCommand(ctx, image, command, volumes, opts, execution)
	m.cancel()
	return stdout, stderr, code, err
}

func (m *completedCancellingRunner) RunCode(ctx context.Context, image, code, command, ext string, args []string, volumes []docker.VolumeMount, opts *docker.RunOptions, execution execopts.Options) (string, string, int, error) {
	stdout, stderr, exit, err := m.mockRunner.RunCode(ctx, image, code, command, ext, args, volumes, opts, execution)
	m.cancel()
	return stdout, stderr, exit, err
}

func TestConfirmedMainResultSurvivesLateCancellation(t *testing.T) {
	for _, code := range []bool{false, true} {
		for _, exit := range []int{0, 17} {
			t.Run(fmt.Sprintf("code=%t/exit=%d", code, exit), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				runner := &completedCancellingRunner{
					mockRunner: mockRunner{
						bashStdout: "foreground", bashStderr: "diagnostic", bashExit: exit,
						codeStdout: "foreground", codeStderr: "diagnostic", codeExit: exit,
					},
					cancel: cancel,
				}
				var res *ExecResult
				var err error
				if code {
					e := &CodeExecutor{usesDocker: true, runner: runner}
					res, err = e.Run(ctx, "python", "ignored", time.Minute)
				} else {
					res, err = (&ShellExecutor{runner: runner}).Run(ctx, "ignored", time.Minute)
				}
				if ctx.Err() != context.Canceled {
					t.Fatal("runner did not cancel the context before returning")
				}
				if err != nil || res == nil || res.ExitCode != exit || res.Stdout != "foreground" || res.Stderr != "diagnostic" {
					t.Fatalf("confirmed main result rewritten: result=%+v err=%v", res, err)
				}
			})
		}
	}
}

func TestLocalCodeResultSurvivesCleanupCancellation(t *testing.T) {
	for _, exit := range []int{0, 17} {
		t.Run(fmt.Sprint(exit), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			spec := LocalLanguageSpec{Command: "bash"}
			spec.PrepareCommand = func(code string) ([]string, []string, func(), error) {
				return []string{"-c", code}, nil, cancel, nil
			}
			e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"test": spec}}
			res, err := e.Run(ctx, "test", fmt.Sprintf("printf foreground; printf diagnostic >&2; exit %d", exit), time.Minute)
			if ctx.Err() != context.Canceled {
				t.Fatal("cleanup did not cancel the context")
			}
			if err != nil || res == nil || res.ExitCode != exit || res.Stdout != "foreground" || res.Stderr != "diagnostic" {
				t.Fatalf("confirmed local result rewritten: result=%+v err=%v", res, err)
			}
		})
	}
}

type cancellingRunner struct {
	mockRunner
	started chan struct{}
}

func (m *cancellingRunner) RunBashCommand(ctx context.Context, image, command string, volumes []docker.VolumeMount, opts *docker.RunOptions, execution execopts.Options) (string, string, int, error) {
	close(m.started)
	<-ctx.Done()
	return "", "", 137, errors.Join(ctx.Err(), context.Cause(ctx))
}
func (m *cancellingRunner) RunCode(ctx context.Context, image, code, command, ext string, args []string, volumes []docker.VolumeMount, opts *docker.RunOptions, execution execopts.Options) (string, string, int, error) {
	close(m.started)
	<-ctx.Done()
	return "", "", 137, errors.Join(ctx.Err(), context.Cause(ctx))
}

func TestRunningFakeRunnerCancellation(t *testing.T) {
	for _, code := range []bool{false, true} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			m := &cancellingRunner{started: make(chan struct{})}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan *ExecResult, 1)
			go func() {
				var res *ExecResult
				if code {
					e := &CodeExecutor{usesDocker: true, runner: m}
					res, _ = e.Run(ctx, "python", "pass", time.Minute)
				} else {
					res, _ = (&ShellExecutor{runner: m}).Run(ctx, "sleep", time.Minute)
				}
				done <- res
			}()
			<-m.started
			cancel()
			select {
			case res := <-done:
				if res.ExitCode != -1 {
					t.Fatalf("%+v", res)
				}
			case <-time.After(time.Second):
				t.Fatal("runner ignored cancellation")
			}
		})
	}
}

func TestExecutionTimeoutVersusCallerDeadline(t *testing.T) {
	for _, usesDocker := range []bool{false, true} {
		for _, code := range []bool{false, true} {
			for _, callerDeadline := range []bool{false, true} {
				t.Run(fmt.Sprintf("docker=%t/code=%t/caller=%t", usesDocker, code, callerDeadline), func(t *testing.T) {
					ctx := context.Background()
					timeout, wantExit := 100*time.Millisecond, 124
					if callerDeadline {
						var cancel context.CancelFunc
						ctx, cancel = context.WithTimeout(ctx, timeout)
						defer cancel()
						timeout, wantExit = time.Minute, -1
					}
					var res *ExecResult
					var err error
					if code {
						e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"test": {Command: "bash", FileExt: ".sh"}}}
						language := "test"
						if usesDocker {
							e.usesDocker, e.runner = true, &cancellingRunner{started: make(chan struct{})}
							language = "python"
						}
						res, err = e.Run(ctx, language, "sleep 5", timeout)
					} else {
						e := &ShellExecutor{}
						if usesDocker {
							e.runner = &cancellingRunner{started: make(chan struct{})}
						}
						res, err = e.Run(ctx, "sleep 5", timeout)
					}
					if err != nil || res.ExitCode != wantExit || strings.Contains(res.Stderr, "Execution timed out") == callerDeadline {
						t.Fatalf("result=%+v err=%v", res, err)
					}
					if res.Stdout != "" {
						t.Fatalf("unexpected output from a silent command: %q", res.Stdout)
					}
				})
			}
		}
	}
}

func TestProcessExit124IsNotExecutionTimeout(t *testing.T) {
	for _, code := range []bool{false, true} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var res *ExecResult
			var err error
			if code {
				e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"test": {Command: "bash", FileExt: ".sh"}}}
				res, err = e.Run(context.Background(), "test", "exit 124", time.Second)
			} else {
				res, err = (&ShellExecutor{}).Run(context.Background(), "exit 124", time.Second)
			}
			if err != nil || res.ExitCode != 124 || res.Stderr != "" {
				t.Fatalf("result=%+v err=%v", res, err)
			}
		})
	}
}

func TestOutputByteBoundaries(t *testing.T) {
	for _, limit := range []int{MaxShellOutputLength, MaxCodeOutputLength} {
		for _, delta := range []int{-1, 0, 1} {
			s := strings.Repeat("x", limit+delta)
			want := s
			if delta > 0 {
				want = s[:limit] + "\n... (output truncated)"
			}
			if got := truncateOutput(s, limit); got != want {
				t.Fatalf("limit=%d delta=%d", limit, delta)
			}
		}
		s := strings.Repeat("x", limit-1) + "中end"
		want := strings.Repeat("x", limit-1) + "\n... (output truncated)"
		if got := truncateOutput(s, limit); got != want || !utf8.ValidString(got) {
			t.Fatal("split UTF-8 rune")
		}
	}
}

func TestBothStreamsTruncatedAcrossModes(t *testing.T) {
	for _, mode := range []string{"local", "docker", "local-restricted"} {
		t.Run(mode, func(t *testing.T) {
			script := "printf '%030001d' 0; printf '%030001d' 0 >&2"
			e := &ShellExecutor{}
			if mode == "docker" {
				e.runner = &mockRunner{bashStdout: strings.Repeat("0", 30001), bashStderr: strings.Repeat("0", 30001)}
			}
			if mode == "local-restricted" {
				// The harness runs the staged original source in confine's workdir,
				// not the fixed supervisor wrapper delivered on confine's stdin.
				stub := stubConfine(t, "exec bash\n")
				r, err := restricted.NewRunner(config.RestrictedExecConfig{BinaryPath: stub})
				if err != nil {
					t.Fatal(err)
				}
				e.restricted = r
			}
			res, err := e.Run(context.Background(), script, time.Second)
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("%+v %v", res, err)
			}
			want := strings.Repeat("0", 30000) + "\n... (output truncated)"
			if res.Stdout != want || res.Stderr != want {
				t.Fatal("per-stream threshold mismatch")
			}
		})
	}
}

func TestIsolationErrorDiagnosticsRemainWithinOutputLimit(t *testing.T) {
	m := &mockRunner{bashStderr: strings.Repeat("x", MaxShellOutputLength), bashErr: context.DeadlineExceeded}
	res, err := (&ShellExecutor{runner: m}).Run(context.Background(), "ignored", time.Second)
	if err != nil || res.ExitCode != -1 {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	want := truncateOutput(fmt.Sprintf("Failed to execute command in container: %v\n%s", m.bashErr, m.bashStderr), MaxShellOutputLength)
	if res.Stderr != want {
		t.Fatal("docker diagnostic bypassed the stderr limit")
	}
}

func TestLocalSourceCleanupAndLongSource(t *testing.T) {
	for _, script := range []string{"exit 0", "exit 42", "this is invalid syntax (", strings.Repeat("# comment\n", 20000) + "printf long_ok"} {
		temp := t.TempDir()
		t.Setenv("TMPDIR", temp)
		e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"test": {Command: "bash", FileExt: ".sh"}}}
		res, err := e.Run(context.Background(), "test", script, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(script, "exit 42") && res.ExitCode != 42 {
			t.Fatalf("%+v", res)
		}
		if len(script) > 100000 && res.Stdout != "long_ok" {
			t.Fatalf("%+v", res)
		}
		entries, _ := os.ReadDir(temp)
		if len(entries) != 0 {
			t.Fatalf("source leaked: %v", entries)
		}
	}
}

func TestGoColdCacheAndArtifactsCleanup(t *testing.T) {
	spec := languageSpecs[2]
	if _, ok := CheckLanguageInstalled(spec); !ok {
		t.Skip("Go toolchain not installed")
	}
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"golang": spec}}
	res, err := e.Run(context.Background(), "golang", `package main; import "fmt"; func main(){fmt.Print("cold_ok")}`, 2*time.Minute)
	if err != nil || res.ExitCode != 0 || res.Stdout != "cold_ok" {
		t.Fatalf("%+v %v", res, err)
	}
	entries, _ := os.ReadDir(temp)
	if len(entries) != 0 {
		t.Fatalf("compiler products leaked: %v", entries)
	}
	res, err = e.Run(context.Background(), "golang", `package main; func main(){}`, 10*time.Millisecond)
	if err != nil || res.ExitCode != 124 {
		t.Fatalf("%+v %v", res, err)
	}
	entries, _ = os.ReadDir(temp)
	if len(entries) != 0 {
		t.Fatalf("cancelled compiler leaked: %v", entries)
	}
}
