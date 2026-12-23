package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/docker/execsupervisor"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Use live inventory here: the older unit fixtures intentionally use a static
// ContainerList response for testing recovery/ownership permutations.
type maintenanceDocker struct{ *fakeDocker }

type officialImageClient struct {
	dockerAPI
	id, inspected, pulled string
	previousID            string
	wrongPlatform         bool
	pullBody              string
	pullBudget            time.Duration
}

func (c *officialImageClient) ClientVersion() string { return "1.57" }

func (c *officialImageClient) ImageInspectWithRaw(_ context.Context, ref string, opts ...client.ImageInspectOption) (image.InspectResponse, []byte, error) {
	c.inspected = ref
	if len(opts) != 1 {
		return image.InspectResponse{}, nil, errors.New("missing inspect platform")
	}
	id := c.previousID
	if c.pulled == ref {
		id = c.id
	}
	if id == "" {
		return image.InspectResponse{}, nil, errdefs.ErrNotFound
	}
	arch := "amd64"
	if c.wrongPlatform {
		arch = "arm64"
	}
	info := image.InspectResponse{ID: id, Os: "linux", Architecture: arch}
	err := json.Unmarshal([]byte(`{"Config":{"Healthcheck":{"Test":["CMD","healthcheck"]}}}`), &info)
	return info, nil, err
}

func (c *officialImageClient) ImagePull(ctx context.Context, ref string, options client.ImagePullOptions) (io.ReadCloser, error) {
	c.pulled = ref
	if len(options.Platforms) != 1 || options.Platforms[0].OS != "linux" || options.Platforms[0].Architecture != "amd64" {
		return nil, errors.New("missing official image platform")
	}
	deadline, _ := ctx.Deadline()
	c.pullBudget = time.Until(deadline)
	return io.NopCloser(strings.NewReader(c.pullBody)), nil
}

func TestPrepareOfficialImage(t *testing.T) {
	cfg := PoolConfig{Image: "repo/desktop:latest", OfficialImage: true}
	for _, tc := range []struct {
		name, previousID string
		wrongPlatform    bool
	}{
		{name: "cold pull"},
		{name: "refresh existing tag", previousID: "sha256:older"},
		{name: "reject wrong platform", wrongPlatform: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &officialImageClient{id: "sha256:current", previousID: tc.previousID, wrongPlatform: tc.wrongPlatform}
			var phases []string
			id, err := prepareOfficialImage(t.Context(), c, cfg, func(update ImagePreparationUpdate) { phases = append(phases, update.Phase) })
			if c.inspected != cfg.Image || c.pulled != cfg.Image || !slices.Equal(phases, []string{"pulling", "verifying"}) {
				t.Fatalf("pull=%q inspect=%q phases=%v", c.pulled, c.inspected, phases)
			}
			if tc.wrongPlatform {
				if err == nil || id != "" {
					t.Fatalf("wrong platform accepted: %q, %v", id, err)
				}
			} else if err != nil || id != c.id {
				t.Fatalf("prepare official image: %q, %v", id, err)
			}
		})
	}
}

func TestOfficialImagePreparationReportsPullLayersBeforeVerification(t *testing.T) {
	cfg := PoolConfig{Image: "repo/desktop:latest", OfficialImage: true}
	c := &officialImageClient{id: "sha256:current", pullBody: `
{"status":"Pulling fs layer","id":"aaaaaaaaaaaa"}
{"status":"Downloading","id":"aaaaaaaaaaaa","progressDetail":{"current":32,"total":64}}
{"status":"Downloading","id":"bbbbbbbbbbbb","progressDetail":{"current":16}}
{"status":"Extracting","id":"aaaaaaaaaaaa","progressDetail":{"current":90,"total":120}}
{"status":"Pull complete","id":"aaaaaaaaaaaa"}
{"status":"Already exists","id":"cccccccccccc"}
{"status":"Downloading","id":"untrusted registry text","progress":"private"}
{"status":"untrusted registry text","id":"cccccccccccc"}
`}
	var updates []ImagePreparationUpdate
	id, err := prepareOfficialImage(t.Context(), c, cfg, func(update ImagePreparationUpdate) { updates = append(updates, update) })
	want := []ImagePreparationUpdate{
		{Phase: "pulling"},
		{Layer: ImagePullLayer{ID: "aaaaaaaaaaaa", Status: "waiting"}},
		{Layer: ImagePullLayer{ID: "aaaaaaaaaaaa", Status: "downloading", Current: 32, Total: 64}},
		{Layer: ImagePullLayer{ID: "bbbbbbbbbbbb", Status: "downloading", Current: 16}},
		{Layer: ImagePullLayer{ID: "aaaaaaaaaaaa", Status: "extracting", Current: 90, Total: 120}},
		{Layer: ImagePullLayer{ID: "aaaaaaaaaaaa", Status: "complete"}},
		{Layer: ImagePullLayer{ID: "cccccccccccc", Status: "cached"}},
		{Phase: "verifying"},
	}
	if err != nil || id != c.id || !slices.Equal(updates, want) {
		t.Fatalf("image %q err=%v progress=%+v", id, err, updates)
	}
	if c.pullBudget < 19*time.Minute || c.pullBudget > 20*time.Minute {
		t.Fatalf("unexpected pull budget: %v", c.pullBudget)
	}
	c.pullBody = `{"errorDetail":{"message":"registry error"}}`
	updates = nil
	id, err = prepareOfficialImage(t.Context(), c, cfg, func(update ImagePreparationUpdate) { updates = append(updates, update) })
	if err == nil || id != "" || !slices.Equal(updates, want[:1]) {
		t.Fatalf("stream failure advanced to verification: image %q err=%v progress=%+v", id, err, updates)
	}
}

func (f maintenanceDocker) ContainerList(ctx context.Context, _ client.ContainerListOptions) ([]container.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	listed := slices.Clone(f.listResult)
	for id, info := range f.physical {
		if info != nil {
			listed = append(listed, container.Summary{ID: id, Names: []string{info.Name}, Labels: maps.Clone(info.Config.Labels)})
		}
	}
	return listed, errors.Join(ctx.Err(), f.listErr)
}

func (f maintenanceDocker) ContainerCreate(ctx context.Context, cfg *container.Config, host *container.HostConfig, netCfg *network.NetworkingConfig, platform *ocispec.Platform, name string) (container.CreateResponse, error) {
	f.mu.Lock()
	f.createID = fmt.Sprintf("%064x", f.createCalls+1)
	f.mu.Unlock()
	return f.fakeDocker.ContainerCreate(ctx, cfg, host, netCfg, platform, name)
}

func newMaintenanceRunner(t *testing.T, f *fakeDocker, configure ...func(*PoolConfig)) (*DockerRunner, PoolConfig) {
	t.Helper()
	f.copyFromFiles = map[string][]byte{computerCAContainerPath: testCACertificate(t, time.Now().Add(time.Hour), true)}
	prev := newDockerClient
	newDockerClient = func(context.Context) (dockerAPI, error) { return maintenanceDocker{f}, nil }
	defer func() { newDockerClient = prev }()
	cfg := PoolConfig{Owner: "test-owner", Image: "old:tag", StateDir: t.TempDir(), ContainerName: "test-computer",
		Policy: ContainerPolicy{Options: RunOptions{WorkingDir: "/workspace"}}}
	for _, update := range configure {
		update(&cfg)
	}
	d, err := NewDockerRunner(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Shutdown(context.Background()) })
	return d, cfg
}

func acquireMaintenanceFixture(t *testing.T, d *DockerRunner) string {
	t.Helper()
	id, release, err := d.AcquireComputer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release()
	return id
}

func TestOfficialComputerPullsLatestForCreationAndConfirmedRebuild(t *testing.T) {
	ctx := t.Context()
	f := &fakeDocker{imageID: "sha256:first"}
	d, cfg := newMaintenanceRunner(t, f, func(cfg *PoolConfig) {
		cfg.Image, cfg.OfficialImage = "repo/desktop:latest", true
	})
	oldID := acquireMaintenanceFixture(t, d)
	if !slices.Equal(f.pulls, []string{cfg.Image}) || f.createConfig.Image != cfg.Image || f.createConfig.Labels[preparedImageLabel] != f.imageID {
		t.Fatal("creation did not pull and use the official tag")
	}
	f.mu.Lock()
	f.imageID = "sha256:second"
	f.mu.Unlock()
	if got := acquireMaintenanceFixture(t, d); got != oldID || len(f.pulls) != 1 {
		t.Fatal("reusing a Computer resolved or pulled latest")
	}
	imageID, err := prepareOfficialImage(ctx, d.cli, cfg, nil)
	if err != nil || imageID != f.imageID || !slices.Equal(f.pulls, []string{cfg.Image, cfg.Image}) || len(f.snapshot().RemoveCalls) != 0 {
		t.Fatalf("preparation did not refresh latest while retaining the old Computer: %q, %v", imageID, err)
	}
	target, err := d.PrepareComputerWithImage(ctx, oldID, cfg, imageID)
	if err != nil {
		t.Fatal(err)
	}
	m := beginMaintenanceFixture(t, d)
	if err := m.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := m.Apply(ctx, oldID, target, true, func(context.Context) error { return nil })
	if err != nil || !result.Ready || result.ContainerID == "" || result.ContainerID == oldID || len(f.pulls) != 2 || f.createConfig.Labels[preparedImageLabel] != imageID {
		t.Fatalf("confirmed rebuild did not use the prepared image: %+v, %v", result, err)
	}
}

func TestOfficialComputerDoesNotStartIfTagMovesDuringCreation(t *testing.T) {
	f := &fakeDocker{imageID: "sha256:prepared"}
	f.createHook = func(_ context.Context, _ *container.Config) error {
		f.mu.Lock()
		f.imageID = "sha256:unexpected"
		f.mu.Unlock()
		return nil
	}
	d, _ := newMaintenanceRunner(t, f, func(cfg *PoolConfig) {
		cfg.Image, cfg.OfficialImage = "repo/desktop:latest", true
	})
	if _, _, err := d.AcquireComputer(t.Context()); err == nil || !strings.Contains(err.Error(), "before starting") {
		t.Fatalf("unexpected image reached start: %v", err)
	}
	if got := f.snapshot(); got.CreateCalls != 1 || len(got.StartCalls) != 0 {
		t.Fatalf("wrong image was started: %+v", got)
	}
}

func TestWarmComputerSharesCreationWithFirstRequest(t *testing.T) {
	started, ready := make(chan string, 1), make(chan struct{})
	f := &fakeDocker{}
	f.startHook = func(ctx context.Context, id string) error {
		f.setState(id, "running")
		setTestComputerHealth(f, id, &container.Health{Status: "starting"})
		started <- id
		select {
		case <-ready:
			setTestComputerHealth(f, id, &container.Health{Status: "healthy"})
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d, _ := newMaintenanceRunner(t, f)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	warmed := make(chan error, 1)
	go func() {
		created, err := d.WarmComputer(ctx)
		if err == nil && !created {
			err = errors.New("warmup did not create the Computer")
		}
		warmed <- err
	}()
	wantID := awaitDocker(t, started)
	request := make(chan error, 1)
	go func() {
		id, release, err := d.AcquireComputer(ctx)
		if err == nil {
			release()
			if id != wantID {
				err = fmt.Errorf("first request got %s, want %s", id, wantID)
			}
		}
		request <- err
	}()
	close(ready)
	if err := awaitDocker(t, warmed); err != nil {
		t.Fatal(err)
	}
	if err := awaitDocker(t, request); err != nil {
		t.Fatal(err)
	}
	if got := f.snapshot(); got.CreateCalls != 1 || len(got.StartCalls) != 1 || len(got.RemoveCalls) != 0 {
		t.Fatalf("warmup and the first request did not share one Computer: %+v", got)
	}
}

func TestWarmComputerSkipsFrozenComputer(t *testing.T) {
	f, p, mc, _ := frozenComputer(t, nil)
	d := &DockerRunner{cli: f, pool: p}
	before := f.snapshot()
	if created, err := d.WarmComputer(t.Context()); err != nil || created {
		t.Fatalf("warmup = %v, %v; want existing Computer skipped", created, err)
	}
	assertRetained(t, f, p, mc.ID, "frozen")
	if got := f.snapshot(); got.CreateCalls != before.CreateCalls || len(got.UnpauseCalls) != len(before.UnpauseCalls) || len(got.StartCalls) != len(before.StartCalls) {
		t.Fatal("warmup changed the frozen Computer")
	}
}

func TestWarmComputerFailureCanBeRetriedByFirstRequest(t *testing.T) {
	f := &fakeDocker{createErr: errFake}
	d, _ := newMaintenanceRunner(t, f)
	if created, err := d.WarmComputer(t.Context()); err == nil || created {
		t.Fatalf("warmup accepted failed creation: %v, %v", created, err)
	}
	f.createErr = nil
	acquireMaintenanceFixture(t, d)
	if got := f.snapshot(); got.CreateCalls != 2 || len(got.StartCalls) != 1 {
		t.Fatalf("first request did not retry Computer creation: %+v", got)
	}
}

func beginMaintenanceFixture(t *testing.T, d *DockerRunner) *ComputerMaintenance {
	t.Helper()
	m, err := d.BeginComputerMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func drainMaintenanceFixture(t *testing.T, m *ComputerMaintenance) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := m.Drain(ctx); err != nil {
		t.Fatal(err)
	}
}

// Only the permitted Docker reads and Close are wired up. Any call to a
// mutating method (including pull or exec) panics through the nil interface.
type startupRecoveryDocker struct {
	dockerAPI
	fake          *fakeDocker
	imageInspects []string
}

func (d *startupRecoveryDocker) Close() error { return d.fake.Close() }

func (d *startupRecoveryDocker) ContainerList(ctx context.Context, opts client.ContainerListOptions) ([]container.Summary, error) {
	return d.fake.ContainerList(ctx, opts)
}

func (d *startupRecoveryDocker) ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error) {
	return d.fake.ContainerInspect(ctx, id)
}

func (d *startupRecoveryDocker) ImageInspectWithRaw(ctx context.Context, ref string, opts ...client.ImageInspectOption) (image.InspectResponse, []byte, error) {
	d.imageInspects = append(d.imageInspects, ref)
	return d.fake.ImageInspectWithRaw(ctx, ref, opts...)
}

func newStartupRecoveryFixture(t *testing.T) (*startupRecoveryDocker, PoolConfig, string, string) {
	t.Helper()
	f := &startupRecoveryDocker{fake: &fakeDocker{imageID: "sha256:" + strings.Repeat("c", 64)}}
	prev := newDockerClient
	newDockerClient = func(context.Context) (dockerAPI, error) { return f, nil }
	t.Cleanup(func() { newDockerClient = prev })
	cfg := PoolConfig{Owner: "test-owner", Image: "computer:tag", StateDir: t.TempDir(), ContainerName: "test-computer", AutoPull: true,
		Policy: ContainerPolicy{Options: RunOptions{WorkingDir: "/workspace", Env: map[string]string{"EXAMPLE": "configured"}}}}
	old, replacement := strings.Repeat("a", 64), strings.Repeat("b", 64)
	f.fake.physical = map[string]*container.InspectResponse{old: nil, replacement: nil}
	return f, cfg, old, replacement
}

func (d *startupRecoveryDocker) addComputer(t *testing.T, cfg PoolConfig, id string) *container.InspectResponse {
	t.Helper()
	disk := map[string]string{
		computerAPITokenName: strings.Repeat("t", 43), computerNoVNCPasswordName: "test-password",
	}
	for key, value := range disk {
		if err := os.WriteFile(filepath.Join(cfg.StateDir, key), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg.Policy = cloneComputerPolicy(cfg.Policy)
	if err := addComputerSecretMounts(&cfg, filepath.Join(cfg.StateDir, computerAPITokenName), filepath.Join(cfg.StateDir, computerNoVNCPasswordName)); err != nil {
		t.Fatal(err)
	}
	labels := containerLabels(cfg.Owner)
	labels[imageLabel] = cfg.Image
	digest, err := cfg.Policy.digest()
	if err != nil {
		t.Fatal(err)
	}
	labels[policyLabel] = digest
	// Create only in the fake, to reuse its Docker metadata construction.
	delete(d.fake.physical, id)
	d.fake.createID = id
	if _, err := d.fake.ContainerCreate(context.Background(), buildContainerConfig(cfg.Image, labels, &cfg.Policy.Options), buildHostConfig(cfg.Policy.Volumes, &cfg.Policy.Options), nil, nil, cfg.ContainerName); err != nil {
		t.Fatal(err)
	}
	info := d.fake.physical[id]
	info.Name, info.Image, info.State = "/"+cfg.ContainerName, d.fake.imageID, fakeState("running")
	d.fake.listResult = append(d.fake.listResult, container.Summary{ID: id, Names: []string{info.Name}, Labels: maps.Clone(labels)})
	return info
}

func TestInspectComputerInventoryDistinguishesAbsenceFromUncertainty(t *testing.T) {
	for _, kind := range []string{"runtime missing", "runtime discovery failed", "daemon unavailable", "absent", "owned", "foreign name", "wrong role", "duplicate", "stale list", "unsafe state"} {
		t.Run(kind, func(t *testing.T) {
			d, cfg, old, other := newStartupRecoveryFixture(t)
			present := kind != "runtime missing"
			var discoveryErr error
			var wantID string
			switch kind {
			case "runtime discovery failed":
				discoveryErr = errFake
			case "daemon unavailable":
				newDockerClient = func(context.Context) (dockerAPI, error) { return nil, errFake }
			case "owned":
				d.addComputer(t, cfg, old).State = fakeState("paused")
				wantID = old
			case "foreign name":
				d.fake.listResult = []container.Summary{{ID: other, Names: []string{"/" + cfg.ContainerName}, Labels: containerLabels("foreign")}}
			case "wrong role":
				d.fake.listResult = []container.Summary{{ID: other, Labels: map[string]string{ownerLabel: cfg.Owner, roleLabel: "other"}}}
			case "duplicate":
				d.addComputer(t, cfg, old)
				d.addComputer(t, cfg, other)
			case "stale list":
				d.addComputer(t, cfg, old)
				d.fake.physical[old] = nil
			case "unsafe state":
				d.addComputer(t, cfg, old).State = fakeState("dead")
			}
			got, err := inspectComputerInventory(t.Context(), cfg.Owner, cfg.ContainerName, func() (bool, error) { return present, discoveryErr })
			wantErr := kind != "runtime missing" && kind != "absent" && kind != "owned"
			if (err != nil) != wantErr || got.Exists != (wantID != "") || got.ID != wantID || got.Registered || wantID != "" && got.State != "frozen" {
				t.Fatalf("inventory = %+v, %v; want ID %q, error=%t", got, err, wantID, wantErr)
			}
			queried := present && discoveryErr == nil && kind != "daemon unavailable"
			if d.fake.listOptions.All != queried || len(d.fake.listOptions.Filters) != 0 || len(d.imageInspects) != 0 {
				t.Fatal("inventory must use only unfiltered Docker reads, not image preparation")
			}
			if _, err := os.Lstat(filepath.Join(cfg.StateDir, "computer.lock")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("inventory touched the instance lock: %v", err)
			}
		})
	}
}

func TestOpenRetainedComputerForSettingsAndRemoveWithoutReplacement(t *testing.T) {
	ctx := t.Context()
	f := &fakeDocker{}
	oldRunner, cfg := newMaintenanceRunner(t, f)
	oldID := acquireMaintenanceFixture(t, oldRunner)
	prev := newDockerClient
	newDockerClient = func(context.Context) (dockerAPI, error) { return maintenanceDocker{f}, nil }
	t.Cleanup(func() { newDockerClient = prev })
	cfg.AutoPull = true
	if d, err := NewDockerRunnerForSettings(ctx, cfg, oldID); err == nil || d != nil {
		t.Fatal("opened the Computer without the instance lock")
	}
	if err := oldRunner.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	for _, wrong := range []string{"", "unverified", oldID[:12], strings.Repeat("a", 64)} {
		if d, err := NewDockerRunnerForSettings(ctx, cfg, wrong); !errors.Is(err, ErrComputerChanged) || d != nil {
			t.Fatalf("opened the Computer for unapproved ID %q: %v", wrong, err)
		}
	}
	f.pullErr = errFake // Registry is down; reopening and reusing must still work.
	d, err := NewDockerRunnerForSettings(ctx, cfg, oldID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Shutdown(context.Background()) })
	if again := acquireMaintenanceFixture(t, d); again != oldID || len(f.pulls) != 0 {
		t.Fatal("reopening or reusing the retained Computer pulled an image")
	}
	cfg.Image, cfg.AutoPull = "new:tag", false
	target, err := d.PrepareComputer(ctx, oldID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	m := beginMaintenanceFixture(t, d)
	drainMaintenanceFixture(t, m)
	intent := 0
	result, err := m.Apply(ctx, oldID, target, false, func(context.Context) error {
		if s := f.snapshot(); len(s.RemoveCalls) != 0 {
			t.Fatal("removed the retained Computer before durable intent")
		}
		intent++
		return nil
	})
	if err != nil || result.Old != ComputerOldLost || !result.PolicyApplied || result.Ready || result.ContainerID != "" || intent != 1 {
		t.Fatalf("apply on demand = %+v, %v; intents=%d", result, err, intent)
	}
	if s := f.snapshot(); s.CreateCalls != 1 || len(s.StartCalls) != 1 || len(s.PauseCalls)+len(s.UnpauseCalls)+len(s.StopCalls) != 0 || !slices.Equal(s.RemoveCalls, []string{oldID}) {
		t.Fatalf("applied to an unexpected resource or started a replacement: %+v", s)
	}
}

func TestInspectComputerRecoveryVerifiesReceiptedIDs(t *testing.T) {
	for _, which := range []string{"retained", "replacement", "absent", "no old ID"} {
		t.Run(which, func(t *testing.T) {
			d, cfg, old, replacement := newStartupRecoveryFixture(t)
			want := ComputerRecoveryObservation{Owner: cfg.Owner, Verified: true}
			switch which {
			case "retained":
				d.addComputer(t, cfg, old)
				replacement = ""
				want.OwnedID, want.PolicyVerified = old, true
			case "replacement":
				cfg.Image = "replacement:tag"
				d.addComputer(t, cfg, replacement).State = fakeState("paused")
				journal := (&ContainerPool{cfg: cfg}).journalDir(replacement)
				if err := os.MkdirAll(journal, 0700); err != nil {
					t.Fatal(err)
				}
				want.OwnedID, want.OldAbsent, want.PolicyVerified = replacement, true, true
			case "absent":
				replacement = ""
				d.fake.listResult = []container.Summary{{ID: strings.Repeat("f", 64), Names: []string{"/other"}, Labels: containerLabels(cfg.Owner + "-unrelated")}}
				want.OldAbsent = true
			case "no old ID":
				old, replacement = "", ""
			}
			if want.OwnedID == "" {
				cfg.StateDir = filepath.Join(cfg.StateDir, "must-not-create")
			}
			got, err := InspectComputerRecovery(context.Background(), cfg, old, replacement)
			if err != nil || got != want {
				t.Fatalf("startup inspection = %+v, %v; want %+v", got, err, want)
			}
			var ids []string
			for _, id := range []string{old, replacement} {
				if id != "" {
					ids = append(ids, id)
				}
			}
			if !slices.Equal(d.fake.containerInspectCalls, ids) || d.fake.closeCalls != 1 || !d.fake.listOptions.All || len(d.fake.listOptions.Filters) != 0 {
				t.Fatalf("startup inspection did not use exact IDs and all-container inventory: %+v, inspect %v", d.fake.listOptions, d.fake.containerInspectCalls)
			}
			if !want.PolicyVerified && len(d.imageInspects) != 0 || want.PolicyVerified && !slices.Equal(d.imageInspects, []string{cfg.Image}) {
				t.Fatalf("unexpected local image inspections: %v", d.imageInspects)
			}
			if cfg.Policy.Options.Env["EXAMPLE"] != "configured" || len(cfg.Policy.Options.Env) != 1 {
				t.Fatal("startup inspection mutated the caller's policy")
			}
			if _, err := os.Lstat(filepath.Join(cfg.StateDir, "computer.lock")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("startup inspection touched the runner lock: %v", err)
			}
			if want.OwnedID == "" {
				if _, err := os.Lstat(cfg.StateDir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("startup inspection initialized state: %v", err)
				}
			}
		})
	}
}

func TestInspectComputerRecoveryRejectsUncertainInventory(t *testing.T) {
	for _, kind := range []string{"short ID", "same ID", "inspect failure", "list failure", "inspect resolves different ID", "inspect wrong name", "inspect wrong role", "missing from list", "stale list", "unknown ID", "two recorded IDs", "duplicate owner", "owner with wrong role", "foreign name"} {
		t.Run(kind, func(t *testing.T) {
			d, cfg, old, replacement := newStartupRecoveryFixture(t)
			other := strings.Repeat("f", 64)
			switch kind {
			case "short ID":
				old = old[:12]
			case "same ID":
				replacement = old
			case "inspect failure":
				d.addComputer(t, cfg, old)
				d.fake.containerInspectErr = errFake
			case "list failure":
				d.fake.listErr = errFake
			case "inspect resolves different ID":
				d.addComputer(t, cfg, old).ID = other
			case "inspect wrong name":
				d.addComputer(t, cfg, old).Name = "/moved"
			case "inspect wrong role":
				d.addComputer(t, cfg, old).Config.Labels[roleLabel] = "other"
			case "missing from list":
				d.addComputer(t, cfg, old)
				d.fake.listResult = nil
			case "stale list":
				d.addComputer(t, cfg, old)
				d.fake.physical[old] = nil
			case "unknown ID":
				d.addComputer(t, cfg, other)
			case "two recorded IDs":
				d.addComputer(t, cfg, old)
				d.addComputer(t, cfg, replacement)
			case "duplicate owner":
				d.addComputer(t, cfg, old)
				d.addComputer(t, cfg, other)
			case "owner with wrong role":
				d.fake.listResult = []container.Summary{{ID: other, Labels: map[string]string{ownerLabel: cfg.Owner, roleLabel: "other"}}}
			case "foreign name":
				d.fake.listResult = []container.Summary{{ID: other, Names: []string{"/" + cfg.ContainerName}, Labels: containerLabels("other")}}
			}
			got, err := InspectComputerRecovery(context.Background(), cfg, old, replacement)
			if err == nil || got.Verified || got.OldAbsent || got.PolicyVerified || got.OwnedID != "" || len(d.imageInspects) != 0 {
				t.Fatalf("uncertain startup inventory = %+v, %v (image inspections: %v)", got, err, d.imageInspects)
			}
			if (kind == "short ID" || kind == "same ID") && len(d.fake.containerInspectCalls) != 0 {
				t.Fatal("invalid IDs reached Docker")
			}
		})
	}
}

func TestOfficialComputerRecoveryDoesNotResolveLatest(t *testing.T) {
	d, cfg, old, _ := newStartupRecoveryFixture(t)
	cfg.Image, cfg.OfficialImage = "repo/desktop:latest", true
	info := d.addComputer(t, cfg, old)
	info.Config.Labels[preparedImageLabel] = info.Image
	d.fake.imageErr = errors.New("tag no longer exists")
	got, err := InspectComputerRecovery(t.Context(), cfg, old, "")
	if err != nil || !got.PolicyVerified || got.OwnedID != old || len(d.imageInspects) != 0 {
		t.Fatalf("recovery depends on latest: %+v, %v; image inspect = %v", got, err, d.imageInspects)
	}
	manifest := digest.FromString("selected platform manifest")
	info.ImageManifestDescriptor = &ocispec.Descriptor{Digest: manifest}
	info.Config.Labels[preparedImageLabel] = manifest.String()
	got, err = InspectComputerRecovery(t.Context(), cfg, old, "")
	if err != nil || !got.PolicyVerified || got.OwnedID != old || len(d.imageInspects) != 0 {
		t.Fatalf("recovery rejected the selected manifest: %+v, %v; image inspect = %v", got, err, d.imageInspects)
	}
	info.Config.Labels[preparedImageLabel] = "different-image"
	got, err = InspectComputerRecovery(t.Context(), cfg, old, "")
	if err == nil || got.PolicyVerified {
		t.Fatalf("recovery accepted an image different from the prepared image: %+v, %v", got, err)
	}
}

func TestInspectComputerRecoveryFailsClosedOnPolicyOrJournal(t *testing.T) {
	for _, kind := range []string{"image changed", "image missing", "wrong digest", "wrong policy", "writable credential mount", "missing credential", "unhealthy", "pending journal", "invalid journal", "dangling journal symlink"} {
		t.Run(kind, func(t *testing.T) {
			d, cfg, old, _ := newStartupRecoveryFixture(t)
			info := d.addComputer(t, cfg, old)
			journal := (&ContainerPool{cfg: cfg}).journalDir(old)
			marker := filepath.Join(journal, "pending-request")
			switch kind {
			case "image changed":
				d.fake.imageID = "sha256:" + strings.Repeat("d", 64)
			case "image missing":
				d.fake.imageErr = errFake
			case "wrong digest":
				info.Config.Labels[policyLabel] = "different"
			case "wrong policy":
				info.HostConfig.Privileged = true
			case "writable credential mount":
				info.Mounts[0].RW = true
			case "missing credential":
				if err := os.Remove(filepath.Join(cfg.StateDir, computerAPITokenName)); err != nil {
					t.Fatal(err)
				}
			case "unhealthy":
				info.State.Health.Status = "unhealthy"
			case "pending journal":
				if err := os.MkdirAll(journal, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(marker, nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "invalid journal":
				if err := os.WriteFile(filepath.Dir(journal), nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "dangling journal symlink":
				if err := os.Symlink(filepath.Join(cfg.StateDir, "missing"), filepath.Dir(journal)); err != nil {
					t.Fatal(err)
				}
			}
			got, err := InspectComputerRecovery(context.Background(), cfg, old, "")
			if err == nil || !got.Verified || got.OwnedID != old || got.OldAbsent || got.PolicyVerified {
				t.Fatalf("unverified policy or journal = %+v, %v", got, err)
			}
			if kind == "pending journal" {
				if !errors.Is(err, ErrContainerBusy) {
					t.Fatalf("pending journal error = %v", err)
				}
				if _, err := os.Lstat(marker); err != nil {
					t.Fatalf("inspection changed the execution journal: %v", err)
				}
			}
			if kind == "missing credential" {
				if _, err := os.Lstat(filepath.Join(cfg.StateDir, computerAPITokenName)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("inspection regenerated the credential: %v", err)
				}
			}
		})
	}
}

func TestComputerMaintenanceDrainsForegroundAndBackground(t *testing.T) {
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", background), func(t *testing.T) {
			ctx := context.Background()
			started := make(chan string, 1)
			f := &fakeDocker{attachBlocking: true, onRequest: func(id string, _ execsupervisor.Request) { started <- id }}
			d, _ := newMaintenanceRunner(t, f)
			done := make(chan executionResult, 1)
			go func() { done <- executeTestRequest(ctx, d, background) }()
			id := awaitDocker(t, started)
			oldID := f.snapshot().Execs[id].ContainerID
			if background {
				f.backgroundExec(id, "main", "", 0)
				if r := awaitDocker(t, done); r.err != nil || r.stdout != "main" {
					t.Fatalf("background handoff: %+v", r)
				}
			}
			m := beginMaintenanceFixture(t, d)
			status, err := d.ComputerStatus(ctx)
			if err != nil || !status.Registered || status.ID != oldID || !status.Maintenance || !status.Busy() || status.Active != 1 {
				t.Fatalf("active status = %+v, %v", status, err)
			}
			if n := d.MaintenanceReferences(); n < 1 {
				t.Fatalf("active maintenance references = %d", n)
			}
			if _, release, err := d.AcquireComputer(ctx); !errors.Is(err, ErrComputerMaintenance) || release != nil {
				t.Fatalf("acquire during maintenance: %v", err)
			}
			if _, err := d.PinComputer(oldID); !errors.Is(err, ErrComputerMaintenance) {
				t.Fatalf("pin during maintenance: %v", err)
			}
			if err := d.StopContainer(ctx, oldID); !errors.Is(err, ErrComputerMaintenance) {
				t.Fatalf("stop during maintenance: %v", err)
			}
			if _, err := d.BeginComputerMaintenance(); !errors.Is(err, ErrComputerMaintenance) {
				t.Fatalf("nested maintenance: %v", err)
			}

			short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
			defer cancel()
			if err := m.Drain(short); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("drain active: %v", err)
			}
			if s := f.snapshot(); !s.Execs[id].Running || s.Execs[id].CloseWriteCalls != 0 || len(s.RemoveCalls)+len(s.StopCalls) != 0 {
				t.Fatalf("drain affected old work: %+v", s)
			}
			if again := acquireMaintenanceFixture(t, d); again != oldID {
				t.Fatalf("timeout reopened a different computer: %s", again)
			}

			m2 := beginMaintenanceFixture(t, d)
			m.Close() // A stale handle must not reopen a newer operation.
			wait := make(chan error, 1)
			go func() { wait <- m2.Drain(ctx) }()
			select {
			case err := <-wait:
				t.Fatalf("drain returned before release: %v", err)
			default:
			}
			f.finishExec(id, "done", "", 0, nil)
			if !background {
				if r := awaitDocker(t, done); r.err != nil || r.stdout != "done" {
					t.Fatalf("foreground finish: %+v", r)
				}
			}
			if err := awaitDocker(t, wait); err != nil {
				t.Fatal(err)
			}
			if status, err := d.ComputerStatus(ctx); err != nil || status.Active != 0 || !status.Maintenance {
				t.Fatalf("drained status = %+v, %v", status, err)
			}
			if n := d.MaintenanceReferences(); n != 0 {
				t.Fatalf("drained maintenance references = %d", n)
			}
		})
	}
}

func TestComputerMaintenanceWaitsForLifecycleLocks(t *testing.T) {
	ctx := context.Background()
	d, _ := newMaintenanceRunner(t, &fakeDocker{})
	release, err := d.pool.lease(ctx, computerLifecycleLease)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	m := beginMaintenanceFixture(t, d)
	status, err := d.ComputerStatus(ctx)
	if err != nil || status.Exists || status.Active != 0 || status.Leases != 1 || !status.Busy() {
		t.Fatalf("lease status = %+v, %v", status, err)
	}
	timed, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if err := m.Drain(timed); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain skipped lock: %v", err)
	}
	release()
	release = nil
	m2 := beginMaintenanceFixture(t, d)
	drainMaintenanceFixture(t, m2)
}

func TestComputerMaintenanceAppliesPolicyOnSameRunner(t *testing.T) {
	ctx := context.Background()
	f := &fakeDocker{}
	f.info.NCPU = 1
	d, cfg := newMaintenanceRunner(t, f)
	lock := d.instanceLock
	old := acquireMaintenanceFixture(t, d)
	cfg.Image, cfg.IdleTimeout, cfg.AutoPull = "new:tag", time.Hour, true
	cfg.Policy.Options = RunOptions{Memory: "256m", CPUs: "0.5", Env: map[string]string{"EXAMPLE": "new"}, Network: "custom", WorkingDir: "/new"}
	cfg.Policy.Volumes = []VolumeMount{{HostPath: t.TempDir(), ContainerPath: "/data", ReadOnly: true}}
	target, err := d.PrepareComputer(ctx, old, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Policy.Options.Env["EXAMPLE"] = "mutated"
	cfg.Policy.Volumes[0].ReadOnly = false
	m := beginMaintenanceFixture(t, d)
	drainMaintenanceFixture(t, m)
	calls := 0
	applyCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	result, err := m.Apply(applyCtx, old, target, true, func(context.Context) error {
		calls++
		if snapshot := f.snapshot(); len(snapshot.RemoveCalls) != 0 || snapshot.CreateCalls != 1 {
			t.Fatalf("mutation before boundary: %+v", snapshot)
		}
		cancel() // Durable success wins caller cancellation.
		return nil
	})
	if err != nil || calls != 1 || result.Old != ComputerOldLost || !result.Ready || !result.PolicyApplied || result.ContainerID == "" || result.ContainerID == old {
		t.Fatalf("apply = %+v, %v; callback calls=%d", result, err, calls)
	}
	if s := f.snapshot(); len(s.StopCalls) != 0 || !slices.Equal(s.RemoveCalls, []string{old}) || s.CreateCalls != 2 {
		t.Fatalf("rebuild: %+v", s)
	}
	if d.instanceLock != lock || d.verifyInstanceLock() != nil {
		t.Fatal("rebuild changed the state lock")
	}
	if _, _, err := d.AcquireComputer(ctx); !errors.Is(err, ErrComputerMaintenance) {
		t.Fatalf("apply reopened admission: %v", err)
	}
	if _, err := m.Apply(ctx, old, target, true, nil); !errors.Is(err, ErrComputerMaintenance) {
		t.Fatalf("handle was reusable: %v", err)
	}
	m.Close()
	if got := acquireMaintenanceFixture(t, d); got != result.ContainerID {
		t.Fatalf("acquire = %s", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.pulls, []string{"new:tag"}) || f.createConfig.Image != "new:tag" || f.createConfig.WorkingDir != "/new" ||
		!slices.Contains(f.createConfig.Env, "EXAMPLE=new") || f.createHostConfig.Memory != 256*1024*1024 ||
		f.createHostConfig.NanoCPUs != 500_000_000 || f.createHostConfig.NetworkMode != "custom" ||
		len(f.createHostConfig.Binds) != 3 || !strings.HasSuffix(f.createHostConfig.Binds[0], ":/data:ro") {
		t.Fatalf("target creation policy not applied; pulls=%v cfg=%+v host=%+v", f.pulls, f.createConfig, f.createHostConfig)
	}
}

func TestComputerMaintenanceKeepsAbsentAndPausedComputerOnDemand(t *testing.T) {
	for _, state := range []string{"absent", "paused", "missing with stale registry"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			f := &fakeDocker{}
			d, cfg := newMaintenanceRunner(t, f)
			var old string
			wantOld := ComputerOldAbsent
			wantCreates := 0
			switch state {
			case "paused":
				old = acquireMaintenanceFixture(t, d)
				f.setState(old, "paused")
				wantOld, wantCreates = ComputerOldLost, 1
			case "missing with stale registry":
				missing := acquireMaintenanceFixture(t, d)
				f.setState(missing, "missing")
				status, err := d.ComputerStatus(ctx)
				if err != nil || status.Exists || status.Registered || status.ID != "" {
					t.Fatalf("stale registry appeared physical: %+v, %v", status, err)
				}
				wantCreates = 1
			}
			cfg.Image = "later:tag"
			if old == "" {
				cfg.AutoPull = true
				f.pullErr, f.imageErr = errFake, errFake
			}
			target, err := d.PrepareComputer(ctx, old, cfg)
			if err != nil {
				t.Fatal(err)
			}
			m := beginMaintenanceFixture(t, d)
			drainMaintenanceFixture(t, m)
			calls := 0
			result, err := m.Apply(ctx, old, target, true, func(context.Context) error { calls++; return nil })
			if err != nil || result.Ready || result.ContainerID != "" || !result.PolicyApplied || result.Old != wantOld || calls != 1 {
				t.Fatalf("on-demand apply = %+v, %v, calls=%d", result, err, calls)
			}
			wantRemovals := 0
			if state == "paused" {
				wantRemovals = 1
			}
			if s := f.snapshot(); len(s.UnpauseCalls)+len(s.StopCalls) != 0 || s.CreateCalls != wantCreates || len(s.RemoveCalls) != wantRemovals {
				t.Fatalf("did not stay on demand: %+v", s)
			}
			m.Close()
			f.pullErr, f.imageErr = nil, nil
			if got := acquireMaintenanceFixture(t, d); got == old || f.createConfig.Image != "later:tag" {
				t.Fatalf("on-demand acquire = %s, image=%s", got, f.createConfig.Image)
			}
			if old == "" && !slices.Equal(f.pulls, []string{"later:tag"}) {
				t.Fatalf("should pull only on first actual creation: %v", f.pulls)
			}
		})
	}
}

func TestComputerMaintenanceNeverDeletesUnverifiedIDs(t *testing.T) {
	for _, kind := range []string{"foreign name", "duplicate", "unregistered", "changed after persistence", "missing", "lock replaced"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			f := &fakeDocker{}
			d, cfg := newMaintenanceRunner(t, f)
			old := acquireMaintenanceFixture(t, d)
			other := strings.Repeat("f", 64)
			f.mu.Lock()
			switch kind {
			case "foreign name":
				f.listResult = []container.Summary{{ID: other, Names: []string{"/" + cfg.ContainerName}, Labels: containerLabels("foreign-owner")}}
			case "duplicate", "unregistered":
				if kind == "unregistered" {
					f.physical[old] = nil
				}
				info := f.physicalLocked(other)
				info.Name, info.Config.Labels = "/"+cfg.ContainerName, containerLabels(cfg.Owner)
			case "missing":
				f.physical[old] = nil
			}
			f.mu.Unlock()
			if kind == "lock replaced" {
				lockFile := filepath.Join(cfg.StateDir, "computer.lock")
				if err := os.Rename(lockFile, lockFile+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(lockFile, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "foreign name" {
				if _, err := d.PrepareComputer(ctx, old, cfg); err == nil || !strings.Contains(err.Error(), "name is held") {
					t.Fatalf("foreign name: %v", err)
				}
				return
			}
			if kind == "unregistered" {
				if s, err := d.ComputerStatus(ctx); err != nil || !s.Exists || s.Registered || s.ID != other {
					t.Fatalf("external inventory = %+v, %v", s, err)
				}
				old = other // Even an explicitly selected, unregistered ID is refused.
			}
			m := beginMaintenanceFixture(t, d)
			drainMaintenanceFixture(t, m)
			called := false
			result, err := m.Apply(ctx, old, nil, false, func(context.Context) error {
				called = true
				f.mu.Lock()
				f.physical[old].Config.Labels = containerLabels("foreign-owner")
				f.mu.Unlock()
				return nil
			})
			if err == nil || called != (kind == "changed after persistence") || (kind == "missing" && result.Old != ComputerOldLost) {
				t.Fatalf("unverified apply = %+v, %v, callback=%v", result, err, called)
			}
			if s := f.snapshot(); len(s.StopCalls)+len(s.RemoveCalls) != 0 {
				t.Fatalf("unverified destruction: %+v", s)
			}
		})
	}
}

func TestComputerMaintenanceReportsAvailabilityAcrossFailures(t *testing.T) {
	for _, kind := range []string{"persistence", "remove", "start", "delete only"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			f := &fakeDocker{}
			d, cfg := newMaintenanceRunner(t, f)
			old := acquireMaintenanceFixture(t, d)
			var target *PreparedComputer
			if kind != "delete only" {
				cfg.Image = "replacement:tag"
				var err error
				target, err = d.PrepareComputer(ctx, old, cfg)
				if err != nil {
					t.Fatal(err)
				}
			}
			f.mu.Lock()
			if kind == "remove" {
				f.removeErr = errFake
			}
			if kind == "start" {
				f.startErr = errFake
			}
			f.mu.Unlock()
			m := beginMaintenanceFixture(t, d)
			drainMaintenanceFixture(t, m)
			result, err := m.Apply(ctx, old, target, true, func(context.Context) error {
				if kind == "persistence" {
					return errFake
				}
				return nil
			})
			switch kind {
			case "persistence", "remove":
				if !errors.Is(err, errFake) || result.Old != ComputerOldAvailable || result.PolicyApplied {
					t.Fatalf("old computer not retained: %+v, %v", result, err)
				}
				m.Close()
				if got := acquireMaintenanceFixture(t, d); got != old {
					t.Fatalf("old no longer usable: %s", got)
				}
			case "start":
				if !errors.Is(err, errFake) || result.Old != ComputerOldLost || !result.PolicyApplied || result.Ready || result.ContainerID == old || result.ContainerID == "" {
					t.Fatalf("new start failure disguised: %+v, %v", result, err)
				}
			case "delete only":
				if err != nil || result.Old != ComputerOldLost || result.PolicyApplied || f.snapshot().CreateCalls != 1 {
					t.Fatalf("delete-only = %+v, %v", result, err)
				}
				m.Close()
				next := beginMaintenanceFixture(t, d)
				drainMaintenanceFixture(t, next)
				if _, err := next.Apply(ctx, old, nil, false, func(context.Context) error { t.Fatal("duplicate destroy boundary"); return nil }); !errors.Is(err, ErrComputerChanged) || len(f.snapshot().RemoveCalls) != 1 {
					t.Fatalf("repeated remove: %v", err)
				}
			}
		})
	}
}

func TestComputerMaintenanceDoesNotDestroyWithUnfinishedJournal(t *testing.T) {
	ctx := context.Background()
	f := &fakeDocker{}
	d, _ := newMaintenanceRunner(t, f)
	old := acquireMaintenanceFixture(t, d)
	if _, err := d.pool.beginRequest(old, "unconfirmed-request"); err != nil {
		t.Fatal(err)
	}
	m := beginMaintenanceFixture(t, d)
	drainMaintenanceFixture(t, m)
	result, err := m.Apply(ctx, old, nil, false, func(context.Context) error {
		t.Fatal("unfinished journal reached the persistence boundary")
		return nil
	})
	if !errors.Is(err, ErrContainerBusy) || result.Old != ComputerOldUnavailable || len(f.snapshot().RemoveCalls) != 0 {
		t.Fatalf("unconfirmed execution: %+v, %v", result, err)
	}
}

func TestComputerMaintenanceRejectsConflictingPublishedPorts(t *testing.T) {
	for _, ip := range []string{"", "0.0.0.0", "::", "127.0.0.1"} {
		t.Run(ip, func(t *testing.T) {
			f := &fakeDocker{}
			d, cfg := newMaintenanceRunner(t, f)
			old := acquireMaintenanceFixture(t, d)
			cfg.Image = "replacement:tag"
			cfg.Policy.Options.Ports = []PortMapping{{HostIP: "127.0.0.1", HostPort: 8931, ContainerPort: 8931}}
			f.mu.Lock()
			f.listResult = []container.Summary{{ID: strings.Repeat("f", 64), Ports: []container.PortSummary{{IP: mappingHostIP(ip), PublicPort: 8931, Type: "tcp"}}}}
			f.mu.Unlock()
			if _, err := d.PrepareComputer(t.Context(), old, cfg); err == nil || !strings.Contains(err.Error(), "published by another container") {
				t.Fatalf("conflicting published bind %q was not rejected: %v", ip, err)
			}
			if len(f.snapshot().RemoveCalls) != 0 {
				t.Fatal("port validation destroyed the old Computer")
			}
		})
	}
}

func TestComputerMaintenanceRechecksDependenciesBeforeDestruction(t *testing.T) {
	ctx := context.Background()
	f := &fakeDocker{}
	d, cfg := newMaintenanceRunner(t, f)
	old := acquireMaintenanceFixture(t, d)
	cfg.Image = "replacement:tag"
	f.imageErr = errFake
	if _, err := d.PrepareComputer(ctx, old, cfg); !errors.Is(err, errFake) {
		t.Fatalf("missing image: %v", err)
	}
	f.imageErr = nil
	cfg.Policy.Options.Network = "custom"
	f.networkErr = errFake
	if _, err := d.PrepareComputer(ctx, old, cfg); !errors.Is(err, errFake) {
		t.Fatalf("missing network: %v", err)
	}
	f.networkErr = nil
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	port := uint16(l.Addr().(*net.TCPAddr).Port)
	cfg.Policy.Options.Ports = []PortMapping{{HostIP: "127.0.0.1", HostPort: port, ContainerPort: 8931}}
	if _, err := d.PrepareComputer(ctx, old, cfg); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("foreign listener: %v", err)
	}
	// Model the current computer owning that listener. Same old bind is safe.
	f.mu.Lock()
	f.physical[old].NetworkSettings.Ports = network.PortMap{mappingPort(8931): {{HostIP: mappingHostIP("127.0.0.1"), HostPort: fmt.Sprint(port)}}}
	f.mu.Unlock()
	target, err := d.PrepareComputer(ctx, old, cfg)
	if err != nil {
		t.Fatal(err)
	}
	m := beginMaintenanceFixture(t, d)
	drainMaintenanceFixture(t, m)
	f.mu.Lock()
	f.imageID = "changed-image"
	f.mu.Unlock()
	result, err := m.Apply(ctx, old, target, true, func(context.Context) error { t.Fatal("unsafe to persist boundary"); return nil })
	if err == nil || !strings.Contains(err.Error(), "image changed") || result.Old != ComputerOldAvailable || len(f.snapshot().RemoveCalls) != 0 {
		t.Fatalf("image check = %+v, %v", result, err)
	}
}

func TestComputerRuntimeHotUpdateOnlyAffectsFutureDecisions(t *testing.T) {
	ctx := context.Background()
	f := &fakeDocker{}
	d, cfg := newMaintenanceRunner(t, f)
	if err := d.UpdateComputerRuntime(time.Nanosecond, true); err != nil {
		t.Fatal(err)
	}
	if len(f.pulls) != 0 || f.snapshot().CreateCalls != 0 {
		t.Fatal("hot update pulled or created immediately")
	}
	old, release, err := d.AcquireComputer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	d.pool.cleanup()
	if len(f.snapshot().PauseCalls) != 0 || !slices.Equal(f.pulls, []string{cfg.Image}) {
		t.Fatal("idle update paused active work, or incorrect future pull")
	}
	release()
	if err := d.UpdateComputerRuntime(0, false); err != nil {
		t.Fatal(err)
	}
	d.pool.cleanup()
	if got := acquireMaintenanceFixture(t, d); got != old || len(f.snapshot().PauseCalls) != 0 || len(f.pulls) != 1 {
		t.Fatal("disabling policy changed current computer")
	}
	if err := d.UpdateComputerRuntime(time.Nanosecond, false); err != nil {
		t.Fatal(err)
	}
	d.pool.cleanup()
	if s := f.snapshot(); !slices.Equal(s.PauseCalls, []string{old}) || len(s.RemoveCalls) != 0 {
		t.Fatalf("hot idle policy did not freeze naturally: %+v", s)
	}
}
