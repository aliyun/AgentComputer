//go:build windows

package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	windowsTestKernel       = windows.NewLazySystemDLL("kernel32.dll")
	windowsTestAllocConsole = windowsTestKernel.NewProc("AllocConsole")
	windowsTestFreeConsole  = windowsTestKernel.NewProc("FreeConsole")
	windowsTestWriteInput   = windowsTestKernel.NewProc("WriteConsoleInputW")
	windowsTestReadOutput   = windowsTestKernel.NewProc("ReadConsoleOutputCharacterW")
	windowsTestHandleCount  = windowsTestKernel.NewProc("GetProcessHandleCount")
)

func windowsTestConsole(t *testing.T) (*os.File, windows.Handle) {
	t.Helper()
	// A subprocess-owned console avoids flushing the user's console.
	windowsTestFreeConsole.Call()
	if ok, _, _ := windowsTestAllocConsole.Call(); ok == 0 {
		t.Fatal("could not allocate private Windows test console")
	}
	t.Cleanup(func() { windowsTestFreeConsole.Call() })
	open := func(name string) windows.Handle {
		path, _ := windows.UTF16PtrFromString(name)
		h, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal("could not open private Windows test console")
		}
		return h
	}
	in := os.NewFile(uintptr(open("CONIN$")), "private-test-console")
	out := open("CONOUT$")
	t.Cleanup(func() { in.Close(); windows.CloseHandle(out) })
	return in, out
}

func windowsTestInject(t *testing.T, f *os.File, records []windowsInputRecord) {
	t.Helper()
	if err := windows.FlushConsoleInputBuffer(windows.Handle(f.Fd())); err != nil {
		t.Fatal("could not clear private console")
	}
	for len(records) > 0 {
		var written uint32
		ok, _, _ := windowsTestWriteInput.Call(f.Fd(), uintptr(unsafe.Pointer(&records[0])), uintptr(len(records)), uintptr(unsafe.Pointer(&written)))
		if ok == 0 || written == 0 || written > uint32(len(records)) {
			t.Fatal("could not inject private console events")
		}
		records = records[written:]
	}
}

func windowsTestMode(t *testing.T, h windows.Handle) uint32 {
	t.Helper()
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		t.Fatal("borrowed console closed or unreadable")
	}
	return mode
}

func windowsTestScreen(t *testing.T, out windows.Handle) string {
	t.Helper()
	data := make([]uint16, 512)
	var count uint32
	ok, _, _ := windowsTestReadOutput.Call(uintptr(out), uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), 0, uintptr(unsafe.Pointer(&count)))
	if ok == 0 || count > uint32(len(data)) {
		t.Fatal("could not inspect private console screen")
	}
	return string(utf16.Decode(data[:count]))
}

func windowsTestHandles(t *testing.T) uint32 {
	t.Helper()
	var count uint32
	ok, _, _ := windowsTestHandleCount.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&count)))
	if ok == 0 {
		t.Fatal("could not count Windows process handles")
	}
	return count
}

func TestWindowsSecretConsoleHelper(t *testing.T) {
	mode := os.Getenv("AGC_WINDOWS_TTY_HELPER")
	if mode == "" {
		return
	}
	input, output := windowsTestConsole(t)
	before := windowsTestMode(t, windows.Handle(input.Fd()))
	outputBefore := windowsTestMode(t, output)
	if mode != "direct" {
		parts := strings.Split(mode, "/")
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		text := "temporary-private-input"
		if parts[1] == "ctrl-c" {
			text += "\x03"
		} else if parts[1] == "ctrl-d" {
			text += "\x04"
		} else if parts[1] == "confirm" {
			text = "yx\bes\r"
		}
		windowsTestInject(t, input, windowsTextEvents(text))
		cmd := newRootCommand()
		cmd.SetIn(input)
		cmd.SetArgs([]string{"--server", os.Getenv("AGC_WINDOWS_TTY_SERVER"), "secrets", parts[0], "test-key"})
		err := cmd.ExecuteContext(ctx)
		if parts[1] == "confirm" {
			if err != nil {
				t.Fatal("native delete confirmation failed")
			}
		} else if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("cancelled native console command did not report cancellation")
		}
		if windowsTestMode(t, windows.Handle(input.Fd())) != before || windowsTestMode(t, output) != outputBefore {
			t.Fatal("cancelled command did not restore exact console modes")
		}
		if parts[0] != "delete" && strings.Contains(windowsTestScreen(t, output), "temporary-private-input") {
			t.Fatal("hidden native console command echoed input")
		}
		return
	}

	for _, tt := range []struct {
		name, text, want string
		bad              bool
	}{
		{"unicode", "temporary-private-input=雪\U0001f680\r", "temporary-private-input=雪\U0001f680", false},
		{"edited", "a雪\b\U0001f680\b雪\r", "a雪", false},
		{"clear", "old\x15new\r", "new", false},
		{"max", strings.Repeat("x", 8192) + "\r", strings.Repeat("x", 8192), false},
		{"unicode-max", strings.Repeat("雪", 2730) + "ab\r", strings.Repeat("雪", 2730) + "ab", false},
		{"overflow", strings.Repeat("x", 8193), "", true},
		{"unicode-overflow", strings.Repeat("雪", 2731), "", true},
		{"partial-ctrl-c", "temporary-private-input\x03", "", true},
		{"partial-ctrl-d", "temporary-private-input\x04", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			windowsTestInject(t, input, windowsTextEvents(tt.text+"hidden-paste-suffix"))
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			got, err := readTTYInput(ctx, input, true, 8192)
			if (err != nil) != tt.bad || got != tt.want {
				t.Fatal("native console value, editing or bounds failed")
			}
			if windowsTestMode(t, windows.Handle(input.Fd())) != before || windowsTestMode(t, output) != outputBefore {
				t.Fatal("native console modes were not restored exactly")
			}
			var queued uint32
			if windows.GetNumberOfConsoleInputEvents(windows.Handle(input.Fd()), &queued) != nil || queued != 0 {
				t.Fatal("hidden input left a queued paste suffix")
			}
			screen := windowsTestScreen(t, output)
			if strings.Contains(screen, "temporary-private-input") || strings.Contains(screen, strings.Repeat("x", 32)) || strings.Contains(screen, "hidden-paste-suffix") {
				t.Fatal("native hidden input appeared in console output")
			}
		})
	}

	// Timeouts, with no Enter or reader goroutine, must leave stdin open and
	// restore the mode. Warm timers/runtime before testing repeated resource use.
	cancelRead := func(hidden bool) {
		windowsTestInject(t, input, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		started := time.Now()
		got, err := readTTYInput(ctx, input, hidden, 8192)
		cancel()
		if got != "" || !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 500*time.Millisecond {
			t.Fatal("native idle cancellation needed Enter or exceeded its deadline")
		}
		if windowsTestMode(t, windows.Handle(input.Fd())) != before || windowsTestMode(t, output) != outputBefore {
			t.Fatal("idle cancellation changed console modes or closed stdin")
		}
	}
	cancelRead(true)
	cancelRead(false)
	handles, goroutines := windowsTestHandles(t), runtime.NumGoroutine()
	for i := 0; i < 16; i++ {
		cancelRead(i%2 == 0)
	}
	if windowsTestHandles(t) > handles || runtime.NumGoroutine() > goroutines {
		t.Fatal("repeated native console cancellation leaked handles or readers")
	}

	// Exercise the real extended-mode write mask, including saved QuickEdit
	// modes without ENABLE_EXTENDED_FLAGS, not merely an equality-only mock.
	setMode := func(mode uint32) error { return windows.SetConsoleMode(windows.Handle(input.Fd()), mode) }
	for _, extended := range []bool{false, true} {
		mode := before | consoleQuickEdit | 0x20
		if extended {
			mode |= consoleExtendedFlags
		} else {
			mode &^= consoleExtendedFlags
		}
		if restoreWindowsConsoleMode(setMode, mode) != nil {
			t.Fatal("could not prepare extended console mode regression")
		}
		saved := windowsTestMode(t, windows.Handle(input.Fd()))
		windowsTestInject(t, input, windowsTextEvents("x\r"))
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		got, err := readTTYInput(ctx, input, true, 8192)
		cancel()
		if err != nil || got != "x" || windowsTestMode(t, windows.Handle(input.Fd())) != saved {
			t.Fatal("native extended console flags were not restored")
		}
		if restoreWindowsConsoleMode(setMode, before) != nil {
			t.Fatal("could not restore regression baseline mode")
		}
	}

	windowsTestInject(t, input, windowsTextEvents("yx\bes\r"))
	if err := windows.SetConsoleCursorPosition(output, windows.Coord{}); err != nil {
		t.Fatal("could not position confirmation echo test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if got, err := readTTYInput(ctx, input, false, 64); err != nil || got != "yes" || !strings.HasPrefix(windowsTestScreen(t, output), "yes") {
		t.Fatal("native confirmation did not read, edit and echo normally")
	}
	if windowsTestMode(t, windows.Handle(input.Fd())) != before || windowsTestMode(t, output) != outputBefore {
		t.Fatal("confirmation did not restore console modes")
	}
}

func runWindowsSecretConsole(t *testing.T, mode, server string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsSecretConsoleHelper$")
	cmd.Env = append(os.Environ(), "AGC_WINDOWS_TTY_HELPER="+mode, "AGC_WINDOWS_TTY_SERVER="+server)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("private Windows console regression (%s): %v %s", mode, err, output)
	}
}

func TestWindowsSecretNativeConsole(t *testing.T) {
	runWindowsSecretConsole(t, "direct", "")
}

func TestWindowsSecretNativeDeleteConfirmation(t *testing.T) {
	info := cliSecretInfo()
	srv := scriptedServer(t, []httpStep{
		secretCapsReply(t), responseStep(t, "GET", "/secrets/test-key", info),
		{"DELETE", "/secrets/test-key", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-Match") != info.ETag {
				t.Error("native confirmation lost the exact ETag")
			}
			w.WriteHeader(http.StatusNoContent)
		}},
	})
	runWindowsSecretConsole(t, "delete/confirm", srv.URL)
}

func TestWindowsSecretNativeCancellationNoWrites(t *testing.T) {
	for _, action := range []string{"create", "update", "delete"} {
		for _, stimulus := range []string{"ctrl-c", "ctrl-d", "context"} {
			t.Run(action+"/"+stimulus, func(t *testing.T) {
				var steps []httpStep
				if action == "delete" {
					steps = []httpStep{secretCapsReply(t), responseStep(t, "GET", "/secrets/test-key", cliSecretInfo())}
				}
				// The scripted server rejects every management write (and every
				// request at all for create/update) after input cancellation.
				srv := scriptedServer(t, steps)
				runWindowsSecretConsole(t, action+"/"+stimulus, srv.URL)
			})
		}
	}
}
