package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"agentcomputer/internal/client"
	"agentcomputer/internal/fstypes"
)

// The server has no archive endpoint, so a directory is transferred one file at a
// time. That is a round trip per file rather than per tree, which is why the
// recursive forms report progress with --verbose: a slow transfer should not look
// like a hung one.

// transferStats is what a recursive transfer reports when it finishes, or when it
// stops: a caller who has to resume needs to know how far it got.
type transferStats struct {
	Files int   `json:"files"`
	Dirs  int   `json:"directories"`
	Bytes int64 `json:"bytes"`
}

// remoteDirTarget applies the same rule scp does: an existing directory means
// "put it inside", anything absent means "this is the directory to create".
func remoteDirTarget(ctx context.Context, c *client.Client, remote, name string) (string, error) {
	info, err := c.GetFileInfo(ctx, remote)
	if err != nil {
		if client.IsNotFound(err) {
			return remote, nil
		}
		return "", err
	}
	if !info.IsDirectory {
		return "", fmt.Errorf("%s is a file on the server; a recursive transfer needs a directory as its destination", remote)
	}
	return path.Join(remote, name), nil
}

func runUploadDir(ctx context.Context, c *client.Client, opts *globalOptions, local, remote string) error {
	info, err := os.Stat(local)
	if err != nil {
		return fmt.Errorf("stat %s: %w", local, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory; drop --recursive to upload a single file", local)
	}

	base, err := remoteDirTarget(ctx, c, remote, filepath.Base(filepath.Clean(local)))
	if err != nil {
		return err
	}
	opts.out.noticef("uploading %s into %s", local, base)

	var stats transferStats
	walkErr := filepath.WalkDir(local, func(current string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("walk %s: %w", current, err)
		}

		rel, err := filepath.Rel(local, current)
		if err != nil {
			return fmt.Errorf("locate %s under %s: %w", current, local, err)
		}
		target := base
		if rel != "." {
			target = path.Join(base, filepath.ToSlash(rel))
		}

		if entry.IsDir() {
			// Uploading a file creates its parents, so a directory only needs a
			// call of its own when it is empty and would otherwise vanish.
			empty, err := isEmptyDir(current)
			if err != nil {
				return err
			}
			if !empty {
				return nil
			}
			if _, err := c.CreateDirectory(ctx, target); err != nil {
				return fmt.Errorf("create %s: %w", target, err)
			}
			stats.Dirs++
			opts.out.debugf("created empty directory %s", target)
			return nil
		}

		if !entry.Type().IsRegular() {
			skip, err := describeIrregular(current, entry)
			if err != nil {
				return err
			}
			if skip != "" {
				opts.out.warnf("skipped %s: %s", current, skip)
				return nil
			}
		}

		f, err := os.Open(current)
		if err != nil {
			return fmt.Errorf("open %s: %w", current, err)
		}
		defer f.Close()

		res, err := c.Upload(ctx, target, path.Base(target), f)
		if err != nil {
			return fmt.Errorf("upload %s to %s: %w", current, target, err)
		}
		stats.Files++
		stats.Bytes += res.BytesWritten
		opts.out.debugf("%s -> %s, %d bytes", current, target, res.BytesWritten)
		return nil
	})

	// The summary is printed even after a failure: a transfer that stopped
	// halfway left files on the server, and the count says how many.
	if walkErr != nil {
		reportTransfer(opts, stats)
		return walkErr
	}
	return finishTransfer(opts, stats, base)
}

func runDownloadDir(ctx context.Context, c *client.Client, opts *globalOptions, remote, local string, followSymlinks bool) error {
	info, err := c.GetFileInfo(ctx, remote)
	if err != nil {
		return err
	}
	if !info.IsDirectory {
		return fmt.Errorf("%s is not a directory on the server; drop --recursive to download a single file", remote)
	}

	base := local
	rel := "."
	if st, err := os.Stat(local); err == nil {
		if !st.IsDir() {
			return fmt.Errorf("%s is an existing file; a recursive transfer needs a directory as its destination", local)
		}
		rel = path.Base(remote)
		if rel == "/" {
			rel = "."
		} else if err := validateEntryName(rel); err != nil {
			return err
		}
		base = filepath.Join(local, rel)
	} else if !os.IsNotExist(err) {
		return err
	}
	// The caller chooses local; everything subsequently supplied by the server
	// is resolved through a directory handle, never through an absolute path.
	if err := os.MkdirAll(local, 0o755); err != nil {
		return err
	}
	anchor, err := os.OpenRoot(local)
	if err != nil {
		return err
	}
	defer anchor.Close()
	if st, err := anchor.Lstat(rel); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("destination %s is a symlink", base)
	}
	if err := anchor.MkdirAll(rel, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", base, err)
	}
	root, err := anchor.OpenRoot(rel)
	if err != nil {
		return err
	}
	defer root.Close()
	opts.out.noticef("downloading %s into %s", remote, base)

	var stats transferStats
	visited := map[string]bool{}
	if err := downloadTree(ctx, c, opts, root, remote, ".", followSymlinks, visited, &stats); err != nil {
		reportTransfer(opts, stats)
		return err
	}
	return finishTransfer(opts, stats, base)
}

// downloadTree mirrors one remote directory, then recurses.
//
// It walks a directory at a time rather than asking the tree endpoint for the
// whole shape at once, because tree reads a depth of 0 as three levels and leaves
// out any symlink it was not told to follow. Either would produce a local copy
// that is missing files while looking complete, which is worse than the extra
// round trips.
func downloadTree(ctx context.Context, c *client.Client, opts *globalOptions, root *os.Root, remote, dest string, followSymlinks bool, visited map[string]bool, stats *transferStats) error {
	listing, err := c.ListDirectory(ctx, remote)
	if err != nil {
		return err
	}
	// The server reports the path with symlinks resolved, so this is what makes a
	// followed link that points back up the tree terminate.
	if visited[listing.Path] {
		opts.out.warnf("skipped %s: it has already been copied, so a symlink loops back into the tree", remote)
		return nil
	}
	visited[listing.Path] = true

	if err := root.MkdirAll(dest, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dest, err)
	}
	stats.Dirs++

	for _, entry := range listing.Entries {
		if err := validateEntryName(entry.Name); err != nil {
			return err
		}
		target := filepath.Join(dest, entry.Name)

		switch entry.Type {
		case fstypes.KindDir:
			if err := downloadTree(ctx, c, opts, root, entry.Path, target, followSymlinks, visited, stats); err != nil {
				return err
			}

		case fstypes.KindSymlink:
			if !followSymlinks {
				opts.out.warnf("skipped %s: it is a symlink, which cannot be recreated remotely; pass --follow-symlinks to copy what it points at", entry.Path)
				continue
			}
			// A listing says an entry is a link but not what is behind it, and the
			// answer decides between recursing and downloading.
			linked, err := c.GetFileInfo(ctx, entry.Path)
			if err != nil {
				opts.out.warnf("skipped %s: %v", entry.Path, err)
				continue
			}
			if linked.IsDirectory {
				if err := downloadTree(ctx, c, opts, root, linked.Path, target, followSymlinks, visited, stats); err != nil {
					return err
				}
				continue
			}
			if err := downloadFile(ctx, c, opts, root, entry.Path, target, stats); err != nil {
				return err
			}

		default:
			if err := downloadFile(ctx, c, opts, root, entry.Path, target, stats); err != nil {
				return err
			}
		}
	}
	return nil
}

// Names from a remote listing are single path components, not paths. Reject
// both separator styles and volume/stream syntax even on Unix, so the same
// listing cannot acquire a different meaning on Windows.
func validateEntryName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\:\x00") || !filepath.IsLocal(name) {
		return fmt.Errorf("invalid directory entry name %q", name)
	}
	return nil
}

func downloadFile(ctx context.Context, c *client.Client, opts *globalOptions, root *os.Root, remote, dest string, stats *transferStats) error {
	written, err := downloadToRoot(ctx, c, remote, root, dest)
	if err != nil {
		return err
	}
	stats.Files++
	stats.Bytes += written
	opts.out.debugf("%s -> %s, %d bytes", remote, dest, written)
	return nil
}

func isEmptyDir(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", dir, err)
	}
	return len(entries) == 0, nil
}

// describeIrregular explains why a walked entry is not uploadable, or returns an
// empty reason when it is: a symlink to a regular file is dereferenced, because
// the file API cannot create a link and copying the target is the only meaning
// left.
func describeIrregular(path string, entry fs.DirEntry) (string, error) {
	if entry.Type()&fs.ModeSymlink == 0 {
		return fmt.Sprintf("it is a %s, not a regular file", entry.Type().String()), nil
	}

	info, err := os.Stat(path)
	if err != nil {
		return fmt.Sprintf("its target cannot be read: %v", err), nil
	}
	if info.IsDir() {
		return "it links to a directory, and a link cannot be recreated on the server", nil
	}
	if !info.Mode().IsRegular() {
		return "it links to something that is not a regular file", nil
	}
	return "", nil
}

func reportTransfer(opts *globalOptions, stats transferStats) {
	if stats.Files == 0 && stats.Dirs == 0 {
		return
	}
	opts.out.warnf("transferred %d file(s) and %d directory(ies), %d bytes, before stopping",
		stats.Files, stats.Dirs, stats.Bytes)
}

func finishTransfer(opts *globalOptions, stats transferStats, base string) error {
	if opts.out.format == formatJSON {
		return opts.out.json(map[string]any{"destination": base, "transferred": stats})
	}
	opts.out.printf("%s: %d file(s), %d directory(ies), %d bytes\n",
		base, stats.Files, stats.Dirs, stats.Bytes)
	return nil
}
