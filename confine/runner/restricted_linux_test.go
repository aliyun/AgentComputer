//go:build linux

package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aliyun/AgentComputer/confine/internal/isolationerr"
	"github.com/aliyun/AgentComputer/confine/model"
	"github.com/aliyun/AgentComputer/confine/network/policy"
	"github.com/aliyun/AgentComputer/confine/workdir"
)

type waitingWriter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *waitingWriter) Write(data []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(data), nil
}

func TestRestrictedOutputCountsInFlightBytes(t *testing.T) {
	writer := &waitingWriter{started: make(chan struct{}), release: make(chan struct{})}
	q := newOutputQueue(writer)
	chunk := []byte(strings.Repeat("x", 32768))
	q.put(chunk)
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("writer did not start")
	}
	if q.pending.Load() != 32768 {
		t.Fatal("blocked in-flight write was removed from budget")
	}
	for i := 0; i < 32; i++ {
		q.put(chunk)
	}
	select {
	case <-q.failed:
	case <-time.After(time.Second):
		t.Fatal("unread sink did not trigger backpressure")
	}
	close(writer.release)
	close(q.chunks)
	<-q.done
	if q.pending.Load() != 0 {
		t.Fatal("pending bytes did not drain")
	}
}

func TestRestrictedOutputFlush(t *testing.T) {
	var output bytes.Buffer
	q := newOutputQueue(&output)
	diag := newOutputQueue(io.Discard)
	q.put([]byte("hello"))
	if code := finishRestrictedOutput(q, diag, 7); code != 7 || output.String() != "hello" {
		t.Fatalf("lost output or application status: %d %q", code, output.String())
	}
}

func TestRestrictedStdioTypeAllowlist(t *testing.T) {
	directory := t.TempDir()
	regular, err := os.CreateTemp(directory, "stdio-")
	if err != nil {
		t.Fatal(err)
	}
	defer regular.Close()
	dir, err := os.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()
	event, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	eventFile := os.NewFile(uintptr(event), "eventfd")
	defer eventFile.Close()
	timer, err := unix.TimerfdCreate(unix.CLOCK_MONOTONIC, unix.TFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	timerFile := os.NewFile(uintptr(timer), "timerfd")
	defer timerFile.Close()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	socketFile := os.NewFile(uintptr(pair[0]), "socket")
	defer socketFile.Close()
	defer unix.Close(pair[1])
	null, err := os.OpenFile("/dev/null", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	zero, err := os.Open("/dev/zero")
	if err != nil {
		t.Fatal(err)
	}
	defer zero.Close()
	terminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	cases := []struct {
		name    string
		file    *os.File
		allowed bool
	}{
		{"regular", regular, true}, {"pipe_read", read, true}, {"pipe_write", write, true},
		{"directory", dir, false}, {"eventfd", eventFile, false},
		{"timerfd", timerFile, false}, {"socket", socketFile, false},
		{"null", null, true}, {"zero", zero, false}, {"terminal", terminal, true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if allowed := restrictedStdioAllowed([]int{int(test.file.Fd())}); allowed != test.allowed {
				t.Fatalf("allowed=%v, want %v", allowed, test.allowed)
			}
		})
	}
}

func TestRestrictedStdioValidationPreservesNonblockingFlags(t *testing.T) {
	fds := make([]int, 2)
	if err := unix.Pipe2(fds, unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])
	before, err := unix.FcntlInt(uintptr(fds[1]), unix.F_GETFL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !restrictedStdioAllowed(fds) {
		t.Fatal("ordinary pipe rejected")
	}
	after, err := unix.FcntlInt(uintptr(fds[1]), unix.F_GETFL, 0)
	if err != nil || after != before {
		t.Fatalf("stdio flags changed: %d -> %d, err=%v", before, after, err)
	}
}

func TestRestrictedArgsNeverUseCapabilityFallback(t *testing.T) {
	req := Request{Isolation: model.IsolationConfig{Networks: "restricted", ReadonlyPaths: []string{"/usr"}}}
	args := strings.Join(restrictedArgs(req, workdir.Describe("test", ""), "/install/helper", "/private/control", []string{"1", "2", "3", "4", "5", "6"}, nil), " ")
	for _, flag := range []string{"--unshare-user", "--disable-userns", "--unshare-pid", "--as-pid-1", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--cap-drop ALL", "--clearenv", "--seccomp 3", "--ro-bind /private/control /.confine/control"} {
		if !strings.Contains(args, flag) {
			t.Errorf("missing strict flag %s", flag)
		}
	}
	if strings.Contains(args, "--share-net") {
		t.Fatal("strict path shares network")
	}
}

func TestRestrictedArgsUsePinnedMountFDs(t *testing.T) {
	mounts := []restrictedMount{{Target: "/usr"}, {Target: "/out", Writable: true}, {Target: "/workspace", Writable: true}, {Target: "/.confine/helper"}, {Target: "/.confine/control"}}
	args := strings.Join(restrictedArgs(Request{}, workdir.Describe("test", ""), "/host/helper", "/host/control", nil, mounts), " ")
	for _, want := range []string{"--ro-bind-fd 6 /usr", "--bind-fd 7 /out", "--bind-fd 8 /workspace", "--ro-bind-fd 9 /.confine/helper", "--ro-bind-fd 10 /.confine/control"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(args, "/host/") || strings.Contains(args, "/proc/self/fd/") || strings.Contains(args, "--ro-bind ") || strings.Contains(args, "--bind ") {
		t.Fatal("bwrap received a mount without FD identity verification")
	}
	if strings.Index(args, "--ro-bind-fd 9") < strings.Index(args, "--proc /proc") {
		t.Fatal("internal mounts were created before reserved filesystems")
	}
}

func TestRestrictedMountGuard(t *testing.T) {
	p, err := policy.Parse([]byte(`{"version":1}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"/", "/proc/self/fd", "/dev/null", "/run", "/tmp"} {
		req := Request{Isolation: model.IsolationConfig{Networks: "restricted", ReadonlyPaths: []string{name}}, NetworkPolicy: p, Timeout: 10}
		if validateRestrictedMounts(req, "/usr/local/bin/confine-helper", "") == nil {
			t.Errorf("accepted reserved mount %s", name)
		}
	}
}

func TestRestrictedScriptRejectsLinksAndPreservesTarget(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "work")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, "marker")
			if err := os.WriteFile(target, []byte("unchanged"), 0600); err != nil {
				t.Fatal(err)
			}
			link := os.Link
			if kind == "symlink" {
				link = os.Symlink
			}
			if err := link(target, filepath.Join(dir, scriptFileName)); err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if writeRestrictedScript(file, "changed") == nil {
				t.Fatal("accepted linked script")
			}
			data, err := os.ReadFile(target)
			if err != nil || string(data) != "unchanged" {
				t.Fatalf("target changed: %q %v", data, err)
			}
		})
	}
}

func TestRestrictedScriptReplacesRegularFilePrivately(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, scriptFileName)
	if err := os.WriteFile(name, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := writeRestrictedScript(file, "new"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	data, readErr := os.ReadFile(name)
	if err != nil || readErr != nil || info.Mode().Perm() != 0600 || string(data) != "new" {
		t.Fatalf("bad script: %v %v %q", err, readErr, data)
	}
}

func TestRestrictedReadinessGateBothOrders(t *testing.T) {
	for _, helperFirst := range []bool{true, false} {
		name := "relay-first"
		if helperFirst {
			name = "helper-first"
		}
		t.Run(name, func(t *testing.T) {
			check := newRestrictedCheck()
			if check.prepared() {
				t.Fatal("new gate is prepared")
			}
			first, second := check.observeRelayReady, check.observeHelperReady
			if helperFirst {
				first, second = second, first
			}
			if !first() || check.prepared() {
				t.Fatal("first observation failed or prematurely prepared the gate")
			}
			if check.Checks["relay"] == helperFirst || check.Checks["helperProtocol"] != helperFirst {
				t.Fatal("observation credited the other readiness stage", check.Checks)
			}
			if !second() || !check.prepared() {
				t.Fatal("both trusted observations did not prepare the gate")
			}
			want := map[string]bool{"namespaces": true, "workloadFilter": true, "helperProtocol": true, "relay": true, "controlIsolation": true}
			if !reflect.DeepEqual(check.Checks, want) {
				t.Fatal("readiness did not credit exactly the existing checks", check.Checks)
			}
		})
	}
}

func TestRestrictedReadinessGateMissingChecks(t *testing.T) {
	for _, name := range []string{"namespaces", "workloadFilter", "helperProtocol", "relay", "controlIsolation"} {
		for _, absent := range []bool{false, true} {
			t.Run(name+"/absent="+strconv.FormatBool(absent), func(t *testing.T) {
				check := newRestrictedCheck()
				if !check.observeHelperReady() || !check.observeRelayReady() {
					t.Fatal("valid observations rejected")
				}
				if absent {
					delete(check.Checks, name)
				} else {
					check.Checks[name] = false
				}
				if check.prepared() {
					t.Fatal("missing check was accepted")
				}
			})
		}
	}
	var empty networkCheck
	for _, check := range []*networkCheck{nil, &empty} {
		if check.prepared() || check.observeHelperReady() || check.observeRelayReady() {
			t.Fatal("uninitialized gate was accepted")
		}
	}
}

func TestRestrictedReadinessGateDuplicateObservations(t *testing.T) {
	for _, helper := range []bool{true, false} {
		for _, complete := range []bool{false, true} {
			t.Run("helper="+strconv.FormatBool(helper)+"/complete="+strconv.FormatBool(complete), func(t *testing.T) {
				check := newRestrictedCheck()
				observe, other := check.observeRelayReady, check.observeHelperReady
				if helper {
					observe, other = other, observe
				}
				if !observe() || (complete && !other()) {
					t.Fatal("valid observation rejected")
				}
				before := make(map[string]bool, len(check.Checks))
				for name, value := range check.Checks {
					before[name] = value
				}
				if observe() {
					t.Fatal("duplicate observation accepted")
				}
				if !reflect.DeepEqual(check.Checks, before) || check.prepared() != complete {
					t.Fatal("refused observation changed check evidence", check.Checks)
				}
			})
		}
	}
	for _, name := range []string{"namespaces", "workloadFilter", "helperProtocol", "controlIsolation"} {
		check := newRestrictedCheck()
		check.Checks[name] = true
		if check.observeHelperReady() || check.prepared() {
			t.Fatalf("partial helper observation %s was accepted", name)
		}
	}
}

func TestFinishRestrictedCheckRequiresPreparedSuccess(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		helper    bool
		relay     bool
		missing   string
		code      int
		failure   string
		available bool
	}{
		{name: "success", helper: true, relay: true, available: true},
		{name: "no-observations"},
		{name: "helper-only", helper: true},
		{name: "relay-only", relay: true},
		{name: "missing-namespaces", helper: true, relay: true, missing: "namespaces"},
		{name: "missing-filter", helper: true, relay: true, missing: "workloadFilter"},
		{name: "missing-protocol", helper: true, relay: true, missing: "helperProtocol"},
		{name: "missing-relay", helper: true, relay: true, missing: "relay"},
		{name: "missing-isolation", helper: true, relay: true, missing: "controlIsolation"},
		{name: "failed-status", helper: true, relay: true, code: 125},
		{name: "cleanup-failed", helper: true, relay: true, code: 125, failure: "cleanup_incomplete"},
		{name: "relay-failed", helper: true, relay: true, code: 125, failure: "relay_lost"},
		{name: "failure-with-zero-status", helper: true, relay: true, failure: "control_protocol_invalid"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			check := newRestrictedCheck()
			if scenario.helper && !check.observeHelperReady() || scenario.relay && !check.observeRelayReady() {
				t.Fatal("valid readiness observation rejected")
			}
			if scenario.missing != "" {
				check.Checks[scenario.missing] = false
			}
			var output, diagnostic bytes.Buffer
			code := finishRestrictedCheck(newOutputQueue(&output), newOutputQueue(&diagnostic), &check, scenario.code, scenario.failure)
			if code != scenario.code {
				t.Fatalf("changed exit semantics: got %d, want %d", code, scenario.code)
			}
			var got networkCheck
			if err := json.Unmarshal(output.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Available != scenario.available || got.ErrorCode != scenario.failure || got.Version != 1 || got.Mode != "restricted" || !reflect.DeepEqual(got.Checks, check.Checks) {
				t.Fatal("incorrect check result", got)
			}
			wantDiagnostic := ""
			if scenario.failure != "" {
				wantDiagnostic = "confine: " + scenario.failure + "\n"
			}
			if diagnostic.String() != wantDiagnostic {
				t.Fatal("changed diagnostic", diagnostic.String())
			}
		})
	}
}

func TestRestrictedCleanupHasDeadline(t *testing.T) {
	release, done := make(chan struct{}), make(chan struct{})
	defer func() {
		close(release)
		<-done
	}()
	if boundedRestrictedCleanup(func() bool {
		defer close(done)
		<-release
		return true
	}, 10*time.Millisecond) {
		t.Fatal("unbounded cleanup accepted")
	}
}

func TestRestrictedCleanupPreservesResult(t *testing.T) {
	for _, result := range []bool{true, false} {
		if got := boundedRestrictedCleanup(func() bool { return result }, time.Second); got != result {
			t.Fatalf("cleanup result=%v, want %v", got, result)
		}
	}
}

func TestRunRestrictedCLIEarlyCleanup(t *testing.T) {
	p, err := policy.Parse([]byte(`{"version":1}`))
	if err != nil {
		t.Fatal(err)
	}
	phases := []struct {
		name    string
		code    int
		failure string
	}{
		{"control_validation", 2, "policy_invalid"},
		{"workdir_prepare", 125, "network_unavailable"},
		{"mount_pinning", 2, "policy_invalid"},
	}
	for _, phase := range phases {
		for _, outcome := range []string{"success", "control_removeall_failed", "workdir_removeall_failed", "timeout"} {
			if outcome == "workdir_removeall_failed" && phase.name != "mount_pinning" {
				continue
			}
			t.Run(phase.name+"/"+outcome, func(t *testing.T) {
				control := filepath.Join(t.TempDir(), "control")
				if err := os.Mkdir(control, 0700); err != nil {
					t.Fatal(err)
				}
				var wd *workdir.WorkDir
				if phase.name == "mount_pinning" {
					var setupErr *isolationerr.Error
					wd, setupErr = workdir.Prepare("cleanup-regression", "")
					if setupErr != nil {
						t.Fatal(setupErr)
					}
					defer wd.Cleanup()
				}
				var output, diagnostic bytes.Buffer
				out, diag := newOutputQueue(&output), newOutputQueue(&diagnostic)
				release, cleanupDone := make(chan struct{}), make(chan struct{})
				removed := make(chan string, 2)
				const helper = "/unused/helper"
				removeOwned := func(name string) error {
					isWorkdir := wd != nil && name == wd.HostPath()
					if name != control && !isWorkdir {
						return errors.New("cleanup outside test-owned directories")
					}
					if name == control {
						defer close(cleanupDone)
					}
					removed <- name
					if outcome == "control_removeall_failed" && name == control || outcome == "workdir_removeall_failed" && isWorkdir {
						return &os.PathError{Op: "removeall", Path: name, Err: errors.New("private cleanup diagnostic")}
					}
					if outcome == "timeout" && (isWorkdir || wd == nil) {
						<-release
					}
					return os.RemoveAll(name)
				}
				joinCleanup := sync.OnceFunc(func() {
					close(release)
					select {
					case <-cleanupDone:
					case <-time.After(time.Second):
						t.Fatal("cleanup worker did not finish")
					}
				})
				defer joinCleanup()
				var steps []string
				resources := restrictedFiles{control: control, ops: restrictedFileOps{
					validate: func(req Request, binary, directory string) error {
						steps = append(steps, "control_validation")
						if req.NetworkPolicy != p || binary != helper || directory != control {
							t.Fatal("unexpected mount validation inputs")
						}
						if phase.name == "control_validation" {
							return errors.New("private validation diagnostic")
						}
						return nil
					},
					prepareWorkdir: func(id, directory string) (*workdir.WorkDir, *isolationerr.Error) {
						steps = append(steps, "workdir_prepare")
						if id != "network" || directory != "" {
							t.Fatal("unexpected workdir preparation inputs")
						}
						if phase.name == "workdir_prepare" {
							return nil, isolationerr.NewSetupFailed("private preparation diagnostic")
						}
						return wd, nil
					},
					pin: func(req Request, working *workdir.WorkDir, binary, directory string) ([]restrictedMount, error) {
						steps = append(steps, "mount_pinning")
						if req.NetworkPolicy != p || working != wd || binary != helper || directory != control {
							t.Fatal("unexpected mount pinning inputs")
						}
						return nil, errors.New("private mount diagnostic")
					},
					cleanWorkdir: func(working *workdir.WorkDir) error {
						if working == nil {
							return working.Cleanup()
						}
						return removeOwned(working.HostPath())
					},
					removeControl: removeOwned,
				}}
				req := Request{Isolation: model.IsolationConfig{Networks: "restricted"}, NetworkPolicy: p, Timeout: 10}
				started := time.Now()
				status, failure := resources.prepare(req, helper)
				checks := newRestrictedCheck()
				code := finishRestrictedCheck(out, diag, &checks, status, failure)
				elapsed := time.Since(started)
				wantCode, wantFailure := phase.code, phase.failure
				if outcome != "success" {
					wantCode, wantFailure = 125, "cleanup_incomplete"
				}
				if code != wantCode {
					t.Fatalf("exit code=%d, want %d", code, wantCode)
				}
				var check networkCheck
				if err := json.Unmarshal(output.Bytes(), &check); err != nil {
					t.Fatal(err)
				}
				wantCheck := networkCheck{Version: 1, Mode: "restricted", ErrorCode: wantFailure, Checks: map[string]bool{
					"namespaces": false, "workloadFilter": false, "helperProtocol": false, "relay": false, "controlIsolation": false,
				}}
				if !reflect.DeepEqual(check, wantCheck) {
					t.Fatalf("network check=%+v, want %+v", check, wantCheck)
				}
				if diagnostic.String() != "confine: "+wantFailure+"\n" {
					t.Fatalf("unexpected diagnostic: %q", diagnostic.String())
				}
				wantSteps := []string{"control_validation"}
				if phase.name != "control_validation" {
					wantSteps = append(wantSteps, "workdir_prepare")
				}
				if phase.name == "mount_pinning" {
					wantSteps = append(wantSteps, "mount_pinning")
				}
				if !reflect.DeepEqual(steps, wantSteps) {
					t.Fatalf("preparation steps=%v, want %v", steps, wantSteps)
				}
				if outcome == "timeout" {
					if elapsed < 3*time.Second || elapsed >= 5*time.Second {
						t.Fatalf("cleanup exceeded a single three-second budget: %s", elapsed)
					}
					if _, err := os.Stat(control); err != nil {
						t.Fatalf("blocked cleanup unexpectedly removed control directory: %v", err)
					}
					if wd != nil {
						if _, err := os.Stat(wd.HostPath()); err != nil {
							t.Fatalf("blocked cleanup unexpectedly removed workdir: %v", err)
						}
					}
				}
				joinCleanup()
				wantRemovals := []string{control}
				if wd != nil {
					wantRemovals = []string{wd.HostPath(), control}
				}
				if len(removed) != len(wantRemovals) {
					t.Fatalf("removal attempts=%d, want %d", len(removed), len(wantRemovals))
				}
				for _, want := range wantRemovals {
					if got := <-removed; got != want {
						t.Fatalf("removal=%q, want %q", got, want)
					}
				}
				_, controlErr := os.Stat(control)
				if outcome == "control_removeall_failed" {
					if controlErr != nil {
						t.Fatalf("failed removal lost control directory: %v", controlErr)
					}
				} else if !os.IsNotExist(controlErr) {
					t.Fatalf("control directory was not removed: %v", controlErr)
				}
				if wd != nil {
					_, workdirErr := os.Stat(wd.HostPath())
					if outcome == "workdir_removeall_failed" {
						if workdirErr != nil {
							t.Fatalf("failed removal lost workdir: %v", workdirErr)
						}
					} else if !os.IsNotExist(workdirErr) {
						t.Fatalf("workdir was not removed: %v", workdirErr)
					}
				}
			})
		}
	}
}
