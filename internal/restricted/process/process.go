// Package process manages the lifetime of an execution and its children.
package process

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

const captureLimit = 64 * 1024

// Run waits for the main process, not for descendants holding its output pipes.
// The command must have been constructed with exec.CommandContext. On Linux the
// current executable must dispatch execsupervisor.Argument, and cmd.Stdin must
// be nil; transports owning their own supervisor should use RunDirect instead.
func Run(cmd *exec.Cmd) error {
	return RunWithCleanup(cmd, nil)
}

// RunWithCleanup transfers ownership of temporary source/project cleanup. Setup
// and start failures clean up synchronously; surviving Unix descendants defer
// cleanup until they exit, even when they have redirected their output.
func RunWithCleanup(cmd *exec.Cmd, cleanup func()) error {
	return runWithCleanup(cmd, cleanup, false)
}

// RunSensitive retains the request's log-safety classification across Linux
// helper and asynchronous cleanup ownership without matching output values.
func RunSensitive(cmd *exec.Cmd, cleanup func(), sensitive bool) error {
	return runWithCleanup(cmd, cleanup, sensitive)
}

// RunDirect runs a transport that already owns its execution supervisor. In
// particular, its raw file output pipes must not be parsed as local receipts.
func RunDirect(cmd *exec.Cmd) error {
	return runDirectWithCleanup(cmd, nil)
}

func runDirectWithCleanup(cmd *exec.Cmd, cleanup func()) error {
	ownedCleanup := cleanup
	defer func() {
		if ownedCleanup != nil {
			ownedCleanup()
		}
	}()
	finish := configure(cmd)
	defer finish()
	var canceled atomic.Bool
	if cancel := cmd.Cancel; cancel != nil {
		cmd.Cancel = func() error {
			err := cancel()
			if err == nil {
				canceled.Store(true)
			}
			return err
		}
	}
	// Only stdin can now use os/exec's copy goroutines. Output never participates
	// in WaitDelay, including output inherited by a background process.
	cmd.WaitDelay = 2 * time.Second

	var streams []*capture
	defer func() {
		for _, s := range streams {
			s.writer.Close()
		}
	}()
	for _, output := range []*io.Writer{&cmd.Stdout, &cmd.Stderr} {
		if *output == nil {
			continue
		}
		// File descriptors already bypass os/exec copying and may carry a live supervisor protocol.
		if _, direct := (*output).(*os.File); direct {
			continue
		}
		s, err := newCapture(*output)
		if err != nil {
			return err
		}
		streams = append(streams, s)
		*output = s.writer // *os.File: os/exec must not install a copying goroutine.
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	for _, s := range streams {
		s.writer.Close()
	}
	finishLifetime := watchLifetime(cmd, cleanup != nil)
	err := cmd.Wait()
	finish() // Close cancellation before executor defers cancel their context.
	for _, s := range streams {
		data := s.snapshot()
		n, writeErr := s.destination.Write(data)
		if writeErr == nil && n != len(data) {
			writeErr = io.ErrShortWrite
		}
		if err == nil {
			err = writeErr
		}
		// Drainers retain neither the caller's writer nor the captured prefix.
		s.destination = nil
	}
	ownedCleanup = nil
	finishLifetime(cleanup)
	if canceled.Load() {
		err = errors.Join(context.Canceled, err)
	}
	return err
}

// Only Run writes to destination. Readers retain at most a prefix, and after
// snapshot they keep consuming/discarding until EOF so descendants cannot get
// SIGPIPE (or block on a full pipe) merely because their parent has exited.
type capture struct {
	mu          sync.Mutex
	data        []byte
	stopped     bool
	reader      *os.File
	writer      *os.File
	destination io.Writer
	done        chan struct{}
}

func newCapture(destination io.Writer) (*capture, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	s := &capture{reader: r, writer: w, destination: destination, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		defer r.Close()
		s.drain()
	}()
	return s, nil
}

// appendLocked never retains more than captureLimit bytes, even for an
// indefinitely emitting child. The mutex also serializes snapshot with reads.
func (s *capture) appendLocked(data []byte) {
	if !s.stopped {
		n := min(len(data), captureLimit-len(s.data))
		if n > 0 && s.data == nil {
			s.data = make([]byte, 0, captureLimit)
		}
		s.data = append(s.data, data[:n]...)
	}
}

func (s *capture) stopLocked() []byte {
	s.stopped = true
	data := s.data
	s.data = nil
	return data
}
