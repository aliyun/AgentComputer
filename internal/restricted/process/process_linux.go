//go:build linux

package process

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func processTable() ([]processInfo, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var processes []byte
	var result []processInfo
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		processes, err = os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue // Processes can disappear during enumeration.
		}
		if p, ok := parseProcStat(pid, string(processes)); ok {
			result = append(result, p)
		}
	}
	return result, nil
}

func parseProcStat(pid int, stat string) (processInfo, bool) {
	// comm may contain spaces and parentheses; the final ')' ends field 2.
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return processInfo{}, false
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 20 {
		return processInfo{}, false
	}
	parent, err1 := strconv.Atoi(fields[1])
	group, err2 := strconv.Atoi(fields[2])
	start, err3 := strconv.ParseUint(fields[19], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return processInfo{}, false
	}
	return processInfo{pid: pid, parent: parent, group: group, start: start,
		live: fields[0] != "Z" && fields[0] != "X" && fields[0] != "x"}, true
}

// Freeze each parent before discovering children, including children spawned by
// non-main Go threads. Stopped parents cannot fork or reap/reuse a child's PID.
func killDescendants(pid int) {
	if syscall.Kill(pid, syscall.SIGSTOP) != nil {
		return
	}
	// SIGSTOP delivery is asynchronous; wait for the parent to stop before
	// trusting its child list. Bound this wait even for uninterruptible tasks.
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
		if err != nil {
			return
		}
		stopped := false
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "State:") {
				fields := strings.Fields(line)
				stopped = len(fields) > 1 && (fields[1] == "T" || fields[1] == "t" || fields[1] == "Z")
				break
			}
		}
		if stopped {
			break
		}
		time.Sleep(time.Millisecond)
	}
	tasks, _ := filepath.Glob("/proc/" + strconv.Itoa(pid) + "/task/*/children")
	var children []int
	for _, task := range tasks {
		data, err := os.ReadFile(task)
		if err != nil {
			continue
		}
		for _, field := range strings.Fields(string(data)) {
			child, err := strconv.Atoi(field)
			if err == nil && child > 1 {
				children = append(children, child)
				killDescendants(child)
			}
		}
	}
	for _, child := range children {
		_ = syscall.Kill(child, syscall.SIGKILL)
	}
}
