package main

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"agentcomputer/internal/client"
	"agentcomputer/internal/execopts"

	"github.com/spf13/cobra"
)

// execFlags are the raw --cwd and --env values shared by run and code.
type execFlags struct {
	cwd string
	// StringArray, not StringSlice: a slice flag splits on commas, which would
	// turn --env LIST=a,b into two broken entries.
	env     []string
	secrets []string
}

func addExecFlags(cmd *cobra.Command, f *execFlags) {
	flags := cmd.Flags()
	flags.StringVar(&f.cwd, "cwd", "", "working directory for this run: an absolute path where the command executes, not on this machine")
	flags.StringArrayVar(&f.env, "env", nil, "set NAME=VALUE for this run, or pass NAME to take the value from the local environment (repeatable)")
	flags.StringArrayVar(&f.secrets, "secret", nil, "inject ENV_NAME=secret-name for this run (repeatable); sends a reference, never downloads the value")
	noFiles := func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	// A local path is meaningless for a directory on the execution side, and
	// misleading in docker mode, so offer nothing rather than local files.
	_ = cmd.RegisterFlagCompletionFunc("cwd", noFiles)
	_ = cmd.RegisterFlagCompletionFunc("env", noFiles)
	_ = cmd.RegisterFlagCompletionFunc("secret", noFiles)
}

// execOptions are --cwd and --env after local parsing and validation.
type execOptions struct {
	cwd     *string
	env     map[string]string
	secrets map[string]string
}

func (o execOptions) empty() bool { return o.cwd == nil && len(o.env) == 0 && len(o.secrets) == 0 }

// resolve parses and validates the flags for kind, without contacting the
// server. Errors name the flag, and for --env its position, but never echo
// what was passed: a whole --env argument may be a secret.
func (f *execFlags) resolve(cmd *cobra.Command, kind execopts.Kind) (execOptions, error) {
	var options execOptions

	if cmd.Flags().Changed("cwd") {
		switch {
		case f.cwd == "":
			return execOptions{}, errors.New("invalid --cwd: must not be empty")
		case !strings.HasPrefix(f.cwd, "/"):
			return execOptions{}, errors.New("invalid --cwd: it is an absolute path where the command executes; agc does not resolve it against the local working directory")
		}
		if err := execopts.ValidateWorkingDir(f.cwd); err != nil {
			return execOptions{}, fmt.Errorf("invalid --cwd: %w", reasonOnly(err))
		}
		cwd := f.cwd
		options.cwd = &cwd
	}

	if len(f.env) > 0 {
		options.env = make(map[string]string, len(f.env))
		position := make(map[string]int, len(f.env))
		for i, arg := range f.env {
			n := i + 1
			name, value, hasValue := strings.Cut(arg, "=")
			if name == "" {
				return execOptions{}, fmt.Errorf("invalid --env #%d: expected NAME=VALUE or NAME", n)
			}
			// Checked per entry so the error can say which --env it was.
			if _, err := execopts.ValidateAndClone(execopts.Options{Env: map[string]string{name: ""}}, kind); err != nil {
				return execOptions{}, fmt.Errorf("invalid --env #%d: %w", n, reasonOnly(err))
			}
			if prev, dup := position[name]; dup {
				return execOptions{}, fmt.Errorf("invalid --env #%d: sets the same variable as --env #%d", n, prev)
			}
			if !hasValue {
				local, ok := os.LookupEnv(name)
				if !ok {
					return execOptions{}, fmt.Errorf("invalid --env #%d: no value given, and the variable is not set in the local environment", n)
				}
				value = local
			}
			position[name] = n
			if _, err := execopts.ValidateAndClone(execopts.Options{Env: map[string]string{name: value}}, kind); err != nil {
				return execOptions{}, fmt.Errorf("invalid --env #%d: %w", n, reasonOnly(err))
			}
			options.env[name] = value
		}
		// The count and total-size limits apply to the set as a whole.
		if _, err := execopts.ValidateAndClone(execopts.Options{Env: options.env}, kind); err != nil {
			return execOptions{}, fmt.Errorf("invalid --env: %w", reasonOnly(err))
		}
	}
	if len(f.secrets) > 0 {
		options.secrets = make(map[string]string, len(f.secrets))
		for i, arg := range f.secrets {
			target, name, ok := strings.Cut(arg, "=")
			if !ok || target == "" || client.ValidateSecretName(name) != nil {
				return execOptions{}, fmt.Errorf("invalid --secret #%d: expected ENV_NAME=secret-name with a valid secret name", i+1)
			}
			if _, duplicate := options.secrets[target]; duplicate {
				return execOptions{}, fmt.Errorf("invalid --secret #%d: duplicate target variable", i+1)
			}
			if _, conflict := options.env[target]; conflict {
				return execOptions{}, fmt.Errorf("invalid --secret #%d: target conflicts with --env", i+1)
			}
			options.secrets[target] = name
		}
		if _, err := execopts.ValidateAndClone(execopts.Options{Env: options.env, Secrets: options.secrets}, kind); err != nil {
			return execOptions{}, fmt.Errorf("invalid --secret: %w", reasonOnly(err))
		}
	}
	return options, nil
}

// reasonOnly strips execopts' "invalid <field>: " prefix, which would repeat
// the flag name agc already put in front, and keeps its safe reason.
func reasonOnly(err error) error {
	var invalid *execopts.InvalidArgumentError
	if errors.As(err, &invalid) {
		if invalid.Field == "cwd" || invalid.Field == "env" {
			return errors.New(invalid.Reason)
		}
		// "env name" and "env value": the flag already says env.
		return errors.New(strings.TrimPrefix(invalid.Field, "env ") + " " + invalid.Reason)
	}
	return err
}

// dryRunLines describes the options for a dry run: the directory, the variable
// names sorted, never their values, and that the server was not asked whether
// it honours them. It is empty when no option was given, so the dry-run output
// of a plain call is unchanged.
func (o execOptions) dryRunLines() string {
	if o.empty() {
		return ""
	}
	var b strings.Builder
	if o.cwd != nil {
		fmt.Fprintf(&b, "cwd: %s\n", *o.cwd)
	}
	if len(o.env) > 0 {
		names := make([]string, 0, len(o.env))
		for name := range o.env {
			names = append(names, name)
		}
		sort.Strings(names)
		fmt.Fprintf(&b, "env: %s (values not shown)\n", strings.Join(names, ", "))
	}
	if len(o.secrets) > 0 {
		names := make([]string, 0, len(o.secrets))
		for name := range o.secrets {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintf(&b, "secret: %s=%s (reference only, not resolved)\n", name, o.secrets[name])
		}
	}
	b.WriteString("capabilities: not checked in a dry run\n")
	return b.String()
}
