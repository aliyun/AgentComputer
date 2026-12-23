//go:build linux

package runner

import (
	"errors"
	"os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExitCodeOf(t *testing.T) {
	t.Run("nil error returns 0", func(t *testing.T) {
		cmd := exec.Command("/bin/true")
		assert.Equal(t, 0, exitCodeOf(cmd, nil))
	})

	t.Run("exit error returns exit code", func(t *testing.T) {
		cmd := exec.Command("/bin/sh", "-c", "exit 42")
		err := cmd.Run()
		require.Error(t, err)
		assert.Equal(t, 42, exitCodeOf(cmd, err))
	})

	t.Run("non-exit error with process state returns state exit code", func(t *testing.T) {
		cmd := exec.Command("/bin/sh", "-c", "exit 7")
		_ = cmd.Run()
		// cmd.ProcessState is set after Run(); use a non-ExitError to test fallback
		wrappedErr := errors.New("some other error")
		if cmd.ProcessState != nil {
			code := exitCodeOf(cmd, wrappedErr)
			assert.Equal(t, cmd.ProcessState.ExitCode(), code)
		}
	})

	t.Run("non-exit error without process state returns 1", func(t *testing.T) {
		cmd := &exec.Cmd{} // no ProcessState
		err := errors.New("start failed")
		assert.Equal(t, 1, exitCodeOf(cmd, err))
	})
}

func TestIsSeccompViolation(t *testing.T) {
	t.Run("signaled with SIGSYS returns true", func(t *testing.T) {
		// Use a shell that sends SIGSYS (signal 31) to itself.
		cmd := exec.Command("/bin/sh", "-c", "kill -31 $$")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		err := cmd.Run()
		require.Error(t, err)
		var exitErr *exec.ExitError
		require.True(t, errors.As(err, &exitErr))
		assert.True(t, isSeccompViolation(exitErr),
			"process killed by SIGSYS should be detected as seccomp violation")
	})

	t.Run("signaled with SIGTERM returns false", func(t *testing.T) {
		cmd := exec.Command("/bin/sh", "-c", "kill -15 $$")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		err := cmd.Run()
		require.Error(t, err)
		var exitErr *exec.ExitError
		require.True(t, errors.As(err, &exitErr))
		assert.False(t, isSeccompViolation(exitErr))
	})

	t.Run("exited normally returns false", func(t *testing.T) {
		cmd := exec.Command("/bin/sh", "-c", "exit 1")
		err := cmd.Run()
		require.Error(t, err)
		var exitErr *exec.ExitError
		require.True(t, errors.As(err, &exitErr))
		assert.False(t, isSeccompViolation(exitErr))
	})
}

func TestClassifyExitResult(t *testing.T) {
	t.Run("nil error returns nil taskError and 0", func(t *testing.T) {
		e := &Executor{}
		taskErr, exitCode := e.classifyExitResult(nil, nil)
		assert.Nil(t, taskErr)
		assert.Equal(t, 0, exitCode)
	})

	t.Run("non-exit-error returns IsolationUnavailable", func(t *testing.T) {
		e := &Executor{}
		err := errors.New("exec failed: no such file")
		taskErr, exitCode := e.classifyExitResult(nil, err)
		require.NotNil(t, taskErr)
		assert.Equal(t, "IsolationError", taskErr.Code)
		assert.Equal(t, "IsolationUnavailable", taskErr.SubCode)
		assert.Equal(t, -1, exitCode)
	})

	t.Run("bwrap setup failure returns IsolationSetupFailed", func(t *testing.T) {
		e := &Executor{
			stdoutObserved: streamObserver{length: 0},
			stderrObserved: streamObserver{captureHead: true, head: []byte("bwrap: failed to create namespace")},
		}
		cmd := exec.Command("/bin/sh", "-c", "exit 1")
		err := cmd.Run()
		var exitErr *exec.ExitError
		require.True(t, errors.As(err, &exitErr))

		taskErr, exitCode := e.classifyExitResult(cmd, exitErr)
		require.NotNil(t, taskErr)
		assert.Equal(t, "IsolationSetupFailed", taskErr.SubCode)
		assert.Equal(t, exitErr.ExitCode(), exitCode)
	})

	t.Run("seccomp violation returns IsolationSeccompViolation", func(t *testing.T) {
		e := &Executor{
			stdoutObserved: streamObserver{length: 5}, // stdout was produced
			stderrObserved: streamObserver{captureHead: true, head: []byte("some output")},
		}
		// Create a real process killed by SIGSYS
		cmd := exec.Command("/bin/sh", "-c", "kill -31 $$")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		err := cmd.Run()
		require.Error(t, err)
		var exitErr *exec.ExitError
		require.True(t, errors.As(err, &exitErr))

		taskErr, exitCode := e.classifyExitResult(cmd, exitErr)
		require.NotNil(t, taskErr)
		assert.Equal(t, "IsolationSeccompViolation", taskErr.SubCode)
		assert.Equal(t, exitErr.ExitCode(), exitCode)
	})

	t.Run("normal non-zero exit returns nil taskError", func(t *testing.T) {
		e := &Executor{
			stdoutObserved: streamObserver{length: 10}, // stdout was produced
			stderrObserved: streamObserver{captureHead: true, head: []byte("some output")},
		}
		cmd := exec.Command("/bin/sh", "-c", "exit 42")
		err := cmd.Run()
		var exitErr *exec.ExitError
		require.True(t, errors.As(err, &exitErr))

		taskErr, exitCode := e.classifyExitResult(cmd, exitErr)
		assert.Nil(t, taskErr)
		assert.Equal(t, 42, exitCode)
	})

	t.Run("stdout empty but no bwrap prefix returns nil taskError", func(t *testing.T) {
		e := &Executor{
			stdoutObserved: streamObserver{length: 0},
			stderrObserved: streamObserver{captureHead: true, head: []byte("regular error")},
		}
		cmd := exec.Command("/bin/sh", "-c", "exit 1")
		err := cmd.Run()
		var exitErr *exec.ExitError
		require.True(t, errors.As(err, &exitErr))

		taskErr, _ := e.classifyExitResult(cmd, exitErr)
		assert.Nil(t, taskErr)
	})
}
