//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func TestSecretTTYHelper(t *testing.T) {
	mode := os.Getenv("AGC_SECRET_TTY_HELPER")
	if mode == "" {
		return
	}
	if mode == "create" || mode == "update" || mode == "delete" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		cmd := newRootCommand()
		cmd.SetArgs([]string{"--server", os.Getenv("AGC_SECRET_TTY_SERVER"), "secrets", mode, "test-key"})
		err := cmd.ExecuteContext(ctx)
		stop()
		if err != nil {
			os.Exit(report(err))
		}
		os.Exit(0)
	}
	if mode == "restore-failure" {
		testTTYRestoreFailure(t)
	} else if mode == "repeat" {
		fd := int(os.Stdin.Fd())
		before, err := term.GetState(fd)
		if err != nil {
			os.Exit(2)
		}
		flags, _ := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		// The first timer lazily initializes runtime poll descriptors (also
		// under -race). Warm it up before measuring per-read resource growth.
		warmCtx, warmCancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		warmValue, warmErr := readTTYInput(warmCtx, os.Stdin, true, 8192)
		warmCancel()
		if warmValue != "" || !errors.Is(warmErr, context.DeadlineExceeded) {
			os.Exit(2)
		}
		goroutines := runtime.NumGoroutine()
		descriptors, descriptorErr := os.ReadDir("/dev/fd")
		for i := 0; i < 24; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			value, err := readTTYInput(ctx, os.Stdin, true, 8192)
			cancel()
			after, stateErr := term.GetState(fd)
			afterFlags, flagsErr := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
			if value != "" || !errors.Is(err, context.DeadlineExceeded) || stateErr != nil || flagsErr != nil || !reflect.DeepEqual(before, after) || flags != afterFlags {
				os.Exit(2)
			}
		}
		if runtime.NumGoroutine() > goroutines {
			os.Exit(2)
		}
		afterDescriptors, afterDescriptorErr := os.ReadDir("/dev/fd")
		if descriptorErr == nil && (afterDescriptorErr != nil || len(afterDescriptors) != len(descriptors)) {
			os.Exit(2)
		}
	} else {
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		value, err := readSecretInput(cmd, "", false)
		expected := "temporary-tty-value=雪"
		if mode == "max" {
			expected = strings.Repeat("x", 8192)
		}
		if mode == "oversize" || mode == "empty" || mode == "invalid" {
			if err == nil || value != "" || strings.Contains(err.Error(), "temporary-tty-value") {
				os.Exit(2)
			}
		} else if err != nil || value != expected {
			os.Exit(2)
		}
	}
	os.Stdout.WriteString("TTY_OK\n")
	os.Exit(0)
}

type ttyReadHookContext struct {
	context.Context
	beforeRead func()
	checks     int
}

func (c *ttyReadHookContext) Err() error {
	c.checks++
	// The first check is on entry; the second is after entering raw mode.
	if c.checks == 2 {
		c.beforeRead()
	}
	return c.Context.Err()
}

func testTTYRestoreFailure(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if _, err := w.WriteString("temporary-tty-value\n"); err != nil {
		t.Fatal(err)
	}
	ctx := &ttyReadHookContext{Context: context.Background(), beforeRead: func() {
		// Swap only the helper's stdin: reading and fcntl still work, but
		// restoring terminal attributes on the pipe must fail.
		if err := unix.Dup2(int(r.Fd()), int(os.Stdin.Fd())); err != nil {
			t.Fatal(err)
		}
	}}
	value, err := readTTYInput(ctx, os.Stdin, true, 8192)
	if value != "" || err == nil || err.Error() != "could not restore TTY terminal state" {
		t.Fatal("expected a terminal restore error and no value")
	}
}

// Keep a controlling session leader alive after the CLI exits: macOS otherwise
// revokes the slave before we can verify exact termios restoration and echo.
// All captured terminal output stays inside this script, including on failure.
const secretTTYScript = `import fcntl, json, os, pty, select, signal, subprocess, sys, termios, time
holder_source = r'''
import json, os, signal, sys
status, ack = int(sys.argv[1]), int(sys.argv[2])
r, w = os.pipe()
pid = os.fork()
if pid == 0:
    os.close(w)
    os.close(status)
    os.close(ack)
    os.setpgid(0, 0)
    os.read(r, 1)
    os.close(r)
    os.execv(sys.argv[3], sys.argv[3:])
os.close(r)
os.setpgid(pid, pid)
old = signal.signal(signal.SIGTTOU, signal.SIG_IGN)
os.tcsetpgrp(0, pid)
signal.signal(signal.SIGTTOU, old)
os.write(status, (json.dumps({'pid': pid}) + '\n').encode())
os.write(w, b'1')
os.close(w)
_, code = os.waitpid(pid, 0)
os.write(status, (json.dumps({'code': os.waitstatus_to_exitcode(code)}) + '\n').encode())
os.read(ack, 1)
'''
mode, stimulus = sys.argv[2:4]
master, slave = pty.openpty()
original = termios.tcgetattr(slave)
# macOS adds a read-only F_GETFL bit after any slave write. Establish that
# output baseline before snapshotting, rather than mistaking it for a leak.
os.write(slave, b'NONSECRET_PTY_BASELINE\n')
flags = fcntl.fcntl(slave, fcntl.F_GETFL)
status_r, status_w = os.pipe()
ack_r, ack_w = os.pipe()
def control():
    os.setsid()
    fcntl.ioctl(0, termios.TIOCSCTTY, 0)
env = dict(os.environ, AGC_SECRET_TTY_HELPER=mode, AGC_SECRET_TTY_SERVER=sys.argv[4])
holder = subprocess.Popen([sys.executable, '-c', holder_source, str(status_w), str(ack_r),
    sys.argv[1], '-test.run=^TestSecretTTYHelper$'], stdin=slave, stdout=slave, stderr=slave,
    env=env, preexec_fn=control, pass_fds=(status_w, ack_r))
os.close(status_w)
os.close(ack_r)
pid, code, pending, output = None, None, b'', b''
def pump(timeout):
    global pid, code, pending, output
    for fd in select.select([master, status_r], [], [], timeout)[0]:
        block = os.read(fd, 65536)
        assert block, 'PTY/status closed unexpectedly'
        if fd == master:
            output += block
        else:
            pending += block
            while b'\n' in pending:
                line, pending = pending.split(b'\n', 1)
                doc = json.loads(line)
                pid = doc.get('pid', pid)
                code = doc.get('code', code)
try:
    deadline = time.monotonic() + 10
    if mode not in ('repeat', 'restore-failure'):
        prompt = b'[y/N]: ' if mode == 'delete' else b'Secret value (hidden; multiline values require file/stdin): '
        while prompt not in output or pid is None:
            assert time.monotonic() < deadline, 'TTY prompt missing'
            pump(0.01)
        if mode == 'delete':
            assert termios.tcgetattr(slave)[3] & termios.ECHO, 'confirmation echo disabled'
        else:
            while termios.tcgetattr(slave)[3] & termios.ECHO:
                assert time.monotonic() < deadline, 'hidden echo still enabled'
                pump(0.005)
        assert os.tcgetpgrp(master) == pid, 'CLI is not foreground controlling TTY'
        if stimulus in ('ctrl_c', 'ctrl_d', 'partial_ctrl_d', 'partial_ctrl_c', 'sigint', 'sigterm'):
            if stimulus.startswith('partial_'):
                os.write(master, b'temporary-tty-value=partial')
            if stimulus.endswith('ctrl_c'):
                os.write(master, b'\x03')
            elif stimulus.endswith('ctrl_d'):
                os.write(master, b'\x04')
            else:
                os.kill(pid, signal.SIGINT if stimulus == 'sigint' else signal.SIGTERM)
        else:
            payload = 'temporary-tty-value=雪\n'.encode()
            if mode == 'max': payload = b'x' * 8192 + b'\r'
            if mode == 'oversize': payload = b'x' * 8193
            if mode == 'empty': payload = b'\n'
            if mode == 'invalid': payload = b'temporary-tty-value=\x00\xff\n'
            if mode == 'edited': payload = 'temporary-tty-value=雪'.encode() + b'\x7f' + '雪\r'.encode()
            # Stream large lines in small chunks; draining is unnecessary because
            # hidden input never echoes. No value appears in assertion messages.
            for offset in range(0, len(payload), 128):
                os.write(master, payload[offset:offset+128])
    deadline = time.monotonic() + (8 if mode == 'repeat' else 2)
    while code is None:
        assert time.monotonic() < deadline, 'TTY input failed to exit within deadline'
        pump(0.01)
    # Drain bytes written before waitpid reported exit.
    while select.select([master], [], [], 0)[0]: pump(0)
    if mode == 'restore-failure':
        # The helper's cleanup targeted the replacement descriptor.
        termios.tcsetattr(slave, termios.TCSAFLUSH, original)
        fcntl.fcntl(slave, fcntl.F_SETFL, flags)
    assert code == (255 if mode in ('create', 'update', 'delete') else 0), 'unexpected CLI exit code'
    assert termios.tcgetattr(slave) == original, 'terminal attributes not restored'
    assert fcntl.fcntl(slave, fcntl.F_GETFL) == flags, 'descriptor flags not restored'
    if mode != 'delete':
        assert b'temporary-tty-value' not in output, 'hidden value appeared in terminal output'
        assert b'x' * 32 not in output, 'large hidden value appeared in output'
    if mode not in ('create', 'update', 'delete'):
        assert b'TTY_OK' in output, 'helper validation failed'
    os.write(master, b'NONSECRET_ECHO_PROBE\n')
    deadline = time.monotonic() + 0.5
    while b'NONSECRET_ECHO_PROBE' not in output:
        assert time.monotonic() < deadline, 'post-exit echo probe failed'
        pump(0.01)
    print('PTY_OK: exit deadline, exact termios/descriptor restore, echo probe, safe output')
finally:
    if pid is not None and code is None:
        os.killpg(pid, signal.SIGKILL)
    os.write(ack_w, b'1')
    holder.wait(timeout=5)
    for fd in (master, slave, status_r, ack_w): os.close(fd)
`

func runSecretPTY(t *testing.T, mode, stimulus, server string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is needed to allocate a test PTY")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-c", secretTTYScript, os.Args[0], mode, stimulus, server)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("PTY regression (%s/%s): %v %s", mode, stimulus, err, output)
	}
}

func TestSecretHiddenTTY(t *testing.T) {
	for _, mode := range []string{"read", "max", "oversize", "empty", "invalid", "edited", "repeat", "restore-failure"} {
		t.Run(mode, func(t *testing.T) { runSecretPTY(t, mode, "line", "") })
	}
}

func TestSecretTTYCancellation(t *testing.T) {
	for _, action := range []string{"create", "update", "delete"} {
		for _, stimulus := range []string{"ctrl_c", "ctrl_d", "sigint", "sigterm", "partial_ctrl_c", "partial_ctrl_d"} {
			// Canonical confirmation handles EOF only at the start of a line;
			// partial hidden values, however, must never be submitted by Ctrl-D.
			if action == "delete" && strings.HasPrefix(stimulus, "partial_") {
				continue
			}
			t.Run(fmt.Sprintf("%s/%s", action, stimulus), func(t *testing.T) {
				var steps []httpStep
				if action == "delete" {
					steps = []httpStep{secretCapsReply(t), responseStep(t, "GET", "/secrets/test-key", cliSecretInfo())}
				}
				// Any write (or any request at all for create/update) fails the
				// scripted server: cancelling input must stay before the write.
				srv := scriptedServer(t, steps)
				runSecretPTY(t, action, stimulus, srv.URL)
			})
		}
	}
}

func TestSecretPipeCancellationAndBounds(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	before, _ := unix.FcntlInt(r.Fd(), unix.F_GETFL, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := readSecretStream(ctx, r); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("secret input did not cancel: %v", err)
	}
	after, _ := unix.FcntlInt(r.Fd(), unix.F_GETFL, 0)
	if before != after {
		t.Fatal("secret input changed borrowed descriptor flags")
	}
	written := make(chan error, 1)
	go func() { _, err := w.WriteString(strings.Repeat("x", 8193)); written <- err }()
	if _, err := readSecretStream(context.Background(), r); err == nil {
		t.Fatal("oversized open pipe accepted")
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
}

func TestSourceFIFOWithoutWriterCancels(t *testing.T) {
	name := filepath.Join(t.TempDir(), "source.fifo")
	if err := unix.Mkfifo(name, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := readSourceFile(ctx, name)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("FIFO without writer: %v", err)
		}
	case <-time.After(2 * time.Second):
		// Release a regressed blocking open/read before failing the test.
		if fd, err := unix.Open(name, unix.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
			unix.Close(fd)
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("FIFO reader did not stop after releasing writer")
		}
		t.Fatal("source FIFO open/read ignored cancellation")
	}
}

func TestSourcePipeEOFAndCancellationRestoreFlags(t *testing.T) {
	for _, cancelRead := range []bool{false, true} {
		t.Run(map[bool]string{false: "EOF", true: "cancellation"}[cancelRead], func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			fd := r.Fd()
			before, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.WriteString("echo source\n"); err != nil {
				t.Fatal(err)
			}
			if !cancelRead {
				w.Close()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			type result struct {
				content string
				err     error
			}
			done := make(chan result, 1)
			go func() {
				content, err := readSourceStream(ctx, r, "stdin")
				done <- result{content, err}
			}()
			select {
			case got := <-done:
				if cancelRead {
					if !errors.Is(got.err, context.DeadlineExceeded) {
						t.Fatalf("open pipe: %v", got.err)
					}
				} else if got.err != nil || got.content != "echo source\n" {
					t.Fatalf("EOF: %q, %v", got.content, got.err)
				}
			case <-time.After(2 * time.Second):
				w.Close()
				<-done
				t.Fatal("source pipe read ignored cancellation")
			}
			after, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
			if err != nil || before != after {
				t.Fatalf("stdin flags changed: %x -> %x (%v)", before, after, err)
			}
		})
	}
}
