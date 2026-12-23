//go:build linux

package executor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/docker/execsupervisor"
)

// Production dispatch lives in cmd/server. Test executables need their own entry
// point; importing process must never install a production init/argv bypass.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == execsupervisor.Argument {
		os.Exit(execsupervisor.Main())
	}
	// Self-executed supervisors inherit this at startup. Keep race detection
	// and existing options, but do not charge its default exit sleep to commands.
	if err := os.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestLinuxLocalDoubleForkSourceSurvivesDeferredCancel(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required")
	}
	for _, project := range []bool{false, true} {
		t.Run(fmt.Sprint("project=", project), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			pids, ready, release, completed := filepath.Join(dir, "pids"), filepath.Join(dir, "ready"), filepath.Join(dir, "release"), filepath.Join(dir, "completed")
			ownNativeChildren(t, pids)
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
					return []string{source}, nil, cleanup, nil
				}
			}
			code := fmt.Sprintf(`import os,pathlib,time
source=pathlib.Path(__file__)
print(str(source),flush=True)
if os.fork():
    os._exit(43)
os.setsid()
if os.fork():
    os._exit(0)
fd=os.open('/dev/null',os.O_RDWR)
for target in (0,1,2):
    os.dup2(fd,target)
os.close(fd)
pathlib.Path(%q).write_text(str(os.getpid()))
pathlib.Path(%q).touch()
end=time.monotonic()+7
while not os.path.exists(%q) and time.monotonic()<end:
    time.sleep(0.01)
text=source.read_text()
target=pathlib.Path(%q)
target.with_suffix('.tmp').write_text(text)
target.with_suffix('.tmp').replace(target)
`, pids, ready, release, completed)
			e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"test": spec}}
			start := time.Now()
			res, err := e.Run(context.Background(), "test", code, 5*time.Second)
			if err != nil || res.ExitCode != 43 || res.Stderr != "" || time.Since(start) > time.Second {
				t.Fatalf("main result delayed/lost: result=%+v err=%v", res, err)
			}
			source := strings.TrimSpace(res.Stdout)
			waitForFile(t, ready)
			// Run has already deferred cancel. Cross the old two-second WaitDelay
			// kill boundary while the fully detached child still needs __file__.
			<-time.After(2200 * time.Millisecond)
			if _, err := os.Stat(source); err != nil {
				t.Fatalf("source removed while detached descendant lives: %v", err)
			}
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			waitForFile(t, completed)
			data, err := os.ReadFile(completed)
			if err != nil || string(data) != code {
				t.Fatalf("delayed __file__ read failed: %v", err)
			}
			if project {
				waitForRemoval(t, filepath.Dir(source))
			} else {
				waitForRemoval(t, source)
			}
		})
	}
}

func TestLinuxLocalCancelAdoptedDoubleFork(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required")
	}
	dir := t.TempDir()
	pids, ready, sentinel := filepath.Join(dir, "pids"), filepath.Join(dir, "ready"), filepath.Join(dir, "sentinel")
	ownNativeChildren(t, pids)
	code := fmt.Sprintf(`import os,pathlib,time
print(__file__,flush=True)
r,w=os.pipe()
pid=os.fork()
if pid:
    os.close(w)
    os.read(r,1)
    os.waitpid(pid,0)
    pathlib.Path(%q).touch()
    time.sleep(10)
    os._exit(0)
os.close(r)
os.setsid()
if os.fork():
    os._exit(0)
fd=os.open('/dev/null',os.O_RDWR)
for target in (0,1,2):
    os.dup2(fd,target)
os.close(fd)
pathlib.Path(%q).write_text(str(os.getpid()))
os.write(w,b'1')
os.close(w)
time.sleep(0.8)
pathlib.Path(%q).write_text('escaped')
`, ready, pids, sentinel)
	e := &CodeExecutor{localLangMap: map[string]LocalLanguageSpec{"test": {Command: python, FileExt: ".py"}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan *ExecResult, 1)
	go func() {
		res, _ := e.Run(ctx, "test", code, 4*time.Second)
		done <- res
	}()
	waitForFile(t, ready)
	cancel()
	select {
	case res := <-done:
		if res == nil || res.ExitCode != -1 {
			t.Fatalf("cancellation result=%+v", res)
		}
		waitForRemoval(t, strings.TrimSpace(res.Stdout))
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not reap supervisor")
	}
	<-time.After(time.Second) // Cross the escaped descendant's attempted write.
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("adopted descendant survived cancellation: %v", err)
	}
}
