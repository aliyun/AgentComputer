// Package apitypes holds the request and response shapes of the Agent Computer REST
// API as plain data, with no dependency beyond internal/fstypes and the
// standard library.
//
// They live apart from internal/api, which implements the endpoints, because
// the agc client has to encode and decode them too. Importing internal/api
// would pull in internal/executor and through it internal/docker, linking the
// whole Docker SDK into a client binary that never talks to a container.
// Declaring the structs a second time inside the client would let the two
// sides of the wire drift instead.
package apitypes

import "agentcomputer/internal/fstypes"

// ShellRequest is the body of POST /exec/shell. Timeout is in seconds; zero
// means the server's default, and a value above the server's maximum is
// clamped down without an error.
//
// Cwd and Env are optional and apply to this one user process only. Cwd, when
// present, must be a non-empty absolute path; it is used literally and never
// created. Env entries replace or extend the inherited environment; they never
// clear it, and values are taken literally without $ expansion. PWD cannot be
// set through Env; use Cwd.
type ShellRequest struct {
	Command string            `json:"command"`
	Timeout int               `json:"timeout"`
	Cwd     *string           `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Secrets map[string]string `json:"secrets,omitempty"`
}

// CodeRequest is the body of POST /exec/code, with the same Timeout, Cwd and
// Env semantics as ShellRequest. Env additionally cannot set TMPDIR, GOTMPDIR
// or GOCACHE, which the code executor manages itself.
type CodeRequest struct {
	Language string            `json:"language"`
	Code     string            `json:"code"`
	Timeout  int               `json:"timeout"`
	Cwd      *string           `json:"cwd,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Secrets  map[string]string `json:"secrets,omitempty"`
}

// ExecResponse is returned by both exec endpoints. ExitCode is the command's
// own status, so a non-zero value arrives with HTTP 200: the call succeeded
// even though the command failed. Stdout and Stderr are truncated past the
// server's output limit, which shows up only as a trailing
// "... (output truncated)" line.
type ExecResponse struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
	Language string `json:"language,omitempty"`
}

// ErrorResponse is the failure body of the exec and languages endpoints. The
// file endpoints report failures through FileResponse instead.
type ErrorResponse struct {
	Error string `json:"error"`
}

// LanguagesResponse is returned by GET /languages. Mode is the server's
// execution mode — local, local-restricted or docker.
type LanguagesResponse struct {
	Languages      []string `json:"languages"`
	Mode           string   `json:"mode"`
	Status         string   `json:"status"`
	LastDetected   bool     `json:"last_detected,omitempty"`
	FailedCommands []string `json:"failed_commands,omitempty"`
}

// FileResponse is the envelope every file endpoint returns. The HTTP status
// already carries the outcome; Success and Message repeat it in the body so a
// client that only reads JSON is not left guessing. Data holds the operation's
// result on success and FileErrorData on failure.
type FileResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// FileErrorData is the payload of a failed file call. ErrorType is the stable
// classification to branch on; ErrnoName narrows it to the exact syscall cause
// when there was one. ErrorType is not limited to the fstypes constants — the
// router reports "unavailable" when filesystem access is switched off.
type FileErrorData struct {
	ErrorType fstypes.ErrorType `json:"error_type"`
	ErrnoName string            `json:"errno_name,omitempty"`
	Path      string            `json:"path,omitempty"`
	Retryable bool              `json:"retryable,omitempty"`
}

// PathRequest is the body of the file endpoints that take nothing but a path:
// list_directory, create_directory and get_file_info.
type PathRequest struct {
	Path string `json:"path"`
}

type DeleteRequest struct {
	Path      string `json:"path"`
	Recursive bool   `json:"recursive"`
}

// TransferRequest is the body of copy_file and move_file.
type TransferRequest struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
}

type FindRequest struct {
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
}

type TreeRequest struct {
	Path           string `json:"path"`
	Depth          int    `json:"depth"`
	FollowSymlinks bool   `json:"follow_symlinks"`
}

type MultiReadRequest struct {
	Paths []string `json:"paths"`
}

// MultiReadResponse and AllowedDirsResponse wrap their slices, so that every
// endpoint returns a JSON object under data rather than a bare array.
type MultiReadResponse struct {
	Files []fstypes.MultiReadEntry `json:"files"`
}

type AllowedDirsResponse struct {
	Directories []string `json:"directories"`
}
