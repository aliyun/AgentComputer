package executor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
)

func TestNewCodeExecutor_Local(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, err := NewCodeExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	langs := e.SupportedLanguages()
	if len(langs) == 0 {
		t.Error("expected some local languages")
	}
}

func TestNewCodeExecutor_DockerNoRuntimes(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	cfg.DockerExecution.LanguageRuntimes = nil
	if _, err := NewCodeExecutor(cfg, &mockRunner{}, nil); err != nil {
		t.Fatalf("Docker mode must not require declarations: %v", err)
	}
}

func TestNewCodeExecutor_DockerNoRunner(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	if _, err := NewCodeExecutor(cfg, nil, nil); err == nil {
		t.Error("expected error when docker mode without runner")
	}
}

func TestNewCodeExecutor_DockerWithRunner(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	cfg.DockerExecution.AutoPull = true
	m := &mockRunner{}
	e, err := NewCodeExecutor(cfg, m, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := e.LanguageInventory(); got.Status != LanguagesPending || len(got.Languages) != 0 {
		t.Fatalf("expected Docker detection pending, got %+v", got)
	}
	if len(m.ensureCalled) != 0 {
		t.Error("executors must not pull the shared image")
	}
}

func TestExecutorsShareDockerInventoryOnSameRunner(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	runner := &mockRunner{}
	first, err := NewCodeExecutor(cfg, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	var checks [][]string
	runner.inventory = runner.probe(t.Context(), "img", func(ctx context.Context, args []string) (string, string, int, error) {
		checks = append(checks, args)
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("probe has no deadline")
		}
		switch args[0] {
		case "python3":
			return "", "Python 3.12.5", 0, nil
		case "node":
			return "", `agentcomputer-exec: start command: exec: "node": executable file not found in $PATH`, 125, nil
		default:
			return "go version go1.25.1 linux/arm64", "", 0, nil
		}
	})
	if len(checks) != 3 || !slices.Equal(checks[0], []string{"python3", "--version"}) ||
		!slices.Equal(checks[1], []string{"node", "--version"}) || !slices.Equal(checks[2], []string{"go", "version"}) {
		t.Fatalf("unexpected probe commands: %v", checks)
	}
	restored, err := NewCodeExecutor(cfg, runner, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []*CodeExecutor{first, restored} {
		got := code.LanguageDetector().Inventory()
		if got.Status != LanguagesReady || !slices.Equal(got.Names(), []string{"golang", "python"}) || len(got.FailedCommands) != 0 {
			t.Fatalf("unexpected inventory: %+v", got)
		}
		got.Languages[1].RunArgs[0] = "mutated"
		if _, _, _, err := code.runInContainer(t.Context(), "golang", "code", execopts.Options{}); err != nil ||
			runner.lastCommand != "go" || runner.lastFileExt != ".go" || !slices.Equal(runner.lastRunArgs, []string{"run"}) {
			t.Fatalf("run: %s %s %v: %v", runner.lastCommand, runner.lastFileExt, runner.lastRunArgs, err)
		}
	}
	if got := restored.LanguageInventory().Languages[1].RunArgs[0]; got != "run" {
		t.Fatalf("inventory metadata was mutable: %q", got)
	}
}

func TestCodeDescription(t *testing.T) {
	// docker description
	cfgS := config.DefaultConfig()
	cfgS.Mode = config.ExecModeDocker
	es, _ := NewCodeExecutor(cfgS, &mockRunner{}, nil)
	if !strings.Contains(es.Description(), "shared docker computer") || strings.Contains(es.Description(), "max_containers") {
		t.Error("expected single-computer docker description")
	}

	// local description
	cfgL := config.DefaultConfig()
	cfgL.Mode = config.ExecModeLocal
	el, _ := NewCodeExecutor(cfgL, nil, nil)
	if !strings.Contains(el.Description(), "local system") {
		t.Error("expected local description")
	}
}

func TestCodeRun_LocalPython(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, _ := NewCodeExecutor(cfg, nil, nil)

	if _, ok := findLang(e.SupportedLanguages(), "python"); !ok {
		t.Skip("python not available")
	}

	res, err := e.Run(context.Background(), "python", "print('hi from py')", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res.Stdout, "hi from py") {
		t.Errorf("unexpected stdout %q / stderr %q", res.Stdout, res.Stderr)
	}
}

func TestCodeRun_LocalUnsupportedLanguage(t *testing.T) {

	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, _ := NewCodeExecutor(cfg, nil, nil)

	res, err := e.Run(context.Background(), "brainfuck", "++", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 1 || !strings.Contains(res.Stderr, "unsupported language") {
		t.Errorf("expected unsupported language error, got exit=%d stderr=%q", res.ExitCode, res.Stderr)
	}
}

func TestCodeRun_LocalPythonNonZeroExit(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, _ := NewCodeExecutor(cfg, nil, nil)

	if _, ok := findLang(e.SupportedLanguages(), "python"); !ok {
		t.Skip("python not available")
	}

	// exercises the *exec.ExitError branch in runLocally
	res, err := e.Run(context.Background(), "python", "import sys; sys.exit(4)", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 4 {
		t.Errorf("expected exit code 4, got %d (stderr=%q)", res.ExitCode, res.Stderr)
	}
}

func TestCodeRun_TimeoutClamp(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	m := &mockRunner{codeStdout: "ok"}
	e, _ := NewCodeExecutor(cfg, m, nil)

	// timeout above MaxCodeTimeout is clamped internally
	res, err := e.Run(context.Background(), "python", "print(1)", 999*time.Hour)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Stdout != "ok" {
		t.Errorf("unexpected stdout %q", res.Stdout)
	}
}

func TestCodeRun_LocalGolangPrepare(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, _ := NewCodeExecutor(cfg, nil, nil)

	if _, ok := findLang(e.SupportedLanguages(), "golang"); !ok {
		t.Skip("golang not available")
	}

	code := "package main\nimport \"fmt\"\nfunc main(){ fmt.Println(\"go-out\") }"
	res, err := e.Run(context.Background(), "golang", code, 60*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res.Stdout, "go-out") {
		t.Errorf("unexpected stdout %q / stderr %q", res.Stdout, res.Stderr)
	}
}

func TestCodeRun_DockerMock(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	m := &mockRunner{codeStdout: "container-out"}
	e, _ := NewCodeExecutor(cfg, m, nil)

	res, err := e.Run(context.Background(), "python", "print(1)", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Stdout != "container-out" {
		t.Errorf("unexpected stdout %q", res.Stdout)
	}
	if m.lastCode != "print(1)" {
		t.Errorf("runner did not get code, got %q", m.lastCode)
	}
}

func TestCodeRun_DockerUnsupportedLanguage(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	e, _ := NewCodeExecutor(cfg, &mockRunner{}, nil)

	res, _ := e.Run(context.Background(), "cobol", "x", 0)
	if res.ExitCode != 1 || !strings.Contains(res.Stderr, "unsupported language") {
		t.Errorf("expected unsupported language error, got exit=%d stderr=%q", res.ExitCode, res.Stderr)
	}
}

func TestCodeRun_IsolationError(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	m := &mockRunner{codeErr: errors.New("kaboom")}
	e, _ := NewCodeExecutor(cfg, m, nil)

	res, _ := e.Run(context.Background(), "python", "print(1)", 0)
	if res.ExitCode != 1 || !strings.Contains(res.Stderr, "kaboom") {
		t.Errorf("expected error propagated, got exit=%d stderr=%q", res.ExitCode, res.Stderr)
	}
}

func TestCodeRun_DockerTruncation(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	big := strings.Repeat("a", MaxCodeOutputLength+100)
	m := &mockRunner{codeStdout: big, codeStderr: big}
	e, _ := NewCodeExecutor(cfg, m, nil)

	res, _ := e.Run(context.Background(), "python", "x", 0)
	if !strings.Contains(res.Stdout, "output truncated") {
		t.Error("expected stdout truncation")
	}
	if !strings.Contains(res.Stderr, "output truncated") {
		t.Error("expected stderr truncation")
	}
}

func findLang(langs []string, name string) (string, bool) {
	for _, l := range langs {
		if l == name {
			return l, true
		}
	}
	return "", false
}
