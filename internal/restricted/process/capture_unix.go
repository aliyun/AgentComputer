//go:build linux || darwin

package process

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func (s *capture) drain() {
	raw, err := s.reader.SyscallConn()
	if err != nil {
		return
	}
	var buf [4096]byte
	for {
		var n int
		var readErr error
		err = raw.Read(func(fd uintptr) bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			n, readErr = unix.Read(int(fd), buf[:])
			if n > 0 {
				s.appendLocked(buf[:n])
			}
			return readErr != syscall.EAGAIN && readErr != syscall.EINTR
		})
		if err != nil || readErr != nil || n == 0 {
			return
		}
	}
}

func (s *capture) snapshot() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The main process has been reaped: all its writes are already in the pipe
	// or in data. Nonblocking reads collect that pending prefix without waiting
	// for inherited writers to close, and the cap bounds a continuously writing
	// descendant. Using the same lock as drain leaves no read-to-append gap.
	if raw, err := s.reader.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) {
			var buf [4096]byte
			for len(s.data) < captureLimit {
				n, err := unix.Read(int(fd), buf[:min(len(buf), captureLimit-len(s.data))])
				if n > 0 {
					s.appendLocked(buf[:n])
				}
				if err == syscall.EINTR {
					continue
				}
				if err != nil || n == 0 {
					break
				}
			}
		})
	}
	return s.stopLocked()
}
