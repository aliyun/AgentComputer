package reclaim

import (
	"context"
	"errors"
	"io/fs"
	"strconv"
	"strings"
	"syscall"
)

type inspection struct {
	id      string
	labels  map[string]string
	pid     int
	running bool
	paused  bool
}

// group describes semantics rather than a particular cgroup controller layout.
type group interface {
	Method() string
	Frozen() (bool, error)
	Counters() (uint64, uint64, bool, error)
	Reclaim(context.Context, uint64) error
	Same(group) bool
	Close()
}

type environment struct {
	inspect func(context.Context, string) (inspection, error)
	path    func(int, string) (string, error)
	open    func(string) (group, error)
}

func inspectResult(s inspection, id, owner string) Result {
	if s.id != id || s.labels["managed-by"] != "agentcomputer" ||
		s.labels["agentcomputer.owner"] != owner || s.labels["agentcomputer.strategy"] != "persistent" {
		return fail("ownership_mismatch", "container_not_owned")
	}
	if !s.running || !s.paused || s.pid <= 0 {
		return fail("not_paused", "container_not_paused")
	}
	return Result{}
}

func run(ctx context.Context, id, owner string, e environment) Result {
	if ctx.Err() != nil {
		return interrupted(ctx.Err())
	}
	s, err := e.inspect(ctx, id)
	if err != nil {
		return ioFailure(err, "failed", "inspect_failed")
	}
	if r := inspectResult(s, id, owner); r.Status != "" {
		return r
	}
	p, err := e.path(s.pid, id)
	if err != nil {
		return ioFailure(err, "unsupported", "invalid_cgroup")
	}
	g, err := e.open(p)
	if err != nil {
		return ioFailure(err, "unsupported", "cgroup_unavailable")
	}
	defer g.Close()
	r := Result{Status: "ok", Method: g.Method(), PolicyRestored: true}
	isFrozen, err := g.Frozen()
	if err != nil {
		return withFailure(r, ioFailure(err, "unsupported", "cgroup_unavailable"))
	}
	if !isFrozen {
		return withFailure(r, fail("not_paused", "cgroup_not_frozen"))
	}
	if r.BeforeBytes, r.SwapBeforeBytes, r.SwapKnown, err = g.Counters(); err != nil {
		r.AfterBytes, r.SwapAfterBytes = r.BeforeBytes, r.SwapBeforeBytes
		return withFailure(r, ioFailure(err, "failed", "counter_read_failed"))
	}
	r.AfterBytes, r.SwapAfterBytes = r.BeforeBytes, r.SwapBeforeBytes
	r.CountersValid = true
	if r.BeforeBytes < minBytes {
		r.Status = "skipped"
		return r
	}
	s2, err := e.inspect(ctx, id)
	if err != nil {
		return withFailure(r, ioFailure(err, "failed", "inspect_failed"))
	}
	if check := inspectResult(s2, id, owner); check.Status != "" {
		return withFailure(r, check)
	}
	p2, err := e.path(s2.pid, id)
	if err != nil || s2.pid != s.pid || p2 != p {
		return withFailure(r, fail("not_paused", "container_changed"))
	}
	g2, err := e.open(p2)
	if err != nil {
		return withFailure(r, ioFailure(err, "unsupported", "cgroup_unavailable"))
	}
	same := g.Same(g2)
	g2.Close()
	isFrozen, err = g.Frozen()
	if err != nil {
		return withFailure(r, ioFailure(err, "unsupported", "cgroup_unavailable"))
	}
	if !same || !isFrozen {
		return withFailure(r, fail("not_paused", "container_changed"))
	}
	if ctx.Err() != nil {
		return withFailure(r, interrupted(ctx.Err()))
	}
	writeErr := g.Reclaim(ctx, r.BeforeBytes)
	r.Method = g.Method() // force_empty may have selected the limit fallback.
	var restoration interface{ PolicyRestored() bool }
	if errors.As(writeErr, &restoration) {
		r.PolicyRestored = restoration.PolicyRestored()
	}
	var swapKnown bool
	r.AfterBytes, r.SwapAfterBytes, swapKnown, err = g.Counters()
	r.SwapKnown = r.SwapKnown && swapKnown
	r.CountersValid = err == nil
	if err != nil {
		// Preserve neutral deltas even for consumers that do not inspect validity.
		r.AfterBytes, r.SwapAfterBytes = r.BeforeBytes, r.SwapBeforeBytes
	}
	if err == nil && r.AfterBytes < r.BeforeBytes {
		r.ReclaimedBytes = r.BeforeBytes - r.AfterBytes
	}
	if writeErr != nil {
		var errno syscall.Errno
		if errors.As(writeErr, &errno) {
			r.Errno = int(errno)
		}
		if (errors.Is(writeErr, syscall.EAGAIN) || errors.Is(writeErr, syscall.EBUSY)) && r.CountersValid && r.ReclaimedBytes > 0 && r.PolicyRestored {
			return withFailure(r, fail("partial", "reclaim_partial"))
		}
		if !errors.Is(writeErr, syscall.EAGAIN) && !errors.Is(writeErr, syscall.EBUSY) || !r.PolicyRestored {
			return withFailure(r, ioFailure(writeErr, "failed", "reclaim_failed"))
		}
	}
	if err != nil {
		return withFailure(r, ioFailure(err, "failed", "counter_read_failed"))
	}
	if r.ReclaimedBytes == 0 {
		return withFailure(r, fail("skipped", "reclaim_no_progress"))
	}
	return r
}

func withFailure(r, failure Result) Result {
	r.Status, r.Error = failure.Status, failure.Error
	if failure.Errno != 0 {
		r.Errno = failure.Errno
	}
	return r
}

func ioFailure(err error, status, code string) Result {
	var classified interface{ ReclaimFailure() Result }
	if errors.As(err, &classified) {
		return classified.ReclaimFailure()
	}
	var r Result
	if errors.Is(err, fs.ErrPermission) {
		r = fail("permission_denied", "access_denied")
	} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		r = interrupted(err)
	} else {
		r = fail(status, code)
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		r.Errno = int(errno)
	}
	return r
}

func hasField(b []byte, field string) bool {
	for _, s := range strings.Fields(string(b)) {
		if s == field {
			return true
		}
	}
	return false
}

type counterReader interface{ Read(string) ([]byte, error) }

func frozen(g counterReader) (bool, error) {
	b, err := g.Read("cgroup.events")
	if err != nil {
		return false, err
	}
	seen := false
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) > 0 && f[0] == "frozen" {
			if seen || len(f) != 2 || f[1] != "1" {
				return false, nil
			}
			seen = true
		}
	}
	return seen, nil
}

func counters(g counterReader) (uint64, uint64, bool, error) {
	read := func(name string) (uint64, error) {
		b, err := g.Read(name)
		if err != nil {
			return 0, err
		}
		return counter(b)
	}
	current, currentErr := read("memory.current")
	swap, swapErr := read("memory.swap.current")
	known := swapErr == nil
	if errors.Is(swapErr, fs.ErrNotExist) {
		swapErr = nil
	}
	return current, swap, known, errors.Join(currentErr, swapErr)
}

func counter(b []byte) (uint64, error) {
	s := strings.TrimSpace(string(b))
	if len(s) == 0 || len(s) > 20 {
		return 0, fs.ErrInvalid
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fs.ErrInvalid
		}
	}
	return strconv.ParseUint(s, 10, 64)
}
