package main

import (
	"context"
	"io"
	"path"
	"strings"
	"time"

	"agentcomputer/internal/client"
	"agentcomputer/internal/fstypes"

	"github.com/spf13/cobra"
)

// completionTimeout bounds every request a tab press makes. A shell waiting on
// completion looks frozen, so an unreachable server has to give up quickly and
// leave the user typing the path by hand.
const completionTimeout = 2 * time.Second

// completionClient builds a client for a completion request: silent, because a
// warning printed while the user is mid-word corrupts the line they are editing,
// and short-deadlined.
func completionClient(opts *globalOptions) (*client.Client, error) {
	quiet := *opts
	quiet.out = &printer{stdout: io.Discard, stderr: io.Discard}
	quiet.requestTimeout = completionTimeout
	return newClient(&quiet)
}

// completeRemotePath offers the server's own paths, one directory level per tab.
//
// It is registered as the argument completion for every command that takes a path
// on the server, which is what makes those paths discoverable at all: they are
// absolute paths in a filesystem the local shell knows nothing about.
func completeRemotePath(opts *globalOptions) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		c, err := completionClient(opts)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}

		ctx, cancel := context.WithTimeout(cmd.Context(), completionTimeout)
		defer cancel()

		// Anything that is not yet an absolute path can only become one of the
		// allowed roots, since nothing else is reachable.
		if !strings.HasPrefix(toComplete, "/") {
			return completeAllowedDirs(ctx, c, "")
		}

		dir, prefix := path.Split(toComplete)
		listing, err := c.ListDirectory(ctx, path.Clean(dir))
		if err != nil {
			// The parent may be unreadable, denied, or simply half-typed. The roots
			// are still a useful answer, and a failed tab press should not be silent.
			return completeAllowedDirs(ctx, c, toComplete)
		}

		// Built from the directory as typed, not from the path the server reported:
		// that one has symlinks resolved, and substituting it would rewrite the
		// line the user is editing.
		parent := path.Clean(dir)
		suggestions := make([]string, 0, len(listing.Entries))
		hasDir := false
		for _, entry := range listing.Entries {
			if !strings.HasPrefix(entry.Name, prefix) {
				continue
			}
			full := path.Join(parent, entry.Name)
			if entry.Type == fstypes.KindDir {
				full += "/"
				hasDir = true
			}
			suggestions = append(suggestions, full)
		}

		directive := cobra.ShellCompDirectiveNoFileComp
		// Suppressing the space only matters when a suggestion can be continued;
		// doing it unconditionally would make every completed filename need a
		// space typed by hand.
		if hasDir {
			directive |= cobra.ShellCompDirectiveNoSpace
		}
		return suggestions, directive
	}
}

func completeAllowedDirs(ctx context.Context, c *client.Client, prefix string) ([]string, cobra.ShellCompDirective) {
	dirs, err := c.ListAllowedDirectories(ctx)
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}

	suggestions := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if !strings.HasPrefix(dir, prefix) {
			continue
		}
		suggestions = append(suggestions, dir+"/")
	}
	return suggestions, cobra.ShellCompDirectiveNoFileComp | cobra.ShellCompDirectiveNoSpace
}

// completeRemoteArgs completes the first count positional arguments as paths on
// the server and offers nothing beyond them. A count of -1 means every argument,
// which is what a variadic path list needs.
func completeRemoteArgs(opts *globalOptions, count int) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	remote := completeRemotePath(opts)
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if count >= 0 && len(args) >= count {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return remote(cmd, args, toComplete)
	}
}

// completePositions maps each positional argument to its own completion: a
// transfer command has one local path and one remote one, and offering the wrong
// filesystem for either is worse than offering nothing.
func completePositions(opts *globalOptions, kinds ...string) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	remote := completeRemotePath(opts)
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) >= len(kinds) {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		if kinds[len(args)] == "remote" {
			return remote(cmd, args, toComplete)
		}
		return nil, cobra.ShellCompDirectiveDefault
	}
}

// completeLanguages offers what the server reports it can run, rather than a list
// compiled into agc that would drift as languages are added or switched off.
func completeLanguages(opts *globalOptions) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		c, err := completionClient(opts)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}

		ctx, cancel := context.WithTimeout(cmd.Context(), completionTimeout)
		defer cancel()

		res, err := c.Languages(ctx)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		return res.Languages, cobra.ShellCompDirectiveNoFileComp
	}
}
