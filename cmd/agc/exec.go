package main

import (
	"time"

	"agentcomputer/internal/apitypes"
)

// The server clamps an over-long timeout without saying anything and truncates
// long output with nothing but a trailing line to show it. Both limits are
// mirrored here so agc can say what happened; they live in internal/executor,
// which a client must not import because it reaches the Docker SDK through
// internal/docker.
const (
	maxShellTimeout = 10 * time.Minute
	maxCodeTimeout  = 5 * time.Minute
)

// truncationMarker is what the server appends when output exceeded its limit.
const truncationMarker = "... (output truncated)"

// Execution modes, as reported by GET /languages.
const (
	modeLocal           = "local"
	modeLocalRestricted = "local-restricted"
	modeDocker          = "docker"
)

// timeoutSeconds converts a duration to the whole seconds the API takes, and
// reports whether the server will silently clamp it.
func timeoutSeconds(d, max time.Duration) (seconds int, clamped bool) {
	if d <= 0 {
		return 0, false
	}
	// A sub-second timeout would round to zero and so mean "the server default",
	// which is the opposite of what the user asked for.
	seconds = int(d.Round(time.Second) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return seconds, d > max
}

// reportExec writes the result the way the caller asked for and returns the
// error that carries the remote exit code, so `agc run 'exit 3'` exits 3.
func reportExec(out *printer, res *apitypes.ExecResponse) error {
	if out.format == formatJSON {
		if err := out.json(res); err != nil {
			return err
		}
	} else {
		if res.Stdout != "" {
			out.printf("%s", res.Stdout)
		}
		if res.Stderr != "" {
			out.stderrf("%s", res.Stderr)
		}
	}

	warnIfTruncated(out, "stdout", res.Stdout)
	warnIfTruncated(out, "stderr", res.Stderr)

	if res.ExitCode != 0 {
		return &exitError{code: res.ExitCode}
	}
	return nil
}

func warnIfTruncated(out *printer, stream, content string) {
	if len(content) > len(truncationMarker) && content[len(content)-len(truncationMarker):] == truncationMarker {
		out.warnf("%s was truncated by the server; write it to a file and fetch it with agc download", stream)
	}
}
