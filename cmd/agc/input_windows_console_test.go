//go:build windows

package main

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"
	"unsafe"
)

// Explicit go test file lists exercise the Windows loop on Unix.
type fakeWindowsConsole struct {
	t        *testing.T
	original uint32
	current  uint32
	records  []windowsInputRecord
	changes  []uint32
	calls    []string
	output   string
	waits    int
	timeouts int
	stale    bool
	fail     string
	hook     func(string)
}

func newFakeWindowsConsole(t *testing.T, text string) *fakeWindowsConsole {
	mode := uint32(0x1000 | consoleProcessedInput | consoleLineInput | consoleEchoInput | consoleQuickEdit | consoleExtendedFlags | consoleVirtualInput)
	return &fakeWindowsConsole{t: t, original: mode, current: mode, records: windowsTextEvents(text)}
}

func windowsKey(char uint16, repeat uint16) windowsInputRecord {
	return windowsInputRecord{Type: consoleKeyEvent, Key: windowsKeyEvent{Down: 1, Repeat: repeat, Char: char}}
}

func windowsTextEvents(text string) []windowsInputRecord {
	var records []windowsInputRecord
	for _, ch := range utf16.Encode([]rune(text)) {
		records = append(records, windowsKey(ch, 1))
	}
	return records
}

func (c *fakeWindowsConsole) call(name string) error {
	c.calls = append(c.calls, name)
	if c.hook != nil {
		c.hook(name)
	}
	if c.fail == name {
		return errors.New("temporary-private-input")
	}
	return nil
}

func (c *fakeWindowsConsole) mode() (uint32, error) {
	return c.current, c.call("mode")
}

func (c *fakeWindowsConsole) setMode(mode uint32) error {
	name := "prepare"
	if mode == c.original {
		name = "restore"
	}
	c.changes = append(c.changes, mode)
	// Simulate even a failing API having changed some state.
	c.current = mode
	return c.call(name)
}

func (c *fakeWindowsConsole) wait(milliseconds uint32) (bool, error) {
	if milliseconds == 0 || milliseconds > consolePollMillis {
		c.t.Fatal("console wait is not bounded")
	}
	c.waits++
	err := c.call("wait")
	if err == nil && c.timeouts > 0 {
		c.timeouts--
		return false, nil
	}
	if err == nil && len(c.records) == 0 && !c.stale {
		c.t.Fatal("unexpected wait without events or cancellation")
	}
	return true, err
}

func (c *fakeWindowsConsole) readEvent() (windowsInputRecord, bool, error) {
	err := c.call("read")
	if err != nil {
		return windowsInputRecord{}, false, err
	}
	if c.stale {
		c.stale = false
		return windowsInputRecord{}, false, nil
	}
	r := c.records[0]
	c.records = c.records[1:]
	return r, true, nil
}

func (c *fakeWindowsConsole) flush() error {
	c.records = nil
	return c.call("flush")
}

func (c *fakeWindowsConsole) echo(text string) error {
	c.output += text
	return c.call("echo")
}

func checkWindowsRestored(t *testing.T, c *fakeWindowsConsole, hidden bool) {
	t.Helper()
	if c.current != c.original || len(c.changes) != 2 || c.changes[1] != c.original {
		t.Fatal("console mode was not restored exactly")
	}
	want := c.original&^(consoleProcessedInput|consoleLineInput|consoleEchoInput|consoleQuickEdit|consoleVirtualInput) | consoleExtendedFlags
	if c.changes[0] != want {
		t.Fatal("console input mode did not disable echo, line, processed, VT and QuickEdit")
	}
	if hidden {
		if c.output != "" || len(c.records) != 0 {
			t.Fatal("hidden input echoed or left a queued suffix")
		}
		if !reflect.DeepEqual(c.calls[len(c.calls)-2:], []string{"flush", "restore"}) {
			t.Fatal("hidden input must be flushed before restoring echo")
		}
	}
}

func TestWindowsConsoleExtendedModeRestoration(t *testing.T) {
	for _, extended := range []bool{false, true} {
		mode := uint32(consoleProcessedInput | consoleLineInput | consoleEchoInput | consoleQuickEdit | 0x20)
		if extended {
			mode |= consoleExtendedFlags
		}
		for _, failCall := range []int{0, 1, 2} {
			var calls []uint32
			current := uint32(consoleExtendedFlags | 0x20)
			set := func(next uint32) error {
				calls = append(calls, next)
				if len(calls) == failCall {
					return errors.New("set mode failed")
				}
				// Model Win32's requirement for the extended write mask when
				// changing QuickEdit/insert, instead of blindly assigning bits.
				if next&consoleExtendedFlags == 0 {
					next = next&^(consoleQuickEdit|0x20) | current&(consoleQuickEdit|0x20)
				}
				current = next
				return nil
			}
			err := restoreWindowsConsoleMode(set, mode)
			wantCalls := []uint32{mode | consoleExtendedFlags, mode}
			if extended {
				wantCalls = []uint32{mode}
			}
			if !reflect.DeepEqual(calls, wantCalls) || (err != nil) != (failCall > 0 && failCall <= len(wantCalls)) {
				t.Fatal("extended restoration did not attempt every required mode or report failure")
			}
			if err == nil && current != mode {
				t.Fatal("QuickEdit, insert or extended flags were not restored exactly")
			}
		}
	}
}

func TestWindowsConsoleRecordABI(t *testing.T) {
	var r windowsInputRecord
	if unsafe.Sizeof(r) != 20 || unsafe.Offsetof(r.Key) != 4 || unsafe.Sizeof(r.Key) != 16 || unsafe.Offsetof(r.Key.Char) != 10 || unsafe.Offsetof(r.Key.Control) != 12 {
		t.Fatal("incorrect Win32 INPUT_RECORD/KEY_EVENT_RECORD layout")
	}
}

func TestWindowsConsoleUnicodeAndEditing(t *testing.T) {
	for _, tt := range []struct {
		name, input, want string
	}{
		{"spaces", "  temporary-input=雪  \r", "  temporary-input=雪  "},
		{"astral", "x\U0001f680雪\n", "x\U0001f680雪"},
		{"backspace", "a雪\b\U0001f680\b雪\r", "a雪"},
		{"delete", "a雪\x7fb\r", "ab"},
		{"clear", "temporary-input=雪\x15done\r", "done"},
		{"empty-edit", "\b\x7f\x15x\r", "x"},
		{"empty", "\r", ""},
		{"max-ascii", strings.Repeat("x", 8192) + "\r", strings.Repeat("x", 8192)},
		{"max-unicode", strings.Repeat("雪", 2730) + "ab\r", strings.Repeat("雪", 2730) + "ab"},
		{"max-astral", strings.Repeat("\U0001f680", 2048) + "\r", strings.Repeat("\U0001f680", 2048)},
		{"edit-at-limit", strings.Repeat("x", 8192) + "\b雪\bq\r", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newFakeWindowsConsole(t, tt.input+"must-not-be-re-echoed")
			got, err := readWindowsConsole(context.Background(), c, true, 8192)
			if tt.name == "edit-at-limit" {
				if err == nil || got != "" {
					t.Fatal("UTF-8 byte overflow after editing was accepted")
				}
			} else if err != nil || got != tt.want {
				t.Fatal("Unicode, byte preservation, editing or Enter handling failed")
			}
			checkWindowsRestored(t, c, true)
		})
	}
}

func TestWindowsConsoleInvalidAndBounds(t *testing.T) {
	for name, records := range map[string][]windowsInputRecord{
		"ascii-overflow":    {windowsKey('x', 8193)},
		"unicode-overflow":  {windowsKey('雪', 2731)},
		"astral-overflow":   {windowsKey(0xd83d, 2049), windowsKey(0xde80, 2049)},
		"lone-low":          {windowsKey(0xdc00, 1)},
		"double-high":       {windowsKey(0xd800, 1), windowsKey(0xd800, 1)},
		"high-enter":        {windowsKey(0xd800, 1), windowsKey('\r', 1)},
		"high-bmp":          {windowsKey(0xd800, 1), windowsKey('x', 1)},
		"mismatched-repeat": {windowsKey(0xd800, 2), windowsKey(0xdc00, 1)},
		"nul-ctrl-space":    {{Type: consoleKeyEvent, Key: windowsKeyEvent{Down: 1, Repeat: 1, Key: 0x20, Control: 8}}},
		"nul-ctrl-at":       {{Type: consoleKeyEvent, Key: windowsKeyEvent{Down: 1, Repeat: 1, Key: 0x32, Control: 8}}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeWindowsConsole(t, "")
			c.records = records
			got, err := readWindowsConsole(context.Background(), c, true, 8192)
			if got != "" || err == nil || strings.Contains(err.Error(), "temporary-private-input") {
				t.Fatal("invalid input was not safely rejected")
			}
			checkWindowsRestored(t, c, true)
		})
	}
}

func TestWindowsConsoleEventFilteringAndRepeats(t *testing.T) {
	c := newFakeWindowsConsole(t, "")
	c.stale = true // Another stdin consumer stole the event after the wait.
	c.timeouts = 2
	c.records = []windowsInputRecord{
		{Type: 2, Key: windowsKeyEvent{Down: 1, Repeat: 1, Char: 'z'}},
		{Type: consoleKeyEvent, Key: windowsKeyEvent{Repeat: 1, Char: 'z'}},
		windowsKey('z', 0), windowsKey(0, 1),
		windowsKey('x', 3), windowsKey(8, 2),
		windowsKey(0xd83d, 2), windowsKey(0xde80, 2),
		windowsKey(8, 1), windowsKey('\r', 1),
	}
	got, err := readWindowsConsole(context.Background(), c, true, 8192)
	if err != nil || got != "x\U0001f680" {
		t.Fatal("stale waits, event filtering or repeats failed")
	}
	checkWindowsRestored(t, c, true)
	for _, control := range []uint32{4 | 1, 8 | 2} {
		c := newFakeWindowsConsole(t, "")
		c.records = []windowsInputRecord{{Type: consoleKeyEvent, Key: windowsKeyEvent{Down: 1, Repeat: 1, Char: 'é', Key: 'C', Control: control}}, windowsKey('\r', 1)}
		if got, err := readWindowsConsole(context.Background(), c, true, 8192); err != nil || got != "é" {
			t.Fatal("AltGr incorrectly cancelled input")
		}
	}
	for _, edit := range []uint16{8, 21} {
		c := newFakeWindowsConsole(t, "")
		c.records = []windowsInputRecord{windowsKey(0xd800, 1), windowsKey(edit, 1), windowsKey('x', 1), windowsKey('\r', 1)}
		if got, err := readWindowsConsole(context.Background(), c, true, 8192); err != nil || got != "x" {
			t.Fatal("editing a pending surrogate failed")
		}
	}
}

func TestWindowsConsoleControlCancellation(t *testing.T) {
	for _, hidden := range []bool{true, false} {
		for _, record := range []windowsInputRecord{
			windowsKey(3, 1), windowsKey(4, 1),
			{Type: consoleKeyEvent, Key: windowsKeyEvent{Down: 1, Repeat: 1, Key: 'C', Control: 4}},
			{Type: consoleKeyEvent, Key: windowsKeyEvent{Down: 1, Repeat: 1, Key: 'D', Control: 8}},
		} {
			c := newFakeWindowsConsole(t, "partial")
			c.records = append(c.records, record)
			got, err := readWindowsConsole(context.Background(), c, hidden, 8192)
			if got != "" || !errors.Is(err, context.Canceled) {
				t.Fatal("Ctrl-C/Ctrl-D submitted partial input")
			}
			checkWindowsRestored(t, c, hidden)
		}
	}
}

func TestWindowsConsoleContextCancellation(t *testing.T) {
	for _, phase := range []string{"before", "prepare", "wait", "read", "echo", "restore"} {
		for _, hidden := range []bool{true, false} {
			if phase == "echo" && hidden {
				continue
			}
			c := newFakeWindowsConsole(t, "\r")
			ctx, cancel := context.WithCancel(context.Background())
			c.hook = func(name string) {
				if name == phase {
					cancel()
				}
			}
			if phase == "before" {
				cancel()
			}
			got, err := readWindowsConsole(ctx, c, hidden, 8192)
			cancel()
			if got != "" || !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation at %s returned a line", phase)
			}
			if phase == "before" {
				if len(c.calls) != 0 {
					t.Fatal("pre-cancelled input changed console state")
				}
			} else {
				checkWindowsRestored(t, c, hidden)
			}
		}
	}
	before := runtime.NumGoroutine()
	for i := 0; i < 100; i++ {
		c := newFakeWindowsConsole(t, "")
		c.stale = true
		ctx, cancel := context.WithCancel(context.Background())
		c.hook = func(name string) {
			if name == "wait" {
				cancel() // No Enter and no blocked reader are needed to exit.
			}
		}
		got, err := readWindowsConsole(ctx, c, true, 8192)
		cancel()
		if got != "" || !errors.Is(err, context.Canceled) {
			t.Fatal("idle cancellation failed")
		}
		checkWindowsRestored(t, c, true)
	}
	if runtime.NumGoroutine() > before {
		t.Fatal("Windows event loop leaked goroutines")
	}
}

func TestWindowsConsoleFailuresRestoreWithoutValue(t *testing.T) {
	for _, phase := range []string{"mode", "prepare", "wait", "read", "flush", "restore", "echo"} {
		c := newFakeWindowsConsole(t, "temporary-private-input\r")
		c.fail = phase
		hidden := phase != "echo"
		got, err := readWindowsConsole(context.Background(), c, hidden, 8192)
		if got != "" || err == nil || strings.Contains(err.Error(), "temporary-private-input") {
			t.Fatalf("unsafe console failure at %s", phase)
		}
		if phase != "mode" && c.current != c.original {
			t.Fatal("failure skipped exact mode restoration")
		}
		if hidden && phase != "mode" && phase != "prepare" && c.output != "" {
			t.Fatal("hidden input failure echoed its value")
		}
	}
}

func TestWindowsConsoleConfirmation(t *testing.T) {
	for _, text := range []string{"y\r", "yes\r", "no\x15yes\r", "yx\bes\r", "N\r"} {
		c := newFakeWindowsConsole(t, text)
		got, err := readWindowsConsole(context.Background(), c, false, 64)
		if err != nil || (got != "y" && got != "yes" && got != "N") || !strings.HasSuffix(c.output, "\r\n") {
			t.Fatal("normal echoed confirmation failed")
		}
		checkWindowsRestored(t, c, false)
		for _, call := range c.calls {
			if call == "flush" {
				t.Fatal("confirmation discarded borrowed input after Enter")
			}
		}
	}
	c := newFakeWindowsConsole(t, strings.Repeat("y", 65))
	if got, err := readWindowsConsole(context.Background(), c, false, 64); got != "" || err == nil {
		t.Fatal("confirmation exceeded its byte bound")
	}
}
