package execution

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/google/uuid"
)

type probeWriter struct {
	bytes    []byte
	exceeded bool
}

func (w *probeWriter) Write(p []byte) (int, error) {
	n := len(p)
	keep := 65536 - len(w.bytes)
	if keep > n {
		keep = n
	}
	w.bytes = append(w.bytes, p[:keep]...)
	w.exceeded = w.exceeded || keep < n
	return n, nil
}
func probeProtocol(ctx context.Context, binary string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--managed-capabilities")
	cmd.Env = engineEnv()
	cmd.WaitDelay = 100 * time.Millisecond
	output := &probeWriter{}
	cmd.Stdout = output
	cmd.Stderr = nil
	if cmd.Run() != nil || ctx.Err() != nil || output.exceeded || strictJSON(output.bytes) != nil {
		return false
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(output.bytes, &data) != nil {
		return false
	}
	if _, e := integer(data["protocolVersion"], 1, 1); e != nil {
		return false
	}
	backend, e := text(data["backend"], 1, 64)
	if e != nil || backend != Backend {
		return false
	}
	if strings.TrimSpace(string(data["managementRootFDs"])) != "true" {
		return false
	}
	for field, value := range map[string]int{"heartbeatSeconds": 1, "heartbeatTimeoutSeconds": 5, "maxFrameBytes": 65536} {
		if _, e := integer(data[field], value, value); e != nil {
			return false
		}
	}
	var features []string
	if json.Unmarshal(data["features"], &features) != nil {
		return false
	}
	for _, required := range []string{"start_gate", "exec_proof", "structured_workload", "private_control", "main_exit_reap", "main_exit_facts", "registered_directories", "pinned_mounts"} {
		found := false
		for _, feature := range features {
			if feature == required {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// probeMode reports cleanup separately; only the owning dispatcher may retain
// occupancy or publish capability state.
func (b *backend) probeMode(ctx context.Context, shutdown <-chan struct{}, revision, mode string) (available, clean bool) {
	hostPID, e := os.Readlink("/proc/self/ns/pid")
	if e != nil {
		return false, true
	}
	hostNet, e := os.Readlink("/proc/self/ns/net")
	if e != nil {
		return false, true
	}
	fs := Filesystem{ReadOnly: []string{}, ReadWrite: []string{}, Hidden: []string{}}
	for _, p := range []string{"/usr", "/bin", "/lib", "/lib64", "/sbin", "/etc"} {
		if _, e := os.Stat(p); e == nil {
			fs.ReadOnly = append(fs.ReadOnly, p)
		}
	}
	network := Network{Mode: mode}
	if mode == "restricted" {
		network.Policy = &Policy{Version: 1, DefaultAction: "deny", Allow: []DomainRule{}, Deny: []DomainRule{}, DenyCIDRs: []string{}}
	}
	// Both namespace comparisons and proxy assertions have positive controls.
	// A version flag, binary existence, or a failing workload proves nothing.
	source := `set -eu
printf 'PID=%s\n' "$(readlink /proc/self/ns/pid)"
printf 'NET=%s\n' "$(readlink /proc/self/ns/net)"
if [ -n "${HTTP_PROXY-}${HTTPS_PROXY-}${ALL_PROXY-}${http_proxy-}${https_proxy-}${all_proxy-}" ]; then printf 'PROXY=set\n'; else printf 'PROXY=clean\n'; fi
sleep 30 &
printf 'READY=verified\n'
`
	r := Resolved{Request: Request{Kind: "shell", Source: source, Timeout: 15, Env: map[string]string{}}, EffectiveSpec: Spec{Type: Backend, Filesystem: fs, Network: network}, DefaultsRevision: revision, Argv: []string{"/bin/sh"}, Extension: ".sh"}
	result, clean, apiErr := b.execute(ctx, shutdown, uuid.NewString(), r, time.Now())
	if !clean {
		return false, false
	}
	if apiErr != nil || !result.OK() || !result.OutputComplete || result.StdoutTruncated {
		return false, true
	}
	fields := map[string]string{}
	for _, line := range strings.Split(result.Stdout, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			fields[k] = v
		}
	}
	if fields["PID"] == "" || fields["PID"] == hostPID || fields["READY"] != "verified" {
		return false, true
	}
	if mode == "share" {
		return fields["NET"] == hostNet && fields["PROXY"] == "clean", true
	}
	if fields["NET"] == "" || fields["NET"] == hostNet {
		return false, true
	}
	if mode == "restricted" {
		return fields["PROXY"] == "set", true
	}
	return fields["PROXY"] == "clean", true
}
