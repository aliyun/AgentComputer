//go:build linux

package process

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
	"sync"
	"syscall"
	"time"

	"agentcomputer/internal/docker/execsupervisor"
)

// The original CommandContext remains responsible for cancellation. Reusing it
// also preserves Start errors (including an already canceled context), Dir and
// Env, without trying to recover its private context or putting source in argv.
func runWithCleanup(cmd *exec.Cmd, cleanup func(), sensitive bool) error {
	owned := true
	var files []*os.File
	defer func() {
		if owned {
			for _, f := range files {
				f.Close()
			}
			if cleanup != nil {
				cleanup()
			}
		}
	}()
	if cmd.Err != nil {
		return cmd.Err
	}
	if cmd.Process != nil {
		return errors.New("exec: already started")
	}
	if cmd.Stdin != nil {
		return errors.New("local execution supervisor requires nil command stdin")
	}
	// Keep common executable lookup/permission failures as non-exit errors. The
	// helper cannot distinguish a failed Start from a command deliberately exiting
	// with its internal-error status. This is a preflight, not a fallback to exec.
	path := cmd.Path
	if path == "" {
		return errors.New("exec: no command")
	}
	if !filepath.IsAbs(path) {
		var err error
		path, err = filepath.Abs(filepath.Join(cmd.Dir, path))
		if err != nil {
			return err
		}
	}
	if _, err := exec.LookPath(path); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate execution supervisor: %w", err)
	}
	token := rand.Text()
	args := []string{cmd.Path}
	if len(cmd.Args) > 1 {
		args = append(args, cmd.Args[1:]...)
	}
	// The target receives exactly cmd.Environ(), variables the caller excluded
	// included; the helper keeps only this trusted process's environment, so
	// request variables such as LD_PRELOAD or GODEBUG never reach it.
	targetEnv := cmd.Environ()
	workingDir := ""
	if cmd.Dir != "" {
		// Resolve once against this process. The helper itself starts in cmd.Dir,
		// so a relative path handed on would be resolved a second time there.
		if workingDir, err = filepath.Abs(cmd.Dir); err != nil {
			return err
		}
	}
	payload, err := json.Marshal(execsupervisor.Request{
		Args: args, Env: targetEnv, EnvMode: execsupervisor.EnvReplace, Token: token,
		WorkingDir: workingDir, SecretSensitive: sensitive,
		Deadline: time.Now().Add(100 * 365 * 24 * time.Hour),
	})
	if err != nil {
		return err
	}
	pipe := func() (*os.File, *os.File, error) {
		r, w, err := os.Pipe()
		if err == nil {
			files = append(files, r, w)
		}
		return r, w, err
	}
	inputR, inputW, err := pipe()
	if err != nil {
		return err
	}
	stdoutR, stdoutW, err := pipe()
	if err != nil {
		return err
	}
	stderrR, stderrW, err := pipe()
	if err != nil {
		return err
	}
	stdout, stderr := cmd.Stdout, cmd.Stderr
	out := execsupervisor.NewOutput(token)
	life := &supervisorLifetime{cmd: cmd, control: inputW, output: out, main: make(chan int, 1)}
	attr := syscall.SysProcAttr{}
	if cmd.SysProcAttr != nil {
		attr = *cmd.SysProcAttr
	}
	attr.Setpgid, attr.Pgid = true, 0
	cmd.SysProcAttr = &attr
	// cmd.Dir stays: a bad directory still fails the helper's Start as before.
	cmd.Path, cmd.Args, cmd.Env = executable, []string{executable, execsupervisor.Argument}, os.Environ()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inputR, stdoutW, stderrW
	cmd.Cancel = life.cancel
	// watchCtx arms an unconditional kill for nonzero WaitDelay, even when
	// Cancel returns ErrProcessDone after handoff. Only our explicit fallback
	// may kill the helper; all three streams are files, not os/exec copiers.
	cmd.WaitDelay = 0
	if err := cmd.Start(); err != nil {
		life.finish()
		return err
	}
	inputR.Close()
	stdoutW.Close()
	stderrW.Close()
	owned = false

	var readers sync.WaitGroup
	readers.Add(2)
	for _, stream := range []struct {
		reader *os.File
		writer io.Writer
	}{{stdoutR, out.Stdout}, {stderrR, out.Stderr}} {
		go func(reader *os.File, writer io.Writer) {
			defer readers.Done()
			defer reader.Close()
			_, _ = io.Copy(checkpointWriter{writer: writer, life: life}, reader)
		}(stream.reader, stream.writer)
	}
	readDone := make(chan struct{})
	go func() {
		readers.Wait()
		close(readDone)
	}()
	written := make(chan error, 1)
	go func() {
		_, err := inputW.Write(append(payload, '\n'))
		written <- err
	}()
	type result struct {
		stdout, stderr string
		err            error
	}
	done := make(chan result, 1)
	go func() {
		runErr := cmd.Wait()
		life.finish()
		inputW.Close()
		writeErr := <-written
		// A crashed helper may leave inherited output descriptors open. Bound
		// only this post-exit drain, never a live background helper's lifetime.
		drain := time.NewTimer(2 * time.Second)
		select {
		case <-readDone:
		case <-drain.C:
			stdoutR.Close()
			stderrR.Close()
			<-readDone
		}
		drain.Stop()
		code := -1
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		stdout, stderr, confirmed := out.Finish(code)
		if confirmed {
			if cleanup != nil {
				cleanup()
			}
		} else {
			// Unexpected helper death is not proof that detached descendants are
			// gone. Retain staged source rather than deleting files still in use.
			runErr = fmt.Errorf("execution supervisor did not confirm cleanup (wait: %v; request: %v)", runErr, writeErr)
			if sensitive {
				log.Printf("[process] event=cleanup_unconfirmed secret_sensitive=true; temporary source retained if present")
			} else {
				log.Printf("[process] %v; temporary source retained if present", runErr)
			}
		}
		life.mu.Lock()
		if life.canceled {
			runErr = errors.Join(context.Canceled, runErr)
		}
		life.mu.Unlock()
		done <- result{stdout, stderr, runErr}
	}()
	select {
	case code := <-life.main:
		outText, errText := out.Snapshot()
		err := copyOutput(stdout, stderr, outText, errText)
		if code != 0 {
			return mainExitError(code)
		}
		return err
	case result := <-done:
		err := copyOutput(stdout, stderr, result.stdout, result.stderr)
		if result.err != nil {
			return result.err
		}
		return err
	}
}

// Only the foreground caller writes to the original destinations. Background
// drainers retain bounded prefixes, never the caller's buffers or file writers.
func copyOutput(stdout, stderr io.Writer, outText, errText string) error {
	var result error
	for _, stream := range []struct {
		writer io.Writer
		text   string
	}{{stdout, outText}, {stderr, errText}} {
		if stream.writer == nil {
			continue
		}
		n, err := io.WriteString(stream.writer, stream.text)
		if err == nil && n != len(stream.text) {
			err = io.ErrShortWrite
		}
		result = errors.Join(result, err)
	}
	return result
}

type mainExitError int

func (e mainExitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e mainExitError) ExitCode() int { return int(e) }

type supervisorLifetime struct {
	mu                          sync.Mutex
	cmd                         *exec.Cmd
	control                     *os.File
	output                      *execsupervisor.Output
	main                        chan int
	handedOff, canceled, reaped bool
	fallback                    *time.Timer
}

// Called with mu held, including by Cancel: a checkpoint already parsed by a
// drainer wins over cancellation even if that drainer has not been scheduled to
// publish it yet. Once cancellation wins, no subsequent receipt permits handoff.
func (l *supervisorLifetime) observeMain() {
	select {
	case code := <-l.output.Background:
		if !l.canceled && !l.reaped {
			l.handedOff = true
			l.main <- code
		}
	default:
	}
}

func (l *supervisorLifetime) cancel() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.observeMain()
	if l.handedOff || l.reaped {
		return os.ErrProcessDone
	}
	if !l.canceled {
		l.canceled = true
		l.control.Close() // Cooperative subreaper cleanup, including adopted children.
		l.fallback = time.AfterFunc(2*time.Second, func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.reaped || errors.Is(l.cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
				return
			}
			killDescendants(l.cmd.Process.Pid)
			_ = syscall.Kill(-l.cmd.Process.Pid, syscall.SIGKILL)
		})
	}
	return nil
}

func (l *supervisorLifetime) finish() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reaped = true
	if l.fallback != nil {
		l.fallback.Stop()
	}
}

type checkpointWriter struct {
	writer io.Writer
	life   *supervisorLifetime
}

func (w checkpointWriter) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	w.life.mu.Lock()
	w.life.observeMain()
	w.life.mu.Unlock()
	return n, err
}
