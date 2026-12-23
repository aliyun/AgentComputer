//go:build linux

package execsupervisor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	cleanupTimeout = 3 * time.Second
	cleanupPoll    = 5 * time.Millisecond
)

// directChildren only reads this supervisor's children, including children
// spawned/adopted by non-main threads. It never enumerates container-wide PIDs.
func directChildren() ([]int, error) {
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return nil, fmt.Errorf("list supervisor threads: %w", err)
	}
	seen := make(map[int]bool)
	var children []int
	for _, task := range tasks {
		data, err := os.ReadFile(filepath.Join("/proc/self/task", task.Name(), "children"))
		if errors.Is(err, os.ErrNotExist) {
			// A thread can exit and transfer its children to a remaining thread.
			// wait4's ECHILD check below prevents an incomplete scan reporting success.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read supervisor children: %w", err)
		}
		for _, field := range strings.Fields(string(data)) {
			pid, err := strconv.Atoi(field)
			if err != nil || pid <= 1 || pid == os.Getpid() {
				return nil, fmt.Errorf("invalid child PID %q", field)
			}
			if !seen[pid] {
				seen[pid] = true
				children = append(children, pid)
			}
		}
	}
	return children, nil
}

// Kill direct children first. Their descendants (even double forks, new
// sessions, and nested subreapers) are then adopted here and killed next round.
// Direct children cannot reuse PIDs until we reap them. The sole exception is
// the main command, whose concurrent Wait is protected by os.Process.Kill.
// Never signal an old snapshot after reaping, and never wait4 the main command
// until cmd.Wait has returned. No process-group or container-wide kill is used.
func cleanup(cmd *exec.Cmd, wait <-chan error, mainDone bool, waitErr error) (error, error) {
	limit := time.Now().Add(cleanupTimeout)
	ticker := time.NewTicker(cleanupPoll)
	defer ticker.Stop()
	var cleanupErr error
	addError := func(err error) {
		// Retain the first error without growing memory on repeated failures.
		if cleanupErr == nil {
			cleanupErr = err
		}
	}
	if !mainDone {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			addError(fmt.Errorf("kill main command: %w", err))
		}
	}

	for time.Now().Before(limit) {
		if !mainDone {
			select {
			case waitErr = <-wait:
				mainDone = true
			default:
			}
		}
		children, err := directChildren()
		if err != nil {
			addError(err)
		}
		for _, pid := range children {
			if !time.Now().Before(limit) {
				break
			}
			if !mainDone && pid == cmd.Process.Pid {
				err = cmd.Process.Kill()
			} else {
				err = syscall.Kill(pid, syscall.SIGKILL)
			}
			if err != nil && !errors.Is(err, syscall.ESRCH) && !errors.Is(err, os.ErrProcessDone) {
				addError(fmt.Errorf("kill child %d: %w", pid, err))
			}
		}
		// All signals for this snapshot precede all reaps: a reaped child's PID
		// could immediately be reused by another supervisor in this container.
		for _, pid := range children {
			if !time.Now().Before(limit) {
				break
			}
			if !mainDone && pid == cmd.Process.Pid {
				continue
			}
			if _, err := waitChild(pid); err != nil && !errors.Is(err, syscall.ECHILD) {
				addError(fmt.Errorf("reap child %d: %w", pid, err))
			}
		}
		if !mainDone {
			select {
			case waitErr = <-wait:
				mainDone = true
			default:
			}
		}
		if mainDone {
			// cmd.Wait is finished, so wait4(-1) cannot steal its exit status.
			// Only ECHILD proves there are no living children OR zombies left.
			for time.Now().Before(limit) {
				pid, err := waitChild(-1)
				if errors.Is(err, syscall.ECHILD) {
					return waitErr, cleanupErr
				}
				if err != nil {
					addError(fmt.Errorf("reap adopted children: %w", err))
					break
				}
				if pid == 0 {
					break
				}
			}
		}
		if mainDone {
			<-ticker.C
		} else {
			select {
			case waitErr = <-wait:
				mainDone = true
			case <-ticker.C:
			}
		}
	}
	return waitErr, errors.Join(cleanupErr, errors.New("timed out cleaning request descendants"))
}

// waitDescendants must only run after cmd.Wait returns: wait4(-1) must never
// steal the main command's status. Reap exited children before announcing a
// background lifetime so an ordinary foreground command needs only Completion.
// No additional syscalls or signals are needed under confine's seccomp filter.
func waitDescendants(control <-chan error, token string, code int) (drained bool, err error) {
	ticker := time.NewTicker(cleanupPoll)
	defer ticker.Stop()
	announced := false
	reaped := 0
	for {
		// Check control between reaps so a continuously forking/exiting tree
		// cannot starve shutdown while we drain its adopted zombies.
		select {
		case err := <-control:
			return false, err
		default:
		}
		pid, err := waitChild(-1)
		// Only ECHILD proves neither live children nor zombies remain. Their
		// own descendants are adopted here when they exit, even across sessions
		// or nested subreapers. A zero PID means a live child still exists.
		if errors.Is(err, syscall.ECHILD) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("reap adopted children: %w", err)
		}
		if pid != 0 {
			reaped++
			// Bound pre-handoff reaping even when exited children keep arriving.
			if announced || reaped < 64 {
				continue
			}
		}
		if !announced {
			if token != "" {
				// Each pipe needs its own checkpoint: readers may observe stderr
				// before foreground stdout has drained, or vice versa.
				checkpoint := Background(token, code)
				fmt.Fprint(os.Stdout, checkpoint)
				fmt.Fprint(os.Stderr, checkpoint)
			}
			announced = true
		}
		select {
		case err := <-control:
			return false, err
		case <-ticker.C:
		}
	}
}

func waitChild(pid int) (int, error) {
	for {
		waited, err := syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
		if !errors.Is(err, syscall.EINTR) {
			return waited, err
		}
	}
}
