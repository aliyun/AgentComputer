package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"agentcomputer/internal/restricted"
)

func isCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

type ExecResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

var errExecutionTimeout = errors.New("execution timeout")

func executionFailure(err error, timeout time.Duration, operation, stderr string) (string, int) {
	stderr = fmt.Sprintf("Failed to execute %s: %v\n%s", operation, err, stderr)
	if errors.Is(err, errExecutionTimeout) || errors.Is(err, restricted.ErrExecutionTimeout) {
		return fmt.Sprintf("Execution timed out after %s (exit_code=124). Partial output and side effects may remain; inspect them before retrying.\n%s", timeout, stderr), 124
	}
	if isCancellation(err) {
		return stderr, -1
	}
	return stderr, 1
}

// truncateOutput caps each stream in bytes without splitting a UTF-8 rune.
func truncateOutput(s string, limit int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	truncated := len(s) > limit
	if truncated {
		end := limit
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
		s = s[:end]
	}
	if truncated {
		s += "\n... (output truncated)"
	}
	return s
}
