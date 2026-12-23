package docker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
)

const computerTLSSANEnv = "TLS_SAN"

// newTLSSANRunner replaces package globals and must not use t.Parallel.
func newTLSSANRunner(t *testing.T, f *fakeDocker, cfg PoolConfig) *DockerRunner {
	t.Helper()
	if f.copyFromFiles == nil {
		f.copyFromFiles = map[string][]byte{
			computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true),
		}
	}
	withFakeClient(t, f)
	d, err := NewDockerRunner(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Shutdown(context.Background()) })
	return d
}

func assertTLSSANEnv(t *testing.T, env []string, want string) {
	t.Helper()
	var values []string
	for _, entry := range env {
		if strings.HasPrefix(entry, computerTLSSANEnv+"=") {
			values = append(values, strings.TrimPrefix(entry, computerTLSSANEnv+"="))
		}
	}
	if want == "" {
		if len(values) != 0 {
			t.Fatalf("unexpected TLS_SAN in Docker Env: %v", env)
		}
	} else if len(values) != 1 || values[0] != want {
		t.Fatalf("Docker TLS_SAN = %v, want exactly %q", values, want)
	}
}

func assertDockerTLSSAN(t *testing.T, f *fakeDocker, id, want string) {
	t.Helper()
	f.mu.Lock()
	createdEnv := slices.Clone(f.createConfig.Env)
	f.mu.Unlock()
	assertTLSSANEnv(t, createdEnv, want)
	info, err := f.ContainerInspect(context.Background(), id)
	if err != nil || info.Config == nil {
		t.Fatalf("inspect computer %s: %v", id, err)
	}
	assertTLSSANEnv(t, info.Config.Env, want)
	if !slices.Contains(createdEnv, "KEEP=unchanged") || !slices.Contains(info.Config.Env, "KEEP=unchanged") {
		t.Fatal("configured environment variable was lost")
	}
}

// TLS_SAN is never resolved on the host: a configured value reaches the computer
// unchanged, and an absent one stays absent.
func TestDockerRunnerConfiguredTLSSAN(t *testing.T) {
	for _, tc := range []struct{ name, configured, want string }{
		{name: "unset"},
		{name: "address list", configured: "IP:203.0.113.10,DNS:computer.example.com", want: "IP:203.0.113.10,DNS:computer.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			env := map[string]string{"KEEP": "unchanged"}
			if tc.configured != "" {
				env[computerTLSSANEnv] = tc.configured
			}
			cfg := PoolConfig{Owner: "test-owner", Image: "img", StateDir: stateDir,
				Policy: ContainerPolicy{Options: RunOptions{Env: env}}}
			f := &fakeDocker{}
			first := newTLSSANRunner(t, f, cfg)
			id, release, err := first.AcquireComputer(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			release()
			assertDockerTLSSAN(t, f, id, tc.want)
			if _, err := os.Stat(filepath.Join(stateDir, "tls-san")); !os.IsNotExist(err) {
				t.Fatalf("an unconfigured SAN was persisted: %v", err)
			}
			if err := first.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}

			info, err := f.ContainerInspect(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			f.listResult = []container.Summary{{ID: id, Image: "img", State: "running", Labels: info.Config.Labels}}
			d := newTLSSANRunner(t, f, cfg)
			reused, release, err := d.AcquireComputer(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			release()
			if reused != id || f.snapshot().CreateCalls != 1 {
				t.Fatal("recovery replaced the existing computer")
			}
			assertDockerTLSSAN(t, f, id, tc.want)
			if err := d.StopContainer(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.listResult = nil
			f.mu.Unlock()
			next, release, err := d.AcquireComputer(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			release()
			if next == id || f.snapshot().CreateCalls != 2 {
				t.Fatal("the destroyed computer was not recreated")
			}
			assertDockerTLSSAN(t, f, next, tc.want)
			assertComputerReadinessReleased(t, d.pool)
		})
	}
}
