//go:build linux

package runner

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aliyun/AgentComputer/confine/model"
)

func TestWriteScript(t *testing.T) {
	t.Run("writes owner-only content", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), scriptFileName)
		require.Nil(t, writeScript(path, "echo hi\n"))

		content, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "echo hi\n", string(content))

		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})

	t.Run("unwritable target maps to IsolationSetupFailed", func(t *testing.T) {
		taskErr := writeScript("/nonexistent/dir/script.sh", "true")
		require.NotNil(t, taskErr)
		assert.Equal(t, "IsolationSetupFailed", taskErr.SubCode)
	})
}

func TestBuildArgsFor(t *testing.T) {
	restore := overrideCapability(fullCapability)
	defer restore()

	t.Run("describes the command line without touching the disk", func(t *testing.T) {
		bwrapPath, args, taskErr := BuildArgsFor(Request{
			ID:        "dry",
			BwrapPath: "/bin/true",
			Isolation: model.IsolationConfig{ReadonlyPaths: []string{"/usr"}},
			Script:    "echo hi",
		})
		require.Nil(t, taskErr)
		assert.Equal(t, "/bin/true", bwrapPath)
		assert.True(t, containsSubsequence(args, []string{"--ro-bind", "/usr", "/usr"}))
		assert.True(t, containsSubsequence(args, []string{"--", shellInterpreter, "/workspace/" + scriptFileName}))
		// The script content never reaches the command line.
		for _, arg := range args {
			assert.NotEqual(t, "echo hi", arg)
		}

		// No working directory may be created for a dry run.
		matches, err := filepath.Glob("/tmp/confine-dry-*")
		require.NoError(t, err)
		assert.Empty(t, matches, "dry run must not create a working directory")
	})

	t.Run("rejects an invalid configuration", func(t *testing.T) {
		_, _, taskErr := BuildArgsFor(Request{Isolation: model.IsolationConfig{Networks: "bogus"}})
		require.NotNil(t, taskErr)
		assert.Equal(t, "IsolationSetupFailed", taskErr.SubCode)
	})

	t.Run("reports an unusable bwrap", func(t *testing.T) {
		_, _, taskErr := BuildArgsFor(Request{BwrapPath: "/nonexistent/bwrap"})
		require.NotNil(t, taskErr)
		assert.Equal(t, "IsolationUnavailable", taskErr.SubCode)
	})
}

// systemPaths lists the host directories that must be visible read-only for the
// shell (and its dynamic loader) to run inside the isolated environment. Only existing paths
// are returned, so the list adapts to the host layout.
func systemPaths(t *testing.T) []string {
	t.Helper()
	var paths []string
	for _, dir := range []string{"/usr", "/bin", "/lib", "/lib64", "/sbin"} {
		if _, err := os.Lstat(dir); err == nil {
			paths = append(paths, dir)
		}
	}
	return paths
}

func TestRun_RemovesTheTemporaryWorkingDirectory(t *testing.T) {
	if _, err := exec.LookPath(bwrapBinaryName); err != nil {
		t.Skip("bwrap is not installed")
	}

	var stdout bytes.Buffer
	// The script prints the working directory it runs in; the system paths are
	// bound so the shell exists inside the isolated environment.
	result := Run(testLogger(), Request{
		ID:        "cleanup",
		Isolation: model.IsolationConfig{ReadonlyPaths: systemPaths(t)},
		Script:    "pwd\n",
		Stdout:    &stdout,
		Timeout:   30,
	})
	require.Nil(t, result.Err)
	assert.Equal(t, 0, result.ExitCode)
	assert.Equal(t, StatusSuccess, result.Status)
	assert.Equal(t, "/workspace\n", stdout.String())

	// No temporary working directory may survive the run.
	matches, err := filepath.Glob("/tmp/confine-cleanup-*")
	require.NoError(t, err)
	assert.Empty(t, matches, "temporary working directory must be removed")
}

func TestRun_KeepsACallerProvidedWorkingDirectory(t *testing.T) {
	if _, err := exec.LookPath(bwrapBinaryName); err != nil {
		t.Skip("bwrap is not installed")
	}

	dir := t.TempDir()
	result := Run(testLogger(), Request{
		ID:               "keep",
		Isolation:        model.IsolationConfig{ReadonlyPaths: systemPaths(t)},
		Script:           "true\n",
		WorkingDirectory: dir,
		Timeout:          30,
	})
	require.Nil(t, result.Err)
	assert.Equal(t, 0, result.ExitCode)

	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.True(t, info.IsDir(), "a caller-provided working directory must survive the run")
}

func TestRun_ReportsTheOffendingConfigurationField(t *testing.T) {
	result := Run(testLogger(), Request{
		Isolation: model.IsolationConfig{ReadonlyPaths: []string{"relative"}},
		Script:    "true",
	})
	require.NotNil(t, result.Err)
	assert.Equal(t, "ReadonlyPaths", result.InvalidField)
	assert.Equal(t, StatusFail, result.Status)
	assert.Equal(t, 1, result.ExitCode)
}
