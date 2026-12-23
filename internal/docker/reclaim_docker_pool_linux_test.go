//go:build linux

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/docker/reclaim"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

func init() {
	// Sanitized helper environments require dispatch by dedicated argv.
	if len(os.Args) > 1 && os.Args[1] == reclaim.Argument {
		os.Exit(reclaim.Main(os.Args[2:]))
	}
}

const poolReclaimTestLabel = "agentcomputer.reclaim-pool-test"

func TestDockerPoolReclaimLifecycle(t *testing.T) {
	if os.Getenv("AC_RECLAIM_DOCKER_TEST") != "1" {
		t.Skip("opt in with AC_RECLAIM_DOCKER_TEST=1 on a disposable local Docker VM")
	}
	if os.Geteuid() != 0 {
		t.Fatal("run the static docker test binary as root from a trusted executable path")
	}
	binary := os.Getenv("AC_RECLAIM_WORKLOAD_BINARY")
	if !filepath.IsAbs(binary) {
		t.Fatal("AC_RECLAIM_WORKLOAD_BINARY must be an absolute host path to the static reclaim test binary")
	}
	probe, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	st, err := probe.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		t.Fatal("workload binary must be a nonempty regular file")
	}
	elfFile, err := elf.NewFile(probe)
	if err != nil {
		t.Fatal("workload must be a static Linux ELF:", err)
	}
	machine := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[runtime.GOARCH]
	if machine == elf.EM_NONE || elfFile.Machine != machine {
		t.Fatal("workload ELF architecture does not match this Docker VM")
	}
	for _, segment := range elfFile.Progs {
		if segment.Type == elf.PT_INTERP {
			t.Fatal("workload must be statically linked (CGO_ENABLED=0)")
		}
	}

	const host = "unix:///var/run/docker.sock"
	raw, err := client.New(client.WithHost(host), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	cli := mobyClient{cli: raw}
	// Keep the client open until later resource-cleanup callbacks finish.
	t.Cleanup(func() { _ = cli.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pingCtx, pingCancel := context.WithTimeout(ctx, cleanupTimeout)
	_, err = cli.Ping(pingCtx)
	pingCancel()
	if err != nil {
		t.Fatal("local Docker daemon:", err)
	}
	var nonce [12]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	runID := "ac-reclaim-pool-" + hex.EncodeToString(nonce[:])
	owner := "ac-reclaim-pool-testowner-" + hex.EncodeToString(nonce[:])
	var imageID, id string
	var p *ContainerPool
	preserve := false
	t.Cleanup(func() {
		helperExitConfirmed := true
		if p != nil {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
			p.Shutdown(shutdownCtx)
			select {
			case <-p.scannerDone:
			case <-shutdownCtx.Done():
				preserve = true
				t.Error("pool scanner did not stop within cleanup budget")
			}
			shutdownCancel()
			p.mu.RLock()
			outstanding := p.reclaims
			p.mu.RUnlock()
			if outstanding != 0 {
				helperExitConfirmed = false
				preserve = true
				t.Errorf("retaining container %s: %d reclaim helpers have unconfirmed exit; do not thaw or force-delete", id, outstanding)
			}
		}
		if preserve {
			t.Logf("POOL_RECLAIM_EVIDENCE=%s", poolReclaimJSON(map[string]any{
				"lifecycle": "retained", "container_id": id, "image_id": imageID, "owner": owner, "helper_exit_confirmed": helperExitConfirmed,
			}))
			return
		}
		if id != "" {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), cleanupTimeout)
			info, inspectErr := cli.ContainerInspect(cleanCtx, id)
			if inspectErr == nil {
				if info.ID != id || info.Image != imageID || info.Config == nil ||
					!ownedContainer(info.Config.Labels, owner) || info.Config.Labels[poolReclaimTestLabel] != runID {
					t.Error("refusing cleanup of a container without this test's exact identity/labels")
					cleanCancel()
					return
				}
				_, inspectErr = raw.ContainerRemove(cleanCtx, id, client.ContainerRemoveOptions{Force: true})
			}
			cleanCancel()
			if inspectErr != nil && !errdefs.IsNotFound(inspectErr) {
				t.Error("owned container cleanup:", inspectErr)
				return // Keep its image too. Never scan for unrelated containers.
			}
		}
		if imageID != "" {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), cleanupTimeout)
			info, _, inspectErr := cli.ImageInspectWithRaw(cleanCtx, imageID)
			cleanCancel()
			if inspectErr != nil || info.ID != imageID || info.Config == nil ||
				info.Config.Labels[poolReclaimTestLabel] != runID || info.Config.Labels[ownerLabel] != owner {
				t.Error("refusing cleanup of image without this test's exact identity/labels")
				return
			}
			if _, removeErr := poolReclaimDocker(context.Background(), host, nil, "image", "rm", imageID); removeErr != nil {
				t.Error(removeErr)
			}
		}
		// Production reclaim journals/locks are deliberately left untouched.
	})

	var rootfs bytes.Buffer
	tw := tar.NewWriter(&rootfs)
	for _, directory := range []struct {
		name string
		mode int64
	}{{"var/", 0755}, {"var/tmp/", 01777}} {
		if err = tw.WriteHeader(&tar.Header{Name: directory.name, Mode: directory.mode, Typeflag: tar.TypeDir}); err != nil {
			t.Fatal(err)
		}
	}
	if err = tw.WriteHeader(&tar.Header{Name: "probe", Mode: 0755, Size: st.Size(), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(tw, probe); err != nil {
		t.Fatal(err)
	}
	if err = tw.Close(); err != nil {
		t.Fatal(err)
	}
	imageID, err = poolReclaimDocker(ctx, host, &rootfs, "import",
		"--change", "LABEL "+poolReclaimTestLabel+"="+runID,
		"--change", "LABEL "+ownerLabel+"="+owner, "-", runID+":probe")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(imageID, "sha256:") || !fullContainerID(strings.TrimPrefix(imageID, "sha256:")) {
		t.Fatal("Docker import must return an immutable image ID")
	}
	policy := ContainerPolicy{Options: RunOptions{
		Memory: "256m", CPUs: "0.5", Network: "none",
		Env: map[string]string{"AC_RECLAIM_TEST_WORKLOAD": "1", "GOMAXPROCS": "2"},
	}}
	labels := containerLabels(owner)
	labels[poolReclaimTestLabel] = runID
	config := buildContainerConfig(imageID, labels, &policy.Options)
	config.Cmd = []string{"/probe"}
	hostConfig := buildHostConfig(nil, &policy.Options)
	pids := int64(64)
	hostConfig.PidsLimit = &pids
	swapEnabled := os.Getenv("AC_RECLAIM_TEST_SWAP") == "1"
	hostConfig.MemorySwap = hostConfig.Memory
	swappiness := int64(0)
	if swapEnabled {
		swaps, err := os.ReadFile("/proc/swaps")
		if err != nil || len(strings.Fields(string(swaps))) <= 5 {
			t.Fatal("swap-enabled pool test requires active host swap")
		}
		hostConfig.MemorySwap += 128 << 20
		swappiness = 60
	}
	hostConfig.MemorySwappiness = &swappiness
	hostConfig.CapDrop = []string{"ALL"}
	hostConfig.SecurityOpt = []string{"no-new-privileges"}
	hostConfig.LogConfig.Type = "json-file"
	hostConfig.LogConfig.Config = map[string]string{"max-size": "1m", "max-file": "1"}
	createCtx, createCancel := context.WithTimeout(ctx, cleanupTimeout)
	created, err := cli.ContainerCreate(createCtx, config, hostConfig, nil, nil, runID)
	createCancel()
	if err != nil {
		t.Fatal(err)
	}
	id = created.ID
	if !fullContainerID(id) {
		t.Fatal("Docker create must return the full container ID")
	}
	startCtx, startCancel := context.WithTimeout(ctx, cleanupTimeout)
	err = cli.ContainerStart(startCtx, id, client.ContainerStartOptions{})
	startCancel()
	if err != nil {
		t.Fatal(err)
	}
	ready := poolReclaimLogEvent(t, ctx, cli, id, "ready")
	if ready["anon_bytes"] != float64(64<<20) || ready["file_bytes"] != float64(64<<20) {
		t.Fatal("workload readiness must confirm touched 64 MiB anonymous memory and 64 MiB synced file")
	}

	// Empty Image avoids digest labels while retaining physical policy checks.
	p = NewContainerPool(cli, PoolConfig{Owner: owner, StateDir: t.TempDir(), IdleTimeout: time.Millisecond, Policy: policy})
	mc := &ManagedContainer{ID: id, Image: imageID, Status: "running", CreatedAt: time.Now(), LastUsed: time.Now().Add(-time.Second)}
	p.mu.Lock()
	p.reclaim, p.recoverReclaim = reclaim.New(cli.DaemonHost()), reclaim.Recover(cli.DaemonHost())
	p.containers[computerKey] = mc
	p.mu.Unlock()
	complete, err := p.beginRequest(id, "completed-pool-probe")
	if err != nil {
		t.Fatal(err)
	}
	if err = complete(); err != nil {
		t.Fatal(err)
	}
	if pending, journalErr := p.pendingRequests(id); pending || journalErr != nil {
		t.Fatalf("execution journal is not clean: pending=%t error=%v", pending, journalErr)
	}
	golden := poolReclaimSnapshot(t, ctx, cli, id, owner, runID)
	if golden.Paused {
		t.Fatal("workload was frozen before ContainerPool.freeze")
	}
	if err = p.freeze(mc); err != nil {
		t.Fatal("ContainerPool.freeze:", err)
	}
	poolReclaimWaitIdle(t, ctx, p)
	p.mu.RLock()
	status, epoch := mc.Status, mc.reclaimEpoch
	var result reclaim.Result
	published := mc.reclaimResult != nil
	if published {
		result = *mc.reclaimResult
	}
	p.mu.RUnlock()
	preserve = published && !result.PolicyRestored
	if status != "frozen" || epoch != 1 || !published {
		t.Fatalf("pool did not publish the completed real reclaim job: status=%s epoch=%d published=%t", status, epoch, published)
	}
	frozen := poolReclaimSnapshot(t, ctx, cli, id, owner, runID)
	if !frozen.Paused || frozen.PID != golden.PID || frozen.Cgroup != golden.Cgroup || !maps.Equal(frozen.Policy, golden.Policy) {
		t.Fatal("frozen container identity or exact golden memory policy changed")
	}
	observed := uint64(0)
	if golden.UsageBytes > frozen.UsageBytes {
		observed = golden.UsageBytes - frozen.UsageBytes
	}
	if (result.Status != "ok" && result.Status != "partial") || !result.CountersValid || !result.PolicyRestored ||
		result.ReclaimedBytes <= 32<<20 || observed <= 32<<20 || result.BeforeBytes < result.AfterBytes ||
		result.ReclaimedBytes != result.BeforeBytes-result.AfterBytes {
		t.Fatalf("real pool reclaim must release >32 MiB with valid counters/restored policy: %+v observed=%d", result, observed)
	}
	switch result.Method {
	case "memory.reclaim", "memory.force_empty", "memory.high", "memory.limit_in_bytes":
	default:
		t.Fatalf("unexpected reclaim method %q", result.Method)
	}
	wakeBegan := time.Now()
	wakeCtx, wakeCancel := context.WithTimeout(ctx, 10*time.Second)
	err = p.ensureRunning(wakeCtx, mc, nil)
	wakeCancel()
	wakeMS := time.Since(wakeBegan).Milliseconds()
	if err != nil {
		preserve = true
		t.Fatal("ContainerPool.ensureRunning (real recovery and policy validation):", err)
	}
	poolReclaimWaitIdle(t, ctx, p) // Recovery's Done, not just Result, authorizes cleanup.
	resumed := poolReclaimSnapshot(t, ctx, cli, id, owner, runID)
	listed := p.List()
	if resumed.Paused || resumed.PID != golden.PID || resumed.Cgroup != golden.Cgroup || !maps.Equal(resumed.Policy, golden.Policy) ||
		len(listed) != 1 || listed[0].ID != id || listed[0].Status != "running" || mc.ID != id || mc.Image != imageID {
		t.Fatal("pool wake did not retain the original running ID/PID/image and exact policy")
	}
	if _, err = poolReclaimDocker(ctx, host, nil, "exec", "--env", "AC_RECLAIM_TEST_SIGNAL=1",
		"--env", "AC_RECLAIM_TEST_WORKLOAD=0", id, "/probe"); err != nil {
		t.Fatal("signal /var/tmp/reclaim-resume:", err)
	}
	verified := poolReclaimLogEvent(t, ctx, cli, id, "verified")
	if verified["cycle"] != float64(1) || verified["anon_ok"] != true || verified["file_ok"] != true || verified["verified"] != true {
		t.Fatal("resumed anonymous hash/file integrity validation failed")
	}
	final := poolReclaimSnapshot(t, ctx, cli, id, owner, runID)
	if final.Paused || final.PID != golden.PID || final.Cgroup != golden.Cgroup || !maps.Equal(final.Policy, golden.Policy) {
		t.Fatal("verified workload lost its original identity/policy")
	}
	t.Logf("POOL_RECLAIM_EVIDENCE=%s", poolReclaimJSON(map[string]any{
		"lifecycle":    "running->pool.freeze->frozen->reclaim->pool.ensureRunning->running->verified",
		"container_id": id, "image_id": imageID, "owner": owner, "id_retained": true,
		"golden": golden, "frozen": frozen, "resumed": final, "ready": ready, "verified": verified,
		"reclaimed_bytes": result.ReclaimedBytes, "observed_reclaimed_bytes": observed, "method": result.Method,
		"counters_valid": result.CountersValid, "policy_restored": result.PolicyRestored, "result": result, "helper_exit_confirmed": true,
		"swap_enabled": swapEnabled, "wake_ms": wakeMS, "wake_and_verify_ms": time.Since(wakeBegan).Milliseconds(),
	}))
}

func poolReclaimJSON(value any) string {
	b, _ := json.Marshal(value)
	return string(b)
}

func poolReclaimWaitIdle(t *testing.T, parent context.Context, p *ContainerPool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	for {
		p.mu.RLock()
		outstanding, changed := p.reclaims, p.changed
		p.mu.RUnlock()
		if outstanding == 0 {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("pool still has %d reclaim jobs after bounded Done wait; retain frozen target", outstanding)
		}
	}
}

// Closing the stream bounds the demultiplexing goroutine on every exit.
func poolReclaimLogEvent(t *testing.T, parent context.Context, cli mobyClient, id, event string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	stream, err := cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, Follow: true, Tail: "20"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	writer := &poolReclaimEventWriter{event: event, found: make(chan map[string]any, 1)}
	done := make(chan error, 1)
	go func() {
		_, copyErr := stdcopy.StdCopy(writer, io.Discard, stream)
		done <- copyErr
	}()
	select {
	case record := <-writer.found:
		return record
	case copyErr := <-done:
		select {
		case record := <-writer.found:
			return record
		default:
		}
		t.Fatalf("workload logs ended before %s: %v", event, copyErr)
	case <-ctx.Done():
		t.Fatalf("bounded workload %s JSON wait: %v", event, ctx.Err())
	}
	return nil
}

type poolReclaimEventWriter struct {
	event   string
	pending []byte
	found   chan map[string]any
}

func (w *poolReclaimEventWriter) Write(b []byte) (int, error) {
	if len(w.pending)+len(b) > 64<<10 {
		return 0, errors.New("workload JSON exceeds log bound")
	}
	w.pending = append(w.pending, b...)
	for {
		line, rest, ok := bytes.Cut(w.pending, []byte{'\n'})
		if !ok {
			break
		}
		var record map[string]any
		if json.Unmarshal(line, &record) == nil && record["event"] == w.event {
			select {
			case w.found <- record:
			default:
			}
		}
		w.pending = rest
	}
	return len(b), nil
}

func poolReclaimDocker(parent context.Context, host string, stdin io.Reader, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", append([]string{"--host", host}, args...)...)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}
	cmd.Stdin = stdin
	cmd.WaitDelay = 100 * time.Millisecond
	var stdout, stderr poolReclaimCommandOutput
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return strings.TrimSpace(stdout.String()), fmt.Errorf("docker %s: %w: %s", args[0], err, stderr.String())
	}
	if stdout.overflow || stderr.overflow {
		return "", fmt.Errorf("docker %s output exceeds test bound", args[0])
	}
	return strings.TrimSpace(stdout.String()), nil
}

type poolReclaimCommandOutput struct {
	bytes.Buffer
	overflow bool
}

func (b *poolReclaimCommandOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := (64 << 10) - b.Len()
	if len(p) > remaining {
		p, b.overflow = p[:remaining], true
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

type poolReclaimGolden struct {
	PID        int               `json:"pid"`
	Paused     bool              `json:"paused"`
	Cgroup     string            `json:"cgroup"`
	UsageBytes uint64            `json:"usage_bytes"`
	Policy     map[string]string `json:"policy"`
}

// Read actual cgroup controls; unchanged Docker HostConfig proves no restoration.
func poolReclaimSnapshot(t *testing.T, parent context.Context, cli mobyClient, id, owner, runID string) poolReclaimGolden {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, cleanupTimeout)
	defer cancel()
	info, err := cli.ContainerInspect(ctx, id)
	if err != nil || info.ID != id || info.Config == nil || !ownedContainer(info.Config.Labels, owner) ||
		info.Config.Labels[poolReclaimTestLabel] != runID || info.State == nil || info.State.Pid <= 0 ||
		!info.State.Running || info.State.OOMKilled || info.State.Dead || info.State.Restarting || info.State.Error != "" {
		t.Fatalf("owned workload identity/state is unsafe: %v", err)
	}
	s := poolReclaimGolden{PID: info.State.Pid, Paused: info.State.Paused, Policy: make(map[string]string)}
	membership, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", s.PID))
	if err != nil {
		t.Fatal(err)
	}
	controller, member := "", ""
	for _, line := range strings.Split(string(membership), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" && controller != "memory" {
			controller, member = "unified", parts[2]
		}
		for _, name := range strings.Split(parts[1], ",") {
			if name == "memory" {
				controller, member = "memory", parts[2]
			}
		}
	}
	if controller == "" || !filepath.IsAbs(member) || filepath.Clean(member) != member {
		t.Fatal("actual workload PID has no safe memory cgroup membership")
	}
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(string(mountinfo), "\n") {
		parts := strings.SplitN(line, " - ", 2)
		if len(parts) != 2 {
			continue
		}
		left, right := strings.Fields(parts[0]), strings.Fields(parts[1])
		if len(left) < 6 || len(right) < 3 {
			continue
		}
		matches := controller == "unified" && right[0] == "cgroup2"
		if controller == "memory" && right[0] == "cgroup" {
			for _, name := range strings.Split(right[2], ",") {
				matches = matches || name == "memory"
			}
		}
		root, mount := unescape.Replace(left[3]), unescape.Replace(left[4])
		if !matches || (member != root && !strings.HasPrefix(member, strings.TrimSuffix(root, "/")+"/")) {
			continue
		}
		if s.Cgroup != "" {
			t.Fatal("ambiguous actual memory cgroup mount")
		}
		s.Cgroup = filepath.Join(mount, strings.TrimPrefix(strings.TrimPrefix(member, root), "/"))
	}
	ownedPath := false
	for _, component := range strings.Split(s.Cgroup, "/") {
		ownedPath = ownedPath || component == id || component == "docker-"+id+".scope"
	}
	if s.Cgroup == "" || !ownedPath {
		t.Fatal("memory cgroup path does not identify the exact owned container")
	}
	usage, controls := "memory.current", []string{"memory.high", "memory.max", "memory.swap.max"}
	if controller == "memory" {
		usage, controls = "memory.usage_in_bytes", []string{"memory.limit_in_bytes", "memory.memsw.limit_in_bytes", "memory.swappiness"}
	}
	for _, name := range append([]string{usage}, controls...) {
		b, readErr := os.ReadFile(filepath.Join(s.Cgroup, name))
		if errors.Is(readErr, os.ErrNotExist) && (name == "memory.swap.max" || name == "memory.memsw.limit_in_bytes") {
			continue // Optional swap controller may be absent on v1/v2 hosts.
		}
		if readErr != nil {
			t.Fatalf("read-only golden %s: %v", name, readErr)
		}
		value := strings.TrimSpace(string(b))
		if name == usage {
			s.UsageBytes, err = strconv.ParseUint(value, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			s.Policy[name] = value
		}
	}
	return s
}
