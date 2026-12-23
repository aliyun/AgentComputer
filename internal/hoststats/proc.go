package hoststats

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func readProc(root string) collection {
	out := collection{
		cpuReason:    ReasonCPUSampleUnavailable,
		memoryReason: ReasonMemorySampleUnavailable,
	}
	if data, err := os.ReadFile(filepath.Join(root, "stat")); err == nil {
		if counters, ok := parseCPU(string(data)); ok {
			out.cpu = &counters
			out.cpuReason = ""
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "meminfo")); err == nil {
		if used, total, ok := parseMemory(string(data)); ok {
			out.memoryUsed, out.memoryTotal = &used, &total
			out.memoryReason = ""
		}
	}
	return out
}

func parseCPU(data string) (cpuCounters, bool) {
	scanner := bufio.NewScanner(strings.NewReader(data))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || fields[0] != "cpu" {
			continue
		}
		var counters cpuCounters
		if len(fields) < 5 { // user, nice, system and idle are required
			return counters, false
		}
		for i := range counters {
			if i+1 >= len(fields) { // older kernels omit optional counters
				break
			}
			value, err := strconv.ParseUint(fields[i+1], 10, 64)
			if err != nil {
				return cpuCounters{}, false
			}
			counters[i] = value
		}
		return counters, true
	}
	return cpuCounters{}, false
}

func parseMemory(data string) (used, total uint64, ok bool) {
	var available uint64
	var haveTotal, haveAvailable bool
	scanner := bufio.NewScanner(strings.NewReader(data))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || (fields[0] != "MemTotal:" && fields[0] != "MemAvailable:") {
			continue
		}
		if len(fields) != 3 || fields[2] != "kB" {
			return 0, 0, false
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil || value > ^uint64(0)/1024 {
			return 0, 0, false
		}
		if fields[0] == "MemTotal:" {
			total, haveTotal = value*1024, true
		} else {
			available, haveAvailable = value*1024, true
		}
	}
	if scanner.Err() != nil || !haveTotal || !haveAvailable || total == 0 || available > total {
		return 0, 0, false
	}
	return total - available, total, true
}
