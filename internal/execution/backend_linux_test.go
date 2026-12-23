//go:build linux

package execution

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentcomputer/internal/inflight"

	"github.com/aliyun/AgentComputer/confine/managed"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

// A protocol fixture, not an isolation engine. NewDispatcher must reject this
// executable's capability advertisement because it cannot pass namespace probes.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--managed-capabilities" {
		fmt.Print(`{"protocolVersion":1}`)
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "--managed-spec" {
		os.Exit(testOwner())
	}
	os.Exit(m.Run())
}
func testOwner() int {
	data, e := os.ReadFile(strings.TrimPrefix(os.Args[2], "@"))
	if e != nil {
		return 125
	}
	spec, e := managed.ParseSpec(data)
	if e != nil {
		return 125
	}
	file := os.NewFile(3, "control")
	conn, e := net.FileConn(file)
	file.Close()
	if e != nil {
		return 125
	}
	defer conn.Close()
	mode := spec.Workload.Env["TEST_MODE"]
	if mode == "misordered_ready" {
		if e := conn.SetDeadline(time.Now().Add(4 * time.Second)); e != nil {
			return 125
		}
	}
	enc := json.NewEncoder(conn)
	// Every service invocation must carry the real journal roots at 7/8, not
	// newly opened replacements at their mutable paths. Check before READY.
	validRoots := spec.StateDir != "" && spec.RuntimeDir != "" && spec.StateDirFD == 7 && spec.RuntimeDirFD == 8
	for _, root := range []struct {
		path string
		fd   uintptr
	}{{spec.StateDir, 7}, {spec.RuntimeDir, 8}} {
		f := os.NewFile(root.fd, "management-root")
		pinned, pinErr := f.Stat()
		named, pathErr := os.Stat(root.path)
		f.Close()
		if pinErr != nil || pathErr != nil || !os.SameFile(pinned, named) {
			validRoots = false
		}
	}
	if !validRoots {
		m := managed.NewMessage("finished", spec.ExecutionID)
		m.Started = boolPtr(false)
		m.TerminationReason = "setup_failed"
		m.ErrorCode = stringPtr("invalid_filesystem")
		m.CleanupComplete = true
		if enc.Encode(m) != nil {
			return 125
		}
		return 0
	}
	scanner := bufio.NewScanner(conn)
	send := func(kind, reason string, started bool, exit *int) bool {
		m := managed.NewMessage(kind, spec.ExecutionID)
		m.TerminationReason = reason
		if kind == "started" || kind == "finished" {
			m.Started = &started
		}
		m.ExitCode = exit
		if kind == "finished" && exit != nil && mode != "missing_exit" {
			exited := m
			exited.Type = "exited"
			if enc.Encode(exited) != nil {
				return false
			}
			if mode == "duplicate_exit" && enc.Encode(exited) != nil {
				return false
			}
			if mode == "conflicting_exit" {
				zero := 0
				m.ExitCode = &zero
			}
			if mode == "delayed_cleanup" {
				time.Sleep(1500 * time.Millisecond)
			}
		}
		m.CleanupComplete = kind == "finished"
		if kind == "finished" && mode == "output_fact" {
			m.ErrorCode = stringPtr("output_incomplete")
		}
		return enc.Encode(m) == nil
	}
	// STARTED is a syntactically valid frame, but illegal before READY/START.
	if mode == "misordered_ready" && !send("started", "", true, nil) {
		return 125
	}
	if !send("ready", "", false, nil) {
		return 125
	}
	started := false
	cancelReason := ""
	cancelHeartbeats := 0
	for scanner.Scan() {
		msg, e := managed.ParseMessage(scanner.Bytes())
		if e != nil {
			return 125
		}
		switch msg.Type {
		case "heartbeat":
			send("heartbeat", "", false, nil)
			if mode == "misordered_ready" && cancelReason != "" {
				// Wait for heartbeats so queued START cannot hide behind owner exit.
				cancelHeartbeats++
				if cancelHeartbeats == 2 {
					if !send("finished", cancelReason, false, nil) {
						return 125
					}
					return 0
				}
			}
		case "cancel":
			if mode == "misordered_ready" {
				cancelReason = msg.TerminationReason
				continue
			}
			exit := 137
			if !started {
				send("finished", msg.TerminationReason, false, nil)
			} else {
				send("finished", msg.TerminationReason, true, &exit)
			}
			return 0
		case "start":
			if mode == "misordered_ready" {
				fmt.Fprint(os.Stderr, "fixture_start_received")
				fmt.Fprint(os.Stdout, spec.Workload.Env["TEST_NONCE"])
				continue
			}
			started = true
			send("started", "", true, nil)
			if mode == "wait" {
				continue
			}
			if mode == "lost" {
				return 124
			}
			if os.Getenv("AGENT_COMPUTER_TEST_SECRET") != "" {
				return 125
			}
			if spec.WorkdirFD != 4 || spec.StagingFD != 5 || spec.ControlDirFD != 6 {
				return 125
			}
			if mode == "large" {
				fmt.Fprint(os.Stdout, strings.Repeat("o", OutputLimit+11))
				fmt.Fprint(os.Stderr, strings.Repeat("e", OutputLimit+13))
			} else {
				if mode == "code_argv" && !slices.Equal(spec.Workload.Argv, []string{"/fixture/python", "-I", "/.confine/staging/source.py"}) {
					fmt.Fprintln(os.Stderr, "code argv is not the direct interpreter invocation")
					return 125
				}
				source, e := os.ReadFile("/proc/self/fd/5/" + filepath.Base(spec.Workload.Argv[len(spec.Workload.Argv)-1]))
				if e != nil {
					return 125
				}
				fmt.Fprint(os.Stdout, string(source))
				if spec.Workload.Cwd != "/workspace" {
					return 125
				}
			}
			exit := 125
			if mode == "output_fact" || mode == "delayed_cleanup" {
				exit = 0
			}
			if !send("finished", "natural_exit", true, &exit) {
				return 125
			}
			return 124
		}
	}
	return 125
}
func fixtureDispatcher(t *testing.T) *Dispatcher {
	t.Helper()
	cfg := testConfig(t)
	cfg.ExecutionSpecs.LocalRestricted.Enabled = true
	cfg.ExecutionSpecs.MaxActiveExecutions = 1
	cfg.RestrictedExecution.ReadonlyPaths = []string{t.TempDir()}
	d := newDispatcher(cfg, inflight.New())
	j, e := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
	if e != nil {
		t.Fatal(e)
	}
	binary, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	d.backend = &backend{binary: binary, bwrap: "/unused/bwrap", journal: j}
	d.capability.Available = true
	d.capability.UnavailableReason = nil
	for mode := range d.capability.NetworkModes {
		d.capability.NetworkModes[mode] = ModeCapability{Available: true}
	}
	t.Cleanup(j.close)
	return d
}
func fixtureRequest(mode string) *Request {
	return &Request{Kind: "shell", Source: "printf source", Env: map[string]string{"TEST_MODE": mode}, Filesystem: map[string][]string{}, Timeout: 20}
}

func TestManagedAdapterAllocationBudgetRecoveryAndMkdirFailure(t *testing.T) {
	d := fixtureDispatcher(t)
	j := d.backend.journal
	budgetFile := fillJournalBudget(t, j)
	ownerBinary := d.backend.binary
	ownerMarker := filepath.Join(t.TempDir(), "owner-launched")
	d.backend.binary = filepath.Join(t.TempDir(), "owner-launcher")
	launcher := fmt.Sprintf("#!/bin/sh\nprintf launched > '%s'\nexec '%s' \"$@\"\n", ownerMarker, ownerBinary)
	if err := os.WriteFile(d.backend.binary, []byte(launcher), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	r, e := d.Execute(ctx, fixtureRequest("natural"))
	assertAllocationCapacityRejected(t, r, e)
	if _, err := os.Stat(ownerMarker); !os.IsNotExist(err) {
		t.Fatal("budget rejection launched an owner", err)
	}
	assertJournalEntries(t, j.statePath, "lock", budgetFile)
	assertJournalEntries(t, j.runtimePath, "lock")
	d.mu.Lock()
	active, residues, unresolved, releases := d.active, d.residues, d.unresolved, len(d.releases)
	d.mu.Unlock()
	if active != 0 || residues != 0 || unresolved || releases != 0 || j.residueCount() != 0 {
		t.Fatalf("budget rejection retained admission: active=%d residues=%d unresolved=%t releases=%d records=%d", active, residues, unresolved, releases, j.residueCount())
	}
	if !d.busy.Freeze(0) {
		t.Fatal("budget rejection retained inflight ownership")
	}
	d.busy.Unfreeze()
	// Remove only the file this test created, without repairing journal state.
	if e := j.state.Remove(budgetFile); e != nil {
		t.Fatal(e)
	}
	if e := j.budget(); e != nil {
		t.Fatal("budget did not recover:", e)
	}
	r, e = d.Execute(ctx, fixtureRequest("natural"))
	if e != nil {
		t.Fatal("same dispatcher did not recover:", e)
	}
	if _, err := uuid.Parse(r.ExecutionID); err != nil {
		t.Fatal("recovered execution did not return an execution ID:", err)
	}
	if r.Status != "exited" || r.TerminationReason != "natural_exit" || r.Started == nil || !*r.Started || r.ExitCode == nil || *r.ExitCode != 125 || r.ErrorCode != nil || !r.OutputComplete || !r.CleanupComplete || r.Stdout != "printf source" || r.Stderr != "" {
		t.Fatalf("recovered dispatcher did not execute the protocol fixture: %+v", r)
	}
	if _, err := os.Stat(ownerMarker); err != nil {
		t.Fatal("recovery did not exercise the owner launch marker:", err)
	}
	d.backend.binary = ownerBinary
	assertFixtureReleased(t, d, r.ExecutionID)

	if e := j.budget(); e != nil {
		t.Fatal("mkdir failure fixture did not pass budget:", e)
	}
	if e := j.runtime.Close(); e != nil {
		t.Fatal(e)
	}
	r, e = d.Execute(ctx, fixtureRequest("natural"))
	if e != nil {
		t.Fatal(e)
	}
	if r.Status != "runtime_error" || r.TerminationReason != "engine_failure" || r.Started == nil || *r.Started || r.ExitCode != nil || r.ErrorCode == nil || *r.ErrorCode != "cleanup_incomplete" || !r.OutputComplete || r.CleanupComplete || r.Stdout != "" || r.Stderr != "" {
		t.Fatalf("post-intent mkdir failure was treated as clean: %+v", r)
	}
	assertJournalEntries(t, j.statePath, "lock", r.ExecutionID+".json")
	assertJournalEntries(t, j.runtimePath, "lock")
	j.mu.Lock()
	intent, registered := j.records[r.ExecutionID]
	j.mu.Unlock()
	if !registered || intent.Name == "" || len(intent.Directories) != 0 || intent.Owner != nil || intent.OwnerLaunchIntent {
		t.Fatalf("mkdir failure did not retain its pre-owner intent: %+v", intent)
	}
	d.mu.Lock()
	active, residues, unresolved, releases = d.active, d.residues, d.unresolved, len(d.releases)
	d.mu.Unlock()
	if active != 0 || residues != 1 || !unresolved || releases != 1 || j.residueCount() != 1 {
		t.Fatalf("mkdir failure released admission: active=%d residues=%d unresolved=%t releases=%d records=%d", active, residues, unresolved, releases, j.residueCount())
	}
	if d.busy.Freeze(0) {
		d.busy.Unfreeze()
		t.Fatal("mkdir failure released inflight ownership")
	}
	if _, e = d.Execute(ctx, fixtureRequest("natural")); e == nil || e.Code != "cleanup_unresolved" {
		t.Fatalf("uncertain registration accepted another execution: %v", e)
	}
}

func TestManagedAdapterTrustedOutputIncomplete(t *testing.T) {
	d := fixtureDispatcher(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	r, e := d.Execute(ctx, fixtureRequest("output_fact"))
	if e != nil {
		t.Fatal(e)
	}
	if r.Status != "runtime_error" || r.TerminationReason != "natural_exit" || r.Started == nil || !*r.Started || r.ExitCode == nil || *r.ExitCode != 0 || r.ErrorCode == nil || *r.ErrorCode != "output_incomplete" || r.OutputComplete || !r.CleanupComplete || r.OK() {
		t.Fatalf("pipe EOF overrode the trusted output failure: %+v", r)
	}
	if r.Stdout != "printf source" || r.Stderr != "" || r.StdoutTruncated || r.StderrTruncated {
		t.Fatalf("normally drained fixture output was lost: %+v", r)
	}
	assertFixtureReleased(t, d, r.ExecutionID)
}

func TestManagedAdapterIgnoresOwnerExitCodeAndDrains(t *testing.T) {
	t.Setenv("AGENT_COMPUTER_TEST_SECRET", "must-not-inherit")
	d := fixtureDispatcher(t)
	for _, mode := range []string{"natural", "large"} {
		r, e := d.Execute(context.Background(), fixtureRequest(mode))
		if e != nil {
			t.Fatal(e)
		}
		if r.Status != "exited" || r.ExitCode == nil || *r.ExitCode != 125 || !r.CleanupComplete || !r.OutputComplete || r.ErrorCode != nil {
			t.Fatalf("owner exit inferred as workload outcome: %+v", r)
		}
		if mode == "large" {
			if len(r.Stdout) != OutputLimit || len(r.Stderr) != OutputLimit || !r.StdoutTruncated || !r.StderrTruncated {
				t.Fatal("output drain/truncation incorrect")
			}
		} else if r.Stdout != "printf source" {
			t.Fatal("source was not staged literally")
		}
		if d.backend.journal.residueCount() != 0 {
			t.Fatal("clean run left a journal record")
		}
	}
}
func TestAdmissionCapacityCancellationAndShutdown(t *testing.T) {
	d := fixtureDispatcher(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan Result, 1)
	go func() { r, _ := d.Execute(ctx, fixtureRequest("wait")); results <- r }()
	deadline := time.After(3 * time.Second)
	for {
		d.mu.Lock()
		active := d.active
		changed := d.changed
		d.mu.Unlock()
		if active == 1 {
			break
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatal("execution not admitted")
		}
	}
	if _, e := d.Execute(context.Background(), fixtureRequest("natural")); e == nil || e.HTTPStatus != 429 {
		t.Fatal("capacity not serialized")
	}
	shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if !d.Shutdown(shutdownCtx) {
		t.Fatal("shutdown failed to confirm fixture cleanup")
	}
	result := <-results
	if result.Status != "cancelled" || result.TerminationReason != "server_shutdown" || !result.CleanupComplete {
		t.Fatalf("shutdown result incorrect: %+v", result)
	}
	if _, e := d.Execute(context.Background(), fixtureRequest("natural")); e == nil || e.HTTPStatus != 503 {
		t.Fatal("shutdown admitted new execution")
	}
}
func TestLostOwnerRetainsCapacityAndInFlightGate(t *testing.T) {
	d := fixtureDispatcher(t)
	start := time.Now()
	r, e := d.Execute(context.Background(), fixtureRequest("lost"))
	if e != nil {
		t.Fatal(e)
	}
	if elapsed := time.Since(start); elapsed > 12*time.Second {
		t.Fatalf("cleanup exceeded bound: %s", elapsed)
	}
	if r.Status != "runtime_error" || r.ErrorCode == nil || *r.ErrorCode != "cleanup_incomplete" || r.Started == nil || !*r.Started || r.ExitCode != nil || r.CleanupComplete {
		t.Fatalf("lost owner fabricated outcome: %+v", r)
	}
	if d.backend.journal.residueCount() != 1 || d.busy.Freeze(0) {
		t.Fatal("lost owner released resource/in-flight ownership")
	}
	if _, e = d.Execute(context.Background(), fixtureRequest("natural")); e == nil || e.Code != "cleanup_unresolved" {
		t.Fatal("unresolved cleanup accepted execution")
	}
}

func TestManagedAdapterMisorderedReady(t *testing.T) {
	d := fixtureDispatcher(t)
	nonce := "user-" + rand.Text()
	req := fixtureRequest("misordered_ready")
	req.Source = "printf '%s' '" + nonce + "'\n"
	req.Env["TEST_NONCE"] = nonce
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	r, e := d.Execute(ctx, req)
	if e != nil {
		t.Fatal(e)
	}
	if r.Status != "runtime_error" || r.TerminationReason != "engine_failure" || r.ErrorCode == nil || *r.ErrorCode != "control_protocol_invalid" || r.Started == nil || *r.Started || r.ExitCode != nil || !r.CleanupComplete || !r.OutputComplete {
		t.Fatalf("misordered STARTED/READY did not preserve a clean protocol failure: %+v", r)
	}
	if strings.Contains(r.Stdout+r.Stderr, nonce) || r.Stdout != "" || r.Stderr != "" {
		t.Fatalf("protocol failure released START or emitted user nonce: %+v", r)
	}
	assertFixtureReleased(t, d, r.ExecutionID)
}

func TestManagedAdapterManagementRootFDs(t *testing.T) {
	for _, replaced := range []string{"", "state", "runtime"} {
		t.Run("replacement="+replaced, func(t *testing.T) {
			d := fixtureDispatcher(t)
			j := d.backend.journal
			for _, root := range []struct {
				name, path string
				root       *os.Root
			}{{"state", j.statePath, j.state}, {"runtime", j.runtimePath, j.runtime}} {
				if root.name != replaced {
					continue
				}
				before, err := root.root.Stat(".")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(root.path, root.path+"-original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(root.path, 0700); err != nil {
					t.Fatal(err)
				}
				after, err := root.root.Stat(".")
				if err != nil || !os.SameFile(before, after) {
					t.Fatal("journal root identity changed", err)
				}
			}
			nonce := "user-" + rand.Text()
			req := fixtureRequest("natural")
			req.Source = nonce
			r, err := d.Execute(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if replaced == "" {
				if r.Started == nil || !*r.Started || r.Stdout != nonce || !r.CleanupComplete || r.ErrorCode != nil {
					t.Fatalf("service did not supply valid management FDs 7/8: %+v", r)
				}
			} else {
				if r.Started == nil || *r.Started || r.ExitCode != nil || r.Status != "setup_error" || r.ErrorCode == nil || *r.ErrorCode != "invalid_filesystem" || !r.CleanupComplete || !r.OutputComplete || r.Stdout != "" || r.Stderr != "" {
					t.Fatalf("mutable root replacement did not fail closed: %+v", r)
				}
				path := map[string]string{"state": j.statePath, "runtime": j.runtimePath}[replaced]
				entries, err := os.ReadDir(path)
				if err != nil || len(entries) != 0 {
					t.Fatal("replacement root was used by service", entries, err)
				}
			}
			assertFixtureReleased(t, d, r.ExecutionID)
		})
	}
}

// This opt-in native case executes the real owner, but creates every bind only
// in a new, private mount namespace. It never modifies the host mount table.
func TestManagedNativeManagementRootAliases(t *testing.T) {
	binary := os.Getenv("CONFINE_MANAGED_TEST_BINARY")
	if binary == "" {
		t.Skip("requires opt-in real confine and bwrap on Linux")
	}
	const childEnv = "AGENT_COMPUTER_MANAGEMENT_MOUNT_PARENT_NS"
	namespace, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}
	if parent := os.Getenv(childEnv); parent == "" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
		defer cancel()
		parentNamespace, err := os.Open("/proc/self/ns/mnt")
		if err != nil {
			t.Fatal(err)
		}
		defer parentNamespace.Close()
		command := exec.CommandContext(ctx, executable, "-test.run=^TestManagedNativeManagementRootAliases$", "-test.v", "-test.timeout=170s")
		command.Env = append(os.Environ(), childEnv+"="+namespace)
		command.ExtraFiles = []*os.File{parentNamespace}
		command.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:                 unix.CLONE_NEWUSER | unix.CLONE_NEWNS,
			UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
			GidMappingsEnableSetgroups: false,
		}
		output, err := command.CombinedOutput()
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
			t.Skipf("native regression requires available private user/mount namespaces: %v", err)
		}
		if err != nil || ctx.Err() != nil {
			t.Fatalf("native management mount subprocess failed: %v\n%s", err, output)
		}
		if strings.Contains(string(output), "--- SKIP:") {
			t.Fatal("native management mount cases skipped", string(output))
		}
		t.Log(string(output))
		return
	} else {
		pinnedParent, err := os.Readlink("/proc/self/fd/3")
		if err != nil || pinnedParent != parent || pinnedParent == namespace {
			t.Fatal("refusing mount operations without a distinct pinned parent namespace", err)
		}
		os.NewFile(3, "parent-mount-namespace").Close()
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		t.Fatal("cannot make the isolated mount namespace private", err)
	}
	if !probeProtocol(context.Background(), binary) {
		t.Fatal("real confine lacks mandatory management root FD capability")
	}
	for _, which := range []string{"state", "runtime"} {
		for _, scenario := range []string{"root", "subtree", "alias-child", "wide-parent", "nested", "nested-subtree", "tmpfs-root", "tmpfs-subtree", "tmpfs-alias-child", "tmpfs-nested", "tmpfs-nested-subtree"} {
			t.Run(which+"/"+scenario, func(t *testing.T) {
				d := fixtureDispatcher(t)
				d.backend.binary, d.backend.bwrap = binary, "/usr/bin/bwrap"
				j := d.backend.journal
				guard := map[string]string{"state": j.statePath, "runtime": j.runtimePath}[which]
				guardRoot := map[string]*os.Root{"state": j.state, "runtime": j.runtime}[which]
				if err := guardRoot.Mkdir("protected-subtree", 0700); err != nil {
					t.Fatal(err)
				}
				protectedSubtree := filepath.Join(guard, "protected-subtree")
				tmpfsMounted := strings.HasPrefix(scenario, "tmpfs-")
				if tmpfsMounted {
					// This new superblock is not visible in the management root's
					// same-device views; its external binds need their own child guard.
					if err := unix.Mount("tmpfs", protectedSubtree, "tmpfs", unix.MS_NODEV|unix.MS_NOSUID, "mode=0700,size=1m"); err != nil {
						t.Fatal("private namespace tmpfs failed", err)
					}
					t.Cleanup(func() {
						if tmpfsMounted {
							if err := unix.Unmount(protectedSubtree, unix.MNT_DETACH); err != nil {
								t.Error("private tmpfs cleanup", err)
							}
						}
					})
					if err := guardRoot.Mkdir("protected-subtree/child", 0700); err != nil {
						t.Fatal(err)
					}
				}
				const logName = "protected-evidence.json"
				logData := []byte(`{"ownership":"native-management-evidence"}`)
				if err := writePrivate(j.state, logName, logData); err != nil {
					t.Fatal(err)
				}
				type evidence struct {
					root *os.Root
					name string
					info os.FileInfo
					data []byte
				}
				objects := []evidence{{root: j.state, name: logName}, {root: j.state, name: "lock"}, {root: j.runtime, name: "lock"}}
				if tmpfsMounted {
					for _, child := range []string{"protected-subtree", "protected-subtree/child"} {
						for _, leaf := range []string{logName, "lock"} {
							name := filepath.Join(child, leaf)
							if err := writePrivate(guardRoot, name, logData); err != nil {
								t.Fatal(err)
							}
							objects = append(objects, evidence{root: guardRoot, name: name})
						}
					}
				}
				var protected []evidence
				for _, object := range objects {
					f, err := object.root.Open(object.name)
					if err != nil {
						t.Fatal(err)
					}
					info, statErr := f.Stat()
					data, readErr := io.ReadAll(f)
					f.Close()
					if statErr != nil || readErr != nil {
						t.Fatal("cannot snapshot journal evidence", statErr, readErr)
					}
					protected = append(protected, evidence{object.root, object.name, info, data})
				}
				assertProtected := func() {
					t.Helper()
					for _, object := range protected {
						f, err := object.root.Open(object.name)
						if err != nil {
							t.Fatal("management evidence was removed", object.name, err)
						}
						info, statErr := f.Stat()
						data, readErr := io.ReadAll(f)
						f.Close()
						if statErr != nil || readErr != nil || !os.SameFile(object.info, info) || string(data) != string(object.data) {
							t.Fatal("management log/lock content or identity was changed", object.name, statErr, readErr)
						}
					}
				}
				shared := t.TempDir()
				var systemPaths []string
				for _, path := range []string{"/usr", "/bin", "/lib", "/lib64", "/etc"} {
					if _, err := os.Stat(path); err == nil {
						systemPaths = append(systemPaths, path)
					}
				}
				request := func(source string) *Request {
					return &Request{Kind: "shell", Source: source, Env: map[string]string{}, Timeout: 20, Network: &Network{Mode: "share"}, Filesystem: map[string][]string{"readOnly": append([]string{}, systemPaths...), "readWrite": {shared}, "hidden": {}}}
				}
				// Positive control uses this same dispatcher, journal and shared directory.
				nonce := "user-" + rand.Text()
				noncePath := filepath.Join(shared, "nonce")
				positive := fmt.Sprintf("set -eu\ntest ! -e '%s'\ntest ! -e '%s'\ntest ! -e /proc/self/fd/7\ntest ! -e /proc/self/fd/8\nprintf '%%s' '%s' > '%s'\nprintf '%%s' '%s'\n", j.statePath, j.runtimePath, nonce, noncePath, nonce)
				r, apiErr := d.Execute(context.Background(), request(positive))
				if apiErr != nil || !r.OK() || r.Started == nil || !*r.Started || !r.OutputComplete || r.ErrorCode != nil || r.Stdout != nonce || r.Stderr != "" {
					t.Fatalf("real shared-directory positive control failed: %+v, %v", r, apiErr)
				}
				data, err := os.ReadFile(noncePath)
				if err != nil || string(data) != nonce {
					t.Fatal("shared directory positive nonce missing", err)
				}
				assertProtected()
				if err := os.Remove(noncePath); err != nil {
					t.Fatal(err)
				}
				aliasParent := t.TempDir()
				alias := filepath.Join(aliasParent, "management-alias")
				if err := os.Mkdir(alias, 0700); err != nil {
					t.Fatal(err)
				}
				bindSource, configuredSource, attackTarget := guard, alias, alias
				child := "protected-subtree"
				if tmpfsMounted {
					bindSource, child = protectedSubtree, "child"
				}
				switch strings.TrimPrefix(scenario, "tmpfs-") {
				case "subtree":
					bindSource = filepath.Join(bindSource, child)
				case "alias-child":
					configuredSource = filepath.Join(alias, child)
					attackTarget = configuredSource
				case "wide-parent":
					bindSource = filepath.Dir(guard)
					attackTarget = filepath.Join(alias, filepath.Base(guard))
				case "nested":
					configuredSource = aliasParent
				case "nested-subtree":
					bindSource = filepath.Join(bindSource, child)
					configuredSource = aliasParent
				}
				if err := unix.Mount(bindSource, alias, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
					t.Fatal("private namespace bind failed", err)
				}
				mounted := true
				t.Cleanup(func() {
					if mounted {
						if err := unix.Unmount(alias, unix.MNT_DETACH); err != nil {
							t.Error("private bind cleanup", err)
						}
					}
				})
				for _, field := range []string{"readOnly", "readWrite", "hidden"} {
					t.Run(field, func(t *testing.T) {
						attack := fmt.Sprintf("printf '%%s' '%s'\nprintf corrupted > '%s/lock'\nrm -f '%s/%s'\nprintf '%%s' '%s' > '%s'\n", nonce, attackTarget, attackTarget, logName, nonce, noncePath)
						req := request(attack)
						req.Filesystem[field] = append(req.Filesystem[field], configuredSource)
						if _, err := d.snapshot.resolve(req); err != nil {
							t.Fatal("bind alias must reach the owner's identity guard, not a lexical rejection", err)
						}
						r, apiErr := d.Execute(context.Background(), req)
						if apiErr != nil || r.Started == nil || *r.Started || r.ExitCode != nil || r.Status != "setup_error" || r.TerminationReason != "setup_failed" || r.ErrorCode == nil || *r.ErrorCode != "invalid_filesystem" || !r.CleanupComplete || !r.OutputComplete || r.Stdout != "" || r.Stderr != "" {
							t.Fatalf("real owner did not reject management exposure before user exec: %+v, %v", r, apiErr)
						}
						if _, err := os.Stat(noncePath); !os.IsNotExist(err) {
							t.Fatal("alias rejection emitted the user nonce", err)
						}
						assertProtected()
					})
				}
				if err := unix.Unmount(alias, unix.MNT_DETACH); err != nil {
					t.Fatal("private bind cleanup", err)
				}
				mounted = false
				if tmpfsMounted {
					if err := unix.Unmount(protectedSubtree, unix.MNT_DETACH); err != nil {
						t.Fatal("private tmpfs cleanup", err)
					}
					tmpfsMounted = false
				}
				if err := j.state.Remove(logName); err != nil {
					t.Fatal(err)
				}
				if err := guardRoot.Remove("protected-subtree"); err != nil {
					t.Fatal(err)
				}
				assertFixtureReleased(t, d, r.ExecutionID)
			})
		}
	}
}

func TestDispatcherRejectsLegacyManagementCapability(t *testing.T) {
	cfg := testConfig(t)
	cfg.ExecutionSpecs.LocalRestricted.Enabled = true
	cfg.RestrictedExecution.ReadonlyPaths = []string{t.TempDir()}
	root := t.TempDir()
	launcher := probeFixtureExecutable(t, root, "missing_management_fds", "")
	marker := filepath.Join(root, "owner-launched")
	binary := filepath.Join(root, "legacy-confine")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" != '--managed-capabilities' ]; then touch '%s'; exit 1; fi\nexec '%s'\n", marker, launcher)
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cfg.RestrictedExecution.BinaryPath = binary
	cfg.RestrictedExecution.BwrapPath = "/bin/sh"
	d := NewDispatcher(context.Background(), cfg, inflight.New())
	defer d.Close()
	cap := d.Capabilities().SpecTypes[Backend]
	if cap.Available || cap.UnavailableReason == nil || *cap.UnavailableReason != "managed_protocol_unavailable" {
		t.Fatalf("legacy owner with protocol 1 was accepted: %+v", cap)
	}
	for _, mode := range cap.NetworkModes {
		if mode.Available || mode.UnavailableReason == nil || *mode.UnavailableReason != "managed_protocol_unavailable" {
			t.Fatal("legacy owner network mode not unavailable", mode)
		}
	}
	if _, err := d.Execute(context.Background(), fixtureRequest("natural")); err == nil || err.Code != "backend_unavailable" || err.ExecutionStarted {
		t.Fatalf("legacy owner admitted workload: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("protocol rejection launched an owner or namespace probe", err)
	}
	assertJournalEntries(t, d.backend.journal.statePath, "lock")
	assertJournalEntries(t, d.backend.journal.runtimePath, "lock")
}

func TestManagedAdapterOwnerStartFailure(t *testing.T) {
	d := fixtureDispatcher(t)
	d.backend.binary = filepath.Join(t.TempDir(), "missing-owner")
	if _, e := os.Lstat(d.backend.binary); !os.IsNotExist(e) {
		t.Fatalf("owner fixture path must not exist: %v", e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	r, e := d.Execute(ctx, fixtureRequest("natural"))
	if e != nil {
		t.Fatal(e)
	}
	if r.Status != "setup_error" || r.TerminationReason != "setup_failed" || r.Started == nil || *r.Started || r.ExitCode != nil || r.ErrorCode == nil || *r.ErrorCode != "owner_start_failed" || !r.OutputComplete || !r.CleanupComplete {
		t.Fatalf("real exec failure lost the pre-start outcome: %+v", r)
	}
	if r.Stdout != "" || r.Stderr != "" {
		t.Fatalf("failed owner launch fabricated output: %+v", r)
	}
	assertFixtureReleased(t, d, r.ExecutionID)
}

func TestManagedAdapterCodeStaging(t *testing.T) {
	d := fixtureDispatcher(t)
	// The protocol fixture checks argv without executing an interpreter.
	d.snapshot.languages["python"] = language{argv: []string{"/fixture/python", "-I"}, extension: ".py"}
	source := "print(\"double quote\", 'single quote')\n# literal $(printf substitution) and `printf backticks`\nprint(\"line two\")\n"
	req := fixtureRequest("code_argv")
	req.Kind = "code"
	req.Language = "python"
	req.Source = source
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	r, e := d.Execute(ctx, req)
	if e != nil {
		t.Fatal(e)
	}
	if r.Kind != "code" || r.Language != "python" || r.Status != "exited" || r.TerminationReason != "natural_exit" || r.Started == nil || !*r.Started || r.ExitCode == nil || *r.ExitCode != 125 || r.ErrorCode != nil || !r.OutputComplete || !r.CleanupComplete {
		t.Fatalf("direct code staging changed the controlled outcome: %+v", r)
	}
	if r.Stdout != source || r.Stderr != "" || r.StdoutTruncated || r.StderrTruncated {
		t.Fatalf("code source was not staged literally: %+v", r)
	}
	assertFixtureReleased(t, d, r.ExecutionID)
}

func assertFixtureReleased(t *testing.T, d *Dispatcher, id string) {
	t.Helper()
	j := d.backend.journal
	if j.residueCount() != 0 {
		t.Fatal("clean fixture retained a journal record")
	}
	if _, e := j.state.Lstat(id + ".json"); !os.IsNotExist(e) {
		t.Fatalf("durable execution record was not removed: %v", e)
	}
	for _, root := range []*os.Root{j.state, j.runtime} {
		f, e := root.Open(".")
		if e != nil {
			t.Fatal(e)
		}
		entries, e := f.ReadDir(-1)
		f.Close()
		if e != nil {
			t.Fatal(e)
		}
		if len(entries) != 1 || entries[0].Name() != "lock" {
			t.Fatalf("clean fixture left state/runtime artifacts: %v", entries)
		}
	}
	d.mu.Lock()
	active, residues, unresolved := d.active, d.residues, d.unresolved
	d.mu.Unlock()
	if active != 0 || residues != 0 || unresolved {
		t.Fatalf("clean fixture retained admission: active=%d residues=%d unresolved=%t", active, residues, unresolved)
	}
	if !d.busy.Freeze(0) {
		t.Fatal("clean fixture retained the in-flight gate")
	}
	d.busy.Unfreeze()
}

func TestDispatcherProtectsNewManagementRootsBelowSymlink(t *testing.T) {
	cfg := testConfig(t)
	root := t.TempDir()
	management := filepath.Join(root, "real-management")
	data := filepath.Join(root, "real-data")
	for _, path := range []string{management, data} {
		if e := os.Mkdir(path, 0700); e != nil {
			t.Fatal(e)
		}
	}
	alias := filepath.Join(root, "management-alias")
	if e := os.Symlink(management, alias); e != nil {
		t.Fatal(e)
	}
	cfg.ExecutionSpecs.StateDir = filepath.Join(alias, "state")
	cfg.ExecutionSpecs.RuntimeDir = filepath.Join(alias, "runtime")
	cfg.ExecutionSpecs.LocalRestricted.Enabled = true
	cfg.RestrictedExecution.ReadonlyPaths = []string{data}
	cfg.RestrictedExecution.WritablePaths = []string{}
	cfg.RestrictedExecution.HiddenPaths = []string{}
	// Stop startup after journal creation, before any executable or bwrap probe.
	cfg.RestrictedExecution.BinaryPath = filepath.Join(root, "missing-confine")
	cfg.RestrictedExecution.BwrapPath = filepath.Join(root, "missing-bwrap")
	for _, path := range []string{cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir, cfg.RestrictedExecution.BinaryPath, cfg.RestrictedExecution.BwrapPath} {
		if _, e := os.Lstat(path); !os.IsNotExist(e) {
			t.Fatalf("fixture path must be absent at startup: %s, %v", path, e)
		}
	}
	for _, path := range []string{cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir} {
		if _, e := filepath.EvalSymlinks(path); !os.IsNotExist(e) {
			t.Fatalf("missing management root unexpectedly canonicalized: %s, %v", path, e)
		}
	}
	d := NewDispatcher(context.Background(), cfg, inflight.New())
	defer d.Close()
	if d.journal == nil || d.backend != nil || d.capability.UnavailableReason == nil || *d.capability.UnavailableReason != "managed_protocol_unavailable" {
		t.Fatalf("startup did not open the journal before the missing executable: %+v", d.capability)
	}
	j := d.journal
	for _, pair := range []struct {
		name string
		root *os.Root
	}{{"state", j.state}, {"runtime", j.runtime}} {
		actual, e := pair.root.Stat(".")
		if e != nil {
			t.Fatal(e)
		}
		real, e := os.Stat(filepath.Join(management, pair.name))
		if e != nil || !os.SameFile(actual, real) {
			t.Fatalf("journal did not create the real %s root: %v", pair.name, e)
		}
	}
	for _, field := range []string{"readOnly", "readWrite", "hidden"} {
		t.Run(field, func(t *testing.T) {
			req := &Request{Kind: "shell", Source: "true", Filesystem: map[string][]string{"readOnly": {}, "readWrite": {}, "hidden": {}}}
			req.Filesystem[field] = []string{management}
			if _, e := d.snapshot.resolve(req); e == nil || e.HTTPStatus != 400 || e.Code != "invalid_filesystem" || e.ExecutionStarted {
				t.Fatalf("explicit real management ancestor was not rejected before execution: %v", e)
			}
			req.Filesystem[field] = []string{data}
			if _, e := d.snapshot.resolve(req); e != nil {
				t.Fatal("separate real data directory rejected:", e)
			}
		})
	}
}

func journalLiveChild(t *testing.T) (processIdentity, *os.File) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "printf 'READY\\n'; read -r release")
	spawnedFD := -1
	cmd.SysProcAttr = &syscall.SysProcAttr{PidFD: &spawnedFD}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close() })
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdout.Close() })
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	handle := os.NewFile(uintptr(spawnedFD), "journal-child-pidfd")
	t.Cleanup(func() {
		if handle != nil {
			defer handle.Close()
		}
		if err := killPIDHandle(handle); err != nil && !errors.Is(err, unix.ESRCH) {
			t.Error("owned pidfd cleanup failed:", err)
		}
		waited := make(chan error, 1)
		go func() { waited <- cmd.Wait() }()
		select {
		case err := <-waited:
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Errorf("child was not reaped after pidfd SIGKILL: %v", err)
			} else if status, ok := exit.Sys().(syscall.WaitStatus); !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
				t.Errorf("unexpected child cleanup status: %v", exit)
			}
		case <-time.After(5 * time.Second):
			t.Error("owned child was not reaped within cleanup bound")
		}
	})
	pinned, err := openPIDHandle(cmd.Process.Pid)
	if err != nil {
		t.Fatal("cannot pin owned child:", err)
	}
	if handle != nil {
		handle.Close()
	}
	handle = pinned
	readyPipe := stdout.(*os.File)
	if err := readyPipe.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if ready, err := bufio.NewReader(readyPipe).ReadString('\n'); err != nil || ready != "READY\n" {
		t.Fatalf("owned child did not complete READY handshake: %q, %v", ready, err)
	}
	actual, err := processInfo(cmd.Process.Pid)
	if err != nil {
		t.Fatal("cannot identify owned child:", err)
	}
	assertJournalChildAlive(t, actual, handle)
	return actual, handle
}

func assertJournalChildAlive(t *testing.T, actual processIdentity, handle *os.File) {
	t.Helper()
	current, err := processInfo(actual.PID)
	if err != nil || current != actual {
		t.Fatalf("live PID occupant identity changed: got %+v, want %+v, err=%v", current, actual, err)
	}
	fds := []unix.PollFd{{Fd: int32(handle.Fd()), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, 0)
	if err != nil || n != 0 || fds[0].Revents != 0 {
		t.Fatalf("owned pidfd reports death or invalidation: n=%d revents=%#x err=%v", n, fds[0].Revents, err)
	}
}

type journalOwnerIdentityCase struct {
	name  string
	owner processIdentity
	gone  bool
}

func journalOwnerIdentityCases(actual processIdentity) []journalOwnerIdentityCase {
	wrongStart, wrongBoot, wrongUID := actual, actual, actual
	wrongStart.StartTime++
	wrongBoot.BootID += "-recorded-mismatch"
	wrongUID.UID ^= 1
	return []journalOwnerIdentityCase{
		{"same_identity", actual, false},
		{"wrong_start_time", wrongStart, true},
		{"wrong_boot_id", wrongBoot, true},
		{"wrong_uid", wrongUID, true},
	}
}

func TestOwnerGoneRecordedIdentityMismatchWithLiveOccupant(t *testing.T) {
	actual, handle := journalLiveChild(t)
	for _, tc := range journalOwnerIdentityCases(actual) {
		t.Run(tc.name, func(t *testing.T) {
			assertJournalChildAlive(t, actual, handle)
			if got := ownerGone(tc.owner); got != tc.gone {
				t.Fatalf("ownerGone(%+v) = %t, want %t", tc.owner, got, tc.gone)
			}
			assertJournalChildAlive(t, actual, handle)
		})
	}
	assertJournalChildAlive(t, actual, handle)
}

func TestJournalRecoverRecordedIdentityMismatchWithLiveOccupant(t *testing.T) {
	actual, handle := journalLiveChild(t)
	for _, tc := range journalOwnerIdentityCases(actual) {
		for _, clean := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/clean=%t", tc.name, clean), func(t *testing.T) {
				cfg := testConfig(t)
				j, err := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(j.close)
				a, err := j.allocate(uuid.NewString())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { a.root.Close() })
				const sentinelName = "workdir/sentinel"
				const sentinel = "live PID occupant must survive recorded identity mismatch\n"
				if err := writePrivate(a.root, sentinelName, []byte(sentinel)); err != nil {
					t.Fatal(err)
				}
				objects := make(map[string]identity)
				for _, name := range []string{".", "workdir", "staging", "control", sentinelName} {
					info, err := a.root.Lstat(name)
					if err != nil {
						t.Fatal(err)
					}
					id, err := fileIdentity(info)
					if err != nil {
						t.Fatal(err)
					}
					if name != sentinelName && a.record.Directories[name] != id {
						t.Fatalf("allocation directory %s was not registered with its actual identity", name)
					}
					objects[name] = id
				}
				if err := j.launchIntent(a); err != nil {
					t.Fatal(err)
				}
				if err := j.owner(a, tc.owner); err != nil {
					t.Fatal(err)
				}
				if clean {
					if err := j.markClean(a); err != nil {
						t.Fatal(err)
					}
				}
				want := a.record
				want.Owner = &tc.owner
				want.OwnerLaunchIntent = true
				want.OwnerClean = clean
				want.Quarantined = false
				recordPath := filepath.Join(j.statePath, want.ExecutionID+".json")
				data, err := os.ReadFile(recordPath)
				if err != nil {
					t.Fatal(err)
				}
				var durable resourceRecord
				if err := json.Unmarshal(data, &durable); err != nil || !reflect.DeepEqual(durable, want) {
					t.Fatalf("owner/CLEAN state was not durably persisted: got %+v, want %+v, err=%v", durable, want, err)
				}
				if err := a.root.Close(); err != nil {
					t.Fatal(err)
				}
				j.close()
				assertJournalChildAlive(t, actual, handle)
				restarted, err := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(restarted.close)
				assertJournalChildAlive(t, actual, handle)
				if tc.gone && clean {
					if restarted.residueCount() != 0 {
						t.Fatal("durable CLEAN and recorded identity mismatch retained the allocation record")
					}
					for _, path := range []string{recordPath, filepath.Join(restarted.runtimePath, want.Name), filepath.Join(a.workdir, "sentinel")} {
						if _, err := os.Lstat(path); !os.IsNotExist(err) {
							t.Fatalf("verified CLEAN recovery retained %s: %v", path, err)
						}
					}
					assertJournalEntries(t, restarted.statePath, "lock")
					assertJournalEntries(t, restarted.runtimePath, "lock")
				} else {
					want.Quarantined = true
					restarted.mu.Lock()
					retained, registered := restarted.records[want.ExecutionID]
					restarted.mu.Unlock()
					if !registered || restarted.residueCount() != 1 || !reflect.DeepEqual(retained, want) {
						t.Fatalf("live owner or missing CLEAN was not retained/quarantined: got %+v, want %+v", retained, want)
					}
					data, err := os.ReadFile(recordPath)
					if err != nil {
						t.Fatal(err)
					}
					var quarantined resourceRecord
					if err := json.Unmarshal(data, &quarantined); err != nil || !reflect.DeepEqual(quarantined, want) {
						t.Fatalf("quarantine was not durably persisted: got %+v, want %+v, err=%v", quarantined, want, err)
					}
					for name, original := range objects {
						info, err := restarted.runtime.Lstat(filepath.Join(want.Name, name))
						if err != nil {
							t.Fatal("retained allocation object was removed:", name, err)
						}
						current, err := fileIdentity(info)
						if err != nil || current != original {
							t.Fatalf("retained %s Dev/Ino/UID changed: got %+v, want %+v, err=%v", name, current, original, err)
						}
					}
					data, err = os.ReadFile(filepath.Join(a.workdir, "sentinel"))
					if err != nil || string(data) != sentinel {
						t.Fatalf("retained sentinel bytes changed: %q, %v", data, err)
					}
					assertJournalEntries(t, restarted.statePath, "lock", want.ExecutionID+".json")
					assertJournalEntries(t, restarted.runtimePath, "lock", want.Name)
				}
				assertJournalChildAlive(t, actual, handle)
			})
		}
	}
	assertJournalChildAlive(t, actual, handle)
}

func TestLifecycleLockWaitCancel(t *testing.T) {
	for _, reason := range []string{"client_disconnected", "server_shutdown", "execution_timeout"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			shutdown := make(chan struct{})
			l := &lifecycle{request: ctx, shutdown: shutdown, deadline: time.Now().Add(time.Hour)}
			l.mu.Lock()
			locked := true
			done := make(chan error, 1)
			exited := make(chan struct{})
			sends := 0
			t.Cleanup(func() {
				if locked {
					l.mu.Unlock()
				}
				select {
				case <-exited:
				case <-time.After(3 * time.Second):
					t.Error("start worker did not exit")
				}
			})
			go func() {
				defer close(exited)
				done <- l.start(func() error { sends++; return nil })
			}()
			timer := time.NewTimer(3 * time.Second)
			defer timer.Stop()
			stack := make([]byte, 1<<20)
			// Observe the actual mutex wait so a pre-lock check cannot pass by scheduling luck.
			for waiting := false; !waiting; {
				for _, trace := range strings.Split(string(stack[:runtime.Stack(stack, true)]), "\n\n") {
					if strings.Contains(trace, "(*lifecycle).start(") &&
						strings.Contains(trace, "TestLifecycleLockWaitCancel") &&
						(strings.Contains(trace, "[sync.Mutex.Lock]") || strings.Contains(trace, "[semacquire]")) {
						waiting = true
						break
					}
				}
				if !waiting {
					select {
					case err := <-done:
						t.Fatalf("start escaped the held mutex: %v", err)
					case <-timer.C:
						t.Fatal("start did not reach the mutex wait")
					default:
						runtime.Gosched()
					}
				}
			}
			switch reason {
			case "client_disconnected":
				cancel()
			case "server_shutdown":
				close(shutdown)
			case "execution_timeout":
				l.deadline = time.Now().Add(-time.Second)
			}
			l.mu.Unlock()
			locked = false
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("start accepted cancellation while waiting for the mutex")
				}
			case <-timer.C:
				t.Fatal("start did not return after mutex release")
			}
			released, gotReason := l.facts()
			if sends != 0 || released || gotReason != reason {
				t.Fatalf("cancelled start released the gate: sends=%d released=%t reason=%q", sends, released, gotReason)
			}
		})
	}
}

func TestLifecyclePartialWrite(t *testing.T) {
	sender, receiver := net.Pipe()
	if err := receiver.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		sender.Close()
		receiver.Close()
		t.Fatal(err)
	}
	prefix := make([]byte, 8)
	readDone := make(chan error, 1)
	exited := make(chan struct{})
	t.Cleanup(func() {
		sender.Close()
		receiver.Close()
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			t.Error("partial-write reader did not exit")
		}
	})
	go func() {
		defer close(exited)
		_, err := io.ReadFull(receiver, prefix)
		receiver.Close()
		readDone <- err
	}()
	l := &lifecycle{request: context.Background(), deadline: time.Now().Add(time.Hour)}
	releasedDuringSend := false
	err := l.start(func() error {
		releasedDuringSend = l.startReleased
		return sendControl(sender, "partial-write", "start", "")
	})
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected a real partial frame write failure, got %v", err)
	}
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal("frame prefix was not received:", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("partial-write reader did not return")
	}
	frame, err := json.Marshal(message{Type: "start", ProtocolVersion: 1, ExecutionID: "partial-write"})
	if err != nil {
		t.Fatal(err)
	}
	if string(prefix) != string(frame[:len(prefix)]) || len(prefix) >= len(frame) {
		t.Fatalf("receiver did not consume a strict frame prefix: %q", prefix)
	}
	released, reason := l.facts()
	if !releasedDuringSend || !released || reason != "" {
		t.Fatalf("partial write falsely closed the gate: during=%t released=%t reason=%q", releasedDuringSend, released, reason)
	}
	r := terminalResult(Result{Started: boolPtr(false), CleanupComplete: true, OutputComplete: true}, nil, released, reason, "control_protocol_invalid")
	if r.Started != nil || r.ExitCode != nil || r.Status != "runtime_error" || r.ErrorCode == nil || *r.ErrorCode != "control_protocol_invalid" || r.OK() {
		t.Fatalf("partial write fabricated an unstarted workload: %+v", r)
	}
}

func TestReadControlSeparatesTransportEndFromProtocolFault(t *testing.T) {
	for _, mode := range []string{"peer_reset", "malformed_frame"} {
		t.Run(mode, func(t *testing.T) {
			conn, ownerFD, e := socketPair()
			if e != nil {
				t.Fatal(e)
			}
			defer conn.Close()
			defer ownerFD.Close()
			id := uuid.NewString()
			events := make(chan controlEvent, 4)
			stop := make(chan struct{})
			defer close(stop)
			go readControl(conn, id, events, stop)
			if mode == "peer_reset" {
				// An unread heartbeat in the owner's receive queue makes the kernel
				// reset the stream when the owner exits instead of closing it.
				if e := sendControl(conn, id, "heartbeat", ""); e != nil {
					t.Fatal(e)
				}
				ownerFD.Close()
			} else if _, e := ownerFD.Write([]byte("{\"type\":\"ready\"}\n")); e != nil {
				t.Fatal(e)
			}
			select {
			case event := <-events:
				if mode == "peer_reset" && event.err != io.EOF {
					t.Fatalf("owner exit reset was not a transport end: %v", event.err)
				}
				if mode == "malformed_frame" && (event.err == nil || event.err == io.EOF) {
					t.Fatalf("malformed frame was not a protocol fault: %v", event.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("control reader reported no stream outcome")
			}
		})
	}
}

func TestManagedMainExitStartsIndependentCleanup(t *testing.T) {
	d := fixtureDispatcher(t)
	r := fixtureRequest("delayed_cleanup")
	r.Timeout = 1
	began := time.Now()
	result, apiErr := d.Execute(context.Background(), r)
	if apiErr != nil || !result.OK() || result.TerminationReason != "natural_exit" || result.ExitCode == nil || *result.ExitCode != 0 || !result.CleanupComplete || !result.OutputComplete {
		code := "<nil>"
		if result.ErrorCode != nil {
			code = *result.ErrorCode
		}
		t.Fatalf("natural main exit was overwritten during cleanup: errorCode=%s %+v, %v", code, result, apiErr)
	}
	if time.Since(began) < 1500*time.Millisecond {
		t.Fatal("fixture did not cross the execution deadline during cleanup")
	}
}

func TestManagedRejectsContradictoryExitFacts(t *testing.T) {
	for _, mode := range []string{"missing_exit", "duplicate_exit", "conflicting_exit"} {
		t.Run(mode, func(t *testing.T) {
			d := fixtureDispatcher(t)
			result, apiErr := d.Execute(context.Background(), fixtureRequest(mode))
			code, clean := "cleanup_incomplete", false
			if mode == "duplicate_exit" {
				code, clean = "control_protocol_invalid", true
			}
			if apiErr != nil || result.Status != "runtime_error" || result.ErrorCode == nil || *result.ErrorCode != code || result.CleanupComplete != clean || result.Started == nil || !*result.Started {
				t.Fatalf("invalid exit sequence fabricated terminal facts: %+v, %v", result, apiErr)
			}
			if mode != "missing_exit" && (result.ExitCode == nil || *result.ExitCode != 125) {
				t.Fatalf("discarded the already authenticated exit code: %+v", result)
			}
		})
	}
}

func TestLifecycleFinishReason(t *testing.T) {
	for _, reason := range []string{"natural_exit", "client_disconnected", "server_shutdown", "execution_timeout"} {
		t.Run(reason, func(t *testing.T) {
			l := &lifecycle{request: context.Background(), deadline: time.Now().Add(time.Hour)}
			sends := 0
			if err := l.start(func() error { sends++; return nil }); err != nil || sends != 1 {
				t.Fatalf("uncancelled start failed: err=%v sends=%d", err, sends)
			}
			if reason != "natural_exit" && !l.cancel(reason) {
				t.Fatal("first cancellation was rejected")
			}
			if reason != "natural_exit" {
				if err := l.start(func() error { sends++; return nil }); err == nil || sends != 1 {
					t.Fatalf("prior cancellation released start: err=%v sends=%d", err, sends)
				}
			}
			exit := 0
			l.finish(message{Started: boolPtr(true), ExitCode: &exit, TerminationReason: "natural_exit", CleanupComplete: true})
			for _, late := range []string{"client_disconnected", "server_shutdown", "execution_timeout"} {
				if l.cancel(late) {
					t.Fatalf("late %s cancellation overrode finish", late)
				}
			}
			if err := l.start(func() error { sends++; return nil }); err == nil || sends != 1 {
				t.Fatalf("finalized lifecycle released start: err=%v sends=%d", err, sends)
			}
			released, gotReason := l.facts()
			if !released || !l.finalizing || gotReason != reason {
				t.Fatalf("finish changed the first decision: released=%t finalizing=%t reason=%q", released, l.finalizing, gotReason)
			}
		})
	}
}
