//go:build linux

package main

import (
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/aliyun/AgentComputer/confine/managed"
	"github.com/aliyun/AgentComputer/confine/runner"
)

// Match flag's lexical boundaries: a script or ordinary flag value named like
// a managed flag must not change an existing CLI invocation's interpretation.
func managedInvocationRequested(argv []string) bool {
	values := map[string]bool{"network": true, "network-policy": true, "ro-bind": true, "bind": true, "hide": true, "config": true, "c": true, "command": true, "f": true, "script": true, "w": true, "workdir": true, "t": true, "timeout": true, "bwrap": true, "L": true, "log-file": true, "id": true}
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" || !strings.HasPrefix(arg, "-") || arg == "-" {
			break
		}
		name, _, hasValue := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		if name == "managed-capabilities" || name == "managed-spec" || name == "control-fd" {
			return true
		}
		if values[name] && !hasValue {
			i++
		}
	}
	return false
}

func runManagedInvocation(argv []string, stdout io.Writer) int {
	fs := flag.NewFlagSet("confine-managed", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var capabilities bool
	var specFile string
	var fd int
	fs.BoolVar(&capabilities, "managed-capabilities", false, "managed protocol compatibility")
	fs.StringVar(&specFile, "managed-spec", "", "private managed spec @file")
	fs.IntVar(&fd, "control-fd", 0, "private service control FD")
	if fs.Parse(argv) != nil || len(fs.Args()) != 0 {
		return 2
	}
	count := 0
	fs.Visit(func(*flag.Flag) { count++ })
	if capabilities {
		if count != 1 {
			return 2
		}
		// This is compatibility metadata, never a claim that bwrap/kernel or a
		// selected network mode has passed an actual execution probe.
		return writeManagedCapabilities(stdout)
	}
	if count != 2 || fd != 3 || !strings.HasPrefix(specFile, "@") || !filepath.IsAbs(specFile[1:]) {
		return 2
	}
	file, err := os.OpenFile(specFile[1:], os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return 1
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return 1
	}
	data, err := io.ReadAll(io.LimitReader(file, managed.MaxSpecBytes+1))
	if err != nil {
		return 1
	}
	spec, err := managed.ParseSpec(data)
	if err != nil {
		// No trustworthy executionId can be recovered from an invalid envelope.
		// The service treats the missing finished frame as a protocol failure.
		return 1
	}
	return runner.RunManagedCLI(spec, fd, os.Stdout, os.Stderr)
}

func writeManagedCapabilities(stdout io.Writer) int {
	value := struct {
		ProtocolVersion         int      `json:"protocolVersion"`
		Backend                 string   `json:"backend"`
		ManagementRootFDs       bool     `json:"managementRootFDs"`
		NetworkModes            []string `json:"networkModes"`
		Features                []string `json:"features"`
		HeartbeatSeconds        int      `json:"heartbeatSeconds"`
		HeartbeatTimeoutSeconds int      `json:"heartbeatTimeoutSeconds"`
		MaxFrameBytes           int      `json:"maxFrameBytes"`
	}{1, "local-restricted", true, []string{"unshare", "share", "restricted"}, []string{"start_gate", "exec_proof", "structured_workload", "private_control", "main_exit_reap", "main_exit_facts", "registered_directories", "pinned_mounts"}, 1, 5, managed.MaxFrameBytes}
	if json.NewEncoder(stdout).Encode(value) != nil {
		return 1
	}
	return 0
}
