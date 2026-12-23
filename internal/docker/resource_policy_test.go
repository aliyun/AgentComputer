package docker

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"
)

func TestPercentageMemoryResolution(t *testing.T) {
	for _, tc := range []struct {
		value       string
		total, want int64
	}{
		{"50%", 1 << 30, 1 << 29},
		{"50%", 128 << 30, 64 << 30},
		{"12.5%", 8 << 30, 1 << 30},
		{"33.3%", 1_000_000_001, 333_000_000},
		{"100%", math.MaxInt64, math.MaxInt64},
	} {
		got, err := percentageMemoryBytes(tc.value, tc.total)
		if err != nil || got != tc.want {
			t.Fatalf("resolve %s of %d: %d, %v; want %d", tc.value, tc.total, got, err, tc.want)
		}
	}
	for _, value := range []string{"0%", "101%", "-50%", "NaN%", "1e1%", "50 %", "%", "50"} {
		if _, err := percentageMemoryBytes(value, 1<<30); err == nil {
			t.Fatalf("accepted %q", value)
		}
	}
	for _, total := range []int64{0, -1, minimumContainerMemory} {
		if _, err := percentageMemoryBytes("50%", total); err == nil {
			t.Fatalf("accepted unavailable or too-small capacity %d", total)
		}
	}
}

// Overrides only the read-only Info interface, allowing zero/unknown capacity
// and failures to be tested without adding defaults to the general Docker fake.
type capacityDocker struct {
	dockerAPI
	info      system.Info
	err       error
	calls     int
	failAfter int
}

func (d *capacityDocker) Info(ctx context.Context) (system.Info, error) {
	d.calls++
	if d.failAfter > 0 && d.calls > d.failAfter {
		return system.Info{}, errors.New("capacity became unavailable after preflight")
	}
	return d.info, errors.Join(d.err, ctx.Err())
}

func TestCreationResourcesValidateDockerCapacity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		opts    RunOptions
		info    system.Info
		failure bool
	}{
		{"unlimited on one core", RunOptions{Memory: "50%"}, system.Info{NCPU: 1, MemTotal: 1 << 30}, false},
		{"custom half core", RunOptions{Memory: "50%", CPUs: "0.5"}, system.Info{NCPU: 1, MemTotal: 1 << 30}, false},
		{"custom exceeds one core", RunOptions{Memory: "50%", CPUs: "2"}, system.Info{NCPU: 1, MemTotal: 1 << 30}, true},
		{"unknown cpu", RunOptions{CPUs: "1"}, system.Info{}, true},
		{"unknown memory", RunOptions{Memory: "50%"}, system.Info{NCPU: 1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &capacityDocker{info: tc.info}
			resolved, err := resolveCreationResources(t.Context(), d, tc.opts)
			if (err != nil) != tc.failure || !tc.failure && resolved != nil && resolved.LimitBytes != 1<<29 {
				t.Fatalf("resources: %+v, %v", resolved, err)
			}
		})
	}
	d := &capacityDocker{err: errors.New("offline")}
	if _, err := resolveCreationResources(t.Context(), d, RunOptions{Memory: "50%"}); err == nil {
		t.Fatal("capacity failure fell back to unlimited memory")
	}
	d.calls = 0
	if _, err := resolveCreationResources(t.Context(), d, RunOptions{Memory: "2g"}); err != nil || d.calls != 0 {
		t.Fatal("legacy absolute memory with unlimited CPU requires no capacity read")
	}
}

func TestResourcePreflightRejectsBeforeContainerCreation(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts RunOptions
		info system.Info
	}{
		{"two CPUs on one core", RunOptions{CPUs: "2", Memory: "50%"}, system.Info{NCPU: 1, MemTotal: 1 << 30}},
		{"missing total memory", RunOptions{Memory: "50%"}, system.Info{NCPU: 1}},
		{"below minimum memory", RunOptions{Memory: "50%"}, system.Info{NCPU: 1, MemTotal: 8 << 20}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDocker{}
			d := &capacityDocker{dockerAPI: f, info: tc.info}
			policy := ContainerPolicy{Options: tc.opts}
			p := NewContainerPool(d, PoolConfig{Owner: "test-owner", Image: "img", Policy: policy})
			t.Cleanup(func() { p.Shutdown(context.Background()) })
			if _, err := p.GetOrCreate(t.Context(), "img", nil, &policy.Options); err == nil {
				t.Fatal("invalid capacity was accepted")
			}
			if f.createCalls != 0 || len(f.startCalls) != 0 || len(p.List()) != 0 {
				t.Fatal("invalid capacity reached Docker mutations")
			}
			d.info = system.Info{NCPU: 2, MemTotal: 2 << 30}
			if _, err := p.GetOrCreate(t.Context(), "img", nil, &policy.Options); err != nil || f.createCalls != 1 {
				t.Fatalf("corrected capacity could not retry: %v", err)
			}
		})
	}
}

func TestPercentageComputerPersistsAndReusesResolvedLimit(t *testing.T) {
	f := &fakeDocker{}
	d := &capacityDocker{dockerAPI: f, info: system.Info{NCPU: 1, MemTotal: 8 << 30}}
	policy := ContainerPolicy{Options: RunOptions{Memory: "50%", Network: "bridge"}}
	cfg := PoolConfig{Owner: "test-owner", Image: "computer:1", Policy: policy}
	p := NewContainerPool(d, cfg)
	t.Cleanup(func() { p.Shutdown(context.Background()) })
	first, err := p.GetOrCreate(t.Context(), cfg.Image, nil, &policy.Options)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := policy.digest()
	if f.createHostConfig.Memory != 4<<30 || f.createHostConfig.NanoCPUs != 0 || f.createConfig.Labels[policyLabel] != digest || policy.Options.Memory != "50%" {
		t.Fatal("creation did not preserve the raw policy and resolved limit")
	}
	var snapshot memoryResolution
	if err := json.Unmarshal([]byte(f.createConfig.Labels[memoryResolutionLabel]), &snapshot); err != nil || snapshot.Memory != "50%" || snapshot.TotalBytes != 8<<30 || snapshot.LimitBytes != 4<<30 {
		t.Fatalf("invalid creation snapshot: %+v %v", snapshot, err)
	}
	d.info.MemTotal, d.err = 16<<30, errors.New("capacity unavailable after creation")
	second, err := p.GetOrCreate(t.Context(), cfg.Image, nil, &policy.Options)
	if err != nil || second.ID != first.ID || d.calls != 1 || f.createCalls != 1 {
		t.Fatalf("reuse recalculated capacity: %+v %v, calls=%d", second, err, d.calls)
	}
	f.listResult = []container.Summary{{ID: first.ID, Image: cfg.Image, State: "running", Labels: f.createConfig.Labels}}
	recovered := NewContainerPool(d, cfg)
	t.Cleanup(func() { recovered.Shutdown(context.Background()) })
	if err := recovered.RecoverExisting(t.Context()); err != nil {
		t.Fatal(err)
	}
	third, err := recovered.GetOrCreate(t.Context(), cfg.Image, nil, &policy.Options)
	if err != nil || third.ID != first.ID || d.calls != 1 || f.createCalls != 1 {
		t.Fatalf("recovery recalculated capacity: %+v %v", third, err)
	}
}

func TestPercentagePolicyRejectsMissingOrTamperedResolution(t *testing.T) {
	policy := ContainerPolicy{Options: RunOptions{Memory: "50%"}}
	for _, label := range []string{"", "not-json", `{"memory":"50%","memory_total_bytes":0,"memory_limit_bytes":0}`, `{"memory":"25%","memory_total_bytes":1073741824,"memory_limit_bytes":268435456}`, `{"memory":"50%","memory_total_bytes":1073741824,"memory_limit_bytes":123}`} {
		info := container.InspectResponse{Config: &container.Config{Labels: map[string]string{memoryResolutionLabel: label}}}
		if _, err := policy.memoryLimit(info); err == nil {
			t.Fatalf("accepted invalid resolution %q", label)
		}
	}
	resolved := &memoryResolution{Memory: "50%", TotalBytes: 1 << 30, LimitBytes: 1 << 29}
	labels := map[string]string{}
	opts, err := creationResourceOptions(policy.Options, resolved, labels)
	if err != nil || opts.Memory != "536870912" || policy.Options.Memory != "50%" {
		t.Fatalf("creation options: %+v, %v", opts, err)
	}
	f := &fakeDocker{}
	if _, err := f.ContainerCreate(t.Context(), buildContainerConfig("img", labels, &opts), buildHostConfig(nil, &opts), nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	info, err := f.ContainerInspect(t.Context(), "created-container-0001")
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.validate(info, "img"); err != nil {
		t.Fatal(err)
	}
	info.HostConfig.Memory++
	if err := policy.validate(info, "img"); err == nil {
		t.Fatal("actual memory limit mismatch was adopted")
	}
	if _, err := creationResourceOptions(policy.Options, nil, map[string]string{}); err == nil {
		t.Fatal("percentage passed to Docker without resolving it")
	}
}

func TestCPUOnlyRebuildConsumesPreparedPreflight(t *testing.T) {
	f := &fakeDocker{}
	d, cfg := newMaintenanceRunner(t, f)
	capacity := &capacityDocker{dockerAPI: d.cli, info: system.Info{NCPU: 1}}
	d.cli, d.pool.cli = capacity, capacity
	old := acquireMaintenanceFixture(t, d)
	cfg.Policy.Options.CPUs, cfg.Policy.Options.Memory = "0.5", "256m"
	target, err := d.PrepareComputer(t.Context(), old, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Apply checks twice before removal; a fourth Info request must fail.
	capacity.failAfter = capacity.calls + 2
	m := beginMaintenanceFixture(t, d)
	drainMaintenanceFixture(t, m)
	result, err := m.Apply(t.Context(), old, target, true, func(context.Context) error { return nil })
	if err != nil || !result.PolicyApplied || !result.Ready || capacity.calls != capacity.failAfter {
		t.Fatalf("re-read capacity after destruction: %+v %v, calls=%d", result, err, capacity.calls)
	}
	if f.createCalls != 2 || f.createHostConfig.NanoCPUs != 500_000_000 || f.createHostConfig.Memory != 256<<20 {
		t.Fatal("replacement did not use the prepared fixed resources")
	}
}

func TestPercentageComputerRetainsResolutionAfterStartFailure(t *testing.T) {
	f := &fakeDocker{startErr: errors.New("start failed")}
	d := &capacityDocker{dockerAPI: f, info: system.Info{NCPU: 1, MemTotal: 2 << 30}}
	policy := ContainerPolicy{Options: RunOptions{Memory: "50%"}}
	p := NewContainerPool(d, PoolConfig{Owner: "test-owner", Image: "img", Policy: policy})
	t.Cleanup(func() { p.Shutdown(context.Background()) })
	if _, err := p.GetOrCreate(t.Context(), "img", nil, &policy.Options); err == nil {
		t.Fatal("expected start failure")
	}
	if f.createConfig.Labels[memoryResolutionLabel] == "" || len(p.List()) != 1 {
		t.Fatal("start failure lost the persisted quota or original identity")
	}
	f.startErr, d.err = nil, errors.New("capacity now unavailable")
	mc, err := p.GetOrCreate(t.Context(), "img", nil, &policy.Options)
	if err != nil || mc.ID != "created-container-0001" || f.createCalls != 1 || d.calls != 1 {
		t.Fatalf("retry did not reuse original quota: %+v %v", mc, err)
	}
}

func TestPercentageRebuildResolvesAtCreation(t *testing.T) {
	for _, running := range []bool{false, true} {
		t.Run(map[bool]string{false: "frozen on demand", true: "running replacement"}[running], func(t *testing.T) {
			f := &fakeDocker{}
			f.info.NCPU, f.info.MemTotal = 1, 8<<30
			d, cfg := newMaintenanceRunner(t, f)
			old := acquireMaintenanceFixture(t, d)
			if !running {
				d.pool.mu.Lock()
				d.pool.cfg.IdleTimeout = time.Minute
				d.pool.containers[computerKey].LastUsed = time.Now().Add(-time.Hour)
				d.pool.mu.Unlock()
				if err := d.pool.freeze(d.pool.find(old)); err != nil {
					t.Fatal(err)
				}
			}
			cfg.Policy.Options.Memory = "50%"
			target, err := d.PrepareComputer(t.Context(), old, cfg)
			if err != nil {
				t.Fatal(err)
			}
			m := beginMaintenanceFixture(t, d)
			drainMaintenanceFixture(t, m)
			result, err := m.Apply(t.Context(), old, target, true, func(context.Context) error { return nil })
			if err != nil || !result.PolicyApplied {
				t.Fatalf("apply: %+v %v", result, err)
			}
			m.Close()
			want := int64(4 << 30)
			if !running {
				if f.createCalls != 1 {
					t.Fatal("frozen rebuild created a replacement eagerly")
				}
				f.info.MemTotal = 16 << 30
				acquireMaintenanceFixture(t, d)
				want = 8 << 30
			}
			if f.createCalls != 2 || f.createHostConfig.Memory != want || f.createHostConfig.NanoCPUs != 0 {
				t.Fatalf("replacement quota: %+v calls=%d", f.createHostConfig.Resources, f.createCalls)
			}
		})
	}
}

func TestPercentageRebuildCapacityFailurePreservesOldComputer(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unavailable in prepare", true: "changed after prepare"}[changed], func(t *testing.T) {
			f := &fakeDocker{}
			f.info.NCPU, f.info.MemTotal = 1, 8<<30
			d, cfg := newMaintenanceRunner(t, f)
			old := acquireMaintenanceFixture(t, d)
			cfg.Policy.Options.Memory = "50%"
			if !changed {
				f.info.MemTotal = 0
			}
			target, err := d.PrepareComputer(t.Context(), old, cfg)
			if !changed {
				if err == nil {
					t.Fatal("prepare accepted unavailable memory")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				f.info.MemTotal = 16 << 30
				m := beginMaintenanceFixture(t, d)
				drainMaintenanceFixture(t, m)
				boundary := false
				_, err = m.Apply(t.Context(), old, target, true, func(context.Context) error { boundary = true; return nil })
				if err == nil || boundary {
					t.Fatal("capacity changed but crossed irreversible boundary")
				}
			}
			if f.createCalls != 1 || len(f.removeCalls) != 0 || f.physical[old] == nil {
				t.Fatal("resource preflight damaged the old computer")
			}
		})
	}
}
