//go:build linux

package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/aliyun/AgentComputer/confine/capability"
	"github.com/aliyun/AgentComputer/confine/internal/isolationerr"
	log "github.com/aliyun/AgentComputer/confine/internal/logger"
)

const (
	// outputBufferSize is the size of the buffer used when draining the
	// isolation stdout/stderr pipes.
	outputBufferSize = 10240

	// firstExtraFileFd is the file descriptor number the first entry of
	// exec.Cmd.ExtraFiles is mapped to inside the child process. Descriptors
	// 0/1/2 are stdin/stdout/stderr, so ExtraFiles[i] becomes fd 3+i. The
	// seccomp filter is the only extra file wired for an isolation run, so it is
	// always mapped to this fixed fd.
	firstExtraFileFd = 3
)

// detectIsolationCapability probes the host kernel for isolation
// capabilities. It is a package-level variable (defaulting to
// capability.Detect) so unit tests can substitute a canned result without a
// specific host kernel; production code always uses capability.Detect.
var detectIsolationCapability = capability.Detect

// isolationCapability returns the runtime kernel capability probe result for
// this task, detecting it lazily on first use and caching it so BuildArgs and
// the execution stage observe a single consistent snapshot.
func (e *Executor) isolationCapability() capability.Capability {
	if e.capResult == nil {
		c := detectIsolationCapability()
		e.capResult = &c
	}
	return *e.capResult
}

// BuildArgs assembles the bwrap argument array for the task.
// The returned slice contains the arguments passed to bwrap; it does not
// include the bwrap executable path itself (see Executor.bwrapPath).
//
// Default isolation flags cannot be disabled by task configuration, but each
// of them is only emitted when the runtime kernel capability probe reports
// support (partial isolation): an unsupported default isolation item is
// omitted from the command line instead of failing the task. The namespace
// flags are emitted individually (rather than via --unshare-all) precisely so
// each one can be dropped independently. In contrast, user-configured
// features the kernel cannot honor are never silently dropped — Execute
// rejects them with IsolationSetupFailed before this command line is ever run.
func (e *Executor) BuildArgs() []string {
	args := make([]string, 0, 32)
	cap := e.isolationCapability()

	// 1. Default isolation flags — never configurable, but each is emitted
	//    only when the kernel supports it (partial isolation):
	//
	//    - --new-session / --die-with-parent have no namespace dependency and
	//      are always emitted (defense against TIOCSTI/TIOCLINUX terminal
	//      injection; isolation lifetime tied to this process).
	//    - --unshare-user is a real (non-best-effort) user namespace; it is
	//      paired with --disable-userns, which blocks the isolated process
	//      from creating nested user namespaces. bwrap rejects --disable-userns
	//      unless --unshare-user is also present ("--disable-userns requires
	//      --unshare-user"), so both are emitted together and omitted together
	//      when the kernel lacks user namespace support (partial isolation).
	//    - Each other --unshare-<ns> requires the corresponding kernel
	//      namespace.
	//    - --proc/--dev/--tmpfs mounts require the mount namespace; --proc is
	//      only useful together with the PID namespace; --hostname requires
	//      the UTS namespace. bwrap always unshares the mount namespace
	//      unconditionally (there is no --unshare-mount option), so only the
	//      mount options themselves are emitted here.
	args = append(args, "--new-session", "--die-with-parent")
	if cap.UserNamespaceAvailable {
		args = append(args, "--unshare-user", "--disable-userns")
	}
	if cap.MountNamespaceAvailable {
		args = append(args,
			"--dev", "/dev",
			"--tmpfs", "/tmp",
			"--tmpfs", "/run")
	}
	if cap.PIDNamespaceAvailable {
		args = append(args, "--unshare-pid")
		if cap.MountNamespaceAvailable {
			args = append(args, "--proc", "/proc")
		}
	}
	if cap.IPCNamespaceAvailable {
		args = append(args, "--unshare-ipc")
	}
	if cap.UTSNamespaceAvailable {
		args = append(args, "--unshare-uts", "--hostname", isolationHostname)
	}
	if cap.CgroupNamespaceAvailable {
		args = append(args, "--unshare-cgroup")
	}

	// 2. Network policy: with network namespace support the network is
	//    isolated by default (--unshare-net); "share" re-enables networking
	//    that --unshare-net isolated, so --share-net must follow it. Without
	//    network namespace support the default isolation is omitted (partial
	//    isolation); a task explicitly requesting Networks=share is rejected
	//    earlier by Execute (IsolationSetupFailed) and never reaches this point.
	//    "share" is explicitly NOT a security boundary.
	if cap.NetworkNamespaceAvailable {
		args = append(args, "--unshare-net")
		if e.isolation.Networks == networkModeShare {
			args = append(args, "--share-net")
		}
	}

	// 3. Read-only bind mounts: each ReadonlyPath -> --ro-bind <path> <path>.
	for _, p := range e.isolation.ReadonlyPaths {
		args = append(args, "--ro-bind", p, p)
	}

	// 4. Writable bind mounts: each WritablePath -> --bind <path> <path>.
	//    HiddenPaths are intentionally NOT mounted here (nor anywhere else), so
	//    they remain invisible inside the fresh mount namespace.
	for _, p := range e.isolation.WritablePaths {
		args = append(args, "--bind", p, p)
	}

	// 5. Working directory: bind the host working directory into
	//    the isolation, pin HOME/PWD and chdir into it. For an auto-created
	//    working directory these resolve to /workspace.
	args = append(args, e.workDir.BindArgs()...)
	args = append(args, e.workDir.SetenvArgs()...)
	args = append(args, e.workDir.ChdirArgs()...)

	// 6. Seccomp filter: bwrap installs the compiled-in BPF
	//    program read from the descriptor passed via ExtraFiles (mapped to
	//    seccompChildFd in the child). It is a mandatory security baseline and
	//    must precede the "--" command terminator. seccompChildFd is 0 only
	//    when no filter fd was wired (BuildArgs unit tests), in which case the
	//    option is omitted so those tests can assert the base argument layout.
	if e.seccompChildFd > 0 {
		args = append(args, "--seccomp", strconv.Itoa(e.seccompChildFd))
	}

	// 7. Execute the prepared script from a file (never `sh -c`), so the script
	//    content is not exposed via /proc/<pid>/cmdline.
	args = append(args, "--", shellInterpreter, e.IsolationScriptPath())

	return args
}

// SyncRun launches the bwrap command line for the task via
// exec.Command(bwrapPath, BuildArgs()...), streams the isolation stdout and
// stderr to the Executor's stdout/stderr writers as they are produced, and
// returns the raw exit result (exitCode, status, err).
//
// seccompFile is the read end of the pipe holding the compiled-in seccomp BPF
// program (seccomp.CreateSeccompFd). It is handed to bwrap through
// cmd.ExtraFiles: the first (and only) extra file is mapped to firstExtraFileFd
// in the child, so BuildArgs emits "--seccomp <firstExtraFileFd>". The caller
// (Execute) owns seccompFile and closes it once the run finishes.
//
// The returned error is intentionally left unclassified: SyncRun only executes
// and collects output. Distinguishing isolation-infrastructure failures from user
// script failures is performed separately (classifyExitResult) using the
// returned error together with the process exit status.
func (e *Executor) SyncRun(logger log.Logger, timeout int, seccompFile *os.File) (exitCode int, status int, err error) {
	// Record the child-side fd the seccomp filter will occupy before building
	// the arguments, so the "--seccomp <fd>" option BuildArgs emits stays
	// aligned with the ExtraFiles slot set below.
	e.seccompChildFd = firstExtraFileFd

	cmd := exec.Command(e.bwrapPath, e.BuildArgs()...)
	// Run bwrap in its own process group so the whole isolation process tree can
	// be terminated on timeout (see killProcessTree).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: 0}
	// Pass the seccomp filter descriptor to bwrap. ExtraFiles[0] is duplicated
	// into the child as fd firstExtraFileFd (3), which is exactly the number
	// referenced by the --seccomp argument.
	cmd.ExtraFiles = []*os.File{seccompFile}
	return e.runAndCollect(logger, cmd, timeout)
}

// runAndCollect starts cmd, drains its stdout/stderr concurrently while it runs
// (forwarding each chunk to the Executor's writers), enforces the timeout by
// killing the process tree, and returns the collected exit result. It is split
// out from SyncRun so the execution/collection loop can be unit-tested with an
// arbitrary command instead of the real bwrap binary.
func (e *Executor) runAndCollect(logger log.Logger, cmd *exec.Cmd, timeout int) (exitCode int, status int, err error) {
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return 1, StatusFail, fmt.Errorf("create isolation stdout pipe failed: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdoutR.Close()
		stdoutW.Close()
		return 1, StatusFail, fmt.Errorf("create isolation stderr pipe failed: %w", err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	if err = cmd.Start(); err != nil {
		stdoutR.Close()
		stdoutW.Close()
		stderrR.Close()
		stderrW.Close()
		// exec itself failed (e.g. bwrap binary missing or not executable).
		// Return the raw error for classification as an isolation
		// infrastructure failure.
		logger.WithError(err).Error("Start isolation process failed")
		return 1, StatusFail, err
	}

	// Reset the per-run output statistics before collection. Only stderr keeps
	// a leading head so classifyExitResult can inspect for the "bwrap:"
	// diagnostic prefix; stdout is only counted (never buffered).
	e.stdoutObserved = streamObserver{}
	e.stderrObserved = streamObserver{captureHead: true}

	// Collect stdout and stderr concurrently so a full pipe buffer never blocks
	// the isolation process. Each stream is forwarded to its own writer.
	var collectors sync.WaitGroup
	collectors.Add(2)
	go func() {
		defer collectors.Done()
		e.collectStream(logger, stdoutR, e.stdout, &e.stdoutObserved)
	}()
	go func() {
		defer collectors.Done()
		e.collectStream(logger, stderrR, e.stderr, &e.stderrObserved)
	}()

	status, err = e.waitProcess(logger, cmd, timeout)

	// Closing the write ends unblocks the collectors' pending reads with EOF so
	// they finish draining any remaining buffered output.
	stdoutW.Close()
	stderrW.Close()
	collectors.Wait()
	stdoutR.Close()
	stderrR.Close()

	if status == StatusTimeout {
		// The exit code of a killed process is not meaningful; report a generic
		// failure code while leaving classification to the caller.
		exitCode = 1
	} else {
		exitCode = exitCodeOf(cmd, err)
	}
	return exitCode, status, err
}

// waitProcess waits for cmd to exit, enforcing timeout seconds when positive.
// On timeout it kills the whole isolation process tree and still reaps the
// process so its exit status is complete before returning. It returns the
// process-level status (StatusSuccess or StatusTimeout) together with the
// raw wait error (nil, or an *exec.ExitError describing the exit/signal).
func (e *Executor) waitProcess(logger log.Logger, cmd *exec.Cmd, timeout int) (status int, waitErr error) {
	finished := make(chan error, 1)
	go func() {
		finished <- cmd.Wait()
	}()

	if timeout <= 0 {
		return StatusSuccess, <-finished
	}

	timer := time.NewTimer(time.Duration(timeout) * time.Second)
	defer timer.Stop()
	select {
	case werr := <-finished:
		return StatusSuccess, werr
	case <-timer.C:
		logger.WithField("timeout", timeout).Warn("Isolation command timed out, terminating process tree")
		e.killProcessTree(logger, cmd)
		// Reap the killed process so its ProcessState (exit status) is complete.
		werr := <-finished
		return StatusTimeout, werr
	}
}

// killProcessTree terminates the isolation process tree. bwrap runs in its own
// process group (Setpgid), so signalling the negative pgid kills bwrap and all
// of its descendants. If the pgid cannot be resolved it falls back to killing
// bwrap directly, which — thanks to --die-with-parent and the isolation PID
// namespace — still tears down the isolated children.
func (e *Executor) killProcessTree(logger log.Logger, cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if pgid, err := syscall.Getpgid(cmd.Process.Pid); err == nil {
		if kerr := syscall.Kill(-pgid, syscall.SIGKILL); kerr != nil && !errors.Is(kerr, syscall.ESRCH) {
			logger.WithError(kerr).Warn("Kill isolation process group failed")
		}
		return
	}
	if kerr := cmd.Process.Kill(); kerr != nil {
		logger.WithError(kerr).Warn("Kill isolation process failed")
	}
}

// collectStream drains reader until EOF, forwarding each chunk to sink as it is
// produced so the isolated script output streams through live. The output
// content itself is never written to the log (security requirement). Each chunk
// is also folded into obs so classifyExitResult can later tell a bwrap setup
// failure apart from a user script error.
func (e *Executor) collectStream(logger log.Logger, reader *os.File, sink io.Writer, obs *streamObserver) {
	buf := make([]byte, outputBufferSize)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			obs.observe(buf[:n])
			if sink != nil {
				if _, werr := sink.Write(buf[:n]); werr != nil {
					logger.WithError(werr).Warn("Write isolation output failed")
				}
			}
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
			logger.Debug("Isolation output stream finished")
		} else {
			logger.WithError(err).Warn("Read isolation output stream failed")
		}
		return
	}
}

// exitCodeOf extracts the process exit code from the wait error, falling back
// to the recorded ProcessState. A nil error means a clean exit with code 0.
func exitCodeOf(cmd *exec.Cmd, err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	if cmd.ProcessState != nil {
		return cmd.ProcessState.ExitCode()
	}
	return 1
}

// classifyExitResult inspects the raw exit result of an isolation run and decides
// whether the failure originates from the isolation infrastructure (bwrap /
// seccomp) or from the user script itself. It returns a non-nil
// *isolationerr.Error for infrastructure failures, and a nil error for a user
// script result, in which case the returned exitCode fully reflects the
// script's own exit code.
//
// The output-based heuristics rely on the per-run statistics gathered by
// runAndCollect (e.stdoutObserved / e.stderrObserved), which are safe to read
// here because runAndCollect waits for both collectors before returning.
//
// Timeout handling (IsolationTimeout) is intentionally NOT performed here: the
// caller distinguishes a timeout via the process status before
// invoking classification, so this method only sees non-timeout exit results.
func (e *Executor) classifyExitResult(cmd *exec.Cmd, err error) (taskErr *isolationerr.Error, exitCode int) {
	if err == nil {
		// bwrap established the isolation and the script exited cleanly.
		return nil, 0
	}

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		// exec itself failed before producing an exit status, e.g. the bundled
		// bwrap binary is missing or not executable. The isolation never started,
		// so the exit code is meaningless (-1).
		return isolationerr.NewUnavailable(fmt.Sprintf("start isolation process failed: %v", err)), -1
	}

	exitCode = exitErr.ExitCode()

	// bwrap setup failure: when bwrap fails while establishing the namespaces
	// or mounts it writes a "bwrap:"-prefixed diagnostic to stderr and exits
	// before the user script produces any stdout. This is the isolation
	// infrastructure failing rather than the script.
	if e.stdoutObserved.length == 0 && e.stderrObserved.hasBwrapPrefix() {
		return isolationerr.NewSetupFailed("bwrap failed to set up the isolation environment"), exitCode
	}

	// seccomp violation: a script that invokes a syscall banned by the seccomp
	// BPF program is terminated with SIGSYS. Although triggered by the script,
	// this is the isolation security policy working as intended and is reported
	// with a dedicated infrastructure sub-code.
	if isSeccompViolation(exitErr) {
		// Best-effort context: the offending syscall number lives in
		// siginfo.si_syscall, which is only visible to a signal handler inside
		// the isolated process and is not preserved in the wait status this
		// parent observes, so only the SIGSYS signal number can be attached.
		msg := fmt.Sprintf("isolated script was terminated by SIGSYS (signal %d): a banned syscall was denied by the seccomp policy", int(syscall.SIGSYS))
		return isolationerr.NewSeccompViolation(msg), exitCode
	}

	// Otherwise the isolation ran correctly and the script exited (possibly
	// non-zero) on its own: not an isolation error. The caller reports exitCode
	// with no isolation error.
	return nil, exitCode
}

// isSeccompViolation reports whether the process was terminated by SIGSYS,
// which — under the isolation seccomp policy — indicates the script attempted a
// banned system call.
func isSeccompViolation(exitErr *exec.ExitError) bool {
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok {
		return false
	}
	return ws.Signaled() && ws.Signal() == syscall.SIGSYS
}
