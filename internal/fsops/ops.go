package fsops

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Ops performs filesystem operations confined to a fixed set of directories.
// It is stateless beyond that set, so it is safe for concurrent use.
type Ops struct {
	// allowedDirs are the configured names, accepted as request spellings.
	// Only resolvedDirs authorize the final target. Both lists are absolute,
	// cleaned and separator-terminated to avoid matching sibling prefixes.
	allowedDirs  []string
	resolvedDirs []string
	maxUpload    int64
}

// New validates the allowed directories and returns the Ops bound to them.
// maxUpload caps a streamed upload in bytes; zero disables the check.
func New(allowedDirs []string, maxUpload int64) (*Ops, error) {
	if len(allowedDirs) == 0 {
		return nil, fmt.Errorf("at least one allowed directory is required")
	}

	normalized := make([]string, 0, len(allowedDirs))
	resolvedDirs := make([]string, 0, len(allowedDirs))
	for _, dir := range allowedDirs {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve path %s: %w", dir, err)
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve directory %s: %w", abs, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("failed to access directory %s: %w", abs, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("path is not a directory: %s", abs)
		}
		normalized = append(normalized, withTrailingSeparator(abs))
		resolvedDirs = append(resolvedDirs, withTrailingSeparator(resolved))
	}

	return &Ops{allowedDirs: normalized, resolvedDirs: resolvedDirs, maxUpload: maxUpload}, nil
}

func withTrailingSeparator(path string) string {
	if strings.HasSuffix(path, string(filepath.Separator)) {
		return path
	}
	return path + string(filepath.Separator)
}

// AllowedDirs returns the configured absolute root names, preserving aliases
// for clients that use them to construct requests.
func (o *Ops) AllowedDirs() []string { return cleanDirs(o.allowedDirs) }

// ResolvedAllowedDirs returns a copy of the canonical confinement roots
// captured at construction, without performing any new filesystem resolution.
func (o *Ops) ResolvedAllowedDirs() []string { return cleanDirs(o.resolvedDirs) }

func cleanDirs(roots []string) []string {
	dirs := make([]string, len(roots))
	for i, dir := range roots {
		dirs[i] = filepath.Clean(dir)
	}
	return dirs
}

// MaxUploadSize reports the streamed-upload cap in bytes; zero means unlimited.
func (o *Ops) MaxUploadSize() int64 { return o.maxUpload }

func (o *Ops) isPathInAllowedDirs(path string) bool {
	return matchesDirectory(directoryCandidate(path), o.resolvedDirs)
}

func directoryCandidate(path string) string {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return ""
	}

	// An existing file is judged by the directory holding it.
	if info, err := os.Stat(absPath); err == nil && !info.IsDir() {
		absPath = filepath.Dir(absPath)
	}
	return withTrailingSeparator(absPath)
}

func matchesDirectory(candidate string, dirs []string) bool {
	for _, dir := range dirs {
		if strings.HasPrefix(candidate, dir) {
			return true
		}
	}
	return false
}

// validatePath resolves requestedPath and confirms it stays inside the allowed
// directories, following symlinks so that a link cannot be used to reach out.
// Missing path components are allowed for creation, but existing links along
// that path (including dangling links) must still resolve inside the roots.
func (o *Ops) validatePath(op, requestedPath string) (string, error) {
	if requestedPath == "" {
		return "", invalidErr(op, "path is required")
	}

	// "." and "./" are the two relative paths agents reach for most often;
	// resolving them against the process working directory keeps the tools
	// usable without making every relative path meaningful.
	if requestedPath == "." || requestedPath == "./" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", wrapOSError(op, requestedPath, err)
		}
		requestedPath = cwd
	}

	abs, err := filepath.Abs(requestedPath)
	if err != nil {
		return "", invalidErr(op, fmt.Sprintf("invalid path %q: %v", requestedPath, err))
	}

	candidate := directoryCandidate(abs)
	if !matchesDirectory(candidate, o.allowedDirs) && !matchesDirectory(candidate, o.resolvedDirs) {
		return "", deniedErr(op, abs, "path is outside the allowed directories")
	}

	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", wrapOSError(op, abs, err)
		}

		// A missing target may still be reached through a dangling symlink.
		// Resolve every existing component, including the leaf, rather than
		// treating all names below the nearest existing ancestor as plain names.
		links := 0
		realPath, err = resolveMissingPath(abs, &links)
		if err != nil {
			return "", wrapOSError(op, abs, err)
		}
	}

	if !o.isPathInAllowedDirs(realPath) {
		return "", deniedErr(op, abs, "symlink target is outside the allowed directories")
	}
	return realPath, nil
}

// resolveMissingPath is EvalSymlinks for absolute paths whose target may not
// exist yet. Returning the resolved path keeps subtree checks meaningful.
func resolveMissingPath(path string, links *int) (string, error) {
	volume := filepath.VolumeName(path)
	resolved := volume + string(filepath.Separator)
	pending := strings.Split(filepath.ToSlash(path[len(volume):]), "/")
	var missingErr error
	for len(pending) > 0 {
		component := pending[0]
		pending = pending[1:]
		switch component {
		case "", ".":
			continue
		case "..":
			// A nonexistent directory cannot be traversed. Collapsing it with
			// ".." could redirect an operation onto unrelated existing data.
			if missingErr != nil {
				return "", missingErr
			}
			resolved = filepath.Dir(resolved)
			continue
		}

		candidate := filepath.Join(resolved, component)
		if missingErr != nil {
			resolved = candidate
			continue
		}
		info, err := os.Lstat(candidate)
		if os.IsNotExist(err) {
			missingErr = err
			resolved = candidate
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if len(pending) > 0 && !info.IsDir() {
				return "", &os.PathError{Op: "lstat", Path: candidate, Err: syscall.ENOTDIR}
			}
			resolved = candidate
			continue
		}
		*links++
		if *links > 255 {
			return "", &os.PathError{Op: "readlink", Path: candidate, Err: syscall.ELOOP}
		}
		target, err := os.Readlink(candidate)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			volume = filepath.VolumeName(target)
			resolved = volume + string(filepath.Separator)
			target = target[len(volume):]
		}
		// Expand raw target components before the remaining suffix. Joining or
		// cleaning here would apply ".." before preceding symlinks are resolved.
		pending = append(strings.Split(filepath.ToSlash(target), "/"), pending...)
	}
	return resolved, nil
}

// statPath validates and stats in one step, since almost every operation needs
// to know whether the target is a file or a directory before it acts.
func (o *Ops) statPath(op, path string) (string, os.FileInfo, error) {
	validPath, err := o.validatePath(op, path)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(validPath)
	if err != nil {
		return "", nil, wrapOSError(op, validPath, err)
	}
	return validPath, info, nil
}

// requireDir is the guard for the operations that only make sense on a
// directory: List, Tree, Find and Grep.
func (o *Ops) requireDir(op, path string) (string, error) {
	validPath, info, err := o.statPath(op, path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", newError(TypeNotDir, op, validPath, "path is not a directory")
	}
	return validPath, nil
}

func entryType(info os.FileInfo) string {
	switch {
	case info.IsDir():
		return KindDir
	case info.Mode()&os.ModeSymlink != 0:
		return KindSymlink
	default:
		return KindFile
	}
}
