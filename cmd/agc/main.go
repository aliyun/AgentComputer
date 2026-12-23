package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"agentcomputer/internal/client"
)

// exitFailure is what agc itself returns when a call could not be completed:
// unreachable server, rejected token, bad arguments.
//
// It is 255 so it cannot be confused with the exit code of a remote command,
// which agc passes through unchanged. A remote command that exits 255 is
// indistinguishable from an agc failure, which is the price of passing the code
// through at all; the stderr text tells the two apart.
const exitFailure = 255

// exitError carries a remote command's exit code up to main without a message,
// so that `agc run 'exit 3'` exits 3 and prints nothing extra.
type exitError struct {
	code int
}

func (e *exitError) Error() string {
	return fmt.Sprintf("remote command exited with status %d", e.code)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := newRootCommand().ExecuteContext(ctx)
	// ExecuteContext returns only after deferred staging cleanup has run.
	stop()
	if err != nil {
		os.Exit(report(err))
	}
}

// report prints err in the most useful form available and returns the exit code.
func report(err error) int {
	var exit *exitError
	if errors.As(err, &exit) {
		return exit.code
	}

	fmt.Fprintf(os.Stderr, "agc: %v\n", err)

	if client.IsUnauthorized(err) {
		fmt.Fprintln(os.Stderr, "agc: the server rejected the token; check --token, --token-file or AGENT_COMPUTER_TOKEN")
	}
	if apiErr, ok := client.AsAPIError(err); ok && apiErr.Retryable {
		fmt.Fprintln(os.Stderr, "agc: the server reports this as a transient failure, so retrying may succeed")
	}
	if hint := capabilityHint(err); hint != "" {
		fmt.Fprintln(os.Stderr, "agc: "+hint)
	}
	return exitFailure
}

// capabilityHint explains a refusal to send --cwd or --env. Nothing ran: an
// older server ignores both fields and would have run the command in its
// default directory with its default environment.
func capabilityHint(err error) string {
	var capErr *client.CapabilityError
	if !errors.As(err, &capErr) {
		return ""
	}
	if strings.Contains(capErr.Feature, "secrets") {
		return "nothing was sent: Secrets support must be confirmed; upgrade or enable the server capability; do not replace references with plaintext"
	}
	if capErr.Reason == client.CapabilityUnknown {
		return "nothing was run: the server did not report that it honours --cwd/--env, and an older server silently ignores them and runs in its default directory; upgrade the server, or drop the flags and use cd/export inside the command"
	}
	return "nothing was run; drop --cwd/--env and use cd/export inside the command instead"
}
