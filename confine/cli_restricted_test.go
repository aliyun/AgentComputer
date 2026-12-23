//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func policyFile(t *testing.T, data string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "policy.json")
	require.NoError(t, os.WriteFile(name, []byte(data), 0600))
	return "@" + name
}

func TestRestrictedCLIOptions(t *testing.T) {
	file := policyFile(t, `{"version":1}`)
	t.Run("default timeout and immutable policy", func(t *testing.T) {
		opts, _, err := parse(t, "--network", "restricted", "--network-policy", file, "-c", "true")
		require.NoError(t, err)
		assert.Equal(t, 120, opts.Timeout)
		require.NotNil(t, opts.NetworkPolicy)
		require.NoError(t, os.WriteFile(file[1:], []byte(`{"version":9}`), 0600))
		assert.Equal(t, "true", opts.Script)
	})
	require.NoError(t, os.WriteFile(file[1:], []byte(`{"version":1}`), 0600))
	t.Run("check does not read stdin", func(t *testing.T) {
		opts, _, err := parse(t, "--config", `{"Networks":"restricted"}`, "--network-policy", file, "--check-network")
		require.NoError(t, err)
		assert.True(t, opts.CheckNetwork)
		assert.Empty(t, opts.Script)
	})
	t.Run("network override", func(t *testing.T) {
		opts, _, err := parse(t, "--config", `{"Networks":"share","ReadonlyPaths":["/usr"]}`, "--network", "restricted", "--network-policy", file, "--ro-bind", "/bin", "-c", "true")
		require.NoError(t, err)
		assert.Equal(t, []string{"/usr", "/bin"}, opts.Isolation.ReadonlyPaths)
	})
	for _, value := range []string{"0", "-1", "+1", "0x10", "1e2", "99999999999"} {
		t.Run("invalid timeout "+value, func(t *testing.T) {
			_, _, err := parse(t, "--network", "restricted", "--network-policy", file, "--timeout", value, "-c", "true")
			require.Error(t, err)
		})
	}
	for _, config := range []string{
		`{"Networks":"restricted","Networks":"restricted"}`,
		`{"Networks":"restricted","networks":"share"}`,
		`{"Networks":"restricted","Typo":false}`,
		`{"Networks":"restricted","ReadonlyPaths":null}`,
		`{"Networks":"restricted","ReadonlyPaths":42}`,
		`{"Networks":"restricted"} {}`,
	} {
		t.Run(config, func(t *testing.T) {
			_, _, err := parse(t, "--config", config, "--network-policy", file, "-c", "true")
			require.Error(t, err)
		})
	}
	for _, args := range [][]string{
		{"--network", "restricted", "-c", "true"},
		{"--network", "share", "--network-policy", file, "-c", "true"},
		{"--network", "unshare", "--network-policy", file, "-c", "true"},
		{"--network", "restricted", "--network-policy", file, "--network-policy", file, "-c", "true"},
		{"--network", "restricted", "--network-policy", file[1:], "-c", "true"},
		{"--network", "restricted", "--network-policy", file, "--check-network", "-c", "true"},
		{"--network", "restricted", "--network-policy", file, "--check-network", "--dry-run"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			_, _, err := parse(t, args...)
			require.Error(t, err)
		})
	}
}

func TestNetworkPolicyFileLimits(t *testing.T) {
	for _, data := range []string{
		`{"version":2}`,
		`{"version":1,"version":1}`,
		`{"version":1,"Allow":[]}`,
		`{"version":1}` + strings.Repeat(" ", 65536),
		"\xff",
	} {
		_, err := readNetworkPolicy(policyFile(t, data))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "policy_invalid")
	}
	_, err := readNetworkPolicy("@" + t.TempDir())
	require.Error(t, err)
}

func TestOldConfigRemainsPermissiveWithoutPolicy(t *testing.T) {
	opts, _, err := parse(t, "--config", `{"Networks":"share","Unknown":true}`, "-c", "true")
	require.NoError(t, err)
	assert.Equal(t, 0, opts.Timeout)
}
