package hoststats

import (
	"context"
	"encoding/json"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func awaitSnapshot(t *testing.T, s *Sampler, match func(Snapshot) bool) Snapshot {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		out := s.Snapshot()
		if match(out) {
			return out
		}
		select {
		case <-deadline.C:
			t.Fatalf("snapshot did not converge: %+v", out)
		case <-ticker.C:
		}
	}
}

func TestSamplerPublishesAndClearsFailures(t *testing.T) {
	root := t.TempDir()
	writeProcFixture(t, root, "stat", "cpu 10 0 0 10 0 0 0 0 5 0\n")
	writeProcFixture(t, root, "meminfo", "MemTotal: 1000 kB\nMemAvailable: 250 kB\n")
	ctx, cancel := context.WithCancel(context.Background())
	updates := make(chan collection)
	first := true
	s := newSampler(ctx, time.Millisecond, func() collection {
		if first {
			first = false
			return readProc(root)
		}
		select {
		case out := <-updates:
			return out
		case <-ctx.Done():
			return collection{}
		}
	})
	t.Cleanup(func() { cancel(); s.Close() })
	initial := s.Snapshot()
	if initial.CPUPercent != nil || initial.CPUUnavailableReason != ReasonSampling ||
		initial.MemoryUsedBytes == nil || *initial.MemoryUsedBytes != 750*1024 || initial.SampledAt == nil {
		t.Fatalf("first CPU sample must be nullable but memory immediately available: %+v", initial)
	}
	advance := func(out collection, match func(Snapshot) bool) Snapshot {
		t.Helper()
		select {
		case updates <- out:
		case <-time.After(2 * time.Second):
			t.Fatal("sampler did not collect next update")
		}
		return awaitSnapshot(t, s, match)
	}

	writeProcFixture(t, root, "stat", "cpu 20 0 0 20 0 0 0 0 10 0\n")
	valid := readProc(root)
	out := advance(valid, func(s Snapshot) bool { return s.CPUPercent != nil })
	if *out.CPUPercent != 50 || out.CPUUnavailableReason != "" || out.MemoryUnavailableReason != "" {
		t.Fatalf("incorrect two-sample result: %+v", out)
	}
	// An unchanged counter must clear the successful CPU value, not report 0%%.
	advance(valid, func(s Snapshot) bool {
		return s.CPUPercent == nil && s.CPUUnavailableReason == ReasonCPUSampleUnavailable && s.MemoryUsedBytes != nil
	})
	writeProcFixture(t, root, "stat", "cpu 19 0 0 100 0 0 0 0\n")
	writeProcFixture(t, root, "meminfo", "MemTotal: 1000 kB\nMemFree: 250 kB\n")
	advance(readProc(root), func(s Snapshot) bool {
		return s.CPUPercent == nil && s.CPUUnavailableReason == ReasonCPUSampleUnavailable &&
			s.MemoryUsedBytes == nil && s.MemoryTotalBytes == nil && s.MemoryUnavailableReason == ReasonMemorySampleUnavailable && s.SampledAt == nil
	})
	// After rollback the next delta uses the new baseline; missing memory does
	// not prevent an independent CPU measurement.
	writeProcFixture(t, root, "stat", "cpu 29 0 0 110 0 0 0 0\n")
	out = advance(readProc(root), func(s Snapshot) bool { return s.CPUPercent != nil })
	if *out.CPUPercent != 50 || out.MemoryUsedBytes != nil || out.SampledAt == nil {
		t.Fatalf("CPU-only snapshot incorrect: %+v", out)
	}
	advance(collection{}, func(s Snapshot) bool {
		return s.CPUPercent == nil && s.MemoryUsedBytes == nil && s.SampledAt == nil && s.CPUUnavailableReason == ReasonCPUSampleUnavailable
	})
	// Read failure drops the baseline; do not calculate across missing samples.
	writeProcFixture(t, root, "meminfo", "MemTotal: 1000 kB\nMemAvailable: 250 kB\n")
	advance(readProc(root), func(s Snapshot) bool {
		return s.CPUPercent == nil && s.CPUUnavailableReason == ReasonSampling && s.MemoryUsedBytes != nil
	})
}

func TestSamplerConcurrentSnapshotsAndClose(t *testing.T) {
	var calls atomic.Uint64
	s := newSampler(context.Background(), time.Millisecond, func() collection {
		n := calls.Add(1)
		cpu := cpuCounters{n * 10, 0, 0, n * 10}
		used, total := uint64(25), uint64(100)
		return collection{cpu: &cpu, memoryUsed: &used, memoryTotal: &total}
	})
	t.Cleanup(s.Close)
	awaitSnapshot(t, s, func(s Snapshot) bool { return s.CPUPercent != nil })
	var readers sync.WaitGroup
	for i := 0; i < 8; i++ {
		readers.Go(func() {
			for j := 0; j < 100; j++ {
				out := s.Snapshot()
				if out.CPUPercent != nil {
					*out.CPUPercent = -1
				}
				*out.MemoryUsedBytes = 999
				*out.MemoryTotalBytes = 999
				*out.SampledAt = time.Time{}
			}
		})
	}
	readers.Wait()
	out := s.Snapshot()
	if out.CPUPercent == nil || *out.CPUPercent != 50 || *out.MemoryUsedBytes != 25 ||
		*out.MemoryTotalBytes != 100 || out.SampledAt.IsZero() {
		t.Fatalf("caller mutation changed internal snapshot: %+v", out)
	}
	var closers sync.WaitGroup
	for i := 0; i < 4; i++ {
		closers.Go(s.Close)
	}
	closers.Wait()
	select {
	case <-s.Done():
	default:
		t.Fatal("Close returned before goroutine exit")
	}
	count := calls.Load()
	for i := 0; i < 100; i++ {
		s.Snapshot()
	}
	if calls.Load() != count {
		t.Fatal("snapshots triggered collection after Close")
	}
}

func TestSamplerContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	s := newSampler(ctx, time.Hour, func() collection { calls.Add(1); return collection{} })
	cancel()
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("context cancellation did not stop sampler")
	}
	s.Close()
	if calls.Load() != 1 {
		t.Fatalf("constructor should collect exactly once, got %d", calls.Load())
	}
}

func TestSamplerUnsupportedPlatform(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("Linux has a proc collector")
	}
	s := NewSampler(context.Background())
	defer s.Close()
	data, err := json.Marshal(s.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"cpu_percent", "memory_used_bytes", "memory_total_bytes", "sampled_at"} {
		if value, exists := body[key]; !exists || value != nil {
			t.Errorf("%s must be present and null: %s", key, data)
		}
	}
	if body["cpu_unavailable_reason"] != ReasonUnsupportedPlatform || body["memory_unavailable_reason"] != ReasonUnsupportedPlatform {
		t.Fatalf("unsupported platform should return stable codes: %s", data)
	}
}
