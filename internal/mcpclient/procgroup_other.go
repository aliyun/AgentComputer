//go:build !unix

package mcpclient

import "os/exec"

// Process groups are a POSIX notion. Elsewhere the best we can do is kill the
// process we started; grandchildren it spawned survive.
func setProcessGroup(*exec.Cmd) {}

func stdioProcessRetired(cmd *exec.Cmd) bool {
	return cmd != nil && cmd.ProcessState != nil
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
