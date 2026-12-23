package docker

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestParseMemory(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"1k", 1024, false},
		{"2K", 2048, false},
		{"1m", 1024 * 1024, false},
		{"3M", 3 * 1024 * 1024, false},
		{"1g", 1024 * 1024 * 1024, false},
		{"2G", 2 * 1024 * 1024 * 1024, false},
		{"512", 512, false},
		{"", 0, true},
		{"abc", 0, true},
		{"xm", 0, true},
	}
	for _, c := range cases {
		got, err := parseMemory(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseMemory(%q) expected error", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseMemory(%q) unexpected error: %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("parseMemory(%q)=%d want %d", c.in, got, c.want)
		}
	}
}

func TestParseCPUs(t *testing.T) {
	got, err := parseCPUs("1.5")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != int64(1.5*1e9) {
		t.Errorf("parseCPUs(1.5)=%d", got)
	}
	if _, err := parseCPUs("bad"); err == nil {
		t.Error("expected error for bad cpus")
	}
}

func TestBuildHostConfig(t *testing.T) {
	// nil opts, no volumes
	hc := buildHostConfig(nil, nil)
	if hc == nil {
		t.Fatal("expected non-nil host config")
	}

	// with opts and volumes
	opts := &RunOptions{Memory: "64m", CPUs: "1", Network: "none"}
	vols := []VolumeMount{
		{HostPath: "/h1", ContainerPath: "/c1", ReadOnly: true},
		{HostPath: "/h2", ContainerPath: "/c2", ReadOnly: false},
	}
	hc = buildHostConfig(vols, opts)
	if hc.Resources.Memory != 64*1024*1024 {
		t.Errorf("unexpected memory %d", hc.Resources.Memory)
	}
	if hc.Resources.NanoCPUs != int64(1e9) {
		t.Errorf("unexpected nanocpus %d", hc.Resources.NanoCPUs)
	}
	if string(hc.NetworkMode) != "none" {
		t.Errorf("unexpected network %q", hc.NetworkMode)
	}
	if len(hc.Binds) != 2 {
		t.Fatalf("expected 2 binds, got %d", len(hc.Binds))
	}
	if hc.Binds[0] != "/h1:/c1:ro" {
		t.Errorf("unexpected bind %q", hc.Binds[0])
	}
	if hc.Binds[1] != "/h2:/c2" {
		t.Errorf("unexpected bind %q", hc.Binds[1])
	}

	// invalid memory/cpus should be ignored (no panic)
	hc = buildHostConfig(nil, &RunOptions{Memory: "bad", CPUs: "bad"})
	if hc.Resources.Memory != 0 || hc.Resources.NanoCPUs != 0 {
		t.Error("expected invalid opts to be ignored")
	}
}

func TestNewContainerPoolPreservesDisabledIdleTimeout(t *testing.T) {
	p := NewContainerPool(nil, PoolConfig{})
	defer p.Shutdown(context.Background())
	if p.cfg.IdleTimeout != 0 {
		t.Errorf("expected disabled idle timeout, got %v", p.cfg.IdleTimeout)
	}
	if got := p.List(); len(got) != 0 {
		t.Errorf("expected empty pool, got %d", len(got))
	}
}

func TestContainerInfoJSON(t *testing.T) {
	ci := ContainerInfo{ID: "abc", Image: "img", Status: "running", CreatedAt: time.Unix(0, 0), LastUsed: time.Unix(0, 0)}
	b, err := json.Marshal(ci)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back ContainerInfo
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.ID != "abc" || back.Image != "img" || back.Status != "running" {
		t.Errorf("round-trip mismatch: %+v", back)
	}
}
