//go:build linux

package mcpclient

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

func captureStdioRetirementEvidence(cmd *exec.Cmd) (StdioRetirementEvidence, bool) {
	if cmd == nil || cmd.Process == nil || cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid || cmd.SysProcAttr.Pgid != 0 {
		return StdioRetirementEvidence{}, false
	}
	pid := cmd.Process.Pid
	if pgid, err := syscall.Getpgid(pid); err != nil || pgid != pid {
		return StdioRetirementEvidence{}, false
	}
	boot, namespace := stdioRecoveryScope()
	evidence := StdioRetirementEvidence{BootID: boot, PIDNamespace: namespace, PGID: pid}
	return evidence, evidence.Valid()
}

func startupStdioGroupAbsent(evidence StdioRetirementEvidence) bool {
	if !evidence.Valid() {
		return false
	}
	boot, namespace := stdioRecoveryScope()
	return evidence.BootID == boot && evidence.PIDNamespace == namespace &&
		syscall.Kill(-evidence.PGID, 0) == syscall.ESRCH
}

func stdioRecoveryScope() (boot, namespace string) {
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", ""
	}
	link, err := os.Readlink("/proc/self/ns/pid")
	inode, prefix := strings.CutPrefix(link, "pid:[")
	inode, suffix := strings.CutSuffix(inode, "]")
	if err != nil || !prefix || !suffix {
		return "", ""
	}
	// A procfs mounted in an ancestor namespace would describe its PID 1,
	// not ours. NSpid lists IDs starting from the procfs mount's namespace.
	status, err := os.ReadFile("/proc/self/status")
	if err != nil || !hasProcField(status, "NSpid:", strconv.Itoa(os.Getpid())) {
		return "", ""
	}
	// nsfs inode numbers can be reused. Bind the namespace incarnation to
	// its init's boot-relative start tick. Require init to predate this
	// process by at least one tick, so a later init cannot tie on that tick.
	// Unknown or shifted boottime offsets make the tick incomparable.
	timeNS, errTime := os.Readlink("/proc/self/ns/time")
	childTimeNS, errChildTime := os.Readlink("/proc/self/ns/time_for_children")
	offsets, err := os.ReadFile("/proc/self/timens_offsets")
	if errTime != nil || errChildTime != nil || timeNS != childTimeNS || err != nil || !hasProcField(offsets, "boottime", "0 0") {
		return "", ""
	}
	initStart, okInit := procStartTick("/proc/1/stat")
	selfStart, okSelf := procStartTick("/proc/self/stat")
	if !okInit || !okSelf || initStart >= selfStart {
		return "", ""
	}
	return strings.TrimSuffix(string(bootID), "\n"), inode + ":" + strconv.FormatUint(initStart, 10)
}

func hasProcField(body []byte, name, value string) bool {
	for line := range strings.SplitSeq(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == name {
			return strings.Join(fields[1:], " ") == value
		}
	}
	return false
}

func procStartTick(path string) (uint64, bool) {
	stat, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	// comm, field 2, may contain spaces or parentheses.
	end := strings.LastIndexByte(string(stat), ')')
	fields := strings.Fields(string(stat[end+1:]))
	if end < 0 || len(fields) <= 19 {
		return 0, false
	}
	start, err := strconv.ParseUint(fields[19], 10, 64) // field 22
	return start, err == nil
}
