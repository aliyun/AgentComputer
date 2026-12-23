//go:build linux

package runner

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/aliyun/AgentComputer/confine/internal/isolationerr"
	log "github.com/aliyun/AgentComputer/confine/internal/logger"
	"github.com/aliyun/AgentComputer/confine/model"
	"github.com/aliyun/AgentComputer/confine/network/policy"
	"github.com/aliyun/AgentComputer/confine/workdir"
)

// scriptFilePerm keeps the script readable only by its owner. It is applied
// explicitly with Chmod as well, to defeat a permissive umask.
const scriptFilePerm = 0o600

// Request describes one isolated script execution.
type Request struct {
	// ID labels the run; it is only used to name an auto-created working
	// directory and to tag log records.
	ID string
	// Isolation is the isolation constraint set, already parsed from the command
	// line. Run validates it before doing anything else.
	Isolation model.IsolationConfig
	// Script is the shell script content executed inside the isolated environment.
	Script string
	// WorkingDirectory, when non-empty, is bind-mounted read-write at the same
	// path inside the isolated environment and is never created nor removed by Run. When
	// empty, a private temporary directory is created and mapped to /workspace.
	WorkingDirectory string
	// Timeout bounds the run in seconds; zero or negative means no limit.
	Timeout int
	// BwrapPath optionally pins the bwrap executable (see FindBwrap).
	BwrapPath string
	// Stdout and Stderr receive the script output as it is produced.
	Stdout        io.Writer
	Stderr        io.Writer
	NetworkPolicy *policy.Policy
}

// Result is the outcome of one isolated run.
type Result struct {
	// ExitCode is the script's own exit code when Err is nil. When Err is
	// non-nil the isolation itself failed and the exit code carries no script
	// semantics.
	ExitCode int
	// Status is one of StatusSuccess, StatusFail or StatusTimeout.
	Status int
	// Err is non-nil only for isolation-level failures (configuration rejected,
	// bwrap unavailable, seccomp failure, timeout).
	Err *isolationerr.Error
	// InvalidField names the offending configuration field when Err reports a
	// rejected configuration.
	InvalidField string
}

// Run executes one script inside the isolated environment, from configuration validation to
// working directory cleanup:
//
//  1. validate the isolation configuration (paths, network mode);
//  2. locate the bwrap executable;
//  3. prepare the working directory and write the script into it with 0600;
//  4. run bwrap with the mandatory isolation and seccomp baseline, streaming
//     the script output to Request.Stdout/Stderr;
//  5. remove an auto-created working directory.
//
// The key distinction preserved from the isolation design: a nil Result.Err means
// the isolation infrastructure worked and Result.ExitCode is the script's own exit
// code; a non-nil Result.Err means an isolation-level problem.
func Run(logger log.Logger, req Request) Result {
	if req.Isolation.Networks == model.NetworkModeRestricted || req.NetworkPolicy != nil {
		return Result{ExitCode: 1, Status: StatusFail, Err: isolationerr.NewSetupFailed("restricted requires the one-shot CLI owner")}
	}
	if field, err := req.Isolation.Validate(); err != nil {
		logger.WithField("invalidField", field).WithError(err).Error("Isolation configuration rejected")
		return Result{ExitCode: 1, Status: StatusFail, Err: err, InvalidField: field}
	}

	bwrapPath, err := FindBwrap(req.BwrapPath)
	if err != nil {
		return Result{
			ExitCode: 1,
			Status:   StatusFail,
			Err:      isolationerr.NewUnavailable(fmt.Sprintf("bwrap unavailable: %v", err)),
		}
	}

	wd, taskErr := workdir.Prepare(req.ID, req.WorkingDirectory)
	if taskErr != nil {
		return Result{ExitCode: 1, Status: StatusFail, Err: taskErr}
	}
	defer func() {
		if cerr := wd.Cleanup(); cerr != nil {
			logger.WithError(cerr).Warn("Cleanup isolation working directory failed")
		}
	}()

	executor := NewExecutor(bwrapPath, req.Isolation, wd, req.Stdout, req.Stderr)
	if taskErr := writeScript(executor.HostScriptPath(), req.Script); taskErr != nil {
		return Result{ExitCode: 1, Status: StatusFail, Err: taskErr}
	}

	exitCode, status, taskErr := executor.Execute(logger, req.Timeout)
	return Result{ExitCode: exitCode, Status: status, Err: taskErr}
}

// BuildArgsFor assembles the bwrap command line the given request would run,
// without executing anything. It backs the --dry-run mode, so an operator can
// inspect the effective isolation before running a script.
func BuildArgsFor(req Request) (bwrapPath string, args []string, taskErr *isolationerr.Error) {
	if req.Isolation.Networks == model.NetworkModeRestricted || req.NetworkPolicy != nil {
		return buildRestrictedPlan(req)
	}
	if _, err := req.Isolation.Validate(); err != nil {
		return "", nil, err
	}
	bwrapPath, err := FindBwrap(req.BwrapPath)
	if err != nil {
		return "", nil, isolationerr.NewUnavailable(fmt.Sprintf("bwrap unavailable: %v", err))
	}

	wd := workdir.Describe(req.ID, req.WorkingDirectory)
	executor := NewExecutor(bwrapPath, req.Isolation, wd, nil, nil)
	return bwrapPath, executor.BuildArgs(), nil
}

// writeScript stores the script content in the working directory as script.sh
// with owner-only permission. The content is never logged.
func writeScript(hostScriptPath, content string) *isolationerr.Error {
	if err := os.WriteFile(hostScriptPath, []byte(content), scriptFilePerm); err != nil {
		return isolationerr.NewSetupFailed(fmt.Sprintf("write isolation script failed: %v", err))
	}
	// Chmod defeats a permissive umask so the script stays owner-only.
	if err := os.Chmod(hostScriptPath, scriptFilePerm); err != nil {
		return isolationerr.NewSetupFailed(
			fmt.Sprintf("restrict isolation script permission failed: %v", err))
	}
	log.GetLogger().WithField("script", filepath.Base(hostScriptPath)).Debug("Wrote isolation script")
	return nil
}
