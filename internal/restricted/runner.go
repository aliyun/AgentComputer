// Package restricted runs scripts through the external confine binary, a
// bubblewrap isolation with a mandatory namespace and seccomp baseline. It backs
// the local-restricted execution mode, which gives isolation without needing a
// container runtime.
package restricted

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
)

// Exit codes confine reserves for outcomes that are not a script exit code.
// They follow the conventions of timeout(1) and the shell.
const (
	exitUsage         = 2
	exitTimeout       = 124
	exitIsolationFail = 125
)

// diagnosticPrefix is what confine prepends to a isolation-level failure on
// stderr. Together with a reserved exit code it separates "the isolation itself
// failed" from "the script exited with that code".
const diagnosticPrefix = "confine: "

// scriptFilePerm keeps files staged into the run directory owner-only.
const scriptFilePerm = 0o600

// runDirPerm restricts the per-run host directory to the current user.
const runDirPerm = 0o700

// MissingDependencyError reports a dependency that is genuinely absent, rather
// than installed but unusable. Name is either "confine" or "bwrap".
type MissingDependencyError struct {
	Name string
}

func (e *MissingDependencyError) Error() string {
	return fmt.Sprintf("required executable %q is missing", e.Name)
}

// ResolveDependencies returns a copy of cfg with both executables pinned to
// absolute paths. It mirrors confine's bwrap discovery without starting either
// executable; startup assembly remains responsible for a real isolation self-check
// and may consider fallback only for MissingDependencyError.
func ResolveDependencies(cfg config.RestrictedExecConfig) (config.RestrictedExecConfig, error) {
	binaryPath := cfg.BinaryPath
	if binaryPath == "" {
		binaryPath = "confine"
	}
	binary, err := lookupDependency("confine", binaryPath)
	if err != nil {
		return cfg, err
	}
	bwrap, err := resolveBwrap(cfg.BwrapPath, binary)
	if err != nil {
		return cfg, err
	}
	cfg.BinaryPath = binary
	cfg.BwrapPath = bwrap
	cfg.ReadonlyPaths = slices.Clone(cfg.ReadonlyPaths)
	cfg.WritablePaths = slices.Clone(cfg.WritablePaths)
	cfg.HiddenPaths = slices.Clone(cfg.HiddenPaths)
	return cfg, nil
}

// DependencyAvailability reports executable discovery only, not whether
// either program can run a isolation. Unlike ResolveDependencies, it checks
// bwrap even if confine is unavailable and returns no paths or errors.
func DependencyAvailability(cfg config.RestrictedExecConfig) (confine, bwrap bool) {
	name := cfg.BinaryPath
	if name == "" {
		name = "confine"
	}
	binary, confineErr := lookupDependency("confine", name)
	var bwrapPath string
	var bwrapErr error
	if binary != "" || cfg.BwrapPath != "" || os.Getenv("CONFINE_BWRAP") != "" {
		bwrapPath, bwrapErr = resolveBwrap(cfg.BwrapPath, binary)
	} else {
		// There is no confine install directory to search for a bundle.
		bwrapPath, bwrapErr = lookupDependency("bwrap", "bwrap")
	}
	if bwrapErr == nil {
		// Explicit and bundled paths were only checked for executable bits.
		// Check access for the service account without launching the program.
		_, bwrapErr = exec.LookPath(bwrapPath)
	}
	return confineErr == nil, bwrapErr == nil
}

func resolveBwrap(explicitPath, binary string) (string, error) {
	// Explicit paths (including the environment override) are file paths, not
	// command names to search on PATH, and must not fall through when unusable.
	if explicitPath != "" {
		return resolveExecutable("bwrap", explicitPath)
	}
	if envPath := os.Getenv("CONFINE_BWRAP"); envPath != "" {
		return resolveExecutable("bwrap", envPath)
	}

	// Match confine's executableDir: prefer the real installation directory,
	// retaining the executable path if symlink resolution fails.
	if real, err := filepath.EvalSymlinks(binary); err == nil {
		binary = real
	}
	bundled, bundledErr := resolveExecutable("bwrap", filepath.Join(filepath.Dir(binary), "bwrap"))
	if bundledErr == nil {
		return bundled, nil
	}
	found, err := lookupDependency("bwrap", "bwrap")
	if err == nil {
		return found, nil
	}
	// An unusable bundle may yield to a usable PATH binary, just as in confine,
	// but it must not become a missing-dependency signal if PATH has no binary.
	var missing *MissingDependencyError
	if errors.As(err, &missing) && !errors.As(bundledErr, &missing) {
		return "", bundledErr
	}
	return "", err
}

// resolveExecutable follows symlinks and uses confine's regular-file and
// executable-bit checks for explicit and bundled bwrap paths.
func resolveExecutable(name, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// A dangling symlink is installed but broken, not a missing dependency.
			if _, linkErr := os.Lstat(path); errors.Is(linkErr, os.ErrNotExist) {
				return "", &MissingDependencyError{Name: name}
			} else if linkErr != nil {
				return "", fmt.Errorf("%s %q not usable: %w", name, path, linkErr)
			}
		}
		return "", fmt.Errorf("%s %q not usable: %w", name, path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s %q is not a regular executable file", name, path)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s %q is not executable: %w", name, path, os.ErrPermission)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s path %q: %w", name, path, err)
	}
	// Abs cleans "..", which can change traversal through directory symlinks.
	// Keep the original traversal if the cleaned path points elsewhere.
	if absolute != path {
		if absoluteInfo, statErr := os.Stat(absolute); statErr != nil || !os.SameFile(info, absoluteInfo) {
			if filepath.IsAbs(path) {
				return path, nil
			}
			cwd, err := os.Getwd()
			if err != nil {
				return "", fmt.Errorf("resolve %s path %q: %w", name, path, err)
			}
			return cwd + string(filepath.Separator) + path, nil
		}
	}
	return absolute, nil
}

func lookupDependency(name, file string) (string, error) {
	found, err := exec.LookPath(file)
	if err == nil {
		return resolveExecutable(name, found)
	}
	if !errors.Is(err, exec.ErrNotFound) && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%s %q not usable: %w", name, file, err)
	}

	// LookPath can return ErrNotFound even when PATH contains directories,
	// non-executable files, or broken links with this name. Inspect every
	// candidate before allowing startup to interpret the error as absence.
	candidates := []string{file}
	if !strings.ContainsRune(file, filepath.Separator) {
		candidates = nil
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			if dir == "" {
				dir = "."
			}
			candidates = append(candidates, filepath.Join(dir, file))
		}
	}
	for _, candidate := range candidates {
		if _, statErr := os.Lstat(candidate); statErr == nil {
			return "", fmt.Errorf("%s %q exists but is not usable: %w", name, candidate, err)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", fmt.Errorf("%s %q not usable: %w", name, candidate, statErr)
		}
	}
	return "", &MissingDependencyError{Name: name}
}

// Runner executes scripts through confine. It is safe for concurrent use: all
// per-run state lives in a directory created by Run.
type Runner struct {
	// binary is the resolved absolute path to the confine executable.
	binary string
	// bwrap optionally pins the bwrap executable confine drives.
	bwrap string
	// network is confine's network mode.
	network string
	// roPaths, rwPaths and hidePaths are the bind mount arguments, already
	// filtered down to paths that exist on the host.
	roPaths   []string
	rwPaths   []string
	hidePaths []string
}

// Request is one isolated execution.
type Request struct {
	// Script is staged privately rather than exposed in any process's arguments.
	Script string
	// Files are staged into the run directory before the script starts, keyed by
	// base name. This is how code execution hands over a source file without
	// having to escape it into the script.
	Files map[string]string
	// Timeout bounds the main command, not background descendants after its exit.
	Timeout time.Duration
	// Options are the caller's working directory and environment overrides.
	// They apply to the user command only: confine and the in-isolation
	// supervisor keep the private run directory and their own environment.
	Options execopts.Options
	// Args, when set, replaces Script: it is the command argv run directly,
	// without a shell. An argument execsupervisor.FileArgument+name stands for
	// the absolute path of the staged file name, so the command does not depend
	// on its working directory to find its source.
	Args []string
}

// Result captures output from a started command, including partial output on
// timeout, cancellation, or isolation failure. When Run also returns an error,
// ExitCode is a process failure status, not a script exit code.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// NewRunner resolves the confine binary and the configured mount set.
//
// A missing binary remains an error; execution never lowers isolation.
// A configured mount path that does not exist on the host is dropped with a
// warning instead, because bwrap treats a nonexistent bind source as a hard
// failure — passing it through would break every run rather than one mount.
func NewRunner(cfg config.RestrictedExecConfig) (*Runner, error) {
	binaryPath := cfg.BinaryPath
	if binaryPath == "" {
		binaryPath = "confine"
	}
	resolved, err := exec.LookPath(binaryPath)
	if err != nil {
		return nil, fmt.Errorf("confine binary %q not found: %w", binaryPath, err)
	}

	if cfg.BwrapPath != "" {
		if _, err := os.Stat(cfg.BwrapPath); err != nil {
			return nil, fmt.Errorf("bwrap %q not usable: %w", cfg.BwrapPath, err)
		}
	}

	r := &Runner{
		binary:    resolved,
		bwrap:     cfg.BwrapPath,
		network:   cfg.Network,
		roPaths:   existingPaths("readonly", cfg.ReadonlyPaths),
		rwPaths:   existingPaths("writable", cfg.WritablePaths),
		hidePaths: cfg.HiddenPaths,
	}

	log.Printf("[restricted] confine=%s network=%s readonly=%v writable=%v hidden=%v",
		r.binary, r.effectiveNetwork(), r.roPaths, r.rwPaths, r.hidePaths)

	return r, nil
}

// BinaryPath returns the resolved confine executable, for startup diagnostics.
func (r *Runner) BinaryPath() string { return r.binary }

// Run executes req inside the isolation. Once the command starts, it returns a
// Result with captured output even on error. Failures before exec return nil.
//
// Every run gets its own host directory, which becomes the isolation working
// directory. That is not just hygiene: confine writes the script it runs to
// <workdir>/script.sh, so two concurrent runs sharing a working directory would
// overwrite each other's script. A persistent workspace is exposed through the
// configured writable paths instead, mounted at its own host path.
func (r *Runner) Run(ctx context.Context, req Request) (*Result, error) {
	if len(req.Args) > 0 && req.Script != "" {
		return nil, errors.New("restricted request takes either a script or args, not both")
	}
	runDir, err := os.MkdirTemp("", "agentcomputer-run-*")
	if err != nil {
		return nil, fmt.Errorf("create run directory failed: %w", err)
	}
	cleanup := func() {
		if err := os.RemoveAll(runDir); err != nil {
			if req.Options.SecretSensitive {
				log.Printf("[restricted] event=run_directory_cleanup_failed secret_sensitive=true")
			} else {
				log.Printf("[restricted] failed to remove run directory %s: %v", runDir, err)
			}
		}
	}
	// The command reaches its script and sources by absolute path, since a
	// requested working directory may differ from the run directory.
	if abs, err := filepath.Abs(runDir); err != nil {
		cleanup()
		return nil, fmt.Errorf("resolve run directory failed: %w", err)
	} else {
		runDir = abs
	}
	if err := stageFiles(runDir, req.Files); err != nil {
		cleanup()
		return nil, err
	}
	return r.runSupervised(ctx, req, runDir, cleanup)
}

// BuildArgs assembles the confine command line for a run in runDir. The script
// itself is deliberately absent: it goes in on stdin, which confine reads when
// no script flag is given, keeping it out of every argument list.
func (r *Runner) BuildArgs(runDir string, timeout time.Duration) []string {
	args := make([]string, 0, 16)
	args = append(args, "--network", r.effectiveNetwork())
	for _, p := range r.roPaths {
		args = append(args, "--ro-bind", p)
	}
	for _, p := range r.rwPaths {
		args = append(args, "--bind", p)
	}
	for _, p := range r.hidePaths {
		args = append(args, "--hide", p)
	}
	args = append(args, "--workdir", runDir)
	if timeout > 0 {
		args = append(args, "--timeout", strconv.Itoa(timeoutSeconds(timeout)))
	}
	if r.bwrap != "" {
		args = append(args, "--bwrap", r.bwrap)
	}
	return args
}

// effectiveNetwork resolves the network mode, defaulting to the isolated one so
// an unset configuration never shares the host network stack.
func (r *Runner) effectiveNetwork() string {
	if r.network == "" {
		return "unshare"
	}
	return r.network
}

// stageFiles writes the request's files into the run directory. Names are taken
// as base names so a caller cannot place a file outside the directory.
func stageFiles(runDir string, files map[string]string) error {
	for name, content := range files {
		base := filepath.Base(name)
		if base == "." || base == ".." || base == string(filepath.Separator) {
			return fmt.Errorf("invalid staged file name %q", name)
		}
		path := filepath.Join(runDir, base)
		if err := os.WriteFile(path, []byte(content), scriptFilePerm); err != nil {
			return fmt.Errorf("stage file %q failed: %w", base, err)
		}
	}
	return nil
}

var ErrExecutionTimeout = fmt.Errorf("execution timeout: %w", context.DeadlineExceeded)

// classify turns the raw exit result into either a script exit code or a
// isolation-level error.
//
// confine reserves 2, 124 and 125 for its own failures and announces each on
// stderr with the "confine: " prefix. Both signals are required: a script is
// free to exit 125 on its own, and it is free to print "confine: " to stderr.
// Only the two together mean the isolation failed.
func classify(runErr error, stderr string) (exitCode int, err error) {
	if runErr == nil {
		return 0, nil
	}

	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) {
		// Never produced an exit status — confine could not be started at all.
		return 0, fmt.Errorf("start confine failed: %w", runErr)
	}

	exitCode = exitErr.ExitCode()
	switch exitCode {
	case exitUsage, exitTimeout, exitIsolationFail:
		if diag, ok := findDiagnostic(stderr); ok {
			if exitCode == exitTimeout {
				return exitCode, fmt.Errorf("confine timeout: %s: %w", diag, ErrExecutionTimeout)
			}
			return exitCode, fmt.Errorf("confine isolation failure (exit %d): %s", exitCode, diag)
		}
	}
	return exitCode, nil
}

// findDiagnostic returns the first confine diagnostic line in stderr.
func findDiagnostic(stderr string) (string, bool) {
	for _, line := range strings.Split(stderr, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, diagnosticPrefix) {
			return strings.TrimPrefix(trimmed, diagnosticPrefix), true
		}
	}
	return "", false
}

// existingPaths drops configured paths that are absent from the host, keeping
// bwrap from failing every run over one mount that does not resolve.
func existingPaths(kind string, paths []string) []string {
	var kept []string
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			log.Printf("[restricted] skipping %s path %q: %v", kind, p, err)
			continue
		}
		kept = append(kept, p)
	}
	return kept
}

// OuterTimeout gives confine time to kill and reap its isolation before the
// supervisor backstop fires. Explicit caller cancellation is never delayed.
func OuterTimeout(d time.Duration) time.Duration {
	return time.Duration(timeoutSeconds(d))*time.Second + 2*time.Second
}

func timeoutSeconds(d time.Duration) int {
	secs := int((d + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return secs
}
