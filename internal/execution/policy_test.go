//go:build linux || darwin

package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/runtimeview"
)

type policyCall struct {
	resolved Resolved
	backend  *backend
	shutdown <-chan struct{}
	finish   chan bool
}

type policyFixture struct {
	d       *Dispatcher
	cfg     *config.Config
	calls   chan policyCall
	abort   chan struct{}
	probes  atomic.Int64
	results chan Result
}

func newPolicyFixture(t *testing.T, cfg *config.Config, enabled bool) *policyFixture {
	t.Helper()
	if cfg == nil {
		cfg = testConfig(t)
		cfg.RestrictedExecution.ReadonlyPaths = []string{t.TempDir()}
	}
	cfg.RestrictedExecution.BinaryPath = "/bin/sh"
	cfg.RestrictedExecution.BwrapPath = "/bin/sh"
	cfg.ExecutionSpecs.LocalRestricted.Enabled = false
	f := &policyFixture{cfg: cfg, calls: make(chan policyCall, 16), abort: make(chan struct{}), results: make(chan Result, 16)}
	f.d = NewDispatcher(context.Background(), cfg, inflight.New())
	f.d.driver.platform = func() bool { return true }
	f.d.driver.protocol = func(context.Context, string) bool { return true }
	f.d.driver.mode = func(_ *backend, _ context.Context, _ <-chan struct{}, _, _ string) (bool, bool) {
		f.probes.Add(1)
		return true, true
	}
	// Real journal allocations exercise ownership without an isolation engine.
	f.d.driver.execute = func(b *backend, ctx context.Context, shutdown <-chan struct{}, id string, r Resolved, _ time.Time) (Result, bool, *APIError) {
		a, err := b.journal.allocate(id)
		if err != nil {
			return Result{}, true, reject(429, "execution_capacity_exceeded", "")
		}
		defer a.root.Close()
		clean := true
		if r.Source == "wait" {
			call := policyCall{resolved: r, backend: b, shutdown: shutdown, finish: make(chan bool, 1)}
			f.calls <- call
			select {
			case clean = <-call.finish:
			case <-ctx.Done():
			case <-shutdown:
			case <-f.abort:
			}
		}
		if clean {
			clean = b.journal.clean(a, time.Now().Add(time.Second)) == nil
		}
		result := baseResult(id, r)
		result.CleanupComplete = clean
		return result, clean, nil
	}
	t.Cleanup(func() {
		close(f.abort)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if f.d.Shutdown(ctx) {
			f.d.Close()
		} else {
			// Fixtures have no owner process. Production must retain this residue.
			f.d.mu.Lock()
			j, releases := f.d.journal, f.d.releases
			f.d.mu.Unlock()
			if j != nil {
				j.close()
			}
			for _, release := range releases {
				release()
			}
		}
	})
	if enabled {
		cfg.ExecutionSpecs.LocalRestricted.Enabled = true
		if err := f.d.UpdatePolicy(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		if !f.d.CurrentOccupancy().Available {
			t.Fatal("fixture did not enable:", f.d.Capabilities())
		}
	}
	return f
}

func (f *policyFixture) start(t *testing.T) policyCall {
	t.Helper()
	go func() {
		r, err := f.d.Execute(context.Background(), &Request{Kind: "shell", Source: "wait"})
		if err != nil {
			t.Error("fixture request rejected:", err)
		}
		f.results <- r
	}()
	select {
	case call := <-f.calls:
		return call
	case <-time.After(5 * time.Second):
		t.Fatal("request not admitted")
		return policyCall{}
	}
}

func (f *policyFixture) complete(t *testing.T, call policyCall, clean bool) Result {
	t.Helper()
	call.finish <- clean
	select {
	case result := <-f.results:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("request did not complete")
		return Result{}
	}
}

func requireRejected(t *testing.T, d *Dispatcher, code string) {
	t.Helper()
	_, err := d.Execute(context.Background(), &Request{Kind: "shell", Source: "instant"})
	if err == nil || err.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestUpdatePolicyLowerMaximumKeepsActiveExecutions(t *testing.T) {
	f := newPolicyFixture(t, nil, true)
	calls := []policyCall{f.start(t), f.start(t), f.start(t)}
	f.cfg.ExecutionSpecs.MaxActiveExecutions = 1
	probes := f.probes.Load()
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	if state := f.d.CurrentOccupancy(); state.Active != 3 || state.Maximum != 1 || state.Residue != 0 {
		t.Fatal("lowering limit changed ownership:", state)
	}
	if f.probes.Load() != probes || f.d.Capabilities().SpecTypes[Backend].Limits["maxActiveExecutions"] != 1 {
		t.Fatal("limit-only update reprobed or failed to publish capabilities")
	}
	for _, call := range calls {
		requireRejected(t, f.d, "execution_capacity_exceeded")
		select {
		case <-call.shutdown:
			t.Fatal("lowering maximum cancelled existing execution")
		default:
		}
		f.complete(t, call, true)
	}
	if _, err := f.d.Execute(context.Background(), &Request{Kind: "shell", Source: "instant"}); err != nil {
		t.Fatal("admission did not resume below the new limit:", err)
	}
}

func TestUpdatePolicyDisableAndReenableKeepsLifecycleAndJournal(t *testing.T) {
	f := newPolicyFixture(t, nil, true)
	call := f.start(t)
	j := call.backend.journal
	before := j.residueCount() // this is an ACTIVE record, not a residue
	f.cfg.ExecutionSpecs.LocalRestricted.Enabled = false
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	requireRejected(t, f.d, "backend_disabled")
	cap := f.d.Capabilities().SpecTypes[Backend]
	if state := f.d.CurrentOccupancy(); state.Active != 1 || state.Residue != 0 || cap.Enabled || cap.Operations["shell"].Enabled || cap.Operations["code"].Enabled {
		t.Fatal("disable changed in-flight ownership or operation enablement", state, cap)
	}
	select {
	case <-call.shutdown:
		t.Fatal("disable closed the captured shutdown channel")
	default:
	}
	f.cfg.ExecutionSpecs.LocalRestricted.Enabled = true
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	if state := f.d.CurrentOccupancy(); !state.Available || state.Active != 1 || state.Residue != 0 || f.d.backend != call.backend || f.d.backend.journal != j || j.residueCount() != before {
		t.Fatal("reenable replaced owner or treated active journal records as residue:", state)
	}
	if f.probes.Load() != 6 {
		t.Fatal("reenable did not recheck all capabilities")
	}
	f.complete(t, call, true)
	if j.residueCount() != 0 {
		t.Fatal("old request failed to clean through its captured backend")
	}
}

func TestUpdatePolicyPreservesResidualOwnership(t *testing.T) {
	f := newPolicyFixture(t, nil, true)
	call := f.start(t)
	result := f.complete(t, call, false)
	j := call.backend.journal
	path := filepath.Join(j.statePath, result.ExecutionID+".json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.ExecutionSpecs.MaxActiveExecutions = 1
	f.cfg.ExecutionSpecs.LocalRestricted.Enabled = false
	f.cfg.RestrictedExecution.Network = "share"
	f.cfg.RestrictedExecution.ReadonlyPaths = []string{t.TempDir()}
	for _, enabled := range []bool{false, true} {
		f.cfg.ExecutionSpecs.LocalRestricted.Enabled = enabled
		if err := f.d.UpdatePolicy(context.Background(), f.cfg); err != nil {
			t.Fatal(err)
		}
		state := f.d.CurrentOccupancy()
		if state.Active != 0 || state.Residue != 1 || state.Occupied != 1 || !state.Unresolved || state.Maximum != 1 || state.Enabled != enabled || state.Available || f.d.backend.journal != j {
			t.Fatal("policy update cleared residual ownership:", state)
		}
		after, err := os.ReadFile(path)
		if err != nil || string(after) != string(before) || j.residueCount() != 1 || len(f.d.releases) != 1 {
			t.Fatal("policy update modified original journal/release facts", err)
		}
		if f.d.busy.Freeze(0) {
			f.d.busy.Unfreeze()
			t.Fatal("residue lost the in-flight gate")
		}
	}
	if f.probes.Load() != 3 {
		t.Fatal("re-enable probed despite unresolved cleanup")
	}
	requireRejected(t, f.d, "cleanup_unresolved")
}

func TestUpdatePolicyInitialDisabledAndPreview(t *testing.T) {
	f := newPolicyFixture(t, nil, false)
	f.cfg.ExecutionSpecs.LocalRestricted.Enabled = true
	preview, err := f.d.Preview(context.Background(), f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cap := preview.SpecTypes[Backend]
	if cap.Available || cap.UnavailableReason == nil || *cap.UnavailableReason != "backend_initialization_required" || cap.Diagnostics["availabilityRequiresProbe"] != true || f.d.backend != nil || f.d.CurrentOccupancy().Enabled {
		t.Fatal("preview mutated owner or fabricated availability", cap)
	}
	if _, err := os.Stat(f.cfg.ExecutionSpecs.StateDir); !os.IsNotExist(err) {
		t.Fatal("preview opened a journal", err)
	}
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	j := f.d.backend.journal
	preview, err = f.d.Preview(context.Background(), f.cfg)
	if err != nil || !preview.SpecTypes[Backend].Available || f.probes.Load() != 3 {
		t.Fatal("available preview reprobed or lost capability", err, preview)
	}
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); err != nil || f.d.backend.journal != j || f.probes.Load() != 3 {
		t.Fatal("identical update reopened journal or reran probes", err)
	}
}

func TestUpdatePolicyFirstEnableChecksRecoveredResidualRecords(t *testing.T) {
	f := newPolicyFixture(t, nil, false)
	j, err := openJournal(f.cfg.ExecutionSpecs.StateDir, f.cfg.ExecutionSpecs.RuntimeDir)
	if err != nil {
		t.Fatal(err)
	}
	id := "00000000-0000-4000-8000-000000000001"
	a, err := j.allocate(id)
	if err == nil {
		// Leave durable intent without proof an owner did or did not start.
		err = j.launchIntent(a)
		a.root.Close()
	}
	j.close()
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.ExecutionSpecs.LocalRestricted.Enabled = true
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	state := f.d.CurrentOccupancy()
	if !state.Enabled || state.Available || !state.Unresolved || state.Residue != 1 || f.probes.Load() != 0 || f.d.journal.residueCount() != 1 {
		t.Fatal("initial enable ignored recovered journal uncertainty:", state)
	}
	requireRejected(t, f.d, "cleanup_unresolved")
}

func TestUpdatePolicyUnavailableDefaultDoesNotBlockSupportedOverride(t *testing.T) {
	f := newPolicyFixture(t, nil, true)
	f.d.driver.mode = func(_ *backend, _ context.Context, _ <-chan struct{}, _, mode string) (bool, bool) {
		return mode == "share", true
	}
	// The applied default must differ from the fixture's initial one so the
	// mode probe runs; here the default itself is unsupported, the override is.
	f.cfg.RestrictedExecution.Network = "unshare"
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); err != nil {
		t.Fatal(err)
	}
	cap := f.d.Capabilities().SpecTypes[Backend]
	if !cap.Available || cap.NetworkModes[cap.Defaults.Network.Mode].Available {
		t.Fatal("mode availability disagrees with applied defaults or overrides", cap)
	}
	requireRejected(t, f.d, "network_mode_unavailable")
	if _, err := f.d.Execute(context.Background(), &Request{Kind: "shell", Network: &Network{Mode: "share"}}); err != nil {
		t.Fatal("unavailable default blocked supported override:", err)
	}
}

func specRevision(spec Spec) string {
	data, _ := json.Marshal(spec)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

func TestUpdatePolicyOldResolvedAndNewDefaults(t *testing.T) {
	f := newPolicyFixture(t, nil, true)
	call := f.start(t)
	oldSpec, oldRevision := cloneSpec(call.resolved.EffectiveSpec), call.resolved.DefaultsRevision
	readonly, writable, hidden := t.TempDir(), t.TempDir(), t.TempDir()
	f.cfg.RestrictedExecution.ReadonlyPaths = []string{readonly}
	f.cfg.RestrictedExecution.WritablePaths = []string{writable}
	f.cfg.RestrictedExecution.HiddenPaths = []string{hidden}
	f.cfg.RestrictedExecution.Network = "share"
	legacy := runtimeview.NewRegistry(runtimeview.Spec{Mode: "old"})
	selectShell := func(s runtimeview.Snapshot) runtimeview.Scope { return s.ShellScope }
	oldLegacy, releaseOld, legacyErr := legacy.Acquire(selectShell)
	if legacyErr != nil {
		t.Fatal(legacyErr)
	}
	defer releaseOld()
	publish := func(commit func() error) error {
		_, err := legacy.PublishTogether(runtimeview.Spec{Mode: "new"}, commit)
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := f.d.UpdatePolicyTogether(ctx, f.cfg, func(commit func() error) error {
		cancel()
		return publish(commit)
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled commit returned %v", err)
	}
	if legacy.Current().Generation != oldLegacy.Generation || f.d.Capabilities().SpecTypes[Backend].DefaultsRevision != oldRevision {
		t.Fatal("canceled coordination published a policy")
	}
	var notifiedRevision string
	legacy.OnChange(func() { notifiedRevision = f.d.Capabilities().SpecTypes[Backend].DefaultsRevision })
	if err := f.d.UpdatePolicyTogether(context.Background(), f.cfg, publish); err != nil {
		t.Fatal(err)
	}
	newLegacy, releaseNew, legacyErr := legacy.Acquire(selectShell)
	if legacyErr != nil {
		t.Fatal(legacyErr)
	}
	defer releaseNew()
	cap := f.d.Capabilities().SpecTypes[Backend]
	if oldLegacy.Mode != "old" || newLegacy.Mode != "new" || notifiedRevision != cap.DefaultsRevision {
		t.Fatal("legacy publication and v2 policy did not advance together", oldLegacy, newLegacy, notifiedRevision)
	}
	result, err := f.d.Execute(context.Background(), &Request{Kind: "shell", Source: "instant"})
	if err != nil || !reflect.DeepEqual(cap.Defaults, result.EffectiveSpec) || cap.DefaultsRevision != result.DefaultsRevision || result.DefaultsRevision == oldRevision || cap.DefaultsRevision != specRevision(cap.Defaults) {
		t.Fatal("new request and published defaults are not one generation", err, cap, result)
	}
	oldResult := f.complete(t, call, true)
	if !reflect.DeepEqual(oldSpec, oldResult.EffectiveSpec) || oldResult.DefaultsRevision != oldRevision {
		t.Fatal("old request reread new defaults", oldResult)
	}
	outside := t.TempDir()
	explicit := &Request{Kind: "shell", Source: "instant", Filesystem: map[string][]string{"readOnly": {}, "readWrite": {outside}, "hidden": {}}, Network: &Network{Mode: "unshare"}}
	result, err = f.d.Execute(context.Background(), explicit)
	if err != nil || result.EffectiveSpec.Network.Mode != "unshare" || !reflect.DeepEqual(result.EffectiveSpec.Filesystem.ReadWrite, []string{outside}) || len(result.EffectiveSpec.Filesystem.ReadOnly) != 0 || len(result.EffectiveSpec.Filesystem.Hidden) != 0 {
		t.Fatal("defaults incorrectly became permission ceilings", err, result)
	}
	// Returned capability references never mutate the published snapshot.
	cap.Defaults.Filesystem.ReadOnly[0] = "mutated"
	if f.d.Capabilities().SpecTypes[Backend].Defaults.Filesystem.ReadOnly[0] != readonly {
		t.Fatal("published capability alias leaked")
	}
}

func TestUpdatePolicyConcurrentDefaultsAndAdmission(t *testing.T) {
	f := newPolicyFixture(t, nil, true)
	f.cfg.ExecutionSpecs.MaxActiveExecutions = 16
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				cap := f.d.Capabilities().SpecTypes[Backend]
				if cap.DefaultsRevision != specRevision(cap.Defaults) || !cap.Operations["shell"].Enabled || !cap.Operations["code"].Enabled {
					t.Error("mixed capability generation")
					return
				}
				r, err := f.d.Execute(context.Background(), &Request{Kind: "shell", Source: "instant"})
				if err != nil || r.DefaultsRevision != specRevision(r.EffectiveSpec) {
					t.Error("mixed resolution/admission generation:", err, r)
					return
				}
				_ = f.d.CurrentOccupancy()
			}
		}()
	}
	for i := 0; i < 8; i++ {
		f.cfg.RestrictedExecution.ReadonlyPaths = []string{t.TempDir()}
		f.cfg.RestrictedExecution.Network = []string{"share", "unshare"}[i%2]
		if err := f.d.UpdatePolicy(context.Background(), f.cfg); err != nil {
			t.Error(err)
			break
		}
	}
	close(stop)
	wg.Wait()
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if f.d.active != 0 || f.d.residues != 0 || f.d.maximum != f.d.capability.Limits["maxActiveExecutions"] || f.d.snapshot.revision != f.d.capability.DefaultsRevision || !reflect.DeepEqual(f.d.snapshot.languageNames(), f.d.capability.Languages) || !reflect.DeepEqual(f.d.snapshot.spec, f.d.capability.Defaults) {
		t.Fatal("published policy/capability/accounting diverged")
	}
}

func TestUpdatePolicyPreparesOutsideBusinessLock(t *testing.T) {
	f := newPolicyFixture(t, nil, true)
	started := make(chan struct{})
	allow := make(chan struct{})
	var once sync.Once
	f.d.driver.protocol = func(ctx context.Context, _ string) bool {
		once.Do(func() { close(started) })
		select {
		case <-allow:
			return true
		case <-ctx.Done():
			return false
		}
	}
	// Changing the default network mode from the fixture's initial one forces
	// the backend probe this test coordinates with the business lock.
	f.cfg.RestrictedExecution.Network = "unshare"
	done := make(chan error, 1)
	go func() { done <- f.d.UpdatePolicy(context.Background(), f.cfg) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("probe did not start")
	}
	requestDone := make(chan *APIError, 1)
	go func() {
		_, err := f.d.Execute(context.Background(), &Request{Kind: "shell", Source: "instant"})
		requestDone <- err
	}()
	select {
	case err := <-requestDone:
		if err != nil {
			t.Fatal("old policy failed during preparation:", err)
		}
	case <-time.After(time.Second):
		t.Fatal("probe held the business consistency lock")
	}
	if state := f.d.CurrentOccupancy(); !state.Preparing || !state.Available {
		t.Fatal("preparation changed old admission:", state)
	}
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); !errors.Is(err, ErrPolicyUpdateInProgress) {
		t.Fatal("concurrent preparation was not rejected:", err)
	}
	close(allow)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestUpdatePolicyShutdownInvalidatesPreparedGenerationAndKeepsProbeResidue(t *testing.T) {
	f := newPolicyFixture(t, nil, false)
	started := make(chan struct{})
	f.d.driver.mode = func(_ *backend, ctx context.Context, _ <-chan struct{}, _, _ string) (bool, bool) {
		close(started)
		<-ctx.Done()
		return false, false // cleanup uncertainty survives stale publication
	}
	f.cfg.ExecutionSpecs.LocalRestricted.Enabled = true
	f.cfg.ExecutionSpecs.MaxActiveExecutions = 1
	done := make(chan error, 1)
	go func() { done <- f.d.UpdatePolicy(context.Background(), f.cfg) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("enable probe did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if f.d.Shutdown(ctx) {
		t.Fatal("shutdown claimed unclean preparation was clean")
	}
	if err := <-done; !errors.Is(err, ErrPolicySuperseded) {
		t.Fatal("stale result was not rejected:", err)
	}
	if state := f.d.CurrentOccupancy(); !state.Stopped || state.Enabled || state.Maximum == 1 || state.Residue != 1 || !state.Unresolved || state.Preparing || f.d.backend != nil || f.d.journal == nil {
		t.Fatal("stale enable published policy or lost journal/residue:", state)
	}
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); !errors.Is(err, ErrDispatcherStopped) {
		t.Fatal("update revived shutdown dispatcher:", err)
	}
}

func TestUpdatePolicyCancellationDoesNotPublishAndKeepsOriginalJournal(t *testing.T) {
	f := newPolicyFixture(t, nil, false)
	started := make(chan struct{})
	f.d.driver.protocol = func(ctx context.Context, _ string) bool {
		close(started)
		<-ctx.Done()
		return false
	}
	f.cfg.ExecutionSpecs.LocalRestricted.Enabled = true
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.d.UpdatePolicy(ctx, f.cfg) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("protocol probe not started")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("canceled update was published:", err)
	}
	j := f.d.journal
	if state := f.d.CurrentOccupancy(); state.Enabled || state.Available || state.Generation != 1 || state.Preparing || f.d.backend != nil || j == nil {
		t.Fatal("cancellation changed applied policy or dropped journal ownership:", state)
	}
	f.d.driver.protocol = func(context.Context, string) bool { return true }
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); err != nil || f.d.backend.journal != j || !f.d.CurrentOccupancy().Available {
		t.Fatal("retry failed to reuse the original journal:", err)
	}
}

func TestUpdatePolicyRejectsRestartFieldsAndInvalidDefaults(t *testing.T) {
	f := newPolicyFixture(t, nil, true)
	generation := f.d.CurrentOccupancy().Generation
	for _, change := range []func(*config.Config){
		func(c *config.Config) { c.ExecutionSpecs.StateDir += "-new" },
		func(c *config.Config) { c.ExecutionSpecs.RuntimeDir += "-new" },
		func(c *config.Config) { c.RestrictedExecution.BinaryPath = "/new/confine" },
		func(c *config.Config) { c.RestrictedExecution.BwrapPath = "/new/bwrap" },
		func(c *config.Config) { c.Storage.DatabasePath += "-new" },
		func(c *config.Config) { c.Secrets.KeyPath += "-new" },
	} {
		cfg := f.cfg.Clone()
		change(cfg)
		if err := f.d.UpdatePolicy(context.Background(), cfg); !errors.Is(err, ErrRestartRequired) {
			t.Fatal("restart-only change accepted:", err)
		}
		if _, err := f.d.Preview(context.Background(), cfg); !errors.Is(err, ErrRestartRequired) {
			t.Fatal("preview accepted restart-only change:", err)
		}
	}
	for _, change := range []func(*config.Config){
		func(c *config.Config) { c.ExecutionSpecs.MaxActiveExecutions = 0 },
		func(c *config.Config) { c.ExecutionSpecs.MaxActiveExecutions = journalRecords + 1 },
		func(c *config.Config) { c.RestrictedExecution.Network = "restricted" },
		func(c *config.Config) { c.RestrictedExecution.ReadonlyPaths = []string{f.d.backend.journal.statePath} },
	} {
		cfg := f.cfg.Clone()
		change(cfg)
		if err := f.d.UpdatePolicy(context.Background(), cfg); !errors.Is(err, ErrInvalidPolicy) {
			t.Fatal("invalid policy accepted:", err)
		}
	}
	if f.d.CurrentOccupancy().Generation != generation {
		t.Fatal("rejected updates changed applied generation")
	}
	f.d.Close()
	if err := f.d.UpdatePolicy(context.Background(), f.cfg); !errors.Is(err, ErrDispatcherStopped) {
		t.Fatal("closed dispatcher reopened journal:", err)
	}
}

func TestUpdatePolicyKeepsStorageAndOriginalPinnedJournalProtected(t *testing.T) {
	cfg := testConfig(t)
	root := t.TempDir()
	data, keys, original, replacement := filepath.Join(root, "data"), filepath.Join(root, "keys"), filepath.Join(root, "original"), filepath.Join(root, "replacement")
	for _, dir := range []string{data, keys, original, replacement} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(original, alias); err != nil {
		t.Fatal(err)
	}
	cfg.ExecutionSpecs.StateDir = filepath.Join(alias, "state")
	cfg.ExecutionSpecs.RuntimeDir = filepath.Join(alias, "runtime")
	cfg.Storage.DatabasePath = filepath.Join(data, "agentcomputer.db")
	cfg.Secrets.KeyPath = filepath.Join(keys, "secrets.key")
	for _, file := range []string{cfg.Storage.DatabasePath, cfg.Secrets.KeyPath} {
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg.RestrictedExecution.ReadonlyPaths = []string{t.TempDir()}
	f := newPolicyFixture(t, cfg, true)
	j := f.d.backend.journal
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacement, alias); err != nil {
		t.Fatal(err)
	}
	cfg.RestrictedExecution.ReadonlyPaths = []string{t.TempDir()}
	cfg.RestrictedExecution.HiddenPaths = []string{}
	if err := f.d.UpdatePolicy(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"readOnly", "readWrite", "hidden"} {
		for _, path := range []string{root, data, keys, cfg.Storage.DatabasePath, cfg.Secrets.KeyPath, j.statePath, j.runtimePath} {
			request := &Request{Kind: "shell", Source: "instant", Filesystem: map[string][]string{mode: {path}}}
			if _, err := f.d.Execute(context.Background(), request); err == nil || err.Code != "invalid_filesystem" {
				t.Errorf("%s override exposed protected %s: %v", mode, path, err)
			}
		}
	}
	wantState, err := filepath.EvalSymlinks(filepath.Join(original, "state"))
	if err != nil || f.d.backend.journal != j || j.statePath != wantState || j.residueCount() != 0 {
		t.Fatal("policy update transferred/reopened the original journal", err)
	}
}
