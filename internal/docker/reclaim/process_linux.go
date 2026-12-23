//go:build linux

package reclaim

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const platformSupported = true

const (
	invalidHandshake = -1
	legacyHandshake  = -2
	outputDrainDelay = 100 * time.Millisecond
)

func helperEnvironment() []string {
	return []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}
}

func commandArgs(host, id, owner, self string, uid int, sudo string) (string, []string, Result) {
	args := []string{Argument, host, id, owner}
	if uid == 0 {
		return self, args, Result{}
	}
	if sudo == "" {
		return "", nil, fail("permission_denied", "sudo_unavailable")
	}
	return sudo, append([]string{"-n", "--", self}, args...), Result{}
}

func launch(host, id, owner string) (process, Result) {
	return launchMode(host, id, owner, false)
}

func launchRecovery(host, id, owner string) (process, Result) {
	return launchMode(host, id, owner, true)
}

func launchMode(host, id, owner string, recovering bool) (process, Result) {
	self, err := os.Executable()
	if err == nil {
		self, err = trustedExecutable(self)
	}
	if err != nil {
		return nil, fail("permission_denied", "untrusted_executable")
	}
	var sudo string
	if os.Geteuid() != 0 {
		for _, candidate := range []string{"/usr/bin/sudo", "/bin/sudo", "/usr/local/bin/sudo"} {
			if verified, err := trustedExecutable(candidate); err == nil {
				sudo = verified
				break
			}
		}
	}
	name, args, r := commandArgs(host, id, owner, self, os.Geteuid(), sudo)
	if r.Status != "" {
		return nil, r
	}
	if recovering {
		args = append(args, "--recover")
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fail("unsupported", "supervision_unavailable")
	}
	control := os.NewFile(uintptr(fds[0]), "reclaim-control")
	child := os.NewFile(uintptr(fds[1]), "reclaim-child-control")
	defer child.Close()
	p := &helperProcess{control: control, sudo: os.Geteuid() != 0}
	p.cmd = exec.Command(name, args...)
	p.cmd.Env = helperEnvironment()
	p.cmd.Stdin, p.cmd.Stdout, p.cmd.Stderr = child, &p.stdout, &p.stderr
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	p.cmd.WaitDelay = outputDrainDelay
	if err := p.cmd.Start(); err != nil {
		control.Close()
		if p.sudo {
			return nil, fail("permission_denied", "sudo_failed")
		}
		return nil, ioFailure(err, "failed", "helper_start_failed")
	}
	return p, Result{}
}

type helperProcess struct {
	cmd            *exec.Cmd
	control        *os.File
	stdout, stderr boundedOutput
	sudo           bool
	mu             sync.Mutex
	wrapperExited  bool
	canceled       bool
}

func (p *helperProcess) Kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.canceled = true
	// Keep the legacy supervisor alive until its D-state worker truly exits.
	unix.Shutdown(int(p.control.Fd()), unix.SHUT_WR)
}

func (p *helperProcess) Wait() Result {
	pidfd := receiveHandshake(int(p.control.Fd()))
	if pidfd == legacyHandshake && !receiveCompletion(int(p.control.Fd())) {
		// Neither sudo's exit nor EOF proves a legacy worker has exited.
		retainUnknownExit()
	}
	if !observeChildExit(p.cmd.Process.Pid) {
		retainUnknownExit()
	}
	p.mu.Lock()
	p.wrapperExited = true
	p.mu.Unlock()
	// Bound output draining, never the actual process lifetime.
	p.cmd.WaitDelay = outputDrainDelay
	err := p.cmd.Wait()
	if p.cmd.ProcessState == nil {
		retainUnknownExit()
	}
	if pidfd >= 0 {
		// Waiting for sudo is insufficient: its D-state helper may outlive it.
		waitPidfd(pidfd)
		unix.Close(pidfd)
	} else if pidfd == invalidHandshake {
		p.mu.Lock()
		canceled := p.canceled
		p.mu.Unlock()
		if p.sudo && (canceled || p.cmd.ProcessState.ExitCode() < 0) {
			retainUnknownExit()
		}
	}
	if len(p.stdout.data) != 0 {
		r := decodeResult(&p.stdout)
		if err != nil && (r.Status == "ok" || r.Status == "skipped" || r.Status == "partial") {
			return fail("failed", "helper_failed")
		}
		if pidfd == invalidHandshake && (r.Status == "ok" || r.Status == "skipped" || r.Status == "partial") {
			return fail("unsupported", "supervision_unavailable")
		}
		return r
	}
	if p.sudo && pidfd == invalidHandshake {
		return fail("permission_denied", "sudo_failed")
	}
	return fail("failed", "helper_failed")
}

func (p *helperProcess) Close() { p.control.Close() }

func observeChildExit(pid int) bool {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err == nil
	}
}

func retainUnknownExit() { select {} }

func receivePidfd(socket int) int { return receiveHandshake(socket) }

func receiveHandshakeUntil(socket int, deadline time.Time) int {
	if readableUntil(socket, deadline) != nil {
		return invalidHandshake
	}
	return receiveHandshakeFlags(socket, unix.MSG_DONTWAIT)
}

func receiveHandshake(socket int) int { return receiveHandshakeFlags(socket, 0) }

func receiveHandshakeFlags(socket, recvFlags int) int {
	packet, descriptors, valid := receiveControlPacket(socket, recvFlags)
	if valid && packet == 'R' && len(descriptors) == 1 {
		// A failed ACK preserves exit identity but never permits cgroup access.
		unix.SendmsgN(socket, []byte{'A'}, nil, nil, unix.MSG_NOSIGNAL|unix.MSG_DONTWAIT)
		return descriptors[0]
	}
	for _, fd := range descriptors {
		unix.Close(fd)
	}
	if valid && packet == 'L' && len(descriptors) == 0 {
		unix.SendmsgN(socket, []byte{'A'}, nil, nil, unix.MSG_NOSIGNAL|unix.MSG_DONTWAIT)
		return legacyHandshake
	}
	return invalidHandshake
}

func receiveCompletion(socket int) bool {
	packet, descriptors, valid := receiveControlPacket(socket, 0)
	for _, fd := range descriptors {
		unix.Close(fd)
	}
	return valid && packet == 'D' && len(descriptors) == 0
}

func receiveControlPacket(socket, recvFlags int) (byte, []int, bool) {
	data, control := make([]byte, 2), make([]byte, unix.CmsgSpace(16*4))
	var n, oobn, flags int
	var err error
	for {
		n, oobn, flags, _, err = unix.Recvmsg(socket, data, control, recvFlags|unix.MSG_CMSG_CLOEXEC)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	var descriptors []int
	messages, parseErr := unix.ParseSocketControlMessage(control[:oobn])
	for _, msg := range messages {
		fds, rightsErr := unix.ParseUnixRights(&msg)
		if rightsErr != nil {
			parseErr = rightsErr
		} else {
			descriptors = append(descriptors, fds...)
		}
	}
	return data[0], descriptors, err == nil && parseErr == nil && n == 1 && flags&(unix.MSG_CTRUNC|unix.MSG_TRUNC) == 0
}

func waitPidfd(fd int) {
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		_, err := unix.Poll(poll, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil && poll[0].Revents&unix.POLLIN != 0 {
			return
		}
		// Without proof of exit, fail closed and retain the single slot.
		retainUnknownExit()
	}
}
