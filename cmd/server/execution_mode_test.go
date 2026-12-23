package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/restricted"
	"agentcomputer/internal/settings"
)

func TestProbeExecutionModeSupport(t *testing.T) {
	permissionErr := fmt.Errorf("private executable /private/operator/confine: %w", os.ErrPermission)
	isolationErr := errors.New("kernel denied namespaces: synthetic-secret-value")
	for _, tc := range []struct {
		name, mode, platform, dockerReason string
		dockerSupported                    bool
		resolveErr, runnerErr, probeErr    error
		want                               settings.ModeSupport
		calls                              []string
	}{
		{name: "local skips all probes", mode: config.ExecModeLocal, platform: "darwin", want: settings.ModeSupport{Supported: true}},
		{name: "unknown mode", mode: "unknown", platform: "linux", want: settings.ModeSupport{Reason: "mode_support_unverified"}},
		{name: "docker verified on darwin", mode: config.ExecModeDocker, platform: "darwin", dockerSupported: true, want: settings.ModeSupport{Supported: true}, calls: []string{"docker"}},
		{name: "docker absent", mode: config.ExecModeDocker, dockerReason: "docker_not_installed", want: settings.ModeSupport{Reason: "docker_not_installed"}, calls: []string{"docker"}},
		{name: "docker daemon permission failure", mode: config.ExecModeDocker, dockerReason: "docker_unavailable", want: settings.ModeSupport{Reason: "docker_unavailable"}, calls: []string{"docker"}},
		{name: "restricted darwin", mode: config.ExecModeLocalRestricted, platform: "darwin", want: settings.ModeSupport{Reason: "platform_unavailable"}},
		{name: "restricted windows", mode: config.ExecModeLocalRestricted, platform: "windows", want: settings.ModeSupport{Reason: "platform_unavailable"}},
		{name: "missing confine", mode: config.ExecModeLocalRestricted, platform: "linux", resolveErr: &restricted.MissingDependencyError{Name: "confine"}, want: settings.ModeSupport{Reason: "confine_unavailable"}, calls: []string{"resolve"}},
		{name: "wrapped missing bwrap", mode: config.ExecModeLocalRestricted, platform: "linux", resolveErr: fmt.Errorf("private installation: %w", &restricted.MissingDependencyError{Name: "bwrap"}), want: settings.ModeSupport{Reason: "bwrap_unavailable"}, calls: []string{"resolve"}},
		{name: "unknown dependency sanitized", mode: config.ExecModeLocalRestricted, platform: "linux", resolveErr: &restricted.MissingDependencyError{Name: "synthetic-secret-value"}, want: settings.ModeSupport{Reason: "restricted_dependencies_unavailable"}, calls: []string{"resolve"}},
		{name: "executable permissions", mode: config.ExecModeLocalRestricted, platform: "linux", resolveErr: permissionErr, want: settings.ModeSupport{Reason: "restricted_dependencies_unavailable"}, calls: []string{"resolve"}},
		{name: "runner creation failure", mode: config.ExecModeLocalRestricted, platform: "linux", runnerErr: permissionErr, want: settings.ModeSupport{Reason: "restricted_dependencies_unavailable"}, calls: []string{"resolve", "create"}},
		{name: "kernel isolation failure", mode: config.ExecModeLocalRestricted, platform: "linux", probeErr: isolationErr, want: settings.ModeSupport{Reason: "isolation_probe_failed"}, calls: []string{"resolve", "create", "probe"}},
		{name: "old bwrap", mode: config.ExecModeLocalRestricted, platform: "linux", probeErr: fmt.Errorf("probe: %w", errBwrapVersionUnsupported), want: settings.ModeSupport{Reason: "bwrap_version_unsupported"}, calls: []string{"resolve", "create", "probe"}},
		{name: "isolation timeout", mode: config.ExecModeLocalRestricted, platform: "linux", probeErr: context.DeadlineExceeded, want: settings.ModeSupport{Reason: "isolation_probe_failed"}, calls: []string{"resolve", "create", "probe"}},
		{name: "restricted actually verified", mode: config.ExecModeLocalRestricted, platform: "linux", want: settings.ModeSupport{Supported: true}, calls: []string{"resolve", "create", "probe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout, loc := bootstrapLayout(t)
			cfg, err := factorySettings(layout, loc)
			if err != nil {
				t.Fatal(err)
			}
			before := cfg.Clone()
			resolved := before.Clone().RestrictedExecution
			resolved.BinaryPath, resolved.BwrapPath = "/resolved/confine", "/resolved/bwrap"
			runner := &restricted.Runner{}
			var calls []string
			ctx := t.Context()
			deps := executionModeDependencies{
				platform: tc.platform,
				dockerSupport: func(got context.Context) (bool, string) {
					calls = append(calls, "docker")
					if got != ctx {
						t.Fatal("docker probe lost caller context")
					}
					return tc.dockerSupported, tc.dockerReason
				},
				resolveRestricted: func(c config.RestrictedExecConfig) (config.RestrictedExecConfig, error) {
					calls = append(calls, "resolve")
					if !reflect.DeepEqual(c, before.RestrictedExecution) {
						t.Fatal("probe did not resolve the configured policy")
					}
					return resolved, tc.resolveErr
				},
				newRestricted: func(c config.RestrictedExecConfig) (*restricted.Runner, error) {
					calls = append(calls, "create")
					if !reflect.DeepEqual(c, resolved) {
						t.Fatal("runner did not use the resolved policy")
					}
					return runner, tc.runnerErr
				},
				probeRestricted: func(got context.Context, r *restricted.Runner) error {
					calls = append(calls, "probe")
					if got != ctx || r != runner {
						t.Fatal("self-check did not use the actual runner and caller context")
					}
					return tc.probeErr
				},
			}
			if got := probeExecutionMode(ctx, cfg, tc.mode, deps); got != tc.want {
				t.Fatalf("support=%+v, want %+v (only fixed reason codes may be exposed)", got, tc.want)
			}
			if !reflect.DeepEqual(calls, tc.calls) {
				t.Fatalf("probe calls=%v, want %v", calls, tc.calls)
			}
			if !reflect.DeepEqual(cfg, before) {
				t.Fatal("support probe mutated the desired configuration")
			}
		})
	}
}

func TestRestrictedStartupProbeBwrapVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	for _, tc := range []struct {
		name, stderr string
		oldVersion   bool
	}{
		{"old bwrap", "bwrap: Unknown option --disable-userns", true},
		{"namespace denied", "bwrap: Creating new namespace failed: Operation not permitted", false},
		{"other program", "confine: Unknown option --disable-userns", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "confine")
			script := "#!/bin/sh\nprintf '%s\\n' '" + tc.stderr + "' >&2\nexit 125\n"
			if err := os.WriteFile(binary, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			runner, err := restricted.NewRunner(config.RestrictedExecConfig{BinaryPath: binary})
			if err != nil {
				t.Fatal(err)
			}
			err = probeRestrictedExecution(t.Context(), runner)
			if err == nil || errors.Is(err, errBwrapVersionUnsupported) != tc.oldVersion {
				t.Fatalf("incorrect probe classification: %v", err)
			}
		})
	}
}

func TestSelectInitialExecutionMode(t *testing.T) {
	for _, tc := range []struct {
		name, platform, dockerReason, want string
		dockerSupported                    bool
		resolveErr, runnerErr, probeErr    error
		calls                              []string
	}{
		{name: "docker preferred over restricted", platform: "linux", dockerSupported: true, want: config.ExecModeDocker, calls: []string{"docker"}},
		{name: "docker available on darwin", platform: "darwin", dockerSupported: true, want: config.ExecModeDocker, calls: []string{"docker"}},
		{name: "absent docker selects restricted", platform: "linux", dockerReason: "docker_not_installed", want: config.ExecModeLocalRestricted, calls: []string{"docker", "resolve", "create", "probe"}},
		{name: "broken docker selects verified restricted", platform: "linux", dockerReason: "docker_unavailable", want: config.ExecModeLocalRestricted, calls: []string{"docker", "resolve", "create", "probe"}},
		{name: "nonlinux without docker selects local", platform: "darwin", dockerReason: "docker_not_installed", want: config.ExecModeLocal, calls: []string{"docker"}},
		{name: "missing confine selects local", platform: "linux", resolveErr: &restricted.MissingDependencyError{Name: "confine"}, want: config.ExecModeLocal, calls: []string{"docker", "resolve"}},
		{name: "missing bwrap selects local", platform: "linux", resolveErr: &restricted.MissingDependencyError{Name: "bwrap"}, want: config.ExecModeLocal, calls: []string{"docker", "resolve"}},
		{name: "restricted permissions select local", platform: "linux", resolveErr: os.ErrPermission, want: config.ExecModeLocal, calls: []string{"docker", "resolve"}},
		{name: "runner failure selects local", platform: "linux", runnerErr: errors.New("runner failed"), want: config.ExecModeLocal, calls: []string{"docker", "resolve", "create"}},
		{name: "kernel isolation failure selects local", platform: "linux", probeErr: errors.New("namespace denied"), want: config.ExecModeLocal, calls: []string{"docker", "resolve", "create", "probe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout, loc := bootstrapLayout(t)
			cfg, err := factorySettings(layout, loc)
			if err != nil {
				t.Fatal(err)
			}
			before := cfg.Clone()
			var calls []string
			runner := &restricted.Runner{}
			deps := executionModeDependencies{
				platform: tc.platform,
				dockerSupport: func(context.Context) (bool, string) {
					calls = append(calls, "docker")
					return tc.dockerSupported, tc.dockerReason
				},
				resolveRestricted: func(c config.RestrictedExecConfig) (config.RestrictedExecConfig, error) {
					calls = append(calls, "resolve")
					c.BinaryPath, c.BwrapPath = "/resolved/confine", "/resolved/bwrap"
					return c, tc.resolveErr
				},
				newRestricted: func(c config.RestrictedExecConfig) (*restricted.Runner, error) {
					calls = append(calls, "create")
					if c.BinaryPath != "/resolved/confine" || c.BwrapPath != "/resolved/bwrap" {
						t.Fatal("selection did not construct the resolved runner")
					}
					return runner, tc.runnerErr
				},
				probeRestricted: func(_ context.Context, got *restricted.Runner) error {
					calls = append(calls, "probe")
					if got != runner {
						t.Fatal("selection did not verify the actual runner")
					}
					return tc.probeErr
				},
			}
			if err := selectInitialExecutionMode(t.Context(), cfg, deps); err != nil {
				t.Fatal(err)
			}
			want := before.Clone()
			want.Mode = tc.want
			if tc.want != config.ExecModeDocker {
				playwright := want.MCPServers["playwright"]
				enabled := false
				playwright.Enabled = &enabled
				want.MCPServers["playwright"] = playwright
			}
			if !reflect.DeepEqual(cfg, want) {
				t.Fatal("selection must change only the initial mode and default Playwright enabled flag")
			}
			if !reflect.DeepEqual(calls, tc.calls) {
				t.Fatalf("selection calls=%v, want %v", calls, tc.calls)
			}
			canonical, err := factorySettings(layout, loc)
			if err != nil || !reflect.DeepEqual(canonical, before) || !canonical.MCPServers["playwright"].IsEnabled() {
				t.Fatal("initial selection changed canonical docker factory defaults", err)
			}
		})
	}
}

func TestSelectInitialExecutionModeCancellationDoesNotMutateConfig(t *testing.T) {
	for _, stage := range []string{"before_selection", "docker_probe", "restricted_probe"} {
		t.Run(stage, func(t *testing.T) {
			layout, loc := bootstrapLayout(t)
			cfg, err := factorySettings(layout, loc)
			if err != nil {
				t.Fatal(err)
			}
			before := cfg.Clone()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if stage == "before_selection" {
				cancel()
			}
			probed := false
			deps := executionModeDependencies{
				platform: "linux",
				dockerSupport: func(context.Context) (bool, string) {
					if stage == "docker_probe" {
						cancel()
					}
					return stage != "restricted_probe", ""
				},
				resolveRestricted: func(c config.RestrictedExecConfig) (config.RestrictedExecConfig, error) {
					if stage != "restricted_probe" {
						t.Fatal("canceled docker selection proceeded to restricted discovery")
					}
					return c, nil
				},
				newRestricted: func(config.RestrictedExecConfig) (*restricted.Runner, error) { return &restricted.Runner{}, nil },
				probeRestricted: func(context.Context, *restricted.Runner) error {
					probed = true
					cancel()
					return context.Canceled
				},
			}
			if err := selectInitialExecutionMode(ctx, cfg, deps); !errors.Is(err, context.Canceled) {
				t.Fatalf("selection did not preserve cancellation: %v", err)
			}
			if !reflect.DeepEqual(cfg, before) || probed != (stage == "restricted_probe") {
				t.Fatal("canceled selection mutated configuration or performed unexpected probes")
			}
		})
	}
}

func TestRestrictedStartupProbeDeadlineReapsProcessAndRunDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	pidPath := filepath.Join(root, "probe.pid")
	t.Setenv("PROBE_PID_FILE", pidPath)
	binary := filepath.Join(root, "confine")
	// Publish readiness atomically before the installed helper stalls without starting the supervisor.
	script := "#!/bin/sh\nprintf '%s' \"$$\" > \"$PROBE_PID_FILE.tmp\" && mv \"$PROBE_PID_FILE.tmp\" \"$PROBE_PID_FILE\" || exit 2\nexec /bin/sleep 30\n"
	if err := os.WriteFile(binary, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	runner, err := restricted.NewRunner(config.RestrictedExecConfig{BinaryPath: binary})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	var probeErr error
	go func() {
		probeErr = probeRestrictedExecution(ctx, runner)
		close(done)
	}()
	t.Cleanup(func() {
		cancel(context.Canceled)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("probe did not return after cleanup cancellation")
		}
	})
	readyDeadline := time.NewTimer(4 * time.Second)
	defer readyDeadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	var pid int
	for {
		pidBytes, err := os.ReadFile(pidPath)
		if err == nil {
			pid, err = strconv.Atoi(string(pidBytes))
			if err != nil || pid <= 0 {
				t.Fatalf("invalid helper PID readiness: %q, %v", pidBytes, err)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case <-done:
			t.Fatalf("probe returned before helper PID readiness: %v", probeErr)
		case <-readyDeadline.C:
			t.Fatal("helper did not publish PID readiness within 4s")
		case <-poll.C:
		}
	}
	deadline := time.AfterFunc(500*time.Millisecond, func() { cancel(context.DeadlineExceeded) })
	defer deadline.Stop()
	select {
	case <-done:
		if !errors.Is(probeErr, context.DeadlineExceeded) {
			t.Fatalf("probe did not preserve its deadline: %v", probeErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("probe did not return within 3s of helper readiness")
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer process.Release()
	if err := process.Signal(syscall.Signal(0)); !errors.Is(err, syscall.ESRCH) && !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("probe process %d was not reaped: %v", pid, err)
	}
	dirs, err := filepath.Glob(filepath.Join(root, "agentcomputer-run-*"))
	if err != nil || len(dirs) != 0 {
		t.Fatalf("probe leaked private directories: %v err=%v", dirs, err)
	}
}
