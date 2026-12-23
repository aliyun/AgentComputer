package main

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"

	"agentcomputer/internal/fstypes"

	"github.com/spf13/cobra"
)

func newFSReadMultiCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:     "read-multi <path>...",
		Aliases: []string{"cat-many"},
		Short:   "Print several files from the server in one call",
		Long: `Read several files in a single request, which is one round trip instead of one
per file.

Each file is preceded by a "==> path <==" header, so the output stays readable
when several files run together. A file that could not be read does not fail the
others; its header carries the reason and the command exits non-zero.`,
		Example: `  agc fs read-multi /workspace/a.txt /workspace/b.txt`,
		Args:    cobra.MinimumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			paths := make([]string, 0, len(args))
			for _, arg := range args {
				p, err := remotePath(arg)
				if err != nil {
					return err
				}
				paths = append(paths, p)
			}
			if len(paths) > fstypes.MaxReadMultipleFiles {
				return fmt.Errorf("the server reads at most %d files per call, and %d were given; split the list",
					fstypes.MaxReadMultipleFiles, len(paths))
			}

			c, err := newClient(opts)
			if err != nil {
				return err
			}
			files, err := c.ReadMultipleFiles(cmd.Context(), paths)
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				if err := opts.out.json(files); err != nil {
					return err
				}
			}

			failed := 0
			for _, file := range files {
				if file.Error != "" {
					failed++
					if opts.out.format != formatJSON {
						opts.out.printf("==> %s <== %s\n", file.Path, file.Error)
					}
					continue
				}
				if opts.out.format == formatJSON {
					continue
				}
				opts.out.printf("==> %s <==\n", file.Path)
				if err := writeFileBody(opts, file.Path, file.Content, file.Encoding); err != nil {
					return err
				}
				// A file without a trailing newline would run into the next header.
				if !strings.HasSuffix(file.Content, "\n") {
					opts.out.printf("\n")
				}
			}
			// Reported after everything is printed, so the readable files are still
			// on stdout while the exit code records that not all of them were.
			if failed > 0 {
				return fmt.Errorf("%d of %d files could not be read", failed, len(files))
			}
			return nil
		}),
	}
}

// writeFileBody puts a file's own bytes on stdout, decoding base64 first when the
// server chose it for a binary file.
func writeFileBody(opts *globalOptions, path, content string, encoding fstypes.Encoding) error {
	if encoding == fstypes.EncodingBase64 {
		data, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return fmt.Errorf("decode %s: the server sent base64 that will not decode: %w", path, err)
		}
		return opts.out.writeRaw(data)
	}
	return opts.out.writeRaw([]byte(content))
}

func newFSTreeCommand(opts *globalOptions) *cobra.Command {
	var (
		depth          int
		followSymlinks bool
	)

	cmd := &cobra.Command{
		Use:   "tree <path>",
		Short: "Show a directory tree on the server",
		Long: `Walk a directory and print what is under it, one entry per line, indented by
depth. Directories carry a trailing slash.

The server walks three levels when no depth is given, so a deeper tree needs an
explicit --depth. It also leaves out symlinks unless --follow-symlinks is given.
Neither is reported in the output, which is why this is a command for looking
around rather than for taking an inventory; agc download -r walks a directory at a
time and misses nothing.`,
		Example: `  agc fs tree /workspace
  agc fs tree /workspace --depth 10`,
		Args: cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			path, err := remotePath(args[0])
			if err != nil {
				return err
			}
			if depth < 0 {
				return fmt.Errorf("--depth cannot be negative")
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}

			root, err := c.Tree(cmd.Context(), path, depth, followSymlinks)
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(root)
			}
			printTree(opts, root, 0)
			return nil
		}),
	}

	f := cmd.Flags()
	f.IntVar(&depth, "depth", 0, "how deep to walk; 0 leaves it to the server, which walks three levels")
	f.BoolVar(&followSymlinks, "follow-symlinks", false, "descend into symlinked directories")

	return cmd
}

// printTree indents by depth rather than drawing box characters, which would be
// mangled by a console that is not reading UTF-8. The trailing slash is what
// distinguishes a directory.
func printTree(opts *globalOptions, node *fstypes.FileNode, level int) {
	if node == nil {
		return
	}

	name := node.Name
	// The root is worth showing in full, since the name alone does not say which
	// directory was walked.
	if level == 0 {
		name = node.Path
	}
	if node.Type == fstypes.KindDir {
		name += "/"
	}
	opts.out.printf("%s%s\n", strings.Repeat("  ", level), name)

	for _, child := range node.Children {
		printTree(opts, child, level+1)
	}
}

func newFSStatCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:     "stat <path>",
		Aliases: []string{"info"},
		Short:   "Show metadata for a path on the server",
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

			info, err := c.GetFileInfo(cmd.Context(), path)
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(info)
			}

			kind := fstypes.KindFile
			if info.IsDirectory {
				kind = fstypes.KindDir
			}
			fields := [][2]string{
				{"path", info.Path},
				{"name", info.Name},
				{"type", kind},
				{"size", strconv.FormatInt(info.Size, 10)},
				{"permissions", info.Permissions},
				{"mime type", info.MIMEType},
				{"modified", formatTime(info.Modified)},
				{"created", formatTime(info.Created)},
				{"accessed", formatTime(info.Accessed)},
			}
			for _, field := range fields {
				if field[1] == "" {
					continue
				}
				opts.out.printf("%-12s %s\n", field[0], field[1])
			}
			return nil
		}),
	}
}

// formatTime renders a timestamp in local time, and renders a zero one as empty
// so stat can drop the line: some filesystems report no creation time, and
// "1970-01-01" would be a fact the server never claimed.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format(time.RFC3339)
}

func newFSFindCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:     "find <path> <pattern>",
		Aliases: []string{"search"},
		Short:   "Find files by name on the server",
		Long: `Search a directory tree for entries whose name matches a glob pattern.

This matches names, not contents; use agc fs grep to search inside files.`,
		Example: `  agc fs find /workspace '*.log'
  agc fs find /workspace 'test_*'`,
		Args: cobra.ExactArgs(2),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			path, err := remotePath(args[0])
			if err != nil {
				return err
			}
			pattern := args[1]
			if strings.TrimSpace(pattern) == "" {
				return fmt.Errorf("a name pattern is required, e.g. '*.log'")
			}

			c, err := newClient(opts)
			if err != nil {
				return err
			}
			res, err := c.SearchFiles(cmd.Context(), path, pattern)
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(res)
			}
			for _, match := range res.Matches {
				size := strconv.FormatInt(match.Size, 10)
				if match.Type == fstypes.KindDir {
					size = "-"
				}
				opts.out.printf("%-9s %10s  %s\n", match.Type, size, match.Path)
			}
			if len(res.Matches) == 0 {
				opts.out.warnf("nothing under %s matches %q", res.Path, pattern)
			}
			return nil
		}),
	}
}

func newFSGrepCommand(opts *globalOptions) *cobra.Command {
	var (
		depth      int
		maxResults int
	)

	cmd := &cobra.Command{
		Use:   "grep <path> <substring>",
		Short: "Search inside files on the server",
		Long: `Search the files under a directory for a literal substring, and print every
matching line as path:line:text.

The substring is literal, not a regular expression. The server skips files too
large to scan and caps how many matches it returns.`,
		Example: `  agc fs grep /workspace 'TODO'
  agc fs grep /workspace 'panic(' --depth 3 --max-results 50`,
		Args: cobra.ExactArgs(2),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			path, err := remotePath(args[0])
			if err != nil {
				return err
			}
			substring := args[1]
			if substring == "" {
				return fmt.Errorf("a substring to search for is required")
			}
			if depth < 0 {
				return fmt.Errorf("--depth cannot be negative; omit it for an unlimited walk")
			}
			if maxResults < 0 {
				return fmt.Errorf("--max-results cannot be negative; omit it for the server's default")
			}

			c, err := newClient(opts)
			if err != nil {
				return err
			}
			res, err := c.SearchWithinFiles(cmd.Context(), fstypes.GrepRequest{
				Path:       path,
				Substring:  substring,
				Depth:      depth,
				MaxResults: maxResults,
			})
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(res)
			}
			for _, match := range res.Matches {
				opts.out.printf("%s:%d:%s\n", match.Path, match.Line, match.Text)
			}
			if res.Truncated {
				opts.out.warnf("stopped at %d matches; there are more (raise --max-results)", len(res.Matches))
			}
			if len(res.Matches) == 0 {
				opts.out.warnf("no line under %s contains %q", res.Path, substring)
			}
			return nil
		}),
	}

	f := cmd.Flags()
	f.IntVar(&depth, "depth", 0, "how deep to walk; 0 walks the whole tree")
	f.IntVar(&maxResults, "max-results", 0,
		fmt.Sprintf("stop after this many matches; 0 uses the server's default of %d", fstypes.MaxSearchResults))

	return cmd
}
