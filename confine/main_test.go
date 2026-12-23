//go:build linux

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aliyun/AgentComputer/confine/internal/isolationerr"
)

// requireBwrap skips the test when no usable bwrap is installed, so the suite
// still runs on a machine without bubblewrap.
func requireBwrap(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap is not installed")
	}
	return path
}

// systemBinds returns the read-only mounts a script needs to find a shell: the
// isolation mounts nothing from the host root by default.
func systemBinds(t *testing.T) []string {
	t.Helper()
	var args []string
	for _, dir := range []string{"/usr", "/bin", "/lib", "/lib64", "/sbin"} {
		if _, err := os.Lstat(dir); err == nil {
			args = append(args, "--ro-bind", dir)
		}
	}
	return args
}

// runTool invokes the tool exactly as main does and returns its exit code plus
// the captured stdout/stderr.
func runTool(argv ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(argv, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestReportIsolationErrorPreservesExitStatus(t *testing.T) {
	cases := []struct {
		name  string
		err   *isolationerr.Error
		field string
		want  string
		code  int
	}{
		{"unavailable", isolationerr.NewUnavailable("no bwrap"), "", "confine: IsolationUnavailable: no bwrap\n", 125},
		{"setup failed", isolationerr.NewSetupFailed("bad path"), "ReadonlyPaths", "confine: IsolationSetupFailed: invalid ReadonlyPaths: bad path\n", 125},
		{"seccomp failed", isolationerr.NewSeccompFailed("no filter"), "", "confine: IsolationSeccompFailed: no filter\n", 125},
		{"seccomp violation", isolationerr.NewSeccompViolation("killed"), "", "confine: IsolationSeccompViolation: killed\n", 125},
		{"timeout", isolationerr.NewTimeout("too slow"), "", "confine: IsolationTimeout: too slow\n", 124},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			assert.Equal(t, tc.code, reportIsolationError(&stderr, tc.err, tc.field))
			assert.Equal(t, tc.want, stderr.String())
		})
	}
}

func TestRun_UsageErrorExitsTwo(t *testing.T) {
	code, _, stderr := runTool("--nope")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "confine:")
}

func TestRun_VersionExitsZero(t *testing.T) {
	code, _, stderr := runTool("--version")
	assert.Equal(t, 0, code)
	assert.Contains(t, stderr, version)
}

func TestRun_HelpExitsZero(t *testing.T) {
	code, _, stderr := runTool("-h")
	assert.Equal(t, 0, code)
	assert.Contains(t, stderr, "Usage:")
}

func TestRun_RejectedConfigurationExits125(t *testing.T) {
	cases := []struct {
		name  string
		argv  []string
		field string
	}{
		{"relative path", []string{"--ro-bind", "relative/path", "-c", "true"}, "ReadonlyPaths"},
		{"reserved path", []string{"--bind", "/tmp", "-c", "true"}, "WritablePaths"},
		{"unknown network mode", []string{"--network", "bogus", "-c", "true"}, "Networks"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runTool(tc.argv...)
			assert.Equal(t, exitIsolationFail, code)
			assert.Contains(t, stderr, "IsolationSetupFailed")
			assert.Contains(t, stderr, "invalid "+tc.field)
		})
	}
}

func TestRun_UnavailableBwrapExits125(t *testing.T) {
	code, _, stderr := runTool("--bwrap", "/nonexistent/bwrap", "-c", "true")
	assert.Equal(t, exitIsolationFail, code)
	assert.Contains(t, stderr, "IsolationUnavailable")
}

func TestRun_DryRunPrintsTheCommandLine(t *testing.T) {
	bwrap := requireBwrap(t)

	code, stdout, stderr := runTool("--dry-run", "--bwrap", bwrap,
		"--ro-bind", "/usr", "--bind", "/var/tmp", "--hide", "/root",
		"-c", "echo hi")
	require.Equal(t, 0, code, "stderr: %s", stderr)

	line := strings.TrimSpace(stdout)
	assert.True(t, strings.HasPrefix(line, bwrap+" "), "command line must start with bwrap: %s", line)
	// Mandatory isolation and the mapped paths are visible, and nothing was run.
	for _, fragment := range []string{
		"--die-with-parent", "--new-session",
		"--ro-bind /usr /usr", "--bind /var/tmp /var/tmp",
		"-- /bin/sh /workspace/script.sh",
	} {
		assert.Contains(t, line, fragment)
	}
	// A hidden path is never mounted, and the script content never reaches the
	// command line.
	assert.NotContains(t, line, "/root")
	assert.NotContains(t, line, "echo hi")
}

func TestRun_ScriptExitCodeIsPassedThrough(t *testing.T) {
	requireBwrap(t)

	for _, tc := range []struct {
		script string
		code   int
	}{
		{"exit 2", 2},
		{"exit 42", 42},
		{"exit 124", 124},
		{"exit 125", 125},
	} {
		t.Run(tc.script, func(t *testing.T) {
			argv := append(systemBinds(t), "-c", tc.script)
			code, _, stderr := runTool(argv...)
			assert.Equal(t, tc.code, code, "stderr: %s", stderr)
		})
	}
}

func TestRun_ScriptOutputIsStreamedToStdoutAndStderr(t *testing.T) {
	requireBwrap(t)

	argv := append(systemBinds(t), "-c", "echo out; echo err 1>&2")
	code, stdout, stderr := runTool(argv...)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, "out\n", stdout)
	assert.Contains(t, stderr, "err\n")
}

func TestRun_TimeoutExits124(t *testing.T) {
	requireBwrap(t)

	argv := append(systemBinds(t), "-t", "1", "-c", "sleep 30")
	code, _, stderr := runTool(argv...)
	assert.Equal(t, exitTimeout, code)
	assert.Contains(t, stderr, "IsolationTimeout")
}

func TestRun_ReadonlyBindIsNotWritable(t *testing.T) {
	requireBwrap(t)

	dir := t.TempDir()
	argv := append(systemBinds(t), "--ro-bind", dir, "-c", "touch "+dir+"/created")
	code, _, stderr := runTool(argv...)

	assert.NotEqual(t, 0, code)
	assert.Contains(t, stderr, "Read-only file system")
	_, err := os.Stat(filepath.Join(dir, "created"))
	assert.True(t, os.IsNotExist(err), "a read-only mount must not be modified")
}

func TestRun_WritableBindReachesTheHost(t *testing.T) {
	requireBwrap(t)

	dir := t.TempDir()
	argv := append(systemBinds(t), "--bind", dir, "-c", "echo written > "+dir+"/created")
	code, _, stderr := runTool(argv...)
	require.Equal(t, 0, code, "stderr: %s", stderr)

	content, err := os.ReadFile(filepath.Join(dir, "created"))
	require.NoError(t, err)
	assert.Equal(t, "written\n", string(content))
}

func TestRun_HiddenPathIsInvisible(t *testing.T) {
	requireBwrap(t)

	// A hidden path is never bind-mounted, so it stays invisible inside the
	// fresh mount namespace while an explicitly bound sibling shows up.
	hidden := t.TempDir()
	visible := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(hidden, "secret"), []byte("s"), 0o600))

	argv := append(systemBinds(t), "--bind", visible, "--hide", hidden,
		"-c", "ls "+visible+" && ls "+hidden)
	code, _, stderr := runTool(argv...)

	assert.NotEqual(t, 0, code)
	assert.Contains(t, stderr, "No such file or directory")
}

func TestRun_HiddenPathCannotHideInsideAMountedParent(t *testing.T) {
	requireBwrap(t)

	// HiddenPaths only means "not mounted": a directory reachable through a
	// mounted parent stays visible, so hiding a subpath of ReadonlyPaths has no
	// effect. Pin the limitation down instead of promising more.
	if _, err := os.Stat("/usr/share"); err != nil {
		t.Skip("/usr/share does not exist")
	}
	argv := append(systemBinds(t), "--hide", "/usr/share", "-c", "ls -d /usr/share")
	code, stdout, stderr := runTool(argv...)

	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stdout, "/usr/share")
}

func TestRun_ScriptFromWorkingDirectoryIsOwnerOnly(t *testing.T) {
	requireBwrap(t)

	dir := t.TempDir()
	// The script runs from a file in the working directory; assert on its
	// permission from inside the isolated environment, where the same file is visible.
	argv := append(systemBinds(t), "-w", dir, "-c", "stat -c %a "+dir+"/script.sh")
	code, stdout, stderr := runTool(argv...)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, "600\n", stdout)
}

func TestRun_SeccompDeniesBannedSyscall(t *testing.T) {
	requireBwrap(t)

	// unshare(2) is denied by the seccomp baseline, so a nested namespace
	// cannot be created from inside the isolated environment.
	if _, err := exec.LookPath("unshare"); err != nil {
		t.Skip("unshare(1) is not installed")
	}
	argv := append(systemBinds(t), "-c", "unshare -U true")
	code, _, stderr := runTool(argv...)

	assert.NotEqual(t, 0, code)
	assert.Contains(t, stderr, "Operation not permitted")
}
