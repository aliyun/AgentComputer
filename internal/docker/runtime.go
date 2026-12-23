package docker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

// DockerRuntimeInstalled distinguishes an absent local runtime from a broken
// one. A missing socket alone is not enough: an installed but stopped daemon
// must fail initialization, not silently change the selected isolation mode.
func DockerRuntimeInstalled() (bool, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return false, fmt.Errorf("create docker client: %w", err)
	}
	defer cli.Close()
	return dockerRuntimeInstalled(cli.DaemonHost(), os.Getenv("DOCKER_HOST") != "", containerRuntimeMarkersPresent)
}

func DockerModeSupport(ctx context.Context) (bool, string) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return false, "docker_discovery_failed"
	}
	defer cli.Close()
	return dockerModeSupport(ctx, cli.DaemonHost(), func() (bool, error) {
		return dockerRuntimeInstalled(cli.DaemonHost(), os.Getenv("DOCKER_HOST") != "", containerRuntimeMarkersPresent)
	}, mobyClient{cli: cli})
}

type dockerSupportAPI interface {
	Ping(context.Context) (client.PingResult, error)
	Info(context.Context) (system.Info, error)
}

func dockerModeSupport(ctx context.Context, host string, installed func() (bool, error), cli dockerSupportAPI) (bool, string) {
	if err := validateLocalDockerHost(host); err != nil {
		return false, "docker_discovery_failed"
	}
	present, err := installed()
	if err != nil {
		return false, "docker_discovery_failed"
	}
	if !present {
		return false, "docker_not_installed"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := cli.Ping(ctx); err != nil {
		return false, "docker_unavailable"
	}
	info, err := cli.Info(ctx)
	if err != nil {
		return false, "docker_unavailable"
	}
	if info.OSType != "linux" {
		return false, "docker_platform_unavailable"
	}
	return true, ""
}

func dockerRuntimeInstalled(host string, explicitHost bool, markers func() (bool, error)) (bool, error) {
	if err := validateLocalDockerHost(host); err != nil {
		return false, err
	}
	path := strings.TrimPrefix(host, "unix://")
	if _, err := os.Lstat(path); err == nil {
		// Non-socket files and broken links are faults, not absent runtimes.
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("inspect docker socket: %w", err)
	}
	// Respect an explicitly chosen daemon endpoint, even when its socket is
	// missing. Its connection failure belongs to the operator's configuration.
	if explicitHost {
		return true, nil
	}
	return markers()
}

func containerRuntimeMarkersPresent() (bool, error) {
	return inspectContainerRuntimeMarkers(runtimeMarkerPresent)
}

func inspectContainerRuntimeMarkers(inspect func(string) (bool, error)) (bool, error) {
	// Inspect markers without invoking a CLI or systemd: the SDK does not need
	// either to use an existing socket, and service accounts may not run them.
	programs := []string{"dockerd", "docker", "podman", "containerd"}
	dirs := append(filepath.SplitList(os.Getenv("PATH")), "/usr/bin", "/usr/sbin", "/usr/local/bin", "/usr/local/sbin", "/bin", "/sbin", "/snap/bin", "/var/lib/snapd/snap/bin", "/opt/containerd/bin")
	for _, dir := range dirs {
		for _, name := range programs {
			if present, err := inspect(filepath.Join(dir, name)); present || err != nil {
				return present, err
			}
		}
	}
	for _, dir := range []string{"/etc/systemd/system", "/run/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"} {
		for _, name := range []string{"docker.service", "docker.socket", "snap.docker.dockerd.service", "podman.service", "podman.socket", "containerd.service"} {
			if present, err := inspect(filepath.Join(dir, name)); present || err != nil {
				return present, err
			}
		}
	}
	return false, nil
}

func runtimeMarkerPresent(path string) (bool, error) {
	// Lstat retains broken links and non-executable files as installation
	// markers: incomplete installations and permission faults must not degrade.
	if _, err := os.Lstat(path); err == nil {
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("inspect container runtime dependency %q: %w", path, err)
	}
	return false, nil
}
