package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
)

// shellCompletion describes one shell agc can complete for: how to generate its
// script, where --install puts it, and what the user still has to do afterwards.
type shellCompletion struct {
	name string
	gen  func(root *cobra.Command, w io.Writer) error
	// target names the file --install writes. Always under the user's home, so
	// installing never asks for root; a system-wide install is a redirect away.
	target func() (string, error)
	// hint is what remains to be done once the script is in place. Every shell
	// gets one: the two that load it by themselves need to say so, or the user is
	// left wondering what they missed.
	hint func(path string) string
}

var completionShells = []shellCompletion{
	{
		name: "bash",
		gen: func(root *cobra.Command, w io.Writer) error {
			return root.GenBashCompletionV2(w, true)
		},
		target: func() (string, error) {
			dir, err := userDir("XDG_DATA_HOME", filepath.Join(".local", "share"))
			if err != nil {
				return "", err
			}
			return filepath.Join(dir, "bash-completion", "completions", "agc"), nil
		},
		hint: func(path string) string {
			return fmt.Sprintf("bash-completion 2.8 and newer picks this up on its own.\n"+
				"If agc <TAB> stays silent, add this to ~/.bashrc:\n\n  source %s", path)
		},
	},
	{
		name: "zsh",
		gen: func(root *cobra.Command, w io.Writer) error {
			return root.GenZshCompletion(w)
		},
		target: func() (string, error) {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			return filepath.Join(home, ".zsh", "completions", "_agc"), nil
		},
		hint: func(path string) string {
			return fmt.Sprintf("Add these to ~/.zshrc, then start a new shell:\n\n"+
				"  fpath=(%s $fpath)\n  autoload -U compinit && compinit", filepath.Dir(path))
		},
	},
	{
		name: "fish",
		gen: func(root *cobra.Command, w io.Writer) error {
			return root.GenFishCompletion(w, true)
		},
		target: func() (string, error) {
			dir, err := userDir("XDG_CONFIG_HOME", ".config")
			if err != nil {
				return "", err
			}
			return filepath.Join(dir, "fish", "completions", "agc.fish"), nil
		},
		hint: func(string) string {
			return "fish loads this by itself. Start a new shell and it is live."
		},
	},
	{
		name: "powershell",
		gen: func(root *cobra.Command, w io.Writer) error {
			return root.GenPowerShellCompletionWithDesc(w)
		},
		target: func() (string, error) {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			// PowerShell has no directory it scans, so this is only a tidy place to
			// keep the file: the profile is what actually loads it. These are where
			// pwsh keeps its own profile on each platform.
			if runtime.GOOS == "windows" {
				return filepath.Join(home, "Documents", "PowerShell", "Completions", "agc.ps1"), nil
			}
			return filepath.Join(home, ".config", "powershell", "Completions", "agc.ps1"), nil
		},
		hint: func(path string) string {
			return fmt.Sprintf("Add this to your profile, then start a new shell:\n\n  . %s\n\n"+
				"Run `notepad $PROFILE` (or `code $PROFILE`) to open it; `New-Item -Type File -Force $PROFILE` creates it first if needed.", path)
		},
	},
}

func newCompletionCommand(opts *globalOptions) *cobra.Command {
	var install bool

	names := make([]string, 0, len(completionShells))
	for _, s := range completionShells {
		names = append(names, s.name)
	}

	cmd := &cobra.Command{
		Use:   "completion [" + strings.Join(names, "|") + "]",
		Short: "Install or print the shell completion script",
		Long: `Print the completion script for a shell, or install it with --install.

Run with no arguments to see the shells agc can complete for and which one it
recommends for this machine. With --install and no shell named, that recommended
shell is used.

--install writes only under your home directory, so it never needs root, and it
never edits .bashrc, .zshrc or your PowerShell profile. Where a line is needed
in one of those, agc prints the line for you to add.

Completion covers subcommands, flags, language names and remote paths — agc asks
the server what a directory holds as you type it, which needs a reachable server
and a valid token.`,
		Example: `  agc completion                 # list the shells, marking the recommended one
  agc completion --install       # install for the recommended shell
  agc completion zsh --install   # install for zsh
  agc completion bash | sudo tee /etc/bash_completion.d/agc`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgs:         names,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && !install {
				listCompletionShells(opts)
				return nil
			}

			name, _ := recommendedShell()
			if len(args) == 1 {
				name = args[0]
			}
			shell, ok := findCompletionShell(name)
			if !ok {
				return fmt.Errorf("unknown shell %q: agc can complete for %s",
					name, strings.Join(names, ", "))
			}

			if install {
				return installCompletionScript(cmd, opts, shell)
			}
			return shell.gen(cmd.Root(), cmd.OutOrStdout())
		}),
	}

	cmd.Flags().BoolVar(&install, "install", false,
		"write the script where the shell will find it, instead of to stdout")

	return cmd
}

func findCompletionShell(name string) (shellCompletion, bool) {
	for _, s := range completionShells {
		if s.name == name {
			return s, true
		}
	}
	return shellCompletion{}, false
}

// recommendedShell picks the shell to mark, and says on what grounds. A
// recommendation without a reason gives the reader no way to tell whether it
// applies to them — $SHELL is a fact about their machine, the platform default
// is only a guess.
func recommendedShell() (name, reason string) {
	if _, ok := findCompletionShell(filepath.Base(os.Getenv("SHELL"))); ok {
		return filepath.Base(os.Getenv("SHELL")), "your $SHELL"
	}
	switch runtime.GOOS {
	case "windows":
		return "powershell", "this is Windows"
	case "darwin":
		return "zsh", "the default shell on macOS"
	default:
		return "bash", "the usual default on Linux"
	}
}

func listCompletionShells(opts *globalOptions) {
	recommended, reason := recommendedShell()

	opts.out.printf("Shells agc can complete for:\n\n")
	for _, s := range completionShells {
		if s.name == recommended {
			opts.out.printf("  %-12s recommended — %s\n", s.name, reason)
			continue
		}
		opts.out.printf("  %s\n", s.name)
	}

	opts.out.printf("\nInstall it for %s:\n\n  agc completion --install\n", recommended)
	opts.out.printf("\nOr print the script and place it yourself:\n\n  agc completion %s > /path/of/your/choosing\n", recommended)
}

func installCompletionScript(cmd *cobra.Command, opts *globalOptions, shell shellCompletion) error {
	path, err := shell.target()
	if err != nil {
		return err
	}

	// Generated in full before anything is written, so a failure halfway through
	// leaves the previous script intact rather than a truncated one.
	var script bytes.Buffer
	if err := shell.gen(cmd.Root(), &script); err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	if _, err := os.Lstat(path); err == nil {
		opts.out.noticef("replacing %s", path)
	}
	// Replace the directory entry, never follow an existing symlink or retain
	// the permissions of an older, possibly world-writable script.
	tmp, err := os.CreateTemp(dir, ".agc-completion-*")
	if err != nil {
		return fmt.Errorf("create completion script: %w", err)
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name())
	}()
	if _, err := tmp.Write(script.Bytes()); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		return fmt.Errorf("set permissions on %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("install %s: %w", path, err)
	}

	opts.out.printf("Wrote %s\n\n%s\n", path, shell.hint(path))
	return nil
}

// userDir resolves an XDG-style directory: the environment variable when it names
// an absolute path, and the documented default under $HOME otherwise.
func userDir(env, fallback string) (string, error) {
	if dir := os.Getenv(env); filepath.IsAbs(dir) {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, fallback), nil
}
