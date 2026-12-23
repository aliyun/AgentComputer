package fsops

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"agentcomputer/internal/fstypes"
)

type ErrorType = fstypes.ErrorType

const (
	TypeDenied     = fstypes.TypeDenied
	TypeNotFound   = fstypes.TypeNotFound
	TypeInvalidArg = fstypes.TypeInvalidArg
	TypeNotDir     = fstypes.TypeNotDir
	TypeIsDir      = fstypes.TypeIsDir
	TypeExists     = fstypes.TypeExists
	TypeTooLarge   = fstypes.TypeTooLarge
	TypeDecode     = fstypes.TypeDecode
	TypeIO         = fstypes.TypeIO
)

// Error carries everything both adapters need to report a failure.
type Error struct {
	Type      ErrorType
	Op        string
	Path      string
	Msg       string
	Retryable bool
	err       error
}

func (e *Error) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("%s %s: %s", e.Op, e.Path, e.Msg)
	}
	return fmt.Sprintf("%s: %s", e.Op, e.Msg)
}

func (e *Error) Unwrap() error { return e.err }

// ErrnoName reports the POSIX name of the underlying syscall error, so clients
// can branch on the exact cause when the coarse ErrorType is not enough.
func (e *Error) ErrnoName() string {
	var errno syscall.Errno
	if errors.As(e.err, &errno) {
		return errnoName(errno)
	}
	return ""
}

func errnoName(errno syscall.Errno) string {
	switch errno {
	case syscall.ENOENT:
		return "ENOENT"
	case syscall.EACCES:
		return "EACCES"
	case syscall.EPERM:
		return "EPERM"
	case syscall.EEXIST:
		return "EEXIST"
	case syscall.ENOTDIR:
		return "ENOTDIR"
	case syscall.EISDIR:
		return "EISDIR"
	case syscall.ENOTEMPTY:
		return "ENOTEMPTY"
	case syscall.ENOSPC:
		return "ENOSPC"
	case syscall.EROFS:
		return "EROFS"
	case syscall.EXDEV:
		return "EXDEV"
	case syscall.EMFILE:
		return "EMFILE"
	case syscall.ELOOP:
		return "ELOOP"
	case syscall.ENAMETOOLONG:
		return "ENAMETOOLONG"
	default:
		return ""
	}
}

func newError(t ErrorType, op, path, msg string) *Error {
	return &Error{Type: t, Op: op, Path: path, Msg: msg}
}

func deniedErr(op, path, msg string) *Error {
	return newError(TypeDenied, op, path, msg)
}

func invalidErr(op, msg string) *Error {
	return newError(TypeInvalidArg, op, "", msg)
}

// wrapOSError classifies an error returned by the os package. Retryable is set
// only for conditions a caller can plausibly recover from by waiting — a full
// disk or an exhausted descriptor table, not a missing file.
func wrapOSError(op, path string, err error) *Error {
	if err == nil {
		return nil
	}

	e := &Error{Op: op, Path: path, Msg: cleanOSMessage(err), err: err}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		e.Type = TypeNotFound
	case errors.Is(err, fs.ErrPermission):
		e.Type = TypeDenied
	case errors.Is(err, fs.ErrExist):
		e.Type = TypeExists
	case errors.Is(err, syscall.ENOTDIR):
		e.Type = TypeNotDir
	case errors.Is(err, syscall.EISDIR):
		e.Type = TypeIsDir
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EMFILE):
		e.Type = TypeIO
		e.Retryable = true
	default:
		e.Type = TypeIO
	}
	return e
}

// cleanOSMessage strips the operation and path that os errors repeat, since
// Error() already prints them.
func cleanOSMessage(err error) string {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err.Error()
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return linkErr.Err.Error()
	}
	return err.Error()
}

// AsError extracts the fsops error from an error chain. Both adapters call it
// to decide how to report a failure.
func AsError(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
