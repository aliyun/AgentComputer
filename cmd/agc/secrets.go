package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/client"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func newSecretsCommand(opts *globalOptions) *cobra.Command {
	group := &cobra.Command{
		Use: "secrets", Short: "Manage write-only Secrets; reads return metadata only",
		Long: "Manage instance Secrets. Values cannot be read back. Use HTTPS or a protected local tunnel.\nWrites are never retried; an unknown outcome must be verified before writing again.",
	}
	list := &cobra.Command{Use: "list", Short: "List metadata, never values", Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			items, err := c.ListSecrets(cmd.Context())
			if err != nil {
				return err
			}
			if opts.format == formatJSON {
				return opts.out.json(struct {
					Items []apitypes.SecretInfo `json:"items"`
				}{items})
			}
			for _, info := range items {
				printSecret(opts.out, &info)
			}
			return nil
		}),
	}
	get := &cobra.Command{Use: "get name", Short: "Get metadata, never the value", Args: cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			if err := client.ValidateSecretName(args[0]); err != nil {
				return err
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			info, err := c.GetSecret(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return reportSecret(opts.out, info)
		}),
	}
	group.AddCommand(list, get, newSecretWriteCommand(opts, false), newSecretWriteCommand(opts, true), newSecretDeleteCommand(opts))
	return group
}

func printSecret(out *printer, info *apitypes.SecretInfo) {
	// Quote free text so terminal control sequences remain data.
	out.printf("%s\tversion=%d\tid=%q\tetag=%q\tdescription=%q\tcreated=%q\tupdated=%q\n", info.Name, info.Version, info.ID, info.ETag, info.Description, info.CreatedAt, info.UpdatedAt)
}

func reportSecret(out *printer, info *apitypes.SecretInfo) error {
	if out.format == formatJSON {
		return out.json(info)
	}
	printSecret(out, info)
	return nil
}

func newSecretWriteCommand(opts *globalOptions, update bool) *cobra.Command {
	var file, description string
	var stdin bool
	action := "create"
	if update {
		action = "update"
	}
	cmd := &cobra.Command{
		Use: action + " name", Short: action + " a Secret using hidden TTY input, a local file or explicit stdin",
		Long: "Values are never accepted in arguments or --value. File/stdin bytes are preserved, including trailing newlines.\nWithout a value source, create prompts on a TTY. Update with --description only changes the description;\notherwise update prompts on a TTY. Noninteractive value input requires --value-file or --value-stdin.\nUpdate reads metadata first and uses its exact ETag. No write or redirect is automatically retried.",
		Args: cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := client.ValidateSecretName(name); err != nil {
				return err
			}
			if err := client.ValidateSecretDescription(description); err != nil {
				return err
			}
			hasFile := cmd.Flags().Changed("value-file")
			if hasFile && file == "" {
				return errors.New("--value-file requires a local file")
			}
			if hasFile && stdin {
				return errors.New("--value-file and --value-stdin are mutually exclusive")
			}
			var value *string
			if !update || hasFile || stdin || !cmd.Flags().Changed("description") {
				text, err := readSecretInput(cmd, file, stdin)
				if err != nil {
					return err
				}
				value = &text
			}
			if err := cmd.Context().Err(); err != nil {
				return err
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			var info *apitypes.SecretInfo
			if update {
				var current *apitypes.SecretInfo
				current, err = c.GetSecret(cmd.Context(), name)
				if err != nil {
					return err
				}
				var desc *string
				if cmd.Flags().Changed("description") {
					desc = &description
				}
				info, err = c.UpdateSecret(cmd.Context(), name, value, desc, current.ETag)
			} else {
				info, err = c.CreateSecret(cmd.Context(), name, *value, description)
			}
			if err != nil {
				return err
			}
			return reportSecret(opts.out, info)
		}),
	}
	cmd.Flags().StringVar(&file, "value-file", "", "read the exact value bytes from this local file")
	cmd.Flags().BoolVar(&stdin, "value-stdin", false, "read the exact value bytes from stdin")
	cmd.Flags().StringVar(&description, "description", "", "nonsecret description; on update an empty string clears it")
	cmd.MarkFlagsMutuallyExclusive("value-file", "value-stdin")
	return cmd
}

func readSecretInput(cmd *cobra.Command, file string, stdin bool) (string, error) {
	if file != "" {
		f, err := openSourceFile(file)
		if err != nil {
			return "", errors.New("could not open secret value file")
		}
		defer f.Close()
		return readSecretStream(cmd.Context(), f)
	}
	if stdin {
		if f, ok := cmd.InOrStdin().(*os.File); ok {
			return readSecretStream(cmd.Context(), f)
		}
		return readSecretLimited(cmd.InOrStdin())
	}
	input, ok := cmd.InOrStdin().(*os.File)
	if !ok || !term.IsTerminal(int(input.Fd())) {
		return "", errors.New("secret value input requires a TTY; use --value-file or --value-stdin in automation")
	}
	fmt.Fprint(cmd.ErrOrStderr(), "Secret value (hidden; multiline values require file/stdin): ")
	text, err := readTTYInput(cmd.Context(), input, true, 8192)
	fmt.Fprintln(cmd.ErrOrStderr())
	if err != nil {
		return "", err
	}
	if err := client.ValidateSecretValue(text); err != nil {
		return "", err
	}
	return text, nil
}

// readTTYLine consumes only one bounded line, never including its Enter key.
// The caller supplies cancellable reads and restores any changed terminal state.
func readTTYLine(ctx context.Context, r io.Reader, hidden bool, limit int) (string, error) {
	data := make([]byte, 0, limit)
	var ch [1]byte
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		_, err := io.ReadFull(r, ch[:])
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) {
				return "", err
			}
			return "", errors.New("could not read TTY input")
		}
		switch ch[0] {
		case '\n', '\r':
			return string(data), nil
		case 3, 4: // Raw Ctrl-C/Ctrl-D never submit a partial secret.
			return "", context.Canceled
		case 8, 127:
			if hidden {
				_, size := utf8.DecodeLastRune(data)
				data = data[:len(data)-size]
				continue
			}
		case 21: // Raw Ctrl-U clears the hidden line.
			if hidden {
				data = data[:0]
				continue
			}
		}
		if len(data) == limit {
			return "", errors.New("TTY input exceeds maximum length")
		}
		data = append(data, ch[0])
	}
}

func readSecretLimited(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, 8193))
	if err != nil {
		return "", errors.New("could not read secret value input")
	}
	value := string(data)
	if err := client.ValidateSecretValue(value); err != nil {
		return "", err
	}
	return value, nil
}

func newSecretDeleteCommand(opts *globalOptions) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{Use: "delete name", Short: "Delete using the current ETag; running processes keep their old values", Args: cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := client.ValidateSecretName(name); err != nil {
				return err
			}
			if !yes {
				input, ok := cmd.InOrStdin().(*os.File)
				if !ok || !term.IsTerminal(int(input.Fd())) {
					return errors.New("deletion requires TTY confirmation or --yes")
				}
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			current, err := c.GetSecret(cmd.Context(), name)
			if err != nil {
				return err
			}
			if !yes {
				fmt.Fprintf(cmd.ErrOrStderr(), "Delete %s? New references will fail; running processes retain old values. [y/N]: ", name)
				line, err := readTTYInput(cmd.Context(), cmd.InOrStdin().(*os.File), false, 64)
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return err
				}
				if err != nil || (strings.TrimSpace(strings.ToLower(line)) != "y" && strings.TrimSpace(strings.ToLower(line)) != "yes") {
					return errors.New("deletion cancelled")
				}
			}
			if err := cmd.Context().Err(); err != nil {
				return err
			}
			if err := c.DeleteSecret(cmd.Context(), name, current.ETag); err != nil {
				return err
			}
			if opts.format == formatJSON {
				return opts.out.json(struct {
					Name    string `json:"name"`
					Deleted bool   `json:"deleted"`
				}{name, true})
			}
			opts.out.noticef("deleted %s; this does not revoke upstream credentials or running processes", name)
			return nil
		}),
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm deletion without a TTY prompt")
	return cmd
}
