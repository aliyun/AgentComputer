package docker

import (
	"context"
	"io"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// dockerAPI is the subset of the docker client used by the docker package.
// The mobyClient adapter satisfies this interface; tests supply a fake so
// the docker logic can be exercised without a running Docker daemon.
type dockerAPI interface {
	Ping(ctx context.Context) (client.PingResult, error)
	Close() error
	ClientVersion() string
	ImagePull(ctx context.Context, ref string, options client.ImagePullOptions) (io.ReadCloser, error)
	ImageInspectWithRaw(ctx context.Context, ref string, opts ...client.ImageInspectOption) (image.InspectResponse, []byte, error)
	NetworkInspect(ctx context.Context, ref string, options client.NetworkInspectOptions) (network.Inspect, error)
	ContainerCreate(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, platform *ocispec.Platform, containerName string) (container.CreateResponse, error)
	ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) error
	ContainerStop(ctx context.Context, containerID string, options client.ContainerStopOptions) error
	ContainerPause(ctx context.Context, containerID string) error
	ContainerUnpause(ctx context.Context, containerID string) error
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	ContainerStats(ctx context.Context, containerID string, options client.ContainerStatsOptions) (container.StatsResponse, error)
	ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) error
	ContainerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error)
	ContainerLogs(ctx context.Context, containerID string, options client.ContainerLogsOptions) (io.ReadCloser, error)
	ContainerList(ctx context.Context, options client.ContainerListOptions) ([]container.Summary, error)
	ContainerExecCreate(ctx context.Context, containerID string, options client.ExecCreateOptions) (container.ExecCreateResponse, error)
	ContainerExecAttach(ctx context.Context, execID string, options client.ExecAttachOptions) (client.HijackedResponse, error)
	ContainerExecInspect(ctx context.Context, execID string) (client.ExecInspectResult, error)
	CopyToContainer(ctx context.Context, containerID, dstPath string, content io.Reader, options client.CopyToContainerOptions) error
	CopyFromContainer(ctx context.Context, containerID, srcPath string) (io.ReadCloser, container.PathStat, error)
	Info(ctx context.Context) (system.Info, error)
}
