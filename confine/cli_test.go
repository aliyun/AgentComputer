//go:build linux

package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// parse is a test helper returning the resolved options and the text the flag
// set wrote to stderr.
func parse(t *testing.T, argv ...string) (*options, string, error) {
	t.Helper()
	var stderr bytes.Buffer
	opts, err := parseFlags(argv, &stderr)
	return opts, stderr.String(), err
}

func TestParseFlags_PathFlagsMapToIsolationConfig(t *testing.T) {
	opts, _, err := parse(t,
		"--ro-bind", "/usr", "--ro-bind", "/bin",
		"--bind", "/data",
		"--hide", "/root/.ssh",
		"--network", "share",
		"-c", "echo hi")
	require.NoError(t, err)
	require.NotNil(t, opts)

	assert.Equal(t, []string{"/usr", "/bin"}, opts.Isolation.ReadonlyPaths)
	assert.Equal(t, []string{"/data"}, opts.Isolation.WritablePaths)
	assert.Equal(t, []string{"/root/.ssh"}, opts.Isolation.HiddenPaths)
	assert.Equal(t, "share", opts.Isolation.Networks)
	assert.Equal(t, "echo hi", opts.Script)
}

func TestParseFlags_ExecutionFlags(t *testing.T) {
	opts, _, err := parse(t,
		"-w", "/opt/job", "-t", "30", "--bwrap", "/opt/bwrap",
		"--id", "job-1", "-L", "/tmp/isolation.log", "-v", "--dry-run",
		"-c", "true")
	require.NoError(t, err)
	require.NotNil(t, opts)

	assert.Equal(t, "/opt/job", opts.WorkingDirectory)
	assert.Equal(t, 30, opts.Timeout)
	assert.Equal(t, "/opt/bwrap", opts.BwrapPath)
	assert.Equal(t, "job-1", opts.ID)
	assert.Equal(t, "/tmp/isolation.log", opts.LogFile)
	assert.True(t, opts.Verbose)
	assert.True(t, opts.DryRun)
}

func TestParseFlags_LongFlagAliases(t *testing.T) {
	opts, _, err := parse(t,
		"--command", "echo hi", "--workdir", "/opt/job",
		"--timeout", "5", "--log-file", "/tmp/x.log", "--verbose")
	require.NoError(t, err)
	require.NotNil(t, opts)

	assert.Equal(t, "echo hi", opts.Script)
	assert.Equal(t, "/opt/job", opts.WorkingDirectory)
	assert.Equal(t, 5, opts.Timeout)
	assert.Equal(t, "/tmp/x.log", opts.LogFile)
	assert.True(t, opts.Verbose)
}

func TestParseFlags_ConfigDocument(t *testing.T) {
	assert.Equal(t, "isolation:", configLauncherPrefix)
	const document = `{"Networks":"share","ReadonlyPaths":["/usr"],"WritablePaths":["/data"],"HiddenPaths":["/secret"]}`

	t.Run("raw JSON", func(t *testing.T) {
		opts, _, err := parse(t, "--config", document, "-c", "true")
		require.NoError(t, err)
		assert.Equal(t, "share", opts.Isolation.Networks)
		assert.Equal(t, []string{"/usr"}, opts.Isolation.ReadonlyPaths)
		assert.Equal(t, []string{"/data"}, opts.Isolation.WritablePaths)
		assert.Equal(t, []string{"/secret"}, opts.Isolation.HiddenPaths)
	})

	t.Run("Launcher isolation: form", func(t *testing.T) {
		opts, _, err := parse(t, "--config", "isolation:"+document, "-c", "true")
		require.NoError(t, err)
		assert.Equal(t, "share", opts.Isolation.Networks)
		assert.Equal(t, []string{"/usr"}, opts.Isolation.ReadonlyPaths)
	})

	t.Run("@file form", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "isolation.json")
		require.NoError(t, os.WriteFile(file, []byte(configLauncherPrefix+document+"\n"), 0o600))

		opts, _, err := parse(t, "--config", "@"+file, "-c", "true")
		require.NoError(t, err)
		assert.Equal(t, "share", opts.Isolation.Networks)
	})

	t.Run("individual flags override and extend the document", func(t *testing.T) {
		opts, _, err := parse(t, "--config", document,
			"--network", "unshare", "--ro-bind", "/etc", "-c", "true")
		require.NoError(t, err)
		assert.Equal(t, "unshare", opts.Isolation.Networks)
		assert.Equal(t, []string{"/usr", "/etc"}, opts.Isolation.ReadonlyPaths)
	})

	t.Run("invalid JSON is rejected", func(t *testing.T) {
		_, _, err := parse(t, "--config", "{not json", "-c", "true")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a valid IsolationConfig JSON")
	})

	t.Run("missing file is reported", func(t *testing.T) {
		_, _, err := parse(t, "--config", "@/nonexistent/isolation.json", "-c", "true")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read --config file failed")
	})

	t.Run("prefix without a document is rejected", func(t *testing.T) {
		_, _, err := parse(t, "--config", configLauncherPrefix, "-c", "true")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--config is empty")
	})
}

func TestParseFlags_ScriptSources(t *testing.T) {
	t.Run("script file is read", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "script.sh")
		require.NoError(t, os.WriteFile(file, []byte("echo from-file\n"), 0o600))

		opts, _, err := parse(t, "-f", file)
		require.NoError(t, err)
		assert.Equal(t, "echo from-file\n", opts.Script)
	})

	t.Run("missing script file is reported", func(t *testing.T) {
		_, _, err := parse(t, "-f", "/nonexistent/script.sh")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read script file failed")
	})

	t.Run("trailing arguments become a quoted one-liner", func(t *testing.T) {
		opts, _, err := parse(t, "--", "echo", "two words")
		require.NoError(t, err)
		assert.Equal(t, "'echo' 'two words'\n", opts.Script)
	})

	t.Run("two sources at once are rejected", func(t *testing.T) {
		_, _, err := parse(t, "-c", "true", "--", "echo", "hi")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "only once")
	})

	t.Run("no source and empty stdin is rejected", func(t *testing.T) {
		// go test connects os.Stdin to /dev/null, so reading it yields EOF.
		_, _, err := parse(t)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no script given")
	})
}

func TestParseFlags_NegativeTimeoutRejected(t *testing.T) {
	_, _, err := parse(t, "-t", "-1", "-c", "true")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--timeout must not be negative")
}

func TestParseFlags_VersionAndHelp(t *testing.T) {
	t.Run("version prints the version and stops", func(t *testing.T) {
		opts, out, err := parse(t, "--version")
		require.NoError(t, err)
		assert.Nil(t, opts)
		assert.Contains(t, out, version)
	})

	t.Run("help returns flag.ErrHelp with the usage text", func(t *testing.T) {
		_, out, err := parse(t, "-h")
		assert.ErrorIs(t, err, flag.ErrHelp)
		assert.Contains(t, out, "Usage:")
		assert.Contains(t, out, "IsolationConfig")
		assert.Contains(t, out, "isolation:{...}")
		// Every IsolationConfig field must be documented as a flag.
		for _, flagName := range []string{"--network", "--ro-bind", "--bind", "--hide", "--config"} {
			assert.Contains(t, out, flagName)
		}
	})

	t.Run("unknown flag is a usage error", func(t *testing.T) {
		_, _, err := parse(t, "--nope")
		require.Error(t, err)
		assert.NotErrorIs(t, err, flag.ErrHelp)
	})
}

func TestStringListRejectsEmptyValue(t *testing.T) {
	var list stringList
	require.Error(t, list.Set(""))
	require.NoError(t, list.Set("/usr"))
	require.NoError(t, list.Set("/etc"))
	assert.Equal(t, "/usr,/etc", list.String())
}

func TestCommandLineScriptQuoting(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"simple", []string{"echo", "hi"}, "'echo' 'hi'\n"},
		{"spaces", []string{"echo", "a b"}, "'echo' 'a b'\n"},
		{"metacharacters", []string{"echo", "$HOME;rm -rf /"}, "'echo' '$HOME;rm -rf /'\n"},
		{"embedded single quote", []string{"echo", "it's"}, `'echo' 'it'\''s'` + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, commandLineScript(tc.args))
		})
	}
}
