//go:build linux || darwin

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentcomputer/internal/inflight"

	"github.com/google/uuid"
)

func fillJournalBudget(t *testing.T, j *journal) string {
	t.Helper()
	name := "budget-" + uuid.NewString()
	f, e := j.state.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if e := os.Remove(filepath.Join(j.statePath, name)); e != nil && !os.IsNotExist(e) {
			t.Error(e)
		}
	})
	if e = f.Truncate(journalBytes); e != nil {
		f.Close()
		t.Fatal(e)
	}
	if e = f.Close(); e != nil {
		t.Fatal(e)
	}
	if e = j.budget(); e == nil || e.Error() != "journal full" {
		t.Fatalf("owned budget file did not exhaust the byte budget: %v", e)
	}
	return name
}

func assertAllocationCapacityRejected(t *testing.T, result Result, apiErr *APIError) {
	t.Helper()
	if !reflect.DeepEqual(result, Result{}) {
		t.Fatalf("pre-mutation rejection returned a managed result or execution ID: %+v", result)
	}
	if apiErr == nil || apiErr.HTTPStatus != http.StatusTooManyRequests || apiErr.Code != "execution_capacity_exceeded" || apiErr.ExecutionStarted || apiErr.APIVersion != 2 || apiErr.Field != "" {
		t.Fatalf("pre-mutation rejection lost the capacity API error: %+v", apiErr)
	}
	response := httptest.NewRecorder()
	WriteError(response, apiErr)
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "1" {
		t.Fatalf("capacity rejection lost HTTP 429/Retry-After: %+v", response)
	}
	var envelope map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope) != 4 || envelope["apiVersion"] != float64(2) || envelope["error"] != "execution capacity is exhausted" || envelope["errorCode"] != "execution_capacity_exceeded" || envelope["executionStarted"] != false {
		t.Fatalf("capacity rejection returned a managed envelope or execution ID: %s", response.Body.String())
	}
}

func assertJournalEntries(t *testing.T, path string, want ...string) {
	t.Helper()
	entries, e := os.ReadDir(path)
	if e != nil {
		t.Fatal(e)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("unexpected journal artifacts in %s: got %v, want %v", path, names, want)
	}
}

func TestJournalBudgetUsesPinnedStateMetadata(t *testing.T) {
	cfg := testConfig(t)
	j, err := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	name := fillJournalBudget(t, j)
	before, err := j.state.Lstat(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(j.statePath, j.statePath+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(j.statePath, 0700); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{"lock", name} {
		if err := os.WriteFile(filepath.Join(j.statePath, entry), []byte("replacement"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	replacement, err := os.Lstat(filepath.Join(j.statePath, name))
	if err != nil || replacement.Size() >= journalBytes || os.SameFile(before, replacement) {
		t.Fatal("replacement did not supply a distinct, smaller named entry", err)
	}
	id := uuid.NewString()
	if a, err := j.allocate(id); a != nil || !errors.Is(err, errAllocationRejected) || !strings.Contains(err.Error(), "journal full") {
		t.Fatalf("named replacement bypassed the pinned byte budget: allocation=%v error=%v", a, err)
	}
	current, err := j.state.Lstat(name)
	if err != nil || !os.SameFile(before, current) || current.Size() != before.Size() {
		t.Fatal("pinned budget file changed", err)
	}
	if j.residueCount() != 0 {
		t.Fatal("rejected allocation retained a record")
	}
	assertJournalEntries(t, j.statePath, "lock", name)
	assertJournalEntries(t, j.statePath+"-original", "lock", name)
	assertJournalEntries(t, j.runtimePath, "lock")
}

func TestJournalBudgetAndRecoveryKeepEntriesAfterRootRename(t *testing.T) {
	for _, scenario := range []string{"budget", "state", "runtime"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := testConfig(t)
			j, err := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
			if err != nil {
				t.Fatal(err)
			}
			defer j.close()
			path, root, name := j.statePath, j.state, "unregistered"
			if scenario == "budget" {
				name = fillJournalBudget(t, j)
			} else if scenario == "runtime" {
				path, root = j.runtimePath, j.runtime
				if err := root.Mkdir(name, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := writePrivate(root, name, []byte("unregistered sentinel")); err != nil {
				t.Fatal(err)
			}
			before, err := root.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path, path+"-original"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			if scenario == "budget" {
				if err := j.budget(); err == nil || err.Error() != "journal full" {
					t.Fatalf("missing named entries hid the pinned byte budget: %v", err)
				}
			} else {
				if err := j.recover(); err != nil || !j.poisoned {
					t.Fatalf("recovery missed an unregistered pinned entry: poisoned=%t err=%v", j.poisoned, err)
				}
			}
			if a, err := j.allocate(uuid.NewString()); a != nil || !errors.Is(err, errAllocationRejected) || j.residueCount() != 0 {
				t.Fatalf("unavailable pinned journal admitted an allocation: %v %v", a, err)
			}
			current, err := root.Lstat(name)
			if err != nil || !os.SameFile(before, current) || current.Size() != before.Size() {
				t.Fatal("unregistered pinned entry changed", err)
			}
			assertJournalEntries(t, path)
			assertJournalEntries(t, path+"-original", "lock", name)
		})
	}
}

func TestJournalAllocationRejectionAndUncertainty(t *testing.T) {
	for _, scenario := range []string{"budget_bytes", "budget_closed_state", "persist", "mkdir"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := testConfig(t)
			j, e := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
			if e != nil {
				t.Fatal(e)
			}
			defer j.close()
			id := uuid.NewString()
			stateEntries := []string{"lock"}
			var cause error
			rejected := strings.HasPrefix(scenario, "budget_")
			switch scenario {
			case "budget_bytes":
				stateEntries = append(stateEntries, fillJournalBudget(t, j))
			case "budget_closed_state":
				if e = j.state.Close(); e != nil {
					t.Fatal(e)
				}
				cause = os.ErrClosed
			case "persist":
				if e = writePrivate(j.state, id+".json", []byte("owned collision")); e != nil {
					t.Fatal(e)
				}
				stateEntries = append(stateEntries, id+".json")
				cause = os.ErrExist
			case "mkdir":
				if e = j.runtime.Close(); e != nil {
					t.Fatal(e)
				}
				stateEntries = append(stateEntries, id+".json")
				cause = os.ErrClosed
			}
			if !rejected {
				if e = j.budget(); e != nil {
					t.Fatal("post-budget failure fixture did not pass budget:", e)
				}
			}
			a, e := j.allocate(id)
			if a != nil || e == nil || errors.Is(e, errAllocationRejected) != rejected {
				t.Fatalf("allocation failure misclassified: allocation=%v error=%v rejected=%t", a, e, rejected)
			}
			if cause != nil && !errors.Is(e, cause) || scenario == "budget_bytes" && !strings.Contains(e.Error(), "journal full") {
				t.Fatalf("allocation lost the original failure: %v", e)
			}
			wantRecords := 0
			if scenario == "mkdir" {
				wantRecords = 1
				data, e := os.ReadFile(filepath.Join(j.statePath, id+".json"))
				if e != nil {
					t.Fatal("mkdir failed without a durable intent:", e)
				}
				var intent resourceRecord
				if e = json.Unmarshal(data, &intent); e != nil || intent.ExecutionID != id || intent.Name == "" || len(intent.Directories) != 0 || intent.Owner != nil || intent.OwnerLaunchIntent {
					t.Fatalf("unexpected pre-mkdir intent: %+v, %v", intent, e)
				}
			}
			if j.residueCount() != wantRecords {
				t.Fatalf("unexpected retained records: got %d, want %d", j.residueCount(), wantRecords)
			}
			assertJournalEntries(t, j.statePath, stateEntries...)
			assertJournalEntries(t, j.runtimePath, "lock")
		})
	}
}

func TestBackendAllocationFailureFacts(t *testing.T) {
	for _, scenario := range []string{"budget_bytes", "budget_records", "persist", "mkdir"} {
		t.Run(scenario, func(t *testing.T) {
			if scenario == "persist" && os.Geteuid() == 0 {
				runUnprivilegedPersistFailure(t)
				return
			}
			cfg := testConfig(t)
			cfg.ExecutionSpecs.LocalRestricted.Enabled = true
			cfg.ExecutionSpecs.MaxActiveExecutions = 1
			cfg.RestrictedExecution.ReadonlyPaths = []string{t.TempDir()}
			d := newDispatcher(cfg, inflight.New())
			j, e := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
			if e != nil {
				t.Fatal(e)
			}
			defer j.close()
			// Only allocation is exercised; no owner or platform capability probe runs.
			ownerMarker := filepath.Join(t.TempDir(), "owner-launched")
			ownerBinary := filepath.Join(t.TempDir(), "owner-launcher")
			if e := os.WriteFile(ownerBinary, []byte("#!/bin/sh\nprintf launched > '"+ownerMarker+"'\nexit 125\n"), 0700); e != nil {
				t.Fatal(e)
			}
			d.backend = &backend{journal: j, binary: ownerBinary}
			d.capability.Available = true
			for mode := range d.capability.NetworkModes {
				d.capability.NetworkModes[mode] = ModeCapability{Available: true}
			}
			rejected := strings.HasPrefix(scenario, "budget_")
			wantResidues, wantRecords := 0, 0
			stateEntries := []string{"lock"}
			switch scenario {
			case "budget_bytes":
				stateEntries = append(stateEntries, fillJournalBudget(t, j))
			case "budget_records":
				wantRecords = journalRecords
				for i := 0; i < journalRecords; i++ {
					intent := resourceRecord{Version: 1, ExecutionID: uuid.NewString(), AllocationID: uuid.NewString(), Name: uuid.NewString(), Runtime: j.runtimeID, Directories: map[string]identity{}}
					if e := j.persist(intent, true); e != nil {
						t.Fatal(e)
					}
					stateEntries = append(stateEntries, intent.ExecutionID+".json")
				}
			case "persist":
				wantResidues = 1
				if e = os.Chmod(j.statePath, 0500); e != nil {
					t.Fatal(e)
				}
				t.Cleanup(func() {
					if err := os.Chmod(j.statePath, 0700); err != nil {
						t.Error(err)
					}
				})
			case "mkdir":
				wantResidues, wantRecords = 1, 1
				if e = j.runtime.Close(); e != nil {
					t.Fatal(e)
				}
			}
			if !rejected {
				if err := j.budget(); err != nil {
					t.Fatal("uncertain allocation fixture did not pass budget:", err)
				}
			}
			before, e := json.Marshal(j.records)
			if e != nil {
				t.Fatal(e)
			}
			r, apiErr := d.Execute(context.Background(), &Request{Kind: "shell", Source: "true", Filesystem: map[string][]string{}, Timeout: 20})
			if rejected {
				assertAllocationCapacityRejected(t, r, apiErr)
				after, err := json.Marshal(j.records)
				if err != nil || string(after) != string(before) || j.poisoned {
					t.Fatal("budget rejection mutated journal ownership", err)
				}
			} else {
				if apiErr != nil {
					t.Fatal("post-intent failure returned an API rejection:", apiErr)
				}
				if r.ExecutionID == "" || r.Status != "runtime_error" || r.TerminationReason != "engine_failure" || r.Started == nil || *r.Started || r.ExitCode != nil || r.ErrorCode == nil || *r.ErrorCode != "cleanup_incomplete" || !r.OutputComplete || r.CleanupComplete || r.Stdout != "" || r.Stderr != "" {
					t.Fatalf("allocation failure lost terminal facts: %+v", r)
				}
			}
			if _, err := os.Stat(ownerMarker); !os.IsNotExist(err) {
				t.Fatal("allocation failure launched an owner", err)
			}
			d.mu.Lock()
			active, residues, unresolved, releases := d.active, d.residues, d.unresolved, len(d.releases)
			d.mu.Unlock()
			if active != 0 || residues != wantResidues || unresolved == rejected || releases != wantResidues || j.residueCount() != wantRecords {
				t.Fatalf("incorrect allocation admission: active=%d residues=%d unresolved=%t releases=%d records=%d", active, residues, unresolved, releases, j.residueCount())
			}
			frozen := d.busy.Freeze(0)
			if frozen {
				d.busy.Unfreeze()
			}
			if frozen != rejected {
				t.Fatal("allocation failure incorrectly retained or released inflight ownership")
			}
			if rejected {
				assertJournalEntries(t, j.statePath, stateEntries...)
			} else {
				if scenario == "mkdir" {
					assertJournalEntries(t, j.statePath, "lock", r.ExecutionID+".json")
				} else {
					assertJournalEntries(t, j.statePath, "lock")
					if !j.poisoned {
						t.Fatal("persist failure did not quarantine the journal")
					}
				}
				if _, apiErr = d.Execute(context.Background(), &Request{Kind: "shell", Source: "true", Filesystem: map[string][]string{}}); apiErr == nil || apiErr.Code != "cleanup_unresolved" {
					t.Fatalf("uncertain registration did not retain capacity: %v", apiErr)
				}
			}
			assertJournalEntries(t, j.runtimePath, "lock")
		})
	}
}

// Root bypasses directory mode bits, so the permission-based initial persist
// failure is proven by a real unprivileged child rather than skipped. The child
// runs the same subtest with its own writable TMPDIR and a private copy of the
// test binary, because the candidate's bin directory is not traversable by it.
func runUnprivilegedPersistFailure(t *testing.T) {
	t.Helper()
	base, e := os.MkdirTemp("", "agentcomputer-persist-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if e = os.Chown(base, 2000, 2000); e != nil {
		t.Fatal(e)
	}
	if e = os.Chmod(base, 0700); e != nil {
		t.Fatal(e)
	}
	self, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	data, e := os.ReadFile(self)
	if e != nil {
		t.Fatal(e)
	}
	child := filepath.Join(base, "execution-tests")
	if e = os.WriteFile(child, data, 0700); e != nil {
		t.Fatal(e)
	}
	if e = os.Chown(child, 2000, 2000); e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command(child, "-test.run=^TestBackendAllocationFailureFacts$/^persist$", "-test.v")
	cmd.Dir = base
	cmd.Env = append(os.Environ(), "TMPDIR="+base)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 2000, Gid: 2000}}
	out, e := cmd.CombinedOutput()
	if e != nil || !strings.Contains(string(out), "--- PASS: TestBackendAllocationFailureFacts/persist") || strings.Contains(string(out), "--- SKIP") {
		t.Fatalf("unprivileged initial persist failure was not proven: err=%v output=%s", e, out)
	}
}

func TestBackendAllocationPersistCollisionRemainsManaged(t *testing.T) {
	cfg := testConfig(t)
	j, err := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	id := uuid.NewString()
	const sentinel = "owned collision evidence"
	if err := writePrivate(j.state, id+".json", []byte(sentinel)); err != nil {
		t.Fatal(err)
	}
	if err := j.budget(); err != nil {
		t.Fatal("persist collision fixture did not pass budget:", err)
	}
	b := &backend{journal: j}
	resolved := Resolved{Request: Request{Kind: "shell", Timeout: 20}}
	result, clean, apiErr := b.execute(context.Background(), make(chan struct{}), id, resolved, time.Now())
	if apiErr != nil || clean || result.ExecutionID != id || result.Status != "runtime_error" || result.TerminationReason != "engine_failure" || result.Started == nil || *result.Started || result.ExitCode != nil || result.ErrorCode == nil || *result.ErrorCode != "cleanup_incomplete" || result.CleanupComplete || !result.OutputComplete || result.Stdout != "" || result.Stderr != "" {
		t.Fatalf("persist collision became a clean API rejection: result=%+v clean=%t error=%v", result, clean, apiErr)
	}
	if !j.poisoned || j.residueCount() != 0 {
		t.Fatal("uncertain initial persist did not retain poisoned journal state")
	}
	data, err := os.ReadFile(filepath.Join(j.statePath, id+".json"))
	if err != nil || string(data) != sentinel {
		t.Fatal("persist failure changed collision evidence", err)
	}
	assertJournalEntries(t, j.statePath, "lock", id+".json")
	assertJournalEntries(t, j.runtimePath, "lock")
}

func TestJournalExclusiveAllocationAndIdentityCleanup(t *testing.T) {
	cfg := testConfig(t)
	j, e := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
	if e != nil {
		t.Fatal(e)
	}
	defer j.close()
	if other, e := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir); e == nil {
		other.close()
		t.Fatal("state root not exclusive")
	}
	if other, e := openJournal(filepath.Join(t.TempDir(), "state"), cfg.ExecutionSpecs.RuntimeDir); e == nil {
		other.close()
		t.Fatal("runtime root not exclusive")
	}
	a, e := j.allocate(uuid.NewString())
	if e != nil {
		t.Fatal(e)
	}
	defer a.root.Close()
	for _, name := range []string{".", "workdir", "staging", "control"} {
		info, e := a.root.Stat(name)
		if e != nil || info.Mode().Perm() != 0700 {
			t.Fatal("directory not private", e)
		}
	}
	if e = writePrivate(a.root, "staging/source.py", []byte("private source")); e != nil {
		t.Fatal(e)
	}
	info, e := a.root.Stat("staging/source.py")
	if e != nil || info.Mode().Perm() != 0600 {
		t.Fatal("staging mode incorrect", e)
	}
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "keep")
	if e = os.WriteFile(sentinel, []byte("keep"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.Symlink(outside, filepath.Join(a.workdir, "outside")); e != nil {
		t.Fatal(e)
	}
	if e = j.markClean(a); e != nil {
		t.Fatal(e)
	}
	if e = j.clean(a, time.Now().Add(time.Second)); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(sentinel); e != nil {
		t.Fatal("cleanup followed a symlink", e)
	}
	if j.residueCount() != 0 {
		t.Fatal("record retained after complete cleanup")
	}
}
func TestJournalRestartCleansOnlyVerifiedResources(t *testing.T) {
	for _, scenario := range []string{"verified", "unregistered", "identity_changed", "owner_unconfirmed", "launch_window", "runtime_changed"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := testConfig(t)
			j, e := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
			if e != nil {
				t.Fatal(e)
			}
			a, e := j.allocate(uuid.NewString())
			if e != nil {
				t.Fatal(e)
			}
			name := a.record.Name
			switch scenario {
			case "unregistered":
				r := a.record
				delete(r.Directories, "workdir")
				if e = j.persist(r, false); e != nil {
					t.Fatal(e)
				}
			case "identity_changed":
				if e = a.root.Rename("workdir", "original-workdir"); e != nil {
					t.Fatal(e)
				}
				if e = a.root.Mkdir("workdir", 0700); e != nil {
					t.Fatal(e)
				}
			case "owner_unconfirmed":
				if e = j.owner(a, processIdentity{PID: 123, BootID: "unknown", StartTime: 1, UID: uint32(os.Geteuid())}); e != nil {
					t.Fatal(e)
				}
			case "launch_window":
				if e = j.launchIntent(a); e != nil {
					t.Fatal(e)
				}
			case "runtime_changed":
				r := a.record
				r.Runtime.Inode++
				if e = j.persist(r, false); e != nil {
					t.Fatal(e)
				}
			}
			a.root.Close()
			j.close()
			restarted, e := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
			if e != nil {
				t.Fatal(e)
			}
			defer restarted.close()
			_, statErr := restarted.runtime.Lstat(name)
			if scenario == "verified" {
				if restarted.residueCount() != 0 || !os.IsNotExist(statErr) {
					t.Fatal("verified resources not cleaned")
				}
			} else {
				if restarted.residueCount() != 1 || statErr != nil {
					t.Fatal("unverified resources deleted", statErr)
				}
			}
		})
	}
}
func TestJournalIntentAndUnknownRuntimeQuarantine(t *testing.T) {
	cfg := testConfig(t)
	j, e := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
	if e != nil {
		t.Fatal(e)
	}
	r := resourceRecord{Version: 1, ExecutionID: uuid.NewString(), AllocationID: "random", Name: "intended", Runtime: j.runtimeID, Directories: map[string]identity{}}
	if e = j.persist(r, true); e != nil {
		t.Fatal(e)
	}
	if e = j.runtime.Mkdir(r.Name, 0700); e != nil {
		t.Fatal(e)
	}
	j.close()
	j, e = openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
	if e != nil {
		t.Fatal(e)
	}
	if j.residueCount() != 1 {
		t.Fatal("unidentified intent was not quarantined")
	}
	if e = j.runtime.Mkdir("unknown", 0700); e != nil {
		t.Fatal(e)
	}
	j.close()
	j, e = openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
	if e != nil {
		t.Fatal(e)
	}
	defer j.close()
	if !j.poisoned {
		t.Fatal("unknown runtime resources ignored")
	}
	if _, e = j.allocate(uuid.NewString()); e == nil {
		t.Fatal("poisoned state accepted an allocation")
	}
	if _, e = j.runtime.Stat("unknown"); e != nil {
		t.Fatal("unknown directory deleted")
	}
}
func TestJournalCleanDeadlineAndOwnerFacts(t *testing.T) {
	cfg := testConfig(t)
	j, e := openJournal(cfg.ExecutionSpecs.StateDir, cfg.ExecutionSpecs.RuntimeDir)
	if e != nil {
		t.Fatal(e)
	}
	defer j.close()
	a, e := j.allocate(uuid.NewString())
	if e != nil {
		t.Fatal(e)
	}
	defer a.root.Close()
	if e = j.clean(a, time.Now().Add(-time.Second)); e == nil {
		t.Fatal("expired cleanup accepted")
	}
	if e = j.owner(a, processIdentity{PID: 1, BootID: "test", StartTime: 1}); e != nil {
		t.Fatal(e)
	}
	if e = j.clean(a, time.Now().Add(time.Second)); e == nil {
		t.Fatal("owner exit inferred without CLEAN")
	}
	if j.residueCount() != 1 {
		t.Fatal("cleanup failure released record")
	}
}

func TestJournalTraversalOnlyAncestor(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux service UID/GID permission subprocess; not exercised on macOS")
	}
	if root := os.Getenv("AGENT_COMPUTER_TEST_JOURNAL_ROOT"); root != "" {
		uid, e := strconv.Atoi(os.Getenv("AGENT_COMPUTER_TEST_JOURNAL_UID"))
		if e != nil || uid == 0 || os.Geteuid() != uid {
			t.Fatalf("permission helper must use the non-root service UID %d, got %d: %v", uid, os.Geteuid(), e)
		}
		gid, e := strconv.Atoi(os.Getenv("AGENT_COMPUTER_TEST_JOURNAL_GID"))
		if e != nil || os.Getegid() != gid {
			t.Fatalf("permission helper must use service GID %d, got %d: %v", gid, os.Getegid(), e)
		}
		// Prove the restriction is enforced by the kernel, not just chmod metadata.
		if f, e := os.Open(root); !os.IsPermission(e) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("service must not have ancestor directory-read access: %v", e)
		}
		state, runtimePath := filepath.Join(root, "state"), filepath.Join(root, "runtime")
		for _, path := range []string{state, runtimePath} {
			info, e := os.Stat(path)
			if e != nil {
				t.Fatal("service could not traverse the ancestor:", e)
			}
			id, e := fileIdentity(info)
			if e != nil || id.UID != uint32(uid) || info.Mode().Perm() != 0700 {
				t.Fatalf("pre-provisioned service root is not private: %s, %v", path, e)
			}
		}
		j, e := openJournal(state, runtimePath)
		if e != nil {
			t.Fatal("pre-provisioned private roots under traversal-only ancestor rejected:", e)
		}
		defer j.close()
		a, e := j.allocate(uuid.NewString())
		if e != nil {
			t.Fatal(e)
		}
		defer a.root.Close()
		if e = j.clean(a, time.Now().Add(time.Second)); e != nil {
			t.Fatal(e)
		}
		if j.residueCount() != 0 {
			t.Fatal("permission fixture left a journal record")
		}
		return
	}

	// Do not relax go test's temporary build directories or any shared ancestor.
	// Copy the executable into our own fixture so UID 2000 can reach it.
	root, e := os.MkdirTemp("", "ab-journal-permissions-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		_ = os.Chmod(root, 0700)
		if e := os.RemoveAll(root); e != nil {
			t.Error(e)
		}
	})
	uid, gid := os.Geteuid(), os.Getegid()
	ancestorMode := os.FileMode(0110)
	if uid == 0 {
		uid, gid = 2000, 2000
		ancestorMode = 0710
	}
	for _, name := range []string{"state", "runtime"} {
		path := filepath.Join(root, name)
		if e = os.Mkdir(path, 0700); e != nil {
			t.Fatal(e)
		}
		if os.Geteuid() == 0 {
			if e = os.Chown(path, uid, gid); e != nil {
				t.Fatal(e)
			}
		}
	}
	binary, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	source, e := os.Open(binary)
	if e != nil {
		t.Fatal(e)
	}
	defer source.Close()
	fixture := filepath.Join(root, "journal.test")
	dest, e := os.OpenFile(fixture, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0750)
	if e != nil {
		t.Fatal(e)
	}
	_, copyErr := io.Copy(dest, source)
	closeErr := dest.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatalf("copy permission helper: %v, %v", copyErr, closeErr)
	}
	if e = os.Chmod(fixture, 0750); e != nil {
		t.Fatal(e)
	}
	if os.Geteuid() == 0 {
		for _, path := range []string{root, fixture} {
			if e = os.Chown(path, 0, gid); e != nil {
				t.Fatal(e)
			}
		}
	}
	// An unprivileged parent cannot provision a root-owned 0710 ancestor. Its
	// owner-execute-only 0110 fixture enforces the same traversal-without-read access.
	if e = os.Chmod(root, ancestorMode); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, fixture, "-test.run=^TestJournalTraversalOnlyAncestor$", "-test.v")
	cmd.Env = append(os.Environ(), "AGENT_COMPUTER_TEST_JOURNAL_ROOT="+root, "AGENT_COMPUTER_TEST_JOURNAL_UID="+strconv.Itoa(uid), "AGENT_COMPUTER_TEST_JOURNAL_GID="+strconv.Itoa(gid))
	if os.Geteuid() == 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: []uint32{}}}
	}
	cmd.WaitDelay = time.Second
	if output, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("non-root permission subprocess failed: %v\n%s", e, output)
	}
}
