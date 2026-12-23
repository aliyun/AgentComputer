package logger

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureOutput redirects the package-wide sink into a buffer at the given level
// and restores the previous state afterwards.
func captureOutput(t *testing.T, l Level) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer

	mu.Lock()
	origOut, origLevel := out, level
	out, level = &buf, l
	mu.Unlock()

	t.Cleanup(func() {
		mu.Lock()
		out, level = origOut, origLevel
		mu.Unlock()
	})
	return &buf
}

func TestLevelFiltersRecordsBelowIt(t *testing.T) {
	buf := captureOutput(t, LevelWarn)

	logger := GetLogger()
	logger.Debug("debug message")
	logger.Info("info message")
	logger.Warn("warn message")
	logger.Error("error message")

	written := buf.String()
	assert.NotContains(t, written, "debug message")
	assert.NotContains(t, written, "info message")
	assert.Contains(t, written, "warn message")
	assert.Contains(t, written, "error message")
}

func TestRecordCarriesLevelAndFields(t *testing.T) {
	buf := captureOutput(t, LevelDebug)

	GetLogger().
		WithField("runId", "job-1").
		WithError(errors.New("boom")).
		Errorf("failed after %d attempts", 3)

	written := buf.String()
	assert.Contains(t, written, "[ERROR]")
	assert.Contains(t, written, "failed after 3 attempts")
	assert.Contains(t, written, "runId=job-1")
	assert.Contains(t, written, "error=boom")
}

func TestWithErrorIgnoresNil(t *testing.T) {
	buf := captureOutput(t, LevelDebug)

	GetLogger().WithError(nil).Debug("no error field")
	assert.NotContains(t, buf.String(), "error=")
}

func TestFieldsDoNotLeakBetweenLoggers(t *testing.T) {
	buf := captureOutput(t, LevelDebug)

	base := GetLogger().WithField("shared", "yes")
	base.WithField("only", "first").Info("first")
	base.Info("second")

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	require.Len(t, lines, 2)
	assert.Contains(t, string(lines[0]), "only=first")
	assert.NotContains(t, string(lines[1]), "only=first")
	assert.Contains(t, string(lines[1]), "shared=yes")
}

func TestLevelStrings(t *testing.T) {
	assert.Equal(t, "DEBUG", LevelDebug.String())
	assert.Equal(t, "INFO", LevelInfo.String())
	assert.Equal(t, "WARN", LevelWarn.String())
	assert.Equal(t, "ERROR", LevelError.String())
}

func TestInitDefaultsToWarnOnStderr(t *testing.T) {
	restoreInitState(t)

	require.NoError(t, Init(Options{}))
	mu.Lock()
	gotOut, gotLevel := out, level
	mu.Unlock()

	assert.Equal(t, os.Stderr, gotOut, "diagnostics must never go to stdout")
	assert.Equal(t, LevelWarn, gotLevel)
}

func TestInitVerboseLowersTheLevel(t *testing.T) {
	restoreInitState(t)

	require.NoError(t, Init(Options{Verbose: true}))
	mu.Lock()
	gotLevel := level
	mu.Unlock()
	assert.Equal(t, LevelDebug, gotLevel)
}

func TestInitLogFileReceivesTheRecords(t *testing.T) {
	restoreInitState(t)

	path := filepath.Join(t.TempDir(), "nested", "isolation.log")
	require.NoError(t, Init(Options{FilePath: path}))

	GetLogger().WithField("runId", "job-2").Info("into the file")

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(content), "into the file")
	assert.Contains(t, string(content), "runId=job-2")

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestInitUnopenableLogFileIsReported(t *testing.T) {
	restoreInitState(t)

	// A path whose parent is an existing regular file cannot be created.
	file := filepath.Join(t.TempDir(), "regular")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))

	err := Init(Options{FilePath: filepath.Join(file, "isolation.log")})
	require.Error(t, err)

	mu.Lock()
	gotOut := out
	mu.Unlock()
	assert.Equal(t, os.Stderr, gotOut, "logging must stay on stderr when the file fails")
}

// restoreInitState puts the package-wide sink and level back after a test that
// calls Init.
func restoreInitState(t *testing.T) {
	t.Helper()
	mu.Lock()
	origOut, origLevel := out, level
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		out, level = origOut, origLevel
		mu.Unlock()
	})
}
