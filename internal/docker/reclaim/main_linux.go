//go:build linux

package reclaim

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
)

const supervisedWorkerArgument = "--supervised-worker"

func helperMain(args []string) Result {
	worker := len(args) > 0 && args[len(args)-1] == supervisedWorkerArgument
	if worker {
		args = args[:len(args)-1]
	}
	recovering := len(args) == 4 && args[3] == "--recover"
	if len(args) != 3 && !recovering {
		return fail("invalid_request", "invalid_arguments")
	}
	host, id, owner := args[0], args[1], args[2]
	if r := validate(host, id, owner); r.Status != "" {
		return r
	}
	if os.Geteuid() != 0 {
		return fail("permission_denied", "root_required")
	}
	if worker && !workerControlIsRoot(int(os.Stdin.Fd())) {
		return fail("unsupported", "supervision_unavailable")
	}
	parent := os.Getppid()
	if parent == 1 || unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0, 0, 0) != nil || os.Getppid() != parent {
		return fail("unsupported", "supervision_unavailable")
	}
	stop, err := helperGuardMode(worker, unix.PidfdOpen)
	if errors.Is(err, unix.ENOSYS) && !worker {
		return superviseWorker(args)
	}
	if err != nil {
		return fail("unsupported", "supervision_unavailable")
	}
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), maxDuration)
	defer cancel()
	cli, err := client.NewClientWithOpts(client.WithHost(host), client.WithAPIVersionNegotiation(), client.WithTimeout(maxDuration))
	if err != nil {
		return fail("failed", "docker_client_failed")
	}
	defer cli.Close()
	e := environment{
		inspect: func(ctx context.Context, id string) (inspection, error) {
			res, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
			if err != nil {
				return inspection{}, err
			}
			s := res.Container
			if s.Config == nil || s.State == nil {
				return inspection{}, nil
			}
			return inspection{id: s.ID, labels: s.Config.Labels, pid: s.State.Pid,
				running: s.State.Running && !s.State.Restarting && !s.State.Dead, paused: s.State.Paused}, nil
		},
		path: actualPath,
		open: func(path string) (group, error) {
			cg, err := openGroup(path)
			if err == nil {
				cg.target = Target{ContainerID: id, Owner: owner}
			}
			return cg, err
		},
	}
	if recovering {
		return recoverTarget(ctx, Target{ContainerID: id, Owner: owner}, e)
	}
	return run(ctx, id, owner, e)
}

func controlSocket(fd int) bool {
	kind, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	return err == nil && kind == unix.SOCK_SEQPACKET
}

// Internal workers require a separate socket created by their root parent.
func workerControlIsRoot(fd int) bool {
	if os.Geteuid() != 0 || !controlSocket(fd) {
		return false
	}
	peer, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	return err == nil && peer.Uid == 0 && int(peer.Pid) == os.Getppid()
}

func ownProcessGroup() error {
	if err := unix.Setpgid(0, 0); err != nil && unix.Getpgrp() != os.Getpid() {
		return err
	}
	return nil
}

func helperGuard() (func(), error) { return helperGuardMode(false, unix.PidfdOpen) }

func helperGuardMode(worker bool, openPidfd func(int, int) (int, error)) (func(), error) {
	deadline := time.Now().Add(maxDuration)
	fd := int(os.Stdin.Fd())
	if !controlSocket(fd) || (worker && !workerControlIsRoot(fd)) {
		return nil, unix.EINVAL
	}
	if err := ownProcessGroup(); err != nil {
		return nil, err
	}
	pid := os.Getpid()
	pidfd, err := openPidfd(pid, 0)
	var rights []byte
	ready := byte('R')
	if errors.Is(err, unix.ENOSYS) && worker {
		ready = 'L'
	} else if err != nil {
		return nil, err
	} else {
		defer unix.Close(pidfd)
		rights = unix.UnixRights(pidfd)
	}
	if _, err := unix.SendmsgN(fd, []byte{ready}, rights, nil, unix.MSG_NOSIGNAL); err != nil {
		return nil, err
	}
	if err := awaitAck(fd, deadline); err != nil {
		return nil, err
	}
	return watchControl(fd, deadline, func() { unix.Kill(-pid, unix.SIGKILL) })
}

// Cancellation must preserve the supervisor until its unreaped worker exits.
func watchControl(fd int, deadline time.Time, terminate func()) (func(), error) {
	stop := make([]int, 2)
	if err := unix.Pipe2(stop, unix.O_CLOEXEC); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		poll := []unix.PollFd{
			{Fd: int32(fd), Events: unix.POLLIN | unix.POLLHUP},
			{Fd: int32(stop[0]), Events: unix.POLLIN | unix.POLLHUP},
		}
		for {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				break
			}
			_, err := unix.Poll(poll, int((remaining+time.Millisecond-1)/time.Millisecond))
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err == nil && poll[1].Revents != 0 {
				return
			}
			break
		}
		terminate()
	}()
	return func() {
		unix.Close(stop[1])
		<-done
		unix.Close(stop[0])
	}, nil
}

type supervisedChild struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	control  int
	exited   bool // set while still waitable, before reaping can recycle its PID
	canceled bool
}

func (w *supervisedChild) cancel() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.canceled = true
	if w.cmd != nil && !w.exited {
		unix.Shutdown(w.control, unix.SHUT_WR)
		unix.Kill(-w.cmd.Process.Pid, unix.SIGKILL)
	}
}

func superviseWorker(args []string) Result {
	fd := int(os.Stdin.Fd())
	if os.Geteuid() != 0 || !controlSocket(fd) || ownProcessGroup() != nil {
		return fail("unsupported", "supervision_unavailable")
	}
	// The supervisor must outlive sudo to reap its worker before reporting exit.
	if unix.Prctl(unix.PR_SET_PDEATHSIG, 0, 0, 0, 0) != nil {
		return fail("unsupported", "supervision_unavailable")
	}
	deadline := time.Now().Add(maxDuration)
	w := &supervisedChild{control: -1}
	// Sudo may relay signals across groups; never abandon an unreaped child.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	signalsDone := make(chan struct{})
	defer func() { signal.Stop(signals); close(signalsDone) }()
	go func() {
		select {
		case <-signals:
			w.cancel()
		case <-signalsDone:
		}
	}()
	if _, err := unix.SendmsgN(fd, []byte{'L'}, nil, nil, unix.MSG_NOSIGNAL); err != nil {
		return fail("unsupported", "supervision_unavailable")
	}
	// Even on a failed ACK there has been no worker, so completion is provable.
	complete := func(r Result) Result {
		unix.SendmsgN(fd, []byte{'D'}, nil, nil, unix.MSG_NOSIGNAL|unix.MSG_DONTWAIT)
		return r
	}
	if err := awaitAck(fd, deadline); err != nil {
		return complete(fail("unsupported", "supervision_unavailable"))
	}
	stop, err := watchControl(fd, deadline, w.cancel)
	if err != nil {
		return complete(fail("unsupported", "supervision_unavailable"))
	}
	defer stop() // only after complete, which requires true-child exit proof
	self, err := os.Executable()
	if err == nil {
		self, err = trustedExecutable(self)
	}
	if err != nil {
		return complete(fail("permission_denied", "untrusted_executable"))
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return complete(fail("unsupported", "supervision_unavailable"))
	}
	control := os.NewFile(uintptr(fds[0]), "supervisor-worker-control")
	child := os.NewFile(uintptr(fds[1]), "supervised-worker-control")
	defer control.Close()
	defer child.Close()
	workerArgs := append([]string{Argument}, args...)
	workerArgs = append(workerArgs, supervisedWorkerArgument)
	cmd := exec.Command(self, workerArgs...)
	var stdout, stderr boundedOutput
	cmd.Env = helperEnvironment()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = child, &stdout, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = outputDrainDelay
	w.mu.Lock()
	if w.canceled || time.Now().After(deadline) {
		w.mu.Unlock()
		return complete(fail("canceled", "canceled"))
	}
	err = cmd.Start()
	if err == nil {
		w.cmd, w.control = cmd, fds[0]
	}
	w.mu.Unlock()
	child.Close()
	if err != nil {
		return complete(fail("failed", "helper_start_failed"))
	}
	// Bound readiness, but never bound the subsequent true-child wait.
	pidfd := receiveHandshakeUntil(fds[0], deadline)
	if pidfd == invalidHandshake {
		w.cancel()
	}
	if pidfd >= 0 {
		unix.Close(pidfd) // waitid/wait4, not this descriptor, proves child exit
	}
	if !observeChildExit(cmd.Process.Pid) {
		retainUnknownExit()
	}
	w.mu.Lock()
	// The still-unreaped leader prevents this group ID from being recycled.
	unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
	w.exited = true
	w.mu.Unlock()
	err = cmd.Wait()
	if cmd.ProcessState == nil {
		retainUnknownExit()
	}
	w.mu.Lock()
	canceled := w.canceled
	w.mu.Unlock()
	if canceled {
		if !time.Now().Before(deadline) {
			return complete(fail("timeout", "deadline_exceeded"))
		}
		return complete(fail("canceled", "canceled"))
	}
	if pidfd == invalidHandshake {
		return complete(fail("unsupported", "supervision_unavailable"))
	}
	r := decodeResult(&stdout)
	if err != nil && (r.Status == "ok" || r.Status == "skipped" || r.Status == "partial") {
		r = fail("failed", "helper_failed")
	}
	return complete(r)
}

func awaitAck(fd int, deadline time.Time) error {
	if err := readableUntil(fd, deadline); err != nil {
		return err
	}
	b := make([]byte, 2)
	n, _, err := unix.Recvfrom(fd, b, unix.MSG_DONTWAIT)
	if err != nil || n != 1 || b[0] != 'A' {
		return unix.EINVAL
	}
	return nil
}

func readableUntil(fd int, deadline time.Time) error {
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return unix.ETIMEDOUT
		}
		_, err := unix.Poll(poll, int((remaining+time.Millisecond-1)/time.Millisecond))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if poll[0].Revents&unix.POLLIN == 0 {
			return unix.EINVAL
		}
		return nil
	}
}
