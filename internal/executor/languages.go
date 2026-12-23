package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/restricted/process"
)

type LanguageInfo = docker.LanguageInfo
type LanguageInventory = docker.LanguageInventory
type LanguageStatus = docker.LanguageStatus

const (
	LanguagesPending     = docker.LanguagesPending
	LanguagesReady       = docker.LanguagesReady
	LanguagesUnavailable = docker.LanguagesUnavailable
	LanguagesFailed      = docker.LanguagesFailed
	languageProbeTimeout = 2 * time.Second
)

var (
	numericVersion = regexp.MustCompile(`^\d+\.\d+(\.\d+)?[A-Za-z0-9.+-]*$`)
	goExperiments  = regexp.MustCompile(`^[a-z0-9]+(,[a-z0-9]+)*$`)
)

type LocalLanguageSpec struct {
	Name          string
	Command       string
	VersionArgs   []string
	FileExt       string
	RunArgs       []string
	VersionParser func(output string) string
	// PrepareCommand customizes command setup for languages that need special
	// handling (e.g. Go needs a temp directory and GOCACHE). If nil, the
	// default behavior is used: write code to a temp file, run Command + RunArgs + file.
	// Returns: args, env, cleanup function, error.
	PrepareCommand func(code string) (args []string, env []string, cleanup func(), err error)
}

var languageSpecs = []LocalLanguageSpec{
	{
		Name:        "python",
		Command:     "python3",
		VersionArgs: []string{"--version"},
		FileExt:     ".py",
		VersionParser: func(output string) string {
			parts := strings.Fields(output)
			if len(parts) == 2 && parts[0] == "Python" {
				return parts[1]
			}
			return ""
		},
	},
	{
		Name:        "javascript",
		Command:     "node",
		VersionArgs: []string{"--version"},
		FileExt:     ".js",
		VersionParser: func(output string) string {
			if version, ok := strings.CutPrefix(strings.TrimSpace(output), "v"); ok {
				return version
			}
			return ""
		},
	},
	{
		Name:        "golang",
		Command:     "go",
		VersionArgs: []string{"version"},
		FileExt:     ".go",
		RunArgs:     []string{"run"},
		VersionParser: func(output string) string {
			parts := strings.Fields(output)
			if len(parts) >= 3 && parts[0] == "go" && parts[1] == "version" {
				if version, ok := strings.CutPrefix(parts[2], "go"); ok {
					base, experiments, experimental := strings.Cut(version, "-X:")
					if !experimental || goExperiments.MatchString(experiments) {
						return base
					}
				}
			}
			return ""
		},
		PrepareCommand: func(code string) ([]string, []string, func(), error) {
			tmpDir, err := os.MkdirTemp("", "gocode-")
			if err != nil {
				return nil, nil, nil, fmt.Errorf("failed to create temp dir: %w", err)
			}
			// Absolute, because the command may run in a requested working directory.
			if abs, absErr := filepath.Abs(tmpDir); absErr != nil {
				os.RemoveAll(tmpDir)
				return nil, nil, nil, fmt.Errorf("failed to resolve temp dir: %w", absErr)
			} else {
				tmpDir = abs
			}
			goFile := filepath.Join(tmpDir, "main.go")
			if err := os.WriteFile(goFile, []byte(code), 0644); err != nil {
				os.RemoveAll(tmpDir)
				return nil, nil, nil, fmt.Errorf("failed to write go file: %w", err)
			}
			args := []string{"run", goFile}
			env := append(os.Environ(), "GOCACHE="+filepath.Join(tmpDir, "cache"), "GOTMPDIR="+tmpDir)
			cleanup := func() { os.RemoveAll(tmpDir) }
			return args, env, cleanup, nil
		},
	},
}

// DefaultLocalLanguages is a detached copy for the v2 host execution backend.
// run_code itself always uses the private, fixed specs above.
var DefaultLocalLanguages = func() []LocalLanguageSpec {
	specs := slices.Clone(languageSpecs)
	for i := range specs {
		specs[i].VersionArgs = slices.Clone(specs[i].VersionArgs)
		specs[i].RunArgs = slices.Clone(specs[i].RunArgs)
	}
	return specs
}()

// LanguageDetector is a read-only adapter for standalone REST/MCP registrations.
// Runtime servers read the CodeExecutor inventory directly.
type LanguageDetector struct {
	read func() LanguageInventory
}

func (e *CodeExecutor) LanguageDetector() *LanguageDetector {
	return &LanguageDetector{read: e.LanguageInventory}
}

func (d *LanguageDetector) Inventory() LanguageInventory {
	if d == nil || d.read == nil {
		return LanguageInventory{Status: LanguagesPending}.Clone()
	}
	return d.read()
}

func (d *LanguageDetector) Detect() []LanguageInfo { return d.Inventory().Languages }
func (d *LanguageDetector) DetectNames() []string  { return d.Inventory().Names() }

// NewLanguageDetector is retained for standalone host callers without a code
// executor. Isolated modes need the actual CodeExecutor and cannot probe here.
func NewLanguageDetector(cfg *config.Config) *LanguageDetector {
	if cfg.IsDockerMode() || cfg.IsLocalRestrictedMode() {
		return &LanguageDetector{}
	}
	inventory := detectLanguages(context.Background(), config.ExecModeLocal, "", runHostVersion)
	return &LanguageDetector{read: inventory.Clone}
}

func findLanguageSpec(name string) (LocalLanguageSpec, bool) {
	for _, spec := range languageSpecs {
		if spec.Name == name {
			return spec, true
		}
	}
	return LocalLanguageSpec{}, false
}

func probeDockerLanguages(ctx context.Context, image string, run docker.VersionCommand) LanguageInventory {
	return detectLanguages(ctx, "container", image, run)
}

func detectLanguages(ctx context.Context, source, image string, run docker.VersionCommand) LanguageInventory {
	inventory := LanguageInventory{Status: LanguagesUnavailable, Languages: []LanguageInfo{}}
	for _, spec := range languageSpecs {
		version, missing := probeLanguage(ctx, spec, run)
		if version != "" {
			inventory.Languages = append(inventory.Languages, LanguageInfo{
				Name: spec.Name, Version: version, Image: image, Source: source,
				Command: spec.Command, FileExt: spec.FileExt, RunArgs: slices.Clone(spec.RunArgs),
			})
		} else if !missing {
			inventory.FailedCommands = append(inventory.FailedCommands, spec.Command)
		}
	}
	switch {
	case len(inventory.Languages) != 0:
		inventory.Status = LanguagesReady
	case len(inventory.FailedCommands) != 0:
		inventory.Status = LanguagesFailed
	}
	return inventory
}

func probeLanguage(parent context.Context, spec LocalLanguageSpec, run docker.VersionCommand) (version string, missing bool) {
	ctx, cancel := context.WithTimeout(parent, languageProbeTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return "", false
	}
	stdout, stderr, code, err := run(ctx, append([]string{spec.Command}, spec.VersionArgs...))
	if ctx.Err() != nil {
		return "", false
	}
	if errors.Is(err, exec.ErrNotFound) || err == nil && execsupervisor.CommandNotFound(spec.Command, stderr, code) {
		return "", true
	}
	if err != nil || code != 0 {
		return "", false
	}
	for line := range strings.SplitSeq(stdout+"\n"+stderr, "\n") {
		if v := spec.VersionParser(strings.TrimSpace(line)); numericVersion.MatchString(v) {
			return v, false
		}
	}
	return "", false
}

func runHostVersion(ctx context.Context, args []string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if cmd.Err != nil {
		return "", "", 1, cmd.Err
	}
	var output versionOutput
	cmd.Stdout, cmd.Stderr = &output, &output
	err := process.Run(cmd)
	return output.buf.String(), "", 0, err
}

// Keep only a small prefix of the output of a broken version command.
type versionOutput struct{ buf bytes.Buffer }

func (b *versionOutput) Write(p []byte) (int, error) {
	keep := min(len(p), max(0, 4096-b.buf.Len()))
	_, _ = b.buf.Write(p[:keep])
	return len(p), nil
}

func restrictedVersion(runner *restricted.Runner) docker.VersionCommand {
	return func(ctx context.Context, args []string) (string, string, int, error) {
		res, err := runner.Run(ctx, restricted.Request{Args: args, Timeout: languageProbeTimeout})
		if res == nil {
			return "", "", 1, err
		}
		return res.Stdout, res.Stderr, res.ExitCode, err
	}
}

func CheckLanguageInstalled(spec LocalLanguageSpec) (version string, ok bool) {
	version, _ = probeLanguage(context.Background(), spec, runHostVersion)
	return version, version != ""
}
