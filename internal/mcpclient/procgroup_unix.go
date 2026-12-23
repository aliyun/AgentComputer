//go:build unix

package mcpclient

import (
	"os/exec"
	"syscall"
)

// setProcessGroup puts the child in a process group of its own, so that it can
// later be killed together with anything it spawned.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func stdioProcessRetired(cmd *exec.Cmd) bool {
	return cmd != nil && cmd.ProcessState != nil && syscall.Kill(-cmd.Process.Pid, 0) == syscall.ESRCH
}

// killProcessGroup SIGKILLs the child and its descendants.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	// A negative pid addresses the whole group, which is the point: "npx …"
	// and "docker run …" both leave a grandchild holding the pipes open.
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		// The group may already be gone, or setProcessGroup may not have taken
		// effect; fall back to the one process we know about.
		_ = cmd.Process.Kill()
	}
}
