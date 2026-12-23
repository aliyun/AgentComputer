package restricted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/execopts"
)

// writeStub installs a shell script standing in for the confine binary, so these
// tests exercise the argv contract and the exit-code classification on any
// platform — confine itself is Linux-only and needs bwrap.
func writeStub(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "confine")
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
if [ -p "$dir/.agentcomputer/control" ]; then
  cat >/dev/null
  IFS= read -r request < "$dir/.agentcomputer/control"
  token=${request#*'"token":"'}
  token=${token%%'"'*}
  input="$dir/.agentcomputer/input.sh"
  [ -f "$input" ] || input=/dev/null
  (_stub "$@" < "$input")
  code=$?
  ` + receipt + `
  exit "$code"
fi
_stub "$@"
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	return path
}

func newTestRunner(t *testing.T, cfg config.RestrictedExecConfig) *Runner {
	t.Helper()
	r, err := NewRunner(cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return r
}

type supervisorWriterFunc func([]byte) (int, error)

func (f supervisorWriterFunc) Write(p []byte) (int, error) { return f(p) }

func TestWriteSupervisorRequestFrameOrder(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run("early="+strconv.FormatBool(early), func(t *testing.T) {
			guard, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			lifeCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			interrupted, release := make(chan struct{}), make(chan struct{})
			requested := make(chan struct{})
			frames, done := make(chan []byte, 2), make(chan error, 1)
			payload := []byte("{\"token\":\"test-only\"}\n")
			writer := supervisorWriterFunc(func(p []byte) (int, error) {
				frames <- bytes.Clone(p)
				if len(p) != 1 {
					select {
					case <-release:
					case <-guard.Done():
						return 0, guard.Err()
					}
					close(requested)
				}
				return len(p), nil
			})
			go func() { done <- writeSupervisorRequest(lifeCtx, writer, payload, interrupted) }()
			select {
			case frame := <-frames:
				if !bytes.Equal(frame, payload) {
					t.Fatal("request frame changed")
				}
			case <-guard.Done():
				t.Fatal("request writer did not enter")
			}
			if early {
				close(interrupted)
			}
			close(release)
			if !early {
				select {
				case <-requested:
				case <-guard.Done():
					t.Fatal("request write did not complete")
				}
				close(interrupted)
			}
			select {
			case frame := <-frames:
				if !bytes.Equal(frame, []byte{0}) {
					t.Fatal("cancellation was not a separate single-byte frame")
				}
			case <-guard.Done():
				t.Fatal("cancellation writer did not enter")
			}
			select {
			case err := <-done:
				t.Fatalf("writer ended before owned lifetime: %v", err)
			default:
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-guard.Done():
				t.Fatal("writer ignored owned lifetime cancellation")
			}
		})
	}
}

func TestWriteSupervisorRequestLifeCancellation(t *testing.T) {
	lifeCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var frames bytes.Buffer
	writer := supervisorWriterFunc(func(p []byte) (int, error) {
		n, err := frames.Write(p)
		cancel() // Request completed, but caller interruption never arrives.
		return n, err
	})
	payload := []byte("{}\n")
	if err := writeSupervisorRequest(lifeCtx, writer, payload, make(chan struct{})); err != nil || !bytes.Equal(frames.Bytes(), payload) {
		t.Fatalf("lifetime cancellation: error=%v frames=%q", err, frames.Bytes())
	}
}

func TestWriteSupervisorRequestErrors(t *testing.T) {
	failure := errors.New("test write failure")
	for _, tc := range []struct {
		name  string
		phase string
		call  int
		err   error
	}{
		{"request short", "request", 1, nil},
		{"request error", "request", 1, failure},
		{"cancellation short", "cancellation", 2, nil},
		{"cancellation error", "cancellation", 2, failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			interrupted := make(chan struct{})
			close(interrupted)
			calls := 0
			writer := supervisorWriterFunc(func(p []byte) (int, error) {
				calls++
				if calls == tc.call {
					return len(p) - 1, tc.err
				}
				return len(p), nil
			})
			err := writeSupervisorRequest(context.Background(), writer, []byte("TEST_ONLY_PRIVATE_PAYLOAD\n"), interrupted)
			want := tc.err
			if want == nil {
				want = io.ErrShortWrite
			}
			if !errors.Is(err, want) || !strings.Contains(err.Error(), "write supervisor "+tc.phase) || strings.Contains(err.Error(), "TEST_ONLY_PRIVATE_PAYLOAD") || calls != tc.call {
				t.Fatalf("write failure: calls=%d error=%v", calls, err)
			}
		})
	}
}

func TestWriteSupervisorRequestLateReader(t *testing.T) {
	for _, size := range []int{16, 2 * 1024 * 1024} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "control")
			var control, pipeReader *os.File
			var err error
			if size == 16 {
				control, err = openControl(path)
			} else {
				// Darwin's nonblocking FIFO writes return EAGAIN rather than park
				// in the Go poller. An anonymous pipe tests portable backpressure;
				// the Linux supervisor regression uses the actual oversized FIFO.
				pipeReader, control, err = os.Pipe()
			}
			if err != nil {
				t.Fatal(err)
			}
			if pipeReader != nil {
				defer pipeReader.Close()
			}
			lifeCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			defer control.Close()
			entered, requested := make(chan struct{}), make(chan struct{})
			interrupted, done := make(chan struct{}), make(chan error, 1)
			payload := append([]byte(`{"data":"`+strings.Repeat("x", size)+`"}`), '\n')
			writer := supervisorWriterFunc(func(p []byte) (int, error) {
				if len(p) != 1 {
					close(entered)
				}
				n, err := control.Write(p)
				if len(p) != 1 {
					close(requested)
				}
				return n, err
			})
			go func() { done <- writeSupervisorRequest(lifeCtx, writer, payload, interrupted) }()
			guard := time.NewTimer(3 * time.Second)
			defer guard.Stop()
			select {
			case <-entered:
			case <-guard.C:
				t.Fatal("request writer did not enter")
			}
			if size == 16 {
				select {
				case <-requested: // Prewritten request, still no external reader.
				case <-guard.C:
					t.Fatal("small request did not fit in FIFO")
				}
			} else {
				// This exceeds FIFO capacity on both supported Unix platforms.
				select {
				case <-requested:
					t.Fatal("large request unexpectedly completed without a reader")
				default:
				}
			}
			close(interrupted) // In the large case the request write is still blocked.
			grace := time.NewTimer(2 * time.Second)
			defer grace.Stop()
			read := make(chan error, 1)
			go func() {
				reader := pipeReader
				var err error
				if reader == nil {
					reader, err = os.Open(path) // Rendezvous only after interruption.
				}
				if err != nil {
					read <- err
					return
				}
				defer reader.Close()
				got := make([]byte, len(payload)+1)
				_, err = io.ReadFull(reader, got)
				if err == nil && (!bytes.Equal(got[:len(payload)], payload) || got[len(payload)] != 0) {
					err = errors.New("request and cancellation frames reordered or truncated")
				}
				read <- err
			}()
			select {
			case err := <-read:
				if err != nil {
					t.Fatal(err)
				}
			case <-grace.C:
				t.Fatal("late reader exceeded the original cleanup grace")
			}
			if _, err := control.Stat(); err != nil {
				t.Fatalf("endpoint closed before final cleanup: %v", err)
			}
			select {
			case err := <-done:
				t.Fatalf("writer ended before final cleanup: %v", err)
			default:
			}
			cancel()
			control.Close()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-guard.C:
				t.Fatal("writer did not finish after final cleanup")
			}
		})
	}
}

// FIFO barriers avoid timing guesses about when a transport stub has started.
func supervisorBarrier(t *testing.T) *os.File {
	t.Helper()
	pipe, err := openControl(filepath.Join(t.TempDir(), "barrier"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pipe.Close() })
	return pipe
}

func awaitSupervisorBarrier(t *testing.T, ctx context.Context, pipe *os.File) {
	t.Helper()
	// Keep the creator endpoint alive for rendezvous, but read through a
	// blocking endpoint: Darwin does not park nonblocking FIFO reads.
	reader, err := os.Open(pipe.Name())
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() {
		var b [1]byte
		_, err := io.ReadFull(reader, b[:])
		reader.Close()
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		pipe.Close() // EOF releases the blocking reader if startup never writes.
		t.Fatal("transport did not reach its readiness barrier")
	}
}

func TestSupervisorNoReaderAndStartFailureAreBounded(t *testing.T) {
	for _, failStart := range []bool{false, true} {
		t.Run("start-failure="+strconv.FormatBool(failStart), func(t *testing.T) {
			ready := supervisorBarrier(t)
			binary := filepath.Join(t.TempDir(), "confine")
			script := "#!/bin/sh\ncat >/dev/null\nprintf r > '" + ready.Name() + "'\nexec sleep 30\n"
			if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: binary})
			if failStart {
				if err := os.Remove(binary); err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			req := Request{Script: "ignored", Files: map[string]string{"code.py": "test-only source"}, Options: execopts.Options{Env: map[string]string{"TEST_ONLY_LARGE": strings.Repeat("x", 2*1024*1024)}}}
			if err := stageFiles(dir, req.Files); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			guard, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			done := make(chan error, 1)
			go func() {
				result, err := r.runSupervised(ctx, req, dir, func() { _ = os.RemoveAll(dir) })
				if failStart && result != nil {
					err = errors.New("start failure returned a result")
				}
				done <- err
			}()
			if !failStart {
				awaitSupervisorBarrier(t, guard, ready)
				cancel()
			}
			select {
			case err := <-done:
				if err == nil || errors.Is(err, os.ErrClosed) {
					t.Fatalf("cleanup close was misclassified: %v", err)
				}
				// On Darwin a full nonblocking FIFO reports a real EAGAIN write
				// error. It must remain joined, not be mistaken for cleanup Close.
				if failStart && !strings.Contains(err.Error(), "start confine failed") || !failStart && (!errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "did not confirm")) {
					t.Fatalf("failure classification changed: %v", err)
				}
			case <-guard.Done():
				t.Fatal("blocked request writer defeated the original bounded grace")
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staged source survived cleanup: %v", err)
			}
		})
	}
}

func TestBuildArgs(t *testing.T) {
	roDir := t.TempDir()
	rwDir := t.TempDir()

	tests := []struct {
		name    string
		cfg     config.RestrictedExecConfig
		timeout time.Duration
		want    []string
	}{
		{
			name: "defaults to an unshared network and omits a zero timeout",
			cfg:  config.RestrictedExecConfig{},
			want: []string{"--network", "unshare", "--workdir", "RUNDIR"},
		},
		{
			name: "emits one flag per mount, grouped by kind",
			cfg: config.RestrictedExecConfig{
				Network:       "share",
				ReadonlyPaths: []string{roDir},
				WritablePaths: []string{rwDir},
				HiddenPaths:   []string{"/var/run/secrets"},
			},
			timeout: 90 * time.Second,
			want: []string{
				"--network", "share",
				"--ro-bind", roDir,
				"--bind", rwDir,
				"--hide", "/var/run/secrets",
				"--workdir", "RUNDIR",
				"--timeout", strconv.Itoa(90),
			},
		},
		{
			name:    "rounds a sub-second budget up so it is not read as no limit",
			cfg:     config.RestrictedExecConfig{},
			timeout: 200 * time.Millisecond,
			want: []string{
				"--network", "unshare",
				"--workdir", "RUNDIR",
				"--timeout", strconv.Itoa(1),
			},
		},
		{
			name:    "pins bwrap when configured",
			cfg:     config.RestrictedExecConfig{BwrapPath: "/opt/bin/bwrap"},
			timeout: time.Minute,
			want: []string{
				"--network", "unshare",
				"--workdir", "RUNDIR",
				"--timeout", strconv.Itoa(60),
				"--bwrap", "/opt/bin/bwrap",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.BinaryPath = writeStub(t, "exit 0\n")
			if cfg.BwrapPath != "" {
				cfg.BwrapPath = writeStub(t, "exit 0\n")
				for i, arg := range tc.want {
					if arg == "/opt/bin/bwrap" {
						tc.want[i] = cfg.BwrapPath
					}
				}
			}

			got := newTestRunner(t, cfg).BuildArgs("RUNDIR", tc.timeout)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("BuildArgs()\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

func TestBuildArgsOmitsTheScript(t *testing.T) {
	cfg := config.RestrictedExecConfig{BinaryPath: writeStub(t, "exit 0\n")}
	for _, arg := range newTestRunner(t, cfg).BuildArgs(t.TempDir(), time.Minute) {
		if strings.Contains(arg, "cat /etc/passwd") {
			t.Fatal("script content leaked into argv")
		}
	}
}

func TestNewRunnerRejectsAMissingBinary(t *testing.T) {
	_, err := NewRunner(config.RestrictedExecConfig{
		BinaryPath: filepath.Join(t.TempDir(), "not-installed"),
	})
	if err == nil {
		t.Fatal("expected an error: local-restricted must not degrade to unrestricted execution")
	}
}

func TestNewRunnerRejectsAMissingBwrap(t *testing.T) {
	_, err := NewRunner(config.RestrictedExecConfig{
		BinaryPath: writeStub(t, "exit 0\n"),
		BwrapPath:  filepath.Join(t.TempDir(), "no-bwrap"),
	})
	if err == nil {
		t.Fatal("expected an error for an unusable bwrap path")
	}
}

// A bind source that does not exist makes bwrap fail the whole run, so a stale
// config entry has to be dropped rather than passed through.
func TestNewRunnerDropsMountsThatDoNotExist(t *testing.T) {
	real := t.TempDir()
	missing := filepath.Join(t.TempDir(), "gone")

	r := newTestRunner(t, config.RestrictedExecConfig{
		BinaryPath:    writeStub(t, "exit 0\n"),
		ReadonlyPaths: []string{real, missing},
		WritablePaths: []string{missing},
	})

	args := r.BuildArgs("RUNDIR", 0)
	want := []string{"--network", "unshare", "--ro-bind", real, "--workdir", "RUNDIR"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("BuildArgs()\n got: %q\nwant: %q", args, want)
	}
}

func TestRunPassesTheScriptOnStdinAndStagesFiles(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report")
	// The stub reports what it was handed: the script from stdin, plus the
	// contents of the working directory it was pointed at.
	stub := writeStub(t, `
workdir=""
while [ $# -gt 0 ]; do
  case "$1" in
    --workdir) workdir="$2"; shift 2 ;;
    *) shift ;;
  esac
done
{
  echo "workdir=$workdir"
  echo "script=$(cat)"
  echo "staged=$(cat "$workdir/main.py")"
} > `+report+`
echo done
exit 0
`)

	r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: stub})
	res, err := r.Run(context.Background(), Request{
		Script:  "exec python3 main.py",
		Files:   map[string]string{"main.py": "print(1 + 1)"},
		Timeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", res.ExitCode)
	}
	if strings.TrimSpace(res.Stdout) != "done" {
		t.Errorf("Stdout = %q, want %q", res.Stdout, "done")
	}

	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read stub report: %v", err)
	}
	got := string(raw)
	for _, want := range []string{"script=exec python3 main.py", "staged=print(1 + 1)"} {
		if !strings.Contains(got, want) {
			t.Errorf("stub report missing %q; got:\n%s", want, got)
		}
	}
}

// Every run needs its own working directory — confine writes the script it
// executes into it, so a shared one would let concurrent runs clobber each
// other. Confine never removes a caller-supplied directory, so Run must.
func TestRunGivesEachCallItsOwnWorkdirAndRemovesIt(t *testing.T) {
	record := filepath.Join(t.TempDir(), "workdirs")
	stub := writeStub(t, `
while [ $# -gt 0 ]; do
  case "$1" in
    --workdir) echo "$2" >> `+record+`; shift 2 ;;
    *) shift ;;
  esac
done
cat > /dev/null
exit 0
`)

	r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: stub})
	for i := 0; i < 2; i++ {
		if _, err := r.Run(context.Background(), Request{Script: "true"}); err != nil {
			t.Fatalf("Run %d: %v", i, err)
		}
	}

	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("read workdir record: %v", err)
	}
	dirs := strings.Fields(string(raw))
	if len(dirs) != 2 {
		t.Fatalf("recorded %d workdirs, want 2: %q", len(dirs), dirs)
	}
	if dirs[0] == dirs[1] {
		t.Errorf("both runs shared workdir %q", dirs[0])
	}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("workdir %q outlived the run (stat err: %v)", dir, err)
		}
	}
}

func TestRunClassifiesExitCodes(t *testing.T) {
	tests := []struct {
		name         string
		stubBody     string
		wantExitCode int
		wantErr      string
	}{
		{
			name:         "a script exit code is a result, not an error",
			stubBody:     "cat > /dev/null; echo boom >&2; exit 3\n",
			wantExitCode: 3,
		},
		{
			name:         "a reserved code with a confine diagnostic is a isolation failure",
			stubBody:     "cat > /dev/null; echo 'confine: IsolationUnavailable: bwrap not found' >&2; exit 125\n",
			wantExitCode: 125,
			wantErr:      "IsolationUnavailable",
		},
		{
			name:         "a timeout is a isolation failure",
			stubBody:     "cat > /dev/null; echo 'confine: IsolationTimeout: exceeded 3s' >&2; exit 124\n",
			wantExitCode: 124,
			wantErr:      "IsolationTimeout",
		},
		{
			// A script is free to exit 125 itself, so the reserved code alone is
			// not enough to blame the isolation.
			name:         "a reserved code without a diagnostic stays a script result",
			stubBody:     "cat > /dev/null; exit 125\n",
			wantExitCode: 125,
		},
		{
			// Likewise, the prefix alone proves nothing: a script can print it.
			name:         "a diagnostic prefix on a normal exit code stays a script result",
			stubBody:     "cat > /dev/null; echo 'confine: not really' >&2; exit 1\n",
			wantExitCode: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := "printf 'started\\n'; printf 'before failure\\n' >&2\n" + tc.stubBody
			r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: writeStub(t, body)})
			res, err := r.Run(context.Background(), Request{Script: "true"})

			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected an error containing %q, got result %+v", tc.wantErr, res)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error = %v, want it to mention %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if tc.wantErr == "IsolationTimeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("timeout error = %v, want context.DeadlineExceeded", err)
			}
			if res == nil {
				t.Fatal("started command must return captured output even on failure")
			}
			if res.Stdout != "started\n" || !strings.HasPrefix(res.Stderr, "before failure\n") {
				t.Errorf("captured streams lost: %+v", res)
			}
			if tc.wantErr != "" && !strings.Contains(res.Stderr, "confine: "+tc.wantErr) {
				t.Errorf("Stderr = %q, want the original confine diagnostic", res.Stderr)
			}
			if res.ExitCode != tc.wantExitCode {
				t.Errorf("ExitCode = %d, want %d", res.ExitCode, tc.wantExitCode)
			}
		})
	}
}

func TestRunSetupFailureReturnsNoResult(t *testing.T) {
	for _, failure := range []string{"staging", "start", "already cancelled"} {
		t.Run(failure, func(t *testing.T) {
			r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: writeStub(t, "exit 0\n")})
			ctx := context.Background()
			req := Request{Script: "true"}
			switch failure {
			case "staging":
				req.Files = map[string]string{"..": "invalid"}
			case "start":
				if err := os.Remove(r.BinaryPath()); err != nil {
					t.Fatal(err)
				}
			case "already cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			res, err := r.Run(ctx, req)
			if err == nil || res != nil {
				t.Fatalf("pre-execution failure: result=%+v error=%v", res, err)
			}
			if failure == "already cancelled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
		})
	}
}

func TestRunRetainsReceiptAfterOutputLimit(t *testing.T) {
	r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: writeStub(t, "cat >/dev/null; printf '%70000s' x >&2; exit 17\n")})
	result, err := r.Run(context.Background(), Request{Script: "true"})
	if err != nil || result.ExitCode != 17 || len(result.Stderr) != 64*1024 {
		t.Fatalf("bounded output result=%+v err=%v", result, err)
	}
}

func TestRunRejectsUnconfirmedCompletion(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "confine")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ncat >/dev/null; exit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: binary})
	result, err := r.Run(context.Background(), Request{Script: "true"})
	if result == nil || err == nil || !strings.Contains(err.Error(), "did not confirm") {
		t.Fatalf("unconfirmed execution: result=%+v error=%v", result, err)
	}
}

// Options and an argv travel only in the supervisor request: confine's argv and
// --workdir stay the private run directory, and sources resolve to absolute
// paths so a different working directory cannot break them.
func TestSensitiveRestrictedBackgroundErrorNeverLogsOutput(t *testing.T) {
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	release := filepath.Join(t.TempDir(), "release")
	unblock := func() { _ = os.WriteFile(release, nil, 0600) }
	defer unblock()
	stub := writeStub(t, `
printf 'TEST_ONLY_PRIVATE_OUTPUT'
printf '\036agentcomputer-background:%s:17\037' "$token"
printf 'TEST_ONLY_PRIVATE_OUTPUT\n' >&2
printf 'confine: IsolationFailure TEST_ONLY_PRIVATE_ERROR_CHAIN\n' >&2
printf '\036agentcomputer-background:%s:17\037' "$token" >&2
while [ ! -f '`+release+`' ]; do sleep 0.01; done
exit 125
`)
	r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: stub})
	cleaned := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := r.runSupervised(ctx, Request{Script: "ignored", Options: execopts.Options{SecretSensitive: true}}, t.TempDir(), func() { close(cleaned) })
	if err != nil || result == nil || result.ExitCode != 17 || result.Stdout != "TEST_ONLY_PRIVATE_OUTPUT" || result.Stderr != "TEST_ONLY_PRIVATE_OUTPUT\nconfine: IsolationFailure TEST_ONLY_PRIVATE_ERROR_CHAIN\n" {
		t.Fatalf("background snapshot changed: %+v, %v", result, err)
	}
	if diagnostic, ok := findDiagnostic(result.Stderr); !ok || diagnostic != "IsolationFailure TEST_ONLY_PRIVATE_ERROR_CHAIN" {
		t.Fatal("retained stderr did not reach the diagnostic classifier")
	}
	unblock()
	select {
	case <-cleaned:
	case <-ctx.Done():
		t.Fatal("background cleanup did not finish")
	}
	if strings.Contains(logs.String(), "TEST_ONLY_") || !strings.Contains(logs.String(), "event=background_cleanup_failed secret_sensitive=true") {
		t.Fatalf("sensitive background diagnostic leaked or classification lost: %s", logs.String())
	}
}

func TestRunPassesOptionsOnlyInTheSupervisorRequest(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report")
	stub := writeStub(t, `
printf 'args=%s\nrequest=%s\ninput=%s\n' "$*" "$request" "$(test -e "$dir/.agentcomputer/input.sh" && echo yes || echo no)" > `+report+`
`)
	r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: stub})
	work := t.TempDir()
	res, err := r.Run(context.Background(), Request{
		Args:    []string{"python3", "-u", execsupervisor.FileArgument + "code.py"},
		Files:   map[string]string{"code.py": "print(1)"},
		Options: execopts.Options{WorkingDir: work, Env: map[string]string{"SECRET_VALUE": "s3cr3t"}, SecretSensitive: true},
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Run: result=%+v err=%v", res, err)
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	argv, rest, _ := strings.Cut(string(raw), "\nrequest=")
	payload, input, _ := strings.Cut(rest, "\ninput=")
	var request execsupervisor.Request
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		t.Fatalf("decode request %q: %v", payload, err)
	}
	runDir := ""
	if fields := strings.Fields(argv); len(fields) > 0 {
		for i, f := range fields {
			if f == "--workdir" && i+1 < len(fields) {
				runDir = fields[i+1]
			}
		}
	}
	if runDir == "" || runDir == work || !filepath.IsAbs(runDir) {
		t.Fatalf("confine workdir = %q, want the private absolute run dir", runDir)
	}
	if strings.Contains(argv, work) || strings.Contains(argv, "s3cr3t") {
		t.Fatalf("options leaked into confine argv: %s", argv)
	}
	want := []string{"python3", "-u", filepath.Join(runDir, "code.py")}
	if !reflect.DeepEqual(request.Args, want) || request.WorkingDir != work ||
		!reflect.DeepEqual(request.Env, []string{"SECRET_VALUE=s3cr3t"}) || !request.SecretSensitive || len(request.Files) != 0 || request.EnvMode != "" {
		t.Fatalf("request = %+v, want args %q in %q", request, want, work)
	}
	if strings.TrimSpace(input) != "no" {
		t.Error("args mode must not stage a shell script")
	}
}

func TestRunShellScriptUsesAnAbsolutePath(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report")
	stub := writeStub(t, `printf '%s' "$request" > `+report+"\n")
	r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: stub})
	if _, err := r.Run(context.Background(), Request{Script: "true"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(report)
	var request execsupervisor.Request
	if err := json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	if len(request.Args) != 2 || request.Args[0] != "/bin/sh" || !filepath.IsAbs(request.Args[1]) ||
		!strings.HasSuffix(request.Args[1], "/.agentcomputer/input.sh") || request.WorkingDir != "" || request.Env != nil {
		t.Fatalf("request = %+v", request)
	}
}

func TestRunRejectsInvalidArgsRequests(t *testing.T) {
	r := newTestRunner(t, config.RestrictedExecConfig{BinaryPath: writeStub(t, "exit 0\n")})
	for name, req := range map[string]Request{
		"script and args": {Script: "true", Args: []string{"true"}},
		"unstaged marker": {Args: []string{"python3", execsupervisor.FileArgument + "code.py"}},
		"empty command":   {Args: []string{""}},
	} {
		if res, err := r.Run(context.Background(), req); err == nil || res != nil {
			t.Errorf("%s: result=%+v err=%v", name, res, err)
		}
	}
}

func TestStageFilesRejectsAPathEscape(t *testing.T) {
	dir := t.TempDir()
	if err := stageFiles(dir, map[string]string{"../escaped": "x"}); err != nil {
		t.Fatalf("stageFiles: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escaped")); !os.IsNotExist(err) {
		t.Error("a file was written outside the run directory")
	}
	if _, err := os.Stat(filepath.Join(dir, "escaped")); err != nil {
		t.Errorf("expected the name to be flattened into the run directory: %v", err)
	}
}

// These files deliberately cannot run: dependency resolution must only inspect
// paths and permissions, leaving execution and the isolation self-check to startup.
func writeDependencyFile(t *testing.T, path string, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte("not a runnable executable\n"), perm); err != nil {
		t.Fatal(err)
	}
}

func dependencySymlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func TestResolveDependenciesClassifiesMissingAndUnusable(t *testing.T) {
	sources := []struct {
		name   string
		source string
	}{
		{"confine", "explicit"},
		{"confine", "PATH"},
		{"bwrap", "explicit"},
		{"bwrap", "environment"},
		{"bwrap", "bundled"},
		{"bwrap", "PATH"},
	}
	for _, source := range sources {
		for _, kind := range []string{"missing", "non-executable", "directory", "dangling symlink", "symlink loop"} {
			t.Run(source.name+"/"+source.source+"/"+kind, func(t *testing.T) {
				binDir, pathDir := t.TempDir(), t.TempDir()
				binary := filepath.Join(binDir, "confine")
				cfg := config.RestrictedExecConfig{
					BinaryPath:    binary,
					Network:       "share",
					ReadonlyPaths: []string{"/readonly"},
					WritablePaths: []string{"/writable"},
					HiddenPaths:   []string{"/hidden"},
				}
				// Put a missing candidate first to ensure the entire PATH is checked.
				t.Setenv("PATH", t.TempDir()+string(os.PathListSeparator)+pathDir)
				t.Setenv("CONFINE_BWRAP", "")
				candidate := binary
				if source.name == "confine" {
					if source.source == "PATH" {
						cfg.BinaryPath = ""
						candidate = filepath.Join(pathDir, "confine")
					}
				} else {
					writeDependencyFile(t, binary, 0o755)
					switch source.source {
					case "explicit", "environment":
						candidate = filepath.Join(t.TempDir(), "bwrap")
						// Invalid overrides must stop even when both fallbacks work.
						writeDependencyFile(t, filepath.Join(binDir, "bwrap"), 0o755)
						writeDependencyFile(t, filepath.Join(pathDir, "bwrap"), 0o755)
						if source.source == "explicit" {
							cfg.BwrapPath = candidate
						} else {
							t.Setenv("CONFINE_BWRAP", candidate)
						}
					case "bundled":
						candidate = filepath.Join(binDir, "bwrap")
					case "PATH":
						candidate = filepath.Join(pathDir, "bwrap")
					}
				}
				switch kind {
				case "non-executable":
					writeDependencyFile(t, candidate, 0o644)
				case "directory":
					if err := os.Mkdir(candidate, 0o755); err != nil {
						t.Fatal(err)
					}
				case "dangling symlink":
					dependencySymlink(t, candidate+".missing", candidate)
				case "symlink loop":
					dependencySymlink(t, candidate, candidate)
				}

				original := cfg
				got, err := ResolveDependencies(cfg)
				if err == nil {
					t.Fatal("expected dependency resolution to fail")
				}
				var missing *MissingDependencyError
				isMissing := errors.As(err, &missing)
				if kind == "missing" {
					if !isMissing || missing.Name != source.name {
						t.Fatalf("error = %v, want MissingDependencyError for %s", err, source.name)
					}
				} else if isMissing {
					t.Fatalf("unusable dependency must not permit fallback: %v", err)
				}
				if !strings.Contains(err.Error(), source.name) {
					t.Errorf("error does not identify the dependency: %v", err)
				}
				if !reflect.DeepEqual(cfg, original) || !reflect.DeepEqual(got, original) {
					t.Errorf("failed resolution changed configuration: input=%+v result=%+v", cfg, got)
				}
			})
		}
	}
}

func TestDependencyAvailabilityChecksIndependentlyWithoutRunningPrograms(t *testing.T) {
	path := t.TempDir()
	install := t.TempDir()
	marker := filepath.Join(t.TempDir(), "executed")
	t.Setenv("PATH", path)
	t.Setenv("CONFINE_BWRAP", "")
	t.Setenv("DEPENDENCY_TEST_MARKER", marker)
	stub := func(name string) {
		t.Helper()
		if err := os.WriteFile(name, []byte("#!/bin/sh\n: > \"$DEPENDENCY_TEST_MARKER\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.RestrictedExecConfig{BinaryPath: filepath.Join(install, "configured-confine")}
	check := func(wantConfine, wantBwrap bool) {
		t.Helper()
		confine, bwrap := DependencyAvailability(cfg)
		if confine != wantConfine || bwrap != wantBwrap {
			t.Fatalf("DependencyAvailability = (%v, %v), want (%v, %v)", confine, bwrap, wantConfine, wantBwrap)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("dependency discovery ran a program: marker stat = %v", err)
		}
	}
	check(false, false)
	stub(filepath.Join(path, "bwrap"))
	check(false, true)
	stub(cfg.BinaryPath)
	check(true, true)
	if err := os.Remove(filepath.Join(path, "bwrap")); err != nil {
		t.Fatal(err)
	}
	check(true, false)
	stub(filepath.Join(install, "bwrap"))
	check(true, true)
	t.Setenv("CONFINE_BWRAP", filepath.Join(install, "unusable-override"))
	check(true, false)
	cfg.BwrapPath = filepath.Join(install, "bwrap")
	check(true, true)
	if err := os.Remove(cfg.BinaryPath); err != nil {
		t.Fatal(err)
	}
	check(false, true)
}

func TestResolveDependenciesBwrapPriority(t *testing.T) {
	tests := []struct {
		name        string
		explicit    bool
		environment bool
		bundledKind string
		wantSource  string
		relative    bool
	}{
		{name: "explicit wins", explicit: true, environment: true, wantSource: "explicit"},
		{name: "environment wins", environment: true, wantSource: "environment"},
		{name: "bundled wins", wantSource: "bundled"},
		{name: "PATH only", bundledKind: "missing", wantSource: "PATH"},
		{name: "non-executable bundle yields to PATH", bundledKind: "non-executable", wantSource: "PATH"},
		{name: "directory bundle yields to PATH", bundledKind: "directory", wantSource: "PATH"},
		{name: "broken bundle yields to PATH", bundledKind: "dangling symlink", wantSource: "PATH"},
		{name: "relative explicit path", explicit: true, environment: true, wantSource: "explicit", relative: true},
		{name: "relative environment path", environment: true, wantSource: "environment", relative: true},
	}
	for _, symlink := range []bool{false, true} {
		for _, tc := range tests {
			t.Run(strconv.FormatBool(symlink)+"/"+tc.name, func(t *testing.T) {
				binDir, pathDir := t.TempDir(), t.TempDir()
				binary := filepath.Join(binDir, "confine")
				writeDependencyFile(t, binary, 0o755)
				paths := map[string]string{
					"explicit":    filepath.Join(t.TempDir(), "bwrap"),
					"environment": filepath.Join(t.TempDir(), "bwrap"),
					"bundled":     filepath.Join(binDir, "bwrap"),
					"PATH":        filepath.Join(pathDir, "bwrap"),
				}
				for source, path := range paths {
					if source == "bundled" && tc.bundledKind != "" {
						switch tc.bundledKind {
						case "non-executable":
							writeDependencyFile(t, path, 0o644)
						case "directory":
							if err := os.Mkdir(path, 0o755); err != nil {
								t.Fatal(err)
							}
						case "dangling symlink":
							dependencySymlink(t, path+".missing", path)
						}
						continue
					}
					if symlink {
						writeDependencyFile(t, path+".real", 0o755)
						dependencySymlink(t, filepath.Base(path)+".real", path)
					} else {
						writeDependencyFile(t, path, 0o755)
					}
				}
				t.Setenv("PATH", pathDir)
				t.Setenv("CONFINE_BWRAP", "")
				cfg := config.RestrictedExecConfig{BinaryPath: binary}
				explicit, envPath := paths["explicit"], paths["environment"]
				if tc.relative {
					cwd, err := os.Getwd()
					if err != nil {
						t.Fatal(err)
					}
					explicit, err = filepath.Rel(cwd, explicit)
					if err != nil {
						t.Fatal(err)
					}
					envPath, err = filepath.Rel(cwd, envPath)
					if err != nil {
						t.Fatal(err)
					}
				}
				if tc.explicit {
					cfg.BwrapPath = explicit
				}
				if tc.environment {
					t.Setenv("CONFINE_BWRAP", envPath)
				}
				original := cfg
				got, err := ResolveDependencies(cfg)
				if err != nil {
					t.Fatal(err)
				}
				want := paths[tc.wantSource]
				if tc.wantSource == "bundled" {
					realBinary, err := filepath.EvalSymlinks(binary)
					if err != nil {
						t.Fatal(err)
					}
					want = filepath.Join(filepath.Dir(realBinary), "bwrap")
				}
				if got.BinaryPath != binary || got.BwrapPath != want || !filepath.IsAbs(got.BwrapPath) {
					t.Errorf("paths = (%q, %q), want (%q, %q)", got.BinaryPath, got.BwrapPath, binary, want)
				}
				if !reflect.DeepEqual(cfg, original) {
					t.Error("resolution changed the input configuration")
				}
			})
		}
	}
}

func TestResolveDependenciesUsesRealConfineDirectory(t *testing.T) {
	realDir, linkDir, pathDir := t.TempDir(), t.TempDir(), t.TempDir()
	binary := filepath.Join(realDir, "confine")
	writeDependencyFile(t, binary, 0o755)
	realBwrap := filepath.Join(t.TempDir(), "bwrap")
	writeDependencyFile(t, realBwrap, 0o755)
	dependencySymlink(t, realBwrap, filepath.Join(realDir, "bwrap"))
	link := filepath.Join(linkDir, "confine")
	target, err := filepath.Rel(linkDir, binary)
	if err != nil {
		t.Fatal(err)
	}
	dependencySymlink(t, target, link)
	writeDependencyFile(t, filepath.Join(linkDir, "bwrap"), 0o755)
	writeDependencyFile(t, filepath.Join(pathDir, "bwrap"), 0o755)
	t.Setenv("PATH", pathDir)
	t.Setenv("CONFINE_BWRAP", "")

	got, err := ResolveDependencies(config.RestrictedExecConfig{BinaryPath: link})
	if err != nil {
		t.Fatal(err)
	}
	realBinary, err := filepath.EvalSymlinks(binary)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(filepath.Dir(realBinary), "bwrap")
	if got.BinaryPath != link || got.BwrapPath != want {
		t.Errorf("paths = (%q, %q), want (%q, %q)", got.BinaryPath, got.BwrapPath, link, want)
	}
}

func TestResolveDependenciesPinsPathsWithoutChangingInput(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "confine")
	bwrap := filepath.Join(t.TempDir(), "bwrap")
	writeDependencyFile(t, binary, 0o755)
	writeDependencyFile(t, bwrap+".real", 0o755)
	dependencySymlink(t, filepath.Base(bwrap)+".real", bwrap)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relBinary, err := filepath.Rel(cwd, binary)
	if err != nil {
		t.Fatal(err)
	}
	relBwrap, err := filepath.Rel(cwd, bwrap)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.RestrictedExecConfig{
		BinaryPath: relBinary, BwrapPath: relBwrap, Network: "share",
		ReadonlyPaths: []string{"/readonly"}, WritablePaths: []string{"/writable"}, HiddenPaths: []string{"/hidden"},
	}
	before, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CONFINE_BWRAP", filepath.Join(t.TempDir(), "missing"))
	got, err := ResolveDependencies(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := cfg
	want.BinaryPath, want.BwrapPath = binary, bwrap
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolved configuration = %+v, want %+v", got, want)
	}

	// Later environment changes must not alter the chosen executables.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CONFINE_BWRAP", filepath.Join(t.TempDir(), "different-missing"))
	again, err := ResolveDependencies(got)
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("pinned resolution = %+v, error=%v, want %+v", again, err, got)
	}
	got.ReadonlyPaths[0], got.WritablePaths[0], got.HiddenPaths[0] = "changed", "changed", "changed"
	after, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Errorf("input configuration changed: before=%s after=%s", before, after)
	}
}

func TestResolveDependenciesPATHSkipsNonExecutableCandidates(t *testing.T) {
	for _, name := range []string{"confine", "bwrap"} {
		t.Run(name, func(t *testing.T) {
			first, last := t.TempDir(), t.TempDir()
			writeDependencyFile(t, filepath.Join(first, name), 0o644)
			want := filepath.Join(last, name)
			writeDependencyFile(t, want, 0o755)
			binary := filepath.Join(t.TempDir(), "confine")
			writeDependencyFile(t, binary, 0o755)
			cfg := config.RestrictedExecConfig{BinaryPath: binary}
			if name == "confine" {
				cfg.BinaryPath = ""
				cfg.BwrapPath = filepath.Join(t.TempDir(), "bwrap")
				writeDependencyFile(t, cfg.BwrapPath, 0o755)
			}
			t.Setenv("PATH", first+string(os.PathListSeparator)+last)
			t.Setenv("CONFINE_BWRAP", "")
			got, err := ResolveDependencies(cfg)
			if err != nil {
				t.Fatal(err)
			}
			path := got.BinaryPath
			if name == "bwrap" {
				path = got.BwrapPath
			}
			if path != want {
				t.Errorf("resolved %s = %q, want %q", name, path, want)
			}
		})
	}
}

func TestResolveDependenciesRelativePATH(t *testing.T) {
	for _, name := range []string{"confine", "bwrap"} {
		for _, rejectDot := range []bool{true, false} {
			t.Run(name+"/rejectDot="+strconv.FormatBool(rejectDot), func(t *testing.T) {
				pathDir := t.TempDir()
				want := filepath.Join(pathDir, name)
				writeDependencyFile(t, want, 0o755)
				binary := filepath.Join(t.TempDir(), "confine")
				writeDependencyFile(t, binary, 0o755)
				cfg := config.RestrictedExecConfig{BinaryPath: binary}
				if name == "confine" {
					cfg.BinaryPath = ""
					cfg.BwrapPath = filepath.Join(t.TempDir(), "bwrap")
					writeDependencyFile(t, cfg.BwrapPath, 0o755)
				}
				cwd, err := os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				relative, err := filepath.Rel(cwd, pathDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", relative)
				t.Setenv("CONFINE_BWRAP", "")
				if rejectDot {
					t.Setenv("GODEBUG", "execerrdot=1")
				} else {
					t.Setenv("GODEBUG", "execerrdot=0")
				}
				got, err := ResolveDependencies(cfg)
				if rejectDot {
					var missing *MissingDependencyError
					if !errors.Is(err, exec.ErrDot) || errors.As(err, &missing) {
						t.Fatalf("relative PATH error = %v, want ErrDot without fallback", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				path := got.BinaryPath
				if name == "bwrap" {
					path = got.BwrapPath
				}
				if path != want || !filepath.IsAbs(path) {
					t.Errorf("resolved %s = %q, want absolute %q", name, path, want)
				}
			})
		}
	}
}

func TestResolveDependenciesRejectsUnusableBundleAndPATH(t *testing.T) {
	binDir, pathDir := t.TempDir(), t.TempDir()
	binary := filepath.Join(binDir, "confine")
	writeDependencyFile(t, binary, 0o755)
	writeDependencyFile(t, filepath.Join(binDir, "bwrap"), 0o644)
	writeDependencyFile(t, filepath.Join(pathDir, "bwrap"), 0o644)
	t.Setenv("PATH", pathDir)
	t.Setenv("CONFINE_BWRAP", "")
	_, err := ResolveDependencies(config.RestrictedExecConfig{BinaryPath: binary})
	var missing *MissingDependencyError
	if err == nil || errors.As(err, &missing) {
		t.Fatalf("unusable bundle and PATH must not permit fallback: %v", err)
	}
}

func TestResolveDependenciesPreservesSymlinkParentTraversal(t *testing.T) {
	for _, name := range []string{"confine", "bwrap"} {
		for _, relative := range []bool{false, true} {
			t.Run(name+"/relative="+strconv.FormatBool(relative), func(t *testing.T) {
				realDir, linkDir := t.TempDir(), t.TempDir()
				nested := filepath.Join(realDir, "nested")
				if err := os.Mkdir(nested, 0o755); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(linkDir, "linked")
				dependencySymlink(t, nested, link)
				real := filepath.Join(realDir, name)
				writeDependencyFile(t, real, 0o755)
				if relative {
					cwd, err := os.Getwd()
					if err != nil {
						t.Fatal(err)
					}
					link, err = filepath.Rel(cwd, link)
					if err != nil {
						t.Fatal(err)
					}
				}
				// Join would clean away the traversal this test must preserve.
				path := link + string(filepath.Separator) + ".." + string(filepath.Separator) + name
				cfg := config.RestrictedExecConfig{
					BinaryPath: filepath.Join(t.TempDir(), "confine"),
					BwrapPath:  filepath.Join(t.TempDir(), "bwrap"),
				}
				writeDependencyFile(t, cfg.BinaryPath, 0o755)
				writeDependencyFile(t, cfg.BwrapPath, 0o755)
				if name == "confine" {
					cfg.BinaryPath = path
				} else {
					cfg.BwrapPath = path
				}
				t.Setenv("CONFINE_BWRAP", "")
				t.Setenv("PATH", t.TempDir())
				got, err := ResolveDependencies(cfg)
				if err != nil {
					t.Fatal(err)
				}
				resolved := got.BinaryPath
				if name == "bwrap" {
					resolved = got.BwrapPath
				}
				info, err := os.Stat(resolved)
				if err != nil {
					t.Fatalf("returned path %q is not usable: %v", resolved, err)
				}
				want, err := os.Stat(real)
				if err != nil {
					t.Fatal(err)
				}
				if !filepath.IsAbs(resolved) || !os.SameFile(info, want) {
					t.Errorf("returned path %q does not preserve %q", resolved, real)
				}
			})
		}
	}
}
