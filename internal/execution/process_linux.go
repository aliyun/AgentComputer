//go:build linux

package execution

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func platformAvailable() bool { return true }
func durableState(root *os.Root) error {
	file, err := root.Open(".")
	if err != nil {
		return err
	}
	defer file.Close()
	var stat unix.Statfs_t
	if err = unix.Fstatfs(int(file.Fd()), &stat); err != nil {
		return err
	}
	if stat.Type == unix.TMPFS_MAGIC || stat.Type == unix.RAMFS_MAGIC {
		return errors.New("state filesystem is not durable")
	}
	return nil
}
func configureOwner(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
func socketPair() (net.Conn, *os.File, error) {
	fds, e := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if e != nil {
		return nil, nil, e
	}
	service := os.NewFile(uintptr(fds[0]), "managed-service")
	owner := os.NewFile(uintptr(fds[1]), "managed-owner")
	conn, e := net.FileConn(service)
	service.Close()
	if e != nil {
		owner.Close()
		return nil, nil, e
	}
	return conn, owner, nil
}
func processInfo(pid int) (processIdentity, error) {
	boot, e := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if e != nil {
		return processIdentity{}, e
	}
	data, e := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if e != nil {
		return processIdentity{}, e
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return processIdentity{}, os.ErrInvalid
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 20 {
		return processIdentity{}, os.ErrInvalid
	}
	start, e := strconv.ParseUint(fields[19], 10, 64)
	if e != nil {
		return processIdentity{}, e
	}
	info, e := os.Stat("/proc/" + strconv.Itoa(pid))
	if e != nil {
		return processIdentity{}, e
	}
	id, e := fileIdentity(info)
	if e != nil {
		return processIdentity{}, e
	}
	return processIdentity{PID: pid, BootID: strings.TrimSpace(string(boot)), StartTime: start, UID: id.UID}, nil
}
func ownerGone(p processIdentity) bool {
	boot, e := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if e != nil {
		return false
	}
	if strings.TrimSpace(string(boot)) != p.BootID {
		return true
	}
	current, e := processInfo(p.PID)
	if os.IsNotExist(e) {
		return true
	}
	if e != nil {
		return false
	}
	// PID reuse proves the recorded owner is gone, but never authorizes killing
	// the new occupant. A missing CLEAN record is independently quarantined.
	return current != p
}
func openPIDHandle(pid int) (*os.File, error) {
	fd, e := unix.PidfdOpen(pid, 0)
	if e != nil {
		return nil, e
	}
	return os.NewFile(uintptr(fd), "owner-pidfd"), nil
}
func killPIDHandle(handle *os.File) error {
	if handle == nil {
		return errors.New("missing process identity")
	}
	return unix.PidfdSendSignal(int(handle.Fd()), unix.SIGKILL, nil, 0)
}
