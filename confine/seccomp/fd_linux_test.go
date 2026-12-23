//go:build linux

package seccomp

import (
	"io"
	"os"
	"syscall"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCreateSeccompFd(t *testing.T) {
	fd, err := CreateSeccompFd()
	require.NoError(t, err)
	require.NotNil(t, fd)
	defer fd.Close()

	// Read the entire content from the pipe reader.
	data, err := io.ReadAll(fd)
	require.NoError(t, err)

	// The data must match ProgramBytes().
	expected := ProgramBytes()
	assert.Equal(t, expected, data)

	// Verify the data length is a multiple of SizeofSockFilter.
	require.True(t, len(data)%int(unix.SizeofSockFilter) == 0,
		"data length %d is not a multiple of SizeofSockFilter (%d)", len(data), unix.SizeofSockFilter)

	// The number of instructions should match Program().
	numInstructions := len(data) / int(unix.SizeofSockFilter)
	assert.Equal(t, len(Program()), numInstructions)
}

func TestCreateSeccompFdReadable(t *testing.T) {
	fd, err := CreateSeccompFd()
	require.NoError(t, err)
	defer fd.Close()

	// Read first few bytes to confirm the pipe is readable and contains BPF data.
	buf := make([]byte, 8)
	n, err := fd.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, 8, n)

	// The first 2 bytes should be the BPF opcode of the first instruction.
	prog := Program()
	byteOpcode := uint16(buf[0]) | uint16(buf[1])<<8
	assert.Equal(t, prog[0].Code, byteOpcode)
}

func TestCreateSeccompFdErrorPaths(t *testing.T) {
	t.Run("empty program", func(t *testing.T) {
		patches := gomonkey.ApplyFunc(ProgramBytes, func() []byte {
			return []byte{}
		})
		defer patches.Reset()

		fd, err := CreateSeccompFd()
		require.Error(t, err)
		assert.Nil(t, fd)
		assert.Contains(t, err.Error(), "seccomp BPF program is empty")
	})

	t.Run("write error", func(t *testing.T) {
		// Patch os.Pipe to return a pipe whose reader end is already closed,
		// so the subsequent Write fails with EPIPE (broken pipe).
		patches := gomonkey.ApplyFunc(os.Pipe, func() (*os.File, *os.File, error) {
			r, w, e := syscallPipe()
			if e != nil {
				return nil, nil, e
			}
			r.Close()
			return r, w, nil
		})
		defer patches.Reset()

		fd, err := CreateSeccompFd()
		require.Error(t, err)
		assert.Nil(t, fd)
		assert.Contains(t, err.Error(), "write seccomp BPF program failed")
	})

	t.Run("pipe creation error", func(t *testing.T) {
		patches := gomonkey.ApplyFunc(os.Pipe, func() (*os.File, *os.File, error) {
			return nil, nil, io.ErrClosedPipe
		})
		defer patches.Reset()

		fd, err := CreateSeccompFd()
		require.Error(t, err)
		assert.Nil(t, fd)
		assert.Contains(t, err.Error(), "create seccomp pipe failed")
	})
}

// syscallPipe creates a pipe using the raw syscall so it is not affected by
// gomonkey patches on os.Pipe.
func syscallPipe() (*os.File, *os.File, error) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		return nil, nil, err
	}
	return os.NewFile(uintptr(fds[0]), "|0"), os.NewFile(uintptr(fds[1]), "|1"), nil
}
