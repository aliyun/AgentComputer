//go:build linux

package reclaim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const fixtureArgument = "--reclaim-test-fixture"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == Argument {
		os.Exit(mockHelperMain(os.Args[2:]))
	}
	if len(os.Args) > 2 && os.Args[1] == fixtureArgument {
		switch os.Args[2] {
		case "trusted-execute-only":
			if len(os.Args) != 4 || os.Geteuid() == 0 {
				os.Exit(2)
			}
			if _, err := os.ReadFile(os.Args[3]); !errors.Is(err, fs.ErrPermission) {
				os.Exit(3)
			}
			if _, err := trustedExecutable(os.Args[3]); err != nil {
				os.Exit(4)
			}
			os.Exit(0)
		case "invalid-main":
			os.Exit(Main([]string{"tcp://token-secret@localhost:2375", testID, testOwner}))
		case "orphan":
			<-time.After(10 * time.Second)
			os.Exit(0)
		case "pipe-descendant":
			<-time.After(time.Second)
			os.Exit(0)
		case "legacy-missing", "legacy-complete", "legacy-pipe-holder":
			if _, err := unix.SendmsgN(0, []byte{'L'}, nil, nil, unix.MSG_NOSIGNAL); err != nil || awaitAck(0, time.Now().Add(time.Second)) != nil {
				os.Exit(2)
			}
			if os.Args[2] == "legacy-pipe-holder" {
				self, _ := os.Executable()
				child := exec.Command(self, fixtureArgument, "pipe-descendant")
				child.Stdout, child.Stderr = os.Stdout, os.Stderr
				if child.Start() != nil {
					os.Exit(2)
				}
			}
			json.NewEncoder(os.Stdout).Encode(Result{Status: "ok"})
			if os.Args[2] != "legacy-missing" {
				unix.SendmsgN(0, []byte{'D'}, nil, nil, unix.MSG_NOSIGNAL)
			}
			os.Exit(0)
		case "legacy-wrapper":
			ready := make(chan os.Signal, 1)
			signal.Notify(ready, syscall.SIGUSR1)
			self, _ := os.Executable()
			child := exec.Command(self, Argument, testHost, testID, "legacy-block")
			child.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
			child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
			if child.Start() != nil {
				os.Exit(2)
			}
			<-ready
			os.Exit(0)
		case "wrapper":
			self, _ := os.Executable()
			child := exec.Command(self, fixtureArgument, "orphan")
			if child.Start() != nil {
				os.Exit(2)
			}
			fd, err := unix.PidfdOpen(child.Process.Pid, 0)
			if err != nil {
				child.Process.Kill()
				child.Wait()
				os.Exit(2)
			}
			_, err = unix.SendmsgN(0, []byte{'R'}, unix.UnixRights(fd), nil, unix.MSG_NOSIGNAL)
			unix.Close(fd)
			if err != nil {
				child.Process.Kill()
				child.Wait()
				os.Exit(2)
			}
			json.NewEncoder(os.Stdout).Encode(Result{Status: "ok"})
			os.Exit(0)
		}
		os.Exit(2)
	}
	os.Exit(m.Run())
}

func mockHelperMain(args []string) int {
	worker := len(args) > 0 && args[len(args)-1] == supervisedWorkerArgument
	if worker {
		args = args[:len(args)-1]
	}
	recovering := len(args) == 4 && args[3] == "--recover"
	if (len(args) != 3 && !recovering) || args[0] != testHost || args[1] != testID {
		return 2
	}
	openPidfd := unix.PidfdOpen
	if strings.HasPrefix(args[2], "legacy") {
		// Test-only syscall injection; production has no environment switch.
		openPidfd = func(int, int) (int, error) { return -1, unix.ENOSYS }
	}
	stop, err := helperGuardMode(worker, openPidfd)
	if errors.Is(err, unix.ENOSYS) && !worker {
		r := superviseWorker(args)
		json.NewEncoder(os.Stdout).Encode(r)
		if r.Status == "ok" || r.Status == "skipped" {
			return 0
		}
		return 1
	}
	if err != nil {
		json.NewEncoder(os.Stdout).Encode(fail("unsupported", "supervision_unavailable"))
		return 1
	}
	defer stop()
	switch args[2] {
	case "block", "legacy-block", "legacy-deadline":
		<-time.After(10 * time.Second)
		return 2
	case "oversize", "legacy-oversize":
		os.Stdout.Write(bytes.Repeat([]byte("x"), outputLimit*32))
		return 0
	case "stderr", "legacy-stderr":
		os.Stderr.Write(bytes.Repeat([]byte("secret"), outputLimit*32))
	case "legacy-recover":
		if !recovering {
			return 2
		}
	case "legacy-descendant":
		self, _ := os.Executable()
		child := exec.Command(self, fixtureArgument, "orphan")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if child.Start() != nil {
			return 2
		}
	}
	g := newMockGroup()
	r := run(context.Background(), testID, testOwner, mockEnvironment(g))
	json.NewEncoder(os.Stdout).Encode(r)
	return 0
}

func fixtureProcess(t *testing.T, args ...string) *helperProcess {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := &helperProcess{control: os.NewFile(uintptr(fds[0]), "parent")}
	child := os.NewFile(uintptr(fds[1]), "child")
	p.cmd = exec.Command(self, args...)
	// Fixture exit timing should reflect the helper, not the race detector's exit delay.
	p.cmd.Env = append(p.cmd.Environ(), "GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	p.cmd.Stdin, p.cmd.Stdout, p.cmd.Stderr = child, &p.stdout, &p.stderr
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := p.cmd.Start(); err != nil {
		child.Close()
		p.Close()
		t.Fatal(err)
	}
	child.Close()
	return p
}

func TestHelperControlAndBoundedStreams(t *testing.T) {
	for _, owner := range []string{testOwner, "oversize", "stderr"} {
		t.Run(owner, func(t *testing.T) {
			p := fixtureProcess(t, Argument, testHost, testID, owner)
			defer p.Close()
			r := p.Wait()
			if owner == "oversize" {
				if r.Error != "invalid_helper_result" || !p.stdout.overflow {
					t.Fatalf("result=%+v", r)
				}
			} else if r.Status != "ok" || r.BeforeBytes != 64<<20 || r.AfterBytes != 32<<20 {
				t.Fatalf("result=%+v", r)
			}
			if owner == "stderr" && (!p.stderr.overflow || len(p.stderr.data) != outputLimit) {
				t.Fatal("stderr not bounded")
			}
		})
	}
}

func TestHelperCancellationKillsGroup(t *testing.T) {
	p := fixtureProcess(t, Argument, testHost, testID, "block")
	defer p.Close()
	result := make(chan Result, 1)
	go func() { result <- p.Wait() }()
	p.Kill()
	select {
	case r := <-result:
		if r.Status == "ok" {
			t.Fatal("canceled helper succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("helper did not exit after group kill")
	}
}

func TestWaitRetainsOrphanedHelper(t *testing.T) {
	self, _ := os.Executable()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := &helperProcess{control: os.NewFile(uintptr(fds[0]), "parent"), sudo: true}
	defer p.Close()
	if err := unix.SetsockoptTimeval(fds[0], unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 2}); err != nil {
		unix.Close(fds[1])
		t.Fatal(err)
	}
	child := os.NewFile(uintptr(fds[1]), "child")
	defer child.Close()
	p.cmd = exec.Command(self, fixtureArgument, "wrapper")
	p.cmd.Stdin, p.cmd.Stdout, p.cmd.Stderr = child, &p.stdout, &p.stderr
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wrapperFD, err := unix.PidfdOpen(p.cmd.Process.Pid, 0)
	if err != nil {
		p.cmd.Process.Kill()
		p.cmd.Wait()
		t.Fatal(err)
	}
	defer unix.Close(wrapperFD)
	pidfd := receivePidfd(int(p.control.Fd()))
	if pidfd < 0 {
		p.cmd.Process.Kill()
		p.cmd.Wait()
		t.Fatal("missing helper pidfd")
	}
	defer unix.Close(pidfd)
	defer unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0)
	if _, err := unix.SendmsgN(int(child.Fd()), []byte{'R'}, unix.UnixRights(pidfd), nil, unix.MSG_NOSIGNAL); err != nil {
		t.Fatal(err)
	}
	// Keep the replay endpoint open: closing with an unread ACK resets the socket.
	finished := make(chan Result, 1)
	go func() { finished <- p.Wait() }()
	waitPidfd(wrapperFD)
	select {
	case r := <-finished:
		t.Fatalf("Wait returned while helper still alive: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	if err := unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-finished:
		if r.Status != "ok" {
			t.Fatalf("result=%+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wait did not complete after helper exit")
	}
}

func TestProductionRootLaunchWithMockedActions(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root-owned test binary; never invokes sudo from tests")
	}
	r := <-New(testHost)(context.Background(), testID, testOwner).Result
	if r.Status != "ok" || r.BeforeBytes != 64<<20 {
		t.Fatalf("root reexec: %+v", r)
	}
}

func TestMainOnlyStructuredSanitizedResult(t *testing.T) {
	self, _ := os.Executable()
	cmd := exec.Command(self, fixtureArgument, "invalid-main")
	b, err := cmd.Output()
	if err == nil {
		t.Fatal("invalid Main request succeeded")
	}
	output := boundedOutput{}
	output.Write(b)
	r := decodeResult(&output)
	if r.Status != "unsupported" || r.Error != "local_unix_host_required" || bytes.Contains(b, []byte("token-secret")) {
		t.Fatalf("output=%s", b)
	}
}

func TestHelperArgumentAndRootGates(t *testing.T) {
	for _, args := range [][]string{nil, {testHost, testID}, {testHost, testID, testOwner, "extra"}} {
		if r := helperMain(args); r.Error != "invalid_arguments" {
			t.Fatalf("result=%+v", r)
		}
	}
	if r := helperMain([]string{testHost, "short", testOwner}); r.Error != "invalid_container_id" {
		t.Fatalf("result=%+v", r)
	}
	if os.Geteuid() != 0 {
		if r := helperMain([]string{testHost, testID, testOwner}); r.Status != "permission_denied" || r.Error != "root_required" {
			t.Fatalf("result=%+v", r)
		}
	}
}

func TestAcknowledgmentRequiredBeforeActions(t *testing.T) {
	for _, ack := range []string{"A", "wrong", ""} {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		if ack == "" {
			unix.Shutdown(fds[1], unix.SHUT_WR)
		} else if _, err := unix.SendmsgN(fds[1], []byte(ack), nil, nil, unix.MSG_NOSIGNAL); err != nil {
			t.Fatal(err)
		}
		err = awaitAck(fds[0], time.Now().Add(time.Second))
		unix.Close(fds[0])
		unix.Close(fds[1])
		if (err == nil) != (ack == "A") {
			t.Fatalf("ack=%q err=%v", ack, err)
		}
	}
}
