package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"agentcomputer/internal/client"
	"agentcomputer/internal/fstypes"

	"github.com/spf13/cobra"
)

// remotePath rejects a relative path before it reaches the server.
//
// The server resolves a relative path against its own working directory, not the
// caller's, so `agc fs ls src` would quietly mean a directory the user never
// named. The check is a literal leading slash rather than filepath.IsAbs because
// the path belongs to the server's filesystem, which is a Linux one no matter
// what agc is running on.
func remotePath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", fmt.Errorf("a path on the server is required")
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%q is relative: give an absolute path on the server, because a relative one would be resolved against the server's own working directory rather than yours (agc fs dirs lists where you may write)", p)
	}
	return p, nil
}

func newFSCommand(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "fs",
		Aliases: []string{"file"},
		Short:   "Read, write and list files on the server",
		Long: `Operate on files in the directories the server allows.

Every path is an absolute path on the server. In docker mode those are the host
paths the server itself sees, which are not the paths a command run with agc run
sees inside its container.

Run "agc fs dirs" to see where the server permits access.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		}),
	}

	cmd.AddCommand(
		newFSCatCommand(opts),
		newFSReadMultiCommand(opts),
		newFSWriteCommand(opts),
		newFSModifyCommand(opts),
		newFSListCommand(opts),
		newFSTreeCommand(opts),
		newFSStatCommand(opts),
		newFSFindCommand(opts),
		newFSGrepCommand(opts),
		newFSMkdirCommand(opts),
		newFSCopyCommand(opts),
		newFSMoveCommand(opts),
		newFSRemoveCommand(opts),
		newFSDirsCommand(opts),
	)
	attachFSCompletions(opts, cmd)
	return cmd
}

// attachFSCompletions wires tab completion of server paths onto the subcommands.
//
// It is a table here rather than a line in each constructor because the question
// it answers — how many of this command's positional arguments are paths on the
// server — is one worth being able to read at a glance. The count stops
// completion where the arguments stop being paths: fs write takes a path and then
// content, fs grep a path and then a pattern.
func attachFSCompletions(opts *globalOptions, cmd *cobra.Command) {
	// -1 means every argument, for a command that takes a list of paths.
	remoteArgs := map[string]int{
		"cat":        1,
		"read-multi": -1,
		"write":      1,
		"modify":     1,
		"ls":         1,
		"tree":       1,
		"stat":       1,
		"find":       1,
		"grep":       1,
		"mkdir":      1,
		"rm":         1,
		"cp":         2,
		"mv":         2,
	}

	for _, sub := range cmd.Commands() {
		if count, ok := remoteArgs[sub.Name()]; ok {
			sub.ValidArgsFunction = completeRemoteArgs(opts, count)
		}
	}
}

func newFSCatCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:     "cat <path>",
		Aliases: []string{"read"},
		Short:   "Print a file from the server",
		Long: `Print a file's contents on stdout.

A text file arrives as text. A binary one arrives base64-encoded and is decoded
before it is written, so redirecting the output reproduces the file byte for byte.

The server caps an inline read, so a large file has to be fetched with agc download
instead, which streams it.`,
		Example: `  agc fs cat /workspace/notes.txt
  agc fs cat /workspace/logo.png > logo.png`,
		Args: cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			path, err := remotePath(args[0])
			if err != nil {
				return err
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			return runFSCat(cmd.Context(), c, opts, path)
		}),
	}
}

func runFSCat(ctx context.Context, c *client.Client, opts *globalOptions, path string) error {
	res, err := c.ReadFile(ctx, fstypes.ReadRequest{Path: path})
	if err != nil {
		return err
	}

	// JSON reports what the server sent, encoding included, rather than a decoded
	// blob that would no longer be valid JSON for a binary file.
	if opts.out.format == formatJSON {
		return opts.out.json(res)
	}
	return writeFileBody(opts, res.Path, res.Content, res.Encoding)
}

func newFSWriteCommand(opts *globalOptions) *cobra.Command {
	var (
		file       string
		appendMode bool
	)

	cmd := &cobra.Command{
		Use:   "write <path> [content]",
		Short: "Write text to a file on the server",
		Long: `Write text to a file on the server, creating it and any missing parent
directories.

The content may be given three ways: inline as a single quoted argument, from a
local file with --file, or on stdin. Exactly one of the three; agc refuses to
guess when more than one is offered.

This sends the content as text. Use agc upload for a binary file, which streams it
instead of encoding it into a request body.`,
		Example: `  agc fs write /workspace/notes.txt 'hello'
  agc fs write /workspace/notes.txt --file ./local.txt
  date | agc fs write /workspace/stamp.txt --append`,
		Args: cobra.RangeArgs(1, 2),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			path, err := remotePath(args[0])
			if err != nil {
				return err
			}
			src, err := resolveSource(cmd.Context(), args[1:], file, "content")
			if err != nil {
				return err
			}

			c, err := newClient(opts)
			if err != nil {
				return err
			}
			res, err := c.WriteFile(cmd.Context(), fstypes.WriteRequest{
				Path:    path,
				Content: src.content,
				Append:  appendMode,
			})
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(res)
			}
			opts.out.printf("%s: %d bytes written, file is now %d bytes\n",
				res.Path, res.BytesWritten, res.Size)
			return nil
		}),
	}

	f := cmd.Flags()
	f.StringVarP(&file, "file", "f", "", "read the content from this local file")
	f.BoolVar(&appendMode, "append", false, "append instead of replacing the file")

	return cmd
}

func newFSListCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:     "ls <path>",
		Aliases: []string{"list"},
		Short:   "List a directory on the server",
		Args:    cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			path, err := remotePath(args[0])
			if err != nil {
				return err
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			res, err := c.ListDirectory(cmd.Context(), path)
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(res)
			}
			for _, entry := range res.Entries {
				size := strconv.FormatInt(entry.Size, 10)
				if entry.Type == fstypes.KindDir {
					size = "-"
				}
				opts.out.printf("%-9s %10s  %s\n", entry.Type, size, entry.Name)
			}
			return nil
		}),
	}
}

// newFSDirsCommand exposes the allowed directories. Without it the absolute path
// every other command needs would have to be guessed.
func newFSDirsCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:     "dirs",
		Aliases: []string{"allowed"},
		Short:   "List the directories the server allows access to",
		Args:    cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			dirs, err := c.ListAllowedDirectories(cmd.Context())
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(map[string][]string{"directories": dirs})
			}
			for _, dir := range dirs {
				opts.out.printf("%s\n", dir)
			}
			return nil
		}),
	}
}
