//go:build !linux && !darwin

package process

import (
	"os"
	"os/exec"
	"sync"
	"time"
)

func runWithCleanup(cmd *exec.Cmd, cleanup func(), sensitive bool) error {
	return runDirectWithCleanup(cmd, cleanup)
}

// Preserve buildability on platforms without the Unix lifetime monitor. These
// platforms retain main-process-only cancellation and cleanup semantics.
func configure(cmd *exec.Cmd) func() {
	cancel := cmd.Cancel
	var mu sync.Mutex
	finished := false
	if cancel != nil {
		cmd.Cancel = func() error {
			mu.Lock()
			defer mu.Unlock()
			if finished {
				return os.ErrProcessDone
			}
			return cancel()
		}
	}
	return func() {
		mu.Lock()
		finished = true
		mu.Unlock()
	}
}

func watchLifetime(cmd *exec.Cmd, needed bool) func(func()) {
	return func(cleanup func()) {
		if cleanup != nil {
			cleanup()
		}
	}
}

func (s *capture) drain() {
	var buf [4096]byte
	for {
		n, err := s.reader.Read(buf[:])
		s.mu.Lock()
		s.appendLocked(buf[:n])
		s.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (s *capture) snapshot() []byte {
	// Without Unix nonblocking reads, allow a bounded final drain, never an
	// inherited-pipe EOF wait. The writer is still touched only by Run.
	timer := time.NewTimer(20 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-s.done:
	case <-timer.C:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopLocked()
}
