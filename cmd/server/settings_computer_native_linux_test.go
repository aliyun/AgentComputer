//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"agentcomputer/internal/api"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/execution"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/mcpserver"
	"agentcomputer/internal/runtimeview"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	// Deliberately not enabled by a build tag, Docker availability, or a generic CI flag.
	nativeComputerOptIn   = "AGENT_COMPUTER_TEST_NATIVE_COMPUTER"
	nativeComputerConsent = "owned-docker-crash-test"
	nativeComputerChild   = "AGENT_COMPUTER_TEST_NATIVE_COMPUTER_PHASE"
	nativeComputerRoot    = "AGENT_COMPUTER_TEST_NATIVE_COMPUTER_ROOT"
)

// The runner re-executes the test binary as its supervisor, bypassing main.
func init() {
	if len(os.Args) == 2 && os.Args[1] == execsupervisor.Argument {
		os.Exit(execsupervisor.Main())
	}
}

func TestSettingsNativeComputerCrash(t *testing.T) {
	if os.Getenv(nativeComputerOptIn) != nativeComputerConsent {
		t.Skip("requires AGENT_COMPUTER_TEST_NATIVE_COMPUTER=owned-docker-crash-test and installed native Docker image")
	}
	if phase := os.Getenv(nativeComputerChild); phase != "" {
		nativeComputerCrashChild(t, phase)
		return
	}
	cli, err := client.NewClientWithOpts(client.WithHost("unix:///var/run/docker.sock"), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	if _, err := cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		t.Fatal(err)
	}
	template, _ := config.LookupComputerTemplate(config.DefaultComputerTemplateID)
	var inspectOpts []client.ImageInspectOption
	if !versions.LessThan(cli.ClientVersion(), "1.49") {
		inspectOpts = append(inspectOpts, client.ImageInspectWithPlatform(&ocispec.Platform{OS: "linux", Architecture: "amd64"}))
	}
	image, err := cli.ImageInspect(ctx, template.Image, inspectOpts...)
	if err != nil {
		t.Fatalf("preinstall %s for linux/amd64 before running this offline fixture: %v", template.Image, err)
	}
	if image.ID == "" || image.Os != "linux" || image.Architecture != "amd64" {
		t.Fatalf("preinstalled tag %s: expected a Linux/amd64 image, got id=%q platform=%s/%s", template.Image, image.ID, image.Os, image.Architecture)
	}
	t.Logf("native daemon tag=%s image=%s", template.Image, image.ID)
	for _, phase := range []string{"before-intent", "after-intent", "after-delete", "after-create", "before-receipt", "after-receipt", "after-checkpoint"} {
		t.Run(phase, func(t *testing.T) {
			root, err := os.MkdirTemp("", "abnc-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			layout, loc := nativeComputerLocation(t, root)
			cfg, err := factorySettings(layout, loc)
			if err != nil {
				t.Fatal(err)
			}
			entropy := make([]byte, 16)
			if _, err := rand.Read(entropy); err != nil {
				t.Fatal(err)
			}
			owner := hex.EncodeToString(entropy)
			cfg.Mode = config.ExecModeDocker
			cfg.MCPServers = map[string]config.MCPServerCfg{}
			cfg.ExecutionSpecs.LocalRestricted.Enabled = false
			cfg.DockerExecution.IdleTimeout = "0s"
			cfg.DockerExecution.Memory, cfg.DockerExecution.CPUs = "2g", "1"
			// Reserve distinct ephemeral loopback ports, never the installed service's ports.
			var reservations []net.Listener
			ports := &cfg.DockerExecution.HostPorts
			for _, port := range []*int{&ports.PlaywrightMCP, &ports.CDP, &ports.NoVNC} {
				l, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				reservations = append(reservations, l)
				*port = l.Addr().(*net.TCPAddr).Port
			}
			if err := cfg.DockerExecution.ResolveOfficialComputer(); err != nil {
				t.Fatal(err)
			}
			cfg.HTTP.Addr = "127.0.0.1"
			l, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			reservations = append(reservations, l)
			cfg.HTTP.Port = l.Addr().(*net.TCPAddr).Port
			for _, l := range reservations {
				t.Cleanup(func() { _ = l.Close() })
			}
			if err := config.Validate(cfg); err != nil {
				t.Fatal(err)
			}
			if err := initializeSettings(loc, cfg, false, owner, "factory", true); err != nil {
				t.Fatal(err)
			}
			key := nativeComputerRead(t, loc.KeyPath)
			// The installed image reads credentials as uid 2000 even when the host test runs as root.
			for _, name := range []string{"api-token", "novnc-password"} {
				value := make([]byte, 32)
				if _, err := rand.Read(value); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(cfg.DockerExecution.StateDir, name)
				if err := os.WriteFile(path, []byte(hex.EncodeToString(value)), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chown(path, 2000, -1); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chown(layout.WorkspaceDir, 2000, -1); err != nil {
				t.Fatal(err)
			}
			proxy := nativeComputerProxy(t, cli, root, owner, phase, template.Image, image.ID)
			t.Setenv("DOCKER_HOST", "unix://"+proxy.socket)
			t.Setenv("DOCKER_API_VERSION", cli.ClientVersion())
			t.Setenv("DOCKER_TLS_VERIFY", "")
			t.Setenv("DOCKER_CERT_PATH", "")
			for _, l := range reservations {
				_ = l.Close()
			}
			nativeComputerRunChild(t, ctx, root, phase, proxy)
			proxy.mu.Lock()
			ids := append([]string(nil), proxy.created...)
			deleted := append([]string(nil), proxy.deleted...)
			pulls := proxy.pulls
			proxy.mu.Unlock()
			if pulls != 2 {
				t.Fatalf("tag pulls = %d, want one for initial creation and one for rebuild preparation", pulls)
			}
			wantCreates, wantDeletes := 1, 0
			if phase == "after-delete" {
				wantDeletes = 1
			}
			if phase == "after-create" || phase == "before-receipt" || phase == "after-receipt" || phase == "after-checkpoint" {
				wantCreates, wantDeletes = 2, 1
			}
			if len(ids) != wantCreates || len(deleted) != wantDeletes || wantDeletes == 1 && deleted[0] != ids[0] {
				t.Fatalf("actual daemon receipts: created=%v deleted=%v", ids, deleted)
			}
			oldID := ids[0]
			replacementID := ""
			if len(ids) == 2 {
				replacementID = ids[1]
			}
			actual := nativeComputerInventory(t, ctx, cli, owner, ownedDockerComputerName(owner))
			wantID, wantMemory := oldID, int64(2<<30)
			if wantDeletes == 1 {
				wantID = replacementID
				wantMemory = 4 << 30
			}
			if wantID == "" {
				if actual != nil {
					t.Fatal("successful daemon delete left a container")
				}
			} else {
				if actual == nil || actual.ID != wantID || actual.HostConfig.Memory != wantMemory {
					t.Fatalf("actual ID/memory mismatch: id=%s expected=%s", nativeComputerID(actual), wantID)
				}
				if actual.Config.Image != template.Image || actual.Config.Labels["agentcomputer.image-id"] != image.ID ||
					(actual.Image != image.ID && (actual.ImageManifestDescriptor == nil || actual.ImageManifestDescriptor.Digest.String() != image.ID)) {
					t.Fatalf("actual image identity mismatch: tag=%q image=%q labels=%v; want %s and %s", actual.Config.Image, actual.Image, actual.Config.Labels, template.Image, image.ID)
				}
			}
			if wantDeletes == 1 {
				if _, err := cli.ContainerInspect(ctx, oldID, client.ContainerInspectOptions{}); !errdefs.IsNotFound(err) {
					t.Fatalf("exact deleted ID still exists: %v", err)
				}
			}
			if actual != nil {
				if phase == "after-create" {
					if actual.State.Status != "created" || actual.State.Running {
						t.Fatalf("create boundary escaped into start: %+v", actual.State)
					}
				} else if !actual.State.Running || actual.State.Health == nil || actual.State.Health.Status != "healthy" {
					t.Fatalf("expected real healthy container: %+v", actual.State)
				}
			}
			// Every subsequent startup is guarded against even attempted replay.
			proxy.noReplay.Store(true)
			db, svc := nativeComputerOpen(t, ctx, loc)
			originalDBID := db.DatabaseID()
			opID := nativeComputerOperationID(t, ctx, db, phase)
			checkpoint := int64(1)
			if phase == "after-checkpoint" {
				checkpoint = 2
			}
			nativeComputerCheckpoint(t, ctx, db, checkpoint)
			boundary, err := svc.ComputerRecovery(ctx)
			if err != nil {
				t.Fatal(err)
			}
			hasBoundary := phase != "before-intent" && phase != "after-checkpoint"
			if hasBoundary {
				if boundary == nil || boundary.Owner != owner || boundary.OldID != oldID || boundary.TargetRevision != 2 || boundary.OperationID != opID {
					t.Fatalf("wrong durable intent: %+v", boundary)
				}
				if phase == "after-receipt" {
					if boundary.Outcome != settings.ComputerReplacement || boundary.ReplacementID != replacementID {
						t.Fatalf("wrong exact receipt: %+v", boundary)
					}
				} else if boundary.Outcome != "" || boundary.ReplacementID != "" {
					t.Fatalf("unreceipted mutation became success: %+v", boundary)
				}
			} else if boundary != nil {
				t.Fatalf("unexpected durable boundary: %+v", boundary)
			}
			baseline, err := svc.StartupConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			baselineMemory := "2g"
			if checkpoint == 2 {
				baselineMemory = "4g"
			}
			if baseline.DockerExecution.Memory != baselineMemory {
				t.Fatal("unsettled target leaked into baseline")
			}

			// A receipt is necessary but not sufficient: use actual policy inspection
			// and the runner's real journal layout to prove fail-closed startup.
			var pendingJournal string
			if phase == "after-receipt" {
				target, err := svc.ApplyStartupTarget(ctx, baseline)
				if err != nil {
					t.Fatal(err)
				}
				bad := target.Clone()
				bad.DockerExecution.Memory = "8g"
				pool, err := ownedDockerPoolConfig(owner, bad)
				if err != nil {
					t.Fatal(err)
				}
				observed, err := docker.InspectComputerRecovery(ctx, pool, oldID, replacementID)
				if err == nil || observed.PolicyVerified || svc.ResolveStartupComputer(settings.ComputerObservation(observed)) != settings.ComputerRecoveryUnavailable {
					t.Fatal("real policy mismatch accepted a durable receipt")
				}
				pendingJournal = filepath.Join(cfg.DockerExecution.StateDir, fmt.Sprintf("%x", sha256.Sum256([]byte(owner))), fmt.Sprintf("%x", sha256.Sum256([]byte(replacementID))), "native-unfinished-request")
				if err := os.MkdirAll(filepath.Dir(pendingJournal), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(pendingJournal, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfgAtBoot, blocked, err := reconcileSettingsComputer(ctx, svc, baseline)
			if err != nil || blocked != hasBoundary || cfgAtBoot.DockerExecution.Memory != baselineMemory {
				t.Fatalf("first actual reconciliation: blocked=%t memory=%s err=%v", blocked, cfgAtBoot.DockerExecution.Memory, err)
			}
			live := nativeComputerLive(t, ctx, cfgAtBoot, owner, blocked, nil)
			if err := svc.Activate(ctx, cfgAtBoot, live); err != nil {
				t.Fatal(err)
			}
			nativeComputerAssertBoot(t, ctx, svc, db, live, opID, baselineMemory, "4g", checkpoint, blocked, phase == "after-checkpoint")
			// Save through the real active Settings API, then reopen the same DB/key.
			req := settings.Request{BaseRevision: 2, Scope: "computer", IdempotencyKey: "native-newer-save-only", Changes: map[string]json.RawMessage{"docker_execution.memory": json.RawMessage(`"8g"`)}}
			plan, err := svc.Preview(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			req.Confirmation = plan.Confirmation
			newer, err := svc.Save(ctx, req)
			if err != nil || newer.TargetRevision != 3 || newer.Status != "pending" {
				t.Fatalf("save-only failed: %+v %v", newer, err)
			}
			svc.Close()
			live.Close()
			live.mcp.Close()
			live.managed.Close()
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			// Shutdown freezes only the adopted fixture ID. It never removes it.
			if pendingJournal != "" {
				if err := os.Remove(pendingJournal); err != nil {
					t.Fatal(err)
				}
			}
			db, svc = nativeComputerOpen(t, ctx, loc)
			if db.DatabaseID() != originalDBID || !bytes.Equal(nativeComputerRead(t, loc.KeyPath), key) {
				t.Fatal("restart changed DB/key identity")
			}
			baseline, err = svc.StartupConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cfgAtBoot, blocked, err = reconcileSettingsComputer(ctx, svc, baseline)
			wantBlocked := hasBoundary && phase != "after-receipt"
			wantEffective := baselineMemory
			if phase == "after-receipt" {
				wantEffective, checkpoint = "4g", 2
			}
			if err != nil || blocked != wantBlocked || cfgAtBoot.DockerExecution.Memory != wantEffective {
				t.Fatalf("second actual reconciliation: blocked=%t memory=%s err=%v", blocked, cfgAtBoot.DockerExecution.Memory, err)
			}
			// Read-only selection of a receipt-backed target is not settlement.
			beforeActivationCheckpoint := checkpoint
			if phase == "after-receipt" {
				beforeActivationCheckpoint = 1
			}
			nativeComputerCheckpoint(t, ctx, db, beforeActivationCheckpoint)
			live = nativeComputerLive(t, ctx, cfgAtBoot, owner, blocked, nil)
			if err := svc.Activate(ctx, cfgAtBoot, live); err != nil {
				t.Fatal(err)
			}
			nativeComputerAssertBoot(t, ctx, svc, db, live, opID, wantEffective, "8g", checkpoint, blocked, phase == "after-receipt" || phase == "after-checkpoint")
			remaining, err := svc.ComputerRecovery(ctx)
			if err != nil || (remaining != nil) != wantBlocked {
				t.Fatalf("wrong surviving boundary: %+v %v", remaining, err)
			}
			final := nativeComputerInventory(t, ctx, cli, owner, ownedDockerComputerName(owner))
			if !nativeComputerSamePolicy(actual, final) {
				t.Fatal("restart replayed or altered actual Docker ID/config/mounts/ports")
			}
			proxy.mu.Lock()
			attempts, failures := append([]string(nil), proxy.replayAttempts...), append([]string(nil), proxy.failures...)
			proxy.mu.Unlock()
			if len(attempts) != 0 || len(failures) != 0 {
				t.Fatalf("unsafe or replay requests: replay=%v errors=%v", attempts, failures)
			}
			t.Logf("SIGKILL phase=%s owner=%s old=%s replacement=%s daemon(create=%d delete=%d) checkpoint=%d effective=%s desired=8g blocked=%t replay=0", phase, owner, oldID, replacementID, wantCreates, wantDeletes, checkpoint, wantEffective, blocked)
		})
	}
}

func nativeComputerLocation(t *testing.T, root string) (config.InstallationContext, settings.Location) {
	t.Helper()
	layout, err := installationLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	loc := settings.Location{DatabasePath: filepath.Join(root, "database", "settings.db"), KeyPath: filepath.Join(root, "keys", "settings.key")}
	for _, path := range []string{filepath.Dir(loc.DatabasePath), filepath.Dir(loc.KeyPath), layout.ConfigDir, layout.LogDir, layout.WorkspaceDir, filepath.Join(layout.StateDir, "computer")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return layout, loc
}

func nativeComputerOpen(t *testing.T, ctx context.Context, loc settings.Location) (*storage.DB, *settings.Service) {
	t.Helper()
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := secrets.New(db, loc.KeyPath); err != nil {
		t.Fatal(err)
	}
	svc, err := settings.New(ctx, db, loc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	return db, svc
}

// This mirrors Main's real startup: unresolved Computer boundaries do not open
// a runner or construct execution admissions; unrelated management remains up.
func nativeComputerLive(t *testing.T, ctx context.Context, cfg *config.Config, owner string, blocked bool, runner *docker.DockerRunner) *settingsRuntime {
	t.Helper()
	if !blocked && runner == nil {
		execution, err := initializeSettingsExecution(ctx, owner, cfg)
		if err != nil {
			t.Fatal(err)
		}
		runner = execution.runner.(*docker.DockerRunner)
	}
	busy := inflight.New()
	spec := runtimeview.Spec{Mode: cfg.Mode}
	files, err := mcpserver.NewFilesystemOps(cfg)
	if err != nil {
		t.Fatal(err)
	}
	spec.Filesystem = files
	live := &settingsRuntime{cfg: cfg, spec: spec, owner: owner, busy: busy, registry: runtimeview.NewRegistry(spec), mcp: mcpclient.NewManager(), managed: execution.NewDispatcher(ctx, cfg, busy), computerBlocked: new(atomic.Bool)}
	if runner != nil {
		live.runner = runner
	}
	live.computerBlocked.Store(blocked)
	if !blocked {
		if err := live.buildExecutors(cfg, live.runner, nil, &spec); err != nil {
			t.Fatal(err)
		}
		live.spec = spec
		live.registry.Publish(spec)
	}
	live.mcp.Start(ctx, cfg.MCPServers, cfg.Mode)
	// Children intentionally do not register graceful runner shutdown.
	if os.Getenv(nativeComputerChild) == "" {
		t.Cleanup(live.managed.Close)
		t.Cleanup(live.mcp.Close)
		t.Cleanup(live.Close)
	}
	return live
}

type nativeComputerFaultRuntime struct {
	*settingsRuntime
	t     *testing.T
	db    *storage.DB
	svc   *settings.Service
	phase string
}

func (r *nativeComputerFaultRuntime) ApplyStaged(ctx context.Context, group settings.Group, cfg *config.Config, progress settings.Progress) (func(bool), error) {
	forward := settings.Progress(func(status string, irreversible bool) error {
		var event struct{ Step string }
		if body, ok := strings.CutPrefix(status, "resource:"); ok {
			if err := json.Unmarshal([]byte(body), &event); err != nil {
				return err
			}
		}
		if event.Step == "computer_receipt" && r.phase == "before-receipt" {
			r.crash(false)
		}
		if event.Step == "computer_intent" && r.phase == "before-intent" {
			r.crash(false)
		}
		if err := progress(status, irreversible); err != nil {
			return err
		}
		if event.Step == "computer_intent" && r.phase == "after-intent" || event.Step == "computer_receipt" && r.phase == "after-receipt" {
			r.crash(false)
		}
		return nil
	})
	settle, err := r.settingsRuntime.ApplyStaged(ctx, group, cfg, forward)
	return func(committed bool) {
		settle(committed)
		if committed && r.phase == "after-checkpoint" {
			r.crash(true)
		}
	}, err
}

func (r *nativeComputerFaultRuntime) crash(settled bool) {
	checkpoint := int64(1)
	if settled {
		checkpoint = 2
	}
	nativeComputerCheckpoint(r.t, context.Background(), r.db, checkpoint)
	// Settlement runs under Service.mu. Earlier boundaries may inspect Effective.
	if !settled && r.svc.Effective().DockerExecution.Memory != "2g" {
		r.t.Fatal("Effective escaped before final checkpoint")
	}
	signal := os.NewFile(3, "native-computer-crash-boundary")
	_, _ = fmt.Fprintln(signal, r.phase)
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	select {}
}

func nativeComputerCrashChild(t *testing.T, phase string) {
	root := os.Getenv(nativeComputerRoot)
	if !filepath.IsAbs(root) || root == "/" {
		t.Fatal("child requires its private fixture root")
	}
	_, loc := nativeComputerLocation(t, root)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db, svc := nativeComputerOpen(t, ctx, loc)
	cfg, err := svc.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	live := nativeComputerLive(t, ctx, cfg, svc.ComputerOwner(), false, nil)
	fault := &nativeComputerFaultRuntime{settingsRuntime: live, t: t, db: db, svc: svc, phase: phase}
	if err := svc.Activate(ctx, cfg, fault); err != nil {
		t.Fatal(err)
	}
	runner := live.runner.(*docker.DockerRunner)
	oldID, release, err := runner.AcquireComputer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release()
	// Exercise the real execution journal and wait for confirmed cleanup, rather
	// than declaring an empty stand-in directory to be execution evidence.
	stdout, stderr, code, err := runner.RunBashCommand(ctx, cfg.DockerExecution.Image, "printf native-journal-complete", nil, nil, execopts.Options{})
	if err != nil || code != 0 || stdout != "native-journal-complete" {
		t.Fatalf("real journal fixture execution: code=%d err=%v stdout=%q stderr=%q", code, err, stdout, stderr)
	}
	status, err := runner.ComputerStatus(ctx)
	if err != nil || status.ID != oldID || !status.Registered || status.Active != 0 {
		t.Fatalf("old Computer not ready/drained: %+v %v", status, err)
	}
	req := settings.Request{BaseRevision: 1, Scope: "computer", Apply: true, IdempotencyKey: phase, Changes: map[string]json.RawMessage{"docker_execution.memory": json.RawMessage(`"4g"`)}}
	plan, err := svc.Preview(ctx, req)
	if err != nil || !plan.PrepareComputer || len(plan.Groups) != 1 || plan.Groups[0].Key != "environment" || plan.Groups[0].ComputerID != oldID {
		t.Fatalf("real Settings preview: %+v %v", plan, err)
	}
	req.Apply, req.IdempotencyKey = false, phase+"-save"
	plan, err = svc.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	saved, err := svc.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	plan, err = svc.PreviewSaved(ctx, saved.TargetRevision, "computer")
	if err != nil || !plan.PrepareComputer || len(plan.Groups) != 1 || plan.Groups[0].ComputerID != oldID {
		t.Fatalf("real saved Settings preview: %+v %v", plan, err)
	}
	apply := settings.ApplyRequest{Revision: saved.TargetRevision, ApplyScope: "computer", Confirmation: plan.Confirmation, IdempotencyKey: phase + "-prepare"}
	prep, err := svc.PrepareComputer(ctx, apply)
	if err != nil {
		t.Fatal(err)
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for prep.Status == "checking" || prep.Status == "pulling" || prep.Status == "verifying" {
		select {
		case <-ctx.Done():
			t.Fatal("timed out preparing the preinstalled official tag")
		case <-tick.C:
			prep, err = svc.ComputerPreparation(prep.ID, false)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if prep.Status != "ready" || !prep.HasComputer {
		t.Fatalf("expected the preinstalled tag to be prepared for rebuild: %+v", prep)
	}
	apply.PreparationID, apply.ConfirmRebuild, apply.IdempotencyKey = prep.ID, true, phase
	if _, err := svc.ApplySaved(ctx, apply); err != nil {
		t.Fatal(err)
	}
	// Only a SIGKILL at the requested boundary is success, never a normal return.
	<-ctx.Done()
	t.Fatal("requested native crash boundary was not reached")
}

func nativeComputerRunChild(t *testing.T, ctx context.Context, root, phase string, proxy *nativeComputerDaemonProxy) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	childCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(childCtx, executable, "-test.run=^TestSettingsNativeComputerCrash$", "-test.v")
	cmd.Env = append(os.Environ(), nativeComputerChild+"="+phase, nativeComputerRoot+"="+root)
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	cmd.ExtraFiles = []*os.File{write}
	output := &nativeComputerOutput{}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		_ = write.Close()
		t.Fatal(err)
	}
	proxy.pid.Store(int64(cmd.Process.Pid))
	_ = write.Close()
	err = cmd.Wait()
	proxy.pid.Store(0)
	marker, readErr := io.ReadAll(io.LimitReader(read, 256))
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	proxy.mu.Lock()
	hit := proxy.hit
	proxy.mu.Unlock()
	if childCtx.Err() != nil || err == nil || !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL || readErr != nil || strings.TrimSpace(string(marker)) != phase && hit != phase {
		t.Fatalf("child failed to crash at %s: marker=%q proxy=%s status=%v err=%v timeout=%v\n%s", phase, marker, hit, status, err, childCtx.Err(), output.String())
	}
	t.Logf("child complete output (%s):\n%s", phase, output.String())
}

type nativeComputerOutput struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *nativeComputerOutput) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if left := 16384 - b.Len(); left > 0 {
		if len(p) > left {
			p = p[:left]
		}
		_, _ = b.Buffer.Write(p)
	}
	return n, nil
}
func (b *nativeComputerOutput) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

// The proxy stubs only the approved tag pull so the fixture stays offline.
// Image inspection, container mutation, and health come from the real daemon.
// Kill happens after 204 DELETE or 201 CREATE, before delivery to the child.
// The parent retains exact successful create receipts for cleanup.
type nativeComputerDaemonProxy struct {
	mu                                         sync.Mutex
	socket, owner, name, root, phase, hit      string
	imageRef, imageID                          string
	created, deleted, replayAttempts, failures []string
	pulls                                      int
	pid                                        atomic.Int64
	noReplay                                   atomic.Bool
	cli                                        *client.Client
}

func nativeComputerProxy(t *testing.T, cli *client.Client, root, owner, phase, imageRef, imageID string) *nativeComputerDaemonProxy {
	t.Helper()
	p := &nativeComputerDaemonProxy{socket: filepath.Join(root, "docker.sock"), owner: owner, name: ownedDockerComputerName(owner), root: root, phase: phase, imageRef: imageRef, imageID: imageID, cli: cli}
	listener, err := net.Listen("unix", p.socket)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", "/var/run/docker.sock")
	}}
	forward := &httputil.ReverseProxy{Director: func(r *http.Request) { r.URL.Scheme, r.URL.Host = "http", "docker" }, Transport: transport, ModifyResponse: p.receipt}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := p.authorize(r); err != nil {
			p.mu.Lock()
			p.failures = append(p.failures, err.Error())
			p.mu.Unlock()
			http.Error(w, "fixture refuses unsafe Docker request", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost && nativeComputerAPIPath(r.URL.Path) == "/images/create" {
			p.mu.Lock()
			p.pulls++
			p.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"status\":\"Image is up to date\"}\n")
			return // Never forward a pull to the real daemon.
		}
		forward.ServeHTTP(w, r)
	})}
	go func() { _ = server.Serve(listener) }()
	// Registered before runner cleanups: LIFO closes runners before exact removal.
	t.Cleanup(func() {
		_ = server.Close()
		transport.CloseIdleConnections()
		p.mu.Lock()
		ids := append([]string(nil), p.created...)
		p.mu.Unlock()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, id := range ids {
			info, err := cli.ContainerInspect(cleanupCtx, id, client.ContainerInspectOptions{})
			if errdefs.IsNotFound(err) {
				continue
			}
			if err != nil || !p.owns(info.Container) {
				t.Errorf("refuse cleanup without exact created ID and owner/name: %s %v", id, err)
				continue
			}
			if _, err := cli.ContainerRemove(cleanupCtx, id, client.ContainerRemoveOptions{Force: true}); err != nil {
				t.Errorf("exact fixture cleanup %s: %v", id, err)
			}
			if _, err := cli.ContainerInspect(cleanupCtx, id, client.ContainerInspectOptions{}); !errdefs.IsNotFound(err) {
				t.Errorf("fixture ID survived cleanup %s: %v", id, err)
			}
		}
	})
	return p
}

func nativeComputerAPIPath(path string) string {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) > 0 && strings.HasPrefix(parts[0], "v1.") {
		parts = parts[1:]
	}
	return "/" + strings.Join(parts, "/")
}

func (p *nativeComputerDaemonProxy) owns(info container.InspectResponse) bool {
	return len(info.ID) == 64 && info.Name == "/"+p.name && info.Config != nil && info.Config.Labels["agentcomputer.owner"] == p.owner && info.Config.Labels["managed-by"] == "agentcomputer" && info.Config.Labels["agentcomputer.strategy"] == "persistent" && info.Config.Labels["agentcomputer.role"] == "computer-v1"
}

func (p *nativeComputerDaemonProxy) authorize(r *http.Request) error {
	path := nativeComputerAPIPath(r.URL.Path)
	isImageRequest := strings.HasPrefix(path, "/images/")
	isCreate := r.Method == http.MethodPost && path == "/containers/create"
	isDelete := r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/")
	if p.noReplay.Load() && (isCreate || isDelete || isImageRequest) {
		p.mu.Lock()
		p.replayAttempts = append(p.replayAttempts, r.Method+" "+path)
		p.mu.Unlock()
		return errors.New("startup attempted delete/create replay or consulted the mutable image tag")
	}
	if isImageRequest {
		query := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && path == "/images/create":
			if len(query) == 3 && query.Get("fromImage") == strings.TrimSuffix(p.imageRef, ":latest") && query.Get("tag") == "latest" && query.Get("platform") == "linux/amd64" {
				return nil
			}
		case r.Method == http.MethodGet && path == "/images/"+p.imageRef+"/json":
			if versions.LessThan(p.cli.ClientVersion(), "1.49") && len(query) == 0 {
				return nil // Older APIs inspect the tag without a platform selector.
			}
			var platform ocispec.Platform
			if len(query) == 1 && json.Unmarshal([]byte(query.Get("platform")), &platform) == nil && platform.OS == "linux" && platform.Architecture == "amd64" && platform.Variant == "" {
				return nil
			}
		}
		return fmt.Errorf("refuse unexpected image request %s %s", r.Method, r.URL.RequestURI())
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return nil
	}
	if isCreate {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var cfg struct {
			Image      string
			Labels     map[string]string
			HostConfig struct {
				NetworkMode string
				Binds       []string
				Mounts      []json.RawMessage
			}
		}
		query := r.URL.Query()
		if json.Unmarshal(body, &cfg) != nil || cfg.Image != p.imageRef || cfg.Labels["agentcomputer.image"] != p.imageRef || cfg.Labels["agentcomputer.image-id"] != p.imageID || query.Get("platform") != "linux/amd64" {
			return errors.New("fixture creation did not use the prepared Linux/amd64 tag and image ID")
		}
		if cfg.Labels["agentcomputer.owner"] != p.owner || cfg.Labels["managed-by"] != "agentcomputer" || cfg.Labels["agentcomputer.strategy"] != "persistent" || cfg.Labels["agentcomputer.role"] != "computer-v1" || query.Get("name") != p.name || cfg.HostConfig.NetworkMode != "bridge" || len(cfg.HostConfig.Mounts) != 0 {
			return errors.New("untrusted fixture create policy")
		}
		for _, bind := range cfg.HostConfig.Binds {
			if !strings.HasPrefix(strings.Split(bind, ":")[0], p.root+"/") {
				return errors.New("create mount escapes fixture root")
			}
		}
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) < 2 || parts[0] != "containers" && parts[0] != "exec" {
		return fmt.Errorf("refuse non-fixture mutation %s %s", r.Method, path)
	}
	id := parts[1]
	if parts[0] == "exec" {
		info, err := p.cli.ExecInspect(r.Context(), id, client.ExecInspectOptions{})
		if err != nil {
			return err
		}
		id = info.ContainerID
	}
	p.mu.Lock()
	created := false
	for _, own := range p.created {
		created = created || own == id
	}
	p.mu.Unlock()
	if !created || len(id) != 64 {
		return errors.New("mutation lacks this run's full create receipt")
	}
	info, err := p.cli.ContainerInspect(r.Context(), id, client.ContainerInspectOptions{})
	if err != nil || !p.owns(info.Container) {
		return fmt.Errorf("mutation owner/name verification failed: %v", err)
	}
	return nil
}

func (p *nativeComputerDaemonProxy) receipt(resp *http.Response) error {
	path := nativeComputerAPIPath(resp.Request.URL.Path)
	crash := false
	if resp.Request.Method == http.MethodPost && path == "/containers/create" && resp.StatusCode == http.StatusCreated {
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		var out struct {
			ID string `json:"Id"`
		}
		if json.Unmarshal(body, &out) != nil || len(out.ID) != 64 {
			return errors.New("actual Docker create returned invalid ID")
		}
		p.mu.Lock()
		p.created = append(p.created, out.ID)
		crash = len(p.created) == 2 && p.phase == "after-create"
		p.mu.Unlock()
	}
	if resp.Request.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/") && resp.StatusCode == http.StatusNoContent {
		id := strings.TrimPrefix(path, "/containers/")
		p.mu.Lock()
		p.deleted = append(p.deleted, id)
		p.mu.Unlock()
		crash = p.phase == "after-delete"
	}
	if crash {
		pid := p.pid.Load()
		if pid <= 0 {
			return errors.New("fixture child PID unavailable at daemon receipt")
		}
		p.mu.Lock()
		p.hit = p.phase
		p.mu.Unlock()
		if err := syscall.Kill(int(pid), syscall.SIGKILL); err != nil {
			return err
		}
	}
	return nil
}

func nativeComputerRead(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}
func nativeComputerID(info *container.InspectResponse) string {
	if info == nil {
		return ""
	}
	return info.ID
}
func nativeComputerInventory(t *testing.T, ctx context.Context, cli *client.Client, owner, name string) *container.InspectResponse {
	t.Helper()
	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		t.Fatal(err)
	}
	var result *container.InspectResponse
	for _, item := range listed.Items {
		if item.Labels["agentcomputer.owner"] != owner {
			continue
		}
		info, err := cli.ContainerInspect(ctx, item.ID, client.ContainerInspectOptions{})
		guard := &nativeComputerDaemonProxy{owner: owner, name: name}
		if err != nil || !guard.owns(info.Container) || result != nil {
			t.Fatalf("invalid/ambiguous actual fixture inventory: %s %v", item.ID, err)
		}
		result = &info.Container
	}
	return result
}
func nativeComputerSamePolicy(a, b *container.InspectResponse) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.ID == b.ID && a.Image == b.Image && a.Name == b.Name && reflect.DeepEqual(a.Config, b.Config) && reflect.DeepEqual(a.HostConfig, b.HostConfig) && reflect.DeepEqual(a.Mounts, b.Mounts)
}
func nativeComputerOperationID(t *testing.T, ctx context.Context, db *storage.DB, key string) string {
	t.Helper()
	var id string
	if err := db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT operation_id FROM settings_operations WHERE idempotency_key=?", key).Scan(&id)
	}); err != nil {
		t.Fatal(err)
	}
	return id
}
func nativeComputerCheckpoint(t *testing.T, ctx context.Context, db *storage.DB, want int64) {
	t.Helper()
	if err := db.Read(ctx, func(tx *sql.Tx) error {
		var revision int64
		var body []byte
		if err := tx.QueryRowContext(ctx, "SELECT source_revision,config_json FROM settings_checkpoints WHERE unit_key='computer_creation'").Scan(&revision, &body); err != nil {
			return err
		}
		var projection struct {
			Docker struct {
				Memory string `json:"memory"`
			} `json:"docker_execution"`
		}
		if err := json.Unmarshal(body, &projection); err != nil {
			return err
		}
		memory := "2g"
		if want == 2 {
			memory = "4g"
		}
		if revision != want || projection.Docker.Memory != memory {
			return fmt.Errorf("checkpoint revision=%d memory=%q, want %d/%s", revision, projection.Docker.Memory, want, memory)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
func nativeComputerAssertBoot(t *testing.T, ctx context.Context, svc *settings.Service, db *storage.DB, live *settingsRuntime, opID, effective, desired string, checkpoint int64, blocked, applied bool) {
	t.Helper()
	if svc.Effective().DockerExecution.Memory != effective || svc.Desired().DockerExecution.Memory != desired {
		t.Fatal("wrong Effective/Desired at activation")
	}
	nativeComputerCheckpoint(t, ctx, db, checkpoint)
	op, err := svc.Operation(ctx, opID)
	wantStatus := "interrupted"
	if blocked {
		wantStatus = "unavailable"
	}
	if applied {
		wantStatus = "applied"
	}
	if err != nil || op.Status != wantStatus || op.TargetRevision != 2 || op.Cancelable {
		t.Fatalf("wrong recovered operation: %+v %v want=%s", op, err, wantStatus)
	}
	view, err := svc.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, unit := range view.Units {
		if unit.Unit != "computer_creation" {
			continue
		}
		found = true
		want := "pending"
		if blocked {
			want = "unavailable"
		}
		if desired == effective && !blocked {
			want = "applied"
		}
		if unit.SourceRevision != checkpoint || unit.Status != want {
			t.Fatalf("wrong actual Computer view: %+v want=%s/%d", unit, want, checkpoint)
		}
	}
	if !found {
		t.Fatal("missing Computer unit")
	}
	_, runner := live.Computer()
	if (runner == nil) != blocked {
		t.Fatal("Computer admission does not match recovery")
	}
	if blocked && (live.registry.Current().Shell != nil || live.registry.Current().Code != nil) {
		t.Fatal("unresolved boundary opened execution")
	}
	// Metadata remains available without executing or waking any container.
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	response := &nativeComputerHealthResponse{header: make(http.Header)}
	api.NewRouterWithRuntime(live.registry, "native-test-token", nil, nil).ServeHTTP(response, request)
	if response.status != http.StatusOK {
		t.Fatalf("management health unavailable: %d", response.status)
	}
	if err := db.Read(ctx, func(tx *sql.Tx) error {
		var active int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM settings_operations WHERE worker_active=1").Scan(&active); err != nil {
			return err
		}
		if active != 0 {
			return errors.New("startup scheduled an automatic settings worker")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type nativeComputerHealthResponse struct {
	header http.Header
	status int
}

func (w *nativeComputerHealthResponse) Header() http.Header    { return w.header }
func (w *nativeComputerHealthResponse) WriteHeader(status int) { w.status = status }
func (w *nativeComputerHealthResponse) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(body), nil
}
