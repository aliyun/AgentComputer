//go:build linux && arm64

package seccomp

import "golang.org/x/sys/unix"

// nativeAuditArch is the AUDIT_ARCH value this binary is compiled for. The
// filter kills any syscall whose seccomp_data.arch does not match it.
const nativeAuditArch = uint32(unix.AUDIT_ARCH_AARCH64)

// archExtraGuards has no arm64-specific guards. arm64 has a single native ABI,
// so no compat-ABI bypass mitigation is required.
func archExtraGuards() []unix.SockFilter {
	return nil
}
