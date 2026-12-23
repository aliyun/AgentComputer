//go:build linux && amd64

package seccomp

import "golang.org/x/sys/unix"

// nativeAuditArch is the AUDIT_ARCH value this binary is compiled for. The
// filter kills any syscall whose seccomp_data.arch does not match it.
const nativeAuditArch = uint32(unix.AUDIT_ARCH_X86_64)

// x32SyscallBit marks syscalls issued through the x32 ABI. x32 shares
// AUDIT_ARCH_X86_64 with the 64-bit ABI but uses syscall numbers OR-ed with
// this bit, which would sidestep the plain-number deny-list. Any such call is
// rejected outright.
const x32SyscallBit = uint32(0x40000000)

// archExtraGuards blocks the x32 ABI on amd64. It runs right after the syscall
// number is loaded into A and leaves A unchanged (jumps do not modify A).
func archExtraGuards() []unix.SockFilter {
	return []unix.SockFilter{
		jump(bpfJumpGe, x32SyscallBit, 0, 1), // nr >= x32 bit -> kill; else fall through
		stmt(bpfRet, retKill),
	}
}
