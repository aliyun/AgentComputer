package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
)

// closeTimeout bounds a polite shutdown of an external MCP server before it is
// killed outright. A variable only so tests need not spend it.
var closeTimeout = 5 * time.Second

var errStdioExitUnverified = errors.New("MCP stdio process exit could not be verified")

// newStdioClient starts an external MCP server as a child process and returns
// both the client and the process handle.
//
// mcp-go can build the command itself, but then keeps it private, and we need
// the handle: transport.Stdio.Close() closes stdin and then calls cmd.Wait()
// with no deadline. A server sitting inside a tool call does read that EOF —
// but its shutdown path then closes the tool-call queue and waits on the worker
// pool, and the wedged worker never returns, so the child never exits and
// cmd.Wait() never comes back. Everything that closes a client here runs
// somewhere that cannot afford to block forever — an admin request goroutine,
// or the SIGTERM handler.
//
// The child also gets its own process group. What people configure is almost
// always a launcher ("npx …", "docker run …"), and killing the launcher alone
// leaves the real server running with the pipes still open.
func newStdioClient(command string, env []string, args []string) (*client.Client, *exec.Cmd, error) {
	var cmd *exec.Cmd

	c, err := client.NewStdioMCPClientWithOptions(command, env, args,
		transport.WithCommandFunc(func(_ context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
			// Same construction the transport does by default, minus
			// CommandContext: it would pass its own start context, which is
			// context.Background() anyway, so nothing is lost.
			child := exec.Command(command, args...)
			child.Env = append(os.Environ(), env...)
			setProcessGroup(child)
			cmd = child
			return child, nil
		}))
	if err != nil {
		return nil, nil, err
	}

	// The factory runs inside Start, which the constructor calls before
	// returning, so cmd is set by now.
	return c, cmd, nil
}

// closeStdioClient closes c, and if the transport has not let go within
// closeTimeout, kills the child's process group so that it does.
//
// It reports whether it had to resort to the kill. Callers may ignore that —
// the reason is logged either way — but it is the honest answer to "did this
// server shut down or was it put down", which is otherwise only inferable from
// how long the call took.
func closeStdioClient(name string, c *client.Client, cmd *exec.Cmd, reap ...bool) (killed bool) {
	killed, _ = shutdownStdioClient(name, c, cmd, len(reap) != 0 && reap[0])
	return killed
}

func shutdownStdioClient(name string, c *client.Client, cmd *exec.Cmd, verify bool) (killed bool, err error) {
	if c == nil {
		if verify {
			return false, errStdioExitUnverified
		}
		return false, nil
	}

	done := make(chan error, 1)
	go func() { done <- c.Close() }()

	select {
	case err = <-done:
	case <-time.After(closeTimeout):
		log.Printf("[mcpclient] %q did not shut down within %s; killing its process group", name, closeTimeout)
		killProcessGroup(cmd)
		killed = true
		// A cleanup receipt or live replacement requires an observed exit.
		// Best-effort shutdown without a receipt may leave reaping to the transport.
		if !verify {
			return killed, nil
		}
		select {
		case err = <-done:
		case <-time.After(closeTimeout):
			return killed, fmt.Errorf("%w after kill", errStdioExitUnverified)
		}
	}
	if err != nil {
		log.Printf("[mcpclient] error closing %q: %v", name, err)
	}
	if stdioProcessRetired(cmd) {
		return killed, nil // including a nonzero exit or a successful forced kill
	}
	if verify {
		err = errors.Join(errStdioExitUnverified, err)
	}
	return killed, err
}
