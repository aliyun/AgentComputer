package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func resourceStats() container.StatsResponse {
	var stats container.StatsResponse
	stats.Read = time.Now().UTC()
	stats.CPUStats.SystemUsage = 1100
	stats.PreCPUStats.SystemUsage = 100
	stats.CPUStats.CPUUsage.TotalUsage = 600
	stats.PreCPUStats.CPUUsage.TotalUsage = 100
	stats.CPUStats.OnlineCPUs = 4
	stats.MemoryStats.Usage = 1000
	stats.MemoryStats.Limit = 8000
	stats.MemoryStats.Stats = map[string]uint64{"total_inactive_file": 200}
	return stats
}

func TestResourcesFromStats(t *testing.T) {
	host := &container.HostConfig{Resources: container.Resources{Memory: 2048, NanoCPUs: 500_000_000}}
	for _, tc := range []struct {
		name   string
		mutate func(*container.StatsResponse)
		cpu    *float64
		memory uint64
	}{
		{"above one core", func(*container.StatsResponse) {}, new(float64(200)), 800},
		{"idle", func(s *container.StatsResponse) { s.CPUStats.CPUUsage.TotalUsage = 100 }, new(float64(0)), 800},
		{"cpu reset", func(s *container.StatsResponse) { s.CPUStats.CPUUsage.TotalUsage = 99 }, nil, 800},
		{"system reset", func(s *container.StatsResponse) { s.CPUStats.SystemUsage = 99 }, nil, 800},
		{"zero interval", func(s *container.StatsResponse) { s.CPUStats.SystemUsage = 100 }, nil, 800},
		{"missing previous", func(s *container.StatsResponse) { s.PreCPUStats = container.CPUStats{} }, nil, 800},
		{"old daemon cores", func(s *container.StatsResponse) {
			s.CPUStats.OnlineCPUs = 0
			s.CPUStats.CPUUsage.PercpuUsage = []uint64{1, 2}
		}, new(float64(100)), 800},
		{"missing cores", func(s *container.StatsResponse) { s.CPUStats.OnlineCPUs = 0 }, nil, 800},
		{"cgroup v2", func(s *container.StatsResponse) { s.MemoryStats.Stats = map[string]uint64{"inactive_file": 300} }, new(float64(200)), 700},
		{"legacy cache", func(s *container.StatsResponse) { s.MemoryStats.Stats = map[string]uint64{"cache": 400} }, new(float64(200)), 600},
		{"cache underflow", func(s *container.StatsResponse) { s.MemoryStats.Stats = map[string]uint64{"inactive_file": 1200} }, new(float64(200)), 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stats := resourceStats()
			tc.mutate(&stats)
			got := resourcesFromStats(stats, host)
			if got.CPULimitCores == nil || *got.CPULimitCores != 0.5 {
				t.Fatalf("actual CPU quota missing: %+v", got)
			}
			cloned := cloneContainerResources(got)
			*cloned.CPULimitCores = 99
			if *got.CPULimitCores != 0.5 {
				t.Fatal("CPU quota cache was not isolated")
			}
			if (got.CPUPercent == nil) != (tc.cpu == nil) || tc.cpu != nil && *got.CPUPercent != *tc.cpu {
				t.Fatalf("CPU = %+v, want %+v", got, tc.cpu)
			}
			if got.MemoryUsedBytes == nil || *got.MemoryUsedBytes != tc.memory || got.MemoryLimitBytes == nil || *got.MemoryLimitBytes != 2048 || got.SampledAt == nil {
				t.Fatalf("memory/limit/timestamp = %+v", got)
			}
		})
	}
	unlimited := resourcesFromStats(resourceStats(), &container.HostConfig{})
	if unlimited.MemoryLimitBytes != nil || unlimited.MemoryUsedBytes == nil {
		t.Fatalf("Docker host-memory cap must not be presented as a configured limit: %+v", unlimited)
	}
	partial := resourcesFromStats(resourceStats(), nil)
	if partial.MemoryUsedBytes != nil || partial.CPUPercent == nil || partial.MemoryUnavailableReason == "" {
		t.Fatalf("missing inspect must not imply unlimited: %+v", partial)
	}
	missing := resourcesFromStats(container.StatsResponse{}, host)
	body, _ := json.Marshal(missing)
	if !strings.Contains(string(body), `"cpu_percent":null`) || !strings.Contains(string(body), `"memory_used_bytes":null`) || missing.SampledAt != nil {
		t.Fatalf("missing samples must be null: %s", body)
	}
}

type resourceDocker struct {
	dockerAPI
	calls atomic.Int32
	hook  func(context.Context, string) (container.StatsResponse, error)
}

func (d *resourceDocker) ContainerStats(ctx context.Context, id string, options client.ContainerStatsOptions) (container.StatsResponse, error) {
	d.calls.Add(1)
	if options.Stream || !options.IncludePreviousSample {
		return container.StatsResponse{}, errors.New("wrong stats options")
	}
	if d.hook != nil {
		return d.hook(ctx, id)
	}
	return resourceStats(), nil
}

func resourceRunner(t *testing.T, status string) (*DockerRunner, *resourceDocker, *fakeDocker) {
	t.Helper()
	base := &fakeDocker{containerInspectHook: func(context.Context, string) (container.InspectResponse, error) {
		return container.InspectResponse{HostConfig: &container.HostConfig{Resources: container.Resources{Memory: 2048}}}, nil
	}}
	cli := &resourceDocker{dockerAPI: base}
	d := newTestDockerRunner(t, cli)
	d.pool.containers[computerKey] = &ManagedContainer{ID: "computer-1", Image: "image", Status: status, LastUsed: time.Now().Add(-time.Hour), CreatedAt: time.Now().Add(-time.Hour)}
	return d, cli, base
}

func TestContainerResourcesReadOnlyAndCached(t *testing.T) {
	for _, state := range []string{"running", "frozen", "exited", "waking", "freezing"} {
		t.Run(state, func(t *testing.T) {
			d, cli, base := resourceRunner(t, state)
			before := d.pool.List()[0]
			first, err := d.ListContainers(t.Context())
			if err != nil || len(first) != 1 || first[0].Status != state || first[0].Active != before.Active || first[0].LastUsed != before.LastUsed {
				t.Fatalf("observation changed lifecycle: %+v %v", first, err)
			}
			wantCalls := int32(0)
			if state == "running" || state == "frozen" {
				wantCalls = 1
				if first[0].Resources.CPUPercent == nil {
					t.Fatalf("sample missing: %+v", first[0].Resources)
				}
				*first[0].Resources.CPUPercent = 999
			}
			second, _ := d.ListContainers(t.Context())
			if cli.calls.Load() != wantCalls || wantCalls == 1 && *second[0].Resources.CPUPercent != 200 {
				t.Fatalf("cache not isolated or reused: %+v, calls=%d", second, cli.calls.Load())
			}
			base.mu.Lock()
			defer base.mu.Unlock()
			if base.createCalls != 0 || len(base.startCalls)+len(base.pauseCalls)+len(base.unpauseCalls)+len(base.stopCalls)+len(base.removeCalls)+len(base.execIDs) != 0 {
				t.Fatal("resource read mutated the computer")
			}
		})
	}
}

func TestContainerResourcesConcurrentAndIdentity(t *testing.T) {
	d, cli, _ := resourceRunner(t, "running")
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	cli.hook = func(ctx context.Context, _ string) (container.StatsResponse, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return resourceStats(), nil
		case <-ctx.Done():
			return container.StatsResponse{}, ctx.Err()
		}
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() { _, _ = d.ListContainers(t.Context()) })
	}
	<-entered
	close(release)
	group.Wait()
	if cli.calls.Load() != 1 {
		t.Fatalf("duplicate concurrent reads: %d", cli.calls.Load())
	}
	d.pool.mu.Lock()
	d.pool.containers[computerKey].Status = "frozen"
	d.pool.mu.Unlock()
	_, _ = d.ListContainers(t.Context())
	if cli.calls.Load() != 2 {
		t.Fatal("status change reused old sample")
	}
	d.pool.mu.Lock()
	d.pool.containers[computerKey].ID = "computer-2"
	d.pool.mu.Unlock()
	_, _ = d.ListContainers(t.Context())
	if cli.calls.Load() != 3 {
		t.Fatal("rebuild reused another computer's sample")
	}
	d.resourcesMu.Lock()
	if len(d.resources) != 1 {
		t.Error("obsolete computer cache retained")
	}
	d.resources["computer-2"].updatedAt = time.Now().Add(-containerResourceTTL)
	d.resourcesMu.Unlock()
	_, _ = d.ListContainers(t.Context())
	if cli.calls.Load() != 4 {
		t.Fatal("expired sample reused")
	}
}

func TestContainerResourceFailurePreservesLifecycle(t *testing.T) {
	d, cli, _ := resourceRunner(t, "frozen")
	cli.hook = func(context.Context, string) (container.StatsResponse, error) {
		return container.StatsResponse{}, errors.New("paused stats unavailable")
	}
	list, err := d.ListContainers(t.Context())
	if err != nil || len(list) != 1 || list[0].Status != "frozen" || list[0].Resources.CPUPercent != nil || list[0].Resources.CPUUnavailableReason != "stats_unavailable" {
		t.Fatalf("stats failure damaged lifecycle: %+v %v", list, err)
	}
}

func TestContainerResourceShutdownAndStateRace(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(map[bool]string{false: "freeze while reading", true: "shutdown while reading"}[shutdown], func(t *testing.T) {
			d, cli, base := resourceRunner(t, "running")
			entered, release := make(chan struct{}), make(chan struct{})
			cli.hook = func(ctx context.Context, _ string) (container.StatsResponse, error) {
				close(entered)
				select {
				case <-release:
					return resourceStats(), nil
				case <-ctx.Done():
					return container.StatsResponse{}, ctx.Err()
				}
			}
			result := make(chan []ContainerInfo, 1)
			go func() { got, _ := d.ListContainers(t.Context()); result <- got }()
			<-entered
			if shutdown {
				if err := d.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				d.pool.mu.Lock()
				d.pool.containers[computerKey].Status = "frozen"
				d.pool.mu.Unlock()
				close(release)
			}
			select {
			case got := <-result:
				if got[0].Resources.CPUPercent != nil {
					t.Fatal("obsolete sample displayed")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("read not cancelled")
			}
			base.mu.Lock()
			defer base.mu.Unlock()
			if shutdown && base.closeCalls != 1 {
				t.Fatal("client not closed")
			}
		})
	}
}

func TestMobyContainerStatsReadAndCancellation(t *testing.T) {
	for _, body := range []string{"valid", "malformed", "blocked"} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1.44/containers/computer-1/stats" || r.URL.Query().Get("stream") != "false" || r.URL.Query().Has("one-shot") {
					t.Errorf("wrong stats request: %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				if body == "blocked" {
					<-r.Context().Done()
					return
				}
				if body == "malformed" {
					_, _ = io.WriteString(w, `{"cpu_stats":`)
					return
				}
				_ = json.NewEncoder(w).Encode(resourceStats())
			}))
			defer server.Close()
			cli, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion("1.44"))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			stats, err := (mobyClient{cli: cli}).ContainerStats(ctx, "computer-1", client.ContainerStatsOptions{IncludePreviousSample: true})
			if body == "valid" && (err != nil || stats.CPUStats.OnlineCPUs != 4) || body != "valid" && err == nil {
				t.Fatalf("stats result: %+v %v", stats, err)
			}
		})
	}
}
