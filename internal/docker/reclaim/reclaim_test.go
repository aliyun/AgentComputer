package reclaim

import (
	"bytes"
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockProcess struct {
	wait     chan struct{}
	killed   chan struct{}
	closed   chan struct{}
	killOnce sync.Once
}

func (p *mockProcess) Wait() Result { <-p.wait; return Result{Status: "ok"} }
func (p *mockProcess) Kill()        { p.killOnce.Do(func() { close(p.killed) }) }
func (p *mockProcess) Close()       { close(p.closed) }

func mockStarted() *mockProcess {
	return &mockProcess{wait: make(chan struct{}), killed: make(chan struct{}), closed: make(chan struct{})}
}

func await(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("operation did not complete")
	}
}

func newRunner(host string, supported bool, start launcher, slots chan struct{}, limit time.Duration) func(context.Context, string, string) Result {
	run := newJobRunner(host, supported, start, slots, limit)
	return func(ctx context.Context, id, owner string) Result { return <-run(ctx, id, owner).Result }
}

func TestCancelAndTimeoutRetainSlotUntilWait(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "timeout"}[timeout], func(t *testing.T) {
			p := mockStarted()
			started := make(chan struct{})
			var starts atomic.Int32
			start := func(string, string, string) (process, Result) {
				starts.Add(1)
				close(started)
				return p, Result{}
			}
			slots := make(chan struct{}, 1)
			limit := time.Second
			if timeout {
				limit = 30 * time.Millisecond
			}
			reclaim := newRunner(testHost, true, start, slots, limit)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			returned := make(chan Result, 1)
			go func() { returned <- reclaim(ctx, testID, testOwner) }()
			await(t, started)
			if !timeout {
				cancel()
			}
			select {
			case r := <-returned:
				want := "canceled"
				if timeout {
					want = "timeout"
				}
				if r.Status != want {
					t.Fatalf("result=%+v", r)
				}
			case <-time.After(time.Second):
				t.Fatal("cancellation waited for IO")
			}
			await(t, p.killed)
			other := newRunner(testHost, true, start, slots, time.Second)
			for i := 0; i < 100; i++ {
				if r := other(context.Background(), testID, testOwner); r.Status != "busy" {
					t.Fatalf("released slot before Wait: %+v", r)
				}
			}
			if starts.Load() != 1 {
				t.Fatalf("helper count: %d", starts.Load())
			}
			close(p.wait)
			await(t, p.closed)
			// Sending to the slot synchronizes with the worker's eventual release.
			select {
			case slots <- struct{}{}:
				<-slots
			case <-time.After(time.Second):
				t.Fatal("slot retained after Wait")
			}
		})
	}
}

func TestJobCompletionIsNotRequestTimeout(t *testing.T) {
	p := mockStarted()
	started := make(chan struct{})
	run := newJobRunner(testHost, true, func(string, string, string) (process, Result) {
		close(started)
		return p, Result{}
	}, make(chan struct{}, 1), 30*time.Millisecond)
	job := run(context.Background(), testID, testOwner)
	await(t, started)
	if r := <-job.Result; r.Status != "timeout" {
		t.Fatalf("result: %+v", r)
	}
	if _, ok := <-job.Result; ok {
		t.Fatal("result channel not closed")
	}
	select {
	case <-job.Done:
		t.Fatal("request timeout released actual job")
	default:
	}
	close(p.wait)
	await(t, job.Done)
}

func TestCancelDuringLaunch(t *testing.T) {
	p := mockStarted()
	entered, allowStart := make(chan struct{}), make(chan struct{})
	slots := make(chan struct{}, 1)
	f := newRunner(testHost, true, func(string, string, string) (process, Result) {
		close(entered)
		<-allowStart
		return p, Result{}
	}, slots, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan Result, 1)
	go func() { returned <- f(ctx, testID, testOwner) }()
	await(t, entered)
	cancel()
	select {
	case r := <-returned:
		if r.Status != "canceled" {
			t.Fatalf("result=%+v", r)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel blocked on launch")
	}
	if r := f(context.Background(), testID, testOwner); r.Status != "busy" {
		t.Fatalf("slot released during launch: %+v", r)
	}
	close(allowStart)
	await(t, p.killed)
	close(p.wait)
	await(t, p.closed)
}

func TestRunnerGatesAndFailures(t *testing.T) {
	for _, tc := range []struct {
		name, host, id, owner, status string
		supported                     bool
	}{
		{"platform", testHost, testID, testOwner, "unsupported", false},
		{"remote", "tcp://localhost:2375", testID, testOwner, "unsupported", true},
		{"id", testHost, "short", testOwner, "invalid_request", true},
		{"owner", testHost, testID, "", "invalid_request", true},
		{"control-owner", testHost, testID, "user\nsecret", "invalid_request", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunner(tc.host, tc.supported, func(string, string, string) (process, Result) {
				t.Error("unexpected helper launch")
				return nil, Result{}
			}, make(chan struct{}, 1), time.Second)
			if r := f(context.Background(), tc.id, tc.owner); r.Status != tc.status || !validResult(r) {
				t.Fatalf("result=%+v", r)
			}
		})
	}
	f := newRunner(testHost, true, func(host, id, owner string) (process, Result) {
		if host != testHost || id != testID || owner != testOwner {
			t.Error("incorrect argument order")
		}
		return nil, fail("permission_denied", "sudo_unavailable")
	}, make(chan struct{}, 1), time.Second)
	for i := 0; i < 2; i++ {
		if r := f(context.Background(), testID, testOwner); r.Status != "permission_denied" {
			t.Fatalf("result=%+v", r)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r := f(ctx, testID, testOwner); r.Status != "canceled" {
		t.Fatalf("pre-canceled result=%+v", r)
	}
}

func TestUnsupportedPlatformDoesNotLaunch(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("unsupported platform only")
	}
	if r := <-New(testHost)(context.Background(), testID, testOwner).Result; r.Status != "unsupported" {
		t.Fatalf("result=%+v", r)
	}
	if r := helperMain(nil); r.Status != "unsupported" {
		t.Fatalf("helper result=%+v", r)
	}
}

func TestBoundedOutputAndSanitizedJSON(t *testing.T) {
	var b boundedOutput
	chunk := bytes.Repeat([]byte("x"), outputLimit*2)
	for i := 0; i < 1024; i++ {
		if n, err := b.Write(chunk); n != len(chunk) || err != nil {
			t.Fatalf("short write: %d %v", n, err)
		}
	}
	if len(b.data) != outputLimit || !b.overflow || decodeResult(&b).Error != "invalid_helper_result" {
		t.Fatal("unbounded or accepted oversized output")
	}
	for _, s := range []string{
		`{"status":"ok"} {"status":"ok"}`,
		`{"status":"failed","error":"token-secret"}`,
		`{"error":"token-secret"}`,
		`{"status":"ok","token":"secret"}`,
		`{"status":"unrecognized"}`,
		`{"status":"ok","duration_ms":-1}`,
		"sudo: password/token-secret",
	} {
		b := boundedOutput{}
		b.Write([]byte(s))
		r := decodeResult(&b)
		if r.Error != "invalid_helper_result" || strings.Contains(r.Error, "secret") {
			t.Fatalf("accepted unsafe JSON: %+v", r)
		}
	}
	r := Result{Status: "ok", BeforeBytes: 1, AfterBytes: 2, SwapBeforeBytes: 3, SwapAfterBytes: 4, DurationMS: 5}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	json.Unmarshal(data, &fields)
	if len(fields) != 6 {
		t.Fatalf("JSON fields=%s", data)
	}
	for _, key := range []string{"status", "before_bytes", "after_bytes", "swap_before_bytes", "swap_after_bytes", "duration_ms"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing %s", key)
		}
	}
	b = boundedOutput{}
	b.Write(data)
	if got := decodeResult(&b); got != r {
		t.Fatalf("roundtrip=%+v", got)
	}
}
