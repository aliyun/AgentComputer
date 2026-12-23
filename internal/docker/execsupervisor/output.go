package execsupervisor

import (
	"bytes"
	"io"
	"sync"
)

const retainedOutput = 64 * 1024

// Output consumes both command streams without backpressure from retained output.
// Its writers and methods may be used concurrently. Each stream's Background
// checkpoint freezes its response prefix; matching checkpoints notify Background.
// Callers must keep draining both streams until shutdown or Completion. Receipts
// are lifecycle hints, not a security boundary.
type Output struct {
	Stdout     io.Writer
	Stderr     io.Writer
	Background <-chan int

	mu                sync.Mutex
	background        chan int
	backgroundSent    bool
	backgroundInvalid bool
	prefixes          [2][]byte
	stdout            outputStream
	stderr            outputStream
}

// NewOutput constructs a bounded collector for a single supervisor request.
func NewOutput(token string) *Output {
	background := make(chan int, 1)
	o := &Output{
		Background: background,
		background: background,
		prefixes: [2][]byte{
			[]byte("\x1eagentcomputer-background:" + token + ":"),
			[]byte("\x1eagentcomputer-exec:" + token + ":"),
		},
	}
	for _, stream := range []*outputStream{&o.stdout, &o.stderr} {
		stream.owner = o
		stream.data = make([]byte, 0, retainedOutput)
		// A candidate holds only a prefix, up to three digits and a terminator.
		stream.tail = make([]byte, 0, len(o.prefixes[0])+4)
	}
	o.Stdout, o.Stderr = &o.stdout, &o.stderr
	return o
}

// Snapshot returns the retained output. After Background this response is frozen
// before the notification is sent, so subsequent descendant output cannot race
// into the foreground result.
func (o *Output) Snapshot() (stdout, stderr string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(o.stdout.data), string(o.stderr.data)
}

// Finish must be called after both readers finish. It flushes incomplete frames
// as ordinary text and verifies the final stderr Completion against the observed
// supervisor exit code. Even mismatched valid receipts are stripped from output.
func (o *Output) Finish(code int) (stdout, stderr string, confirmed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, stream := range []*outputStream{&o.stdout, &o.stderr} {
		stream.ordinary(stream.tail)
		stream.tail = stream.tail[:0]
	}
	return string(o.stdout.data), string(o.stderr.data), o.stderr.complete && o.stderr.code == code
}

type outputStream struct {
	owner          *Output
	data           []byte
	tail           []byte
	frozen         bool
	backgroundCode int
	complete       bool
	code           int
}

func (s *outputStream) Write(data []byte) (int, error) {
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	n := len(data)
	for len(data) != 0 {
		if len(s.tail) == 0 {
			index := bytes.IndexByte(data, '\x1e')
			if index < 0 {
				s.ordinary(data)
				break
			}
			s.ordinary(data[:index])
			data = data[index:]
		}
		s.tail = append(s.tail, data[0])
		data = data[1:]
		for len(s.tail) != 0 {
			kind, code, pending := s.frame()
			if pending {
				break
			}
			if kind >= 0 {
				s.tail = s.tail[:0]
				s.complete = kind == 1
				s.code = code
				if kind == 0 {
					s.checkpoint(code)
				}
				break
			}
			// Invalid or foreign-token bytes are ordinary output. Keep a nested
			// frame start, if any, rather than losing it with the invalid prefix.
			index := bytes.IndexByte(s.tail[1:], '\x1e')
			if index < 0 {
				s.ordinary(s.tail)
				s.tail = s.tail[:0]
			} else {
				index++
				s.ordinary(s.tail[:index])
				s.tail = s.tail[:copy(s.tail, s.tail[index:])]
			}
		}
	}
	return n, nil
}

// checkpoint runs under the shared lock, but freezes only this stream: the other
// pipe may still hold foreground output. Do not announce until both agree.
func (s *outputStream) checkpoint(code int) {
	o := s.owner
	if s.frozen {
		if s.backgroundCode != code {
			o.backgroundInvalid = true
		}
	} else {
		s.frozen = true
		s.backgroundCode = code
	}
	if !o.stdout.frozen || !o.stderr.frozen {
		return
	}
	if o.stdout.backgroundCode != o.stderr.backgroundCode {
		o.backgroundInvalid = true
	}
	if !o.backgroundInvalid && !o.backgroundSent {
		o.backgroundSent = true
		o.background <- code
	}
}

func (s *outputStream) ordinary(data []byte) {
	if len(data) == 0 {
		return
	}
	s.complete = false
	if !s.frozen {
		remaining := retainedOutput - len(s.data)
		s.data = append(s.data, data[:min(remaining, len(data))]...)
	}
}

// frame accepts only a bounded decimal exit code in [0,255]. It never buffers
// arbitrary text waiting for a terminator, including after output is truncated.
func (s *outputStream) frame() (kind, code int, pending bool) {
	for kind, prefix := range s.owner.prefixes {
		if len(s.tail) < len(prefix) {
			if bytes.HasPrefix(prefix, s.tail) {
				return -1, 0, true
			}
			continue
		}
		if !bytes.HasPrefix(s.tail, prefix) {
			continue
		}
		digits := s.tail[len(prefix):]
		ended := len(digits) > 0 && digits[len(digits)-1] == '\x1f'
		if ended {
			digits = digits[:len(digits)-1]
		}
		if len(digits) > 3 || (ended && len(digits) == 0) {
			return -1, 0, false
		}
		value := 0
		for _, digit := range digits {
			if digit < '0' || digit > '9' {
				return -1, 0, false
			}
			value = value*10 + int(digit-'0')
		}
		if value > 255 {
			return -1, 0, false
		}
		if ended {
			return kind, value, false
		}
		return -1, 0, true
	}
	return -1, 0, false
}
