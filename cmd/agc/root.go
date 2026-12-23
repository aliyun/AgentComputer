package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"agentcomputer/internal/client"
	"agentcomputer/internal/version"

	"github.com/spf13/cobra"
)

// Environment variables agc reads when a flag is not given.
const (
	envURL   = "AGENT_COMPUTER_URL"
	envToken = "AGENT_COMPUTER_TOKEN"
)

// globalOptions holds the flags every command shares. They are resolved once,
// in newClient, against the environment.
type globalOptions struct {
	server         string
	token          string
	tokenFile      string
	outputRaw      string
	format         outputFormat
	requestTimeout time.Duration
	quiet          bool
	verbose        bool
	noColor        bool

	// out is built in the root's PersistentPreRunE, so every command shares one
	// printer with the resolved format.
	out *printer
}

func newRootCommand() *cobra.Command {
	opts := &globalOptions{}

	root := &cobra.Command{
		Use:   "agc",
		Short: "Command line client for a remote Agent Computer server",
		Long: `agc runs commands and code on a remote Agent Computer server and manages files
in the directories that server allows.

The server and token come from --server and --token, or from AGENT_COMPUTER_URL and
AGENT_COMPUTER_TOKEN in the environment. Paths are always absolute paths on the
server, inside one of its allowed directories.`,
		SilenceErrors: true,
		Version:       version.Version,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			format, err := parseOutputFormat(opts.outputRaw)
			if err != nil {
				return err
			}
			opts.format = format
			opts.out = newPrinter(opts)
			opts.out.stdout = cmd.OutOrStdout()
			opts.out.stderr = cmd.ErrOrStderr()
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	f := root.PersistentFlags()
	f.StringVarP(&opts.server, "server", "s", "",
		"Agent Computer server address, e.g. http://box:8080 (env "+envURL+")")
	f.StringVarP(&opts.token, "token", "t", "",
		"bearer token (env "+envToken+")")
	f.StringVar(&opts.tokenFile, "token-file", "",
		"read the bearer token from this file")
	f.StringVarP(&opts.outputRaw, "output", "o", string(formatText),
		"output format: text or json")
	f.DurationVar(&opts.requestTimeout, "request-timeout", 0,
		"deadline for a single request; exec calls extend it to cover the command's own timeout")
	f.BoolVarP(&opts.quiet, "quiet", "q", false,
		"suppress warnings and notices on stderr")
	f.BoolVarP(&opts.verbose, "verbose", "v", false,
		"report what agc is doing on stderr")
	f.BoolVar(&opts.noColor, "no-color", false,
		"disable coloured output")

	// Cobra's own "completion" command only prints a script and leaves the user to
	// work out where it belongs; ours detects the shell and can install it.
	root.CompletionOptions.DisableDefaultCmd = true

	root.AddCommand(
		newRunCommand(opts),
		newCodeCommand(opts),
		newHealthCommand(opts),
		newLanguagesCommand(opts),
		newFSCommand(opts),
		newSecretsCommand(opts),
		newUploadCommand(opts),
		newDownloadCommand(opts),
		newCompletionCommand(opts),
		newVersionCommand(opts),
	)

	return root
}

// newClient resolves the server and token, then builds the SDK client.
//
// Precedence is flags, then the environment, so a one-off call can override an
// exported default without unsetting it.
func newClient(opts *globalOptions) (*client.Client, error) {
	server := firstNonEmpty(opts.server, os.Getenv(envURL))
	if server == "" {
		return nil, fmt.Errorf("no server given: pass --server or set %s", envURL)
	}

	token, err := resolveToken(opts)
	if err != nil {
		return nil, err
	}

	c, err := client.New(client.Options{
		BaseURL: server,
		Token:   token,
		Timeout: opts.requestTimeout,
	})
	if err != nil {
		return nil, err
	}

	if opts.out != nil {
		address, _ := url.Parse(c.BaseURL())
		address.User = nil
		opts.out.debugf("server %s", address.String())
	}
	return c, nil
}

func resolveToken(opts *globalOptions) (string, error) {
	if opts.token != "" {
		return opts.token, nil
	}
	if opts.tokenFile != "" {
		return readTokenFile(opts.tokenFile)
	}
	if env := os.Getenv(envToken); env != "" {
		return env, nil
	}
	// An empty token is not an error here. /health needs none, and a server may
	// be running without auth; the 401 that follows says more than a guess would.
	return "", nil
}

func readTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return token, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// runE marks the command so cobra prints usage for a mistyped flag or a wrong
// number of arguments, but not for a failure that happens once the command is
// already under way — a connection refused is not a usage problem.
func runE(fn func(cmd *cobra.Command, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return fn(cmd, args)
	}
}
