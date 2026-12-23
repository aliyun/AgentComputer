//go:build linux

package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecutableDir(t *testing.T) {
	dir, err := executableDir()
	require.NoError(t, err)
	assert.NotEmpty(t, dir)

	// The directory should contain the test binary.
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}

func TestIsExecutableFile(t *testing.T) {
	t.Run("regular executable file returns true", func(t *testing.T) {
		// /bin/sh is always executable on Linux
		assert.True(t, isExecutableFile("/bin/sh"))
	})

	t.Run("non-existent path returns false", func(t *testing.T) {
		assert.False(t, isExecutableFile("/nonexistent/path/to/file"))
	})

	t.Run("directory returns false", func(t *testing.T) {
		dir := t.TempDir()
		assert.False(t, isExecutableFile(dir))
	})

	t.Run("non-executable regular file returns false", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "notexec")
		require.NoError(t, os.WriteFile(file, []byte("data"), 0o600))
		assert.False(t, isExecutableFile(file))
	})

	t.Run("executable regular file returns true", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "exec")
		require.NoError(t, os.WriteFile(file, []byte("data"), 0o755))
		assert.True(t, isExecutableFile(file))
	})
}

func TestFindBwrap(t *testing.T) {
	// Neutralize the environment variable for every subtest that does not set
	// it explicitly, so a developer's shell cannot influence the result.
	t.Setenv(BwrapPathEnv, "")

	t.Run("explicit path wins", func(t *testing.T) {
		explicit := filepath.Join(t.TempDir(), "my-bwrap")
		require.NoError(t, os.WriteFile(explicit, []byte("#!/bin/sh\n"), 0o755))

		path, err := FindBwrap(explicit)
		require.NoError(t, err)
		assert.Equal(t, explicit, path)
	})

	t.Run("non-executable explicit path is rejected", func(t *testing.T) {
		explicit := filepath.Join(t.TempDir(), "my-bwrap")
		require.NoError(t, os.WriteFile(explicit, []byte("data"), 0o600))

		_, err := FindBwrap(explicit)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not an executable file")
	})

	t.Run("environment variable is used when no explicit path is given", func(t *testing.T) {
		fromEnv := filepath.Join(t.TempDir(), "env-bwrap")
		require.NoError(t, os.WriteFile(fromEnv, []byte("#!/bin/sh\n"), 0o755))
		t.Setenv(BwrapPathEnv, fromEnv)

		path, err := FindBwrap("")
		require.NoError(t, err)
		assert.Equal(t, fromEnv, path)
	})

	t.Run("non-executable environment variable is rejected", func(t *testing.T) {
		fromEnv := filepath.Join(t.TempDir(), "env-bwrap")
		require.NoError(t, os.WriteFile(fromEnv, []byte("data"), 0o600))
		t.Setenv(BwrapPathEnv, fromEnv)

		_, err := FindBwrap("")
		require.Error(t, err)
		assert.Contains(t, err.Error(), BwrapPathEnv)
	})

	t.Run("bundled bwrap next to the executable is preferred over PATH", func(t *testing.T) {
		selfDir, err := executableDir()
		require.NoError(t, err)

		// Create a fake bwrap executable next to the test binary.
		bundled := filepath.Join(selfDir, bwrapBinaryName)
		require.NoError(t, os.WriteFile(bundled, []byte("#!/bin/sh\n"), 0o755))
		defer os.Remove(bundled)

		path, err := FindBwrap("")
		require.NoError(t, err)
		assert.Equal(t, bundled, path)
	})

	t.Run("falls back to PATH when nothing is bundled", func(t *testing.T) {
		selfDir, err := executableDir()
		require.NoError(t, err)
		// Ensure no bundled bwrap shadows the PATH lookup.
		os.Remove(filepath.Join(selfDir, bwrapBinaryName))

		// A directory on PATH holding an executable named bwrap.
		pathDir := t.TempDir()
		onPath := filepath.Join(pathDir, bwrapBinaryName)
		require.NoError(t, os.WriteFile(onPath, []byte("#!/bin/sh\n"), 0o755))
		t.Setenv("PATH", pathDir)

		path, err := FindBwrap("")
		require.NoError(t, err)
		assert.Equal(t, onPath, path)
	})

	t.Run("missing everywhere returns a descriptive error", func(t *testing.T) {
		selfDir, err := executableDir()
		require.NoError(t, err)
		os.Remove(filepath.Join(selfDir, bwrapBinaryName))
		t.Setenv("PATH", t.TempDir())

		_, err = FindBwrap("")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bwrap not found")
	})
}
