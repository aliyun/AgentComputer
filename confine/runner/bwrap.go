package runner

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	log "github.com/aliyun/AgentComputer/confine/internal/logger"
)

// bwrapBinaryName is the file name of the Bubblewrap executable the confine
// tool drives.
const bwrapBinaryName = "bwrap"

// BwrapPathEnv names the environment variable holding an explicit path to the
// bwrap executable.
const BwrapPathEnv = "CONFINE_BWRAP"

// FindBwrap locates the bwrap executable to use, in decreasing priority:
//
//  1. explicitPath, i.e. the --bwrap flag;
//  2. the CONFINE_BWRAP environment variable;
//  3. a bwrap bundled next to the confine executable, which keeps a shipped
//     bundle pinned to the validated build;
//  4. bwrap found on $PATH.
//
// On success it returns the path to a regular, executable file. When no usable
// bwrap is found it returns a descriptive error, which callers map to the
// IsolationUnavailable error code.
func FindBwrap(explicitPath string) (string, error) {
	if explicitPath != "" {
		if !isExecutableFile(explicitPath) {
			return "", fmt.Errorf("bwrap %q is not an executable file", explicitPath)
		}
		return explicitPath, nil
	}

	if envPath := os.Getenv(BwrapPathEnv); envPath != "" {
		if !isExecutableFile(envPath) {
			return "", fmt.Errorf("bwrap %q from %s is not an executable file", envPath, BwrapPathEnv)
		}
		return envPath, nil
	}

	if selfDir, err := executableDir(); err == nil {
		bundled := filepath.Join(selfDir, bwrapBinaryName)
		if isExecutableFile(bundled) {
			log.GetLogger().WithField("bwrap", bundled).Info("Located bundled bwrap executable")
			return bundled, nil
		}
	}

	found, err := exec.LookPath(bwrapBinaryName)
	if err != nil {
		return "", fmt.Errorf("bwrap not found next to the confine executable nor on $PATH: %w", err)
	}
	log.GetLogger().WithField("bwrap", found).Info("Located bwrap executable on PATH")
	return found, nil
}

// executableDir returns the absolute directory containing the running
// executable. It relies on os.Executable (never os.Args[0]/$PATH) to obtain a
// reliable absolute path, and resolves symlinks so the returned directory
// reflects the real installation path.
func executableDir() (string, error) {
	exePath, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	return filepath.Dir(exePath), nil
}

// isExecutableFile reports whether path points to a regular file carrying at
// least one executable permission bit.
func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	if !info.Mode().IsRegular() {
		return false
	}
	return info.Mode().Perm()&0111 != 0
}
