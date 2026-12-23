//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aliyun/AgentComputer/confine/managed"
)

func stagedPython(t *testing.T, source string) func(*managed.Spec) {
	t.Helper()
	return func(spec *managed.Spec) {
		if err := os.WriteFile(filepath.Join(spec.StagingDir, "source.py"), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestManagedLinuxNetworkIsolationPositiveControl(t *testing.T) {
	if os.Getenv("CONFINE_MANAGED_TEST_BINARY") == "" {
		t.Skip("requires private Linux fixture")
	}
	for _, mode := range []string{"share", "unshare", "restricted"} {
		t.Run(mode, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			received := make(chan string, 1)
			accepted := make(chan struct{})
			go func() {
				defer close(accepted)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(2 * time.Second))
				data, _ := io.ReadAll(conn)
				received <- string(data)
			}()
			port := listener.Addr().(*net.TCPAddr).Port
			source := fmt.Sprintf(`import socket
mode = %q
try:
 s=socket.create_connection(('127.0.0.1',%d),1)
 s.sendall(b'private-fixture-nonce'); s.close()
 assert mode == 'share'
except OSError as e:
 assert mode != 'share' and e.errno in (111,101,113)
print('network-ok')
`, mode, port)
			if mode == "restricted" {
				source += `import http.client
p=http.client.HTTPConnection('127.0.0.1',3128,timeout=2)
p.request('GET','http://example.invalid/')
r=p.getresponse()
assert r.status == 403 and r.getheader('X-Confine-Error-Code') == 'domain_denied'
r.read(); p.close()
`
			}
			f := newManagedFixture(t, mode, []string{"/usr/bin/python3", "/.confine/staging/source.py"}, 10000, stagedPython(t, source))
			f.next(t, "ready")
			f.send(managed.NewMessage("start", f.spec.ExecutionID))
			msg := f.finish(t)
			listener.Close()
			<-accepted
			if msg.ExitCode == nil || *msg.ExitCode != 0 || msg.ErrorCode != nil || !msg.CleanupComplete {
				t.Fatalf("network final %+v stderr %q", msg, f.stderr.String())
			}
			select {
			case nonce := <-received:
				if mode != "share" || nonce != "private-fixture-nonce" {
					t.Fatal("unexpected target access", mode, nonce)
				}
			default:
				if mode == "share" {
					t.Fatal("missing positive-control nonce")
				}
			}
		})
	}
}

func TestManagedLinuxHeartbeatLossAndMalformedControl(t *testing.T) {
	for _, kind := range []string{"heartbeat", "malformed", "wrong-id", "before-ready"} {
		t.Run(kind, func(t *testing.T) {
			f := newManagedFixture(t, "unshare", []string{"/bin/sh", "-c", "exec sleep 60"}, 20000)
			if kind == "before-ready" {
				msg := managed.NewMessage("cancel", f.spec.ExecutionID)
				msg.TerminationReason = "server_shutdown"
				f.send(msg)
			} else {
				f.next(t, "ready")
				if kind == "heartbeat" {
					f.send(managed.NewMessage("start", f.spec.ExecutionID))
					f.next(t, "started")
					f.stopHeartbeat()
				} else if kind == "wrong-id" {
					f.send(managed.NewMessage("start", "other-execution"))
				} else {
					f.writeMu.Lock()
					io.WriteString(f.conn, "not-json\n")
					f.writeMu.Unlock()
				}
			}
			msg := f.finish(t)
			if !msg.CleanupComplete {
				t.Fatalf("control loss failed cleanup %+v", msg)
			}
			if kind == "before-ready" {
				if msg.Started == nil || *msg.Started || msg.TerminationReason != "server_shutdown" || msg.ErrorCode != nil {
					t.Fatalf("cancel-before-ready %+v", msg)
				}
			} else if msg.ErrorCode == nil || msg.TerminationReason != "engine_failure" {
				t.Fatalf("control failure %+v", msg)
			}
		})
	}
}

func TestManagedLinuxDoubleForkAndLiteralArgv(t *testing.T) {
	source := `import os, sys, time
assert sys.argv[1] == "quote'\n$(touch /workspace/injected)"
p=os.fork()
if p==0:
 os.setsid()
 p=os.fork()
 if p==0:
  time.sleep(60)
 os._exit(0)
print('forked',flush=True)
`
	f := newManagedFixture(t, "unshare", []string{"/usr/bin/python3", "/.confine/staging/source.py", "quote'\n$(touch /workspace/injected)"}, 10000, stagedPython(t, source))
	f.next(t, "ready")
	f.send(managed.NewMessage("start", f.spec.ExecutionID))
	msg := f.finish(t)
	if msg.ExitCode == nil || *msg.ExitCode != 0 || msg.ErrorCode != nil || !msg.CleanupComplete || f.stdout.String() != "forked\n" {
		t.Fatalf("double fork %+v %q/%q", msg, f.stdout.String(), f.stderr.String())
	}
}

// Inspect only the known owner's threads/children; never scan the process table
// or kill by name. pidfd pins the observed bwrap identity against PID reuse.
func ownerChildPidfd(t *testing.T, owner int) int {
	t.Helper()
	root := "/proc/" + strconv.Itoa(owner) + "/task"
	threads, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, thread := range threads {
		data, err := os.ReadFile(filepath.Join(root, thread.Name(), "children"))
		if err != nil {
			continue
		}
		for _, text := range strings.Fields(string(data)) {
			pid, err := strconv.Atoi(text)
			if err != nil {
				t.Fatal(err)
			}
			fd, err := unix.PidfdOpen(pid, 0)
			if err != nil {
				t.Fatal(err)
			}
			return fd
		}
	}
	t.Fatal("owner has no observed bwrap child")
	return -1
}

func TestManagedLinuxOwnerDeathAndWatchdog(t *testing.T) {
	for _, kind := range []string{"kill", "stop"} {
		t.Run(kind, func(t *testing.T) {
			f := newManagedFixture(t, "restricted", []string{"/bin/sh", "-c", "exec sleep 60"}, 20000)
			f.next(t, "ready")
			f.send(managed.NewMessage("start", f.spec.ExecutionID))
			f.next(t, "started")
			fd := ownerChildPidfd(t, f.command.Process.Pid)
			defer unix.Close(fd)
			if kind == "kill" {
				f.command.Process.Kill()
			} else {
				f.command.Process.Signal(syscall.SIGSTOP)
			}
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			deadline := time.Now().Add(9 * time.Second)
			for {
				remaining := time.Until(deadline)
				if remaining <= 0 {
					t.Fatal("namespace survived owner loss", kind)
				}
				n, err := unix.Poll(fds, int((remaining+time.Millisecond-1)/time.Millisecond))
				if err == unix.EINTR {
					continue // Go's asynchronous preemption can interrupt poll.
				}
				if err != nil || n != 1 || fds[0].Revents&unix.POLLIN == 0 {
					t.Fatal("namespace survived owner loss", kind, n, err)
				}
				break
			}
			if kind == "stop" {
				f.command.Process.Signal(syscall.SIGCONT)
			}
			select {
			case <-f.waited:
			case <-time.After(10 * time.Second):
				t.Fatal("owner did not finish after watchdog cleanup")
			}
		})
	}
}

func TestManagedLinuxHelperDeathReportsUnconfirmedCleanup(t *testing.T) {
	f := newManagedFixture(t, "unshare", []string{"/bin/sh", "-c", "exec sleep 60"}, 20000)
	f.next(t, "ready")
	f.send(managed.NewMessage("start", f.spec.ExecutionID))
	f.next(t, "started")
	fd := ownerChildPidfd(t, f.command.Process.Pid)
	defer unix.Close(fd)
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil {
		t.Fatal(err)
	}
	msg := f.finish(t)
	if msg.Started == nil || !*msg.Started || msg.ExitCode != nil || msg.TerminationReason != "engine_failure" || msg.ErrorCode == nil || *msg.ErrorCode != "cleanup_incomplete" || msg.CleanupComplete {
		t.Fatalf("helper death manufactured cleanup facts %+v", msg)
	}
}

func TestManagedLinuxInheritedDirectoryIdentity(t *testing.T) {
	// The normal fixture uses zero/omitted dir FDs; this test deliberately supplies
	// the wrong fixed identities and must reject before the execution gate.
	f := newManagedFixture(t, "share", []string{"/bin/sh", "-c", "echo must-not-run"}, 10000, func(spec *managed.Spec) {
		spec.WorkdirFD = 4
		spec.StagingFD = 5
		spec.ControlDirFD = 6
	})
	msg := f.finish(t)
	if msg.Started == nil || *msg.Started || msg.ErrorCode == nil || *msg.ErrorCode != "invalid_filesystem" || !msg.CleanupComplete || f.stdout.Len() != 0 {
		t.Fatalf("invalid inherited identity %+v", msg)
	}
}

func TestManagedLinuxValidInheritedDirectories(t *testing.T) {
	f := newManagedFixtureFDs(t, "share", []string{"/bin/sh", "-c", "printf inherited-ok"}, 10000, true)
	f.next(t, "ready")
	f.send(managed.NewMessage("start", f.spec.ExecutionID))
	msg := f.finish(t)
	if msg.Started == nil || !*msg.Started || msg.ExitCode == nil || *msg.ExitCode != 0 || msg.ErrorCode != nil || !msg.CleanupComplete || f.stdout.String() != "inherited-ok" {
		t.Fatalf("valid inherited identity %+v", msg)
	}
}

func TestManagedLinuxManagementRootIdentity(t *testing.T) {
	if os.Getenv("CONFINE_MANAGED_TEST_BINARY") == "" {
		t.Skip("requires private Linux fixture")
	}
	for _, replaced := range []string{"", "state", "runtime"} {
		t.Run("replacement="+replaced, func(t *testing.T) {
			root := t.TempDir()
			paths := []string{filepath.Join(root, "state"), filepath.Join(root, "runtime")}
			var roots []*os.File
			for i, path := range paths {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				roots = append(roots, f)
				if []string{"state", "runtime"}[i] == replaced {
					if err := os.Rename(path, path+"-original"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
			}
			nonce := "management-identity-nonce"
			f := newManagedFixtureFiles(t, "share", []string{"/bin/sh", "-c", "printf " + nonce}, 10000, true, nil, nil, roots, func(spec *managed.Spec) {
				spec.StateDir, spec.RuntimeDir = paths[0], paths[1]
				spec.StateDirFD, spec.RuntimeDirFD = 7, 8
				if replaced == "" {
					// A journal runtime root normally contains all allocation leaves.
					for _, dir := range []*string{&spec.Workdir, &spec.StagingDir, &spec.ControlDir} {
						destination := filepath.Join(spec.RuntimeDir, filepath.Base(*dir))
						if err := os.Rename(*dir, destination); err != nil {
							t.Fatal(err)
						}
						*dir = destination
					}
				}
			})
			if replaced == "" {
				f.next(t, "ready")
				f.send(managed.NewMessage("start", f.spec.ExecutionID))
			}
			msg := f.finish(t)
			if replaced == "" {
				if msg.Started == nil || !*msg.Started || msg.ExitCode == nil || *msg.ExitCode != 0 || msg.ErrorCode != nil || !msg.CleanupComplete || f.stdout.String() != nonce {
					t.Fatalf("valid management roots rejected private allocation layout: %+v, %q", msg, f.stderr.String())
				}
			} else if msg.Started == nil || *msg.Started || msg.ExitCode != nil || msg.ErrorCode == nil || *msg.ErrorCode != "invalid_filesystem" || !msg.CleanupComplete || f.stdout.Len() != 0 || f.stderr.Len() != 0 {
				t.Fatalf("fixed management root identity mismatch executed user nonce: %+v, %q/%q", msg, f.stdout.String(), f.stderr.String())
			}
		})
	}
}

func TestManagedLinuxControlFrameSize(t *testing.T) {
	f := newManagedFixture(t, "share", []string{"/bin/sh", "-c", "echo must-not-run"}, 10000)
	f.next(t, "ready")
	f.writeMu.Lock()
	data, _ := json.Marshal(managed.NewMessage("heartbeat", f.spec.ExecutionID))
	io.WriteString(f.conn, strings.Repeat(" ", managed.MaxFrameBytes)+string(data)+"\n")
	f.writeMu.Unlock()
	msg := f.finish(t)
	if msg.Started == nil || *msg.Started || msg.ErrorCode == nil || *msg.ErrorCode != "control_protocol_invalid" || !msg.CleanupComplete {
		t.Fatalf("oversized control frame %+v", msg)
	}
}

func TestManagedLinuxRunningCancellation(t *testing.T) {
	for _, mode := range []string{"share", "unshare", "restricted"} {
		for _, reason := range []string{"execution_timeout", "client_disconnected", "server_shutdown"} {
			t.Run(mode+"/"+reason, func(t *testing.T) {
				f := newManagedFixture(t, mode, []string{"/bin/sh", "-c", "sleep 60 & wait"}, 20000)
				f.next(t, "ready")
				f.send(managed.NewMessage("start", f.spec.ExecutionID))
				f.next(t, "started")
				msg := managed.NewMessage("cancel", f.spec.ExecutionID)
				msg.TerminationReason = reason
				f.send(msg)
				f.send(msg) // Cancellation is idempotent, including during cleanup.
				final := f.finish(t)
				if final.Started == nil || !*final.Started || final.TerminationReason != reason || final.ErrorCode != nil || !final.CleanupComplete {
					t.Fatalf("running cancellation %+v", final)
				}
			})
		}
	}
}

func TestManagedLinuxLateCancelPreservesNaturalExit(t *testing.T) {
	source := `import os, signal, time
r, w = os.pipe()
p = os.fork()
if p == 0:
 os.close(r)
 signal.signal(signal.SIGTERM, signal.SIG_IGN)
 os.write(w, b'R'); os.close(w)
 time.sleep(60)
 os._exit(0)
os.close(w)
assert os.read(r, 1) == b'R'
os._exit(0)
`
	f := newManagedFixture(t, "unshare", []string{"/usr/bin/python3", "/.confine/staging/source.py"}, 20000, stagedPython(t, source))
	f.next(t, "ready")
	f.send(managed.NewMessage("start", f.spec.ExecutionID))
	f.next(t, "started")
	// Give the short main time to exit and be observed; its TERM-ignoring
	// descendant holds cleanup open for the subsequent late cancellation.
	<-time.After(200 * time.Millisecond)
	msg := managed.NewMessage("cancel", f.spec.ExecutionID)
	msg.TerminationReason = "server_shutdown"
	f.send(msg)
	final := f.finish(t)
	if final.TerminationReason != "natural_exit" || final.ExitCode == nil || *final.ExitCode != 0 || final.ErrorCode != nil || !final.CleanupComplete {
		t.Fatalf("late cancellation rewrote natural exit %+v", final)
	}
}

func TestManagedLinuxControlEOF(t *testing.T) {
	f := newManagedFixture(t, "unshare", []string{"/bin/sh", "-c", "exec sleep 60"}, 20000)
	f.next(t, "ready")
	f.send(managed.NewMessage("start", f.spec.ExecutionID))
	f.next(t, "started")
	f.stopHeartbeat()
	f.writeMu.Lock()
	err := f.conn.(*net.UnixConn).CloseWrite()
	f.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	msg := f.finish(t)
	if msg.Started == nil || !*msg.Started || msg.TerminationReason != "engine_failure" || msg.ErrorCode == nil || *msg.ErrorCode != "control_lost" || !msg.CleanupComplete {
		t.Fatalf("control EOF %+v", msg)
	}
}

func TestManagedLinuxDualStreamOutput(t *testing.T) {
	source := `import os, threading

def write(fd, byte):
	for i in range(128):
		data = byte * 32768
		while data:
			data = data[os.write(fd, data):]

threads = [threading.Thread(target=write, args=(1, b'o')), threading.Thread(target=write, args=(2, b'e'))]
for thread in threads: thread.start()
for thread in threads: thread.join()
`
	f := newManagedFixture(t, "unshare", []string{"/usr/bin/python3", "/.confine/staging/source.py"}, 20000, stagedPython(t, source))
	f.next(t, "ready")
	f.send(managed.NewMessage("start", f.spec.ExecutionID))
	msg := f.finish(t)
	if msg.ExitCode == nil || *msg.ExitCode != 0 || msg.ErrorCode != nil || !msg.CleanupComplete || f.stdout.Len() != 4<<20 || f.stderr.Len() != 4<<20 || strings.Trim(f.stdout.String(), "o") != "" || strings.Trim(f.stderr.String(), "e") != "" {
		t.Fatalf("dual-stream final %+v bytes %d/%d", msg, f.stdout.Len(), f.stderr.Len())
	}
}

func TestManagedLinuxOutputSinkFailure(t *testing.T) {
	if os.Getenv("CONFINE_MANAGED_TEST_BINARY") == "" {
		t.Skip("requires private Linux fixture")
	}
	for _, stream := range []string{"stdout", "stderr"} {
		for _, kind := range []string{"blocked", "broken"} {
			t.Run(stream+"/"+kind, func(t *testing.T) {
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				defer w.Close()
				if kind == "broken" {
					r.Close()
				}
				fd := 1
				var stdout, stderr io.Writer
				if stream == "stdout" {
					stdout = w
				} else {
					stderr = w
					fd = 2
				}
				source := fmt.Sprintf("import os, time\nfor i in range(256): os.write(%d,b'x'*32768)\ntime.sleep(60)\n", fd)
				f := newManagedFixtureOutput(t, "unshare", []string{"/usr/bin/python3", "/.confine/staging/source.py"}, 20000, false, stdout, stderr, stagedPython(t, source))
				f.next(t, "ready")
				f.send(managed.NewMessage("start", f.spec.ExecutionID))
				began := time.Now()
				msg := f.finish(t)
				if msg.Started == nil || !*msg.Started || msg.TerminationReason != "engine_failure" || msg.ErrorCode == nil || *msg.ErrorCode != "output_incomplete" || !msg.CleanupComplete || time.Since(began) > 10*time.Second {
					t.Fatalf("sink failure %+v elapsed %s", msg, time.Since(began))
				}
			})
		}
	}
}
