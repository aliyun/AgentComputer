// Command confine runs a shell script in a local Linux environment isolated by
// bubblewrap (bwrap), with mandatory namespace and seccomp baselines. The
// isolation configuration a remote control plane would deliver as a JSON document
// is expressed here as
// command line flags.
//
// The tool is Linux-only, as the isolation it relies on (namespaces, seccomp,
// bwrap) is Linux-specific.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aliyun/AgentComputer/confine/internal/isolationerr"
	log "github.com/aliyun/AgentComputer/confine/internal/logger"
	"github.com/aliyun/AgentComputer/confine/runner"
)

// version is the tool version, overridable at build time with
// -ldflags "-X main.version=...".
var version = "dev"

// Process exit codes for outcomes that are not a script exit code. They follow
// the conventions of timeout(1) and the shell: 124 for a timeout, 125 for a
// failure of the wrapper itself, 2 for a usage error.
const (
	exitUsage         = 2
	exitTimeout       = 124
	exitIsolationFail = 125
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run parses the command line, executes the isolated script and returns the
// process exit code. It is separated from main so it can be exercised by tests.
func run(argv []string, stdout, stderr io.Writer) int {
	if managedInvocationRequested(argv) {
		return runManagedInvocation(argv, stdout)
	}
	opts, err := parseFlags(argv, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		var inputErr *restrictedInputError
		if errors.As(err, &inputErr) {
			return runner.RestrictedInputError(stdout, stderr, inputErr.checkOnly)
		}
		message := err.Error()
		if len(message) > flagOutputLimit {
			message = message[:flagOutputLimit]
		}
		fmt.Fprintf(stderr, "confine: %s\n", message)
		return exitUsage
	}
	if opts == nil {
		// --version / --help already produced their output.
		return 0
	}
	if opts.NetworkPolicy == nil {
		if err := log.Init(log.Options{Verbose: opts.Verbose, FilePath: opts.LogFile}); err != nil {
			fmt.Fprintf(stderr, "confine: %v\n", err)
			return exitIsolationFail
		}
	}

	request := runner.Request{
		ID:               opts.ID,
		Isolation:        opts.Isolation,
		Script:           opts.Script,
		WorkingDirectory: opts.WorkingDirectory,
		Timeout:          opts.Timeout,
		BwrapPath:        opts.BwrapPath,
		Stdout:           stdout,
		Stderr:           stderr,
		NetworkPolicy:    opts.NetworkPolicy,
	}

	if opts.DryRun {
		bwrapPath, args, isolationErr := runner.BuildArgsFor(request)
		if isolationErr != nil {
			return reportIsolationError(stderr, isolationErr, "")
		}
		fmt.Fprintln(stdout, strings.Join(append([]string{bwrapPath}, args...), " "))
		return 0
	}

	if opts.NetworkPolicy != nil {
		return runner.RunRestrictedCLI(request, opts.CheckNetwork)
	}
	result := runner.Run(log.GetLogger(), request)
	if result.Err != nil {
		return reportIsolationError(stderr, result.Err, result.InvalidField)
	}
	return result.ExitCode
}

// reportIsolationError prints an isolation-level failure and maps it to a process
// exit code. A isolation failure is always distinguishable from a script exit
// code: it is reported on stderr with its sub-code and exits 124 (timeout) or
// 125 (any other isolation failure).
func reportIsolationError(stderr io.Writer, err *isolationerr.Error, invalidField string) int {
	if invalidField != "" {
		fmt.Fprintf(stderr, "confine: %s: invalid %s: %s\n", err.SubCode, invalidField, err.Message)
	} else {
		fmt.Fprintf(stderr, "confine: %s: %s\n", err.SubCode, err.Message)
	}
	if err.SubCode == isolationerr.SubCodeTimeout {
		return exitTimeout
	}
	return exitIsolationFail
}
