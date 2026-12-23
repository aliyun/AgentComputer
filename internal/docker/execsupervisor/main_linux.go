//go:build linux

package execsupervisor

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Main supervises exactly one request. The caller must immediately os.Exit with
// its return value; this process owns the subreaper role and stdin reader.
func Main() (code int) {
	request, reader, err := readRequest(os.Stdin)
	if err != nil {
		return report(err)
	}
	cleaned := true // No command has started yet.
	defer func() {
		if cleaned && request.Token != "" {
			fmt.Fprint(os.Stderr, Completion(request.Token, code))
		}
	}()
	control := watchControl(reader)
	deadline := time.NewTimer(time.Until(request.Deadline))
	defer deadline.Stop()
	if code, stopped := interruption(control, deadline.C, request.Deadline); stopped {
		return code
	}

	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return report(fmt.Errorf("enable child subreaper: %w", err))
	}
	children, err := directChildren()
	if err != nil {
		return report(err)
	}
	if len(children) != 0 {
		return report(errors.New("supervisor requires a dedicated process without existing children"))
	}

	prepared, err := prepareRequest(request)
	defer func() {
		// Only staging is removed; the user working directory is never touched.
		if prepared.stagingDir != "" {
			if err := os.RemoveAll(prepared.stagingDir); err != nil {
				cleaned = false
				code = report(fmt.Errorf("remove request directory: %w", err))
			}
		}
	}()
	if err != nil {
		return report(err)
	}
	if code, stopped := interruption(control, deadline.C, request.Deadline); stopped {
		return code
	}

	cmd := exec.Command(prepared.args[0], prepared.args[1:]...)
	cmd.Env = prepared.env
	cmd.Dir = prepared.workingDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// nil Stdin makes os/exec open /dev/null. In particular, the control
	// connection is never a command input. Files avoid os/exec copy goroutines
	// that could otherwise make Wait hang on a grandchild retaining output.
	cmd.Stdin = nil
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return report(fmt.Errorf("start command: %w", err))
	}
	cleaned = false
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()

	waitErr, mainDone, stoppedErr := waitMain(wait, control, deadline.C)
	if mainDone {
		// The command deadline does not bound the lifetime of background work.
		// Keep stdin open: EOF/control still cancels that lifetime during shutdown.
		deadline.Stop()
		code, err = commandExitCode(waitErr)
		if err == nil {
			cleaned, err = waitDescendants(control, request.Token, code)
			if cleaned {
				return code
			}
		}
		// Lifetime cancellation does not replace the already reported main exit.
		// On reaping errors also attempt cleanup before removing staged files.
		_, cleanupErr := cleanup(cmd, wait, true, waitErr)
		if cleanupErr != nil {
			return report(errors.Join(err, cleanupErr))
		}
		cleaned = true
		if err != nil {
			// Cleanup succeeded; diagnostics must not change the main exit
			// already handed to the caller in the Background receipt.
			report(err)
		}
		return code
	}

	// Cancellation before the main command exits still kills the entire tree.
	waitErr, err = cleanup(cmd, wait, false, waitErr)
	if err != nil {
		return report(err)
	}
	cleaned = true
	if stoppedErr != nil {
		return report(stoppedErr)
	}
	code, err = commandExitCode(waitErr)
	if err != nil {
		return report(err)
	}
	return canceledExit
}

func waitMain(wait <-chan error, control <-chan error, deadline <-chan time.Time) (waitErr error, mainDone bool, stoppedErr error) {
	select {
	case waitErr = <-wait:
		mainDone = true
	case stoppedErr = <-control:
	case <-deadline:
	}
	if !mainDone {
		// A queued main exit must win a simultaneous deadline or cancellation.
		select {
		case waitErr = <-wait:
			mainDone = true
		default:
		}
	}
	return
}

func watchControl(reader *bufio.Reader) <-chan error {
	control := make(chan error, 1)
	if reader.Buffered() != 0 {
		control <- nil
		close(control)
		return control
	}
	go func() {
		defer close(control)
		_, err := reader.ReadByte()
		if err == nil || errors.Is(err, io.EOF) {
			control <- nil
			return
		}
		control <- fmt.Errorf("read control connection: %w", err)
	}()
	return control
}

func interruption(control <-chan error, deadline <-chan time.Time, absolute time.Time) (int, bool) {
	if !time.Now().Before(absolute) {
		return canceledExit, true
	}
	select {
	case err := <-control:
		if err != nil {
			return report(err), true
		}
		return canceledExit, true
	case <-deadline:
		return canceledExit, true
	default:
		return 0, false
	}
}

func commandExitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		status, ok := exit.Sys().(syscall.WaitStatus)
		if ok && status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
		if exit.ExitCode() >= 0 {
			return exit.ExitCode(), nil
		}
	}
	return internalError, fmt.Errorf("wait for command: %w", err)
}
