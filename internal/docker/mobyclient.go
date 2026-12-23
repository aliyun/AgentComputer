package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// mobyClient bridges the moby/moby client's options/result API to the stable
// dockerAPI seam, keeping the exec method names and unwrapped results the pool
// and its test fakes were written against.
type mobyClient struct{ cli *client.Client }

func (m mobyClient) Ping(ctx context.Context) (client.PingResult, error) {
	return m.cli.Ping(ctx, client.PingOptions{})
}

func (m mobyClient) Close() error          { return m.cli.Close() }
func (m mobyClient) ClientVersion() string { return m.cli.ClientVersion() }
func (m mobyClient) DaemonHost() string    { return m.cli.DaemonHost() }

func (m mobyClient) ImagePull(ctx context.Context, ref string, options client.ImagePullOptions) (io.ReadCloser, error) {
	return m.cli.ImagePull(ctx, ref, options)
}

func (m mobyClient) ImageInspectWithRaw(ctx context.Context, ref string, opts ...client.ImageInspectOption) (image.InspectResponse, []byte, error) {
	var raw bytes.Buffer
	res, err := m.cli.ImageInspect(ctx, ref, append(opts, client.ImageInspectWithRawResponse(&raw))...)
	return res.InspectResponse, raw.Bytes(), err
}

func (m mobyClient) NetworkInspect(ctx context.Context, ref string, options client.NetworkInspectOptions) (network.Inspect, error) {
	res, err := m.cli.NetworkInspect(ctx, ref, options)
	return res.Network, err
}

func (m mobyClient) ContainerCreate(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, platform *ocispec.Platform, containerName string) (container.CreateResponse, error) {
	res, err := m.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           config,
		HostConfig:       hostConfig,
		NetworkingConfig: networkingConfig,
		Platform:         platform,
		Name:             containerName,
	})
	return container.CreateResponse{ID: res.ID, Warnings: res.Warnings}, err
}

func (m mobyClient) ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) error {
	_, err := m.cli.ContainerStart(ctx, containerID, options)
	return err
}

func (m mobyClient) ContainerStop(ctx context.Context, containerID string, options client.ContainerStopOptions) error {
	_, err := m.cli.ContainerStop(ctx, containerID, options)
	return err
}

func (m mobyClient) ContainerPause(ctx context.Context, containerID string) error {
	_, err := m.cli.ContainerPause(ctx, containerID, client.ContainerPauseOptions{})
	return err
}

func (m mobyClient) ContainerUnpause(ctx context.Context, containerID string) error {
	_, err := m.cli.ContainerUnpause(ctx, containerID, client.ContainerUnpauseOptions{})
	return err
}

func (m mobyClient) ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error) {
	res, err := m.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	return res.Container, err
}

func (m mobyClient) ContainerStats(ctx context.Context, containerID string, options client.ContainerStatsOptions) (container.StatsResponse, error) {
	res, err := m.cli.ContainerStats(ctx, containerID, options)
	if err != nil {
		return container.StatsResponse{}, err
	}
	defer res.Body.Close()
	var stats container.StatsResponse
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&stats)
	return stats, err
}

func (m mobyClient) ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) error {
	_, err := m.cli.ContainerRemove(ctx, containerID, options)
	return err
}

func (m mobyClient) ContainerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	res := m.cli.ContainerWait(ctx, containerID, client.ContainerWaitOptions{Condition: condition})
	return res.Result, res.Error
}

func (m mobyClient) ContainerLogs(ctx context.Context, containerID string, options client.ContainerLogsOptions) (io.ReadCloser, error) {
	return m.cli.ContainerLogs(ctx, containerID, options)
}

func (m mobyClient) ContainerList(ctx context.Context, options client.ContainerListOptions) ([]container.Summary, error) {
	res, err := m.cli.ContainerList(ctx, options)
	return res.Items, err
}

func (m mobyClient) ContainerExecCreate(ctx context.Context, containerID string, options client.ExecCreateOptions) (container.ExecCreateResponse, error) {
	res, err := m.cli.ExecCreate(ctx, containerID, options)
	return container.ExecCreateResponse{ID: res.ID}, err
}

func (m mobyClient) ContainerExecAttach(ctx context.Context, execID string, options client.ExecAttachOptions) (client.HijackedResponse, error) {
	res, err := m.cli.ExecAttach(ctx, execID, options)
	return res.HijackedResponse, err
}

func (m mobyClient) ContainerExecInspect(ctx context.Context, execID string) (client.ExecInspectResult, error) {
	return m.cli.ExecInspect(ctx, execID, client.ExecInspectOptions{})
}

func (m mobyClient) CopyToContainer(ctx context.Context, containerID, dstPath string, content io.Reader, options client.CopyToContainerOptions) error {
	options.DestinationPath = dstPath
	options.Content = content
	_, err := m.cli.CopyToContainer(ctx, containerID, options)
	return err
}

func (m mobyClient) CopyFromContainer(ctx context.Context, containerID, srcPath string) (io.ReadCloser, container.PathStat, error) {
	res, err := m.cli.CopyFromContainer(ctx, containerID, client.CopyFromContainerOptions{SourcePath: srcPath})
	return res.Content, res.Stat, err
}

func (m mobyClient) Info(ctx context.Context) (system.Info, error) {
	res, err := m.cli.Info(ctx, client.InfoOptions{})
	return res.Info, err
}
