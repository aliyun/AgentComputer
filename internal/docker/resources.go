package docker

import (
	"context"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const containerResourceTTL = 5 * time.Second

type containerResourceSample struct {
	status    string
	done      chan struct{}
	updatedAt time.Time
	value     *ContainerResources
}

func unavailableContainerResources(reason string) *ContainerResources {
	return &ContainerResources{CPUUnavailableReason: reason, MemoryUnavailableReason: reason}
}

func cloneContainerResources(value *ContainerResources) *ContainerResources {
	copy := *value
	if value.CPUPercent != nil {
		v := *value.CPUPercent
		copy.CPUPercent = &v
	}
	if value.CPULimitCores != nil {
		v := *value.CPULimitCores
		copy.CPULimitCores = &v
	}
	if value.MemoryUsedBytes != nil {
		v := *value.MemoryUsedBytes
		copy.MemoryUsedBytes = &v
	}
	if value.MemoryLimitBytes != nil {
		v := *value.MemoryLimitBytes
		copy.MemoryLimitBytes = &v
	}
	if value.SampledAt != nil {
		v := *value.SampledAt
		copy.SampledAt = &v
	}
	return &copy
}

func (d *DockerRunner) containerResources(ctx context.Context, id, status string) *ContainerResources {
	if status != "running" && status != "frozen" {
		d.resourcesMu.Lock()
		if sample := d.resources[id]; sample != nil {
			if sample.value != nil {
				delete(d.resources, id)
			} else {
				sample.status = status
			}
		}
		d.resourcesMu.Unlock()
		return unavailableContainerResources("not_running")
	}
	for {
		if ctx.Err() != nil {
			return unavailableContainerResources("stats_unavailable")
		}
		d.resourcesMu.Lock()
		if d.resources == nil {
			d.resources = make(map[string]*containerResourceSample)
		}
		if sample := d.resources[id]; sample != nil {
			if sample.value == nil {
				done := sample.done
				d.resourcesMu.Unlock()
				select {
				case <-done:
					continue
				case <-ctx.Done():
					return unavailableContainerResources("stats_unavailable")
				}
			}
			if sample.status == status && time.Since(sample.updatedAt) < containerResourceTTL {
				value := cloneContainerResources(sample.value)
				d.resourcesMu.Unlock()
				return value
			}
		}
		sample := &containerResourceSample{status: status, done: make(chan struct{})}
		d.resources[id] = sample
		d.resourcesMu.Unlock()
		value := d.readContainerResources(ctx, id)
		d.resourcesMu.Lock()
		sample.value = value
		sample.updatedAt = time.Now()
		close(sample.done)
		d.resourcesMu.Unlock()
		return cloneContainerResources(value)
	}
}

func (d *DockerRunner) readContainerResources(parent context.Context, id string) *ContainerResources {
	ctx, done, err := d.pool.operation(parent)
	if err != nil {
		return unavailableContainerResources("stats_unavailable")
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	info, err := d.cli.ContainerInspect(ctx, id)
	if err != nil {
		return unavailableContainerResources("stats_unavailable")
	}
	stats, err := d.cli.ContainerStats(ctx, id, client.ContainerStatsOptions{Stream: false, IncludePreviousSample: true})
	if err != nil {
		return unavailableContainerResources("stats_unavailable")
	}
	return resourcesFromStats(stats, info.HostConfig)
}

func resourcesFromStats(stats container.StatsResponse, host *container.HostConfig) *ContainerResources {
	out := unavailableContainerResources("cpu_sample_unavailable")
	out.MemoryUnavailableReason = "memory_sample_unavailable"
	if host != nil && host.NanoCPUs > 0 {
		limit := float64(host.NanoCPUs) / 1e9
		out.CPULimitCores = &limit
	}
	cpu, previous := stats.CPUStats, stats.PreCPUStats
	cores := uint64(cpu.OnlineCPUs)
	if cores == 0 {
		cores = uint64(len(cpu.CPUUsage.PercpuUsage))
	}
	if previous.SystemUsage > 0 && cpu.SystemUsage > previous.SystemUsage && cpu.CPUUsage.TotalUsage >= previous.CPUUsage.TotalUsage && cores > 0 {
		percent := float64(cpu.CPUUsage.TotalUsage-previous.CPUUsage.TotalUsage) / float64(cpu.SystemUsage-previous.SystemUsage) * float64(cores) * 100
		out.CPUPercent = &percent
		out.CPUUnavailableReason = ""
	}
	memory := stats.MemoryStats
	if host != nil && (memory.Limit > 0 || memory.Usage > 0) {
		used := memory.Usage
		cache, ok := memory.Stats["total_inactive_file"]
		if !ok {
			cache, ok = memory.Stats["inactive_file"]
		}
		if !ok {
			cache = memory.Stats["cache"]
		}
		if cache < used {
			used -= cache
		}
		out.MemoryUsedBytes = &used
		out.MemoryUnavailableReason = ""
		if host.Memory > 0 {
			limit := uint64(host.Memory)
			out.MemoryLimitBytes = &limit
		}
	}
	if out.CPUPercent != nil || out.MemoryUsedBytes != nil {
		if !stats.Read.IsZero() {
			at := stats.Read.UTC()
			out.SampledAt = &at
		} else {
			return unavailableContainerResources("stats_unavailable")
		}
	}
	return out
}
