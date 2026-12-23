package reclaim

import (
	"context"
	"errors"
	"io/fs"
	"strconv"
	"syscall"
	"testing"
)

const testID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
const testHost = "unix:///var/run/docker.sock"
const testOwner = "owner-a"

type mockGroup struct {
	files       map[string]string
	readErrors  map[string]error
	writes      []uint64
	writeErr    error
	after       string
	swapAfter   string
	afterReads  int
	frozenReads int
	thaw        bool
}

func newMockGroup() *mockGroup {
	return &mockGroup{
		files: map[string]string{"cgroup.controllers": "cpu memory io\n", "cgroup.events": "populated 1\nfrozen 1\n",
			"memory.current": "67108864\n", "memory.swap.current": "1024\n"},
		readErrors: make(map[string]error), after: "33554432\n", swapAfter: "2048\n",
	}
}

func (g *mockGroup) Read(name string) ([]byte, error) {
	if err := g.readErrors[name]; err != nil {
		return nil, err
	}
	if name == "cgroup.events" {
		g.frozenReads++
		if g.thaw && g.frozenReads > 1 {
			return []byte("frozen 0\n"), nil
		}
	}
	if len(g.writes) > 0 {
		switch name {
		case "memory.current":
			g.afterReads++
			return []byte(g.after), nil
		case "memory.swap.current":
			g.afterReads++
			return []byte(g.swapAfter), nil
		}
	}
	value, ok := g.files[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(value), nil
}

func (g *mockGroup) Method() string                          { return "memory.reclaim" }
func (g *mockGroup) Frozen() (bool, error)                   { return frozen(g) }
func (g *mockGroup) Counters() (uint64, uint64, bool, error) { return counters(g) }
func (g *mockGroup) Reclaim(_ context.Context, bytes uint64) error {
	g.writes = append(g.writes, bytes)
	return g.writeErr
}
func (g *mockGroup) Same(other group) bool { return g == other }
func (g *mockGroup) Close()                {}

func owned() inspection {
	return inspection{id: testID, labels: map[string]string{"managed-by": "agentcomputer", "agentcomputer.owner": testOwner,
		"agentcomputer.strategy": "persistent"}, pid: 123, running: true, paused: true}
}

func mockEnvironment(g *mockGroup) environment {
	return environment{
		inspect: func(context.Context, string) (inspection, error) { return owned(), nil },
		path:    func(int, string) (string, error) { return "docker/" + testID, nil },
		open:    func(string) (group, error) { return g, nil },
	}
}

func TestRunReclaim(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		writeErr     error
	}{
		{"success", "ok", nil},
		{"partial", "partial", syscall.EAGAIN},
		{"busy-partial", "partial", syscall.EBUSY},
		{"permission", "permission_denied", fs.ErrPermission},
		{"failure", "failed", errors.New("secret user value")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newMockGroup()
			g.writeErr = tc.writeErr
			r := run(context.Background(), testID, testOwner, mockEnvironment(g))
			if r.Status != tc.status || !validResult(r) {
				t.Fatalf("result: %+v", r)
			}
			if len(g.writes) != 1 || g.writes[0] != 64<<20 || g.afterReads != 2 {
				t.Fatalf("writes=%v, after reads=%d", g.writes, g.afterReads)
			}
			if r.BeforeBytes != 64<<20 || r.AfterBytes != 32<<20 || r.SwapBeforeBytes != 1024 || r.SwapAfterBytes != 2048 || r.ReclaimedBytes != 32<<20 || !r.CountersValid || !r.SwapKnown || !r.PolicyRestored || r.Method != "memory.reclaim" {
				t.Fatalf("counters: %+v", r)
			}
		})
	}
}

func TestInspectionGates(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		mutate       func(*inspection)
	}{
		{"wrong-id", "ownership_mismatch", func(s *inspection) { s.id = testID[:12] }},
		{"manager", "ownership_mismatch", func(s *inspection) { s.labels["managed-by"] = "other" }},
		{"owner", "ownership_mismatch", func(s *inspection) { s.labels["agentcomputer.owner"] = "other" }},
		{"strategy", "ownership_mismatch", func(s *inspection) { s.labels["agentcomputer.strategy"] = "per_call" }},
		{"missing-labels", "ownership_mismatch", func(s *inspection) { s.labels = nil }},
		{"stopped", "not_paused", func(s *inspection) { s.running = false }},
		{"unpaused", "not_paused", func(s *inspection) { s.paused = false }},
		{"pid-zero", "not_paused", func(s *inspection) { s.pid = 0 }},
		{"pid-negative", "not_paused", func(s *inspection) { s.pid = -1 }},
	} {
		for _, second := range []bool{false, true} {
			t.Run(tc.name+"/second="+strconv.FormatBool(second), func(t *testing.T) {
				g := newMockGroup()
				e := mockEnvironment(g)
				calls := 0
				e.inspect = func(context.Context, string) (inspection, error) {
					calls++
					s := owned()
					if !second || calls == 2 {
						tc.mutate(&s)
					}
					return s, nil
				}
				r := run(context.Background(), testID, testOwner, e)
				if r.Status != tc.status || len(g.writes) != 0 {
					t.Fatalf("result=%+v writes=%v", r, g.writes)
				}
			})
		}
	}
}

func TestWakeAndReplacement(t *testing.T) {
	for _, name := range []string{"pid", "path", "inode", "frozen", "cancel"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			g := newMockGroup()
			e := mockEnvironment(g)
			inspects, paths, opens := 0, 0, 0
			e.inspect = func(context.Context, string) (inspection, error) {
				inspects++
				s := owned()
				if inspects == 2 {
					if name == "pid" {
						s.pid++
					}
					if name == "cancel" {
						cancel()
					}
				}
				return s, nil
			}
			e.path = func(int, string) (string, error) {
				paths++
				if paths == 2 && name == "path" {
					return "other/" + testID, nil
				}
				return "docker/" + testID, nil
			}
			e.open = func(string) (group, error) {
				opens++
				if opens == 2 && name == "inode" {
					return newMockGroup(), nil
				}
				return g, nil
			}
			g.thaw = name == "frozen"
			r := run(ctx, testID, testOwner, e)
			if len(g.writes) != 0 || (r.Status != "not_paused" && r.Status != "canceled") {
				t.Fatalf("result=%+v writes=%v", r, g.writes)
			}
		})
	}
}

func TestMemoryGates(t *testing.T) {
	for _, tc := range []struct {
		name, file, value, status string
	}{
		{"not-frozen", "cgroup.events", "populated 1\nfrozen 0\n", "not_paused"},
		{"no-frozen", "cgroup.events", "populated 1\n", "not_paused"},
		{"duplicate-frozen", "cgroup.events", "frozen 1\nfrozen 1\n", "not_paused"},
		{"invalid-current", "memory.current", "max\n", "failed"},
		{"invalid-swap", "memory.swap.current", "-1\n", "failed"},
		{"tiny", "memory.current", "16777215\n", "skipped"},
		{"empty", "memory.current", "0\n", "skipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newMockGroup()
			g.files[tc.file] = tc.value
			r := run(context.Background(), testID, testOwner, mockEnvironment(g))
			if r.Status != tc.status || len(g.writes) != 0 {
				t.Fatalf("result=%+v writes=%v", r, g.writes)
			}
		})
	}
}

func TestWithoutSwap(t *testing.T) {
	for _, absent := range []bool{false, true} {
		g := newMockGroup()
		g.files["memory.swap.current"], g.swapAfter = "0\n", "0\n"
		if absent {
			g.readErrors["memory.swap.current"] = fs.ErrNotExist
		}
		r := run(context.Background(), testID, testOwner, mockEnvironment(g))
		if r.Status != "ok" || len(g.writes) != 1 || r.SwapBeforeBytes != 0 || r.SwapAfterBytes != 0 || r.SwapKnown == absent || !r.CountersValid {
			t.Fatalf("absent=%v result=%+v", absent, r)
		}
	}
}

func TestMissingReclaimAndAfterCounterFailure(t *testing.T) {
	g := newMockGroup()
	e := mockEnvironment(g)
	e.open = func(string) (group, error) { return nil, fs.ErrNotExist }
	if r := run(context.Background(), testID, testOwner, e); r.Status != "unsupported" || len(g.writes) != 0 {
		t.Fatalf("missing reclaim: %+v", r)
	}
	g.writeErr, g.after = syscall.EAGAIN, "invalid"
	if r := run(context.Background(), testID, testOwner, mockEnvironment(g)); r.Status != "failed" || r.Error != "counter_read_failed" || r.CountersValid || r.ReclaimedBytes != 0 || r.AfterBytes != r.BeforeBytes || len(g.writes) != 1 || g.afterReads != 2 {
		t.Fatalf("invalid after counter: %+v", r)
	}
}

func TestPermissionFailuresAndNoInventedSavings(t *testing.T) {
	for _, file := range []string{"cgroup.events", "memory.current", "memory.swap.current"} {
		g := newMockGroup()
		g.readErrors[file] = fs.ErrPermission
		r := run(context.Background(), testID, testOwner, mockEnvironment(g))
		if r.Status != "permission_denied" || r.Error != "access_denied" || len(g.writes) != 0 {
			t.Fatalf("file=%s result=%+v", file, r)
		}
	}
	g := newMockGroup()
	g.after = g.files["memory.current"]
	g.files["memory.swap.current"], g.swapAfter = "0", "0"
	r := run(context.Background(), testID, testOwner, mockEnvironment(g))
	if r.Status != "skipped" || r.Error != "reclaim_no_progress" || r.ReclaimedBytes != 0 || r.BeforeBytes != r.AfterBytes || r.SwapBeforeBytes != 0 || r.SwapAfterBytes != 0 {
		t.Fatalf("invented savings: %+v", r)
	}
}

func TestBusyRequiresMeasuredProgress(t *testing.T) {
	for _, writeErr := range []error{nil, syscall.EAGAIN, syscall.EBUSY} {
		for _, after := range []string{"67108864", "67108865", "broken"} {
			g := newMockGroup()
			g.writeErr, g.after = writeErr, after
			r := run(context.Background(), testID, testOwner, mockEnvironment(g))
			if r.ReclaimedBytes != 0 || r.Status == "partial" || !validResult(r) || len(g.writes) != 1 || g.afterReads != 2 {
				t.Fatalf("err=%v after=%s result=%+v", writeErr, after, r)
			}
			if after == "broken" {
				if r.CountersValid || r.Error != "counter_read_failed" || r.AfterBytes != r.BeforeBytes {
					t.Fatal(r)
				}
			} else if !r.CountersValid || r.Error != "reclaim_no_progress" {
				t.Fatal(r)
			}
			if errno, ok := writeErr.(syscall.Errno); ok && r.Errno != int(errno) {
				t.Fatalf("missing errno: %+v", r)
			}
		}
	}
}

type semanticMock struct {
	reads  int
	writes int
	method string
}

func (g *semanticMock) Method() string      { return g.method }
func (*semanticMock) Frozen() (bool, error) { return true, nil }
func (g *semanticMock) Counters() (uint64, uint64, bool, error) {
	g.reads++
	if g.reads == 1 {
		return 64 << 20, 0, false, nil
	}
	return 32 << 20, 0, false, nil
}
func (g *semanticMock) Reclaim(context.Context, uint64) error {
	g.writes++
	g.method = "memory.limit_in_bytes"
	return nil
}
func (g *semanticMock) Same(other group) bool { return g == other }
func (*semanticMock) Close()                  {}

func TestEngineUsesControllerIndependentSemantics(t *testing.T) {
	g := &semanticMock{method: "memory.force_empty"}
	e := mockEnvironment(newMockGroup())
	e.open = func(string) (group, error) { return g, nil }
	r := run(context.Background(), testID, testOwner, e)
	if r.Status != "ok" || r.Method != "memory.limit_in_bytes" || r.SwapKnown || !r.CountersValid || r.ReclaimedBytes != 32<<20 || g.reads != 2 || g.writes != 1 {
		t.Fatalf("result=%+v group=%+v", r, g)
	}
}

type restoreFailure struct{}

func (restoreFailure) Error() string          { return "restore failed" }
func (restoreFailure) PolicyRestored() bool   { return false }
func (restoreFailure) ReclaimFailure() Result { return fail("failed", "policy_restore_failed") }

func TestRestoreFailureKeepsMeasuredCounters(t *testing.T) {
	g := newMockGroup()
	g.writeErr = errors.Join(syscall.EBUSY, restoreFailure{})
	r := run(context.Background(), testID, testOwner, mockEnvironment(g))
	if r.Status != "failed" || r.Error != "policy_restore_failed" || r.PolicyRestored || !r.CountersValid || r.ReclaimedBytes != 32<<20 || r.Errno != int(syscall.EBUSY) {
		t.Fatal(r)
	}
}
