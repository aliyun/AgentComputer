package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/execopts"
)

func localShell(t *testing.T) *ShellExecutor {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, err := NewShellExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestShellRunWithOptions_LocalAppliesCwdAndEnv(t *testing.T) {
	e := localShell(t)
	dir := realDir(t)
	t.Setenv("AGENT_COMPUTER_OPT_INHERITED", "kept")
	res, err := e.RunWithOptions(context.Background(),
		`printf '%s|%s|%s|%s|%s' "$(pwd -P)" "$PWD" "$APP_MODE" "${EMPTY-unset}" "$AGENT_COMPUTER_OPT_INHERITED"`,
		10*time.Second, execopts.Options{WorkingDir: dir, Env: map[string]string{"APP_MODE": "$HOME", "EMPTY": ""}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	// Values are literal ($HOME is not expanded); "" sets an empty variable.
	if want := dir + "|" + dir + "|$HOME||kept"; res.Stdout != want {
		t.Fatalf("stdout = %q, want %q", res.Stdout, want)
	}
	if cwd, _ := os.Getwd(); cwd == dir {
		t.Fatal("the server's own working directory changed")
	}
	if os.Getenv("APP_MODE") != "" {
		t.Fatal("the server's own environment changed")
	}
}

func TestShellRunWithOptions_InterpreterIgnoresRequestPATH(t *testing.T) {
	e := localShell(t)
	res, err := e.RunWithOptions(context.Background(), `printf '%s' "$PATH"`, 10*time.Second,
		execopts.Options{Env: map[string]string{"PATH": "/nonexistent"}})
	// bash is found through the server's PATH; the request PATH reaches only
	// the command itself.
	if err != nil || res.ExitCode != 0 || res.Stdout != "/nonexistent" {
		t.Fatalf("result=%+v err=%v", res, err)
	}
}

func TestShellRunWithOptions_MissingCwdFailsWithoutFallback(t *testing.T) {
	e := localShell(t)
	res, err := e.RunWithOptions(context.Background(), "echo ran", 10*time.Second,
		execopts.Options{WorkingDir: filepath.Join(t.TempDir(), "missing")})
	if err != nil {
		t.Fatalf("a start failure is a result, not an error: %v", err)
	}
	if res.ExitCode == 0 || strings.Contains(res.Stdout, "ran") {
		t.Fatalf("command ran elsewhere or reported success: %+v", res)
	}
}

func TestRunWithOptions_InvalidOptionsAreRejectedBeforeRunning(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	shell := localShell(t)
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	m := &mockRunner{}
	code, err := NewCodeExecutor(cfg, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]execopts.Options{
		"relative cwd": {WorkingDir: "relative"},
		"bad name":     {Env: map[string]string{"1BAD": "x"}},
		"PWD":          {Env: map[string]string{"PWD": "/tmp"}},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := shell.RunWithOptions(context.Background(), "touch "+shellQuote(marker), time.Second, opts)
			var invalid *execopts.InvalidArgumentError
			if res != nil || !errors.As(err, &invalid) {
				t.Fatalf("shell: result=%+v err=%v", res, err)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatal("command ran despite invalid options")
			}
			if res, err := code.RunWithOptions(context.Background(), "python", "print(1)", time.Second, opts); res != nil || !errors.As(err, &invalid) {
				t.Fatalf("code: result=%+v err=%v", res, err)
			}
		})
	}
	// Code reserves the variables its own staging sets; shell does not.
	if _, err := code.RunWithOptions(context.Background(), "python", "print(1)", time.Second,
		execopts.Options{Env: map[string]string{"TMPDIR": "/x"}}); err == nil {
		t.Fatal("code accepted a reserved TMPDIR override")
	}
	if m.lastCode != "" {
		t.Fatal("runner was called despite invalid options")
	}
	if res, err := shell.RunWithOptions(context.Background(), "true", time.Second,
		execopts.Options{Env: map[string]string{"TMPDIR": "/x"}}); err != nil || res.ExitCode != 0 {
		t.Fatalf("shell rejected TMPDIR: %+v %v", res, err)
	}
}

func TestCodeRunWithOptions_LocalUsesCwdAndAbsoluteSource(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, err := NewCodeExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := e.localLangMap["python"]; !ok {
		t.Skip("python3 not installed on this host")
	}
	dir := realDir(t)
	res, err := e.RunWithOptions(context.Background(), "python",
		"import os, sys\nprint(os.path.realpath(os.getcwd()), os.environ['APP_MODE'], os.path.isabs(sys.argv[0]))",
		30*time.Second, execopts.Options{WorkingDir: dir, Env: map[string]string{"APP_MODE": "test"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	if want := dir + " test True\n"; res.Stdout != want {
		t.Fatalf("stdout = %q, want %q", res.Stdout, want)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("source was staged in the user directory: %v", entries)
	}
}

func TestCodeRunWithOptions_LocalGolangKeepsItsCache(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocal
	e, err := NewCodeExecutor(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := e.localLangMap["golang"]; !ok {
		t.Skip("golang not available")
	}
	dir := realDir(t)
	code := "package main\nimport (\"fmt\"; \"os\"; \"path/filepath\")\nfunc main(){ d, _ := os.Getwd(); d, _ = filepath.EvalSymlinks(d); fmt.Print(d, \"|\", os.Getenv(\"APP_MODE\"), \"|\", filepath.IsAbs(os.Getenv(\"GOCACHE\"))) }"
	res, err := e.RunWithOptions(context.Background(), "golang", code, 2*time.Minute,
		execopts.Options{WorkingDir: dir, Env: map[string]string{"APP_MODE": "go"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	if want := dir + "|go|true"; res.Stdout != want {
		t.Fatalf("stdout = %q, want %q", res.Stdout, want)
	}
}

func TestRunWithOptions_DockerForwardsOptions(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeDocker
	m := &mockRunner{}
	shell, err := NewShellExecutor(cfg, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, err := NewCodeExecutor(cfg, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	opts := execopts.Options{WorkingDir: "/workspace", Env: map[string]string{"A": "1"}}
	if _, err := shell.RunWithOptions(context.Background(), "pwd", time.Second, opts); err != nil {
		t.Fatal(err)
	}
	if m.lastOptions.WorkingDir != "/workspace" || m.lastOptions.Env["A"] != "1" {
		t.Fatalf("shell options = %+v", m.lastOptions)
	}
	// The executor hands the runner its own copy, not the caller's map.
	opts.Env["A"] = "changed"
	if m.lastOptions.Env["A"] != "1" {
		t.Fatal("runner shares the caller's env map")
	}
	if _, err := code.RunWithOptions(context.Background(), "python", "print(1)", time.Second, execopts.Options{}); err != nil {
		t.Fatal(err)
	}
	if !m.lastOptions.Empty() {
		t.Fatalf("empty options were not forwarded as empty: %+v", m.lastOptions)
	}
	// The container configuration itself is unchanged by request options.
	if shell.opts.WorkingDir != cfg.DockerExecution.WorkingDir {
		t.Fatal("request options leaked into the container run options")
	}
}
