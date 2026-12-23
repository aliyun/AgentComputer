//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func openSourceFile(path string) (*os.File, error) {
	// Opening a FIFO must not block waiting for its writer before we can
	// observe cancellation. Poll below also waits for that initial writer.
	return os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
}

func readSourceStream(ctx context.Context, f *os.File, origin string) (string, error) {
	fd := int(f.Fd())
	defer runtime.KeepAlive(f)
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", origin, err)
	}
	if flags&unix.O_NONBLOCK == 0 {
		if err := unix.SetNonblock(fd, true); err != nil {
			return "", fmt.Errorf("read %s: %w", origin, err)
		}
		// Stdin is borrowed, and may share its file description with the caller.
		defer unix.SetNonblock(fd, false)
	}
	return readLimited(&sourceReader{ctx: ctx, fd: fd}, origin)
}

// readSecretStream preserves bounded, cancellable input without error snippets.
func readSecretStream(ctx context.Context, f *os.File) (string, error) {
	fd := int(f.Fd())
	defer runtime.KeepAlive(f)
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return "", fmt.Errorf("could not prepare secret input")
	}
	if flags&unix.O_NONBLOCK == 0 {
		if err := unix.SetNonblock(fd, true); err != nil {
			return "", fmt.Errorf("could not prepare secret input")
		}
		defer unix.SetNonblock(fd, false)
	}
	value, err := readSecretLimited(&sourceReader{ctx: ctx, fd: fd})
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return value, err
}

// readTTYInput borrows the descriptor synchronously. Raw mode avoids canonical
// line limits (often smaller than 8192 bytes) and makes Ctrl-D cancel even after
// partial hidden input. Since raw mode disables ISIG, Ctrl-C is handled below;
// externally delivered SIGINT/SIGTERM are observed through the command context.
// Confirmation keeps the terminal's normal editing, signals and echo intact.
func readTTYInput(ctx context.Context, f *os.File, hidden bool, limit int) (value string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fd := int(f.Fd())
	defer runtime.KeepAlive(f)
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return "", errors.New("could not prepare TTY input")
	}
	if flags&unix.O_NONBLOCK == 0 {
		if err := unix.SetNonblock(fd, true); err != nil {
			return "", errors.New("could not prepare TTY input")
		}
		defer func() {
			if _, restoreErr := unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags); restoreErr != nil {
				value, err = "", errors.New("could not restore TTY descriptor flags")
			}
		}()
	}
	if hidden {
		// BSD kernels set PENDIN on a raw -> canonical TIOCSETA restore.
		// TIOCSETAF restores the exact flags without that extra bit and
		// discards any queued hidden paste instead of re-echoing it later.
		var bsdState *unix.Termios
		switch runtime.GOOS {
		case "darwin", "dragonfly", "freebsd", "netbsd", "openbsd":
			request := uint64(0x40000000 | unsafe.Sizeof(unix.Termios{})<<16 | 't'<<8 | 19) // _IOR('t', 19, termios)
			bsdState, err = ttyGetTermios(unix.IoctlGetTermios, fd, request)
			if err != nil {
				return "", errors.New("could not prepare hidden TTY input")
			}
		}
		state, rawErr := term.MakeRaw(fd)
		if rawErr != nil {
			return "", errors.New("could not prepare hidden TTY input")
		}
		defer func() {
			var restoreErr error
			if bsdState != nil {
				request := uint64(0x80000000 | unsafe.Sizeof(unix.Termios{})<<16 | 't'<<8 | 22) // _IOW('t', 22, termios)
				restoreErr = ttySetTermios(unix.IoctlSetTermios, fd, request, bsdState)
			} else {
				restoreErr = term.Restore(fd, state)
			}
			if restoreErr != nil {
				// Still attempt the ordinary restore if a flush restore failed.
				term.Restore(fd, state)
				value, err = "", errors.New("could not restore TTY terminal state")
			}
		}()
	}
	return readTTYLine(ctx, &sourceReader{ctx: ctx, fd: fd}, hidden, limit)
}

// x/sys uses signed ioctl requests on some Unix targets and unsigned requests
// on others. Infer that type so this single platform file stays cross-buildable.
func ttyGetTermios[T ~int | ~uint](get func(int, T) (*unix.Termios, error), fd int, request uint64) (*unix.Termios, error) {
	return get(fd, T(request))
}

func ttySetTermios[T ~int | ~uint](set func(int, T, *unix.Termios) error, fd int, request uint64, state *unix.Termios) error {
	return set(fd, T(request), state)
}

// Use nonblocking reads rather than a reader goroutine: closing an inherited,
// blocking stdin does not reliably interrupt a read on Unix. Bounded polling
// observes cancellation even for a FIFO with no writer, without leaving any
// goroutine or descriptor behind or altering main's staged-cleanup lifecycle.
type sourceReader struct {
	ctx context.Context
	fd  int
}

func (r *sourceReader) Read(p []byte) (int, error) {
	for {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		fds := []unix.PollFd{{Fd: int32(r.fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, 100)
		if err == unix.EINTR || (err == nil && n == 0) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		n, err = unix.Read(r.fd, p)
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, io.EOF
		}
		return n, nil
	}
}
