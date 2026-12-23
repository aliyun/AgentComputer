//go:build linux

package runner

import (
	"fmt"

	"github.com/aliyun/AgentComputer/confine/internal/isolationerr"
	log "github.com/aliyun/AgentComputer/confine/internal/logger"
	"github.com/aliyun/AgentComputer/confine/seccomp"
)

// Execute runs the isolated script end to end and maps the raw exit result
// onto a terminal status.
//
// Before launching bwrap it materializes the mandatory seccomp BPF filter as a
// pipe descriptor (seccomp.CreateSeccompFd) and hands it to SyncRun, which
// wires it into the bwrap child via --seccomp <fd>. A failure to build that
// descriptor means the isolation cannot enforce its seccomp baseline, so it is
// reported as IsolationSeccompFailed and the script never runs without the
// filter.
//
// It streams the script output through SyncRun and then classifies the outcome:
//
//   - A timeout is an isolation-level failure and is reported as IsolationTimeout,
//     regardless of any exit code observed from the killed process tree.
//   - A bwrap/seccomp infrastructure failure yields the corresponding isolation
//     error together with StatusFail; the exit code is not meaningful in this
//     case.
//   - Otherwise the script ran inside a correctly isolated environment and the
//     returned exitCode fully reflects the script result while taskErr stays
//     nil.
//
// That last distinction is the contract of this package: a nil taskErr means
// the isolation infrastructure worked and exitCode is the script's own, while a
// non-nil taskErr means an isolation-level problem.
func (e *Executor) Execute(logger log.Logger, timeout int) (exitCode int, status int, taskErr *isolationerr.Error) {
	if e.isolation.Networks == "restricted" {
		return 1, StatusFail, isolationerr.NewSetupFailed("restricted requires the one-shot CLI owner")
	}
	// Reject user-configured features the host kernel cannot honor. Unlike the
	// default isolation flags (which BuildArgs omits when unsupported), a
	// feature explicitly requested by the configuration must never be silently
	// dropped.
	if taskErr = e.validateConfiguredFeatures(); taskErr != nil {
		logger.WithError(taskErr).Error("Isolation configured feature unsupported by the host kernel")
		return 1, StatusFail, taskErr
	}

	// Build the compiled-in seccomp BPF filter and expose it as a readable fd
	// for bwrap. A failure here is an isolation infrastructure error: the seccomp
	// baseline is mandatory and cannot be skipped.
	seccompFile, err := seccomp.CreateSeccompFd()
	if err != nil {
		logger.WithError(err).Error("Create isolation seccomp filter failed")
		return 1, StatusFail, isolationerr.NewSeccompFailed(
			fmt.Sprintf("failed to load the seccomp BPF filter: %v", err))
	}
	// bwrap receives a duplicated descriptor at exec time; close the parent's
	// copy once the run has finished.
	defer seccompFile.Close()

	exitCode, status, err = e.SyncRun(logger, timeout, seccompFile)

	if status == StatusTimeout {
		return exitCode, StatusTimeout, isolationerr.NewTimeout(
			fmt.Sprintf("isolation command timed out after %d seconds", timeout))
	}

	taskErr, exitCode = e.classifyExitResult(nil, err)
	if taskErr != nil {
		// Isolation infrastructure failure (bwrap unavailable / setup failed /
		// seccomp violation): surface the isolation error and mark the run failed.
		// The exit code carries no useful script information here.
		return exitCode, StatusFail, taskErr
	}

	// bwrap established the isolation correctly and the script exited on its own;
	// exitCode reflects the script result and no isolation error is reported.
	return exitCode, StatusSuccess, nil
}

// validateConfiguredFeatures rejects configured isolation features that the host
// kernel cannot honor: an explicitly requested feature is never silently
// dropped — it fails the run as IsolationSetupFailed before the isolation is
// launched. This is the counterpart of the partial isolation applied to the
// default isolation flags in BuildArgs.
//
// The current mapping of configured features to kernel capabilities:
//   - Networks=share                        -> network namespace
//   - ReadonlyPaths/WritablePaths/HiddenPaths -> mount namespace (mounts and
//     path hiding only take effect inside a fresh mount namespace)
func (e *Executor) validateConfiguredFeatures() *isolationerr.Error {
	cap := e.isolationCapability()
	if e.isolation.Networks == networkModeShare && !cap.NetworkNamespaceAvailable {
		return isolationerr.NewSetupFailed(
			"Networks=share requires kernel network namespace support, which is unavailable on this host")
	}
	if !cap.MountNamespaceAvailable &&
		(len(e.isolation.ReadonlyPaths) > 0 || len(e.isolation.WritablePaths) > 0 || len(e.isolation.HiddenPaths) > 0) {
		return isolationerr.NewSetupFailed(
			"ReadonlyPaths/WritablePaths/HiddenPaths require kernel mount namespace support, which is unavailable on this host")
	}
	return nil
}
