// Package capability detects whether the host kernel provides the mandatory
// namespace and cgroup isolation the isolation relies on.
//
// The detection is deliberately side-effect free: it never creates a
// long-lived namespace to probe support. Kernel-supported namespaces are
// inferred from the read-only /proc/self/ns/<type> entries, the kernel release
// is read via uname(2), and the unprivileged user-namespace policy is read
// from the /proc/sys/kernel/unprivileged_userns_clone sysctl. All of these are
// pure reads.
//
// The exported Capability result is consumed by the runtime PreCheck
// and serialized for capability reporting through the Commander registration
// handshake, so its fields carry JSON tags and are exported.
//
// The actual probing is Linux-only and lives in capability_linux.go behind a
// //go:build linux constraint.
package capability

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// minKernelMajor and minKernelMinor encode the effective minimum kernel
	// version required by the isolation. Among all mandatory isolation features
	// the highest requirement comes from the Cgroup namespace (>= 4.6) — higher
	// than the User namespace (>= 3.8) — so the effective floor is 4.6. Hosts
	// below this version are reported as unsupported.
	minKernelMajor = 4
	minKernelMinor = 6

	// unknownUnprivilegedUsernsClone is the sentinel stored in
	// Capability.UnprivilegedUsernsClone when the
	// /proc/sys/kernel/unprivileged_userns_clone sysctl is absent (the sysctl is
	// a Debian/Ubuntu-specific knob and does not exist on every kernel).
	unknownUnprivilegedUsernsClone = -1
)

// Capability is the structured result of the isolation capability detection. It
// records the detected kernel version, the availability of every mandatory
// namespace and the effective support verdict. It is designed to be serialized
// for capability reporting, hence the JSON tags.
type Capability struct {
	// Supported reports whether every mandatory isolation requirement is met.
	// It is true only when the kernel satisfies the minimum version AND all
	// mandatory namespaces (User, Cgroup, PID, IPC, UTS, Mount, Network) are
	// available. Any single missing item forces Supported to false. The executor
	// uses the individual capability fields for partial default isolation and
	// rejects explicitly configured features that the kernel cannot support.
	Supported bool `json:"supported"`

	// KernelVersion is the raw kernel release string reported by uname(2),
	// e.g. "5.10.0-19-amd64". Empty when the kernel version could not be
	// determined.
	KernelVersion string `json:"kernelVersion,omitempty"`
	// KernelMajor and KernelMinor are the parsed leading version components of
	// KernelVersion; both are 0 when parsing failed.
	KernelMajor int `json:"kernelMajor"`
	KernelMinor int `json:"kernelMinor"`
	// MinKernelSatisfied reports whether the detected kernel version is at least
	// the effective minimum (>= 4.6).
	MinKernelSatisfied bool `json:"minKernelSatisfied"`

	// UserNamespaceAvailable reports whether a non-privileged user namespace can
	// be created: the kernel must expose /proc/self/ns/user AND the
	// unprivileged_userns_clone sysctl (when present) must be non-zero. When the
	// sysctl is 0 this is false even on a namespace-capable kernel.
	UserNamespaceAvailable bool `json:"userNamespaceAvailable"`
	// CgroupNamespaceAvailable reports Cgroup namespace support (kernel >= 4.6).
	CgroupNamespaceAvailable bool `json:"cgroupNamespaceAvailable"`
	// PIDNamespaceAvailable reports PID namespace support.
	PIDNamespaceAvailable bool `json:"pidNamespaceAvailable"`
	// IPCNamespaceAvailable reports IPC namespace support.
	IPCNamespaceAvailable bool `json:"ipcNamespaceAvailable"`
	// UTSNamespaceAvailable reports UTS namespace support.
	UTSNamespaceAvailable bool `json:"utsNamespaceAvailable"`
	// MountNamespaceAvailable reports Mount namespace support.
	MountNamespaceAvailable bool `json:"mountNamespaceAvailable"`
	// NetworkNamespaceAvailable reports Network namespace support.
	NetworkNamespaceAvailable bool `json:"networkNamespaceAvailable"`

	// UnprivilegedUsernsClone is the raw value read from
	// /proc/sys/kernel/unprivileged_userns_clone, or -1 when that sysctl is
	// absent. It is retained for diagnostics/reporting: a value of 0 means
	// unprivileged user namespaces are administratively disabled.
	UnprivilegedUsernsClone int `json:"unprivilegedUsernsClone"`

	// Reason gives a human-readable explanation of the missing requirements
	// when Supported is false. It is empty when Supported is true. It never
	// contains user data or sensitive metadata.
	Reason string `json:"reason,omitempty"`
}

// evaluate derives MinKernelSatisfied, Supported and Reason from the already
// populated detection fields. It is invoked by the platform-specific Detect
// after all raw probes have run.
func (c *Capability) evaluate() {
	c.MinKernelSatisfied = kernelAtLeast(c.KernelMajor, c.KernelMinor, minKernelMajor, minKernelMinor)

	var missing []string
	if !c.MinKernelSatisfied {
		missing = append(missing, fmt.Sprintf("kernel %d.%d below required %d.%d",
			c.KernelMajor, c.KernelMinor, minKernelMajor, minKernelMinor))
	}
	if !c.UserNamespaceAvailable {
		missing = append(missing, "user namespace unavailable")
	}
	if !c.CgroupNamespaceAvailable {
		missing = append(missing, "cgroup namespace unavailable")
	}
	if !c.PIDNamespaceAvailable {
		missing = append(missing, "pid namespace unavailable")
	}
	if !c.IPCNamespaceAvailable {
		missing = append(missing, "ipc namespace unavailable")
	}
	if !c.UTSNamespaceAvailable {
		missing = append(missing, "uts namespace unavailable")
	}
	if !c.MountNamespaceAvailable {
		missing = append(missing, "mount namespace unavailable")
	}
	if !c.NetworkNamespaceAvailable {
		missing = append(missing, "network namespace unavailable")
	}

	c.Supported = len(missing) == 0
	if !c.Supported {
		c.Reason = "isolation unsupported: " + strings.Join(missing, "; ")
	}
}

// kernelAtLeast reports whether the version major.minor is greater than or
// equal to wantMajor.wantMinor.
func kernelAtLeast(major, minor, wantMajor, wantMinor int) bool {
	if major != wantMajor {
		return major > wantMajor
	}
	return minor >= wantMinor
}

// parseKernelVersion extracts the leading major and minor components from a
// kernel release string such as "5.10.0-19-amd64" or "4.19.91". It tolerates a
// non-numeric suffix on each component (e.g. release candidates) by consuming
// only the leading digits.
func parseKernelVersion(release string) (int, int, error) {
	release = strings.TrimSpace(release)
	if release == "" {
		return 0, 0, fmt.Errorf("empty kernel release string")
	}

	parts := strings.SplitN(release, ".", 3)
	if len(parts) < 2 {
		return 0, 0, fmt.Errorf("unrecognized kernel release format: %q", release)
	}

	major, err := leadingInt(parts[0])
	if err != nil {
		return 0, 0, fmt.Errorf("parse kernel major from %q: %w", release, err)
	}
	minor, err := leadingInt(parts[1])
	if err != nil {
		return 0, 0, fmt.Errorf("parse kernel minor from %q: %w", release, err)
	}
	return major, minor, nil
}

// leadingInt parses the leading run of decimal digits in s. It returns an error
// when s does not start with a digit.
func leadingInt(s string) (int, error) {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, fmt.Errorf("no leading digits in %q", s)
	}
	return strconv.Atoi(s[:end])
}
