package executor

import (
	"context"
	"slices"

	"agentcomputer/internal/docker"
	"agentcomputer/internal/execopts"
)

// mockRunner implements docker.ContainerRunner for tests.
type mockRunner struct {
	bashStdout string
	bashStderr string
	bashExit   int
	bashErr    error

	codeStdout string
	codeStderr string
	codeExit   int
	codeErr    error

	ensureErr error
	probe     docker.LanguageProbe
	inventory docker.LanguageInventory

	lastImage    string
	lastCommand  string
	lastCode     string
	lastFileExt  string
	lastRunArgs  []string
	lastOptions  execopts.Options
	ensureCalled []string
}

func (m *mockRunner) RunBashCommand(ctx context.Context, image, command string, volumes []docker.VolumeMount, opts *docker.RunOptions, execution execopts.Options) (string, string, int, error) {
	m.lastImage = image
	m.lastCommand = command
	m.lastOptions = execution
	return m.bashStdout, m.bashStderr, m.bashExit, m.bashErr
}

func (m *mockRunner) RunCode(ctx context.Context, image, code, command, fileExt string, runArgs []string, volumes []docker.VolumeMount, opts *docker.RunOptions, execution execopts.Options) (string, string, int, error) {
	m.lastImage = image
	m.lastCode = code
	m.lastCommand = command
	m.lastFileExt = fileExt
	m.lastRunArgs = slices.Clone(runArgs)
	m.lastOptions = execution
	return m.codeStdout, m.codeStderr, m.codeExit, m.codeErr
}

func (m *mockRunner) RegisterLanguageProbe(probe docker.LanguageProbe) { m.probe = probe }

func (m *mockRunner) LanguageInventory() docker.LanguageInventory {
	if m.inventory.Status == "" {
		return docker.LanguageInventory{Status: docker.LanguagesPending}.Clone()
	}
	return m.inventory.Clone()
}

func (m *mockRunner) EnsureImage(ctx context.Context, image string) error {
	m.ensureCalled = append(m.ensureCalled, image)
	return m.ensureErr
}

func (m *mockRunner) ListContainers(ctx context.Context) ([]docker.ContainerInfo, error) {
	return nil, nil
}

func (m *mockRunner) StopContainer(ctx context.Context, id string) error   { return nil }
func (m *mockRunner) RemoveContainer(ctx context.Context, id string) error { return nil }
func (m *mockRunner) EngineInfo(ctx context.Context) (*docker.EngineInfo, error) {
	return &docker.EngineInfo{}, nil
}
func (m *mockRunner) Shutdown(ctx context.Context) error { return nil }
