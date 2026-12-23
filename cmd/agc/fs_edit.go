package main

import (
	"fmt"

	"agentcomputer/internal/fstypes"

	"github.com/spf13/cobra"
)

func newFSModifyCommand(opts *globalOptions) *cobra.Command {
	var (
		find    string
		replace string
		regex   bool
		first   bool
	)

	cmd := &cobra.Command{
		Use:   "modify <path>",
		Short: "Replace text inside a file on the server",
		Long: `Replace text inside an existing file, in place.

By default every occurrence is replaced; --first stops after the first one. With
--regex the pattern is a Go regular expression and --replace may use $1 to refer
to a capture group.

An empty --replace deletes the matched text.`,
		Example: `  agc fs modify /workspace/app.conf --find 'debug=true' --replace 'debug=false'
  agc fs modify /workspace/app.py --find 'v[0-9]+' --replace 'v2' --regex
  agc fs modify /workspace/notes.txt --find 'TODO ' --replace '' --first`,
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

			req := fstypes.ReplaceRequest{
				Path:    path,
				Find:    find,
				Replace: replace,
				Regex:   regex,
			}
			// The field is a pointer because the server's default is "all", so only
			// --first has anything to say.
			if first {
				no := false
				req.AllOccurrences = &no
			}

			res, err := c.ModifyFile(cmd.Context(), req)
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(res)
			}
			// Zero replacements is not an error the server reports, but it almost
			// always means the pattern was wrong, so it must not look like success.
			if res.Replacements == 0 {
				opts.out.warnf("%s: nothing matched %q", res.Path, find)
			}
			opts.out.printf("%s: %d replacement(s), file is now %d bytes\n",
				res.Path, res.Replacements, res.Size)
			return nil
		}),
	}

	f := cmd.Flags()
	f.StringVar(&find, "find", "", "text or, with --regex, pattern to look for")
	f.StringVar(&replace, "replace", "", "what to put in its place; empty deletes the match")
	f.BoolVar(&regex, "regex", false, "treat --find as a regular expression")
	f.BoolVar(&first, "first", false, "replace only the first occurrence")
	_ = cmd.MarkFlagRequired("find")

	return cmd
}

func newFSRemoveCommand(opts *globalOptions) *cobra.Command {
	var recursive bool

	cmd := &cobra.Command{
		Use:     "rm <path>",
		Aliases: []string{"delete"},
		Short:   "Delete a file or directory on the server",
		Long: `Delete a file, or an empty directory.

A directory with anything in it needs --recursive, which the server will not
infer: deleting a tree is not what someone naming a directory usually meant.`,
		Example: `  agc fs rm /workspace/old.log
  agc fs rm /workspace/build --recursive`,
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

			res, err := c.DeleteFile(cmd.Context(), path, recursive)
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(res)
			}
			opts.out.printf("removed %s %s\n", res.Type, res.Path)
			return nil
		}),
	}

	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false,
		"delete a directory and everything in it")

	return cmd
}

func newFSCopyCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "cp <source> <destination>",
		Short: "Copy a file or directory on the server",
		Long: `Copy within the server's own filesystem, without the bytes travelling to this
machine and back. Both paths are absolute paths on the server.

A directory is copied with its contents.`,
		Example: `  agc fs cp /workspace/a.txt /workspace/b.txt
  agc fs cp /workspace/src /workspace/src.bak`,
		Args: cobra.ExactArgs(2),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			source, destination, err := remotePathPair(args[0], args[1])
			if err != nil {
				return err
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}

			res, err := c.CopyFile(cmd.Context(), source, destination)
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(res)
			}
			opts.out.printf("copied %s %s -> %s\n", res.Type, res.Source, res.Destination)
			return nil
		}),
	}
}

func newFSMoveCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:     "mv <source> <destination>",
		Aliases: []string{"rename"},
		Short:   "Move or rename a file or directory on the server",
		Example: `  agc fs mv /workspace/draft.md /workspace/final.md
  agc fs mv /workspace/a.txt /workspace/archive/a.txt`,
		Args: cobra.ExactArgs(2),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			source, destination, err := remotePathPair(args[0], args[1])
			if err != nil {
				return err
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}

			res, err := c.MoveFile(cmd.Context(), source, destination)
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(res)
			}
			opts.out.printf("moved %s %s -> %s\n", res.Type, res.Source, res.Destination)
			return nil
		}),
	}
}

func newFSMkdirCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "mkdir <path>",
		Short: "Create a directory on the server",
		Long: `Create a directory, and any missing parent directories with it.

An existing directory is not an error; the command reports that nothing needed
doing.`,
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

			res, err := c.CreateDirectory(cmd.Context(), path)
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(res)
			}
			if res.Created {
				opts.out.printf("created %s\n", res.Path)
			} else {
				opts.out.printf("%s already exists\n", res.Path)
			}
			return nil
		}),
	}
}

// remotePathPair validates both sides of a two-path operation, naming which one
// was wrong so the user does not have to work it out from the message.
func remotePathPair(source, destination string) (string, string, error) {
	src, err := remotePath(source)
	if err != nil {
		return "", "", fmt.Errorf("source: %w", err)
	}
	dst, err := remotePath(destination)
	if err != nil {
		return "", "", fmt.Errorf("destination: %w", err)
	}
	return src, dst, nil
}
