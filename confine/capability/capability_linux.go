//go:build linux

package capability

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	log "github.com/aliyun/AgentComputer/confine/internal/logger"
)

// procNsDir is the directory holding the read-only namespace magic symlinks of
// the current process. The mere presence of /proc/self/ns/<type> indicates the
// running kernel was built with support for that namespace, so probing it is a
// pure read with no side effect (no namespace is ever created).
const procNsDir = "/proc/self/ns/"

// unprivilegedUsernsCloneSysctl is the Debian/Ubuntu-specific sysctl that
// gates whether unprivileged processes may create user namespaces. A value of
// 0 disables them even on a namespace-capable kernel; the file
// is absent on kernels that do not carry this knob.
const unprivilegedUsernsCloneSysctl = "/proc/sys/kernel/unprivileged_userns_clone"

// Detect probes the host kernel for the mandatory isolation
// capabilities and returns a structured, side-effect-free result. It reads the
// kernel release via uname(2), infers namespace support
// from the read-only /proc/self/ns entries and reads the
// unprivileged_userns_clone sysctl; it never creates a real namespace.
func Detect() Capability {
	c := Capability{UnprivilegedUsernsClone: unknownUnprivilegedUsernsClone}

	release, major, minor, err := detectKernelVersion()
	c.KernelVersion = release
	c.KernelMajor = major
	c.KernelMinor = minor
	if err != nil {
		log.GetLogger().WithError(err).Warn("Failed to determine kernel version for isolation capability detection")
	}

	c.MountNamespaceAvailable = namespaceSupported("mnt")
	c.PIDNamespaceAvailable = namespaceSupported("pid")
	c.IPCNamespaceAvailable = namespaceSupported("ipc")
	c.UTSNamespaceAvailable = namespaceSupported("uts")
	c.CgroupNamespaceAvailable = namespaceSupported("cgroup")
	c.NetworkNamespaceAvailable = namespaceSupported("net")

	// User namespace requires both kernel support (the /proc/self/ns/user
	// symlink) and, when the Debian/Ubuntu sysctl is present, a non-zero
	// unprivileged_userns_clone value. A value of 0 disables unprivileged user
	// namespaces, which alone makes the isolation unsupported.
	usernsPresent := namespaceSupported("user")
	if value, present := readUnprivilegedUsernsClone(); present {
		c.UnprivilegedUsernsClone = value
		c.UserNamespaceAvailable = usernsPresent && value != 0
	} else {
		c.UserNamespaceAvailable = usernsPresent
	}

	c.evaluate()

	log.GetLogger().WithField("supported", c.Supported).
		WithField("kernelVersion", c.KernelVersion).
		WithField("minKernelSatisfied", c.MinKernelSatisfied).
		WithField("userNamespaceAvailable", c.UserNamespaceAvailable).
		Info("Completed isolation capability detection")
	return c
}

// namespaceSupported reports whether the kernel exposes the given namespace by
// checking for the /proc/self/ns/<name> symlink. It uses Lstat so it only
// tests the symlink's existence without following (and thus without touching)
// the underlying nsfs node, keeping the probe free of side effects.
func namespaceSupported(name string) bool {
	_, err := os.Lstat(procNsDir + name)
	return err == nil
}

// readUnprivilegedUsernsClone reads the unprivileged_userns_clone sysctl. It
// returns the parsed value and true when the sysctl is present and numeric, or
// (0, false) when the file is absent or unreadable/unparseable.
func readUnprivilegedUsernsClone() (int, bool) {
	data, err := os.ReadFile(unprivilegedUsernsCloneSysctl)
	if err != nil {
		return 0, false
	}
	value, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, false
	}
	return value, true
}

// detectKernelVersion reads the kernel release via uname(2) and parses its
// leading major.minor components.
func detectKernelVersion() (string, int, int, error) {
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return "", 0, 0, err
	}
	release := unix.ByteSliceToString(uts.Release[:])
	major, minor, err := parseKernelVersion(release)
	if err != nil {
		return release, 0, 0, err
	}
	return release, major, minor, nil
}
