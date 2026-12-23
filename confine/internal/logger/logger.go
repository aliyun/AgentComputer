// Package logger provides the minimal structured logging the isolation tool
// needs, keeping the project free of any external logging dependency.
//
// Diagnostics never go to stdout: stdout is reserved for the output of the
// isolated script. By default only errors are written to stderr; Init raises
// the verbosity or redirects the records into a log file.
package logger

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO"
	case LevelWarn:
		return "WARN"
	default:
		return "ERROR"
	}
}

// Logger is the structured logging interface used across the project. It mirrors
// the subset of methods the ported isolation code relies on.
type Logger interface {
	WithField(key string, value interface{}) Logger
	WithError(err error) Logger
	Debug(args ...interface{})
	Debugf(format string, args ...interface{})
	Info(args ...interface{})
	Infof(format string, args ...interface{})
	Warn(args ...interface{})
	Warnf(format string, args ...interface{})
	Error(args ...interface{})
	Errorf(format string, args ...interface{})
}

// Options configures the process-wide logger.
type Options struct {
	// Verbose lowers the level to LevelDebug.
	Verbose bool
	// FilePath, when non-empty, appends records to that file instead of stderr.
	FilePath string
}

var (
	mu    sync.Mutex
	out   io.Writer = os.Stderr
	level           = LevelError
	root            = &entry{}
)

// Init applies the logging options. A non-empty Options.FilePath that cannot be
// opened is reported as an error and logging stays on stderr.
func Init(opts Options) error {
	mu.Lock()
	defer mu.Unlock()

	level = LevelWarn
	if opts.Verbose {
		level = LevelDebug
	}
	out = os.Stderr

	if opts.FilePath == "" {
		return nil
	}
	if dir := filepath.Dir(opts.FilePath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create log directory %q failed: %w", dir, err)
		}
	}
	f, err := os.OpenFile(opts.FilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open log file %q failed: %w", opts.FilePath, err)
	}
	out = f
	if !opts.Verbose {
		level = LevelInfo
	}
	return nil
}

// GetLogger returns the process-wide logger.
func GetLogger() Logger {
	return root
}

type field struct {
	key   string
	value interface{}
}

type entry struct {
	fields []field
}

func (e *entry) with(f field) *entry {
	fields := make([]field, 0, len(e.fields)+1)
	fields = append(fields, e.fields...)
	fields = append(fields, f)
	return &entry{fields: fields}
}

func (e *entry) WithField(key string, value interface{}) Logger {
	return e.with(field{key: key, value: value})
}

func (e *entry) WithError(err error) Logger {
	if err == nil {
		return e
	}
	return e.with(field{key: "error", value: err.Error()})
}

func (e *entry) Debug(args ...interface{}) { e.log(LevelDebug, fmt.Sprint(args...)) }
func (e *entry) Info(args ...interface{})  { e.log(LevelInfo, fmt.Sprint(args...)) }
func (e *entry) Warn(args ...interface{})  { e.log(LevelWarn, fmt.Sprint(args...)) }
func (e *entry) Error(args ...interface{}) { e.log(LevelError, fmt.Sprint(args...)) }

func (e *entry) Debugf(format string, args ...interface{}) {
	e.log(LevelDebug, fmt.Sprintf(format, args...))
}
func (e *entry) Infof(format string, args ...interface{}) {
	e.log(LevelInfo, fmt.Sprintf(format, args...))
}
func (e *entry) Warnf(format string, args ...interface{}) {
	e.log(LevelWarn, fmt.Sprintf(format, args...))
}
func (e *entry) Errorf(format string, args ...interface{}) {
	e.log(LevelError, fmt.Sprintf(format, args...))
}

func (e *entry) log(l Level, message string) {
	mu.Lock()
	defer mu.Unlock()
	if l < level {
		return
	}

	var b strings.Builder
	b.WriteString(time.Now().Format("2006-01-02T15:04:05.000Z07:00"))
	b.WriteString(" [")
	b.WriteString(l.String())
	b.WriteString("] ")
	b.WriteString(message)
	for _, f := range e.fields {
		fmt.Fprintf(&b, " %s=%v", f.key, f.value)
	}
	b.WriteByte('\n')
	io.WriteString(out, b.String())
}
