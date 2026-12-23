package executor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/config"
)

func TestNewShellExecutor_Local(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, err := NewShellExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if e.IsDocker() {
		t.Error("expected local executor")
	}
}

func TestNewShellExecutor_DockerWithRunner(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	cfg.DockerExecution.AutoPull = true
	m := &mockRunner{}
	e, err := NewShellExecutor(cfg, m, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !e.IsDocker() {
		t.Error("expected docker executor")
	}
	if len(m.ensureCalled) != 0 {
		t.Error("executor must not pull the shared image")
	}
}

func TestNewShellExecutor_DockerNoRunnerRejected(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	if _, err := NewShellExecutor(cfg, nil, nil); err == nil {
		t.Fatal("docker mode must not fall back to host execution")
	}
}

func TestShellRun_Local(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, _ := NewShellExecutor(cfg, nil, nil)

	res, err := e.Run(context.Background(), "echo hello", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res.Stdout, "hello") {
		t.Errorf("expected hello in stdout, got %q", res.Stdout)
	}
	if res.ExitCode != 0 {
		t.Errorf("expected exit 0, got %d", res.ExitCode)
	}

	// non-zero exit
	res, _ = e.Run(context.Background(), "exit 3", 0)
	if res.ExitCode != 3 {
		t.Errorf("expected exit 3, got %d", res.ExitCode)
	}
}

func TestShellRun_LocalTimeoutClamp(t *testing.T) {
	cfg := config.DefaultConfig()
	e, _ := NewShellExecutor(cfg, nil, nil)
	// timeout over max should be clamped (still runs fast command)
	res, err := e.Run(context.Background(), "echo hi", 999*time.Hour)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res.Stdout, "hi") {
		t.Errorf("unexpected stdout %q", res.Stdout)
	}
}

func TestShellRun_LocalOutputTruncation(t *testing.T) {
	cfg := config.DefaultConfig()
	e, _ := NewShellExecutor(cfg, nil, nil)
	// produce more than MaxShellOutputLength bytes
	res, err := e.Run(context.Background(), "yes x | head -c 40000", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res.Stdout, "output truncated") {
		t.Error("expected truncation marker")
	}
}

func TestShellRun_Docker(t *testing.T) {

	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	m := &mockRunner{bashStdout: "docker-out", bashExit: 0}
	e, _ := NewShellExecutor(cfg, m, nil)

	res, err := e.Run(context.Background(), "ls", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Stdout != "docker-out" {
		t.Errorf("unexpected stdout %q", res.Stdout)
	}
	if m.lastCommand != "ls" {
		t.Errorf("runner did not receive command, got %q", m.lastCommand)
	}
}

func TestShellRun_LocalStartError(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, _ := NewShellExecutor(cfg, nil, nil)

	// pre-cancelled context makes the command fail to start (non-ExitError branch)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := e.Run(ctx, "echo hi", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != -1 || !strings.Contains(res.Stderr, "Failed to execute command") {
		t.Errorf("expected cancellation, got exit=%d stderr=%q", res.ExitCode, res.Stderr)
	}
}

func TestNewShellExecutor_DoesNotPullImage(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	cfg.DockerExecution.AutoPull = true
	m := &mockRunner{ensureErr: errors.New("pull must not be called")}
	e, err := NewShellExecutor(cfg, m, nil)
	if err != nil || !e.IsDocker() || len(m.ensureCalled) != 0 {
		t.Fatalf("executor performed image initialization: executor=%v calls=%v err=%v", e, m.ensureCalled, err)
	}
}

func TestShellRun_IsolationError(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	m := &mockRunner{bashErr: errors.New("boom")}
	e, _ := NewShellExecutor(cfg, m, nil)

	res, _ := e.Run(context.Background(), "ls", 0)
	if res.ExitCode != 1 {
		t.Errorf("expected exit 1 on error, got %d", res.ExitCode)
	}
	if !strings.Contains(res.Stderr, "boom") {
		t.Errorf("expected error in stderr, got %q", res.Stderr)
	}
}

func TestShellRun_DockerTruncation(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	big := strings.Repeat("a", MaxShellOutputLength+100)
	m := &mockRunner{bashStdout: big, bashStderr: big}
	e, _ := NewShellExecutor(cfg, m, nil)

	res, _ := e.Run(context.Background(), "ls", 0)
	if !strings.Contains(res.Stdout, "output truncated") {
		t.Error("expected stdout truncation")
	}
	if !strings.Contains(res.Stderr, "output truncated") {
		t.Error("expected stderr truncation")
	}
}
