package fsops

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Delete removes a file, a symlink, or a directory tree when recursive is set.
// Refusing a non-recursive directory delete is what keeps a single wrong path
// from wiping a subtree.
func (o *Ops) Delete(path string, recursive bool) (*DeleteResult, error) {
	const op = "delete"

	validPath, info, err := o.statPath(op, path)
	if err != nil {
		return nil, err
	}

	// statPath resolves the leaf, so a request naming a symlink describes its
	// target — and with recursive it would take the target's whole tree. POSIX
	// deletes the link itself, so unlink the leaf instead of what it points at.
	requestedPath, err := filepath.Abs(path)
	if err != nil {
		return nil, wrapOSError(op, path, err)
	}
	leafInfo, err := os.Lstat(requestedPath)
	if err != nil {
		return nil, wrapOSError(op, requestedPath, err)
	}
	if leafInfo.Mode()&os.ModeSymlink != 0 {
		// Unlinking writes to the directory holding the link, so that directory
		// has to be inside the roots even when the target already is.
		if _, err := o.validatePath(op, filepath.Dir(requestedPath)); err != nil {
			return nil, err
		}
		if err := os.Remove(requestedPath); err != nil {
			return nil, wrapOSError(op, requestedPath, err)
		}
		return &DeleteResult{Path: requestedPath, Type: KindSymlink}, nil
	}

	if info.IsDir() {
		if !recursive {
			return nil, newError(TypeIsDir, op, validPath,
				"path is a directory; pass recursive=true to delete it")
		}
		if err := os.RemoveAll(validPath); err != nil {
			return nil, wrapOSError(op, validPath, err)
		}
		return &DeleteResult{Path: validPath, Type: KindDir}, nil
	}

	if err := os.Remove(validPath); err != nil {
		return nil, wrapOSError(op, validPath, err)
	}
	return &DeleteResult{Path: validPath, Type: KindFile}, nil
}

// Copy duplicates a file, or a directory tree recursively. Symlinks inside a
// tree are skipped rather than followed, so a link cannot smuggle data in from
// outside the allowed directories.
func (o *Ops) Copy(source, destination string) (*TransferResult, error) {
	const op = "copy"

	validSource, srcInfo, err := o.statPath(op, source)
	if err != nil {
		return nil, err
	}

	validDest, err := o.validatePath(op, destination)
	if err != nil {
		return nil, err
	}

	if srcInfo.IsDir() {
		if err := o.copyDir(validSource, validDest, validSource); err != nil {
			return nil, err
		}
		return &TransferResult{Source: validSource, Destination: validDest, Type: KindDir}, nil
	}

	if err := os.MkdirAll(filepath.Dir(validDest), dirPerm); err != nil {
		return nil, wrapOSError(op, filepath.Dir(validDest), err)
	}
	if err := o.copyFile(validSource, validDest); err != nil {
		return nil, err
	}
	return &TransferResult{Source: validSource, Destination: validDest, Type: KindFile}, nil
}

// Move renames a path. Both ends are validated, so a move can neither read from
// nor write to anywhere outside the allowed directories.
func (o *Ops) Move(source, destination string) (*TransferResult, error) {
	const op = "move"

	validSource, srcInfo, err := o.statPath(op, source)
	if err != nil {
		return nil, err
	}

	validDest, err := o.validatePath(op, destination)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(validDest), dirPerm); err != nil {
		return nil, wrapOSError(op, filepath.Dir(validDest), err)
	}

	if err := os.Rename(validSource, validDest); err != nil {
		return nil, wrapOSError(op, validSource, err)
	}

	return &TransferResult{
		Source:      validSource,
		Destination: validDest,
		Type:        entryType(srcInfo),
	}, nil
}

// isSubPath reports whether child sits under parent.
func isSubPath(parent, child string) bool {
	return strings.HasPrefix(
		withTrailingSeparator(filepath.Clean(child)),
		withTrailingSeparator(filepath.Clean(parent)),
	)
}

func (o *Ops) copyFile(src, dst string) error {
	const op = "copy"
	src, srcInfo, err := o.statPath(op, src)
	if err != nil {
		return err
	}
	dst, err = o.validatePath(op, dst)
	if err != nil {
		return err
	}
	if dstInfo, err := os.Stat(dst); err == nil {
		// Different names can still refer to the same inode through hardlinks.
		if os.SameFile(srcInfo, dstInfo) {
			return invalidErr(op, "source and destination are the same file")
		}
	} else if !os.IsNotExist(err) {
		return wrapOSError(op, dst, err)
	}

	sourceFile, err := os.Open(src)
	if err != nil {
		return wrapOSError(op, src, err)
	}
	defer sourceFile.Close()

	destFile, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, srcInfo.Mode().Perm())
	if err != nil {
		return wrapOSError(op, dst, err)
	}

	if _, err := io.Copy(destFile, sourceFile); err != nil {
		destFile.Close()
		return wrapOSError(op, dst, err)
	}
	if err := destFile.Close(); err != nil {
		return wrapOSError(op, dst, err)
	}

	// OpenFile only applies the mode when it creates the file, so an existing
	// destination still needs it set explicitly.
	if err := os.Chmod(dst, srcInfo.Mode().Perm()); err != nil {
		return wrapOSError(op, dst, err)
	}
	return nil
}

func (o *Ops) copyDir(src, dst, sourceRoot string) error {
	const op = "copy"
	src, srcInfo, err := o.statPath(op, src)
	if err != nil {
		return err
	}
	dst, err = o.copyDestination(dst, sourceRoot)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, srcInfo.Mode().Perm()); err != nil {
		return wrapOSError(op, dst, err)
	}

	entries, err := os.ReadDir(src)
	if err != nil {
		return wrapOSError(op, src, err)
	}

	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}

		srcPath := filepath.Join(src, entry.Name())
		dstPath, err := o.copyDestination(filepath.Join(dst, entry.Name()), sourceRoot)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if err := o.copyDir(srcPath, dstPath, sourceRoot); err != nil {
				return err
			}
			continue
		}
		if err := o.copyFile(srcPath, dstPath); err != nil {
			return fmt.Errorf("copy %s: %w", srcPath, err)
		}
	}

	return nil
}

func (o *Ops) copyDestination(dst, sourceRoot string) (string, error) {
	dst, err := o.validatePath("copy", dst)
	if err != nil {
		return "", err
	}
	// Pre-existing destination links can redirect a nested copy into its own
	// source, even when the top-level destination is safe.
	if isSubPath(sourceRoot, dst) {
		return "", invalidErr("copy", "destination is inside the source directory")
	}
	return dst, nil
}
