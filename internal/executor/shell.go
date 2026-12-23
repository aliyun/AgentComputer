package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/restricted/process"
)

const (
	MaxShellOutputLength = 30000
	DefaultShellTimeout  = 2 * time.Minute
	MaxShellTimeout      = 10 * time.Minute
)

// ShellExecutor runs a command in a container, in a confine isolation, or on the
// host. As with CodeExecutor, the choice and everything it depends on are
// settled at construction; the configuration is not kept, so nothing here can
// drift from the runner it was built against.
type ShellExecutor struct {
	runner          docker.ContainerRunner
	restricted      *restricted.Runner
	image           string
	volumes         []docker.VolumeMount
	opts            *docker.RunOptions
	secretsResolver SecretsResolver
}

func NewShellExecutor(cfg *config.Config, runner docker.ContainerRunner, restrictedRunner *restricted.Runner) (*ShellExecutor, error) {
	e := &ShellExecutor{}

	switch {
	case cfg.IsLocalRestrictedMode():
		// Dependency fallback is resolved once at startup, before construction.
		// Executors must never silently replace a missing isolation runner.
		if restrictedRunner == nil {
			return nil, fmt.Errorf("local-restricted mode requires a confine runner")
		}
		e.restricted = restrictedRunner
		log.Printf("[shell] using local-restricted mode via %s", restrictedRunner.BinaryPath())

	case cfg.IsDockerMode():
		if runner == nil {
			return nil, fmt.Errorf("docker mode requires a container runner")
		}

		dockerCfg := cfg.DockerExecution
		ports, err := docker.ParsePortMappings(dockerCfg.Ports)
		if err != nil {
			return nil, err
		}
		log.Printf("[shell] using shared computer image %q", dockerCfg.Image)

		e.runner = runner
		e.image = dockerCfg.Image
		e.opts = &docker.RunOptions{
			Memory: dockerCfg.Memory, CPUs: dockerCfg.CPUs, Network: dockerCfg.Network,
			WorkingDir: dockerCfg.WorkingDir, Env: cloneEnv(dockerCfg.Env), Ports: ports,
		}
		for _, v := range dockerCfg.Volumes {
			e.volumes = append(e.volumes, docker.VolumeMount{
				HostPath:      v.HostPath,
				ContainerPath: v.ContainerPath,
				ReadOnly:      v.ReadOnly,
			})
		}

	default:
		log.Printf("[shell] using local mode")
	}

	return e, nil
}

func cloneEnv(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	copy := make(map[string]string, len(values))
	for key, value := range values {
		copy[key] = value
	}
	return copy
}

func (e *ShellExecutor) IsDocker() bool {
	return e.runner != nil
}

// IsRestricted reports whether commands go through the confine isolation.
func (e *ShellExecutor) IsRestricted() bool {
	return e.restricted != nil
}

func (e *ShellExecutor) Run(ctx context.Context, command string, timeout time.Duration) (*ExecResult, error) {
	return e.RunWithOptions(ctx, command, timeout, execopts.Options{})
}

// RunWithOptions runs command with the caller's working directory and
// environment overrides applied to the command alone. Invalid options return
// an *execopts.InvalidArgumentError before anything runs; a directory that
// cannot be entered is a failed run with a nonzero exit code, never a run in
// another directory.
func (e *ShellExecutor) RunWithOptions(ctx context.Context, command string, timeout time.Duration, options execopts.Options) (*ExecResult, error) {
	options, err := resolveOptions(ctx, e.secretsResolver, options, execopts.Shell)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = DefaultShellTimeout
	}
	if timeout > MaxShellTimeout {
		timeout = MaxShellTimeout
	}

	cmdCtx := ctx
	// The restricted runner owns the foreground timeout and background handoff.
	if e.restricted == nil {
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeoutCause(ctx, timeout, errExecutionTimeout)
		defer cancel()
	}

	var result *ExecResult
	var runErr error
	operation := "command"
	switch {
	case e.restricted != nil:
		operation = "command in confine isolation"
		result, runErr = e.runRestricted(cmdCtx, command, timeout, options)
	case e.runner != nil:
		operation = "command in container"
		result, runErr = e.runDocker(cmdCtx, command, options)
	default:
		result, runErr = e.runLocal(cmdCtx, command, options)
	}
	if runErr != nil {
		result.Stderr, result.ExitCode = executionFailure(runErr, timeout, operation, result.Stderr)
	}
	result.Stdout = truncateOutput(result.Stdout, MaxShellOutputLength)
	result.Stderr = truncateOutput(result.Stderr, MaxShellOutputLength)
	return result, nil
}

func (e *ShellExecutor) runLocal(ctx context.Context, command string, options execopts.Options) (*ExecResult, error) {
	var stdoutBuf, stderrBuf bytes.Buffer
	// bash is resolved here, from this process's PATH, never the request's.
	cmd := exec.CommandContext(ctx, "bash", "-c", command)
	applyLocalOptions(cmd, nil, options)
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	execErr := process.RunSensitive(cmd, nil, options.SecretSensitive)

	result := &ExecResult{
		Stdout: stdoutBuf.String(),
		Stderr: stderrBuf.String(),
	}

	if isCancellation(execErr) {
		if cause := context.Cause(ctx); cause != nil && !errors.Is(execErr, cause) {
			execErr = errors.Join(execErr, cause)
		}
		return result, execErr
	}
	if execErr != nil {
		var exitErr interface{ ExitCode() int }
		if errors.As(execErr, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		} else {
			return result, execErr
		}
	}
	return result, nil
}

func (e *ShellExecutor) runRestricted(ctx context.Context, command string, timeout time.Duration, options execopts.Options) (*ExecResult, error) {
	res, runErr := e.restricted.Run(ctx, restricted.Request{
		Script:  command,
		Timeout: timeout,
		Options: options,
	})
	result := &ExecResult{}
	if res != nil {
		result.Stdout, result.Stderr, result.ExitCode = res.Stdout, res.Stderr, res.ExitCode
	}
	return result, runErr
}

func (e *ShellExecutor) runDocker(ctx context.Context, command string, options execopts.Options) (*ExecResult, error) {
	stdout, stderr, exitCode, runErr := e.runner.RunBashCommand(ctx, e.image, command, e.volumes, e.opts, options)
	return &ExecResult{
		Stdout:   stdout,
		Stderr:   stderr,
		ExitCode: exitCode,
	}, runErr
}

// applyLocalOptions sets a host command's directory and environment. base is
// the environment the command would otherwise get (nil meaning this
// process's). Without overrides or a directory cmd.Env is left alone, so a run
// without options behaves exactly as before.
func applyLocalOptions(cmd *exec.Cmd, base []string, options execopts.Options) {
	cmd.Dir = options.WorkingDir
	if options.Empty() {
		if base != nil {
			cmd.Env = base
		}
		return
	}
	if base == nil {
		base = os.Environ()
	}
	cmd.Env = execopts.WithPWD(execopts.MergeEnv(base, options.Env), options.WorkingDir)
}
