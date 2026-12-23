package main

import (
	"fmt"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/execopts"

	"github.com/spf13/cobra"
)

func newCodeCommand(opts *globalOptions) *cobra.Command {
	var (
		file     string
		language string
		timeout  time.Duration
		dryRun   bool
		flags    execFlags
	)

	cmd := &cobra.Command{
		Use:   "code [source]",
		Short: "Run a source file on the server",
		Long: `Run source code on the server in one of the languages it supports, and print
its output.

The source may be given three ways: inline as a single quoted argument, from a
local file with --file, or on stdin. Exactly one of the three.

--language is required, except with --file when the extension identifies it
(.py, .js, .mjs, .cjs, .go). Run "agc languages" to see what the server supports.

No size limit applies here: the server writes the source to a file before running
it in every mode, so even a long program travels inline.

--cwd and --env work as for "agc run". Code execution additionally reserves
TMPDIR, GOTMPDIR and GOCACHE, which agc rejects before sending anything.`,
		Example: `  agc code -l python 'print(sum(range(10)))'
  agc code -l python --env API_TOKEN --file ./call_api.py
  agc code --file ./analyse.py
  agc code -l golang --file ./main.go --timeout 2m
  cat script.py | agc code -l python`,
		Args: cobra.MaximumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			src, err := resolveSource(cmd.Context(), args, file, "source")
			if err != nil {
				return err
			}

			lang := language
			if lang == "" {
				inferred, ok := inferLanguage(src.fromFile)
				if !ok {
					return fmt.Errorf("no language given: pass --language, or use --file with a recognised extension")
				}
				lang = inferred
				opts.out.debugf("language %s inferred from %s", lang, src.fromFile)
			}

			seconds, clamped := timeoutSeconds(timeout, maxCodeTimeout)
			if clamped {
				opts.out.warnf("the server caps code at %s, so --timeout %s will be reduced to that",
					maxCodeTimeout, timeout)
			}

			exec, err := flags.resolve(cmd, execopts.Code)
			if err != nil {
				return err
			}

			if dryRun {
				opts.out.printf("POST /exec/code\nlanguage: %s\ntimeout: %d\n%scode:\n%s\n", lang, seconds, exec.dryRunLines(), src.content)
				return nil
			}

			c, err := newClient(opts)
			if err != nil {
				return err
			}
			opts.out.debugf("%d bytes of %s from %s", len(src.content), lang, src.origin)

			// Code confirms with the server that it honours --cwd and --env
			// before sending; there is no staging here to do it ahead of.
			res, err := c.Code(cmd.Context(), apitypes.CodeRequest{
				Language: lang,
				Code:     src.content,
				Timeout:  seconds,
				Cwd:      exec.cwd,
				Env:      exec.env,
				Secrets:  exec.secrets,
			})
			if err != nil {
				return err
			}
			return reportExec(opts.out, res)
		}),
	}

	f := cmd.Flags()
	f.StringVarP(&file, "file", "f", "", "read the source from this local file")
	f.StringVarP(&language, "language", "l", "", "language to run the source as")
	f.DurationVar(&timeout, "timeout", 0, "how long the server may let the code run (default: the server's own)")
	f.BoolVar(&dryRun, "dry-run", false, "report what would be sent without running anything")
	addExecFlags(cmd, &flags)

	_ = cmd.RegisterFlagCompletionFunc("language", completeLanguages(opts))

	return cmd
}
