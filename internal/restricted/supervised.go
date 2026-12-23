package restricted

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/restricted/process"
)

func (r *Runner) runSupervised(ctx context.Context, req Request, dir string, cleanup func()) (*Result, error) {
	owned := true
	defer func() {
		if owned {
			cleanup()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	internalDir := filepath.Join(dir, ".agentcomputer")
	if err := os.Mkdir(internalDir, runDirPerm); err != nil {
		return nil, err
	}
	if err := stageSupervisor(filepath.Join(internalDir, "supervisor")); err != nil {
		return nil, fmt.Errorf("stage execution supervisor: %w", err)
	}
	// Absolute paths: the user command may run in another working directory,
	// and confine mounts the run directory at the same path inside the isolation.
	args, err := commandArgs(req, dir)
	if err != nil {
		return nil, err
	}
	if len(req.Args) == 0 {
		if err := os.WriteFile(filepath.Join(internalDir, "input.sh"), []byte(req.Script), scriptFilePerm); err != nil {
			return nil, err
		}
	}
	control, err := openControl(filepath.Join(internalDir, "control"))
	if err != nil {
		return nil, fmt.Errorf("create supervisor control pipe: %w", err)
	}
	controlOwned := true
	defer func() {
		if controlOwned {
			control.Close()
		}
	}()
	token := rand.Text()
	deadline := time.Now().Add(100 * 365 * 24 * time.Hour)
	if req.Timeout > 0 {
		deadline = time.Now().Add(req.Timeout)
	}
	waitCtx, waitCancel := context.WithDeadlineCause(ctx, deadline, ErrExecutionTimeout)
	defer waitCancel()
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	// Request options travel only in the supervisor request, never on confine's
	// argv or environment: confine keeps --workdir as the private run directory.
	request := execsupervisor.Request{
		Args: args, Deadline: deadline, Token: token,
		Env: execopts.EnvList(req.Options.Env), WorkingDir: req.Options.WorkingDir,
		SecretSensitive: req.Options.SecretSensitive,
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')
	out := execsupervisor.NewOutput(token)
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdoutR.Close()
		stdoutW.Close()
		return nil, err
	}
	lifeCtx, cancel := context.WithCancel(context.Background())
	// The in-isolation supervisor owns the command deadline; confine must outlive background children.
	cmd := exec.CommandContext(lifeCtx, r.binary, r.BuildArgs(dir, 0)...)
	cmd.Stdin = strings.NewReader("exec ./.agentcomputer/supervisor " + execsupervisor.Argument + " < ./.agentcomputer/control\n")
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW
	var readers sync.WaitGroup
	readers.Add(2)
	for _, stream := range []struct {
		reader *os.File
		writer io.Writer
	}{{stdoutR, out.Stdout}, {stderrR, out.Stderr}} {
		go func(reader *os.File, writer io.Writer) {
			defer readers.Done()
			defer reader.Close()
			_, _ = io.Copy(writer, reader)
		}(stream.reader, stream.writer)
	}
	done := make(chan error, 1)
	go func() {
		err := process.RunDirect(cmd)
		stdoutW.Close()
		stderrW.Close()
		readers.Wait()
		done <- err
	}()
	interrupted := make(chan struct{})
	written := make(chan error, 1)
	go func() {
		written <- writeSupervisorRequest(lifeCtx, control, payload, interrupted)
	}()
	finish := func(runErr error) (*Result, error) {
		cancel()
		control.Close()
		writeErr := <-written
		code := 0
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		stdout, stderr, confirmed := out.Finish(code)
		var classified error
		if !confirmed {
			_, classified = classify(runErr, stderr)
			if classified == nil {
				classified = errors.New("execution supervisor did not confirm request cleanup")
			}
			if !errors.Is(writeErr, os.ErrClosed) {
				classified = errors.Join(classified, writeErr)
			}
		}
		if cmd.Process == nil {
			return nil, classified
		}
		return &Result{Stdout: stdout, Stderr: stderr, ExitCode: code}, classified
	}
	handoff := func(code int) (*Result, error) {
		stdout, stderr := out.Snapshot()
		owned, controlOwned = false, false
		go func() {
			defer cleanup()
			_, err := finish(<-done)
			if err != nil {
				if req.Options.SecretSensitive {
					log.Printf("[restricted] event=background_cleanup_failed secret_sensitive=true")
				} else {
					log.Printf("[restricted] background environment ended with error: %v", err)
				}
			}
		}()
		return &Result{Stdout: stdout, Stderr: stderr, ExitCode: code}, nil
	}
	select {
	case code := <-out.Background:
		return handoff(code)
	case runErr := <-done:
		result, err := finish(runErr)
		select {
		case code := <-out.Background:
			if result != nil {
				result.ExitCode = code
			}
			return result, err
		default:
		}
		return result, err
	case <-waitCtx.Done():
		select {
		case code := <-out.Background:
			return handoff(code)
		default:
		}
		select {
		case runErr := <-done:
			return finish(runErr)
		default:
		}
		interruption := waitCtx.Err()
		if cause := context.Cause(waitCtx); !errors.Is(interruption, cause) {
			interruption = errors.Join(interruption, cause)
		}
		// Closing the only endpoint would strand a late FIFO reader. The writer
		// sends cancellation after the complete request without delaying grace.
		close(interrupted)
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		var runErr error
		select {
		case runErr = <-done:
		case <-timer.C:
			cancel()
			runErr = <-done
		}
		result, runErr := finish(runErr)
		if result != nil {
			result.ExitCode = -1
		}
		return result, errors.Join(interruption, runErr)
	}
}

// A single writer keeps cancellation out of the JSON frame. Only the owned
// lifetime ends it; caller cancellation must not affect a background handoff.
func writeSupervisorRequest(ctx context.Context, control io.Writer, payload []byte, interrupted <-chan struct{}) error {
	if n, err := control.Write(payload); err != nil || n != len(payload) {
		if err == nil {
			err = io.ErrShortWrite
		}
		return fmt.Errorf("write supervisor request: %w", err)
	}
	select {
	case <-ctx.Done():
		return nil
	case <-interrupted:
	}
	if n, err := control.Write([]byte{0}); err != nil || n != 1 {
		if err == nil {
			err = io.ErrShortWrite
		}
		return fmt.Errorf("write supervisor cancellation: %w", err)
	}
	<-ctx.Done()
	return nil
}

// commandArgs is the user argv. Staged files are already in dir, so a file
// marker resolves here rather than being restaged by the supervisor.
func commandArgs(req Request, dir string) ([]string, error) {
	if len(req.Args) == 0 {
		return []string{"/bin/sh", filepath.Join(dir, ".agentcomputer", "input.sh")}, nil
	}
	args := make([]string, len(req.Args))
	for i, arg := range req.Args {
		name, ok := strings.CutPrefix(arg, execsupervisor.FileArgument)
		if !ok {
			args[i] = arg
			continue
		}
		if _, staged := req.Files[name]; !staged || name == "" || filepath.Base(name) != name || name == "." || name == ".." {
			return nil, fmt.Errorf("file argument references unstaged file %q", name)
		}
		args[i] = filepath.Join(dir, name)
	}
	if args[0] == "" {
		return nil, errors.New("restricted request requires a command")
	}
	return args, nil
}

func stageSupervisor(path string) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	source, err := os.Open(executable)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0500)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, source)
	return errors.Join(err, target.Close())
}
