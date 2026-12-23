//go:build linux

package seccomp

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestStmt(t *testing.T) {
	got := stmt(bpfLoad, 42)
	assert.Equal(t, bpfLoad, got.Code)
	assert.Equal(t, uint32(42), got.K)
	assert.Equal(t, uint8(0), got.Jt)
	assert.Equal(t, uint8(0), got.Jf)
}

func TestJump(t *testing.T) {
	got := jump(bpfJumpEq, 100, 1, 2)
	assert.Equal(t, bpfJumpEq, got.Code)
	assert.Equal(t, uint32(100), got.K)
	assert.Equal(t, uint8(1), got.Jt)
	assert.Equal(t, uint8(2), got.Jf)
}

func TestDenyEqual(t *testing.T) {
	got := denyEqual(57, retEPERM)
	require.Len(t, got, 2)
	// First instruction: jump if equal, skip 0, else skip 1
	assert.Equal(t, bpfJumpEq, got[0].Code)
	assert.Equal(t, uint32(57), got[0].K)
	assert.Equal(t, uint8(0), got[0].Jt)
	assert.Equal(t, uint8(1), got[0].Jf)
	// Second instruction: return EPERM
	assert.Equal(t, bpfRet, got[1].Code)
	assert.Equal(t, retEPERM, got[1].K)
}

func TestProgram(t *testing.T) {
	prog := Program()
	// Program must not be empty
	require.NotEmpty(t, prog)

	// First instruction loads the architecture field
	assert.Equal(t, bpfLoad, prog[0].Code)
	assert.Equal(t, offArch, prog[0].K)

	// Second instruction checks if architecture matches
	assert.Equal(t, bpfJumpEq, prog[1].Code)
	assert.Equal(t, nativeAuditArch, prog[1].K)

	// Third instruction kills on architecture mismatch
	assert.Equal(t, bpfRet, prog[2].Code)
	assert.Equal(t, retKill, prog[2].K)

	// Fourth instruction loads the syscall number
	assert.Equal(t, bpfLoad, prog[3].Code)
	assert.Equal(t, offNr, prog[3].K)

	// The last instruction must be the default allow
	last := prog[len(prog)-1]
	assert.Equal(t, bpfRet, last.Code)
	assert.Equal(t, retAllow, last.K)

	// Verify denied EPERM syscalls appear in the program
	// Each denyEqual produces 2 instructions; verify a known denied syscall
	foundUnshare := false
	for i := 0; i < len(prog)-1; i++ {
		if prog[i].Code == bpfJumpEq && prog[i].K == uint32(unix.SYS_UNSHARE) {
			foundUnshare = true
			break
		}
	}
	assert.True(t, foundUnshare, "SYS_UNSHARE should be in the deny list")

	// Verify clone3 returns ENOSYS
	foundClone3 := false
	for i := 0; i < len(prog)-1; i++ {
		if prog[i].Code == bpfJumpEq && prog[i].K == uint32(unix.SYS_CLONE3) {
			assert.Equal(t, retENOSYS, prog[i+1].K, "clone3 should return ENOSYS")
			foundClone3 = true
			break
		}
	}
	assert.True(t, foundClone3, "SYS_CLONE3 should be in the deny list")
}

func TestProgramBytes(t *testing.T) {
	data := ProgramBytes()
	prog := Program()

	// Each sock_filter is SizeofSockFilter bytes
	expectedLen := len(prog) * int(unix.SizeofSockFilter)
	assert.Equal(t, expectedLen, len(data))

	// Verify the first record matches the first program instruction
	code := binary.LittleEndian.Uint16(data[0:2])
	assert.Equal(t, prog[0].Code, code)
	jt := data[2]
	assert.Equal(t, prog[0].Jt, jt)
	jf := data[3]
	assert.Equal(t, prog[0].Jf, jf)
	k := binary.LittleEndian.Uint32(data[4:8])
	assert.Equal(t, prog[0].K, k)
}

func TestCloneNewUserBlock(t *testing.T) {
	block := cloneNewUserBlock()
	require.NotEmpty(t, block)

	// The first instruction should be a jump checking for SYS_CLONE
	assert.Equal(t, bpfJumpEq, block[0].Code)
	assert.Equal(t, uint32(unix.SYS_CLONE), block[0].K)

	// The inner block should reload the syscall number at the end
	last := block[len(block)-1]
	assert.Equal(t, bpfLoad, last.Code)
	assert.Equal(t, offNr, last.K)
}

func TestIoctlTerminalBlock(t *testing.T) {
	block := ioctlTerminalBlock()
	require.NotEmpty(t, block)

	// The first instruction should be a jump checking for SYS_IOCTL
	assert.Equal(t, bpfJumpEq, block[0].Code)
	assert.Equal(t, uint32(unix.SYS_IOCTL), block[0].K)

	// The inner block should reload the syscall number at the end
	last := block[len(block)-1]
	assert.Equal(t, bpfLoad, last.Code)
	assert.Equal(t, offNr, last.K)

	// Verify TIOCSTI and TIOCLINUX are checked in the block
	foundTiocsti := false
	foundTioclinux := false
	for _, ins := range block {
		if ins.Code == bpfJumpEq && ins.K == uint32(unix.TIOCSTI) {
			foundTiocsti = true
		}
		if ins.Code == bpfJumpEq && ins.K == uint32(unix.TIOCLINUX) {
			foundTioclinux = true
		}
	}
	assert.True(t, foundTiocsti, "TIOCSTI should be in the ioctl terminal block")
	assert.True(t, foundTioclinux, "TIOCLINUX should be in the ioctl terminal block")
}

func TestArchExtraGuards(t *testing.T) {
	guards := archExtraGuards()
	// On amd64, archExtraGuards returns a 2-instruction block; on arm64 it returns nil.
	// Just ensure it doesn't panic and the result is consistent.
	if guards != nil {
		for _, ins := range guards {
			// Should only contain jump or return instructions
			assert.True(t, ins.Code == bpfJumpGe || ins.Code == bpfRet,
				"unexpected opcode in archExtraGuards: %d", ins.Code)
		}
	}
}

func TestDeniedEPERMList(t *testing.T) {
	// Verify the denied EPERM list contains expected security-boundary syscalls
	require.NotEmpty(t, deniedEPERM)

	foundMap := make(map[uint32]bool)
	for _, entry := range deniedEPERM {
		foundMap[entry.number] = true
		assert.NotEmpty(t, entry.reason, "denied syscall %d should have a reason", entry.number)
	}

	// Key security-boundary syscalls that must be denied
	assert.True(t, foundMap[uint32(unix.SYS_UNSHARE)], "SYS_UNSHARE must be denied")
	assert.True(t, foundMap[uint32(unix.SYS_SETNS)], "SYS_SETNS must be denied")
	assert.True(t, foundMap[uint32(unix.SYS_MOUNT)], "SYS_MOUNT must be denied")
	assert.True(t, foundMap[uint32(unix.SYS_PTRACE)], "SYS_PTRACE must be denied")
}
