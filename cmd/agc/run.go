package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path"
	"strings"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/client"
	"agentcomputer/internal/execopts"

	"github.com/spf13/cobra"
)

// maxInlineCommand is the point past which a shell command is staged as a file
// on the server instead of being sent inline.
//
// The server runs a command as `bash -c <command>`, which puts the whole thing in
// a single argv element, and Linux caps one element at MAX_ARG_STRLEN — 32 pages,
// 131072 bytes — with E2BIG beyond it. 96 KiB stops well short of that, leaving
// room for the wrapper the shell adds and for the difference between a byte count
// here and the kernel's.
const maxInlineCommand = 96 * 1024

func newRunCommand(opts *globalOptions) *cobra.Command {
	var (
		file    string
		timeout time.Duration
		dryRun  bool
		flags   execFlags
	)

	cmd := &cobra.Command{
		Use:     "run [command]",
		Aliases: []string{"sh"},
		Short:   "Run a shell command on the server",
		Long: `Run a shell command on the server and print its output.

The command may be given three ways: inline as a single quoted argument, from a
local file with --file, or on stdin. Exactly one of the three; agc refuses to
guess when more than one is offered.

agc exits with the remote command's own exit code, so a pipeline sees the same
status it would if the command had run locally.

A command longer than 96 KiB cannot travel as a single argument, so agc uploads
it to the server and runs the uploaded file instead. That is automatic and it
reports when it happens.

--cwd and --env apply to this run only: the directory is an absolute path where
the command executes (inside the container in docker mode), and --env NAME
takes the value from the local environment so it stays out of the command line.
agc first asks the server whether it honours them, and refuses to run otherwise,
because an older server would silently ignore them.`,
		Example: `  agc run 'ls -la /workspace'
  agc run --cwd /workspace/app --env CI=1 'make test'
  agc run --file ./deploy.sh
  echo 'uname -a' | agc run
  agc run - < ./deploy.sh
  agc run 'sleep 30' --timeout 1m`,
		Args: cobra.MaximumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			src, err := resolveSource(cmd.Context(), args, file, "command")
			if err != nil {
				return err
			}

			seconds, clamped := timeoutSeconds(timeout, maxShellTimeout)
			if clamped {
				opts.out.warnf("the server caps a shell command at %s, so --timeout %s will be reduced to that",
					maxShellTimeout, timeout)
			}

			exec, err := flags.resolve(cmd, execopts.Shell)
			if err != nil {
				return err
			}

			if dryRun {
				return runShell(cmd.Context(), nil, opts, src, seconds, exec, true)
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			return runShell(cmd.Context(), c, opts, src, seconds, exec, false)
		}),
	}

	f := cmd.Flags()
	f.StringVarP(&file, "file", "f", "", "read the command from this local file")
	f.DurationVar(&timeout, "timeout", 0, "how long the server may let the command run (default: the server's own)")
	f.BoolVar(&dryRun, "dry-run", false, "report what would be sent without running anything")
	addExecFlags(cmd, &flags)

	return cmd
}

func runShell(ctx context.Context, c *client.Client, opts *globalOptions, src source, seconds int, exec execOptions, dryRun bool) error {
	out := opts.out
	out.debugf("command is %d bytes from %s", len(src.content), src.origin)

	// Check before staging an over-long command, so unsupported options cannot
	// leave an upload behind. Shell reuses the answer only while it is cacheable
	// and fresh; inline commands rely on Shell's own check to avoid a second
	// discovery when the server does not allow caching.
	if !dryRun && !exec.empty() && len(src.content) > maxInlineCommand {
		if err := c.CheckExecOptions(ctx, execopts.Shell, exec.cwd, exec.env, exec.secrets); err != nil {
			return err
		}
	}

	command := src.content
	if len(command) > maxInlineCommand {
		if dryRun {
			out.printf("POST /exec/shell\ntimeout: %d\n%scommand: %d bytes (would require mode-dependent staging; no network in dry run)\n", seconds, exec.dryRunLines(), len(command))
			return nil
		}
		staged, cleanup, err := stageCommand(ctx, c, out, src, dryRun)
		if err != nil {
			return err
		}
		if cleanup != nil {
			defer cleanup()
		}
		command = staged
	}

	if dryRun {
		out.printf("POST /exec/shell\ntimeout: %d\n%scommand:\n%s\n", seconds, exec.dryRunLines(), command)
		return nil
	}

	res, err := c.Shell(ctx, apitypes.ShellRequest{Command: command, Timeout: seconds, Cwd: exec.cwd, Env: exec.env, Secrets: exec.secrets})
	if err != nil {
		return err
	}
	return reportExec(out, res)
}

// stageCommand uploads an over-long command to the server and returns the short
// command that runs it, plus the cleanup that removes the upload.
//
// What is possible here depends on the execution mode, which is why the mode is
// fetched only now: a call under the threshold should not pay for a request it
// does not need.
func stageCommand(ctx context.Context, c *client.Client, out *printer, src source, dryRun bool) (command string, cleanup func(), err error) {
	langs, err := c.Languages(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("the command is %d bytes and has to be staged as a file, but the server's execution mode could not be determined: %w",
			len(src.content), err)
	}

	switch langs.Mode {
	case modeLocalRestricted:
		// confine receives the script on its stdin and writes it to a file
		// itself, so there is no argument for the kernel to reject. Sending it
		// inline is both correct and cheaper than an upload.
		out.debugf("%d bytes sent inline: %s mode passes the script on stdin, so no argument limit applies",
			len(src.content), modeLocalRestricted)
		return src.content, nil, nil

	case modeDocker:
		// TODO: stage in docker mode. It needs the volume mapping — the file
		// API writes host paths while the command runs against container paths —
		// and no authenticated endpoint exposes it today.
		return "", nil, fmt.Errorf(`the command is %d bytes, past the %d agc will send as a single argument, and agc cannot stage it automatically in %s mode yet:
the file API writes to host paths while the command runs against container paths, and the server does not expose the mapping between them.
Do it in two steps instead, using your own volume mapping:
  agc upload %s /host/path/to/workspace/script.sh
  agc run 'bash /container/path/to/workspace/script.sh'`,
			len(src.content), maxInlineCommand, modeDocker, stagingSourceHint(src))

	case modeLocal:
		return stageLocal(ctx, c, out, src, dryRun)

	default:
		return "", nil, fmt.Errorf("the command is %d bytes and has to be staged as a file, but the server reported an unknown execution mode %q",
			len(src.content), langs.Mode)
	}
}

// stageLocal writes the command into the first allowed directory and returns
// `bash <path>`. In local mode the file API and the command see the same
// filesystem, which is what makes this safe.
func stageLocal(ctx context.Context, c *client.Client, out *printer, src source, dryRun bool) (string, func(), error) {
	dirs, err := c.ListAllowedDirectories(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("the command is %d bytes and has to be staged as a file, but the server's allowed directories could not be read: %w",
			len(src.content), err)
	}
	if len(dirs) == 0 {
		return "", nil, fmt.Errorf("the command is %d bytes and has to be staged as a file, but the server allows no directories to write it to",
			len(src.content))
	}

	name, err := stagingName()
	if err != nil {
		return "", nil, err
	}
	remote := path.Join(dirs[0], name)

	if dryRun {
		out.noticef("would stage %d bytes as %s and run: bash %s", len(src.content), remote, remote)
		return "bash " + shellQuote(remote), nil, nil
	}

	if _, err := c.Upload(ctx, remote, name, strings.NewReader(src.content)); err != nil {
		return "", nil, fmt.Errorf("stage the command as %s: %w", remote, err)
	}
	out.noticef("staged %d bytes as %s, because a command that long cannot be passed as an argument", len(src.content), remote)

	cleanup := func() {
		// A fresh context: the run's own may already be cancelled or expired,
		// and the staged file has to go either way.
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := c.DeleteFile(delCtx, remote, false); err != nil {
			out.warnf("could not remove the staged script %s: %v", remote, err)
		}
	}

	// bash <file> rather than bash -c: the point of staging is to keep the
	// script out of the argument list entirely.
	return "bash " + shellQuote(remote), cleanup, nil
}

// stagingName is unique per run so two concurrent invocations cannot overwrite
// each other's script. The leading dot keeps it out of a plain ls.
func stagingName() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate a staging file name: %w", err)
	}
	return fmt.Sprintf(".agc-stage-%d-%s.sh", time.Now().Unix(), hex.EncodeToString(b[:])), nil
}

func stagingSourceHint(src source) string {
	if src.fromFile != "" {
		return src.fromFile
	}
	return "./script.sh"
}

// shellQuote wraps s so the remote shell reads it as one literal word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
