//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func lexicalFlagSet(t *testing.T) *flag.FlagSet {
	t.Helper()
	// Mirrors parseFlags' value/bool split, which is all the lexer consults.
	fs := flag.NewFlagSet("confine", flag.ContinueOnError)
	for _, name := range []string{"network", "network-policy", "ro-bind", "bind", "hide", "config", "c", "command", "f", "script", "w", "workdir", "t", "timeout", "bwrap", "L", "log-file", "id"} {
		fs.String(name, "", "")
	}
	for _, name := range []string{"check-network", "v", "verbose", "dry-run", "version"} {
		fs.Bool(name, false, "")
	}
	return fs
}

func TestRestrictedFlagsRequestedIsLexical(t *testing.T) {
	cases := []struct {
		argv          []string
		strict, check bool
	}{
		{[]string{"--check-network"}, true, true},
		{[]string{"-check-network=true"}, true, true},
		{[]string{"--check-network=maybe"}, true, true},
		{[]string{"--check-network=false", "-c", "true"}, false, false},
		{[]string{"-v", "--check-network"}, true, true},
		{[]string{"--network", "restricted"}, true, false},
		{[]string{"--network=restricted"}, true, false},
		{[]string{"--network", "share"}, false, false},
		{[]string{"--network-policy"}, true, false},
		{[]string{"--network-policy=@x"}, true, false},
		{[]string{"--nope", "--network-policy", "@x"}, true, false},
		{[]string{"--config", `{"Networks":"restricted","ReadonlyPaths":[SECRET`}, true, false},
		{[]string{"--config", `isolation:{"networks":"restricted"}`}, true, false},
		{[]string{"--config", `{"ReadonlyPaths":["/usr"]}`}, false, false},
		// Values of ordinary flags are not flags.
		{[]string{"-c", "--check-network"}, false, false},
		{[]string{"--id", "--network-policy"}, false, false},
		{[]string{"-t", "--network=restricted", "-c", "true"}, false, false},
		{[]string{"--config", "--check-network", "-c", "true"}, false, false},
		// Scanning stops at -- and at the first positional argument.
		{[]string{"--", "--check-network"}, false, false},
		{[]string{"echo", "--check-network"}, false, false},
		{[]string{"-", "--network", "restricted"}, false, false},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.argv, " "), func(t *testing.T) {
			strict, check := restrictedFlagsRequested(lexicalFlagSet(t), tc.argv)
			assert.Equal(t, tc.strict, strict)
			assert.Equal(t, tc.check, check)
		})
	}
}

func TestCheckNetworkRejectsEmptySources(t *testing.T) {
	file := policyFile(t, `{"version":1}`)
	for _, source := range [][]string{{"-c", ""}, {"--command="}, {"-f", ""}, {"--script", ""}} {
		t.Run(strings.Join(source, " "), func(t *testing.T) {
			argv := append([]string{"--network", "restricted", "--network-policy", file, "--check-network"}, source...)
			_, out, err := parse(t, argv...)
			var inputErr *restrictedInputError
			require.True(t, errors.As(err, &inputErr), "err: %v", err)
			assert.True(t, inputErr.checkOnly)
			assert.Empty(t, out)
		})
	}
}

func TestStrictParseErrorsAreCodeOnly(t *testing.T) {
	secret := "SECRET-" + strings.Repeat("s", 1<<20)
	file := policyFile(t, `{"version":1}`)
	configFile := filepath.Join(t.TempDir(), "isolation.json")
	require.NoError(t, os.WriteFile(configFile, []byte(`{"Networks":"restricted","Typo":"`+secret+`"}`), 0600))
	cases := []struct {
		name  string
		argv  []string
		check bool
	}{
		{"unknown flag", []string{"--network", "restricted", "--" + secret}, false},
		{"bad timeout", []string{"--network-policy", file, "-t", secret}, false},
		{"bad bool", []string{"--network", "restricted", "--verbose=" + secret}, false},
		{"missing policy value", []string{"-c", "true", "--network-policy"}, false},
		{"check with bad flag", []string{"--check-network", "--bogus=" + secret}, true},
		{"check with source", []string{"--network", "restricted", "--network-policy", file, "--check-network", "-c", secret}, true},
		{"malformed inline config", []string{"--config", `{"Networks":"restricted","ReadonlyPaths":["` + secret, "-c", "true"}, false},
		{"strict file config", []string{"--config", "@" + configFile, "--network-policy", file, "-c", "true"}, false},
		{"missing policy", []string{"--network", "restricted", "-c", secret}, false},
		{"bad script file", []string{"--network", "restricted", "--network-policy", file, "-f", "/nonexistent/" + secret}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runTool(tc.argv...)
			assert.Equal(t, exitUsage, code)
			assert.Equal(t, "confine: policy_invalid\n", stderr)
			assert.NotContains(t, stdout, "SECRET")
			if !tc.check {
				assert.Empty(t, stdout)
				return
			}
			var result map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(stdout), &result))
			assert.Equal(t, false, result["available"])
			assert.Equal(t, "policy_invalid", result["errorCode"])
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestStrictParseErrorFailedWriterExits125(t *testing.T) {
	var stderr bytes.Buffer
	assert.Equal(t, exitIsolationFail, run([]string{"--check-network", "--nope"}, failingWriter{}, &stderr))
}

func TestFlagOutputIsBounded(t *testing.T) {
	var output flagOutput
	n, err := output.Write(make([]byte, 3*flagOutputLimit))
	require.NoError(t, err)
	assert.Equal(t, 3*flagOutputLimit, n)
	n, err = output.Write([]byte("more"))
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	assert.Len(t, output.data, flagOutputLimit)

	huge := strings.Repeat("x", 1<<20)
	for _, argv := range [][]string{{"-t", huge}, {"--" + huge}, {"--verbose=" + huge}} {
		code, stdout, stderr := runTool(argv...)
		assert.Equal(t, exitUsage, code)
		assert.Empty(t, stdout)
		assert.LessOrEqual(t, len(stderr), 2*flagOutputLimit+len("confine: \n"))
		assert.Contains(t, stderr, "confine: ")
	}
}

func TestLegacyParseDiagnosticsArePreserved(t *testing.T) {
	t.Run("unknown flag prints error and usage", func(t *testing.T) {
		code, _, stderr := runTool("--nope")
		assert.Equal(t, exitUsage, code)
		assert.Contains(t, stderr, "flag provided but not defined: -nope")
		assert.Contains(t, stderr, "Usage:")
	})
	t.Run("help in strict mode still prints usage", func(t *testing.T) {
		code, _, stderr := runTool("--network", "restricted", "-h")
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "Usage:")
	})
	t.Run("version", func(t *testing.T) {
		code, _, stderr := runTool("--network", "restricted", "--version")
		assert.Equal(t, 0, code)
		assert.Equal(t, version+"\n", stderr)
	})
	for _, tc := range []struct{ flag, value string }{{"t", "08"}, {"timeout", "09"}, {"t", "0_8"}, {"timeout", "1e2"}} {
		t.Run("legacy timeout "+tc.flag+" "+tc.value, func(t *testing.T) {
			_, out, err := parse(t, "-"+tc.flag, tc.value, "-c", "true")
			require.Error(t, err)
			assert.Equal(t, `invalid value "`+tc.value+`" for flag -`+tc.flag+`: parse error`, err.Error())
			assert.Contains(t, out, err.Error()+"\n")
			assert.Contains(t, out, "Usage:")
		})
	}
	t.Run("legacy timeout error wins over version and later timeout", func(t *testing.T) {
		_, _, err := parse(t, "--version", "-t", "08", "--timeout", "5")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"08" for flag -t`)
	})
	t.Run("legacy timeout error wins over config error", func(t *testing.T) {
		_, _, err := parse(t, "-t", "08", "--config", "@/nonexistent/isolation.json", "-c", "true")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"08" for flag -t`)
	})
	t.Run("out of range", func(t *testing.T) {
		_, _, err := parse(t, "-t", "99999999999999999999", "-c", "true")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "value out of range")
	})
	for value, want := range map[string]int{"010": 8, "0x10": 16, "0b11": 3, "1_0": 10, "30": 30} {
		t.Run("legacy base0 "+value, func(t *testing.T) {
			opts, _, err := parse(t, "-t", value, "-c", "true")
			require.NoError(t, err)
			assert.Equal(t, want, opts.Timeout)
		})
	}
}

func TestRestrictedTimeoutIsDecimal(t *testing.T) {
	file := policyFile(t, `{"version":1}`)
	configFile := filepath.Join(t.TempDir(), "isolation.json")
	require.NoError(t, os.WriteFile(configFile, []byte(`{"Networks":"restricted"}`), 0600))
	for _, tc := range []struct {
		argv []string
		want int
	}{
		{[]string{"--network", "restricted", "-t", "08"}, 8},
		{[]string{"--network", "restricted", "--timeout", "010"}, 10},
		{[]string{"--config", "@" + configFile, "-t", "09"}, 9},
		{[]string{"--network", "restricted", "-t", "08", "-t", "7"}, 7},
	} {
		t.Run(strings.Join(tc.argv, " "), func(t *testing.T) {
			opts, _, err := parse(t, append(tc.argv, "--network-policy", file, "-c", "true")...)
			require.NoError(t, err)
			assert.Equal(t, tc.want, opts.Timeout)
		})
	}
	for _, value := range []string{"0x10", "0_8", "00"} {
		t.Run("rejects "+value, func(t *testing.T) {
			_, out, err := parse(t, "--network", "restricted", "--network-policy", file, "-t", value, "-c", "true")
			var inputErr *restrictedInputError
			require.True(t, errors.As(err, &inputErr), "err: %v", err)
			assert.Empty(t, out)
		})
	}
}
