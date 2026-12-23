//go:build linux

package docker

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func TestContainerResourcesLiveDocker(t *testing.T) {
	if os.Getenv("AGENTCOMPUTER_RESOURCE_DOCKER_TEST") != "1" {
		t.Skip("explicit Docker integration testing required")
	}
	for _, limit := range []int64{64 << 20, 0} {
		t.Run(strconv.FormatInt(limit, 10), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cli, err := newDockerClient(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cli.Close() })
			created, err := cli.ContainerCreate(ctx, &container.Config{Image: "ubuntu:22.04", Cmd: []string{"sleep", "600"}}, &container.HostConfig{NetworkMode: "none", Resources: container.Resources{Memory: limit, NanoCPUs: 1_000_000_000}}, nil, nil, "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := cli.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
					t.Error(err)
				}
			})
			if err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
				t.Fatal(err)
			}
			pool := NewContainerPool(cli, PoolConfig{Owner: "resource-live-test", StateDir: t.TempDir()})
			defer pool.Shutdown(context.Background())
			lastUsed := time.Now().Add(-time.Hour)
			pool.containers[computerKey] = &ManagedContainer{ID: created.ID, Image: "ubuntu:22.04", Status: "running", LastUsed: lastUsed}
			runner := &DockerRunner{cli: cli, pool: pool}
			listed, err := runner.ListContainers(ctx)
			if err != nil || len(listed) != 1 {
				t.Fatalf("list: %+v %v", listed, err)
			}
			resources := listed[0].Resources
			if resources.CPUPercent == nil || resources.MemoryUsedBytes == nil || resources.SampledAt == nil {
				t.Fatalf("running stats missing: %+v", resources)
			}
			if limit == 0 && resources.MemoryLimitBytes != nil || limit > 0 && (resources.MemoryLimitBytes == nil || *resources.MemoryLimitBytes != uint64(limit)) {
				t.Fatalf("wrong configured limit: %+v", resources)
			}
			data, _ := json.Marshal(resources)
			t.Logf("running resources: %s", data)
			command := exec.CommandContext(ctx, "docker", "stats", "--no-stream", "--format", "{{json .}}", created.ID)
			body, err := command.Output()
			if err != nil {
				t.Fatal(err)
			}
			var display struct{ CPUPerc, MemUsage string }
			if err := json.Unmarshal(body, &display); err != nil {
				t.Fatal(err)
			}
			t.Logf("Docker CLI CPU=%s memory=%s", display.CPUPerc, display.MemUsage)
			cpu, err := strconv.ParseFloat(strings.TrimSuffix(display.CPUPerc, "%"), 64)
			if err != nil || cpu > 5 || *resources.CPUPercent > 5 {
				t.Fatalf("sleeping container CPU disagrees: %s %+v", display.CPUPerc, resources)
			}
			if err := cli.ContainerPause(ctx, created.ID); err != nil {
				t.Fatal(err)
			}
			pool.mu.Lock()
			pool.containers[computerKey].Status = "frozen"
			pool.mu.Unlock()
			listed, err = runner.ListContainers(ctx)
			if err != nil || len(listed) != 1 || listed[0].Status != "frozen" || listed[0].Active != 0 || listed[0].LastUsed != lastUsed {
				t.Fatalf("frozen observation changed lifecycle: %+v %v", listed, err)
			}
			info, err := cli.ContainerInspect(ctx, created.ID)
			if err != nil || info.State == nil || !info.State.Paused {
				t.Fatalf("resource observation woke frozen container: %+v %v", info.State, err)
			}
			data, _ = json.Marshal(listed[0].Resources)
			t.Logf("frozen resources: %s", data)
		})
	}
}
