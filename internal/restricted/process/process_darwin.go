//go:build darwin

package process

import (
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func runWithCleanup(cmd *exec.Cmd, cleanup func(), sensitive bool) error {
	return runDirectWithCleanup(cmd, cleanup)
}

func processTable() ([]processInfo, error) {
	info, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	result := make([]processInfo, 0, len(info))
	for _, p := range info {
		result = append(result, processInfo{
			pid: int(p.Proc.P_pid), parent: int(p.Eproc.Ppid), group: int(p.Eproc.Pgid),
			start: uint64(p.Proc.P_starttime.Sec)*1_000_000 + uint64(p.Proc.P_starttime.Usec),
			live:  p.Proc.P_stat != 0 && p.Proc.P_stat != 5, // SZOMB cannot use source files.
		})
	}
	return result, nil
}

func killDescendants(pid int) {
	if syscall.Kill(pid, syscall.SIGSTOP) != nil {
		return
	}
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil {
			return
		}
		if p.Proc.P_stat == 4 || p.Proc.P_stat == 5 { // SSTOP or SZOMB
			break
		}
		time.Sleep(time.Millisecond)
	}
	processes, _ := processTable()
	for _, p := range processes {
		if p.parent == pid && p.live {
			killDescendants(p.pid)
			_ = syscall.Kill(p.pid, syscall.SIGKILL)
		}
	}
}
