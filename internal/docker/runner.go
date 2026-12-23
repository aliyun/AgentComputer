package docker

import (
	"context"
	"fmt"
	"slices"

	"agentcomputer/internal/execopts"
)

// ContainerRunner runs commands in docker containers. The trailing execution
// options are the caller's working directory and environment overrides for the
// user command alone; they never select or configure a container, which is the
// job of the volumes and RunOptions.
type ContainerRunner interface {
	RunBashCommand(ctx context.Context, image, command string, volumes []VolumeMount, opts *RunOptions, execution execopts.Options) (stdout, stderr string, exitCode int, err error)
	RunCode(ctx context.Context, image, code, command, fileExt string, runArgs []string, volumes []VolumeMount, opts *RunOptions, execution execopts.Options) (stdout, stderr string, exitCode int, err error)
	EnsureImage(ctx context.Context, image string) error

	ListContainers(ctx context.Context) ([]ContainerInfo, error)
	StopContainer(ctx context.Context, id string) error
	RemoveContainer(ctx context.Context, id string) error
	EngineInfo(ctx context.Context) (*EngineInfo, error)

	Shutdown(ctx context.Context) error
}

// LanguageRunner shares one inventory across all executors using the Computer.
// Registration installs the product's probe; it never runs the probe itself.
// RunCode must check the inventory on the same Computer it acquires for code.
type LanguageRunner interface {
	ContainerRunner
	RegisterLanguageProbe(LanguageProbe)
	LanguageInventory() LanguageInventory
}

// LanguageProbe runs fixed version commands in the current execution environment.
// The supplied command runner does not accept user execution options.
type LanguageProbe func(ctx context.Context, image string, run VersionCommand) LanguageInventory

type VersionCommand func(ctx context.Context, args []string) (stdout, stderr string, exitCode int, err error)

type LanguageStatus string

const (
	LanguagesPending     LanguageStatus = "pending"
	LanguagesReady       LanguageStatus = "ready"
	LanguagesUnavailable LanguageStatus = "unavailable"
	LanguagesFailed      LanguageStatus = "failed"
)

type LanguageInfo struct {
	Name    string   `json:"name"`
	Version string   `json:"version,omitempty"`
	Image   string   `json:"image,omitempty"`
	Command string   `json:"command"`
	FileExt string   `json:"file_ext"`
	RunArgs []string `json:"run_args,omitempty"`
	Source  string   `json:"source"`
}

type LanguageInventory struct {
	Status         LanguageStatus `json:"status"`
	Languages      []LanguageInfo `json:"languages"`
	FailedCommands []string       `json:"failed_commands,omitempty"`
	LastDetected   bool           `json:"last_detected,omitempty"` // Same Computer, now frozen or stopped.
}

func (i LanguageInventory) Clone() LanguageInventory {
	i.Languages = append([]LanguageInfo{}, i.Languages...)
	for n := range i.Languages {
		i.Languages[n].RunArgs = slices.Clone(i.Languages[n].RunArgs)
	}
	i.FailedCommands = slices.Clone(i.FailedCommands)
	return i
}

func (i LanguageInventory) Names() []string {
	names := make([]string, 0, len(i.Languages))
	for _, lang := range i.Languages {
		names = append(names, lang.Name)
	}
	slices.Sort(names)
	return names
}

// Require reports why a fixed interpreter cannot run in this environment. A
// failed probe for one language never hides another interpreter that passed.
func (i LanguageInventory) Require(command, environment string) error {
	if slices.ContainsFunc(i.Languages, func(lang LanguageInfo) bool { return lang.Command == command }) {
		return nil
	}
	switch {
	case i.Status == LanguagesPending || i.Status == "":
		return fmt.Errorf("language detection is pending in %s (%s)", environment, command)
	case slices.Contains(i.FailedCommands, command) || i.Status == LanguagesFailed && len(i.FailedCommands) == 0:
		return fmt.Errorf("language detection failed for %s in %s", command, environment)
	default:
		return fmt.Errorf("interpreter %s is not available in %s", command, environment)
	}
}
