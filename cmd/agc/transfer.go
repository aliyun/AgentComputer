package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"

	"agentcomputer/internal/client"

	"github.com/spf13/cobra"
)

func newUploadCommand(opts *globalOptions) *cobra.Command {
	var recursive bool

	cmd := &cobra.Command{
		Use:   "upload <local> <remote>",
		Short: "Upload a local file or directory to the server",
		Long: `Upload a local file to an absolute path on the server's own filesystem.

The remote path is where the server process itself writes, and execution mode does
not change that. In docker mode it is therefore the host path, not the path a
command inside the container sees. Those are the same string only when the volume
mapping puts the directory at the same path on both sides, which is the simplest
way to configure it; where they differ, upload to the allowed directory on the
host and run the file by the path the mapping gives it. A path that exists only
inside the container is refused, because it is not an allowed directory on the
host. agc fs dirs lists where you may write.

The file is streamed, so its size is bounded by what the server accepts rather
than by what fits in a request body. That is what makes this the way to transfer
a binary file, or anything large enough that agc fs write would refuse it.

If the remote path names an existing directory, the file is uploaded into it under
its local name. A local path of "-" reads stdin, in which case the remote path
must name the file to create.

With --recursive the local path is a directory and its tree is mirrored to the
server. The server has no archive endpoint, so that is one upload per file; run it
with --verbose to watch the progress. The destination follows the same rule: an
existing remote directory receives the local directory under its own name, and an
absent one is created as the directory itself.`,
		Example: `  agc upload ./data.csv /workspace/data.csv
  agc upload ./data.csv /workspace/        # uploads as /workspace/data.csv
  agc upload ./x.sh /workspace/x.sh        # docker: the host side of the volume
  tar cf - ./src | agc upload - /workspace/src.tar
  agc upload -r ./src /workspace/src`,
		Args: cobra.ExactArgs(2),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			remote, err := remotePath(args[1])
			if err != nil {
				return err
			}
			if recursive && args[0] == stdinMarker {
				return fmt.Errorf("stdin is a single stream, so it cannot be uploaded recursively; pipe it into one file instead")
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			if recursive {
				return runUploadDir(cmd.Context(), c, opts, args[0], remote)
			}
			return runUpload(cmd.Context(), c, opts, args[0], remote)
		}),
	}

	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false,
		"upload a directory tree, one file at a time")
	cmd.ValidArgsFunction = completePositions(opts, "local", "remote")

	return cmd
}

func runUpload(ctx context.Context, c *client.Client, opts *globalOptions, local, remote string) error {
	var (
		src  io.Reader
		name string
	)

	if local == stdinMarker {
		// Nothing to name the part after, so the remote path has to carry the
		// name. A trailing slash would upload into the directory as "-".
		src = os.Stdin
		name = path.Base(remote)
	} else {
		f, err := os.Open(local)
		if err != nil {
			return fmt.Errorf("open %s: %w", local, err)
		}
		defer f.Close()

		info, err := f.Stat()
		if err != nil {
			return fmt.Errorf("stat %s: %w", local, err)
		}
		if info.IsDir() {
			return fmt.Errorf("%s is a directory; agc uploads one file at a time, so archive it first: tar cf - %s | agc upload - %s.tar",
				local, local, remote)
		}
		src = f
		name = filepath.Base(local)
		opts.out.debugf("uploading %s, %d bytes", local, info.Size())
	}

	res, err := c.Upload(ctx, remote, name, src)
	if err != nil {
		return err
	}

	if opts.out.format == formatJSON {
		return opts.out.json(res)
	}
	opts.out.printf("%s: %d bytes\n", res.Path, res.BytesWritten)
	return nil
}

func newDownloadCommand(opts *globalOptions) *cobra.Command {
	var (
		recursive      bool
		followSymlinks bool
	)

	cmd := &cobra.Command{
		Use:   "download <remote> <local>",
		Short: "Download a file or directory from the server",
		Long: `Download a file from an absolute path on the server's own filesystem.

The remote path is what the server process itself reads, and execution mode does
not change that. In docker mode it is therefore the host path: a file a container
wrote is fetched by the host path its volume maps back to, which is the same string
only when both sides of the mapping use it. agc fs dirs lists the directories in
reach.

The file is streamed to disk, so it is never held in memory and its size is not
bounded the way an inline read is. This is how to retrieve output too large for
agc fs cat.

If the local path names an existing directory, the file is written inside it under
its remote name. A local path of "-" writes to stdout.

With --recursive the remote path is a directory and its tree is mirrored locally,
one download per file. Symlinks are dereferenced; one pointing at a directory is
skipped unless --follow-symlinks is given.`,
		Example: `  agc download /workspace/report.pdf ./report.pdf
  agc download /workspace/report.pdf .
  agc download /workspace/out/build.log .   # docker: the host side of the volume
  agc download /workspace/log.txt - | tail -20
  agc download -r /workspace/results ./results`,
		Args: cobra.ExactArgs(2),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			remote, err := remotePath(args[0])
			if err != nil {
				return err
			}
			if recursive && args[1] == stdinMarker {
				return fmt.Errorf("a directory tree cannot be written to stdout; give a local directory instead")
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			if recursive {
				return runDownloadDir(cmd.Context(), c, opts, remote, args[1], followSymlinks)
			}
			return runDownload(cmd.Context(), c, opts, remote, args[1])
		}),
	}

	f := cmd.Flags()
	f.BoolVarP(&recursive, "recursive", "r", false,
		"download a directory tree, one file at a time")
	f.BoolVar(&followSymlinks, "follow-symlinks", false,
		"with --recursive, descend into symlinked directories")
	cmd.ValidArgsFunction = completePositions(opts, "remote", "local")

	return cmd
}

func runDownload(ctx context.Context, c *client.Client, opts *globalOptions, remote, local string) error {
	if local == stdinMarker {
		body, _, _, err := c.Download(ctx, remote)
		if err != nil {
			return err
		}
		defer body.Close()
		if _, err := io.Copy(opts.out.stdout, body); err != nil {
			return fmt.Errorf("write %s to stdout: %w", remote, err)
		}
		return nil
	}

	dest := local
	if info, err := os.Stat(local); err == nil && info.IsDir() {
		dest = filepath.Join(local, path.Base(remote))
	}

	written, err := downloadTo(ctx, c, remote, dest)
	if err != nil {
		return err
	}

	if opts.out.format == formatJSON {
		return opts.out.json(map[string]any{"remote": remote, "local": dest, "bytes": written})
	}
	opts.out.printf("%s: %d bytes\n", dest, written)
	return nil
}

// downloadTo streams a remote file to dest and reports how many bytes arrived.
//
// It writes to a temporary file in the destination directory and renames it once
// the transfer finished, so an interrupted download cannot leave a half-written
// file where a complete one is expected.
func downloadTo(ctx context.Context, c *client.Client, remote, dest string) (int64, error) {
	root, err := os.OpenRoot(filepath.Dir(dest))
	if err != nil {
		return 0, fmt.Errorf("open destination directory: %w", err)
	}
	defer root.Close()
	return downloadToRoot(ctx, c, remote, root, filepath.Base(dest))
}

// All local operations remain relative to the same open root. Checking a path
// and then using os.CreateTemp/os.Rename would allow a swapped directory symlink
// to redirect a recursive download outside its destination tree.
func downloadToRoot(ctx context.Context, c *client.Client, remote string, root *os.Root, dest string) (int64, error) {
	parent, err := root.OpenRoot(filepath.Dir(dest))
	if err != nil {
		return 0, fmt.Errorf("open destination directory: %w", err)
	}
	defer parent.Close()
	root, dest = parent, filepath.Base(dest)
	body, _, size, err := c.Download(ctx, remote)
	if err != nil {
		return 0, err
	}
	defer body.Close()

	// Keep the temporary component short even when dest already reaches NAME_MAX.
	tmpName := ".agc-download-" + rand.Text()
	tmp, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create a temporary file next to %s: %w", dest, err)
	}
	defer func() {
		tmp.Close()
		root.Remove(tmpName)
	}()

	written, err := io.Copy(tmp, body)
	if err != nil {
		return 0, fmt.Errorf("download %s: %w", remote, err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("write %s: %w", tmpName, err)
	}
	// The server sends Content-Length, so a short read is detectable and must not
	// be renamed over the destination as if it were the whole file.
	if size >= 0 && written != size {
		return 0, fmt.Errorf("download %s: got %d bytes of %d", remote, written, size)
	}
	if err := root.Rename(tmpName, dest); err != nil {
		return 0, fmt.Errorf("move the download into place at %s: %w", dest, err)
	}
	return written, nil
}
