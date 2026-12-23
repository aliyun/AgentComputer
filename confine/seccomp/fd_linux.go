//go:build linux

package seccomp

import (
	"fmt"
	"os"
)

// CreateSeccompFd serializes the compiled-in seccomp BPF program and exposes it
// to bwrap as a readable file descriptor. It creates an anonymous pipe, writes
// the full sock_filter record array (ProgramBytes) into the write end, closes
// the write end so the reader observes EOF right after the program, and returns
// the read end.
//
// bwrap consumes this descriptor through its --seccomp <fd> option: the caller
// wires the returned file into exec.Cmd.ExtraFiles (which maps it to a fixed
// child fd, 3 + index) and passes that fd number to --seccomp. The compiled
// program is only a few hundred bytes — far below the Linux pipe buffer
// (>=64 KiB) — so the synchronous write always completes without a concurrent
// reader and cannot deadlock.
//
// The caller owns the returned *os.File and must Close it once bwrap has been
// started (the descriptor is duplicated into the child by exec).
func CreateSeccompFd() (*os.File, error) {
	prog := ProgramBytes()
	if len(prog) == 0 {
		return nil, fmt.Errorf("seccomp BPF program is empty")
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create seccomp pipe failed: %w", err)
	}

	if _, err := writer.Write(prog); err != nil {
		reader.Close()
		writer.Close()
		return nil, fmt.Errorf("write seccomp BPF program failed: %w", err)
	}
	if err := writer.Close(); err != nil {
		reader.Close()
		return nil, fmt.Errorf("close seccomp pipe writer failed: %w", err)
	}
	return reader, nil
}
