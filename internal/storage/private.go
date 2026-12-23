package storage

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// ErrUnavailable is deliberately independent of paths and underlying OS/SQL errors.
var ErrUnavailable = errors.New("storage unavailable; offline maintenance required")

// ValidateDirectory requires a canonical, existing private directory owned by
// the service account. Ancestor symlinks are rejected too; callers may choose
// an explicit canonical path at installation time, never a runtime fallback.
func ValidateDirectory(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ErrUnavailable
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path {
		return ErrUnavailable
	}
	st, err := os.Lstat(path)
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0700 || st.Mode()&os.ModeType != os.ModeDir {
		return ErrUnavailable
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return ErrUnavailable
	}
	defer unix.Close(fd)
	var s unix.Stat_t
	if unix.Fstat(fd, &s) != nil || s.Uid != uint32(os.Geteuid()) || s.Mode&07777 != 0700 {
		return ErrUnavailable
	}
	return nil
}

func checkFile(f *os.File) error {
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&07777 != 0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 {
		return ErrUnavailable
	}
	return nil
}

// OpenPrivateFile never follows a leaf symlink and verifies ownership, type,
// permissions and hard-link count using the opened descriptor.
func OpenPrivateFile(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || ValidateDirectory(filepath.Dir(path)) != nil {
		return nil, ErrUnavailable
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrUnavailable
	}
	f := os.NewFile(uintptr(fd), path)
	if checkFile(f) != nil {
		f.Close()
		return nil, ErrUnavailable
	}
	return f, nil
}

func ValidateFile(path string) error {
	f, err := OpenPrivateFile(path)
	if err != nil {
		return err
	}
	return f.Close()
}

func SyncDirectory(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return ErrUnavailable
	}
	defer unix.Close(fd)
	if unix.Fsync(fd) != nil {
		return ErrUnavailable
	}
	return nil
}

// CreatePrivateFile exclusively creates and durably writes a file. Failure
// deliberately leaves the residue for owner-confirmed offline recovery.
func CreatePrivateFile(path string, data []byte) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || ValidateDirectory(filepath.Dir(path)) != nil {
		return ErrUnavailable
	}
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return ErrUnavailable
	}
	f := os.NewFile(uintptr(fd), path)
	if checkFile(f) != nil {
		f.Close()
		return ErrUnavailable
	}
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil || SyncDirectory(filepath.Dir(path)) != nil {
		return ErrUnavailable
	}
	return nil
}

// CopyPrivateFile is exclusive and preserves 0600; it is NOT an online SQLite
// backup mechanism. Database copies require the offline checkpoint protocol.
func CopyPrivateFile(source, destination string) error {
	in, err := OpenPrivateFile(source)
	if err != nil {
		return err
	}
	defer in.Close()
	if !filepath.IsAbs(destination) || filepath.Clean(destination) != destination || ValidateDirectory(filepath.Dir(destination)) != nil {
		return ErrUnavailable
	}
	fd, err := unix.Open(destination, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return ErrUnavailable
	}
	out := os.NewFile(uintptr(fd), destination)
	if checkFile(out) != nil {
		out.Close()
		return ErrUnavailable
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	closeErr := out.Close()
	if err != nil || closeErr != nil || SyncDirectory(filepath.Dir(destination)) != nil {
		return ErrUnavailable
	}
	return nil
}

// Lock is held for the entire DB lifecycle. The file is never unlinked: doing
// so would let another process lock a different inode at the same path.
type Lock struct{ file *os.File }

func AcquireLock(databasePath string) (*Lock, error) {
	if !filepath.IsAbs(databasePath) || filepath.Clean(databasePath) != databasePath || ValidateDirectory(filepath.Dir(databasePath)) != nil {
		return nil, ErrUnavailable
	}
	path := databasePath + ".lock"
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, ErrUnavailable
	}
	f := os.NewFile(uintptr(fd), path)
	if checkFile(f) != nil || unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		f.Close()
		return nil, ErrUnavailable
	}
	if SyncDirectory(filepath.Dir(path)) != nil {
		f.Close()
		return nil, ErrUnavailable
	}
	return &Lock{file: f}, nil
}

func (l *Lock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	if err != nil {
		return ErrUnavailable
	}
	return nil
}

func ensurePrivateFile(path string) error {
	_, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return CreatePrivateFile(path, nil)
	}
	if err != nil {
		return ErrUnavailable
	}
	return ValidateFile(path)
}

// Exists distinguishes a missing leaf from inaccessible or unsafe residue.
func Exists(path string) (bool, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || ValidateDirectory(filepath.Dir(path)) != nil {
		return false, ErrUnavailable
	}
	_, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil || ValidateFile(path) != nil {
		return false, ErrUnavailable
	}
	return true, nil
}
