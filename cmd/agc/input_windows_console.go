//go:build windows

package main

import (
	"context"
	"errors"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	consoleProcessedInput = 0x0001
	consoleLineInput      = 0x0002
	consoleEchoInput      = 0x0004
	consoleQuickEdit      = 0x0040
	consoleExtendedFlags  = 0x0080
	consoleVirtualInput   = 0x0200
	consoleAltPressed     = 0x0003
	consoleCtrlPressed    = 0x000c
	consoleKeyEvent       = 0x0001
	consoleReadNowait     = 0x0002
	consolePollMillis     = 100
)

// Match KEY_EVENT_RECORD and INPUT_RECORD's 16-byte union.
type windowsKeyEvent struct {
	Down    uint32
	Repeat  uint16
	Key     uint16
	Scan    uint16
	Char    uint16
	Control uint32
}

type windowsInputRecord struct {
	Type uint16
	_    uint16
	Key  windowsKeyEvent
}

type windowsConsole interface {
	mode() (uint32, error)
	setMode(uint32) error
	wait(uint32) (bool, error)
	readEvent() (windowsInputRecord, bool, error) // Must never block, even after a stale wait.
	flush() error
	echo(string) error // Used only for nonsecret confirmation.
}

// Restore extended settings before their write-mask bit to preserve QuickEdit.
func restoreWindowsConsoleMode(set func(uint32) error, mode uint32) error {
	var extendedErr error
	if mode&consoleExtendedFlags == 0 {
		extendedErr = set(mode | consoleExtendedFlags)
	}
	if err := set(mode); err != nil {
		return err
	}
	return extendedErr
}

func readWindowsConsole(ctx context.Context, c windowsConsole, hidden bool, limit int) (value string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if limit < 0 {
		return "", errors.New("invalid TTY input limit")
	}
	original, err := c.mode()
	if err != nil {
		return "", errors.New("could not prepare TTY input")
	}
	// Manual input disables QuickEdit pauses and processed Ctrl-C.
	mode := original &^ (consoleProcessedInput | consoleLineInput | consoleEchoInput | consoleQuickEdit | consoleVirtualInput)
	mode |= consoleExtendedFlags
	if err := c.setMode(mode); err != nil {
		// Even a failed preparation must attempt exact restoration.
		if restoreWindowsConsoleMode(c.setMode, original) != nil {
			return "", errors.New("could not restore TTY terminal state")
		}
		return "", errors.New("could not prepare TTY input")
	}
	defer func() {
		// Discard queued hidden paste before the next reader can re-echo it.
		if hidden && c.flush() != nil {
			value, err = "", errors.New("could not clear hidden TTY input")
		}
		if restoreWindowsConsoleMode(c.setMode, original) != nil {
			value, err = "", errors.New("could not restore TTY terminal state")
		}
		if ctx.Err() != nil && err == nil {
			value, err = "", ctx.Err()
		}
	}()

	line := make([]rune, 0, limit)
	bytes := 0
	var high, highRepeat uint16
	writeEcho := func(text string) error {
		if !hidden && c.echo(text) != nil {
			return errors.New("could not echo TTY confirmation")
		}
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		ready, err := c.wait(consolePollMillis)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			return "", errors.New("could not wait for TTY input")
		}
		if !ready {
			continue
		}
		record, present, err := c.readEvent()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			return "", errors.New("could not read TTY input")
		}
		key := record.Key
		if !present || record.Type != consoleKeyEvent || key.Down == 0 || key.Repeat == 0 {
			continue
		}
		// Virtual-key Ctrl-C/D also cancel, but AltGr's Ctrl+Alt does not.
		if key.Char == 3 || key.Char == 4 || (key.Control&consoleCtrlPressed != 0 && key.Control&consoleAltPressed == 0 && (key.Key == 'C' || key.Key == 'D')) {
			return "", context.Canceled
		}
		switch key.Char {
		case '\r', '\n':
			if high != 0 {
				return "", errors.New("TTY input contains invalid Unicode")
			}
			if err := writeEcho("\r\n"); err != nil {
				return "", err
			}
			return string(line), nil
		case 8, 127:
			for i := uint16(0); i < key.Repeat; i++ {
				if high != 0 {
					high, highRepeat = 0, 0
				} else if len(line) > 0 {
					bytes -= utf8.RuneLen(line[len(line)-1])
					line = line[:len(line)-1]
					if err := writeEcho("\b \b"); err != nil {
						return "", err
					}
				}
			}
			continue
		case 21: // Ctrl-U clears the current line, including a pending surrogate.
			if err := writeEcho(strings.Repeat("\b \b", len(line))); err != nil {
				return "", err
			}
			line, bytes, high, highRepeat = line[:0], 0, 0, 0
			continue
		case 0:
			// Navigation/function/modifier events have no Unicode character.
			// Ctrl-Space/Ctrl-@ are actual NUL input, not empty events.
			if key.Control&consoleCtrlPressed != 0 && key.Control&consoleAltPressed == 0 && (key.Key == 0x20 || key.Key == 0x32) {
				return "", errors.New("TTY input contains NUL")
			}
			continue
		}

		ch, repeat := rune(key.Char), key.Repeat
		switch {
		case key.Char >= 0xd800 && key.Char <= 0xdbff:
			if high != 0 {
				return "", errors.New("TTY input contains invalid Unicode")
			}
			high, highRepeat = key.Char, key.Repeat
			continue
		case key.Char >= 0xdc00 && key.Char <= 0xdfff:
			if high == 0 || highRepeat != repeat {
				return "", errors.New("TTY input contains invalid Unicode")
			}
			ch = utf16.DecodeRune(rune(high), ch)
			high, highRepeat = 0, 0
		case high != 0:
			return "", errors.New("TTY input contains invalid Unicode")
		}
		size := utf8.RuneLen(ch)
		if int(repeat)*size > limit-bytes {
			return "", errors.New("TTY input exceeds maximum length")
		}
		for i := uint16(0); i < repeat; i++ {
			line = append(line, ch)
		}
		bytes += int(repeat) * size
		if err := writeEcho(strings.Repeat(string(ch), int(repeat))); err != nil {
			return "", err
		}
	}
}
