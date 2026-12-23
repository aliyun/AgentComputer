// Package isolationerr carries the isolation error taxonomy: a Code/SubCode pair
// plus a human-readable message, reported on stderr and mapped to a process
// exit code by the command line entry point.
package isolationerr

import (
	"fmt"
	"strings"
)

// Code is the single error code covering every isolation failure.
const Code = "IsolationError"

// Sub-codes, one per class of isolation failure.
const (
	SubCodeUnavailable      = "IsolationUnavailable"
	SubCodeSetupFailed      = "IsolationSetupFailed"
	SubCodeSeccompFailed    = "IsolationSeccompFailed"
	SubCodeSeccompViolation = "IsolationSeccompViolation"
	SubCodeTimeout          = "IsolationTimeout"
)

// Error describes an isolation-level failure, i.e. a problem with the isolation
// infrastructure itself rather than a non-zero exit of the isolated script.
type Error struct {
	Code    string
	SubCode string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s.%s: %s", e.Code, e.SubCode, e.Message)
}

func newError(subCode string, message []string) *Error {
	return &Error{Code: Code, SubCode: subCode, Message: strings.Join(message, ". ")}
}

// NewUnavailable reports that the isolation runtime is unusable, e.g. the bwrap
// executable is missing or not executable.
func NewUnavailable(message ...string) *Error {
	return newError(SubCodeUnavailable, message)
}

// NewSetupFailed reports a rejected isolation configuration or a failure while
// preparing the isolation environment.
func NewSetupFailed(message ...string) *Error {
	return newError(SubCodeSetupFailed, message)
}

// NewSeccompFailed reports that the mandatory seccomp BPF filter could not be
// built or handed to bwrap.
func NewSeccompFailed(message ...string) *Error {
	return newError(SubCodeSeccompFailed, message)
}

// NewSeccompViolation reports that the isolated script invoked a syscall
// banned by the seccomp policy and was killed with SIGSYS.
func NewSeccompViolation(message ...string) *Error {
	return newError(SubCodeSeccompViolation, message)
}

// NewTimeout reports that the isolated script exceeded its time budget.
func NewTimeout(message ...string) *Error {
	return newError(SubCodeTimeout, message)
}
