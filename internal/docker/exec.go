package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"agentcomputer/internal/docker/execsupervisor"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// The published server is a static Linux binary. Re-executing its small helper
// entry point avoids requiring Python, setsid or timeout in arbitrary images.
var supervisorExecutable = openSupervisorExecutable

func openSupervisorExecutable() (*os.File, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	image, err := elf.NewFile(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("container execution requires a static Linux Agent Computer server: %w", err)
	}
	for _, prog := range image.Progs {
		if prog.Type == elf.PT_INTERP {
			f.Close()
			return nil, fmt.Errorf("container execution requires a static server; build with CGO_ENABLED=0")
		}
	}
	return f, nil
}

func (p *ContainerPool) ensureSupervisor(ctx context.Context, id string) (string, error) {
	p.mu.RLock()
	var mc *ManagedContainer
	for _, candidate := range p.containers {
		if candidate.ID == id {
			mc = candidate
			break
		}
	}
	if mc == nil {
		p.mu.RUnlock()
		return "", fmt.Errorf("container %s not found in registry", id)
	}
	path := mc.helperPath
	p.mu.RUnlock()
	if path != "" {
		return path, nil
	}
	release, err := p.lease(ctx, "helper:"+id)
	if err != nil {
		return "", err
	}
	defer release()
	p.mu.RLock()
	path = mc.helperPath
	p.mu.RUnlock()
	if path != "" {
		return path, nil
	}
	f, err := supervisorExecutable()
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, f)
	if err != nil {
		return "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	// A digest-qualified path cannot accidentally execute an older helper after
	// an upgrade. Only install it once per recovered/created environment.
	path = fmt.Sprintf("/tmp/.agentcomputer-exec-%x", hash.Sum(nil)[:16])
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		tw := tar.NewWriter(writer)
		err := tw.WriteHeader(&tar.Header{Name: filepath.Base(path), Mode: 0555, Size: size})
		if err == nil {
			_, err = io.Copy(tw, f)
		}
		err = errors.Join(err, tw.Close())
		_ = writer.CloseWithError(err)
		done <- err
	}()
	err = p.cli.CopyToContainer(ctx, id, filepath.Dir(path), reader, client.CopyToContainerOptions{})
	_ = reader.CloseWithError(err)
	copyErr := <-done
	if err != nil || copyErr != nil {
		return "", fmt.Errorf("install execution supervisor: %w", errors.Join(err, copyErr))
	}
	p.mu.Lock()
	mc.helperPath = path
	p.mu.Unlock()
	return path, nil
}

func (p *ContainerPool) execRequest(ctx context.Context, id string, request execsupervisor.Request) (stdout, stderr string, exitCode int, err error) {
	if err := ctx.Err(); err != nil {
		return "", "", 137, err
	}
	release, err := p.acquireID(ctx, id)
	if err != nil {
		return "", "", 1, err
	}
	return p.execPinned(ctx, id, request, release)
}

// The pin is transferred to the background supervisor until descendants finish.
func (p *ContainerPool) execPinned(ctx context.Context, id string, request execsupervisor.Request, release func()) (stdout, stderr string, exitCode int, err error) {
	ctx, cancel := p.requestContext(ctx)
	transferred := false
	cleanup := func() {
		cancel()
		release()
	}
	defer func() {
		if !transferred {
			cleanup()
		}
	}()
	path, err := p.ensureSupervisor(ctx, id)
	if err != nil {
		return "", "", 1, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(10 * time.Minute)
	}
	request.Deadline = deadline
	request.Token = rand.Text()
	body, err := json.Marshal(request)
	if err != nil {
		return "", "", 1, err
	}
	body = append(body, '\n')
	finishJournal, err := p.beginRequest(id, request.Token)
	if err != nil {
		return "", "", 1, err
	}
	sent := false
	defer func() {
		if !sent {
			if journalErr := finishJournal(); journalErr != nil {
				p.quarantine(id)
				err = errors.Join(err, journalErr)
			}
		}
	}()
	execResp, err := p.cli.ContainerExecCreate(ctx, id, client.ExecCreateOptions{
		Cmd:         []string{path, execsupervisor.Argument},
		AttachStdin: true, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		if errdefs.IsNotFound(err) || errdefs.IsConflict(err) {
			p.quarantine(id)
		}
		return "", "", 1, fmt.Errorf("exec create failed: %w", err)
	}
	attach, err := p.cli.ContainerExecAttach(ctx, execResp.ID, client.ExecAttachOptions{})
	if err != nil {
		// No request was sent, so the helper cannot start a command. Its input
		// handshake expires independently even if Docker did start the exec.
		return "", "", 1, fmt.Errorf("exec attach failed: %w", err)
	}
	output := execsupervisor.NewOutput(request.Token)
	readDone := make(chan error, 1)
	go func() {
		_, copyErr := stdcopy.StdCopy(output.Stdout, output.Stderr, attach.Reader)
		readDone <- copyErr
	}()
	// Writing a large script must also be cancellable. EOF on the control input
	// is the helper's cancellation signal; it never reaches the user command.
	writeDone := make(chan error, 1)
	sent = true
	go func() {
		_, writeErr := io.Copy(attach.Conn, bytes.NewReader(body))
		writeDone <- writeErr
	}()
	var writeErr, copyErr error
	writeFinished, readFinished := false, false
	// Exactly one owner runs finalization: this request, or the lifecycle
	// goroutine after handoff. Neither cancellation nor a snapshot closes attach.
	finish := func(lifetime context.Context) (string, string, int, error) {
		var interruptionErr error
		if writeFinished && writeErr == nil && !readFinished {
			select {
			case copyErr = <-readDone:
				readFinished = true
			case <-lifetime.Done():
			}
		}
		if !readFinished {
			// Completed output wins late cancellation before final inspection.
			select {
			case copyErr = <-readDone:
				readFinished = true
			default:
				interruptionErr = lifetime.Err()
				if cause := context.Cause(lifetime); interruptionErr != nil && !errors.Is(interruptionErr, cause) {
					interruptionErr = errors.Join(interruptionErr, cause)
				}
			}
		}
		if !readFinished || writeErr != nil || copyErr != nil {
			// Half-close first so the supervisor can reap and flush its streams.
			_ = attach.CloseWrite()
			if !readFinished {
				timer := time.NewTimer(cleanupTimeout)
				select {
				case copyErr = <-readDone:
					readFinished = true
				case <-timer.C:
				}
				timer.Stop()
			}
		}
		attach.Close() // also unblocks unfinished payload writes / output reads
		if !writeFinished {
			writeErr = <-writeDone
		}
		if !readFinished {
			copyErr = <-readDone
		}
		inspectCtx, inspectCancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer inspectCancel()
		status, inspectErr := p.waitExec(inspectCtx, execResp.ID)
		out, errOut, confirmed := output.Finish(status)
		var receiptErr error
		if !confirmed {
			receiptErr = errors.New("execution supervisor did not confirm request cleanup")
		} else if inspectErr == nil {
			receiptErr = finishJournal()
		}
		if inspectErr != nil || receiptErr != nil {
			// An exited helper alone is insufficient: OOM/SIGKILL can leave
			// descendants. Refuse reuse, but never interrupt sibling requests.
			p.quarantine(id)
		}
		finishErr := errors.Join(writeErr, copyErr, inspectErr, receiptErr)
		if interruptionErr != nil {
			return out, errOut, 137, errors.Join(interruptionErr, finishErr)
		}
		if finishErr != nil {
			return out, errOut, 1, finishErr
		}
		return out, errOut, status, nil
	}
	select {
	case writeErr = <-writeDone:
		writeFinished = true
	case <-ctx.Done():
	}
	if !writeFinished {
		select {
		case writeErr = <-writeDone:
			writeFinished = true
		default:
		}
	}
	backgroundCode, background := 0, false
	if writeFinished && writeErr == nil {
		select {
		case backgroundCode = <-output.Background:
			background = true
		case copyErr = <-readDone:
			readFinished = true
		case <-ctx.Done():
		}
	}
	// A queued handoff wins even if cancellation won the initial write select.
	if !background {
		select {
		case backgroundCode = <-output.Background:
			background = true
		default:
		}
	}
	if background && p.ctx.Err() == nil {
		if !writeFinished {
			writeErr = <-writeDone
			writeFinished = true
		}
		stdout, stderr = output.Snapshot()
		transferred = true
		// Register before returning the main result to the HTTP handler.
		p.mu.Lock()
		p.backgroundPins++
		p.mu.Unlock()
		go func() {
			defer func() {
				cleanup()
				p.mu.Lock()
				p.backgroundPins--
				p.notifyLocked()
				p.mu.Unlock()
			}()
			if _, _, _, finishErr := finish(p.ctx); finishErr != nil {
				if request.SecretSensitive {
					log.Printf("[pool] event=background_cleanup_failed container=%s secret_sensitive=true", id)
				} else {
					log.Printf("[pool] background execution cleanup %s: %v", id, finishErr)
				}
			}
		}()
		return stdout, stderr, backgroundCode, nil
	}
	return finish(ctx)
}

// DrainBackgroundExecs waits for handed-off executions to finish without
// canceling them. The caller must first stop admitting new executions and
// wait for accepted handlers to return, so none can hand off after this drain.
func (d *DockerRunner) DrainBackgroundExecs(ctx context.Context) error {
	p := d.pool
	for {
		p.mu.RLock()
		idle, changed := p.backgroundPins == 0, p.changed
		p.mu.RUnlock()
		if err := ctx.Err(); idle || err != nil {
			return err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *ContainerPool) waitExec(ctx context.Context, execID string) (int, error) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		inspect, err := p.cli.ContainerExecInspect(ctx, execID)
		if err != nil {
			return 1, fmt.Errorf("exec inspect failed: %w", err)
		}
		if !inspect.Running {
			return inspect.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return 1, fmt.Errorf("exec did not stop: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
