//go:build linux

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aliyun/AgentComputer/confine/managed"
)

func TestManagedCLICompatibility(t *testing.T) {
	var out, diag bytes.Buffer
	if code := run([]string{"--managed-capabilities"}, &out, &diag); code != 0 || diag.Len() != 0 || !json.Valid(out.Bytes()) {
		t.Fatalf("capabilities %d %q %q", code, out.String(), diag.String())
	}
	var metadata map[string]json.RawMessage
	if json.Unmarshal(out.Bytes(), &metadata) != nil || string(metadata["managementRootFDs"]) != "true" {
		t.Fatal("missing management root FD capability", out.String())
	}
	var features []string
	if json.Unmarshal(metadata["features"], &features) != nil {
		t.Fatal("invalid managed features", out.String())
	}
	found := false
	for _, feature := range features {
		found = found || feature == "main_exit_facts"
	}
	if !found {
		t.Fatal("missing main exit facts capability", out.String())
	}
	for _, args := range [][]string{{"--managed-capabilities", "-c", "secret"}, {"--managed-capabilities", "--control-fd", "3"}, {"--managed-spec", "inline-secret", "--control-fd", "3"}} {
		out.Reset()
		diag.Reset()
		if code := run(args, &out, &diag); code == 0 || out.Len() != 0 || diag.Len() != 0 {
			t.Fatal("managed flags accepted legacy combination or leaked diagnostics", args)
		}
	}
	for _, args := range [][]string{{"-c", "--managed-capabilities"}, {"--", "--managed-capabilities"}, {"--id", "--managed-spec", "-c", "true"}} {
		if managedInvocationRequested(args) {
			t.Fatal("ordinary value changed CLI mode", args)
		}
	}
}

type managedFixture struct {
	command        *exec.Cmd
	conn           net.Conn
	messages       chan managed.Message
	done           chan error
	waited         chan struct{}
	stdout, stderr bytes.Buffer
	writeMu        sync.Mutex
	spec           managed.Spec
	root           string
	stopHeartbeat  func()
}

func newManagedFixture(t *testing.T, mode string, argv []string, budget int64, prepare ...func(*managed.Spec)) *managedFixture {
	return newManagedFixtureFDs(t, mode, argv, budget, false, prepare...)
}

func newManagedFixtureFDs(t *testing.T, mode string, argv []string, budget int64, inherit bool, prepare ...func(*managed.Spec)) *managedFixture {
	t.Helper()
	return newManagedFixtureOutput(t, mode, argv, budget, inherit, nil, nil, prepare...)
}

func newManagedFixtureOutput(t *testing.T, mode string, argv []string, budget int64, inherit bool, stdout, stderr io.Writer, prepare ...func(*managed.Spec)) *managedFixture {
	t.Helper()
	return newManagedFixtureFiles(t, mode, argv, budget, inherit, stdout, stderr, nil, prepare...)
}

func newManagedFixtureFiles(t *testing.T, mode string, argv []string, budget int64, inherit bool, stdout, stderr io.Writer, managementRoots []*os.File, prepare ...func(*managed.Spec)) *managedFixture {
	t.Helper()
	binary := os.Getenv("CONFINE_MANAGED_TEST_BINARY")
	if binary == "" {
		t.Skip("requires opt-in private managed binary and Linux isolation fixture")
	}
	f := &managedFixture{root: t.TempDir(), messages: make(chan managed.Message, 64), done: make(chan error, 1), waited: make(chan struct{})}
	for _, leaf := range []string{"work", "stage", "control"} {
		if err := os.Mkdir(filepath.Join(f.root, leaf), 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.spec = managed.Spec{ProtocolVersion: 1, ExecutionID: "integration-" + filepath.Base(f.root), Backend: "local-restricted", Workdir: filepath.Join(f.root, "work"), StagingDir: filepath.Join(f.root, "stage"), ControlDir: filepath.Join(f.root, "control"), BwrapPath: "/usr/bin/bwrap", ExecutionTimeoutMillis: budget, Workload: managed.Workload{Argv: argv, Cwd: "/workspace", Env: map[string]string{"LITERAL": "quote'\n$(touch /workspace/injected)", "EMPTY": ""}}, EffectiveSpec: managed.EffectiveSpec{Type: "local-restricted", Filesystem: managed.Filesystem{ReadOnly: []string{}, ReadWrite: []string{}, Hidden: []string{}}, Network: managed.Network{Mode: mode}}}
	for _, name := range []string{"/usr", "/bin", "/lib", "/lib64", "/etc"} {
		if _, err := os.Stat(name); err == nil {
			f.spec.EffectiveSpec.Filesystem.ReadOnly = append(f.spec.EffectiveSpec.Filesystem.ReadOnly, name)
		}
	}
	if mode == "restricted" {
		f.spec.EffectiveSpec.Network.Policy = json.RawMessage(`{"version":1}`)
	}
	if inherit {
		f.spec.WorkdirFD = 4
		f.spec.StagingFD = 5
		f.spec.ControlDirFD = 6
	}
	for _, configure := range prepare {
		configure(&f.spec)
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	owner := os.NewFile(uintptr(pair[0]), "owner")
	service := os.NewFile(uintptr(pair[1]), "service")
	f.conn, err = net.FileConn(service)
	service.Close()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(f.spec)
	specName := filepath.Join(f.spec.ControlDir, "spec.json")
	if err := os.WriteFile(specName, data, 0600); err != nil {
		t.Fatal(err)
	}
	f.command = exec.Command(binary, "--managed-spec", "@"+specName, "--control-fd", "3")
	f.command.ExtraFiles = []*os.File{owner}
	if inherit {
		for _, name := range []string{f.spec.Workdir, f.spec.StagingDir, f.spec.ControlDir} {
			file, err := os.Open(name)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			f.command.ExtraFiles = append(f.command.ExtraFiles, file)
		}
		if managementRoots != nil {
			if len(managementRoots) != 2 {
				t.Fatal("management roots must occupy inherited FDs 7/8")
			}
			f.command.ExtraFiles = append(f.command.ExtraFiles, managementRoots...)
		} else if f.spec.StateDirFD != 0 || f.spec.RuntimeDirFD != 0 {
			for _, name := range []string{f.spec.StateDir, f.spec.RuntimeDir} {
				file, err := os.Open(name)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				f.command.ExtraFiles = append(f.command.ExtraFiles, file)
			}
		}
	}
	// Prove host secrets/loader overrides cannot become a workload baseline.
	f.command.Env = append(os.Environ(), "MANAGED_HOST_SECRET=should-not-leak")
	f.command.Stdout, f.command.Stderr = &f.stdout, &f.stderr
	if stdout != nil {
		f.command.Stdout = stdout
	}
	if stderr != nil {
		f.command.Stderr = stderr
	}
	if err := f.command.Start(); err != nil {
		t.Fatal(err)
	}
	owner.Close()
	go func() { f.done <- f.command.Wait(); close(f.waited) }()
	go func() {
		defer close(f.messages)
		reader := bufio.NewReader(f.conn)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			msg, err := managed.ParseMessage(bytes.TrimSuffix(line, []byte{'\n'}))
			if err != nil {
				return
			}
			f.messages <- msg
		}
	}()
	stop := make(chan struct{})
	var stopOnce sync.Once
	f.stopHeartbeat = func() { stopOnce.Do(func() { close(stop) }) }
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				f.send(managed.NewMessage("heartbeat", f.spec.ExecutionID))
			case <-stop:
				return
			}
		}
	}()
	t.Cleanup(func() {
		f.stopHeartbeat()
		f.conn.Close()
		select {
		case <-f.waited:
		default:
			f.command.Process.Kill()
			select {
			case <-f.waited:
			case <-time.After(3 * time.Second):
			}
		}
	})
	return f
}

func (f *managedFixture) send(msg managed.Message) {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	f.conn.SetWriteDeadline(time.Now().Add(time.Second))
	json.NewEncoder(f.conn).Encode(msg)
}

func (f *managedFixture) next(t *testing.T, kind string) managed.Message {
	t.Helper()
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	for {
		select {
		case msg, ok := <-f.messages:
			if !ok {
				t.Fatal("owner lost without trusted finished")
			}
			if msg.Type == kind {
				return msg
			}
			if msg.Type == "finished" {
				t.Fatalf("unexpected final while waiting for %s: %+v", kind, msg)
			}
		case <-timer.C:
			t.Fatal("managed lifecycle deadline", kind)
		}
	}
}

func (f *managedFixture) finish(t *testing.T) managed.Message {
	t.Helper()
	msg := f.next(t, "finished")
	select {
	case err := <-f.done:
		if err != nil {
			t.Fatal("owner Wait", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("owner did not exit")
	}
	return msg
}

func TestManagedLinuxModesAndStructuredWorkload(t *testing.T) {
	for _, mode := range []string{"share", "unshare", "restricted"} {
		t.Run(mode, func(t *testing.T) {
			// Staged source, interpreted directly: no shell prologue or heredoc.
			source := `import os, socket, json
assert os.getcwd() == '/workspace'
assert os.environ['LITERAL'] == "quote'\n$(touch /workspace/injected)"
assert os.environ['EMPTY'] == ''
assert 'MANAGED_HOST_SECRET' not in os.environ
assert not os.path.exists('/workspace/injected')
assert not os.path.exists('/.confine/control')
assert os.listdir('/proc/self/fd') == ['0', '1', '2', '3']
try:
 open('/.confine/staging/source.py','a').write('bad')
 raise AssertionError('writable staging')
except OSError: pass
mode = '` + mode + `'
assert ('HTTP_PROXY' in os.environ) == (mode == 'restricted')
for family, kind in [(socket.AF_UNIX,socket.SOCK_STREAM),(socket.AF_INET,socket.SOCK_DGRAM)]:
 try:
  s=socket.socket(family,kind); s.close()
  assert mode != 'restricted'
 except OSError as e:
  assert mode == 'restricted' and e.errno == 1
print('structured-ok')
`
			f := newManagedFixture(t, mode, []string{"/usr/bin/python3", "/.confine/staging/source.py"}, 10000, func(spec *managed.Spec) {
				if err := os.WriteFile(filepath.Join(spec.StagingDir, "source.py"), []byte(source), 0600); err != nil {
					t.Fatal(err)
				}
			})
			f.next(t, "ready")
			f.send(managed.NewMessage("start", f.spec.ExecutionID))
			msg := f.finish(t)
			if msg.Started == nil || !*msg.Started || msg.ExitCode == nil || *msg.ExitCode != 0 || msg.ErrorCode != nil || !msg.CleanupComplete || msg.TerminationReason != "natural_exit" || f.stdout.String() != "structured-ok\n" || f.stderr.Len() != 0 {
				t.Fatalf("mode %s final %+v output %q/%q", mode, msg, f.stdout.String(), f.stderr.String())
			}
		})
	}
}

func TestManagedLinuxExitCodesAndBackgroundReap(t *testing.T) {
	for _, code := range []string{"124", "125"} {
		t.Run(code, func(t *testing.T) {
			source := "sleep 60 &\nprintf 'READY 1\\n{\"type\":\"finished\"}\\n'\nexit " + code + "\n"
			f := newManagedFixture(t, "unshare", []string{"/bin/sh", "/.confine/staging/source.sh"}, 10000, func(spec *managed.Spec) {
				if err := os.WriteFile(filepath.Join(spec.StagingDir, "source.sh"), []byte(source), 0600); err != nil {
					t.Fatal(err)
				}
			})
			f.next(t, "ready")
			f.send(managed.NewMessage("start", f.spec.ExecutionID))
			msg := f.finish(t)
			if msg.Started == nil || !*msg.Started || msg.ExitCode == nil || msg.ErrorCode != nil || !msg.CleanupComplete || msg.TerminationReason != "natural_exit" {
				t.Fatalf("spoofed facts %+v", msg)
			}
			if (*msg.ExitCode != 124 && code == "124") || (*msg.ExitCode != 125 && code == "125") {
				t.Fatal("guessed wrapper status", msg)
			}
		})
	}
}

func TestManagedLinuxCancelBeforeStartAndTimeout(t *testing.T) {
	t.Run("cancel-before-start", func(t *testing.T) {
		f := newManagedFixture(t, "share", []string{"/bin/sh", "-c", "touch /workspace/ran"}, 10000)
		f.next(t, "ready")
		msg := managed.NewMessage("cancel", f.spec.ExecutionID)
		msg.TerminationReason = "client_disconnected"
		f.send(msg)
		final := f.finish(t)
		if final.Started == nil || *final.Started || final.ExitCode != nil || final.ErrorCode != nil || !final.CleanupComplete || final.TerminationReason != "client_disconnected" {
			t.Fatalf("cancel gate %+v", final)
		}
		if _, err := os.Stat(filepath.Join(f.spec.Workdir, "ran")); !os.IsNotExist(err) {
			t.Fatal("cancelled workload ran")
		}
	})
	t.Run("execution-timeout", func(t *testing.T) {
		f := newManagedFixture(t, "unshare", []string{"/bin/sh", "-c", "exec sleep 60"}, 1500)
		f.next(t, "ready")
		f.send(managed.NewMessage("start", f.spec.ExecutionID))
		f.next(t, "started")
		final := f.finish(t)
		if final.Started == nil || !*final.Started || final.TerminationReason != "execution_timeout" || final.ErrorCode != nil || !final.CleanupComplete {
			t.Fatalf("timeout %+v", final)
		}
	})
}

func TestManagedLinuxSetupFailure(t *testing.T) {
	for _, kind := range []string{"exec", "cwd"} {
		t.Run(kind, func(t *testing.T) {
			argv := []string{"/does-not-exist"}
			if kind == "cwd" {
				argv = []string{"/bin/sh", "-c", "echo must-not-run"}
			}
			f := newManagedFixture(t, "unshare", argv, 10000, func(spec *managed.Spec) {
				if kind == "cwd" {
					spec.Workload.Cwd = "/not-mounted"
				}
			})
			f.next(t, "ready")
			f.send(managed.NewMessage("start", f.spec.ExecutionID))
			final := f.finish(t)
			if final.Started == nil || *final.Started || final.ExitCode != nil || final.ErrorCode == nil || !final.CleanupComplete || final.TerminationReason != "setup_failed" || f.stdout.Len() != 0 || f.stderr.Len() != 0 {
				t.Fatalf("setup failure %+v", final)
			}
		})
	}
}

func TestManagedLinuxLegacyRestrictedRegression(t *testing.T) {
	binary := os.Getenv("CONFINE_MANAGED_TEST_BINARY")
	if binary == "" {
		t.Skip("requires private Linux fixture")
	}
	root := t.TempDir()
	work := filepath.Join(root, "work")
	install := filepath.Join(root, "installation")
	for _, dir := range []string{work, install} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// The legacy guard intentionally rejects a writable directory beneath the
	// helper installation directory. Keep the private test layout compatible.
	for _, name := range []string{"confine", "confine-helper"} {
		source := binary
		if name == "confine-helper" {
			source = filepath.Join(filepath.Dir(binary), name)
		}
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(install, name), data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	policyFile := filepath.Join(root, "policy.json")
	if err := os.WriteFile(policyFile, []byte(`{"version":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	args := append(systemBinds(t), "--network", "restricted", "--network-policy", "@"+policyFile, "--workdir", work, "-c", "sleep 60 & printf legacy-ok; exit 42")
	command := exec.Command(filepath.Join(install, "confine"), args...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err == nil || command.ProcessState.ExitCode() != 42 || stdout.String() != "legacy-ok" || stderr.Len() != 0 {
		t.Fatalf("legacy restricted behavior changed: %v, stdout %q, stderr %q", err, stdout.String(), stderr.String())
	}
}
