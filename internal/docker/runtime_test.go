package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

type fakeDockerSupportAPI struct {
	ping func(context.Context) (client.PingResult, error)
	info func(context.Context) (system.Info, error)
}

func (f fakeDockerSupportAPI) Ping(ctx context.Context) (client.PingResult, error) {
	return f.ping(ctx)
}

func (f fakeDockerSupportAPI) Info(ctx context.Context) (system.Info, error) {
	return f.info(ctx)
}

func TestDockerModeSupport(t *testing.T) {
	const localHost = "unix:///var/run/docker.sock"
	privateErr := fmt.Errorf("private socket /private/operator/docker.sock synthetic-secret-value: %w", os.ErrPermission)
	for _, tc := range []struct {
		name, host, daemonOS, wantReason string
		installed, wantSupported         bool
		discoveryErr, pingErr, infoErr   error
		calls                            []string
	}{
		{name: "absent runtime", host: localHost, wantReason: "docker_not_installed", calls: []string{"discover"}},
		{name: "discovery permissions", host: localHost, discoveryErr: privateErr, wantReason: "docker_discovery_failed", calls: []string{"discover"}},
		{name: "present with discovery error", host: localHost, installed: true, discoveryErr: privateErr, wantReason: "docker_discovery_failed", calls: []string{"discover"}},
		{name: "empty host", wantReason: "docker_discovery_failed"},
		{name: "empty unix socket", host: "unix://", wantReason: "docker_discovery_failed"},
		{name: "malformed unix host", host: "unix:/var/run/docker.sock", wantReason: "docker_discovery_failed"},
		{name: "tcp daemon", host: "tcp://127.0.0.1:2375", wantReason: "docker_discovery_failed"},
		{name: "ssh daemon", host: "ssh://operator@example.test", wantReason: "docker_discovery_failed"},
		{name: "credential bearing remote daemon", host: "https://operator:synthetic-secret-value@example.test:2376", wantReason: "docker_discovery_failed"},
		{name: "named pipe daemon", host: "npipe:////./pipe/docker_engine", wantReason: "docker_discovery_failed"},
		{name: "stopped daemon", host: localHost, installed: true, pingErr: errors.New("connection refused"), wantReason: "docker_unavailable", calls: []string{"discover", "ping"}},
		{name: "socket permission failure", host: localHost, installed: true, pingErr: privateErr, wantReason: "docker_unavailable", calls: []string{"discover", "ping"}},
		{name: "info failure", host: localHost, installed: true, daemonOS: "linux", infoErr: privateErr, wantReason: "docker_unavailable", calls: []string{"discover", "ping", "info"}},
		{name: "windows daemon", host: localHost, installed: true, daemonOS: "windows", wantReason: "docker_platform_unavailable", calls: []string{"discover", "ping", "info"}},
		{name: "unknown daemon platform", host: localHost, installed: true, wantReason: "docker_platform_unavailable", calls: []string{"discover", "ping", "info"}},
		{name: "linux daemon verified", host: localHost, installed: true, daemonOS: "linux", wantSupported: true, calls: []string{"discover", "ping", "info"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			type contextKey struct{}
			ctx := context.WithValue(t.Context(), contextKey{}, "probe-context")
			var probeCtx context.Context
			checkContext := func(got context.Context) {
				t.Helper()
				deadline, ok := got.Deadline()
				if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 2*time.Second {
					t.Fatal("daemon support calls must have a bounded two-second context")
				}
				if got.Value(contextKey{}) != "probe-context" {
					t.Fatal("daemon support probe lost caller context")
				}
				if probeCtx != nil && probeCtx != got {
					t.Fatal("Ping and Info must share one bounded context")
				}
				probeCtx = got
			}
			// This subset cannot create containers, pull images, or change daemon resources.
			cli := fakeDockerSupportAPI{
				ping: func(ctx context.Context) (client.PingResult, error) {
					calls = append(calls, "ping")
					checkContext(ctx)
					return client.PingResult{APIVersion: "1.48"}, tc.pingErr
				},
				info: func(ctx context.Context) (system.Info, error) {
					calls = append(calls, "info")
					checkContext(ctx)
					return system.Info{OSType: tc.daemonOS}, tc.infoErr
				},
			}
			supported, reason := dockerModeSupport(ctx, tc.host, func() (bool, error) {
				calls = append(calls, "discover")
				return tc.installed, tc.discoveryErr
			}, cli)
			if supported != tc.wantSupported || reason != tc.wantReason {
				t.Fatalf("support=%t reason=%q, want %t %q (no raw paths or credentials)", supported, reason, tc.wantSupported, tc.wantReason)
			}
			if !reflect.DeepEqual(calls, tc.calls) {
				t.Fatalf("daemon calls=%v, want %v", calls, tc.calls)
			}
			if probeCtx != nil && !errors.Is(probeCtx.Err(), context.Canceled) {
				t.Fatal("support probe did not release its bounded context")
			}
			if ctx.Err() != nil {
				t.Fatal("support probe canceled the caller context")
			}
		})
	}
}

func TestDockerModeSupportHonorsCallerCancellationAndDeadline(t *testing.T) {
	for _, stage := range []string{"ping", "info"} {
		for _, canceled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/canceled=%t", stage, canceled), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
				defer cancel()
				if canceled {
					cancel()
				}
				parentDeadline, _ := ctx.Deadline()
				var calls []string
				wait := func(got context.Context) error {
					t.Helper()
					deadline, ok := got.Deadline()
					if !ok || deadline.After(parentDeadline) {
						t.Fatal("support probe extended the caller's deadline")
					}
					<-got.Done()
					return got.Err()
				}
				cli := fakeDockerSupportAPI{
					ping: func(got context.Context) (client.PingResult, error) {
						calls = append(calls, "ping")
						if stage == "ping" {
							return client.PingResult{}, wait(got)
						}
						return client.PingResult{}, nil
					},
					info: func(got context.Context) (system.Info, error) {
						calls = append(calls, "info")
						return system.Info{OSType: "linux"}, wait(got)
					},
				}
				supported, reason := dockerModeSupport(ctx, "unix:///var/run/docker.sock", func() (bool, error) { return true, nil }, cli)
				if supported || reason != "docker_unavailable" {
					t.Fatalf("canceled/deadline daemon probe was reported supported: %t %q", supported, reason)
				}
				wantCalls := []string{"ping"}
				if stage == "info" {
					wantCalls = append(wantCalls, "info")
				}
				if !reflect.DeepEqual(calls, wantCalls) {
					t.Fatalf("calls=%v, want %v", calls, wantCalls)
				}
				wantErr := context.DeadlineExceeded
				if canceled {
					wantErr = context.Canceled
				}
				if !errors.Is(ctx.Err(), wantErr) {
					t.Fatalf("caller cancellation/deadline was not preserved: %v", ctx.Err())
				}
			})
		}
	}
}

func TestDockerRuntimeInstalledDistinguishesAbsentAndUnusable(t *testing.T) {
	missing := "unix://" + filepath.Join(t.TempDir(), "docker.sock")
	for _, tc := range []struct {
		name, host string
		explicit   bool
		installed  bool
		markerErr  error
		want       bool
		wantErr    bool
	}{
		{"runtime absent", missing, false, false, nil, false, false},
		{"installed but stopped", missing, false, true, nil, true, false},
		{"explicit endpoint missing", missing, true, false, nil, true, false},
		{"marker inaccessible", missing, false, false, os.ErrPermission, false, true},
		{"remote daemon rejected", "tcp://127.0.0.1:2375", false, false, nil, false, true},
		{"empty socket rejected", "unix://", false, false, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			installed, err := dockerRuntimeInstalled(tc.host, tc.explicit, func() (bool, error) {
				called = true
				return tc.installed, tc.markerErr
			})
			if installed != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("installed=%v err=%v", installed, err)
			}
			if tc.markerErr != nil && !errors.Is(err, tc.markerErr) {
				t.Fatal("inspection error was not preserved")
			}
			if tc.explicit && called {
				t.Fatal("explicit daemon configuration must not be treated as absent")
			}
		})
	}
}

func TestDockerRuntimeExistingSocketPathIsInstallationEvidence(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "not-a-socket")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "broken-socket-link")
	if err := os.Symlink(filepath.Join(root, "missing-target"), link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, link} {
		installed, err := dockerRuntimeInstalled("unix://"+path, false, func() (bool, error) {
			t.Fatal("existing socket path must be validated by the Docker client")
			return false, nil
		})
		if err != nil || !installed {
			t.Fatalf("existing endpoint was degraded: installed=%v err=%v", installed, err)
		}
	}
}

func TestDockerRuntimeStoppedInstallationsOutsideServicePATH(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	missing := "unix://" + filepath.Join(t.TempDir(), "docker.sock")
	for _, marker := range []string{
		"/snap/bin/docker",
		"/var/lib/snapd/snap/bin/docker",
		"/etc/systemd/system/snap.docker.dockerd.service",
		"/run/systemd/system/docker.service",
		"/opt/containerd/bin/containerd",
	} {
		t.Run(marker, func(t *testing.T) {
			installed, err := dockerRuntimeInstalled(missing, false, func() (bool, error) {
				return inspectContainerRuntimeMarkers(func(path string) (bool, error) {
					return path == marker, nil
				})
			})
			if err != nil || !installed {
				t.Fatalf("stopped runtime marked by %s was treated as missing: installed=%v err=%v", marker, installed, err)
			}
		})
	}
}

func TestRuntimeMarkerPresenceIncludesIncompleteInstallations(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing")
	present, err := runtimeMarkerPresent(missing)
	if err != nil || present {
		t.Fatalf("missing marker=%v err=%v", present, err)
	}
	file, link := filepath.Join(root, "docker"), filepath.Join(root, "docker.service")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(missing, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, link, root} {
		if present, err := runtimeMarkerPresent(path); err != nil || !present {
			t.Fatalf("incomplete installation not retained: %v %v", present, err)
		}
	}
}
