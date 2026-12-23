package hoststats

import (
	"os"
	"path/filepath"
	"testing"
)

func writeProcFixture(t *testing.T, root, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestProcCPUDifference(t *testing.T) {
	root := t.TempDir()
	writeProcFixture(t, root, "meminfo", "MemTotal: 1000 kB\nMemAvailable: 250 kB\n")
	writeProcFixture(t, root, "stat", "cpu 100 20 30 400 50 6 7 8 90 15\ncpu0 1 2 3 4\n")
	first := readProc(root)
	if first.cpu == nil || first.memoryUsed == nil || *first.memoryUsed != 750*1024 ||
		first.memoryTotal == nil || *first.memoryTotal != 1000*1024 {
		t.Fatalf("incorrect initial proc sample: %+v", first)
	}
	writeProcFixture(t, root, "stat", "cpu 130 20 40 430 70 11 12 8 120 20\n")
	second := readProc(root)
	percent, ok := cpuPercent(*first.cpu, *second.cpu)
	// Busy delta is 50, idle+iowait delta is 50. Guest is already in user/nice.
	if !ok || percent != 50 {
		t.Fatalf("CPU difference = %v, %v; want 50%% (guest not counted twice)", percent, ok)
	}
}

func TestCPUInvalidDeltas(t *testing.T) {
	for _, tc := range []struct {
		name     string
		previous cpuCounters
		current  cpuCounters
	}{
		{"zero delta", cpuCounters{1, 2, 3, 4}, cpuCounters{1, 2, 3, 4}},
		{"counter rollback despite growing total", cpuCounters{10, 0, 0, 10}, cpuCounters{9, 0, 0, 100}},
		{"iowait rollback", cpuCounters{10, 0, 0, 10, 5}, cpuCounters{20, 0, 0, 20, 4}},
		{"overflow", cpuCounters{}, cpuCounters{^uint64(0), 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if percent, ok := cpuPercent(tc.previous, tc.current); ok {
				t.Fatalf("invalid counters yielded %v%%", percent)
			}
		})
	}
	if percent, ok := cpuPercent(cpuCounters{}, cpuCounters{0, 0, 0, 10}); !ok || percent != 0 {
		t.Fatalf("valid idle sample = %v, %v", percent, ok)
	}
}

func TestProcUnavailableDoesNotLeakErrors(t *testing.T) {
	root := t.TempDir()
	out := readProc(root)
	if out.cpu != nil || out.memoryUsed != nil || out.memoryTotal != nil ||
		out.cpuReason != ReasonCPUSampleUnavailable || out.memoryReason != ReasonMemorySampleUnavailable {
		t.Fatalf("missing files should yield only stable reasons: %+v", out)
	}
	writeProcFixture(t, root, "stat", "cpu 1 invalid 3 4\n")
	writeProcFixture(t, root, "meminfo", "MemTotal: 1000 kB\nMemFree: 500 kB\n")
	out = readProc(root)
	if out.cpu != nil || out.memoryUsed != nil || out.memoryTotal != nil {
		t.Fatalf("malformed CPU or missing MemAvailable fabricated a measurement: %+v", out)
	}
}

func TestParseMemoryValidation(t *testing.T) {
	for _, data := range []string{
		"MemAvailable: 1 kB\n",
		"MemTotal: 10 kB\n",
		"MemTotal: 0 kB\nMemAvailable: 0 kB\n",
		"MemTotal: 10 kB\nMemAvailable: 11 kB\n",
		"MemTotal: 10 MB\nMemAvailable: 1 kB\n",
		"MemTotal: invalid kB\nMemAvailable: 1 kB\n",
		"MemTotal: 18446744073709551615 kB\nMemAvailable: 1 kB\n",
	} {
		if _, _, ok := parseMemory(data); ok {
			t.Errorf("accepted invalid memory sample %q", data)
		}
	}
	used, total, ok := parseMemory("MemTotal: 10 kB\nMemAvailable: 10 kB\n")
	if !ok || used != 0 || total != 10*1024 {
		t.Fatalf("valid zero usage = %d, %d, %v", used, total, ok)
	}
}

func TestParseCPUValidation(t *testing.T) {
	for _, data := range []string{"cpu0 1 2 3 4\n", "cpu 1 2 3\n", "cpu -1 2 3 4\n", "cpu 1 2 nope 4\n"} {
		if _, ok := parseCPU(data); ok {
			t.Errorf("accepted invalid CPU sample %q", data)
		}
	}
}
