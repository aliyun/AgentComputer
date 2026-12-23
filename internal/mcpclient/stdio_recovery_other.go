//go:build !linux

package mcpclient

import "os/exec"

func captureStdioRetirementEvidence(*exec.Cmd) (StdioRetirementEvidence, bool) {
	return StdioRetirementEvidence{}, false
}

func startupStdioGroupAbsent(StdioRetirementEvidence) bool { return false }
