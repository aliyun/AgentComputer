//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

func openSourceFile(path string) (*os.File, error) {
	return os.Open(path)
}

func readSecretStream(ctx context.Context, f *os.File) (string, error) {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { f.Close(); close(done) })
	defer func() {
		if !stop() {
			<-done
		}
	}()
	value, err := readSecretLimited(f)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return value, err
}

func readSourceStream(ctx context.Context, f *os.File, origin string) (string, error) {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		f.Close()
		close(done)
	})
	defer func() {
		if !stop() {
			<-done
		}
	}()
	content, err := readLimited(f, origin)
	if ctx.Err() != nil {
		return "", fmt.Errorf("read %s: %w", origin, ctx.Err())
	}
	return content, err
}

var readConsoleInputEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputExW")

type nativeWindowsConsole struct {
	input  windows.Handle // Borrowed; never closed or used by a reader goroutine.
	output windows.Handle // Owned CONOUT$, only opened for confirmation.
}

func readTTYInput(ctx context.Context, f *os.File, hidden bool, limit int) (value string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	defer runtime.KeepAlive(f)
	// NOWAIT avoids blocking if another reader consumes a signaled event.
	if readConsoleInputEx.Find() != nil {
		return "", errors.New("could not prepare Windows console input")
	}
	c := &nativeWindowsConsole{input: windows.Handle(f.Fd()), output: windows.InvalidHandle}
	if !hidden {
		path, _ := windows.UTF16PtrFromString("CONOUT$")
		c.output, err = windows.CreateFile(path, windows.GENERIC_WRITE|windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			return "", errors.New("could not open TTY confirmation output")
		}
		defer func() {
			if windows.CloseHandle(c.output) != nil {
				value, err = "", errors.New("could not close TTY confirmation output")
			}
		}()
	}
	return readWindowsConsole(ctx, c, hidden, limit)
}

func (c *nativeWindowsConsole) mode() (uint32, error) {
	var mode uint32
	err := windows.GetConsoleMode(c.input, &mode)
	return mode, err
}

func (c *nativeWindowsConsole) setMode(mode uint32) error {
	return windows.SetConsoleMode(c.input, mode)
}

func (c *nativeWindowsConsole) wait(milliseconds uint32) (bool, error) {
	result, err := windows.WaitForSingleObject(c.input, milliseconds)
	if err != nil {
		return false, err
	}
	switch result {
	case windows.WAIT_OBJECT_0:
		return true, nil
	case uint32(windows.WAIT_TIMEOUT):
		return false, nil
	default:
		return false, errors.New("unexpected console wait result")
	}
}

func (c *nativeWindowsConsole) readEvent() (windowsInputRecord, bool, error) {
	var record windowsInputRecord
	var count uint32
	ok, _, err := readConsoleInputEx.Call(uintptr(c.input), uintptr(unsafe.Pointer(&record)), 1, uintptr(unsafe.Pointer(&count)), consoleReadNowait)
	if ok == 0 {
		return windowsInputRecord{}, false, err
	}
	return record, count != 0, nil
}

func (c *nativeWindowsConsole) flush() error {
	return windows.FlushConsoleInputBuffer(c.input)
}

func (c *nativeWindowsConsole) echo(text string) error {
	data := utf16.Encode([]rune(text))
	for len(data) > 0 {
		var written uint32
		if err := windows.WriteConsole(c.output, &data[0], uint32(len(data)), &written, nil); err != nil {
			return err
		}
		if written == 0 || written > uint32(len(data)) {
			return errors.New("incomplete console output")
		}
		data = data[written:]
	}
	return nil
}
