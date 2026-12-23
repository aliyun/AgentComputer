package workdir

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPrepareTemporaryWorkDir verifies that an unspecified working directory is
// created under tmpBaseDir with 0700 permission, mapped to /workspace, produces
// the expected bwrap arguments, and is removed by Cleanup.
func TestPrepareTemporaryWorkDir(t *testing.T) {
	base := t.TempDir()
	orig := tmpBaseDir
	tmpBaseDir = base
	defer func() { tmpBaseDir = orig }()

	wd, taskErr := Prepare("submission-123", "")
	require.Nil(t, taskErr)
	require.NotNil(t, wd)

	assert.True(t, wd.IsTemporary())
	assert.Equal(t, "/workspace", wd.IsolationPath())
	assert.Equal(t, IsolationWorkspacePath, wd.IsolationPath())

	// Host path lives under tmpBaseDir with the confine-<taskId>- prefix.
	assert.Equal(t, base, filepath.Dir(wd.HostPath()))
	assert.True(t, strings.HasPrefix(filepath.Base(wd.HostPath()), "confine-submission-123-"))

	// Directory exists and is restricted to the current user (0700).
	info, err := os.Stat(wd.HostPath())
	require.NoError(t, err)
	assert.True(t, info.IsDir())
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	// bwrap arguments pin the mount, HOME/PWD and chdir to /workspace.
	assert.Equal(t, []string{"--bind", wd.HostPath(), "/workspace"}, wd.BindArgs())
	assert.Equal(t, []string{"--setenv", "HOME", "/workspace", "--setenv", "PWD", "/workspace"}, wd.SetenvArgs())
	assert.Equal(t, []string{"--chdir", "/workspace"}, wd.ChdirArgs())

	// Cleanup removes the temporary directory.
	require.NoError(t, wd.Cleanup())
	_, err = os.Stat(wd.HostPath())
	assert.True(t, os.IsNotExist(err))
}

// TestPrepareSpecifiedWorkDir verifies that a caller-provided working directory
// is used as-is (mounted at the same path) and is never removed by Cleanup.
func TestPrepareSpecifiedWorkDir(t *testing.T) {
	dir := t.TempDir()

	wd, taskErr := Prepare("submission-abc", dir)
	require.Nil(t, taskErr)
	require.NotNil(t, wd)

	assert.False(t, wd.IsTemporary())
	assert.Equal(t, dir, wd.HostPath())
	assert.Equal(t, dir, wd.IsolationPath())
	assert.Equal(t, []string{"--bind", dir, dir}, wd.BindArgs())
	assert.Equal(t, []string{"--setenv", "HOME", dir, "--setenv", "PWD", dir}, wd.SetenvArgs())
	assert.Equal(t, []string{"--chdir", dir}, wd.ChdirArgs())

	// Cleanup must not remove a caller-provided directory.
	require.NoError(t, wd.Cleanup())
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}

// TestPrepareCreateFailureMapsToSetupFailed verifies that a failure to create
// the temporary directory is mapped to the IsolationSetupFailed error.
func TestPrepareCreateFailureMapsToSetupFailed(t *testing.T) {
	orig := tmpBaseDir
	// A non-existent base directory makes os.Mkdir fail with ENOENT.
	tmpBaseDir = filepath.Join(t.TempDir(), "missing-parent")
	defer func() { tmpBaseDir = orig }()

	wd, taskErr := Prepare("submission-x", "")
	assert.Nil(t, wd)
	require.NotNil(t, taskErr)
	assert.Equal(t, "IsolationError", taskErr.Code)
	assert.Equal(t, "IsolationSetupFailed", taskErr.SubCode)
}

// TestCleanupNilReceiver verifies Cleanup tolerates a nil *WorkDir.
func TestCleanupNilReceiver(t *testing.T) {
	var wd *WorkDir
	assert.NoError(t, wd.Cleanup())
}

// TestDescribeCreatesNothing verifies that Describe reports the same mapping as
// Prepare without touching the file system (it backs the --dry-run mode).
func TestDescribeCreatesNothing(t *testing.T) {
	base := t.TempDir()
	orig := tmpBaseDir
	tmpBaseDir = base
	defer func() { tmpBaseDir = orig }()

	wd := Describe("submission-dry", "")
	require.NotNil(t, wd)
	assert.True(t, wd.IsTemporary())
	assert.Equal(t, IsolationWorkspacePath, wd.IsolationPath())
	assert.Equal(t, base, filepath.Dir(wd.HostPath()))
	assert.True(t, strings.HasPrefix(filepath.Base(wd.HostPath()), "confine-submission-dry-"))

	entries, err := os.ReadDir(base)
	require.NoError(t, err)
	assert.Empty(t, entries, "Describe must not create a working directory")
}

// TestDescribeSpecifiedWorkDir verifies Describe mirrors a caller-provided
// working directory exactly as Prepare does.
func TestDescribeSpecifiedWorkDir(t *testing.T) {
	wd := Describe("submission-dry", "/opt/job")
	require.NotNil(t, wd)
	assert.False(t, wd.IsTemporary())
	assert.Equal(t, "/opt/job", wd.HostPath())
	assert.Equal(t, "/opt/job", wd.IsolationPath())
	assert.Equal(t, []string{"--bind", "/opt/job", "/opt/job"}, wd.BindArgs())
}

// TestPrepareChmodFailureMapsToSetupFailed verifies that a failure to Chmod the
// temporary directory is mapped to the IsolationSetupFailed error.
func TestPrepareChmodFailureMapsToSetupFailed(t *testing.T) {
	base := t.TempDir()
	orig := tmpBaseDir
	tmpBaseDir = base
	defer func() { tmpBaseDir = orig }()

	patches := gomonkey.ApplyFunc(os.Chmod, func(name string, mode os.FileMode) error {
		return os.ErrPermission
	})
	defer patches.Reset()

	wd, taskErr := Prepare("submission-chmod", "")
	assert.Nil(t, wd)
	require.NotNil(t, taskErr)
	assert.Equal(t, "IsolationError", taskErr.Code)
	assert.Equal(t, "IsolationSetupFailed", taskErr.SubCode)

	// The partially-created directory should have been removed.
	entries, _ := os.ReadDir(base)
	assert.Empty(t, entries, "partial directory should be cleaned up on Chmod failure")
}

// TestCleanupRemoveAllError verifies that a RemoveAll failure is returned as an error.
func TestCleanupRemoveAllError(t *testing.T) {
	// Use os.MkdirTemp instead of t.TempDir to avoid t.TempDir cleanup
	// conflicts with the gomonkey patch on os.RemoveAll.
	base, err := os.MkdirTemp("", "workdir-test-*")
	require.NoError(t, err)
	defer os.RemoveAll(base)

	orig := tmpBaseDir
	tmpBaseDir = base
	defer func() { tmpBaseDir = orig }()

	wd, taskErr := Prepare("submission-rm", "")
	require.Nil(t, taskErr)
	require.NotNil(t, wd)
	require.True(t, wd.IsTemporary())

	// Make RemoveAll fail by patching it.
	patches := gomonkey.ApplyFunc(os.RemoveAll, func(path string) error {
		return os.ErrPermission
	})

	err = wd.Cleanup()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "remove isolation working directory")

	// Restore RemoveAll before cleaning up.
	patches.Reset()
	_ = wd.Cleanup()
}
