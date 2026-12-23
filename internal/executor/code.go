package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/restricted/process"
)

const (
	MaxCodeOutputLength = 50000
	DefaultCodeTimeout  = 30 * time.Second
	MaxCodeTimeout      = 5 * time.Minute
)

// CodeExecutor is bound to one execution mode and its prepared runner. Host
// inventories are detected at initialization; Docker's runner owns its live
// inventory and validates it against the exact Computer acquired for a run.
type CodeExecutor struct {
	usesDocker      bool
	secretsResolver SecretsResolver
	runner          docker.ContainerRunner
	restricted      *restricted.Runner
	image           string
	opts            *docker.RunOptions
	volumes         []docker.VolumeMount
	mode            string
	localInventory  LanguageInventory
	localLangMap    map[string]LocalLanguageSpec
}

func NewCodeExecutor(cfg *config.Config, runner docker.ContainerRunner, restrictedRunner *restricted.Runner) (*CodeExecutor, error) {
	e := &CodeExecutor{usesDocker: cfg.IsDockerMode(), mode: cfg.Mode}

	dockerExec := cfg.DockerExecution

	switch {
	case e.usesDocker:
		if runner == nil {
			return nil, fmt.Errorf("docker mode requires a container runner")
		}
		e.runner = runner
		e.image = dockerExec.Image
		ports, err := docker.ParsePortMappings(dockerExec.Ports)
		if err != nil {
			return nil, err
		}
		e.opts = &docker.RunOptions{
			Memory: dockerExec.Memory, CPUs: dockerExec.CPUs, Network: dockerExec.Network,
			WorkingDir: dockerExec.WorkingDir, Env: cloneEnv(dockerExec.Env), Ports: ports,
		}

		for _, v := range dockerExec.Volumes {
			e.volumes = append(e.volumes, docker.VolumeMount{
				HostPath:      v.HostPath,
				ContainerPath: v.ContainerPath,
				ReadOnly:      v.ReadOnly,
			})
		}

		if languageRunner, ok := runner.(docker.LanguageRunner); ok {
			languageRunner.RegisterLanguageProbe(probeDockerLanguages)
		}

	default:
		source, run := config.ExecModeLocal, docker.VersionCommand(runHostVersion)
		if cfg.IsLocalRestrictedMode() {
			if restrictedRunner == nil {
				return nil, fmt.Errorf("local-restricted mode requires a confine runner")
			}
			e.restricted = restrictedRunner
			source, run = config.ExecModeLocalRestricted, restrictedVersion(restrictedRunner)
		}

		e.localInventory = detectLanguages(context.Background(), source, "", run)
		e.localLangMap = make(map[string]LocalLanguageSpec, len(e.localInventory.Languages))
		for _, lang := range e.localInventory.Languages {
			e.localLangMap[lang.Name], _ = findLanguageSpec(lang.Name)
		}

		if len(e.localLangMap) == 0 {
			log.Printf("[code] warning: no local language runtimes detected")
		}

		log.Printf("[code] registered languages: %v (mode: %s)", e.SupportedLanguages(), cfg.Mode)
	}

	return e, nil
}

func (e *CodeExecutor) IsDocker() bool {
	return e.usesDocker
}

func (e *CodeExecutor) IsRestricted() bool {
	return e.restricted != nil
}

// LanguageInventory returns a detached, read-only view; nil means that no
// execution environment has been published yet.
func (e *CodeExecutor) LanguageInventory() LanguageInventory {
	if e != nil {
		if e.usesDocker {
			if runner, ok := e.runner.(docker.LanguageRunner); ok {
				return runner.LanguageInventory()
			}
			return LanguageInventory{Status: LanguagesFailed}.Clone()
		}
		if e.localInventory.Status != "" {
			return e.localInventory.Clone()
		}
	}
	return LanguageInventory{Status: LanguagesPending}.Clone()
}

func (e *CodeExecutor) SupportedLanguages() []string { return e.LanguageInventory().Names() }

func (e *CodeExecutor) Description() string {
	var languageList string
	if e.usesDocker {
		for _, lang := range e.SupportedLanguages() {
			languageList += fmt.Sprintf("\n  - %s", lang)
		}
		return fmt.Sprintf(`Execute code in the shared docker computer.

Detected languages:%s
Use get_supported_languages for the current inventory. A first run can start the Computer and detect its interpreters.

Usage:
  - language: Required. Programming language (e.g., "python", "javascript", "golang")
  - code: Required. Source code to execute
  - timeout: Optional. Timeout in seconds (max 300s, default 30s)

Notes:
  - Shell and every enabled language share one persistent computer and filesystem
  - Calls execute concurrently with no application-level execution-count limit
  - Each request has its own process, timeout and cancellation; cancelling one request does not cancel others. This is not a persistent shell session: cd/export do not carry over between calls
  - Persistent files and installed dependencies are shared for the computer lifetime; callers must coordinate concurrent writes
  - memory/cpus are one computer-wide budget shared by all concurrent tasks; idle_timeout never freezes while tracked tasks are active
  - Output exceeding 50000 bytes per stream will be truncated
  - Results include stdout, stderr and exit_code; nonzero exit_code is a failure, even with empty output
  - Server execution timeouts return exit_code 124 with partial output; inspect side effects before retrying
  - The client's wait deadline is separate. If the client times out without a result, the outcome is unknown; do not blindly rerun
  - Go compilation can take longer on a cold cache; allow enough execution and client wait time
  - Use print/console.log/fmt.Println to output results`, languageList)
	}

	detectedLanguages := e.SupportedLanguages()
	for _, lang := range detectedLanguages {
		spec := e.localLangMap[lang]
		languageList += fmt.Sprintf("\n  - %s (%s)", lang, spec.Command)
	}

	if e.restricted != nil {
		return fmt.Sprintf(`Execute code in local restricted mode (namespaces + seccomp).

Supported languages:%s

Usage:
  - language: Required. Programming language (e.g., "python", "javascript", "golang")
  - code: Required. Source code to execute
  - timeout: Optional. Timeout in seconds (max 300s, default 30s)

Isolation restrictions — code that needs any of these will fail:
  - No network access, so no package installs, downloads or API calls
  - /etc does not exist, so no DNS resolution, TLS root certificates or user lookup
  - System directories are read-only; only the configured writable paths accept writes
  - The working directory is discarded after the run, so nothing persists there
  - Privilege escalation syscalls are denied

Notes:
  - Use only the language's standard library
  - Output exceeding 50000 bytes per stream will be truncated
  - Results include stdout, stderr and exit_code; nonzero exit_code is a failure, even with empty output
  - Server execution timeouts return exit_code 124 with partial output; inspect side effects before retrying
  - The client's wait deadline is separate. If the client times out without a result, the outcome is unknown; do not blindly rerun
  - Go compilation can take longer on a cold cache; allow enough execution and client wait time
  - Use print/console.log/fmt.Println to output results`, languageList)
	}

	return fmt.Sprintf(`Execute code using local system interpreters.

Supported languages:%s

Usage:
  - language: Required. Programming language (e.g., "python", "javascript", "golang")
  - code: Required. Source code to execute
  - timeout: Optional. Timeout in seconds (max 300s, default 30s)

Notes:
  - Code runs directly on the host system
  - Output exceeding 50000 bytes per stream will be truncated
  - Results include stdout, stderr and exit_code; nonzero exit_code is a failure, even with empty output
  - Server execution timeouts return exit_code 124 with partial output; inspect side effects before retrying
  - The client's wait deadline is separate. If the client times out without a result, the outcome is unknown; do not blindly rerun
  - Go compilation can take longer on a cold cache; allow enough execution and client wait time
  - Use print/console.log/fmt.Println to output results`, languageList)
}

func (e *CodeExecutor) Run(ctx context.Context, language, code string, timeout time.Duration) (*ExecResult, error) {
	return e.RunWithOptions(ctx, language, code, timeout, execopts.Options{})
}

// RunWithOptions is Run with the caller's working directory and environment
// overrides, applied to the user program only. The interpreter is resolved
// from this server's PATH, and the source is always reached by an absolute
// path, so neither depends on the requested directory or PATH. Invalid
// options return an *execopts.InvalidArgumentError before anything runs.
func (e *CodeExecutor) RunWithOptions(ctx context.Context, language, code string, timeout time.Duration, options execopts.Options) (*ExecResult, error) {
	options, err := resolveOptions(ctx, e.secretsResolver, options, execopts.Code)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = DefaultCodeTimeout
	}
	if timeout > MaxCodeTimeout {
		timeout = MaxCodeTimeout
	}

	budget, timeoutCause := timeout, errExecutionTimeout
	if e.restricted != nil {
		budget, timeoutCause = restricted.OuterTimeout(timeout), context.DeadlineExceeded
	}
	cmdCtx, cancel := context.WithTimeoutCause(ctx, budget, timeoutCause)
	defer cancel()

	var stdout, stderr string
	var exitCode int
	var runErr error

	switch {
	case e.usesDocker:
		stdout, stderr, exitCode, runErr = e.runInContainer(cmdCtx, language, code, options)
	case e.restricted != nil:
		stdout, stderr, exitCode, runErr = e.runRestricted(cmdCtx, language, code, timeout, options)
	default:
		stdout, stderr, exitCode, runErr = e.runLocally(cmdCtx, language, code, options)
	}

	if runErr != nil {
		stderr, exitCode = executionFailure(runErr, timeout, language+" code", stderr)
	}
	stdout = truncateOutput(stdout, MaxCodeOutputLength)
	stderr = truncateOutput(stderr, MaxCodeOutputLength)

	return &ExecResult{
		Stdout:   stdout,
		Stderr:   stderr,
		ExitCode: exitCode,
	}, nil
}

func (e *CodeExecutor) runInContainer(ctx context.Context, language, code string, options execopts.Options) (stdout, stderr string, exitCode int, err error) {
	spec, ok := findLanguageSpec(language)
	if !ok {
		return "", "", 1, unsupportedLanguage(language)
	}
	if runner, ok := e.runner.(docker.LanguageRunner); ok {
		return runner.RunCode(ctx, e.image, code, spec.Command, spec.FileExt, spec.RunArgs, e.volumes, e.opts, options)
	}
	return "", "", 1, e.LanguageInventory().Require(spec.Command, "the current Docker Computer")
}

// runRestricted executes code inside the confine isolation.
//
// The source is staged as a file in the run directory and the interpreter is
// run on it directly, without a shell, so the code never has to be escaped —
// no heredocs, no base64. The source is named by its absolute path so that a
// requested working directory cannot hide it.
//
// spec.PrepareCommand is deliberately bypassed. It exists to give the host's
// `go run` a writable GOCACHE, which isolation already provides: confine pins
// HOME to the working directory, so Go's default cache lands somewhere
// writable, and the host paths that PrepareCommand would hand over are not
// mounted anyway.
func (e *CodeExecutor) runRestricted(ctx context.Context, language, code string, timeout time.Duration, options execopts.Options) (stdout, stderr string, exitCode int, err error) {
	spec, ok := e.localLangMap[language]
	if !ok {
		return "", "", 1, e.unavailableLanguage(language)
	}

	sourceName := "code" + spec.FileExt
	args := append([]string{spec.Command}, spec.RunArgs...)
	args = append(args, execsupervisor.FileArgument+sourceName)

	res, runErr := e.restricted.Run(ctx, restricted.Request{
		Args:    args,
		Files:   map[string]string{sourceName: code},
		Timeout: timeout,
		Options: options,
	})
	if res == nil {
		return "", "", 1, runErr
	}
	return res.Stdout, res.Stderr, res.ExitCode, runErr
}

func unsupportedLanguage(language string) error {
	return fmt.Errorf("unsupported language %q; run_code supports python, javascript, and golang", language)
}

func (e *CodeExecutor) unavailableLanguage(language string) error {
	spec, ok := findLanguageSpec(language)
	if !ok {
		return unsupportedLanguage(language)
	}
	return e.localInventory.Require(spec.Command, e.mode)
}

// shellQuote wraps s so the shell reads it as one literal word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (e *CodeExecutor) runLocally(ctx context.Context, language, code string, options execopts.Options) (stdout, stderr string, exitCode int, err error) {
	spec, ok := e.localLangMap[language]
	if !ok {
		return "", "", 1, e.unavailableLanguage(language)
	}

	var args, env []string
	var cleanup func()
	// Until RunWithCleanup takes ownership, all setup failures are synchronous.
	defer func() {
		if cleanup != nil {
			cleanup()
		}
	}()

	if spec.PrepareCommand != nil {
		args, env, cleanup, err = spec.PrepareCommand(code)
		if err != nil {
			return "", "", 1, err
		}
	} else {
		tmpFile, err := os.CreateTemp("", "code-*"+spec.FileExt)
		if err != nil {
			return "", "", 1, fmt.Errorf("failed to create temp file: %w", err)
		}
		tmpPath := tmpFile.Name()
		cleanup = func() { os.Remove(tmpPath) }
		// Absolute, because the command may run in a requested working directory.
		if tmpPath, err = filepath.Abs(tmpPath); err != nil {
			tmpFile.Close()
			return "", "", 1, fmt.Errorf("failed to resolve code temp file: %w", err)
		}

		if _, err := tmpFile.WriteString(code); err != nil {
			tmpFile.Close()
			return "", "", 1, fmt.Errorf("failed to write code to temp file: %w", err)
		}
		if err := tmpFile.Close(); err != nil {
			return "", "", 1, fmt.Errorf("failed to close code temp file: %w", err)
		}

		args = append([]string{}, spec.RunArgs...)
		args = append(args, tmpPath)
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	// The interpreter is resolved here, from this process's PATH.
	cmd := exec.CommandContext(ctx, spec.Command, args...)
	applyLocalOptions(cmd, env, options)
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	runCleanup := cleanup
	cleanup = nil
	runErr := process.RunSensitive(cmd, runCleanup, options.SecretSensitive)
	stdout = stdoutBuf.String()
	stderr = stderrBuf.String()

	if isCancellation(runErr) {
		if cause := context.Cause(ctx); cause != nil && !errors.Is(runErr, cause) {
			runErr = errors.Join(runErr, cause)
		}
		return stdout, stderr, -1, runErr
	}
	if runErr != nil {
		var exitErr interface{ ExitCode() int }
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
			err = runErr
		}
	}
	return stdout, stderr, exitCode, err
}
