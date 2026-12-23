package executor

import (
	"context"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/config"
)

func TestShellRun_LocalStderrTruncation(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, _ := NewShellExecutor(cfg, nil, nil)

	res, err := e.Run(context.Background(), "yes x | head -c 40000 1>&2", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res.Stderr, "output truncated") {
		t.Error("expected stderr truncation marker")
	}
}

func TestCodeRun_LocalStartError(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, _ := NewCodeExecutor(cfg, nil, nil)

	if _, ok := findLang(e.SupportedLanguages(), "python"); !ok {
		t.Skip("python not available")
	}

	// pre-cancelled context -> cmd.Run fails with a non-ExitError
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := e.Run(ctx, "python", "print(1)", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != -1 {
		t.Errorf("expected exit -1 on cancellation, got %d (stderr=%q)", res.ExitCode, res.Stderr)
	}
}

func TestCodeRun_LocalTempFileError(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, _ := NewCodeExecutor(cfg, nil, nil)

	if _, ok := findLang(e.SupportedLanguages(), "python"); !ok {
		t.Skip("python not available")
	}

	// bad TMPDIR makes os.CreateTemp fail inside runLocally
	t.Setenv("TMPDIR", "/no/such/dir/for/agentcomputer")
	res, err := e.Run(context.Background(), "python", "print(1)", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 1 || !strings.Contains(res.Stderr, "failed to create temp file") {
		t.Errorf("expected temp file error, got exit=%d stderr=%q", res.ExitCode, res.Stderr)
	}
}

func TestCodeRun_LocalGolangPrepareError(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, _ := NewCodeExecutor(cfg, nil, nil)

	if _, ok := findLang(e.SupportedLanguages(), "golang"); !ok {
		t.Skip("golang not available")
	}

	// bad TMPDIR makes the golang PrepareCommand (MkdirTemp) fail
	t.Setenv("TMPDIR", "/no/such/dir/for/agentcomputer")
	res, err := e.Run(context.Background(), "golang", "package main\nfunc main(){}", 30*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 1 {
		t.Errorf("expected exit 1 on prepare failure, got %d (stderr=%q)", res.ExitCode, res.Stderr)
	}
}

func TestNewCodeExecutor_NoLocalLanguages(t *testing.T) {
	t.Setenv("PATH", "")
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, err := NewCodeExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(e.SupportedLanguages()) != 0 {
		t.Errorf("expected no languages with empty PATH, got %v", e.SupportedLanguages())
	}
}

func TestNewCodeExecutor_DoesNotReadDeclarations(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	cfg.DockerExecution.AutoPull = true

	cfg.DockerExecution.LanguageRuntimes = map[string]config.LanguageRuntime{
		"ruby": {Enabled: true, Command: "ruby", FileExt: ".rb"},
	}

	m := &mockRunner{}
	e, err := NewCodeExecutor(cfg, m, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := e.LanguageInventory(); got.Status != LanguagesPending || len(got.Languages) != 0 || m.probe == nil {
		t.Fatalf("expected pending detection, got %+v", got)
	}
	res, err := e.Run(context.Background(), "ruby", "puts 1", time.Second)
	if err != nil || res.ExitCode == 0 || !strings.Contains(res.Stderr, "unsupported language") || m.lastCommand != "" {
		t.Fatalf("configured non-product interpreter ran: %+v, err=%v", res, err)
	}
}
