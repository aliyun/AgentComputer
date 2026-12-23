// Package workdir manages the working directory of a single isolation run.
//
// Two strategies are supported:
//
//   - When no working directory is given, a private temporary directory
//     /tmp/confine-<id>-<ts>/ is created on the host with 0700 permission and
//     bind-mounted into the isolated environment as /workspace. HOME and PWD are pinned to
//     /workspace and the isolation starts with --chdir /workspace. The temporary
//     directory is removed on cleanup.
//   - When a working directory is given, that path is bind-mounted read-write
//     into the isolated environment at the same path. A caller-provided directory is neither
//     created nor removed here.
//
// The logic here is portable Go (no Linux-specific syscall), so it needs no
// build tag; the produced bwrap arguments are consumed by the Linux-only
// executor.
package workdir

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/aliyun/AgentComputer/confine/internal/isolationerr"
	log "github.com/aliyun/AgentComputer/confine/internal/logger"
)

const (
	// IsolationWorkspacePath is the fixed mount point exposed inside the isolated environment
	// for an auto-created temporary working directory.
	IsolationWorkspacePath = "/workspace"

	// tempWorkDirPerm restricts the host-side temporary working directory to the
	// current user only (owner rwx, no group/other access), as required for an
	// untrusted isolation workspace.
	tempWorkDirPerm = 0o700
)

// tmpBaseDir is the host directory under which temporary isolation working
// directories are created. It is a package variable (rather than a const) only
// so tests can redirect it.
var tmpBaseDir = "/tmp"

// WorkDir describes the working directory of one isolation run, tracking both the
// host-side path and the isolated-environment mount point.
type WorkDir struct {
	// hostPath is the directory on the host bind-mounted into the isolated environment.
	hostPath string
	// isolationPath is the path the working directory is exposed as inside the
	// isolation (/workspace for a temporary directory, or the caller-supplied
	// working directory otherwise).
	isolationPath string
	// temporary reports whether hostPath was auto-created here and therefore
	// must be removed on Cleanup.
	temporary bool
}

// Prepare resolves the working directory for the run identified by id.
//
// When workingDir is empty a private temporary directory is created under
// tmpBaseDir with 0700 permission and mapped to /workspace. When workingDir is
// non-empty it is used as-is (mounted at the same path inside the isolated environment).
//
// A failure to create or restrict the temporary directory is mapped to a
// IsolationSetupFailed error.
func Prepare(id, workingDir string) (*WorkDir, *isolationerr.Error) {
	logger := log.GetLogger().WithField("runId", id)

	// A caller-provided working directory is owned by the caller: mount it
	// read-write at the same path inside the isolated environment and never create or delete
	// it here.
	if workingDir != "" {
		logger.WithField("workingDir", workingDir).Info("Using caller-provided working directory")
		return &WorkDir{
			hostPath:      workingDir,
			isolationPath: workingDir,
			temporary:     false,
		}, nil
	}

	// Otherwise create a private temporary directory and map it to /workspace.
	hostPath := filepath.Join(tmpBaseDir, fmt.Sprintf("confine-%s-%d", id, time.Now().UnixNano()))
	if err := os.Mkdir(hostPath, tempWorkDirPerm); err != nil {
		return nil, isolationerr.NewSetupFailed(
			fmt.Sprintf("create isolation working directory failed: %v", err))
	}
	// Chmod defeats a permissive umask so the directory stays accessible to the
	// current user only (0700).
	if err := os.Chmod(hostPath, tempWorkDirPerm); err != nil {
		os.RemoveAll(hostPath)
		return nil, isolationerr.NewSetupFailed(
			fmt.Sprintf("restrict isolation working directory permission failed: %v", err))
	}

	logger.WithField("workingDir", hostPath).Info("Created temporary isolation working directory")
	return &WorkDir{
		hostPath:      hostPath,
		isolationPath: IsolationWorkspacePath,
		temporary:     true,
	}, nil
}

// Describe returns the working directory mapping Prepare would produce for the
// same arguments, without creating anything on the host. It backs the dry-run
// mode, where the bwrap command line is rendered but never executed. The
// reported temporary path is a placeholder: the real one carries a timestamp
// chosen at Prepare time.
func Describe(id, workingDir string) *WorkDir {
	if workingDir != "" {
		return &WorkDir{hostPath: workingDir, isolationPath: workingDir}
	}
	return &WorkDir{
		hostPath:      filepath.Join(tmpBaseDir, fmt.Sprintf("confine-%s-<timestamp>", id)),
		isolationPath: IsolationWorkspacePath,
		temporary:     true,
	}
}

// HostPath returns the host-side directory bind-mounted into the isolated environment.
func (w *WorkDir) HostPath() string {
	return w.hostPath
}

// IsolationPath returns the path the working directory is exposed as inside the
// isolation.
func (w *WorkDir) IsolationPath() string {
	return w.isolationPath
}

// IsTemporary reports whether the working directory was auto-created by Prepare
// (and thus removed on Cleanup).
func (w *WorkDir) IsTemporary() bool {
	return w.temporary
}

// BindArgs returns the bwrap arguments that bind-mount the working directory
// read-write into the isolated environment at IsolationPath.
func (w *WorkDir) BindArgs() []string {
	return []string{"--bind", w.hostPath, w.isolationPath}
}

// SetenvArgs returns the bwrap --setenv arguments pinning HOME and PWD to the
// isolated-environment working directory path.
func (w *WorkDir) SetenvArgs() []string {
	return []string{
		"--setenv", "HOME", w.isolationPath,
		"--setenv", "PWD", w.isolationPath,
	}
}

// ChdirArgs returns the bwrap --chdir argument setting the initial working
// directory inside the isolated environment.
func (w *WorkDir) ChdirArgs() []string {
	return []string{"--chdir", w.isolationPath}
}

// Cleanup removes the host-side temporary working directory created by Prepare.
// It is a no-op for a caller-provided working directory, which must never be
// deleted here, and tolerates a nil receiver.
func (w *WorkDir) Cleanup() error {
	if w == nil || !w.temporary {
		return nil
	}
	if err := os.RemoveAll(w.hostPath); err != nil {
		return fmt.Errorf("remove isolation working directory %q failed: %w", w.hostPath, err)
	}
	return nil
}
