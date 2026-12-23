package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/restricted"
)

// stubConfine installs a shell script standing in for the confine binary. The
// real one is Linux-only and needs bwrap, so these tests check the wiring —
// which branch runs, what confine is handed, how its exit codes surface — rather
// than the isolation itself.
func stubConfine(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "confine")
	// Isolation failures cannot confirm supervised cleanup. Normal script exits,
	// including nonzero ones, must carry the request's completion receipt.
	receipt := `printf '\036agentcomputer-exec:%s:%s\037' "$token" "$code" >&2`
	if strings.Contains(body, "confine: Isolation") {
		receipt = ":"
	}
	script := `#!/bin/sh
_finddir() {
  while [ $# -gt 0 ]; do
    case "$1" in --workdir) printf '%s' "$2"; return;; *) shift;; esac
  done
}
_stub() {
` + body + `
}
dir=$(_finddir "$@")
wrapper=$(cat)
if [ ! -p "$dir/.agentcomputer/control" ] || [ ! -x "$dir/.agentcomputer/supervisor" ]; then
  printf 'confine: IsolationSetupFailed: missing staged supervisor inputs\n' >&2
  exit 125
fi
IFS= read -r request < "$dir/.agentcomputer/control" || exit 125
token=${request#*'"token":"'}
token=${token%%'"'*}
# Shell runs stage a script; code runs exec the interpreter with no stdin.
input="$dir/.agentcomputer/input.sh"
[ -f "$input" ] || input=/dev/null
(cd "$dir" && _stub "$@" < "$input")
code=$?
` + receipt + `
exit "$code"
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write confine stub: %v", err)
	}
	return path
}

func restrictedCfg(t *testing.T, stubBody string) (*config.Config, *restricted.Runner) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocalRestricted
	cfg.RestrictedExecution.BinaryPath = stubConfine(t, stubBody)
	cfg.RestrictedExecution.Network = "unshare"
	cfg.RestrictedExecution.ReadonlyPaths = nil
	cfg.RestrictedExecution.WritablePaths = nil

	runner, err := restricted.NewRunner(cfg.RestrictedExecution)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return cfg, runner
}

// A missing isolation runner must never silently fall back to host execution.
func TestNewShellExecutor_LocalRestrictedRefusesAMissingRunner(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocalRestricted

	if _, err := NewShellExecutor(cfg, nil, nil); err == nil {
		t.Fatal("expected an error rather than a silent fallback to local execution")
	}
}

func TestNewCodeExecutor_LocalRestrictedRefusesAMissingRunner(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Mode = config.ExecModeLocalRestricted

	if _, err := NewCodeExecutor(cfg, nil, nil); err == nil {
		t.Fatal("expected an error rather than a silent fallback to local execution")
	}
}

func TestShellExecutor_RestrictedTakesPrecedenceOverLocal(t *testing.T) {
	// The stub ignores the script and prints a marker, so a result carrying the
	// marker proves the command went through confine and not through bash.
	cfg, runner := restrictedCfg(t, "cat > /dev/null; echo VIA_CONFINE\n")

	e, err := NewShellExecutor(cfg, nil, runner)
	if err != nil {
		t.Fatalf("NewShellExecutor: %v", err)
	}
	if !e.IsRestricted() {
		t.Fatal("expected a restricted executor")
	}
	if e.IsDocker() {
		t.Error("restricted mode must not report itself as container-isolated")
	}

	res, err := e.Run(context.Background(), "echo VIA_BASH", 5*time.Second)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.TrimSpace(res.Stdout) != "VIA_CONFINE" {
		t.Errorf("Stdout = %q, want the command to have gone through confine", res.Stdout)
	}
}

func TestShellExecutor_RestrictedPassesTheCommandAndTimeout(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report")
	cfg, runner := restrictedCfg(t, `
printf 'args=%s\nwrapper=%s\nscript=%s\nrequest=%s\n' "$*" "$wrapper" "$(cat)" "$request" > `+shellQuote(report)+`
`)

	e, err := NewShellExecutor(cfg, nil, runner)
	if err != nil {
		t.Fatalf("NewShellExecutor: %v", err)
	}
	const timeout = 45 * time.Second
	start := time.Now()
	res, err := e.Run(context.Background(), "cat /etc/shadow", timeout)
	end := time.Now()
	if err != nil || res == nil || res.ExitCode != 0 {
		t.Fatalf("Run: result=%+v error=%v", res, err)
	}

	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read stub report: %v", err)
	}
	got := string(raw)
	for _, want := range []string{
		"--network unshare",
		"\nscript=cat /etc/shadow\n",
		"\nwrapper=exec ./.agentcomputer/supervisor " + execsupervisor.Argument + " < ./.agentcomputer/control\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("stub report missing %q; got:\n%s", want, got)
		}
	}
	_, payload, ok := strings.Cut(got, "\nrequest=")
	if !ok {
		t.Fatalf("stub did not record a FIFO request: %s", got)
	}
	var request execsupervisor.Request
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		t.Fatalf("decode supervisor request: %v", err)
	}
	if request.Deadline.Before(start.Add(timeout)) || request.Deadline.After(end.Add(timeout)) {
		t.Errorf("supervisor deadline = %v, want between %v and %v", request.Deadline, start.Add(timeout), end.Add(timeout))
	}
	if len(request.Args) != 2 || request.Args[0] != "/bin/sh" || request.Args[1] != filepath.Join(workdirArg(got), ".agentcomputer", "input.sh") {
		t.Errorf("supervisor args = %q, want the staged script by absolute path", request.Args)
	}
	if request.Token == "" {
		t.Error("supervisor request is missing its completion token")
	}
	args := strings.SplitN(got, "\n", 2)[0]
	if strings.Contains(args, "--timeout") {
		t.Errorf("confine must not own the command deadline: %s", args)
	}
	if strings.Contains(args, "/etc/shadow") || (request.Token != "" && strings.Contains(args, request.Token)) {
		t.Error("the command or completion token leaked into confine's argv")
	}
}

func TestShellExecutor_RestrictedSurfacesTheScriptExitCode(t *testing.T) {
	cfg, runner := restrictedCfg(t, "cat > /dev/null; echo nope >&2; exit 7\n")

	e, err := NewShellExecutor(cfg, nil, runner)
	if err != nil {
		t.Fatalf("NewShellExecutor: %v", err)
	}
	res, err := e.Run(context.Background(), "exit 7", 5*time.Second)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != 7 {
		t.Errorf("ExitCode = %d, want 7", res.ExitCode)
	}
	if res.Stdout != "" || res.Stderr != "nope\n" {
		t.Errorf("streams = %q, %q, want only the command's stderr without a completion receipt", res.Stdout, res.Stderr)
	}
}

// An isolation environment that could not start is reported as a failed run with the reason
// attached, the same shape the container path uses for a runner error.
func TestShellExecutor_RestrictedReportsAnIsolationFailure(t *testing.T) {
	cfg, runner := restrictedCfg(t,
		"cat > /dev/null; echo 'confine: IsolationUnavailable: bwrap not found' >&2; exit 125\n")

	e, err := NewShellExecutor(cfg, nil, runner)
	if err != nil {
		t.Fatalf("NewShellExecutor: %v", err)
	}
	res, err := e.Run(context.Background(), "true", 5*time.Second)
	if err != nil {
		t.Fatalf("Run should report the failure in the result, not as an error: %v", err)
	}
	if res.ExitCode != 1 {
		t.Errorf("ExitCode = %d, want 1", res.ExitCode)
	}
	if !strings.Contains(res.Stderr, "IsolationUnavailable") {
		t.Errorf("Stderr = %q, want the isolation failure reason", res.Stderr)
	}
}

func TestCodeExecutor_RestrictedStagesTheSourceFile(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report")
	// Recover the working directory from argv so the staged source can be read
	// back, confirming the code arrives as a file rather than inside argv.
	cfg, runner := restrictedCfg(t, `
case "$request" in *'"args":["python3","--version"]'*) printf 'Python 3.12.1\n'; return;; esac
printf 'args=%s\nsource=%s\nrequest=%s' "$*" "$(cat "$dir"/code.py)" "$request" > `+report+`
`)

	e, err := NewCodeExecutor(cfg, nil, runner)
	if err != nil {
		t.Fatalf("NewCodeExecutor: %v", err)
	}
	if got := e.LanguageInventory().Names(); len(got) != 1 || got[0] != "python" {
		t.Fatalf("restricted runner detection = %v", got)
	}

	work := t.TempDir()
	res, err := e.RunWithOptions(context.Background(), "python", "print(1 + 1)", 5*time.Second,
		execopts.Options{WorkingDir: work, Env: map[string]string{"APP_MODE": "test"}})
	if err != nil || res == nil || res.ExitCode != 0 {
		t.Fatalf("Run: result=%+v error=%v", res, err)
	}
	if res.Stdout != "" || res.Stderr != "" {
		t.Errorf("staging-only stub produced unexpected output: stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}

	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read stub report: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, "\nsource=print(1 + 1)\n") {
		t.Errorf("source not staged; got:\n%s", got)
	}
	_, payload, _ := strings.Cut(got, "\nrequest=")
	var request execsupervisor.Request
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		t.Fatalf("decode supervisor request: %v", err)
	}
	runDir := workdirArg(got)
	want := []string{"python3", filepath.Join(runDir, "code.py")}
	if strings.Join(request.Args, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("supervisor args = %q, want %q", request.Args, want)
	}
	if request.WorkingDir != work || len(request.Env) != 1 || request.Env[0] != "APP_MODE=test" {
		t.Errorf("options not forwarded: dir=%q env=%q", request.WorkingDir, request.Env)
	}
	if strings.Contains(strings.SplitN(got, "\n", 2)[0], work) || runDir == work {
		t.Error("the requested working directory must not become confine's --workdir")
	}
}

// workdirArg extracts confine's --workdir from a stub report's args line.
func workdirArg(report string) string {
	fields := strings.Fields(strings.SplitN(report, "\n", 2)[0])
	for i, f := range fields {
		if f == "--workdir" && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

func TestCodeExecutor_RestrictedRejectsAnUnsupportedLanguage(t *testing.T) {
	cfg, runner := restrictedCfg(t, "cat > /dev/null\n")

	e, err := NewCodeExecutor(cfg, nil, runner)
	if err != nil {
		t.Fatalf("NewCodeExecutor: %v", err)
	}
	res, err := e.Run(context.Background(), "brainfuck", "+++.", 5*time.Second)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode == 0 {
		t.Error("expected a nonzero exit code for an unsupported language")
	}
	if !strings.Contains(res.Stderr, "unsupported language") {
		t.Errorf("Stderr = %q, want it to name the problem", res.Stderr)
	}
}

func TestRestrictedExecutorsPreserveFailureOutput(t *testing.T) {
	for _, executor := range []struct {
		name       string
		limit      int
		diagnostic string
	}{
		{"shell", MaxShellOutputLength, "Failed to execute command in confine isolation: "},
		{"code", MaxCodeOutputLength, "Failed to execute test code: "},
	} {
		t.Run(executor.name, func(t *testing.T) {
			for _, failure := range []struct {
				name     string
				exitCode int
				stderr   string
				err      string
			}{
				{"timeout", 124, "confine: IsolationTimeout: exceeded 3s\n", "confine timeout: IsolationTimeout: exceeded 3s: execution timeout: context deadline exceeded"},
				{"isolation failure", 1, "confine: IsolationUnavailable: bwrap not found\n", "confine isolation failure (exit 125): IsolationUnavailable: bwrap not found"},
				// The fake ignores control-pipe closure and is force-killed, so it
				// cannot emit the real supervisor's cleanup confirmation.
				{"caller cancellation", -1, "", "context canceled\nexecution supervisor did not confirm request cleanup"},
			} {
				t.Run(failure.name, func(t *testing.T) {
					for _, large := range []bool{false, true} {
						t.Run(fmt.Sprint("large=", large), func(t *testing.T) {
							stdout, stderr := "started\n", "before failure\n"
							diagnostic := executor.diagnostic + failure.err + "\n"
							if failure.name == "timeout" {
								diagnostic = "Execution timed out after 3s (exit_code=124). Partial output and side effects may remain; inspect them before retrying.\n" + diagnostic
							}
							wantStdout, wantStderr := stdout, diagnostic+stderr+failure.stderr
							if large {
								// Exercise multi-byte output at each limit, including stderr
								// after the executor prepends its diagnostic.
								payload := strings.Repeat("中", executor.limit/3+1)
								wantStdout = stdout + strings.Repeat("中", (executor.limit-len(stdout))/3) + "\n... (output truncated)"
								wantStderr = diagnostic + stderr + strings.Repeat("中", (executor.limit-len(diagnostic+stderr))/3) + "\n... (output truncated)"
								stdout += payload
								stderr += payload + "\n"
							}
							body := "cat >/dev/null\nprintf '%s' " + shellQuote(stdout) + "\nprintf '%s' " + shellQuote(stderr+failure.stderr) + " >&2\n"
							ready := filepath.Join(t.TempDir(), "ready")
							switch failure.name {
							case "timeout":
								body += "exit 124\n"
							case "isolation failure":
								body += "exit 125\n"
							case "caller cancellation":
								// Cancellation must happen after the child writes both streams,
								// not before exec or after an arbitrary sleep in the test.
								body += "printf ready > " + shellQuote(ready) + "\nexec sleep 30\n"
							}
							_, runner := restrictedCfg(t, body)
							shell := &ShellExecutor{restricted: runner}
							code := &CodeExecutor{restricted: runner, localLangMap: map[string]LocalLanguageSpec{
								"test": {Command: "sh", FileExt: ".sh"},
							}}
							ctx, cancel := context.WithCancel(context.Background())
							defer cancel()
							type outcome struct {
								result *ExecResult
								err    error
							}
							done := make(chan outcome, 1)
							go func() {
								var res *ExecResult
								var err error
								if executor.name == "shell" {
									res, err = shell.Run(ctx, "ignored", 3*time.Second)
								} else {
									res, err = code.Run(ctx, "test", "ignored", 3*time.Second)
								}
								done <- outcome{res, err}
							}()
							if failure.name == "caller cancellation" {
								waitForFile(t, ready)
								cancel()
							}
							select {
							case got := <-done:
								if got.err != nil || got.result == nil {
									t.Fatalf("result=%+v error=%v", got.result, got.err)
								}
								res := got.result
								if res.ExitCode != failure.exitCode {
									t.Errorf("ExitCode = %d, want %d", res.ExitCode, failure.exitCode)
								}
								if res.Stdout != wantStdout {
									t.Errorf("stdout was lost or incorrectly truncated: got %d bytes, want %d", len(res.Stdout), len(wantStdout))
								}
								if res.Stderr != wantStderr {
									t.Errorf("stderr or diagnostic was lost or incorrectly truncated: got %d bytes, want %d", len(res.Stderr), len(wantStderr))
								}
								if !utf8.ValidString(res.Stdout) || !utf8.ValidString(res.Stderr) {
									t.Error("failure output contains invalid UTF-8")
								}
							case <-time.After(5 * time.Second):
								t.Fatal("restricted execution did not return promptly")
							}
						})
					}
				})
			}
		})
	}
}

// The description is the agent's only notice of what the isolation policy forbids;
// without it the agent rediscovers each restriction by trial and error.
func TestCodeExecutor_RestrictedDescriptionStatesTheRestrictions(t *testing.T) {
	cfg, runner := restrictedCfg(t, "cat > /dev/null\n")

	e, err := NewCodeExecutor(cfg, nil, runner)
	if err != nil {
		t.Fatalf("NewCodeExecutor: %v", err)
	}
	desc := e.Description()
	for _, want := range []string{"No network access", "/etc does not exist", "read-only"} {
		if !strings.Contains(desc, want) {
			t.Errorf("Description() missing %q", want)
		}
	}
}

func TestRestrictedInventoryUsesOnlyTheIsolation(t *testing.T) {
	hostBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(hostBin, "python3"), []byte("#!/bin/sh\nprintf 'Python 3.12.1\\n'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", hostBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg, runner := restrictedCfg(t, `
case "$request" in
  *'"args":["node","--version"]'*) printf 'v20.10.0\n'; return;;
  *'"args":["python3","--version"]'*) command=python3;;
  *'"args":["go","version"]'*) command=go;;
  *) printf 'unexpected request\n' >&2; return 1;;
esac
printf 'agentcomputer-exec: start command: exec: "%s": executable file not found in $PATH\n' "$command" >&2
return 125
`)
	code, err := NewCodeExecutor(cfg, nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	got := code.LanguageInventory()
	if got.Status != LanguagesReady || len(got.Languages) != 1 || got.Languages[0].Name != "javascript" ||
		got.Languages[0].Source != config.ExecModeLocalRestricted || len(got.FailedCommands) != 0 {
		t.Fatalf("restricted inventory included a host-only interpreter or mislabeled its result: %+v", got)
	}
	res, err := code.Run(t.Context(), "python", "pass", time.Second)
	if err != nil || res.ExitCode == 0 || !strings.Contains(res.Stderr, "not available in local-restricted") {
		t.Fatalf("host-only interpreter dispatch: %+v, %v", res, err)
	}
}
