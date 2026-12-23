//go:build linux

package execsupervisor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const helperVariable = "AGENT_COMPUTER_EXECSUPERVISOR_TEST_HELPER"

// This entry point deliberately runs Main in a separate process: subreaper
// state, child ownership, and stdin EOF must never belong to the test runner.
func TestExecSupervisorHelper(t *testing.T) {
	if os.Getenv(helperVariable) != "1" {
		return
	}
	for index, arg := range os.Args {
		if arg == "--" && index+1 < len(os.Args) {
			args := os.Args[index+1:]
			if args[0] == "supervisor" {
				os.Exit(Main())
			}
			if err := helperWorker(args); err != nil {
				fmt.Fprintln(os.Stderr, "test worker:", err)
				os.Exit(111)
			}
			os.Exit(0)
		}
	}
	os.Exit(112)
}

func helperArgs(args ...string) []string {
	return append([]string{os.Args[0], "-test.run=^TestExecSupervisorHelper$", "--"}, args...)
}

func helperWorker(args []string) error {
	switch args[0] {
	case "stdin":
		if syscall.Getpgrp() != os.Getpid() {
			return errors.New("command does not have its own process group")
		}
		data, err := io.ReadAll(os.Stdin)
		if err != nil || len(data) != 0 {
			return fmt.Errorf("command stdin is not /dev/null: %q, %v", data, err)
		}
		fmt.Fprint(os.Stdout, "stdout-only")
		fmt.Fprint(os.Stderr, "stderr-only")
	case "wait":
		if err := writeReadyFile(args[1], []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			return err
		}
		workerWait()
	case "files":
		content, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		record := fileRecord{args[1], os.Getenv("TMPDIR"), os.Getenv("GOTMPDIR"), os.Getenv("GOCACHE"), string(content), os.Getenv("AGENT_COMPUTER_EXEC_INHERITED"), os.Getenv("AGENT_COMPUTER_EXEC_EXTRA")}
		// Check that all three writable locations really belong to the request.
		for _, dir := range []string{record.Tmp, record.GoTmp, record.Cache} {
			if err := os.WriteFile(filepath.Join(dir, "worker-output"), []byte("generated"), 0600); err != nil {
				return err
			}
		}
		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if err := writeReadyFile(args[2], data, 0600); err != nil {
			return err
		}
		if args[3] == "wait" {
			workerWait()
		}
		code, err := strconv.Atoi(args[3])
		if err != nil {
			return err
		}
		os.Exit(code)
	case "tree", "middle", "detached", "leaf":
		// args: role, PID log, leaf-ready, root-ready, hold|exit, output|quiet
		if err := recordPID(args[1]); err != nil {
			return err
		}
		if args[0] == "leaf" {
			if err := writeReadyFile(args[2], []byte("ready"), 0600); err != nil {
				return err
			}
			if len(args) > 6 {
				return waitForRelease(args[6])
			}
			workerWait()
		}
		childArgs := append([]string(nil), args...)
		switch args[0] {
		case "tree":
			childArgs[0] = "middle"
		case "middle":
			childArgs[0] = "detached"
		case "detached":
			childArgs[0] = "leaf"
		}
		command := helperArgs(childArgs...)
		cmd := exec.Command(command[0], command[1:]...)
		if args[0] == "tree" || args[0] == "middle" {
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		}
		if args[5] == "output" {
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		if args[0] == "middle" {
			// Exit without waiting: the detached process is a double-fork orphan.
			return nil
		}
		if args[0] == "tree" {
			if err := cmd.Wait(); err != nil {
				return err
			}
			limit := time.Now().Add(8 * time.Second)
			for {
				if _, err := os.Stat(args[2]); err == nil {
					break
				}
				if time.Now().After(limit) {
					return errors.New("leaf never became ready")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if err := writeReadyFile(args[3], []byte("ready"), 0600); err != nil {
				return err
			}
			if args[4] == "exit" {
				return nil
			}
		}
		if len(args) > 6 {
			return waitForRelease(args[6])
		}
		workerWait()
	case "exit":
		return nil
	case "zombies":
		count := 8
		if len(args) > 2 {
			var err error
			count, err = strconv.Atoi(args[2])
			if err != nil {
				return err
			}
		}
		var pids []string
		for index := 0; index < count; index++ {
			command := helperArgs("exit")
			cmd := exec.Command(command[0], command[1:]...)
			if err := cmd.Start(); err != nil {
				return err
			}
			pid := strconv.Itoa(cmd.Process.Pid)
			pids = append(pids, pid)
			limit := time.Now().Add(8 * time.Second)
			for {
				var info unix.Siginfo
				if err := unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT|unix.WNOHANG, nil); err != nil {
					return err
				}
				if info.Signo != 0 {
					break
				}
				if time.Now().After(limit) {
					return errors.New("child did not become a zombie")
				}
				time.Sleep(5 * time.Millisecond)
			}
			// Do not Wait: the supervisor must reap these zombies after our
			// exit without reporting a spurious background lifetime.
		}
		return writeReadyFile(args[1], []byte(strings.Join(pids, "\n")), 0600)
	default:
		return fmt.Errorf("unknown worker %q", args[0])
	}
	return nil
}

// Publish readiness only after all bytes are written. The parent's existence
// check must never observe a partially written PID or JSON record.
func writeReadyFile(path string, data []byte, mode os.FileMode) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".ready-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := file.Chmod(mode); err != nil {
		return errors.Join(err, file.Close())
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func workerWait() {
	for {
		time.Sleep(time.Hour)
	}
}

func waitForRelease(path string) error {
	limit := time.Now().Add(8 * time.Second)
	for time.Now().Before(limit) {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return errors.New("worker was not released")
}

func recordPID(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(file, os.Getpid())
	return errors.Join(writeErr, file.Close())
}

type runningSupervisor struct {
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	stdout, stderr bytes.Buffer
	output         *Output
	done           chan struct{}
	err            error
}

func startSupervisor(t *testing.T, request *Request) *runningSupervisor {
	t.Helper()
	args := helperArgs("supervisor")
	proc := &runningSupervisor{cmd: exec.Command(args[0], args[1:]...), done: make(chan struct{})}
	proc.cmd.Env = append(os.Environ(), helperVariable+"=1", "GORACE=atexit_sleep_ms=0")
	token := ""
	if request != nil {
		token = request.Token
	}
	proc.output = NewOutput(token)
	proc.cmd.Stdout = io.MultiWriter(&proc.stdout, proc.output.Stdout)
	proc.cmd.Stderr = io.MultiWriter(&proc.stderr, proc.output.Stderr)
	// A leaking descendant holding output must fail, not hang the test suite.
	proc.cmd.WaitDelay = cleanupTimeout + time.Second
	var err error
	proc.stdin, err = proc.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		proc.err = proc.cmd.Wait()
		close(proc.done)
	}()
	t.Cleanup(func() {
		_ = proc.stdin.Close()
		select {
		case <-proc.done:
		case <-time.After(cleanupTimeout + 2*time.Second):
			_ = proc.cmd.Process.Kill()
			select {
			case <-proc.done:
			case <-time.After(5 * time.Second):
				t.Error("helper did not terminate")
			}
		}
	})
	if request != nil {
		data, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		proc.write(t, string(data)+"\n")
	}
	return proc
}

func (proc *runningSupervisor) write(t *testing.T, text string) {
	t.Helper()
	if _, err := io.WriteString(proc.stdin, text); err != nil {
		t.Fatal(err)
	}
}

func (proc *runningSupervisor) expect(t *testing.T, code int) {
	t.Helper()
	select {
	case <-proc.done:
	case <-time.After(12 * time.Second):
		t.Fatal("supervisor did not return within test deadline")
	}
	actual := 0
	if proc.err != nil {
		var exit *exec.ExitError
		if !errors.As(proc.err, &exit) {
			t.Fatalf("wait failed: %v; stderr=%q", proc.err, proc.stderr.String())
		}
		actual = exit.ExitCode()
	}
	if actual != code {
		t.Fatalf("exit=%d, want %d; stdout=%q stderr=%q", actual, code, proc.stdout.String(), proc.stderr.String())
	}
}

func (proc *runningSupervisor) background(t *testing.T, code int) {
	t.Helper()
	select {
	case actual := <-proc.output.Background:
		if actual != code {
			t.Fatalf("background exit=%d, want %d", actual, code)
		}
	case <-proc.done:
		t.Fatalf("supervisor exited instead of retaining descendants: %v; stderr=%q", proc.err, proc.stderr.String())
	case <-time.After(8 * time.Second):
		t.Fatal("supervisor did not announce background lifetime")
	}
}

func (proc *runningSupervisor) ready(t *testing.T, path string) {
	t.Helper()
	limit := time.NewTimer(8 * time.Second)
	defer limit.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-proc.done:
			t.Fatalf("helper exited before ready: %v; stderr=%q", proc.err, proc.stderr.String())
		case <-limit.C:
			t.Fatalf("helper not ready: %s", path)
		case <-ticker.C:
		}
	}
}

func TestMainExitCodesAndStreams(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		code int
	}{
		{"normal and devnull stdin", helperArgs("stdin"), 0},
		{"nonzero", []string{"/bin/sh", "-c", "exit 23"}, 23},
		{"signal", []string{"/bin/sh", "-c", "kill -TERM $$"}, 143},
		{"start error", []string{"/agentcomputer-exec-command-does-not-exist"}, internalError},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := validRequest()
			r.Args = test.args
			proc := startSupervisor(t, &r)
			proc.expect(t, test.code)
			if test.code == internalError && !strings.HasPrefix(proc.stderr.String(), "agentcomputer-exec:") {
				t.Fatalf("missing error prefix: %q", proc.stderr.String())
			}
			if test.code == 0 && (proc.stdout.String() != "stdout-only" || proc.stderr.String() != "stderr-only") {
				t.Fatalf("streams mixed: stdout=%q stderr=%q", proc.stdout.String(), proc.stderr.String())
			}
		})
	}
}

func TestMainCancellation(t *testing.T) {
	for _, method := range []string{"EOF", "byte", "buffered byte", "deadline", "expired deadline"} {
		t.Run(method, func(t *testing.T) {
			r := validRequest()
			pidfile := filepath.Join(t.TempDir(), "pid")
			r.Args = helperArgs("wait", pidfile)
			if method == "expired deadline" {
				r.Deadline = time.Now().Add(-time.Second)
			}
			if method == "deadline" {
				r.Deadline = time.Now().Add(time.Second)
			}
			var proc *runningSupervisor
			if method == "buffered byte" {
				proc = startSupervisor(t, nil)
				data, err := json.Marshal(r)
				if err != nil {
					t.Fatal(err)
				}
				proc.write(t, string(data)+"\nx")
			} else {
				proc = startSupervisor(t, &r)
			}
			if method == "EOF" || method == "byte" {
				proc.ready(t, pidfile)
				if method == "EOF" {
					_ = proc.stdin.Close()
				} else {
					proc.write(t, "x")
				}
			}
			proc.expect(t, canceledExit)
			if data, err := os.ReadFile(pidfile); err == nil {
				assertPIDsGone(t, data)
			}
		})
	}
}

func TestMainAppliesWorkingDirAndEnvironmentToCommandOnly(t *testing.T) {
	work := t.TempDir()
	for _, mode := range []string{EnvInherit, EnvReplace} {
		t.Run(mode, func(t *testing.T) {
			r := validRequest()
			r.Args = []string{"/bin/sh", "-c", `printf '%s|%s|%s|%s' "$(pwd -P)" "$PWD" "$AGENT_COMPUTER_CWD_TEST" "${HOME-unset}"`}
			r.Env, r.EnvMode, r.WorkingDir = []string{"AGENT_COMPUTER_CWD_TEST=value"}, mode, work
			proc := startSupervisor(t, &r)
			proc.expect(t, 0)
			home := os.Getenv("HOME")
			resolved, err := filepath.EvalSymlinks(work)
			if err != nil {
				t.Fatal(err)
			}
			pwd := work
			if mode == EnvReplace {
				// Replace is complete: HOME is not inherited and the shell derives
				// PWD from the real directory itself.
				home, pwd = "unset", resolved
			}
			if want := resolved + "|" + pwd + "|value|" + home; proc.stdout.String() != want {
				t.Fatalf("stdout = %q, want %q", proc.stdout.String(), want)
			}
			if _, err := os.Stat(work); err != nil {
				t.Fatalf("working dir removed: %v", err)
			}
		})
	}
	// A missing directory fails the start; it never falls back to another one.
	r := validRequest()
	r.Args, r.WorkingDir = []string{"/bin/pwd"}, filepath.Join(work, "missing")
	proc := startSupervisor(t, &r)
	proc.expect(t, internalError)
	if proc.stdout.Len() != 0 || !strings.Contains(proc.stderr.String(), "start command") {
		t.Fatalf("streams = %q, %q", proc.stdout.String(), proc.stderr.String())
	}
}

func TestMainRequestErrors(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
		close bool
	}{
		{"empty EOF", "", true},
		{"missing newline", `{"args":["true"]}`, true},
		{"invalid JSON", "invalid\n", false},
		{"missing deadline", "{\"args\":[\"true\"]}\n", false},
		{"invalid deadline", "{\"args\":[\"true\"],\"deadline\":\"invalid\"}\n", false},
		{"no initial data", "", false},
		{"partial initial data", "{", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			proc := startSupervisor(t, nil)
			if test.input != "" {
				proc.write(t, test.input)
			}
			if test.close {
				_ = proc.stdin.Close()
			}
			proc.expect(t, internalError)
			if !strings.HasPrefix(proc.stderr.String(), "agentcomputer-exec:") || proc.stdout.Len() != 0 {
				t.Fatalf("invalid error streams: %q, %q", proc.stdout.String(), proc.stderr.String())
			}
			if strings.Contains(test.name, "initial data") {
				if elapsed := time.Since(start); elapsed < requestTimeout || elapsed > requestTimeout+4*time.Second {
					t.Fatalf("initial request timeout took %s", elapsed)
				}
			}
		})
	}
}

func TestMainCleansBackgroundTrees(t *testing.T) {
	for _, output := range []string{"output", "quiet"} {
		for _, end := range []string{"exit then EOF", "natural", "EOF", "deadline"} {
			t.Run(output+"/"+end, func(t *testing.T) {
				dir := t.TempDir()
				pidlog := filepath.Join(dir, "pids")
				ready := filepath.Join(dir, "root-ready")
				release := filepath.Join(dir, "release")
				mode := "hold"
				if end == "exit then EOF" || end == "natural" {
					mode = "exit"
				}
				r := validRequest()
				r.Token = outputToken
				r.Args = helperArgs("tree", pidlog, filepath.Join(dir, "leaf-ready"), ready, mode, output)
				if end == "natural" {
					r.Args = append(r.Args, release)
				}
				if end == "deadline" {
					r.Deadline = time.Now().Add(2 * time.Second)
				}
				proc := startSupervisor(t, &r)
				proc.ready(t, ready)
				code := canceledExit
				if mode == "exit" {
					code = 0
					proc.background(t, code)
				}
				if end == "EOF" || end == "exit then EOF" {
					_ = proc.stdin.Close()
				}
				if end == "natural" {
					if err := os.WriteFile(release, nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				proc.expect(t, code)
				if _, _, confirmed := proc.output.Finish(code); !confirmed {
					t.Fatalf("missing final cleanup receipt: %q", proc.stderr.String())
				}
				data, err := os.ReadFile(pidlog)
				if err != nil {
					t.Fatal(err)
				}
				if len(strings.Fields(string(data))) != 4 {
					t.Fatalf("incomplete process tree: %q", data)
				}
				assertPIDsGone(t, data)
			})
		}
	}
}

func assertPIDsGone(t *testing.T, data []byte) {
	t.Helper()
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 1 {
			t.Fatalf("invalid recorded PID: %q", field)
		}
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("process %d remains alive or zombie: %v", pid, err)
		}
	}
}

type fileRecord struct {
	Path, Tmp, GoTmp, Cache, Content, Inherited, Extra string
}

func readFileRecord(t *testing.T, path string) fileRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record fileRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestMainConcurrentFilesIsolation(t *testing.T) {
	t.Setenv("AGENT_COMPUTER_EXEC_INHERITED", "parent")
	dir := t.TempDir()
	var processes []*runningSupervisor
	var records []fileRecord
	for index := 0; index < 2; index++ {
		recordPath := filepath.Join(dir, strconv.Itoa(index))
		r := validRequest()
		r.Args = helperArgs("files", fileArgument+"main.go", recordPath, "wait")
		r.Files = map[string]string{"main.go": fmt.Sprintf("source-%d", index)}
		r.Env = []string{"TMPDIR=/not-used", "GOTMPDIR=/not-used", "GOCACHE=/not-used", "AGENT_COMPUTER_EXEC_EXTRA=request"}
		proc := startSupervisor(t, &r)
		proc.ready(t, recordPath)
		record := readFileRecord(t, recordPath)
		if record.Content != r.Files["main.go"] || record.Inherited != "parent" || record.Extra != "request" || record.Tmp != record.GoTmp || filepath.Dir(record.Path) != record.Tmp || !strings.HasPrefix(record.Cache, record.Tmp+"/") {
			t.Fatalf("incorrect file execution: %#v", record)
		}
		processes = append(processes, proc)
		records = append(records, record)
	}
	if records[0].Tmp == records[1].Tmp {
		t.Fatal("concurrent requests share workspace")
	}
	_ = processes[0].stdin.Close()
	processes[0].expect(t, canceledExit)
	if _, err := os.Stat(records[0].Tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first workspace remains: %v", err)
	}
	// The other supervisor and its workspace must remain untouched.
	select {
	case <-processes[1].done:
		t.Fatal("canceling one request killed the other supervisor")
	default:
	}
	if data, err := os.ReadFile(records[1].Path); err != nil || string(data) != "source-1" {
		t.Fatalf("other request's file changed: %q, %v", data, err)
	}
	processes[1].write(t, "cancel")
	processes[1].expect(t, canceledExit)
	if _, err := os.Stat(records[1].Tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second workspace remains: %v", err)
	}
}

func TestMainRemovesFilesAfterExit(t *testing.T) {
	for _, code := range []int{0, 29, canceledExit} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			recordPath := filepath.Join(t.TempDir(), "record")
			r := validRequest()
			action := strconv.Itoa(code)
			if code == canceledExit {
				action = "wait"
				r.Deadline = time.Now().Add(time.Second)
			}
			r.Args = helperArgs("files", fileArgument+"source.py", recordPath, action)
			r.Files = map[string]string{"source.py": "test source"}
			proc := startSupervisor(t, &r)
			proc.expect(t, code)
			record := readFileRecord(t, recordPath)
			if _, err := os.Stat(record.Tmp); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("request directory survived exit: %s, %v", record.Tmp, err)
			}
		})
	}
}

func TestMainCompletionReceiptFollowsCleanup(t *testing.T) {
	for _, code := range []int{0, 125, canceledExit} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			recordPath := filepath.Join(t.TempDir(), "record")
			r := validRequest()
			r.Token = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
			action := strconv.Itoa(code)
			if code == canceledExit {
				action = "wait"
				r.Deadline = time.Now().Add(time.Second)
			}
			r.Args = helperArgs("files", fileArgument+"source.py", recordPath, action)
			r.Files = map[string]string{"source.py": "test source"}
			proc := startSupervisor(t, &r)
			proc.expect(t, code)
			if proc.stdout.Len() != 0 || proc.stderr.String() != Completion(r.Token, code) {
				t.Fatalf("missing or incorrect foreground receipt: %q, %q", proc.stdout.String(), proc.stderr.String())
			}
			record := readFileRecord(t, recordPath)
			if _, err := os.Stat(record.Tmp); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("completion acknowledged before cleanup: %s, %v", record.Tmp, err)
			}
		})
	}
}

func TestMainShellBackgroundCleanup(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	pathfile := filepath.Join(dir, "path")
	r := validRequest()
	r.Token = outputToken
	r.Args = []string{"/bin/sh", "-c", `sleep 60 & printf '%s\n' "$!" > "$PIDFILE"; printf '%s\n' "$!"; printf 'foreground stderr' >&2; printf '%s' "$TMPDIR" > "$PATHFILE"; exit 17`}
	r.Files = map[string]string{"source": "test source"}
	r.Env = []string{"PIDFILE=" + pidfile, "PATHFILE=" + pathfile}
	proc := startSupervisor(t, &r)
	proc.background(t, 17)
	data, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	if stdout, stderr := proc.output.Snapshot(); stdout != string(data) || stderr != "foreground stderr" {
		t.Fatalf("foreground output lost at handoff: %q, %q", stdout, stderr)
	}
	assertPIDsAlive(t, data)
	path, err := os.ReadFile(pathfile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(path), "/tmp/agentcomputer-exec-") {
		t.Fatalf("missing request directory: %q", path)
	}
	if _, err := os.Stat(string(path)); err != nil {
		t.Fatalf("request directory removed before background shutdown: %v", err)
	}
	_ = proc.stdin.Close()
	proc.expect(t, 17)
	assertPIDsGone(t, data)
	if _, err := os.Stat(string(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("background request directory remains: %v", err)
	}
	if proc.stdout.String() != string(data)+Background(r.Token, 17) || proc.stderr.String() != "foreground stderr"+Background(r.Token, 17)+Completion(r.Token, 17) {
		t.Fatalf("main output or checkpoints lost after lifetime cancellation: %q, %q", proc.stdout.String(), proc.stderr.String())
	}
	if stdout, stderr, confirmed := proc.output.Finish(17); stdout != string(data) || stderr != "foreground stderr" || !confirmed {
		t.Fatalf("frozen output or final receipt lost: %q, %q, %v", stdout, stderr, confirmed)
	}
}

func assertPIDsAlive(t *testing.T, data []byte) {
	t.Helper()
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 1 {
			t.Fatalf("invalid recorded PID: %q", field)
		}
		if err := syscall.Kill(pid, 0); err != nil {
			t.Errorf("background process %d was killed: %v", pid, err)
		}
		stat, err := os.ReadFile("/proc/" + field + "/stat")
		end := strings.LastIndexByte(string(stat), ')')
		if err != nil || end < 0 || strings.HasPrefix(string(stat[end+1:]), " Z ") {
			t.Errorf("background process %d is missing or zombie: %q, %v", pid, stat, err)
		}
	}
}

func TestMainBackgroundRetainsFilesAndIgnoresDeadline(t *testing.T) {
	for _, code := range []int{0, 23} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			dir := t.TempDir()
			pidfile := filepath.Join(dir, "pid")
			pathfile := filepath.Join(dir, "path")
			release := filepath.Join(dir, "release")
			result := filepath.Join(dir, "result")
			r := validRequest()
			r.Token = outputToken
			r.Deadline = time.Now().Add(2 * time.Second)
			r.Files = map[string]string{"source": "delayed source content"}
			r.Env = []string{"PIDFILE=" + pidfile, "PATHFILE=" + pathfile, "RELEASE=" + release, "RESULT=" + result}
			r.Args = []string{"/bin/sh", "-c", `
(while [ ! -e "$RELEASE" ]; do sleep 0.01; done
 cat "$1" > "$RESULT"
 printf 'generated' > "$GOCACHE/generated"
 printf 'late stdout'; printf 'late stderr' >&2) &
printf '%s' "$!" > "$PIDFILE"
printf '%s' "$1" > "$PATHFILE"
exit "$2"`, "sh", fileArgument + "source", strconv.Itoa(code)}
			proc := startSupervisor(t, &r)
			proc.background(t, code)
			path, err := os.ReadFile(pathfile)
			if err != nil {
				t.Fatal(err)
			}
			pids, err := os.ReadFile(pidfile)
			if err != nil {
				t.Fatal(err)
			}
			// Let the original deadline elapse while background work remains held.
			timer := time.NewTimer(time.Until(r.Deadline) + 100*time.Millisecond)
			defer timer.Stop()
			select {
			case <-proc.done:
				t.Fatalf("deadline killed background work: %v", proc.err)
			case <-timer.C:
			}
			assertPIDsAlive(t, pids)
			if data, err := os.ReadFile(string(path)); err != nil || string(data) != r.Files["source"] {
				t.Fatalf("staged source removed before delayed read: %q, %v", data, err)
			}
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			proc.expect(t, code)
			if data, err := os.ReadFile(result); err != nil || string(data) != r.Files["source"] {
				t.Fatalf("background read failed: %q, %v", data, err)
			}
			assertPIDsGone(t, pids)
			if _, err := os.Stat(filepath.Dir(string(path))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staging survived final receipt: %v", err)
			}
			stdout, stderr, confirmed := proc.output.Finish(code)
			if stdout != "" || stderr != "" || !confirmed {
				t.Fatalf("background output changed response or receipt: %q, %q, %v", stdout, stderr, confirmed)
			}
			if proc.stdout.String() != Background(r.Token, code)+"late stdout" || proc.stderr.String() != Background(r.Token, code)+"late stderr"+Completion(r.Token, code) {
				t.Fatalf("background output not drained: %q, %q", proc.stdout.String(), proc.stderr.String())
			}
		})
	}
}

func TestWaitMainPrefersQueuedExit(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		for range 100 {
			wait := make(chan error, 1)
			want := errors.New("main exited")
			wait <- want
			control := make(chan error)
			deadline := make(chan time.Time, 1)
			if canceled {
				close(control)
			} else {
				deadline <- time.Now()
			}
			got, mainDone, _ := waitMain(wait, control, deadline)
			if !mainDone || got != want {
				t.Fatalf("queued main exit lost: %v, %v", mainDone, got)
			}
		}
	}
	control := make(chan error)
	close(control)
	if _, done, _ := waitMain(make(chan error), control, nil); done {
		t.Fatal("cancellation fabricated a main exit")
	}
}

func TestMainBoundsReapingBeforeHandoff(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "pids")
	r := validRequest()
	r.Token = outputToken
	r.Args = helperArgs("zombies", pidfile, "65")
	proc := startSupervisor(t, &r)
	proc.expect(t, 0)
	if proc.stdout.String() != Background(r.Token, 0) || proc.stderr.String() != Background(r.Token, 0)+Completion(r.Token, 0) {
		t.Fatalf("large reap batch did not announce main completion: %q, %q", proc.stdout.String(), proc.stderr.String())
	}
	pids, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	assertPIDsGone(t, pids)
}

func TestMainReapsExitedChildrenBeforeBackground(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "pids")
	r := validRequest()
	r.Token = outputToken
	r.Args = helperArgs("zombies", pidfile)
	proc := startSupervisor(t, &r)
	proc.expect(t, 0)
	if proc.stderr.String() != Completion(r.Token, 0) {
		t.Fatalf("exited children caused a background handoff: %q", proc.stderr.String())
	}
	pids, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	assertPIDsGone(t, pids)
}
