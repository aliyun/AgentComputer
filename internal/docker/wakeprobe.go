package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const (
	defaultHealthTimeout    = 30 * time.Second
	healthProbeOutputLimit  = 4096
	wakeProbeOutputFallback = "no output"
)

// Tests shorten the budget for persistent failures.
var wakeProbeBudget = 30 * time.Second

// Docker marks a paused container unhealthy and only probes again after the
// next interval, so a woken computer is checked by running its probe directly.
type wakeHealthError struct {
	id, detail string
	elapsed    time.Duration
}

func (e *wakeHealthError) Error() string {
	return fmt.Sprintf("computer %s failed its health check for %s after waking: %s. The environment is kept for inspection. "+
		"Destroy it from the admin console; the next execution will create a new computer. "+
		"Files outside the mounted workspace will be lost.", e.id, e.elapsed.Round(time.Second), e.detail)
}

func lastHealthProbe(info container.InspectResponse) time.Time {
	var last time.Time
	if info.State == nil || info.State.Health == nil {
		return last
	}
	for _, result := range info.State.Health.Log {
		if result != nil && result.End.After(last) {
			last = result.End
		}
	}
	return last
}

func healthProbeCommand(config *container.Config) ([]string, time.Duration, error) {
	if config == nil || config.Healthcheck == nil || len(config.Healthcheck.Test) < 2 {
		return nil, 0, errors.New("computer image has no Docker health check")
	}
	check := config.Healthcheck
	timeout := check.Timeout
	if timeout <= 0 {
		timeout = defaultHealthTimeout
	}
	switch check.Test[0] {
	case "CMD":
		return check.Test[1:], timeout, nil
	case "CMD-SHELL":
		return []string{"/bin/sh", "-c", strings.Join(check.Test[1:], " ")}, timeout, nil
	}
	return nil, 0, fmt.Errorf("computer health check type %q cannot be probed", check.Test[0])
}

func (p *ContainerPool) probeAfterWake(ctx context.Context, mc *ManagedContainer, info container.InspectResponse) error {
	cmd, timeout, err := healthProbeCommand(info.Config)
	if err != nil {
		return err
	}
	budget, cancel := context.WithTimeout(ctx, wakeProbeBudget)
	defer cancel()
	began := time.Now()
	for {
		probeCtx, probeCancel := context.WithTimeout(budget, timeout)
		detail, err := p.runHealthProbe(probeCtx, mc.ID, cmd)
		probeCancel()
		if err == nil {
			p.mu.Lock()
			if mc.wake != nil {
				mc.wake.verified = true
			}
			p.mu.Unlock()
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if budget.Err() != nil {
			return &wakeHealthError{id: mc.ID, detail: detail, elapsed: time.Since(began)}
		}
		inspectCtx, inspectCancel := context.WithTimeout(budget, cleanupTimeout)
		_, state, inspectErr := p.inspectContainer(inspectCtx, mc.ID)
		inspectCancel()
		if inspectErr == nil && state != "running" {
			return fmt.Errorf("container stopped running while checking health after wake (%s)", state)
		}
		timer := time.NewTimer(computerReadyPoll)
		select {
		case <-budget.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &wakeHealthError{id: mc.ID, detail: detail, elapsed: time.Since(began)}
		case <-timer.C:
		}
	}
}

// runHealthProbe returns a printable failure detail with any error.
func (p *ContainerPool) runHealthProbe(ctx context.Context, id string, cmd []string) (string, error) {
	created, err := p.cli.ContainerExecCreate(ctx, id, client.ExecCreateOptions{Cmd: cmd, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return err.Error(), err
	}
	attach, err := p.cli.ContainerExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return err.Error(), err
	}
	output := &cappedOutput{limit: healthProbeOutputLimit}
	done := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(output, output, attach.Reader)
		done <- err
	}()
	select {
	case err = <-done:
		attach.Close()
	case <-ctx.Done():
		attach.Close()
		<-done
		return probeDetail("probe timed out", output), ctx.Err()
	}
	if err != nil {
		return probeDetail("reading output failed: "+err.Error(), output), err
	}
	inspectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	code, err := p.waitExec(inspectCtx, created.ID)
	if err != nil {
		return probeDetail(err.Error(), output), err
	}
	if code != 0 {
		return probeDetail(fmt.Sprintf("exit code %d", code), output), fmt.Errorf("health probe exited with %d", code)
	}
	return "", nil
}

func probeDetail(reason string, output *cappedOutput) string {
	text := strings.TrimSpace(output.String())
	if text == "" {
		text = wakeProbeOutputFallback
	}
	return fmt.Sprintf("%s (%s)", reason, text)
}

type cappedOutput struct {
	bytes.Buffer
	limit int
}

func (o *cappedOutput) Write(data []byte) (int, error) {
	if room := o.limit - o.Len(); room > 0 {
		o.Buffer.Write(data[:min(room, len(data))])
	}
	return len(data), nil
}
