//go:build linux || darwin

package executor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func ownNativeChildren(t *testing.T, pidFile string) {
	t.Helper()
	t.Cleanup(func() {
		data, _ := os.ReadFile(pidFile)
		for _, field := range strings.Fields(string(data)) {
			pid, err := strconv.Atoi(field)
			if err == nil && pid > 1 {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
}

func waitForRemoval(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("temporary source not cleaned: %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNativeShellBackgroundMainExit(t *testing.T) {
	for _, redirected := range []bool{false, true} {
		t.Run(fmt.Sprint(redirected), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			pidFile, release, completed := filepath.Join(dir, "pids"), filepath.Join(dir, "release"), filepath.Join(dir, "completed")
			ownNativeChildren(t, pidFile)
			script := fmt.Sprintf(`printf '%%s\n' "$$" > %s
(for ((i=0;i<300;i++)); do [ -f %s ] && break; sleep 0.01; done
printf '%%01048576d' 0
printf '%%01048576d' 0 >&2
printf completed > %s)`, shellQuote(pidFile), shellQuote(release), shellQuote(completed))
			if redirected {
				script += " > " + shellQuote(filepath.Join(dir, "stdout")) + " 2> " + shellQuote(filepath.Join(dir, "stderr"))
			}
			script += " & printf foreground; printf diagnostic >&2; exit 31"
			start := time.Now()
			res, err := (&ShellExecutor{}).Run(context.Background(), script, 4*time.Second)
			if err != nil || res.ExitCode != 31 || res.Stdout != "foreground" || res.Stderr != "diagnostic" {
				t.Fatalf("result=%+v err=%v", res, err)
			}
			if time.Since(start) > time.Second {
				t.Fatal("main exit waited for descendant")
			}
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			waitForFile(t, completed)
		})
	}
}

func TestNativeCodeForkSourceLifetime(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required")
	}
	for _, project := range []bool{false, true} {
		for _, redirected := range []bool{false, true} {
			for _, detached := range []bool{false, true} {
				t.Run(fmt.Sprintf("project=%t/redirected=%t/setsid=%t", project, redirected, detached), func(t *testing.T) {
					t.Parallel()
					dir := t.TempDir()
					pidFile, release, completed := filepath.Join(dir, "pids"), filepath.Join(dir, "release"), filepath.Join(dir, "completed")
					ownNativeChildren(t, pidFile)
					spec := LocalLanguageSpec{Command: python, FileExt: ".py"}
					if project {
						spec.PrepareCommand = func(code string) ([]string, []string, func(), error) {
							projectDir, err := os.MkdirTemp(dir, "project-")
							if err != nil {
								return nil, nil, nil, err
							}
							cleanup := func() { os.RemoveAll(projectDir) }
							source := filepath.Join(projectDir, "main.py")
							if err := os.WriteFile(source, []byte(code), 0600); err != nil {
								return nil, nil, cleanup, err
							}
							if err := os.WriteFile(filepath.Join(projectDir, "asset"), []byte("project alive"), 0600); err != nil {
								return nil, nil, cleanup, err
							}
							return []string{source}, nil, cleanup, nil
						}
					}
					script := fmt.Sprintf(`import os,time,pathlib
source=pathlib.Path(__file__)
print(str(source),flush=True)
pid=os.fork()
if pid:
    pathlib.Path(%q).write_text(str(os.getpid())+' '+str(pid))
    # Give the lifetime monitor a chance to observe a setsid child while its
    # original parent is alive; unobserved double forks are not containable.
    time.sleep(0.15)
    os._exit(23)
`, pidFile)
					if detached {
						script += "os.setsid()\n"
					}
					if redirected {
						script += fmt.Sprintf("fd=os.open(%q,os.O_WRONLY|os.O_CREAT,0o600)\nos.dup2(fd,1)\nos.dup2(fd,2)\nos.close(fd)\n", filepath.Join(dir, "redirected"))
					}
					script += fmt.Sprintf(`end=time.monotonic()+3
while not os.path.exists(%q) and time.monotonic()<end:
    time.sleep(0.01)
text=source.read_text()
`, release)
					if project {
						script += "assert (source.parent/'asset').read_text()=='project alive'\n"
					}
					script += fmt.Sprintf("os.write(1,b'x'*262144)\nos.write(2,b'y'*262144)\ntarget=pathlib.Path(%q)\ntarget.with_suffix('.tmp').write_text(text)\ntarget.with_suffix('.tmp').replace(target)\n", completed)
					e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"test": spec}}
					start := time.Now()
					res, err := e.Run(context.Background(), "test", script, 4*time.Second)
					if err != nil || res.ExitCode != 23 || res.Stderr != "" {
						t.Fatalf("result=%+v err=%v", res, err)
					}
					if time.Since(start) > time.Second {
						t.Fatal("main exit waited for fork")
					}
					source := strings.TrimSpace(res.Stdout)
					if _, err := os.Stat(source); err != nil {
						t.Fatalf("source removed before child read: %v", err)
					}
					if err := os.WriteFile(release, nil, 0600); err != nil {
						t.Fatal(err)
					}
					waitForFile(t, completed)
					data, err := os.ReadFile(completed)
					if err != nil || string(data) != script {
						t.Fatalf("delayed source read failed: %v", err)
					}
					if project {
						waitForRemoval(t, filepath.Dir(source))
					} else {
						waitForRemoval(t, source)
					}
				})
			}
		}
	}
}

func TestNativeCodeForkCancellationIsolated(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required")
	}
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprint("timeout=", timeout), func(t *testing.T) {
			dir := t.TempDir()
			pidFile, ready, sentinel := filepath.Join(dir, "pids"), filepath.Join(dir, "ready"), filepath.Join(dir, "sentinel")
			otherPids, otherReady := filepath.Join(dir, "other-pids"), filepath.Join(dir, "other-ready")
			ownNativeChildren(t, pidFile)
			ownNativeChildren(t, otherPids)
			e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"test": {Command: python, FileExt: ".py"}}}
			script := fmt.Sprintf(`import os,time,pathlib
pid=os.fork()
if pid:
    pathlib.Path(%q).write_text(str(os.getpid())+' '+str(pid))
    pathlib.Path(%q).touch()
    time.sleep(3)
else:
    os.setsid()
    time.sleep(1)
    pathlib.Path(%q).write_text('escaped')
`, pidFile, ready, sentinel)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			budget := 4 * time.Second
			if timeout {
				budget = 500 * time.Millisecond
			}
			done := make(chan *ExecResult, 1)
			go func() {
				res, _ := e.Run(ctx, "test", script, budget)
				done <- res
			}()
			waitForFile(t, ready)
			other := make(chan *ExecResult, 1)
			go func() {
				res, _ := e.Run(context.Background(), "test", fmt.Sprintf("import os,time,pathlib\npathlib.Path(%q).write_text(str(os.getpid()))\npathlib.Path(%q).touch()\ntime.sleep(0.7)\nprint('isolated')\n", otherPids, otherReady), 4*time.Second)
				other <- res
			}()
			waitForFile(t, otherReady)
			wantExit := 124
			if !timeout {
				cancel()
				wantExit = -1
			}
			select {
			case res := <-done:
				if res.ExitCode != wantExit {
					t.Fatalf("cancellation result=%+v", res)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cancellation waited on fork output")
			}
			select {
			case res := <-other:
				if res.ExitCode != 0 || res.Stdout != "isolated\n" {
					t.Fatalf("other execution was disturbed: %+v", res)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("other execution blocked")
			}
			time.Sleep(500 * time.Millisecond) // Cross the cancelled child's write deadline.
			if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
				t.Fatalf("cancelled fork wrote a delayed file: %v", err)
			}
		})
	}
}

func TestNativeCodeSetupFailureCleanup(t *testing.T) {
	for _, setupFailure := range []bool{false, true} {
		t.Run(fmt.Sprint(setupFailure), func(t *testing.T) {
			calls := 0
			spec := LocalLanguageSpec{Command: "/nonexistent/agentcomputer-runtime"}
			spec.PrepareCommand = func(string) ([]string, []string, func(), error) {
				var err error
				if setupFailure {
					err = fmt.Errorf("setup failed")
				}
				return nil, nil, func() { calls++ }, err
			}
			e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"test": spec}}
			res, err := e.Run(context.Background(), "test", "ignored", time.Second)
			if err != nil || res.ExitCode != 1 || calls != 1 {
				t.Fatalf("result=%+v err=%v cleanup=%d", res, err, calls)
			}
		})
	}
}
