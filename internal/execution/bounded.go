package execution

import (
	"context"
	"strings"
	"sync"
	"time"
)

type observation struct {
	mu             sync.Mutex
	lifecycle      *lifecycle
	stdout, stderr *captureState
	started        bool
	final          *message
}

func (o *observation) incomplete(id string, r Resolved, fault string) Result {
	result := baseResult(id, r)
	o.mu.Lock()
	stdout, stderr, started, final := o.stdout, o.stderr, o.started, o.final
	o.mu.Unlock()
	stdoutComplete, stderrComplete := false, false
	if stdout != nil {
		c := stdout.snapshot()
		result.Stdout = strings.ToValidUTF8(string(c.bytes), "\uFFFD")
		result.StdoutTruncated = c.truncated
		stdoutComplete = c.complete
	}
	if stderr != nil {
		c := stderr.snapshot()
		result.Stderr = strings.ToValidUTF8(string(c.bytes), "\uFFFD")
		result.StderrTruncated = c.truncated
		stderrComplete = c.complete
	}
	result.OutputComplete = stdoutComplete && stderrComplete
	if started {
		result.Started = boolPtr(true)
	}
	released, reason := o.lifecycle.facts()
	// A deadline on the service's wait is not proof that the engine or output
	// readers have finished. Preserve facts already seen, never fabricate CLEAN.
	return terminalResult(result, final, released, reason, fault)
}

// Even filesystem fsync, exec startup and kernel Wait can become uninterruptible.
// This outer wait has a finite bound, while the single bounded-capacity worker
// retains its resource log and never starts a workload after cancellation.
func (b *backend) execute(ctx context.Context, shutdown <-chan struct{}, id string, r Resolved, admitted time.Time) (Result, bool, *APIError) {
	managedCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := &lifecycle{request: managedCtx, shutdown: shutdown, deadline: admitted.Add(time.Duration(r.Timeout) * time.Second), finalizingDone: make(chan struct{})}
	finalizingDone := l.finalizingDone
	observation := &observation{lifecycle: l}
	type outcome struct {
		result Result
		clean  bool
		apiErr *APIError
	}
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- outcome{observation.incomplete(id, r, "engine_failure"), false, nil}
			}
		}()
		result, clean, apiErr := b.executeManaged(managedCtx, shutdown, id, r, admitted, observation)
		done <- outcome{result, clean, apiErr}
	}()
	executionTimer := time.NewTimer(time.Until(l.deadline))
	defer executionTimer.Stop()
	startupTimer := time.NewTimer(time.Until(admitted.Add(StartupSeconds * time.Second)))
	defer startupTimer.Stop()
	requestDone := ctx.Done()
	shutdownDone := shutdown
	var cleanupTimer *time.Timer
	var cleanupDone <-chan time.Time
	fault := ""
	defer func() {
		if cleanupTimer != nil {
			cleanupTimer.Stop()
		}
	}()
	beginCleanup := func() {
		if cleanupTimer == nil {
			cleanupTimer = time.NewTimer(CleanupSeconds * time.Second)
			cleanupDone = cleanupTimer.C
		}
	}
	stop := func(reason string) {
		l.cancel(reason)
		l.mu.Lock()
		finalizing := l.finalizing
		l.mu.Unlock()
		if finalizing {
			return
		}
		cancel()
		beginCleanup()
	}
	for {
		select {
		case result := <-done:
			return result.result, result.clean, result.apiErr
		case <-finalizingDone:
			finalizingDone = nil
			executionTimer.Stop()
			startupTimer.Stop()
			beginCleanup()
		case <-requestDone:
			stop("client_disconnected")
			requestDone = nil
		case <-shutdownDone:
			stop("server_shutdown")
			shutdownDone = nil
		case <-executionTimer.C:
			stop("execution_timeout")
		case <-startupTimer.C:
			l.mu.Lock()
			ready, finalizing := l.readyReceived, l.finalizing
			l.mu.Unlock()
			if !ready && !finalizing {
				fault = "startup_timeout"
				stop("setup_failed")
			}
		case <-cleanupDone:
			return observation.incomplete(id, r, fault), false, nil
		}
	}
}
