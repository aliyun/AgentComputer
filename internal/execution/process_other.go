//go:build !linux

package execution

import (
	"net"
	"os"
	"os/exec"
)

func platformAvailable() bool                      { return false }
func durableState(root *os.Root) error             { return nil }
func configureOwner(cmd *exec.Cmd)                 {}
func socketPair() (net.Conn, *os.File, error)      { return nil, nil, os.ErrInvalid }
func processInfo(pid int) (processIdentity, error) { return processIdentity{}, os.ErrInvalid }
func ownerGone(p processIdentity) bool             { return false }
func openPIDHandle(pid int) (*os.File, error)      { return nil, os.ErrInvalid }
func killPIDHandle(handle *os.File) error          { return os.ErrInvalid }
