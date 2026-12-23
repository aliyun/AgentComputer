package main

import (
	"context"
	"fmt"
	"strings"

	"agentcomputer/internal/client"

	"github.com/spf13/cobra"
)

// healthReport is what `agc health` renders. It separates reachability from
// authentication because the two fail for different reasons and are fixed in
// different places: /health sits outside the auth group, so a server can answer
// it while still rejecting the token everything else needs.
type healthReport struct {
	Server        string   `json:"server"`
	Reachable     bool     `json:"reachable"`
	Authenticated bool     `json:"authenticated"`
	Mode          string   `json:"mode,omitempty"`
	Languages     []string `json:"languages,omitempty"`
	// Error holds why the authenticated probe failed, when it did. A rejected
	// token is the usual cause but not the only one.
	Error string `json:"error,omitempty"`
}

func newHealthCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "health",
		Short: "Check that the server is reachable and the token is accepted",
		Long: `Check the server two ways: an unauthenticated probe that reports whether it is
reachable at all, then an authenticated call that reports whether the token is
accepted and which execution mode the server runs in.

agc exits non-zero when either probe fails, so a script can use it as a gate.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			return runHealth(cmd.Context(), opts)
		}),
	}
}

func runHealth(ctx context.Context, opts *globalOptions) error {
	c, err := newClient(opts)
	if err != nil {
		return err
	}
	out := opts.out

	report := healthReport{Server: strings.TrimSuffix(c.BaseURL(), client.APIPrefix)}
	if err := c.Health(ctx); err != nil {
		return fmt.Errorf("%s is not reachable: %w", report.Server, err)
	}
	report.Reachable = true

	langs, authErr := c.Languages(ctx)
	if authErr == nil {
		report.Authenticated = true
		report.Mode = langs.Mode
		report.Languages = langs.Languages
	} else {
		report.Error = authErr.Error()
	}

	if out.format == formatJSON {
		if err := out.json(report); err != nil {
			return err
		}
	} else {
		out.printf("server: %s\n", report.Server)
		out.printf("reachable: yes\n")
		if report.Authenticated {
			out.printf("token: accepted\n")
			out.printf("mode: %s\n", report.Mode)
		} else {
			out.printf("token: rejected\n")
		}
	}

	if authErr != nil {
		return fmt.Errorf("the server is reachable but refused an authenticated call: %w", authErr)
	}
	return nil
}

func newLanguagesCommand(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:     "languages",
		Aliases: []string{"langs"},
		Short:   "List the languages the server can run",
		Long: `List the languages agc code can name, along with the server's execution mode.

Which languages are available depends on what is installed where the server runs,
so this is the authoritative list rather than anything agc knows in advance.`,
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			langs, err := c.Languages(cmd.Context())
			if err != nil {
				return err
			}

			if opts.out.format == formatJSON {
				return opts.out.json(langs)
			}
			opts.out.printf("mode: %s\n", langs.Mode)
			for _, lang := range langs.Languages {
				opts.out.printf("%s\n", lang)
			}
			return nil
		}),
	}
}
