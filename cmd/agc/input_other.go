//go:build !unix && !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"golang.org/x/term"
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

// Without Unix poll, use synchronous deadline-bounded reads only if supported.
// Unsupported consoles may have no read deadlines; refuse those before
// changing terminal flags rather than leak a blocked reader
// or close a borrowed handle needed to restore echo. Explicit sources/--yes
// remain available on those platforms.
func readTTYInput(ctx context.Context, f *os.File, hidden bool, limit int) (value string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := f.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		return "", errors.New("cancellable TTY input is unavailable; use --value-file or --value-stdin for values, or --yes for deletion")
	}
	defer func() {
		if restoreErr := f.SetReadDeadline(time.Time{}); restoreErr != nil {
			value, err = "", errors.New("could not restore TTY read deadline")
		}
	}()
	fd := int(f.Fd())
	defer runtime.KeepAlive(f)
	if hidden {
		state, rawErr := term.MakeRaw(fd)
		if rawErr != nil {
			return "", errors.New("could not prepare hidden TTY input")
		}
		defer func() {
			if restoreErr := term.Restore(fd, state); restoreErr != nil {
				value, err = "", errors.New("could not restore TTY terminal state")
			}
		}()
	}
	return readTTYLine(ctx, &ttyDeadlineReader{ctx: ctx, f: f}, hidden, limit)
}

type ttyDeadlineReader struct {
	ctx context.Context
	f   *os.File
}

func (r *ttyDeadlineReader) Read(p []byte) (int, error) {
	for {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		if err := r.f.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			return 0, err
		}
		n, err := r.f.Read(p)
		if n == 0 && errors.Is(err, os.ErrDeadlineExceeded) {
			continue
		}
		return n, err
	}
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
