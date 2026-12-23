package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aliyun/AgentComputer/confine/managed"
)

type capture struct {
	bytes               []byte
	truncated, complete bool
}

type captureState struct {
	mu      sync.Mutex
	capture capture
}

func (s *captureState) snapshot() capture {
	s.mu.Lock()
	defer s.mu.Unlock()
	copy := s.capture
	copy.bytes = append([]byte{}, copy.bytes...)
	return copy
}
func drain(reader *os.File, done chan<- capture) { drainInto(reader, &captureState{}, done) }
func drainInto(reader *os.File, state *captureState, done chan<- capture) {
	defer reader.Close()
	buffer := make([]byte, 32768)
	for {
		n, e := reader.Read(buffer)
		state.mu.Lock()
		c := &state.capture
		if n > 0 {
			keep := OutputLimit - len(c.bytes)
			if keep > n {
				keep = n
			}
			c.bytes = append(c.bytes, buffer[:keep]...)
			if keep < n {
				c.truncated = true
			}
		}
		if e != nil {
			c.complete = e == io.EOF
		}
		state.mu.Unlock()
		if e != nil {
			done <- state.snapshot()
			return
		}
	}
}

type controlEvent struct {
	msg message
	err error
}

func readControl(conn net.Conn, id string, events chan<- controlEvent, stop <-chan struct{}) {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), managed.MaxFrameBytes+1)
	for scanner.Scan() {
		m, e := managed.ParseMessage(scanner.Bytes())
		if e == nil {
			if m.ExecutionID != id {
				e = errors.New("control_protocol_invalid")
			}
		}
		select {
		case events <- controlEvent{m, e}:
		case <-stop:
			return
		}
		if e != nil {
			return
		}
	}
	// An AF_UNIX peer that exits with unread heartbeat data resets the stream
	// instead of closing it. That is a transport end, not a malformed frame;
	// facts already authenticated stay valid, and a missing terminal frame
	// still surfaces as owner_lost.
	e := scanner.Err()
	if e == nil || errors.Is(e, syscall.ECONNRESET) {
		e = io.EOF
	}
	select {
	case events <- controlEvent{err: e}:
	case <-stop:
	}
}
func sendControl(conn net.Conn, id, kind, reason string) error {
	m := message{Type: kind, ProtocolVersion: 1, ExecutionID: id, TerminationReason: reason}
	data, e := json.Marshal(m)
	if e != nil {
		return e
	}
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	frame := append(data, '\n')
	n, e := conn.Write(frame)
	if e == nil && n != len(frame) {
		e = io.ErrShortWrite
	}
	return e
}

// The execution mutex is the sole start/cancel/natural-finish arbiter. Context
// cancellation is checked while holding it, not just before acquiring it.
type lifecycle struct {
	mu                        sync.Mutex
	request                   context.Context
	shutdown                  <-chan struct{}
	deadline                  time.Time
	startReleased, finalizing bool
	readyReceived             bool
	finalizingDone            chan struct{}
	reason                    string
}

func (l *lifecycle) cancel(reason string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.finalizing || l.reason != "" {
		return false
	}
	l.reason = reason
	return true
}
func (l *lifecycle) start(send func() error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reason != "" || l.finalizing {
		return errors.New("start cancelled")
	}
	select {
	case <-l.shutdown:
		l.reason = "server_shutdown"
		return errors.New("start cancelled")
	default:
	}
	if l.request.Err() != nil {
		l.reason = "client_disconnected"
		return errors.New("start cancelled")
	}
	if !time.Now().Before(l.deadline) {
		l.reason = "execution_timeout"
		return errors.New("start cancelled")
	}
	// Mark uncertainty before writing: partial writes can release the remote gate.
	l.startReleased = true
	return send()
}
func (l *lifecycle) finish(m message) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reason == "" {
		l.reason = m.TerminationReason
	}
	if !l.finalizing && l.finalizingDone != nil {
		close(l.finalizingDone)
	}
	l.finalizing = true
}
func (l *lifecycle) facts() (bool, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.startReleased, l.reason
}

type ownerStarted struct {
	cmd      *exec.Cmd
	pidfd    *os.File
	identity processIdentity
	err      error
}

// Start and Wait run on the same locked Linux thread. Pdeathsig is tied to that
// thread's lifetime; releasing it immediately after Start would be incorrect.
func launchOwner(cmd *exec.Cmd, started chan<- ownerStarted, waited chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if e := cmd.Start(); e != nil {
		started <- ownerStarted{err: e}
		waited <- e
		return
	}
	handle, e := openPIDHandle(cmd.Process.Pid)
	info, infoErr := processInfo(cmd.Process.Pid)
	if e == nil {
		e = infoErr
	}
	started <- ownerStarted{cmd: cmd, pidfd: handle, identity: info, err: e}
	waited <- cmd.Wait()
}

type backend struct {
	binary, bwrap string
	journal       *journal
}

func baseResult(id string, r Resolved) Result {
	return Result{APIVersion: 2, ExecutionID: id, Kind: r.Kind, Language: r.Language, Backend: Backend, Status: "setup_error", Started: boolPtr(false), TerminationReason: "setup_failed", EffectiveSpec: r.EffectiveSpec, DefaultsRevision: r.DefaultsRevision, ExecutionTimeout: r.Timeout}
}

func (b *backend) executeManaged(ctx context.Context, shutdown <-chan struct{}, id string, r Resolved, admitted time.Time, observation *observation) (result Result, clean bool, apiErr *APIError) {
	result = baseResult(id, r)
	l := observation.lifecycle
	a, e := b.journal.allocate(id)
	if e != nil {
		if errors.Is(e, errAllocationRejected) {
			return Result{}, true, reject(429, "execution_capacity_exceeded", "")
		}
		result.OutputComplete = true
		result.ErrorCode = stringPtr("cleanup_incomplete")
		result.Status = "runtime_error"
		result.TerminationReason = "engine_failure"
		return result, false, nil
	}
	defer a.root.Close()
	// Directory cleanup is independently bounded, and a timeout retains ownership
	// and capacity. At most one blocked worker per quarantined admission can exist.
	registrationHealthy := true
	finishDirectories := func(ownerClean bool, deadline time.Time) bool {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		done := make(chan error, 1)
		go func() {
			var err error
			if ownerClean && registrationHealthy {
				err = b.journal.markClean(a)
				if err == nil {
					err = b.journal.clean(a, deadline)
				}
			} else {
				err = errors.New("owner cleanup unconfirmed")
			}
			if err != nil {
				b.journal.quarantine(a)
			}
			done <- err
		}()
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case err := <-done:
			return err == nil
		case <-timer.C:
			return false
		}
	}
	early := func(code string) (Result, bool, *APIError) {
		_, reason := l.facts()
		if reason == "" {
			reason = result.TerminationReason
		}
		result.OutputComplete = true
		result.CleanupComplete = finishDirectories(true, time.Now().Add(CleanupSeconds*time.Second))
		final := &message{Started: boolPtr(false), TerminationReason: reason, ErrorCode: stringPtr(code)}
		result = terminalResult(result, final, false, reason, "")
		return result, result.CleanupComplete, nil
	}
	if !time.Now().Before(l.deadline) {
		result.Status = "timeout"
		result.TerminationReason = "execution_timeout"
		return early("execution_timeout")
	}
	select {
	case <-shutdown:
		result.Status = "cancelled"
		result.TerminationReason = "server_shutdown"
		return early("server_shutdown")
	default:
	}
	if ctx.Err() != nil {
		result.Status = "cancelled"
		result.TerminationReason = "client_disconnected"
		return early("client_disconnected")
	}
	filename := "source" + r.Extension
	if e = writePrivate(a.root, "staging/"+filename, []byte(r.Source)); e != nil {
		return early("source_staging_failed")
	}
	cwd := r.CWD
	if cwd == "" {
		cwd = "/workspace"
	}
	effectiveJSON, e := json.Marshal(r.EffectiveSpec)
	if e != nil {
		return early("managed_spec_invalid")
	}
	effective, e := managed.ParseEffectiveSpec(effectiveJSON)
	if e != nil {
		return early("managed_spec_invalid")
	}
	spec := ownerSpec{ProtocolVersion: 1, ExecutionID: id, Backend: Backend, EffectiveSpec: effective, Workdir: a.workdir, StagingDir: a.staging, ControlDir: a.control, BwrapPath: b.bwrap, ExecutionTimeoutMillis: time.Until(l.deadline).Milliseconds(), Workload: workload{Argv: append(append([]string{}, r.Argv...), "/.confine/staging/"+filename), Cwd: cwd, Env: r.Env}, WorkdirFD: 4, StagingFD: 5, ControlDirFD: 6, StateDir: b.journal.statePath, RuntimeDir: b.journal.runtimePath, StateDirFD: 7, RuntimeDirFD: 8}
	data, e := json.Marshal(spec)
	if e != nil {
		return early("managed_spec_invalid")
	}
	if _, e = managed.ParseSpec(data); e != nil {
		return early("managed_spec_invalid")
	}
	if e = writePrivate(a.root, "control/spec.json", data); e != nil {
		return early("resource_registration_failed")
	}
	conn, ownerFD, e := socketPair()
	if e != nil {
		return early("control_setup_failed")
	}
	defer conn.Close()
	defer ownerFD.Close()
	dirs := []*os.File{}
	defer func() {
		for _, f := range dirs {
			f.Close()
		}
	}()
	for _, name := range []string{"workdir", "staging", "control"} {
		f, e := a.root.Open(name)
		if e != nil {
			return early("directory_identity_changed")
		}
		info, e := f.Stat()
		actual, _ := fileIdentity(info)
		if e != nil || actual != a.record.Directories[name] {
			f.Close()
			return early("directory_identity_changed")
		}
		dirs = append(dirs, f)
	}
	// Open the journal's fixed roots, not their mutable host paths. The owner
	// compares these inherited identities with the canonical guard paths.
	for _, root := range []*os.Root{b.journal.state, b.journal.runtime} {
		f, e := root.Open(".")
		if e != nil {
			return early("directory_identity_changed")
		}
		dirs = append(dirs, f)
	}
	stdoutR, stdoutW, e := os.Pipe()
	if e != nil {
		return early("output_setup_failed")
	}
	defer stdoutR.Close()
	defer stdoutW.Close()
	stderrR, stderrW, e := os.Pipe()
	if e != nil {
		return early("output_setup_failed")
	}
	defer stderrR.Close()
	defer stderrW.Close()
	cmd := exec.Command(b.binary, "--managed-spec", "@/proc/self/fd/6/spec.json", "--control-fd", "3")
	cmd.Env = engineEnv()
	cmd.ExtraFiles = append([]*os.File{ownerFD}, dirs...)
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	configureOwner(cmd)
	if e = b.journal.launchIntent(a); e != nil {
		return early("resource_registration_failed")
	}
	started := make(chan ownerStarted, 1)
	waited := make(chan error, 1)
	go launchOwner(cmd, started, waited)
	owner := <-started
	ownerFD.Close()
	stdoutW.Close()
	stderrW.Close()
	if owner.cmd == nil {
		return early("owner_start_failed")
	}
	if owner.pidfd != nil {
		defer owner.pidfd.Close()
	}
	stdoutDone := make(chan capture, 1)
	stderrDone := make(chan capture, 1)
	stdoutState, stderrState := &captureState{}, &captureState{}
	observation.mu.Lock()
	observation.stdout = stdoutState
	observation.stderr = stderrState
	observation.mu.Unlock()
	go drainInto(stdoutR, stdoutState, stdoutDone)
	go drainInto(stderrR, stderrState, stderrDone)
	if owner.err == nil {
		owner.err = b.journal.owner(a, owner.identity)
	}
	events := make(chan controlEvent, 16)
	stopRead := make(chan struct{})
	defer close(stopRead)
	go readControl(conn, id, events, stopRead)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	startupDeadline := admitted.Add(StartupSeconds * time.Second)
	if startupDeadline.After(l.deadline) {
		startupDeadline = l.deadline
	}
	executionTimer := time.NewTimer(time.Until(l.deadline))
	defer executionTimer.Stop()
	startupTimer := time.NewTimer(time.Until(startupDeadline))
	defer startupTimer.Stop()
	requestDone := ctx.Done()
	shutdownDone := shutdown
	var final, exited *message
	var fault string
	var ready, ownerWait, controlEOF, stdoutEOF, stderrEOF bool
	var out, errout capture
	var cleanupDeadline time.Time
	var cleanupTimer *time.Timer
	var cleanupDone <-chan time.Time
	var killAt time.Time
	var killed bool
	lastHeartbeat := time.Now()
	beginCleanup := func() {
		if !cleanupDeadline.IsZero() {
			return
		}
		cleanupDeadline = time.Now().Add(CleanupSeconds * time.Second)
		cleanupTimer = time.NewTimer(time.Until(cleanupDeadline))
		cleanupDone = cleanupTimer.C
		killAt = time.Now().Add(6 * time.Second)
	}
	cancelSent := false
	cancel := func(reason string) {
		l.cancel(reason)
		l.mu.Lock()
		finalizing, accepted := l.finalizing, l.reason
		l.mu.Unlock()
		if finalizing {
			return
		}
		beginCleanup()
		if cancelSent {
			return
		}
		cancelSent = true
		if accepted != "execution_timeout" && accepted != "client_disconnected" && accepted != "server_shutdown" {
			accepted = "server_shutdown"
		}
		if e := sendControl(conn, id, "cancel", accepted); e != nil && fault == "" {
			fault = "control_protocol_invalid"
		}
	}
	abort := func(code, reason string) {
		if fault == "" {
			fault = code
		}
		// A fault closes the same gate as request cancellation before any later
		// READY can release a workload. Still attempt cooperative cleanup first.
		cancel(reason)
		beginCleanup()
	}
	if owner.err != nil {
		registrationHealthy = false
		abort("resource_registration_failed", "engine_failure")
	}
	defer func() {
		if cleanupTimer != nil {
			cleanupTimer.Stop()
		}
	}()
loop:
	for {
		if final != nil && ownerWait && controlEOF && stdoutEOF && stderrEOF {
			break
		}
		select {
		case event := <-events:
			if event.err != nil {
				if event.err == io.EOF {
					controlEOF = true
					if final == nil {
						abort("owner_lost", "engine_failure")
					}
				} else {
					abort("control_protocol_invalid", "engine_failure")
				}
				beginCleanup()
				events = nil
				continue
			}
			lastHeartbeat = time.Now()
			m := event.msg
			switch m.Type {
			case "heartbeat":
			case "ready":
				if ready || final != nil {
					abort("control_protocol_invalid", "engine_failure")
					continue
				}
				ready = true
				l.mu.Lock()
				l.readyReceived = true
				l.mu.Unlock()
				if e := l.start(func() error { return sendControl(conn, id, "start", "") }); e != nil {
					_, reason := l.facts()
					if reason != "" {
						cancel(reason)
					} else {
						abort("control_protocol_invalid", "engine_failure")
					}
				}
			case "started":
				released, _ := l.facts()
				if !released || result.Started != nil && *result.Started {
					abort("control_protocol_invalid", "engine_failure")
				} else {
					result.Started = boolPtr(true)
					observation.mu.Lock()
					observation.started = true
					observation.mu.Unlock()
				}
			case "exited":
				if exited != nil || final != nil || result.Started == nil || !*result.Started {
					abort("control_protocol_invalid", "engine_failure")
					continue
				}
				exited = &m
				result.ExitCode = m.ExitCode
				l.finish(m)
				executionTimer.Stop()
				startupTimer.Stop()
				observation.mu.Lock()
				observation.final = &m
				observation.mu.Unlock()
				beginCleanup()
			case "finished":
				if final != nil {
					abort("control_protocol_invalid", "engine_failure")
					continue
				}
				released, _ := l.facts()
				if (!released && m.Started != nil && *m.Started) || (m.TerminationReason == "setup_failed" && (m.Started == nil || *m.Started)) || (m.ExitCode != nil && exited == nil) || (result.Started != nil && *result.Started && (m.Started == nil || !*m.Started)) {
					abort("control_protocol_invalid", "engine_failure")
					continue
				}
				if exited != nil && (m.ExitCode == nil || *m.ExitCode != *exited.ExitCode || m.TerminationReason != exited.TerminationReason) {
					abort("control_protocol_invalid", "engine_failure")
					continue
				}
				final = &m
				l.finish(m)
				observation.mu.Lock()
				observation.final = &m
				observation.mu.Unlock()
				beginCleanup()
			default:
				abort("control_protocol_invalid", "engine_failure")
			}
		case <-waited:
			ownerWait = true
			waited = nil
			if final == nil {
				beginCleanup()
			}
		case out = <-stdoutDone:
			stdoutEOF = true
			stdoutDone = nil
		case errout = <-stderrDone:
			stderrEOF = true
			stderrDone = nil
		case <-requestDone:
			cancel("client_disconnected")
			requestDone = nil
		case <-shutdownDone:
			cancel("server_shutdown")
			shutdownDone = nil
		case <-executionTimer.C:
			cancel("execution_timeout")
		case <-startupTimer.C:
			if !ready && final == nil {
				if !time.Now().Before(l.deadline) {
					cancel("execution_timeout")
				} else {
					abort("startup_timeout", "setup_failed")
				}
			}
		case <-ticker.C:
			if final == nil && !controlEOF {
				if e := sendControl(conn, id, "heartbeat", ""); e != nil && fault == "" {
					abort("control_protocol_invalid", "engine_failure")
				}
				if time.Since(lastHeartbeat) >= 5*time.Second && fault == "" {
					abort("owner_lost", "engine_failure")
				}
			}
			if !cleanupDeadline.IsZero() && !killed && time.Now().After(killAt) && !ownerWait {
				_ = killPIDHandle(owner.pidfd)
				killed = true
			}
		case <-cleanupDone:
			break loop
		}
	}
	if cleanupDeadline.IsZero() {
		beginCleanup()
	}
	if !ownerWait {
		_ = killPIDHandle(owner.pidfd)
	}
	conn.Close()
	stdoutR.Close()
	stderrR.Close()
	// Drain completion is trustworthy only if independently observed EOF, never
	// inferred from owner exit or from a reader we forcibly closed ourselves.
	if !stdoutEOF {
		out = stdoutState.snapshot()
	}
	if !stderrEOF {
		errout = stderrState.snapshot()
	}
	result.Stdout = strings.ToValidUTF8(string(out.bytes), "\uFFFD")
	result.Stderr = strings.ToValidUTF8(string(errout.bytes), "\uFFFD")
	result.StdoutTruncated = out.truncated
	result.StderrTruncated = errout.truncated
	result.OutputComplete = stdoutEOF && stderrEOF && out.complete && errout.complete
	released, reason := l.facts()
	ownerClean := final != nil && final.CleanupComplete && ownerWait && controlEOF
	result.CleanupComplete = finishDirectories(ownerClean, cleanupDeadline)
	result = terminalResult(result, final, released, reason, fault)
	return result, result.CleanupComplete, nil
}
