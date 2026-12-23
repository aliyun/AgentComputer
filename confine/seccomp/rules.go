//go:build linux

// Package seccomp provides the compiled-in seccomp BPF program the isolation
// always installs. It is Linux-only. The program is a classic BPF (cBPF)
// filter, hand-assembled from the syscall/seccomp
// constants exported by golang.org/x/sys/unix. It is built entirely in pure Go
// (CGO_ENABLED=0) and does NOT depend on any third-party seccomp library.
//
// The filter implements a security baseline: a fixed deny-list that is always
// in effect and cannot be relaxed by configuration. It is passed to bwrap
// through the --seccomp <fd> option, wired up by CreateSeccompFd. Every denied
// syscall returns EPERM
// by default; clone3 returns ENOSYS because seccomp cannot inspect the flags
// carried inside its struct clone_args argument.
package seccomp

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// BPF instruction opcodes, assembled from the primitive BPF_* constants in
// golang.org/x/sys/unix. Keeping them as named composites makes the assembled
// program below easy to audit against the classic BPF ISA.
const (
	// bpfLoad loads a 32-bit word at an absolute offset in struct seccomp_data
	// into the accumulator (A).
	bpfLoad = uint16(unix.BPF_LD | unix.BPF_W | unix.BPF_ABS)
	// bpfJumpEq compares A against an immediate for equality.
	bpfJumpEq = uint16(unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K)
	// bpfJumpGe compares A against an immediate (A >= K).
	bpfJumpGe = uint16(unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K)
	// bpfAndK computes A = A & immediate.
	bpfAndK = uint16(unix.BPF_ALU | unix.BPF_AND | unix.BPF_K)
	// bpfRet returns an immediate seccomp action to the kernel.
	bpfRet = uint16(unix.BPF_RET | unix.BPF_K)
)

// seccomp_data field offsets (see <linux/seccomp.h>). All supported
// architectures (amd64, arm64) are little-endian, so the low 32 bits of a
// 64-bit argument live at the lower address.
//
//	struct seccomp_data {
//	    int   nr;                    // offset 0
//	    __u32 arch;                  // offset 4
//	    __u64 instruction_pointer;   // offset 8
//	    __u64 args[6];               // offset 16, 8 bytes each
//	};
const (
	offNr      = uint32(0)
	offArch    = uint32(4)
	offArg0Low = uint32(16) // args[0] low 32 bits (clone flags)
	offArg1Low = uint32(24) // args[1] low 32 bits (ioctl request)
)

// seccomp return actions.
const (
	// retAllow lets the syscall proceed unchanged.
	retAllow = uint32(unix.SECCOMP_RET_ALLOW)
	// retKill terminates the offending process (used for unexpected
	// architectures, which must never reach the deny-list below).
	retKill = uint32(unix.SECCOMP_RET_KILL_PROCESS)
	// retEPERM fails the syscall with EPERM, the default action for the
	// security-boundary and defense-in-depth deny-list.
	retEPERM = uint32(unix.SECCOMP_RET_ERRNO) | (uint32(unix.EPERM) & uint32(unix.SECCOMP_RET_DATA))
	// retENOSYS fails the syscall with ENOSYS, reserved for clone3.
	retENOSYS = uint32(unix.SECCOMP_RET_ERRNO) | (uint32(unix.ENOSYS) & uint32(unix.SECCOMP_RET_DATA))
)

// stmt builds a non-branching BPF instruction (load / arithmetic / return).
func stmt(code uint16, k uint32) unix.SockFilter {
	return unix.SockFilter{Code: code, K: k}
}

// jump builds a conditional BPF instruction. jt / jf are the number of
// instructions to skip when the comparison is true / false respectively.
func jump(code uint16, k uint32, jt, jf uint8) unix.SockFilter {
	return unix.SockFilter{Code: code, Jt: jt, Jf: jf, K: k}
}

// denyEqual returns a self-contained 2-instruction block that applies action
// when the accumulator (holding the syscall number) equals nr, and otherwise
// falls through leaving A unchanged.
func denyEqual(nr, action uint32) []unix.SockFilter {
	return []unix.SockFilter{
		jump(bpfJumpEq, nr, 0, 1), // nr matches -> execute the RET; else skip it
		stmt(bpfRet, action),
	}
}

// Program returns the assembled seccomp BPF instruction array. It always
// begins with an architecture check, loads the syscall number, applies the
// deny-list, and finally allows everything else.
func Program() []unix.SockFilter {
	prog := []unix.SockFilter{
		// Validate that the caller's architecture matches the one this
		// binary was built for. seccomp_data.arch differs per ABI, and a
		// mismatch (e.g. i386/x32 compat) could sidestep the syscall-number
		// deny-list below, so any unexpected architecture is killed outright.
		stmt(bpfLoad, offArch),
		jump(bpfJumpEq, nativeAuditArch, 1, 0), // arch matches -> skip the kill
		stmt(bpfRet, retKill),

		// Load the syscall number into A for the deny-list comparisons.
		stmt(bpfLoad, offNr),
	}

	// Architecture-specific guards (e.g. blocking the x32 ABI on amd64) run
	// right after the syscall number is loaded and must leave A untouched.
	prog = append(prog, archExtraGuards()...)

	// Security boundary + defense-in-depth deny-list. Every entry returns
	// EPERM. Each syscall carries the rationale inline so
	// the policy can be audited directly from source.
	for _, nr := range deniedEPERM {
		prog = append(prog, denyEqual(nr.number, retEPERM)...)
	}

	// clone3: seccomp cannot inspect the flags inside struct clone_args, so it
	// is refused with ENOSYS to make callers fall back to a checkable syscall.
	prog = append(prog, denyEqual(uint32(unix.SYS_CLONE3), retENOSYS)...)

	// clone(CLONE_NEWUSER): block only the creation of a nested user
	// namespace by inspecting the flags argument, leaving ordinary fork/clone
	// (used by shells and helpers) untouched.
	prog = append(prog, cloneNewUserBlock()...)

	// ioctl(TIOCSTI / TIOCLINUX): block terminal input injection by inspecting
	// the request argument, leaving all other ioctls allowed.
	prog = append(prog, ioctlTerminalBlock()...)

	// Default: allow every syscall not matched above.
	prog = append(prog, stmt(bpfRet, retAllow))

	return prog
}

// ProgramBytes returns the seccomp BPF program serialized as a contiguous
// array of struct sock_filter records (Code, Jt, Jf, K per entry), which is
// the format bwrap expects to read from the --seccomp file descriptor.
func ProgramBytes() []byte {
	prog := Program()
	buf := make([]byte, 0, len(prog)*int(unix.SizeofSockFilter))
	var rec [unix.SizeofSockFilter]byte
	for _, ins := range prog {
		binary.LittleEndian.PutUint16(rec[0:2], ins.Code)
		rec[2] = ins.Jt
		rec[3] = ins.Jf
		binary.LittleEndian.PutUint32(rec[4:8], ins.K)
		buf = append(buf, rec[:]...)
	}
	return buf
}

// deniedSyscall pairs a syscall number with a short rationale so the deny-list
// stays self-documenting.
type deniedSyscall struct {
	number uint32
	reason string
}

// deniedEPERM enumerates the syscalls that are always refused with EPERM.
//
// Note: on amd64/arm64 there is no separate umount(1) syscall; the modern
// umount2 is the only unmount entry point, so only SYS_UMOUNT2 is listed.
var deniedEPERM = []deniedSyscall{
	// --- Security boundary: escape prevention ---
	{uint32(unix.SYS_UNSHARE), "unshare: prevent creating new namespaces (escape prevention)"},
	{uint32(unix.SYS_SETNS), "setns: prevent joining existing namespaces (escape prevention)"},
	// --- Security boundary: filesystem operations ---
	{uint32(unix.SYS_MOUNT), "mount: prevent filesystem mount operations"},
	{uint32(unix.SYS_UMOUNT2), "umount2: prevent filesystem unmount operations"},
	{uint32(unix.SYS_PIVOT_ROOT), "pivot_root: prevent changing the root filesystem"},
	{uint32(unix.SYS_CHROOT), "chroot: prevent changing the root directory"},
	// --- Security boundary: process tracing / cross-process memory ---
	{uint32(unix.SYS_PTRACE), "ptrace: prevent process tracing"},
	{uint32(unix.SYS_PROCESS_VM_READV), "process_vm_readv: prevent cross-process memory reads"},
	{uint32(unix.SYS_PROCESS_VM_WRITEV), "process_vm_writev: prevent cross-process memory writes"},
	// --- Security boundary: io_uring (can bypass seccomp filtering) ---
	{uint32(unix.SYS_IO_URING_SETUP), "io_uring_setup: io_uring can bypass seccomp filtering"},
	{uint32(unix.SYS_IO_URING_ENTER), "io_uring_enter: io_uring can bypass seccomp filtering"},
	{uint32(unix.SYS_IO_URING_REGISTER), "io_uring_register: io_uring can bypass seccomp filtering"},
	// --- Defense in depth: kernel keyring ---
	{uint32(unix.SYS_ADD_KEY), "add_key: prevent access to the kernel keyring"},
	{uint32(unix.SYS_KEYCTL), "keyctl: prevent access to the kernel keyring"},
	{uint32(unix.SYS_REQUEST_KEY), "request_key: prevent access to the kernel keyring"},
	// --- Defense in depth: new mount API (can alter the VFS) ---
	{uint32(unix.SYS_OPEN_TREE), "open_tree: new mount API can alter the VFS"},
	{uint32(unix.SYS_MOVE_MOUNT), "move_mount: new mount API can alter the VFS"},
	{uint32(unix.SYS_FSOPEN), "fsopen: new mount API can alter the VFS"},
	{uint32(unix.SYS_FSCONFIG), "fsconfig: new mount API can alter the VFS"},
	{uint32(unix.SYS_FSMOUNT), "fsmount: new mount API can alter the VFS"},
}

// cloneNewUserBlock builds the block that refuses clone() when the
// CLONE_NEWUSER flag is set. On entry A holds the syscall number; the block
// reloads A with the syscall number before falling through so subsequent
// checks keep working.
func cloneNewUserBlock() []unix.SockFilter {
	inner := []unix.SockFilter{
		stmt(bpfLoad, offArg0Low),                         // A = clone() flags (low 32 bits)
		stmt(bpfAndK, uint32(unix.CLONE_NEWUSER)),         // A &= CLONE_NEWUSER
		jump(bpfJumpEq, uint32(unix.CLONE_NEWUSER), 0, 1), // flag set -> deny
		stmt(bpfRet, retEPERM),                            // clone(CLONE_NEWUSER): block nested user namespace
		stmt(bpfLoad, offNr),                              // reload syscall number for later checks
	}
	block := []unix.SockFilter{
		// If this is not clone(), skip the whole inner block (A stays = nr).
		jump(bpfJumpEq, uint32(unix.SYS_CLONE), 0, uint8(len(inner))),
	}
	return append(block, inner...)
}

// ioctlTerminalBlock builds the block that refuses the terminal-injection
// ioctls. On entry A holds the syscall number; the block reloads A with the
// syscall number before falling through.
func ioctlTerminalBlock() []unix.SockFilter {
	inner := []unix.SockFilter{
		stmt(bpfLoad, offArg1Low),                   // A = ioctl request (low 32 bits)
		jump(bpfJumpEq, uint32(unix.TIOCSTI), 0, 1), // TIOCSTI -> deny (CVE-2017-5226: input injection)
		stmt(bpfRet, retEPERM),
		jump(bpfJumpEq, uint32(unix.TIOCLINUX), 0, 1), // TIOCLINUX -> deny (CVE-2023-28100: VT copy/paste)
		stmt(bpfRet, retEPERM),
		stmt(bpfLoad, offNr), // reload syscall number for later checks
	}
	block := []unix.SockFilter{
		// If this is not ioctl(), skip the whole inner block (A stays = nr).
		jump(bpfJumpEq, uint32(unix.SYS_IOCTL), 0, uint8(len(inner))),
	}
	return append(block, inner...)
}
