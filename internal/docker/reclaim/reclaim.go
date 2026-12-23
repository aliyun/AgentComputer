package reclaim

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"
)

const Argument = "--agentcomputer-memory-reclaim"

const (
	maxDuration = 5 * time.Second
	minBytes    = 16 << 20
	outputLimit = 4096
)

type Result struct {
	Status          string `json:"status"`
	Method          string `json:"method,omitempty"`
	BeforeBytes     uint64 `json:"before_bytes"`
	AfterBytes      uint64 `json:"after_bytes"`
	SwapBeforeBytes uint64 `json:"swap_before_bytes"`
	SwapAfterBytes  uint64 `json:"swap_after_bytes"`
	SwapKnown       bool   `json:"swap_known,omitempty"`
	CountersValid   bool   `json:"counters_valid,omitempty"`
	ReclaimedBytes  uint64 `json:"reclaimed_bytes,omitempty"`
	PolicyRestored  bool   `json:"policy_restored,omitempty"`
	Errno           int    `json:"errno,omitempty"`
	DurationMS      int64  `json:"duration_ms"`
	Error           string `json:"error,omitempty"`
}

type Target struct {
	ContainerID string
	Owner       string
}

type Job struct {
	Result <-chan Result
	Done   <-chan struct{}
}

var slot = make(chan struct{}, 1)

var (
	errPolicyPending = errors.New("policy recovery pending")
	errPolicyRestore = errors.New("policy restoration failed")
	errPolicyJournal = errors.New("policy journal unavailable")
)

func New(host string) func(context.Context, string, string) *Job {
	return newJobRunner(host, platformSupported, launch, slot, maxDuration)
}

func Recover(host string) func(context.Context, string, string) *Job {
	return func(ctx context.Context, id, owner string) *Job {
		return newJobRunner(host, platformSupported, launchRecovery, make(chan struct{}, 1), maxDuration)(ctx, id, owner)
	}
}

type process interface {
	Wait() Result
	Kill()
	Close()
}

type launcher func(string, string, string) (process, Result)

func newJobRunner(host string, supported bool, start launcher, slots chan struct{}, limit time.Duration) func(context.Context, string, string) *Job {
	return func(ctx context.Context, id, owner string) *Job {
		published, exited := make(chan Result, 1), make(chan struct{})
		job := &Job{Result: published, Done: exited}
		immediate := func(r Result) *Job {
			published <- r
			close(published)
			close(exited)
			return job
		}
		began := time.Now()
		finish := func(r Result) Result {
			r.DurationMS = time.Since(began).Milliseconds()
			return r
		}
		if !supported {
			return immediate(finish(fail("unsupported", "platform_unsupported")))
		}
		if r := validate(host, id, owner); r.Status != "" {
			return immediate(finish(r))
		}
		ctx, cancel := context.WithTimeout(ctx, limit)
		if ctx.Err() != nil {
			cancel()
			return immediate(finish(interrupted(ctx.Err())))
		}
		select {
		case slots <- struct{}{}:
		default:
			cancel()
			return immediate(finish(Result{Status: "busy"}))
		}
		result := make(chan Result, 1)
		go func() {
			var r Result
			if ctx.Err() != nil {
				r = interrupted(ctx.Err())
			} else {
				p, initial := start(host, id, owner)
				r = initial
				if p != nil {
					done, watched := make(chan struct{}), make(chan struct{})
					go func() {
						defer close(watched)
						select {
						case <-ctx.Done():
							select {
							case <-done:
								return
							default:
								p.Kill()
							}
						case <-done:
						}
					}()
					r = p.Wait()
					close(done)
					<-watched
					p.Close()
				}
			}
			// Cancellation never releases this slot: only the completed Wait does.
			<-slots
			result <- r
			close(exited)
		}()
		go func() {
			select {
			case r := <-result:
				published <- finish(r)
			case <-ctx.Done():
				published <- finish(interrupted(ctx.Err()))
			}
			close(published)
			<-exited
			cancel()
		}()
		return job
	}
}

func interrupted(err error) Result {
	if errors.Is(err, context.DeadlineExceeded) {
		return fail("timeout", "deadline_exceeded")
	}
	return fail("canceled", "canceled")
}

func fail(status, code string) Result { return Result{Status: status, Error: code} }

func validate(host, id, owner string) Result {
	if !localHost(host) {
		return fail("unsupported", "local_unix_host_required")
	}
	if !validID(id) {
		return fail("invalid_request", "invalid_container_id")
	}
	if owner == "" || len(owner) > 1024 || strings.IndexFunc(owner, unicode.IsControl) >= 0 {
		return fail("invalid_request", "invalid_owner")
	}
	return Result{}
}

func localHost(host string) bool {
	u, err := url.Parse(host)
	return err == nil && u.Scheme == "unix" && u.Host == "" && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.Opaque == "" &&
		u.RawPath == "" && cleanAbsolute(u.Path) && u.Path != "/"
}

func validID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func cleanAbsolute(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p) == p &&
		strings.IndexFunc(p, unicode.IsControl) < 0
}

type boundedOutput struct {
	data     []byte
	overflow bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	left := outputLimit - len(b.data)
	if len(p) > left {
		p, b.overflow = p[:left], true
	}
	b.data = append(b.data, p...)
	return n, nil
}

func decodeResult(b *boundedOutput) Result {
	if b.overflow {
		return fail("failed", "invalid_helper_result")
	}
	var r Result
	d := json.NewDecoder(strings.NewReader(string(b.data)))
	d.DisallowUnknownFields()
	if d.Decode(&r) != nil || d.Decode(new(any)) != io.EOF || !validResult(r) {
		return fail("failed", "invalid_helper_result")
	}
	return r
}

func validResult(r Result) bool {
	if r.DurationMS < 0 || r.Errno < 0 || r.Errno > 4095 {
		return false
	}
	switch r.Method {
	case "", "memory.reclaim", "memory.force_empty", "memory.high", "memory.limit_in_bytes", "recovery":
	default:
		return false
	}
	if r.ReclaimedBytes != 0 && (!r.CountersValid || r.AfterBytes > r.BeforeBytes || r.ReclaimedBytes != r.BeforeBytes-r.AfterBytes) {
		return false
	}
	if r.Error == "" {
		return r.Status == "ok" || r.Status == "skipped" || r.Status == "busy"
	}
	status, ok := errorStatuses[r.Error]
	return ok && status == r.Status
}

var errorStatuses = map[string]string{
	"platform_unsupported":          "unsupported",
	"local_unix_host_required":      "unsupported",
	"invalid_arguments":             "invalid_request",
	"invalid_container_id":          "invalid_request",
	"invalid_owner":                 "invalid_request",
	"root_required":                 "permission_denied",
	"untrusted_executable":          "permission_denied",
	"sudo_unavailable":              "permission_denied",
	"sudo_failed":                   "permission_denied",
	"access_denied":                 "permission_denied",
	"helper_start_failed":           "failed",
	"helper_failed":                 "failed",
	"invalid_helper_result":         "failed",
	"supervision_unavailable":       "unsupported",
	"docker_client_failed":          "failed",
	"inspect_failed":                "failed",
	"container_not_owned":           "ownership_mismatch",
	"container_not_paused":          "not_paused",
	"invalid_cgroup":                "unsupported",
	"cgroup_unavailable":            "unsupported",
	"memory_controller_unavailable": "unsupported",
	"cgroup_not_frozen":             "not_paused",
	"counter_read_failed":           "failed",
	"container_changed":             "not_paused",
	"reclaim_failed":                "failed",
	"reclaim_partial":               "partial",
	"reclaim_no_progress":           "skipped",
	"policy_pending":                "busy",
	"policy_restore_failed":         "failed",
	"policy_journal_failed":         "failed",
	"policy_identity_changed":       "failed",
	"policy_recovery_failed":        "failed",
	"partial_counters_unavailable":  "partial",
	"canceled":                      "canceled",
	"deadline_exceeded":             "timeout",
}
