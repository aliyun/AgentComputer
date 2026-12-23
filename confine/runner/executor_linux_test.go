//go:build linux

package runner

import (
	"bytes"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aliyun/AgentComputer/confine/capability"
	log "github.com/aliyun/AgentComputer/confine/internal/logger"
	"github.com/aliyun/AgentComputer/confine/model"
	"github.com/aliyun/AgentComputer/confine/seccomp"
	"github.com/aliyun/AgentComputer/confine/workdir"
)

// ----------- Helpers for BuildArgs tests -----------

// containsSubsequence reports whether sub appears as a contiguous run inside
// args (used to assert ordered argument pairs like "--ro-bind /usr /usr").
func containsSubsequence(args, sub []string) bool {
	if len(sub) == 0 {
		return true
	}
	for i := 0; i+len(sub) <= len(args); i++ {
		matched := true
		for j := range sub {
			if args[i+j] != sub[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// prepareTempWorkDir builds a working directory mapped to /workspace and returns
// a cleanup function.
func prepareTempWorkDir(t *testing.T) (*workdir.WorkDir, func()) {
	t.Helper()
	wd, taskErr := workdir.Prepare("executor-test", "")
	require.Nil(t, taskErr)
	return wd, func() { _ = wd.Cleanup() }
}

// testLogger returns a logger whose records are discarded (the process-wide
// logger stays at its default level, which suppresses everything below error).
func testLogger() log.Logger {
	return log.GetLogger().WithField("test", true)
}

// syncBuffer is a bytes.Buffer safe for the two concurrent output collectors.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ----------- BuildArgs tests -----------

// fullCapability reports support for every namespace the isolation probes.
var fullCapability = capability.Capability{
	Supported:                 true,
	MinKernelSatisfied:        true,
	UserNamespaceAvailable:    true,
	CgroupNamespaceAvailable:  true,
	PIDNamespaceAvailable:     true,
	IPCNamespaceAvailable:     true,
	UTSNamespaceAvailable:     true,
	MountNamespaceAvailable:   true,
	NetworkNamespaceAvailable: true,
}

// overrideCapability substitutes the runtime capability probe with a canned
// result and returns a restore function. Must be called non-parallel (the
// package variable is global).
func overrideCapability(c capability.Capability) func() {
	orig := detectIsolationCapability
	detectIsolationCapability = func() capability.Capability { return c }
	return func() { detectIsolationCapability = orig }
}

func TestBuildArgs_DefaultIsolationFlagsPresentWhenFullySupported(t *testing.T) {
	restore := overrideCapability(fullCapability)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{}, wd, nil, nil)
	args := e.BuildArgs()

	// Every default isolation flag must be emitted when the kernel supports
	// all namespaces. The unconditional flags come first, followed by the
	// per-namespace flags.
	assert.True(t, containsSubsequence(args, []string{"--new-session", "--die-with-parent"}),
		"unconditional isolation flags must be emitted contiguously, got: %v", args)
	// --disable-userns is paired with --unshare-user (bwrap requires it) and
	// must follow it immediately.
	assert.True(t, containsSubsequence(args, []string{"--unshare-user", "--disable-userns"}),
		"--disable-userns must be emitted together with --unshare-user, got: %v", args)
	for _, flag := range []string{
		"--unshare-user", "--unshare-pid", "--unshare-ipc",
		"--unshare-uts", "--unshare-cgroup", "--unshare-net",
	} {
		assert.Contains(t, args, flag)
	}
	// bwrap unshares the mount namespace unconditionally; --unshare-mount is
	// not a valid bwrap option and must never be emitted.
	assert.NotContains(t, args, "--unshare-mount")
	assert.True(t, containsSubsequence(args, []string{"--proc", "/proc"}))
	assert.True(t, containsSubsequence(args, []string{"--dev", "/dev"}))
	assert.True(t, containsSubsequence(args, []string{"--tmpfs", "/tmp"}))
	assert.True(t, containsSubsequence(args, []string{"--tmpfs", "/run"}))
	assert.True(t, containsSubsequence(args, []string{"--hostname", "confine"}))
	// --unshare-all must no longer be emitted: namespace flags are individual.
	assert.NotContains(t, args, "--unshare-all")
}

func TestBuildArgs_UnsupportedDefaultIsolationFlagsOmitted(t *testing.T) {
	restore := overrideCapability(capability.Capability{
		UserNamespaceAvailable:    false,
		CgroupNamespaceAvailable:  false,
		PIDNamespaceAvailable:     false,
		IPCNamespaceAvailable:     false,
		UTSNamespaceAvailable:     false,
		MountNamespaceAvailable:   false,
		NetworkNamespaceAvailable: false,
	})
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{}, wd, nil, nil)
	args := e.BuildArgs()

	// Unsupported default isolation items are omitted (partial isolation);
	// the unconditional flags stay. --disable-userns is omitted together with
	// --unshare-user, since bwrap rejects it without a user namespace.
	for _, flag := range []string{
		"--unshare-user", "--disable-userns", "--unshare-mount", "--unshare-pid", "--unshare-ipc",
		"--unshare-uts", "--unshare-cgroup", "--unshare-net",
		"--proc", "--dev", "--tmpfs", "--hostname", "--share-net",
	} {
		assert.NotContains(t, args, flag, "unsupported isolation flag %q must be omitted, got: %v", flag, args)
	}
	assert.Contains(t, args, "--new-session")
	assert.Contains(t, args, "--die-with-parent")
}

func TestBuildArgs_ProcMountRequiresPidAndMountNamespace(t *testing.T) {
	// Mount namespace available but PID namespace missing: --proc must be
	// omitted together with --unshare-pid.
	c := fullCapability
	c.PIDNamespaceAvailable = false
	restore := overrideCapability(c)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{}, wd, nil, nil)
	args := e.BuildArgs()

	assert.NotContains(t, args, "--unshare-pid")
	assert.NotContains(t, args, "--proc")
	// Mount-dependent mounts remain (bwrap unshares the mount namespace
	// unconditionally, so no --unshare-mount flag is emitted).
	assert.NotContains(t, args, "--unshare-mount")
	assert.True(t, containsSubsequence(args, []string{"--dev", "/dev"}))
}

func TestBuildArgs_NetworkUnshareOmittedWithoutNetNamespace(t *testing.T) {
	c := fullCapability
	c.NetworkNamespaceAvailable = false
	restore := overrideCapability(c)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	// Default (unshare) network isolation degrades to no flag at all.
	e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{Networks: "unshare"}, wd, nil, nil)
	args := e.BuildArgs()
	assert.NotContains(t, args, "--unshare-net")
	assert.NotContains(t, args, "--share-net")
}

func TestBuildArgs_PathMountMapping(t *testing.T) {
	restore := overrideCapability(fullCapability)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	cfg := model.IsolationConfig{
		ReadonlyPaths: []string{"/usr", "/etc"},
		WritablePaths: []string{"/data"},
		HiddenPaths:   []string{"/secret", "/root/.ssh"},
	}
	e := NewExecutor("/opt/isolation/bwrap", cfg, wd, nil, nil)
	args := e.BuildArgs()

	// ReadonlyPaths -> --ro-bind <path> <path>.
	assert.True(t, containsSubsequence(args, []string{"--ro-bind", "/usr", "/usr"}))
	assert.True(t, containsSubsequence(args, []string{"--ro-bind", "/etc", "/etc"}))

	// WritablePaths -> --bind <path> <path>.
	assert.True(t, containsSubsequence(args, []string{"--bind", "/data", "/data"}))

	// HiddenPaths must not appear in any argument.
	for _, arg := range args {
		assert.NotEqual(t, "/secret", arg, "HiddenPaths must not be mounted")
		assert.NotEqual(t, "/root/.ssh", arg, "HiddenPaths must not be mounted")
	}
}

func TestBuildArgs_NetworkShareAppendsShareNet(t *testing.T) {
	restore := overrideCapability(fullCapability)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{Networks: "share"}, wd, nil, nil)
	args := e.BuildArgs()
	assert.Contains(t, args, "--share-net")
}

func TestBuildArgs_NetworkUnshareOmitsShareNet(t *testing.T) {
	restore := overrideCapability(fullCapability)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	for _, mode := range []string{"", "unshare"} {
		e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{Networks: mode}, wd, nil, nil)
		args := e.BuildArgs()
		assert.NotContains(t, args, "--share-net",
			"Networks=%q must not append --share-net", mode)
	}
}

func TestBuildArgs_ScriptExecutedFromFileNotShellC(t *testing.T) {
	restore := overrideCapability(fullCapability)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{}, wd, nil, nil)
	args := e.BuildArgs()

	// Script is executed as `-- /bin/sh /workspace/script.sh`, never via sh -c.
	assert.True(t, containsSubsequence(args, []string{"--", "/bin/sh", "/workspace/script.sh"}),
		"script must be executed from a file, got: %v", args)
	assert.NotContains(t, args, "-c", "script must not be executed via sh -c")

	// The command terminator "--" must be the last option before the program.
	require.GreaterOrEqual(t, len(args), 3)
	assert.Equal(t, []string{"--", "/bin/sh", "/workspace/script.sh"}, args[len(args)-3:])
}

func TestBuildArgs_DefaultWorkspaceEnvAndChdir(t *testing.T) {
	restore := overrideCapability(fullCapability)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{}, wd, nil, nil)
	args := e.BuildArgs()

	// Unspecified working directory -> HOME/PWD/chdir pinned to /workspace.
	assert.True(t, containsSubsequence(args, []string{"--setenv", "HOME", "/workspace"}))
	assert.True(t, containsSubsequence(args, []string{"--setenv", "PWD", "/workspace"}))
	assert.True(t, containsSubsequence(args, []string{"--chdir", "/workspace"}))
	// The host working directory is bind-mounted at /workspace.
	assert.True(t, containsSubsequence(args, []string{"--bind", wd.HostPath(), "/workspace"}))
}

func TestBuildArgs_SpecifiedWorkingDirectory(t *testing.T) {
	restore := overrideCapability(fullCapability)
	defer restore()

	wd, taskErr := workdir.Prepare("executor-specified", "/opt/job")
	require.Nil(t, taskErr)
	require.False(t, wd.IsTemporary())

	e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{}, wd, nil, nil)
	args := e.BuildArgs()

	assert.True(t, containsSubsequence(args, []string{"--bind", "/opt/job", "/opt/job"}))
	assert.True(t, containsSubsequence(args, []string{"--setenv", "HOME", "/opt/job"}))
	assert.True(t, containsSubsequence(args, []string{"--setenv", "PWD", "/opt/job"}))
	assert.True(t, containsSubsequence(args, []string{"--chdir", "/opt/job"}))
	assert.Equal(t, "/opt/job/script.sh", e.IsolationScriptPath())
}

// ----------- Execute: user-configured feature validation -----------

func TestExecute_NetworkShareWithoutNetNamespaceRejected(t *testing.T) {
	c := fullCapability
	c.NetworkNamespaceAvailable = false
	restore := overrideCapability(c)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{Networks: "share"}, wd, nil, nil)
	exitCode, status, taskErr := e.Execute(testLogger(), 10)

	assert.Equal(t, 1, exitCode)
	assert.Equal(t, StatusFail, status)
	require.NotNil(t, taskErr)
	assert.Equal(t, "IsolationSetupFailed", taskErr.SubCode)
	assert.Contains(t, taskErr.Message, "network namespace")
}

func TestExecute_PathMountsWithoutMountNamespaceRejected(t *testing.T) {
	c := fullCapability
	c.MountNamespaceAvailable = false
	restore := overrideCapability(c)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	for _, cfg := range []model.IsolationConfig{
		{ReadonlyPaths: []string{"/usr"}},
		{WritablePaths: []string{"/data"}},
		{HiddenPaths: []string{"/secret"}},
	} {
		e := NewExecutor("/opt/isolation/bwrap", cfg, wd, nil, nil)
		taskErr := e.validateConfiguredFeatures()
		require.NotNil(t, taskErr, "config %+v must be rejected without mount namespace", cfg)
		assert.Equal(t, "IsolationSetupFailed", taskErr.SubCode)
		assert.Contains(t, taskErr.Message, "mount namespace")
	}
}

func TestValidateConfiguredFeatures_SupportedFeaturesAccepted(t *testing.T) {
	restore := overrideCapability(fullCapability)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	cfg := model.IsolationConfig{
		Networks:      "share",
		ReadonlyPaths: []string{"/usr"},
		WritablePaths: []string{"/data"},
		HiddenPaths:   []string{"/secret"},
	}
	e := NewExecutor("/opt/isolation/bwrap", cfg, wd, nil, nil)
	assert.Nil(t, e.validateConfiguredFeatures())
}

func TestValidateConfiguredFeatures_DefaultsAcceptedWithoutNamespaces(t *testing.T) {
	// No user-configured features: nothing to reject even when the kernel
	// supports no namespace at all (default isolation degrades silently).
	restore := overrideCapability(capability.Capability{})
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	e := NewExecutor("/opt/isolation/bwrap", model.IsolationConfig{}, wd, nil, nil)
	assert.Nil(t, e.validateConfiguredFeatures())
}

// ----------- SyncRun / runAndCollect tests -----------

func TestRunAndCollect_StreamsStdoutAndStderrToTheirOwnSinks(t *testing.T) {
	var stdout, stderr syncBuffer
	e := &Executor{stdout: &stdout, stderr: &stderr}
	cmd := exec.Command("/bin/sh", "-c", "echo stdout_marker; echo stderr_marker 1>&2")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	exitCode, status, err := e.runAndCollect(testLogger(), cmd, 10)

	assert.Equal(t, 0, exitCode)
	assert.Equal(t, StatusSuccess, status)
	assert.NoError(t, err)

	assert.Equal(t, "stdout_marker\n", stdout.String())
	assert.Equal(t, "stderr_marker\n", stderr.String())

	// The observers must mirror what was streamed, so classification can tell a
	// bwrap setup failure apart from a script error.
	assert.Equal(t, len("stdout_marker\n"), e.stdoutObserved.length)
	assert.Equal(t, len("stderr_marker\n"), e.stderrObserved.length)
	assert.Equal(t, "stderr_marker\n", string(e.stderrObserved.head))
}

func TestRunAndCollect_NilSinksAreTolerated(t *testing.T) {
	e := &Executor{}
	cmd := exec.Command("/bin/sh", "-c", "echo out; echo err 1>&2")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	exitCode, status, err := e.runAndCollect(testLogger(), cmd, 10)

	assert.Equal(t, 0, exitCode)
	assert.Equal(t, StatusSuccess, status)
	assert.NoError(t, err)
	// Output is still observed even when it is discarded.
	assert.Equal(t, len("out\n"), e.stdoutObserved.length)
}

func TestRunAndCollect_NonZeroExitCode(t *testing.T) {
	e := &Executor{}
	cmd := exec.Command("/bin/sh", "-c", "exit 42")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	exitCode, status, err := e.runAndCollect(testLogger(), cmd, 10)

	assert.Equal(t, 42, exitCode)
	assert.Equal(t, StatusSuccess, status)
	// Error should be an *exec.ExitError (raw, for classifyExitResult).
	assert.Error(t, err)
	var exitErr *exec.ExitError
	assert.True(t, errors.As(err, &exitErr))
}

func TestRunAndCollect_TimeoutKillsProcessTree(t *testing.T) {
	var stdout syncBuffer
	e := &Executor{stdout: &stdout}
	// Launch a shell that spawns a background child (sleep); both are in the
	// same process group thanks to Setpgid.
	cmd := exec.Command("/bin/sh", "-c", "sleep 30 & echo $!; wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	start := time.Now()
	exitCode, status, err := e.runAndCollect(testLogger(), cmd, 1)
	elapsed := time.Since(start)

	assert.Equal(t, 1, exitCode)
	assert.Equal(t, StatusTimeout, status)
	// On timeout the wait error is from the killed process.
	assert.Error(t, err)
	// Should return promptly — not after the full 30s sleep.
	assert.Less(t, elapsed, 5*time.Second, "timeout should kill the process promptly")

	// Verify the background sleep child (reported via stdout) is also gone.
	childPidStr := strings.TrimSpace(stdout.String())
	if childPidStr != "" {
		childPid, convErr := strconv.Atoi(childPidStr)
		if convErr == nil && childPid > 0 {
			// Give a small grace period for the kernel to clean up.
			time.Sleep(100 * time.Millisecond)
			// Kill(pid, 0) == ESRCH means the process no longer exists.
			killErr := syscall.Kill(childPid, 0)
			assert.ErrorIs(t, killErr, syscall.ESRCH,
				"background child (pid %d) should have been killed", childPid)
		}
	}
}

func TestRunAndCollect_StartFailure(t *testing.T) {
	e := &Executor{}
	cmd := exec.Command("/nonexistent/binary")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	exitCode, status, err := e.runAndCollect(testLogger(), cmd, 10)

	assert.Equal(t, 1, exitCode)
	assert.Equal(t, StatusFail, status)
	assert.Error(t, err)
}

func TestRunAndCollect_StreamsEveryChunkInOrder(t *testing.T) {
	var stdout syncBuffer
	e := &Executor{stdout: &stdout}
	// Generate multiple lines to produce several chunks.
	cmd := exec.Command("/bin/sh", "-c", "for i in 1 2 3 4 5; do echo line$i; done")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	exitCode, status, _ := e.runAndCollect(testLogger(), cmd, 10)

	assert.Equal(t, 0, exitCode)
	assert.Equal(t, StatusSuccess, status)
	assert.Equal(t, "line1\nline2\nline3\nline4\nline5\n", stdout.String())
}

func TestSyncRun_PassesSeccompFilterToTheChild(t *testing.T) {
	restore := overrideCapability(fullCapability)
	defer restore()

	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	// /bin/true stands in for bwrap: SyncRun must accept the filter fd and wire
	// it as the first extra file without the child needing to read it.
	e := NewExecutor("/bin/true", model.IsolationConfig{}, wd, nil, nil)
	filter, ferr := seccomp.CreateSeccompFd()
	require.NoError(t, ferr)
	defer filter.Close()

	exitCode, status, runErr := e.SyncRun(testLogger(), 10, filter)
	assert.Equal(t, 0, exitCode)
	assert.Equal(t, StatusSuccess, status)
	assert.NoError(t, runErr)
	// The fd number referenced by --seccomp must match the ExtraFiles slot.
	assert.Equal(t, firstExtraFileFd, e.seccompChildFd)
	assert.True(t, containsSubsequence(e.BuildArgs(),
		[]string{"--seccomp", strconv.Itoa(firstExtraFileFd)}))
}
