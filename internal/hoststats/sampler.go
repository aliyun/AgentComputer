package hoststats

import (
	"context"
	"sync"
	"time"
)

const (
	ReasonSampling                = "sampling"
	ReasonUnsupportedPlatform     = "unsupported_platform"
	ReasonCPUSampleUnavailable    = "cpu_sample_unavailable"
	ReasonMemorySampleUnavailable = "memory_sample_unavailable"
)

// Snapshot contains nullable measurements; unavailable reasons never contain OS errors.
type Snapshot struct {
	CPUPercent              *float64   `json:"cpu_percent"`
	MemoryUsedBytes         *uint64    `json:"memory_used_bytes"`
	MemoryTotalBytes        *uint64    `json:"memory_total_bytes"`
	SampledAt               *time.Time `json:"sampled_at"`
	CPUUnavailableReason    string     `json:"cpu_unavailable_reason,omitempty"`
	MemoryUnavailableReason string     `json:"memory_unavailable_reason,omitempty"`
}

// Linux includes guest counters in user and nice already.
type cpuCounters [8]uint64

type collection struct {
	cpu          *cpuCounters
	memoryUsed   *uint64
	memoryTotal  *uint64
	cpuReason    string
	memoryReason string
}

type collector func() collection

type Sampler struct {
	mu       sync.RWMutex
	snapshot Snapshot
	cancel   context.CancelFunc
	done     chan struct{}
}

func NewSampler(ctx context.Context) *Sampler {
	return newSampler(ctx, 5*time.Second, platformCollector())
}

func newSampler(ctx context.Context, interval time.Duration, collect collector) *Sampler {
	ctx, cancel := context.WithCancel(ctx)
	s := &Sampler{cancel: cancel, done: make(chan struct{})}
	var previous *cpuCounters
	sample := func() {
		current := collect()
		out := Snapshot{
			CPUUnavailableReason:    current.cpuReason,
			MemoryUnavailableReason: current.memoryReason,
		}
		if current.cpu != nil {
			if previous == nil {
				out.CPUUnavailableReason = ReasonSampling
			} else if percent, ok := cpuPercent(*previous, *current.cpu); ok {
				out.CPUPercent = &percent
				out.CPUUnavailableReason = ""
			} else {
				out.CPUUnavailableReason = ReasonCPUSampleUnavailable
			}
			baseline := *current.cpu
			previous = &baseline
		} else {
			previous = nil
			if out.CPUUnavailableReason == "" {
				out.CPUUnavailableReason = ReasonCPUSampleUnavailable
			}
		}
		if current.memoryUsed != nil && current.memoryTotal != nil {
			out.MemoryUsedBytes = copyPointer(current.memoryUsed)
			out.MemoryTotalBytes = copyPointer(current.memoryTotal)
			out.MemoryUnavailableReason = ""
		} else if out.MemoryUnavailableReason == "" {
			out.MemoryUnavailableReason = ReasonMemorySampleUnavailable
		}
		if out.CPUPercent != nil || out.MemoryUsedBytes != nil {
			now := time.Now().UTC()
			out.SampledAt = &now
		}
		s.mu.Lock()
		s.snapshot = out // Replace failures too: never label old measurements as fresh.
		s.mu.Unlock()
	}
	sample()
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				sample()
			}
		}
	}()
	return s
}

// Snapshot returns an independent copy, including all pointed-to values.
func (s *Sampler) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.snapshot
	out.CPUPercent = copyPointer(out.CPUPercent)
	out.MemoryUsedBytes = copyPointer(out.MemoryUsedBytes)
	out.MemoryTotalBytes = copyPointer(out.MemoryTotalBytes)
	out.SampledAt = copyPointer(out.SampledAt)
	return out
}

func copyPointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

// Close is safe to call repeatedly or concurrently and waits for sampling to stop.
func (s *Sampler) Close() {
	s.cancel()
	<-s.done
}

// Done closes when the sampling goroutine exits, including on context cancellation.
func (s *Sampler) Done() <-chan struct{} { return s.done }

func cpuPercent(previous, current cpuCounters) (float64, bool) {
	var total, idle uint64
	for i, value := range current {
		if value < previous[i] {
			return 0, false
		}
		delta := value - previous[i]
		if delta > ^uint64(0)-total {
			return 0, false
		}
		total += delta
		if i == 3 || i == 4 { // idle and iowait
			idle += delta
		}
	}
	if total == 0 {
		return 0, false
	}
	return float64(total-idle) / float64(total) * 100, true
}
