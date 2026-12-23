package runner

import (
	"io"
	"path"
	"strings"

	"github.com/aliyun/AgentComputer/confine/capability"
	"github.com/aliyun/AgentComputer/confine/model"
	"github.com/aliyun/AgentComputer/confine/workdir"
)

// Terminal status of one isolation run, reported by Execute alongside the exit
// code.
const (
	// StatusSuccess means the isolation was established correctly and the script
	// exited on its own, so the exit code is the script's own exit code.
	StatusSuccess = iota
	// StatusFail means the run failed at the isolation level; the exit code
	// carries no script semantics.
	StatusFail
	// StatusTimeout means the script exceeded its time budget and the isolation
	// process tree was killed.
	StatusTimeout
)

// Executor assembles the bwrap command line for a single isolated run and
// runs it. bwrap only exists on Linux, so the actual argument
// construction and execution lives in executor_linux.go and execute_linux.go
// behind //go:build linux constraints. This file holds the platform-neutral
// declarations shared by the Linux implementation.
//
// Default isolation flags cannot be disabled by task configuration, but they
// are only emitted when the runtime kernel capability probe reports support
// (partial isolation): an unsupported default isolation item is omitted from
// the command line instead of failing the task. In contrast, a user-configured
// feature that requires an unsupported kernel capability (path mounts without
// mount namespace support, Networks=share without network namespace support)
// is never silently dropped — Execute rejects it with IsolationSetupFailed.
// ReadonlyPaths map to --ro-bind, WritablePaths to --bind and HiddenPaths are
// simply never mounted so they stay invisible inside the fresh mount
// namespace. The prepared script is executed as a file
// (/bin/sh <path>/script.sh) rather than via `sh -c`, so its content is never
// exposed through /proc/<pid>/cmdline.

const (
	// shellInterpreter runs the prepared script inside the isolated environment. The script
	// is executed from a file (/bin/sh <path>/script.sh) rather than
	// `sh -c "<content>"`, keeping the script content out of the process
	// arguments and /proc/<pid>/cmdline.
	shellInterpreter = "/bin/sh"

	// scriptFileName is the fixed name of the script file written into the
	// working directory by the Prepare stage and executed inside the
	// isolation.
	scriptFileName = "script.sh"

	// isolationHostname is the fixed hostname set in the isolated UTS namespace
	// via --hostname.
	isolationHostname = "confine"

	// networkModeShare selects a shared (non-isolated) network. Any other value
	// (including "unshare" and "") leaves the network namespace isolated by
	// --unshare-net (when the kernel supports network namespaces).
	networkModeShare = "share"

	// bwrapErrorPrefix is the prefix bwrap prepends to every diagnostic it
	// writes to stderr when it fails to set up the namespaces or mounts before
	// the user script runs. classifyExitResult uses it to tell an isolation
	// setup failure apart from a user script error.
	bwrapErrorPrefix = "bwrap:"

	// stderrProbeLen bounds how many leading stderr bytes are retained to test
	// for the bwrap error prefix, so classification never buffers the whole
	// (potentially large) stderr stream.
	stderrProbeLen = 64
)

// streamObserver records lightweight statistics about one isolation output stream
// while it is drained in runAndCollect. It intentionally does NOT retain the
// full stream: stdout may contain user script output that must never be
// buffered or logged (security requirement), so only its byte count is tracked;
// for stderr a short head is additionally captured so classifyExitResult
// can detect bwrap's "bwrap:" diagnostic prefix. It is written
// only by a single collector goroutine and read after runAndCollect waits for
// that goroutine, so it needs no additional synchronization.
type streamObserver struct {
	// captureHead enables retaining the leading bytes of the stream (used only
	// for stderr).
	captureHead bool
	// length is the total number of bytes read from the stream.
	length int
	// head holds up to stderrProbeLen leading bytes when captureHead is set.
	head []byte
}

// observe folds one freshly read chunk into the running statistics.
func (o *streamObserver) observe(chunk []byte) {
	o.length += len(chunk)
	if !o.captureHead {
		return
	}
	if remain := stderrProbeLen - len(o.head); remain > 0 {
		if len(chunk) > remain {
			chunk = chunk[:remain]
		}
		o.head = append(o.head, chunk...)
	}
}

// hasBwrapPrefix reports whether the retained stream head begins (ignoring
// leading whitespace) with bwrap's diagnostic prefix "bwrap:".
func (o *streamObserver) hasBwrapPrefix() bool {
	return strings.HasPrefix(strings.TrimSpace(string(o.head)), bwrapErrorPrefix)
}

// Executor holds everything needed to build (and later run) the bwrap command
// line for one isolation task.
type Executor struct {
	// bwrapPath is the absolute path to the bundled bwrap executable resolved
	// by findBwrap. It is used by the Linux execution stage.
	bwrapPath string
	// isolation is the parsed and validated isolation configuration.
	isolation model.IsolationConfig
	// workDir is the prepared working directory, providing the bind /
	// setenv / chdir arguments and the isolated-environment mount point.
	workDir *workdir.WorkDir

	// stdoutObserved and stderrObserved are per-run output statistics gathered
	// by the Linux execution stage (runAndCollect) and consumed by
	// classifyExitResult to tell a bwrap setup failure (no
	// stdout, stderr prefixed with "bwrap:") apart from a user script error.
	stdoutObserved streamObserver
	stderrObserved streamObserver

	// seccompChildFd is the file descriptor number, as seen inside the bwrap
	// child process, that carries the compiled-in seccomp BPF program. SyncRun
	// wires the seccomp read
	// end into cmd.ExtraFiles and sets this field so BuildArgs can emit
	// "--seccomp <fd>". It stays 0 when no filter fd is wired (e.g. in the
	// BuildArgs unit tests), which suppresses the --seccomp argument.
	seccompChildFd int

	// capResult caches the runtime kernel capability probe result for this
	// task (populated lazily by the Linux implementation). BuildArgs consults
	// it to omit unsupported default isolation flags, and the execution stage
	// consults it to reject user-configured features the kernel cannot honor.
	capResult *capability.Capability

	// stdout and stderr receive the isolated script output as it is produced.
	// The tool wires them to its own stdout/stderr so the script output streams
	// straight through to the caller's terminal or pipe.
	stdout io.Writer
	stderr io.Writer
}

// NewExecutor creates an Executor for a single isolation run. bwrapPath must be
// the path returned by FindBwrap; wd must be a working directory prepared by
// workdir.Prepare; stdout and stderr receive the streamed script output.
func NewExecutor(bwrapPath string, isolation model.IsolationConfig, wd *workdir.WorkDir, stdout, stderr io.Writer) *Executor {
	return &Executor{
		bwrapPath: bwrapPath,
		isolation: isolation,
		workDir:   wd,
		stdout:    stdout,
		stderr:    stderr,
	}
}

// HostScriptPath returns the host-side path of the script file the Prepare
// stage writes, i.e. <hostWorkDir>/script.sh.
func (e *Executor) HostScriptPath() string {
	return path.Join(e.workDir.HostPath(), scriptFileName)
}

// IsolationScriptPath returns the isolated-environment path of the script file, i.e.
// <isolationWorkDir>/script.sh (e.g. /workspace/script.sh for an auto-created
// working directory). This is the path passed to /bin/sh inside the isolated environment.
func (e *Executor) IsolationScriptPath() string {
	return path.Join(e.workDir.IsolationPath(), scriptFileName)
}
