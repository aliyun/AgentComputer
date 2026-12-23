//go:build linux || darwin

package process

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

func configure(cmd *exec.Cmd) func() {
	attr := syscall.SysProcAttr{}
	if cmd.SysProcAttr != nil {
		attr = *cmd.SysProcAttr
	}
	attr.Setpgid, attr.Pgid = true, 0 // Never join another execution's group.
	cmd.SysProcAttr = &attr
	var mu sync.Mutex
	finished := false
	cmd.Cancel = func() error {
		mu.Lock()
		defer mu.Unlock()
		if finished || errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
			return os.ErrProcessDone
		}
		// A context can expire between main exit and Wait reaping it. Do not
		// interpret a zombie main process as permission to kill its children.
		if info, err := processTable(); err == nil {
			alive := false
			for _, p := range info {
				if p.pid == cmd.Process.Pid && p.live {
					alive = true
					break
				}
			}
			if !alive {
				return os.ErrProcessDone
			}
		}
		// confine may put bwrap in a separate group. Collect descendants before
		// killing the supervisor, otherwise they become unreachable orphans.
		killDescendants(cmd.Process.Pid)
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return func() {
		mu.Lock()
		finished = true
		mu.Unlock()
	}
}

type processInfo struct {
	pid, parent, group int
	start              uint64
	live               bool
}

type lifetime struct {
	group int
	known map[int]uint64
}

// refresh is the Darwin fallback: it follows the original group plus descendants
// seen while their parent was alive. Start times prevent recycled PID matches.
// Polling cannot discover a setsid/double-fork that reparents between snapshots;
// Linux local execution instead uses a dedicated subreaper and never polls here.
func (l *lifetime) refresh() bool {
	processes, err := processTable()
	if err != nil {
		// Inspection failure is not evidence that source files are unused.
		return true
	}
	current := make(map[int]processInfo, len(processes))
	for _, p := range processes {
		if p.live {
			current[p.pid] = p
		}
	}
	next := make(map[int]uint64)
	for pid, p := range current {
		start, known := l.known[pid]
		if p.group == l.group || (known && start == p.start) {
			next[pid] = p.start
		}
	}
	for changed := true; changed; {
		changed = false
		for pid, p := range current {
			if _, ok := next[pid]; ok {
				continue
			}
			if _, ok := next[p.parent]; ok {
				next[pid] = p.start
				changed = true
			}
		}
	}
	l.known = next
	return len(next) != 0
}

func watchLifetime(cmd *exec.Cmd, needed bool) func(func()) {
	if !needed {
		return func(cleanup func()) {}
	}
	l := &lifetime{group: cmd.Process.Pid, known: make(map[int]uint64)}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			l.refresh()
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
	return func(cleanup func()) {
		close(stop)
		<-done
		if !l.refresh() {
			cleanup()
			return
		}
		go func() {
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for range tick.C {
				if !l.refresh() {
					cleanup()
					return
				}
			}
		}()
	}
}
