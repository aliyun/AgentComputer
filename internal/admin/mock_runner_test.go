package admin

import (
	"context"
	"errors"

	"agentcomputer/internal/docker"
	"agentcomputer/internal/execopts"
)

type mockRunner struct {
	containers []docker.ContainerInfo
	listErr    error
	stopErr    error
	engineErr  error
	stopped    []string
}

func (m *mockRunner) RunBashCommand(ctx context.Context, image, command string, volumes []docker.VolumeMount, opts *docker.RunOptions, execution execopts.Options) (string, string, int, error) {
	return "", "", 0, nil
}

func (m *mockRunner) RunCode(ctx context.Context, image, code, command, fileExt string, runArgs []string, volumes []docker.VolumeMount, opts *docker.RunOptions, execution execopts.Options) (string, string, int, error) {
	return "", "", 0, nil
}

func (m *mockRunner) EnsureImage(ctx context.Context, image string) error { return nil }

func (m *mockRunner) ListContainers(ctx context.Context) ([]docker.ContainerInfo, error) {
	return m.containers, m.listErr
}

func (m *mockRunner) StopContainer(ctx context.Context, id string) error {
	if m.stopErr != nil {
		return m.stopErr
	}
	m.stopped = append(m.stopped, id)
	return nil
}

func (m *mockRunner) RemoveContainer(ctx context.Context, id string) error { return nil }

func (m *mockRunner) EngineInfo(ctx context.Context) (*docker.EngineInfo, error) {
	if m.engineErr != nil {
		return nil, m.engineErr
	}
	return &docker.EngineInfo{Version: "1.0", OS: "linux"}, nil
}

func (m *mockRunner) Shutdown(ctx context.Context) error { return nil }

var errBoom = errors.New("boom")
