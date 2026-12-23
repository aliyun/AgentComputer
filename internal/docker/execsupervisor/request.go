// Package execsupervisor implements the private, single-request container exec
// entry point. Main must run in a dedicated process whose caller uses os.Exit.
package execsupervisor

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"agentcomputer/internal/execopts"
)

const Argument = "__agentcomputer_exec"

const (
	requestTimeout = 5 * time.Second
	internalError  = 125
	canceledExit   = 137
)

// FileArgument prefixes an argument naming a staged request file. The staging
// owner replaces it with the file's absolute path before the command starts.
const FileArgument = "@agentcomputer-file:"

const fileArgument = FileArgument

// Environment modes of a request. Inherit (the default, also spelled "") lays
// Env over the supervisor's own environment. Replace makes Env the complete
// user environment; it exists so a caller that already computed the exact
// target environment can keep variables it excluded out of the user process.
const (
	EnvInherit = "inherit"
	EnvReplace = "replace"
)

type Request struct {
	Args     []string  `json:"args"`
	Deadline time.Time `json:"deadline"`
	Env      []string  `json:"env,omitempty"`
	// EnvMode selects how Env combines with the supervisor environment.
	EnvMode string            `json:"env_mode,omitempty"`
	Files   map[string]string `json:"files,omitempty"`
	Token   string            `json:"token,omitempty"`
	// WorkingDir is the user command's directory; empty keeps the supervisor's.
	// It is never the staging directory and is never created or removed here.
	WorkingDir string `json:"working_dir,omitempty"`
	// Private request classification for service/helper log safety, not redaction.
	SecretSensitive bool `json:"secret_sensitive,omitempty"`
}

// Completion is emitted only after descendants and temporary files are gone.
// A per-request nonce distinguishes it from ordinary stderr, including exit 125.
// It is a transport receipt, not a security boundary between shared-container tasks.
func Completion(token string, code int) string {
	return fmt.Sprintf("\x1eagentcomputer-exec:%s:%d\x1f", token, code)
}

// Background reports the main command's exit while descendants still own the
// request lifetime. Like Completion, it is an internal receipt, not a security
// boundary. Completion follows only once descendants and staged files are gone.
func Background(token string, code int) string {
	return fmt.Sprintf("\x1eagentcomputer-background:%s:%d\x1f", token, code)
}

// readRequest retains the buffered reader: bytes read ahead after the first
// newline are control bytes, not part of the JSON or command input.
func readRequest(input io.Reader) (Request, *bufio.Reader, error) {
	type result struct {
		request Request
		reader  *bufio.Reader
		err     error
	}
	results := make(chan result, 1)
	go func() {
		reader := bufio.NewReader(input)
		line, err := reader.ReadBytes('\n')
		var request Request
		if err == nil {
			err = json.Unmarshal(line, &request)
		}
		results <- result{request, reader, err}
	}()
	timer := time.NewTimer(requestTimeout)
	defer timer.Stop()
	select {
	case result := <-results:
		if result.err != nil {
			return Request{}, nil, fmt.Errorf("read newline-terminated request: %w", result.err)
		}
		if err := validateRequest(result.request); err != nil {
			return Request{}, nil, err
		}
		return result.request, result.reader, nil
	case <-timer.C:
		return Request{}, nil, errors.New("timed out reading request")
	}
}

func validFilename(name string) bool {
	return name != "" && name != "." && !strings.Contains(name, "..") &&
		!strings.ContainsAny(name, "/\\\x00") && !filepath.IsAbs(name) && filepath.Base(name) == name
}

func validateRequest(request Request) error {
	if request.Token != "" && (len(request.Token) != 26 || strings.Trim(request.Token, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "") {
		return errors.New("invalid completion token")
	}
	if request.Deadline.IsZero() {
		return errors.New("request requires a nonzero absolute deadline")
	}
	if len(request.Args) == 0 || request.Args[0] == "" {
		return errors.New("request requires a command")
	}
	for name := range request.Files {
		if !validFilename(name) {
			return fmt.Errorf("invalid file basename %q", name)
		}
	}
	for _, arg := range request.Args {
		if strings.IndexByte(arg, 0) >= 0 {
			return errors.New("command argument contains NUL")
		}
		if name, ok := strings.CutPrefix(arg, fileArgument); ok {
			if _, exists := request.Files[name]; !exists {
				return fmt.Errorf("file argument references missing file %q", name)
			}
		}
	}
	for _, entry := range request.Env {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || name == "" || strings.IndexByte(entry, 0) >= 0 {
			return errors.New("invalid environment entry")
		}
	}
	switch request.EnvMode {
	case "", EnvInherit:
	case EnvReplace:
		// Staged files add cache variables, which would silently extend a
		// supposedly complete environment.
		if len(request.Files) != 0 {
			return errors.New("replace environment mode does not accept staged files")
		}
	default:
		return errors.New("invalid environment mode")
	}
	if request.WorkingDir != "" && (!filepath.IsAbs(request.WorkingDir) || strings.IndexByte(request.WorkingDir, 0) >= 0) {
		return errors.New("working directory must be an absolute path without NUL")
	}
	return nil
}

type preparedRequest struct {
	args []string
	env  []string
	// stagingDir holds staged files and caches and is removed after cleanup.
	// workingDir is the user's directory and is never removed.
	stagingDir string
	workingDir string
}

// The caller owns stagingDir even on error, and removes it only after child cleanup.
func prepareRequest(request Request) (prepared preparedRequest, err error) {
	prepared.args = append([]string(nil), request.Args...)
	prepared.workingDir = request.WorkingDir
	if request.EnvMode == EnvReplace {
		// A non-nil empty slice: os/exec must not fall back to inheriting.
		prepared.env = append(make([]string, 0, len(request.Env)), request.Env...)
		return prepared, nil
	}
	overrides := make(map[string]string, len(request.Env))
	for _, entry := range request.Env {
		name, value, _ := strings.Cut(entry, "=")
		overrides[name] = value
	}
	prepared.env = execopts.WithPWD(execopts.MergeEnv(os.Environ(), overrides), request.WorkingDir)
	if len(request.Files) == 0 {
		return prepared, nil
	}
	prepared.stagingDir, err = os.MkdirTemp("/tmp", "agentcomputer-exec-")
	if err != nil {
		return prepared, fmt.Errorf("create request directory: %w", err)
	}
	for name, content := range request.Files {
		// Keep the file-writing boundary safe even if this helper is reused.
		if !validFilename(name) {
			return prepared, fmt.Errorf("invalid file basename %q", name)
		}
		file, openErr := os.OpenFile(filepath.Join(prepared.stagingDir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if openErr != nil {
			return prepared, fmt.Errorf("create request file: %w", openErr)
		}
		_, writeErr := io.WriteString(file, content)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return prepared, fmt.Errorf("write request file: %w", err)
		}
	}
	for index, arg := range prepared.args {
		if name, ok := strings.CutPrefix(arg, fileArgument); ok {
			prepared.args[index] = filepath.Join(prepared.stagingDir, name)
		}
	}
	// A generated cache name cannot collide with a supplied source basename.
	cache, err := os.MkdirTemp(prepared.stagingDir, "go-cache-")
	if err != nil {
		return prepared, fmt.Errorf("create Go cache directory: %w", err)
	}
	// Internal staging variables win over both the inherited and request values.
	prepared.env = execopts.MergeEnv(prepared.env, map[string]string{
		"TMPDIR": prepared.stagingDir, "GOTMPDIR": prepared.stagingDir, "GOCACHE": cache,
	})
	return prepared, nil
}

// CommandNotFound recognizes a supervisor launch failure caused by PATH
// lookup, rather than an interpreter that started and failed its check.
func CommandNotFound(command, stderr string, code int) bool {
	return code == internalError && strings.TrimSpace(stderr) == fmt.Sprintf(
		"agentcomputer-exec: start command: %v", &exec.Error{Name: command, Err: exec.ErrNotFound})
}

func report(err error) int {
	fmt.Fprintf(os.Stderr, "agentcomputer-exec: %v\n", err)
	return internalError
}
