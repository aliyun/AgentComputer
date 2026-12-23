//go:build !linux

package execsupervisor

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestUnsupportedMain(t *testing.T) {
	if os.Getenv("AGENT_COMPUTER_EXECSUPERVISOR_UNSUPPORTED_HELPER") == "1" {
		os.Exit(Main())
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestUnsupportedMain$")
	cmd.Env = append(os.Environ(), "AGENT_COMPUTER_EXECSUPERVISOR_UNSUPPORTED_HELPER=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != internalError {
		t.Fatalf("unsupported platform exit: %v", err)
	}
	if stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), "agentcomputer-exec:") || !strings.Contains(stderr.String(), "only on Linux") {
		t.Fatalf("unexpected unsupported-platform output: %q, %q", stdout.String(), stderr.String())
	}
}
