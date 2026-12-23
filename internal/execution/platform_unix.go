//go:build linux || darwin

package execution

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func fileIdentity(info os.FileInfo) (identity, error) {
	if info == nil {
		return identity{}, os.ErrInvalid
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return identity{}, os.ErrInvalid
	}
	return identity{Device: uint64(stat.Dev), Inode: uint64(stat.Ino), UID: stat.Uid}, nil
}
func lockExclusive(file *os.File) error {
	info, e := file.Stat()
	id, idErr := fileIdentity(info)
	if e != nil || idErr != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || id.UID != uint32(os.Geteuid()) {
		return os.ErrPermission
	}
	return unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}
func diskBudget(root *os.Root) error {
	f, e := root.Open(".")
	if e != nil {
		return e
	}
	defer f.Close()
	var stat unix.Statfs_t
	if e = unix.Fstatfs(int(f.Fd()), &stat); e != nil {
		return e
	}
	if uint64(stat.Bavail)*uint64(stat.Bsize) < 64*1024*1024 {
		return errors.New("state disk watermark")
	}
	return nil
}
