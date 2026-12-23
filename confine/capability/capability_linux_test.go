//go:build linux

package capability

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDetect(t *testing.T) {
	c := Detect()

	// On a real Linux kernel the release string should be non-empty.
	assert.NotEmpty(t, c.KernelVersion, "KernelVersion should be non-empty on a real kernel")

	// Major and minor should be parsed (at least > 0 on a real kernel).
	assert.Greater(t, c.KernelMajor, 0, "KernelMajor should be > 0")
	assert.GreaterOrEqual(t, c.KernelMinor, 0, "KernelMinor should be >= 0")

	// evaluate() should have run, setting MinKernelSatisfied and Supported.
	// On a modern CI host, the kernel should satisfy the minimum (>= 4.6).
	assert.True(t, c.MinKernelSatisfied, "MinKernelSatisfied should be true on kernel >= 4.6")

	// The Reason field should be empty when Supported is true, and non-empty otherwise.
	if c.Supported {
		assert.Empty(t, c.Reason)
	} else {
		assert.NotEmpty(t, c.Reason)
	}
}

func TestNamespaceSupportedKnownNamespaces(t *testing.T) {
	// On a real Linux kernel the mandatory namespaces should have /proc/self/ns entries.
	knownNamespaces := []string{"mnt", "pid", "ipc", "uts", "net"}
	for _, name := range knownNamespaces {
		t.Run(name, func(t *testing.T) {
			assert.True(t, namespaceSupported(name),
				"namespace %q should be supported on a real kernel", name)
		})
	}
}

func TestNamespaceSupportedNonexistentNamespace(t *testing.T) {
	assert.False(t, namespaceSupported("nonexistent-namespace-type"),
		"a non-existent namespace type should report false")
}

func TestReadUnprivilegedUsernsClone(t *testing.T) {
	// readUnprivilegedUsernsClone reads /proc/sys/kernel/unprivileged_userns_clone.
	// On most kernels this sysctl does not exist, in which case it returns (0, false).
	// On Debian/Ubuntu it may exist and return a numeric value.
	value, present := readUnprivilegedUsernsClone()
	if present {
		// If the sysctl is present, the value should be 0 or 1 (or other numeric).
		assert.True(t, value == 0 || value == 1,
			"unexpected unprivileged_userns_clone value: %d", value)
	} else {
		// If not present, the value should be 0 (the default return).
		assert.Equal(t, 0, value)
	}
}

func TestDetectKernelVersion(t *testing.T) {
	release, major, minor, err := detectKernelVersion()
	require.NoError(t, err, "detectKernelVersion should succeed on a real kernel")
	assert.NotEmpty(t, release, "kernel release should be non-empty")
	assert.Greater(t, major, 0, "kernel major should be > 0")
	assert.GreaterOrEqual(t, minor, 0, "kernel minor should be >= 0")
}
