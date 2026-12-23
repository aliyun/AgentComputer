//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"

	"github.com/mark3labs/mcp-go/server"
)

type startupMCPRuntime func(context.Context, settings.Group, *config.Config, settings.Progress) error

func (startupMCPRuntime) Inspect() settings.RuntimeState { return settings.RuntimeState{} }

func (f startupMCPRuntime) Apply(ctx context.Context, g settings.Group, c *config.Config, p settings.Progress) error {
	return f(ctx, g, c, p)
}

func TestStartupReconcilesOnlyExactStdioDenials(t *testing.T) {
	for _, tc := range []struct {
		name, scope                 string
		intentOnly, removed, verify bool
	}{
		{name: "absent group", scope: "local", verify: true},
		{name: "absent after deletion", scope: "local", removed: true, verify: true},
		{name: "present group", scope: "present"},
		{name: "foreign boot", scope: "boot"},
		{name: "foreign PID namespace", scope: "namespace"},
		{name: "no group evidence"},
		{name: "intent interrupted before publication", intentOnly: true, removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var evidence mcpclient.StdioRetirementEvidence
			if tc.scope == "boot" && runtime.GOOS != "linux" {
				// Syntactically valid evidence cannot be used on an unsupported host.
				evidence = mcpclient.StdioRetirementEvidence{BootID: "11111111-2222-4333-8444-555555555555", PIDNamespace: "4026531836:1234", PGID: 123}
			} else if tc.scope != "" {
				evidence = startupMCPGroup(t, tc.scope == "present")
				switch tc.scope {
				case "boot":
					evidence.BootID = differentFirstDigit(evidence.BootID)
				case "namespace":
					// Change the namespace incarnation while keeping the boot and group.
					inode, start, _ := strings.Cut(evidence.PIDNamespace, ":")
					tick, _ := strconv.ParseUint(start, 10, 64)
					evidence.PIDNamespace = inode + ":" + strconv.FormatUint(tick+1, 10)
				}
			}
			ctx := t.Context()
			layout, loc := bootstrapLayout(t)
			cfg, err := factorySettings(layout, loc)
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "started")
			initial := config.MCPServerCfg{Transport: "stdio", Command: "/bin/sh", Args: []string{"-c", `: > "$1"; read x`, "mcp", marker}}
			cfg.Mode = config.ExecModeLocal
			cfg.MCPServers = map[string]config.MCPServerCfg{"example": initial}
			if err := initializeSettings(loc, cfg, false, "mcp-startup-test-owner", "factory", true); err != nil {
				t.Fatal(err)
			}
			open := func() (*settings.Service, *storage.DB, *config.Config) {
				t.Helper()
				db, err := storage.Open(loc.DatabasePath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				svc, err := settings.New(ctx, db, loc)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(svc.Close)
				c, err := svc.StartupConfig(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return svc, db, c
			}
			save := func(svc *settings.Service, req settings.Request) *settings.Operation {
				t.Helper()
				deadline := time.After(5 * time.Second)
				for {
					plan, err := svc.Preview(ctx, req)
					if err != nil {
						t.Fatal(err)
					}
					req.Confirmation = plan.Confirmation
					op, err := svc.Save(ctx, req)
					if err == nil {
						return op
					}
					var typed *settings.Error
					if !errors.As(err, &typed) || typed.Type != "maintenance_busy" {
						t.Fatal(err)
					}
					select {
					case <-deadline:
						t.Fatal(err)
					case <-time.After(5 * time.Millisecond):
					}
				}
			}
			svc, db, c := open()
			interrupted := make(chan struct{})
			if err := svc.Activate(ctx, c, startupMCPRuntime(func(_ context.Context, _ settings.Group, _ *config.Config, p settings.Progress) error {
				defer close(interrupted)
				if err := p.MCPLocalRetirementIntent("example"); err != nil {
					return err
				}
				if !tc.intentOnly {
					if err := p.MCPAdmissionClosed("example"); err != nil {
						return err
					}
				}
				return context.DeadlineExceeded
			})); err != nil {
				t.Fatal(err)
			}
			disabled := false
			target := initial
			target.Enabled = &disabled
			deny := &target
			if tc.removed {
				deny = nil
			}
			denial := save(svc, settings.Request{BaseRevision: 1, Scope: "mcp", Apply: true, IdempotencyKey: "startup-mcp-deny", Servers: map[string]*config.MCPServerCfg{"example": deny}})
			select {
			case <-interrupted:
			case <-time.After(5 * time.Second):
				t.Fatal("denial did not reach its boundary")
			}
			receipt := settings.MCPCleanup{Name: "example", OperationID: denial.ID}
			if evidence.Valid() {
				wrongName := settings.MCPCleanup{Name: "other", OperationID: denial.ID}
				wrongOp := settings.MCPCleanup{Name: "example", OperationID: differentFirstDigit(denial.ID)}
				bad := evidence
				bad.PGID = 1
				if svc.RecordMCPStdioRetirement(ctx, wrongName, evidence) == nil || svc.RecordMCPStdioRetirement(ctx, wrongOp, evidence) == nil ||
					svc.RecordMCPStdioRetirement(ctx, receipt, bad) == nil {
					t.Fatal("recorded evidence for a different denial or invalid group")
				}
				if err := svc.RecordMCPStdioRetirement(ctx, receipt, evidence); err != nil {
					t.Fatal(err)
				}
				if svc.RecordMCPStdioRetirement(ctx, receipt, evidence) == nil {
					t.Fatal("accepted a replacement for immutable evidence")
				}
			}
			// A stale Desired re-enable must not be used as startup authority.
			desired := save(svc, settings.Request{BaseRevision: 2, Scope: "mcp", IdempotencyKey: "startup-mcp-desired", Servers: map[string]*config.MCPServerCfg{"example": &initial}})
			svc.Close()
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			svc, _, c = open()
			manager := mcpclient.NewManager()
			t.Cleanup(manager.Close)
			live := &settingsRuntime{mcp: manager}
			if err := svc.Activate(ctx, c, startupMCPRuntime(func(ctx context.Context, _ settings.Group, cfg *config.Config, p settings.Progress) error {
				return live.applyMCP(ctx, "example", serverDefinition(cfg, "example"), nil, false, p, func(activate func()) {
					if activate != nil {
						activate()
					}
				})
			})); err != nil {
				t.Fatal(err)
			}
			if stored, required := svc.MCPStartupStdioEvidence(receipt); !required || stored.Valid() != evidence.Valid() || evidence.Valid() && stored != evidence {
				t.Fatal("startup lost the exact evidence or the requirement to verify stdio")
			}
			// The live stdio/unknown intent must override even a prior HTTP checkpoint.
			startSettingsMCP(ctx, ctx, c, svc, manager, map[settings.MCPCleanup]bool{receipt: true})
			entry, present := svc.Effective().MCPServers["example"]
			status, _ := manager.RuntimeStatus("example")
			if present == tc.removed || present && entry.IsEnabled() || status.AdmissionOpen || status.Connecting {
				t.Fatalf("startup changed admission: present=%t status=%+v", present, status)
			}
			pending := svc.PendingMCPCleanups()
			op, err := svc.Operation(ctx, denial.ID)
			if err != nil {
				t.Fatal(err)
			}
			complete := slices.ContainsFunc(op.Units, func(u settings.UnitState) bool {
				return u.Unit == "mcp:example:admission" && u.Status == "cleanup_complete"
			})
			if complete != tc.verify || op.Status == "applied" || !tc.verify && !slices.Equal(pending, []settings.MCPCleanup{receipt}) || tc.verify && len(pending) != 0 {
				t.Fatalf("unexpected cleanup: pending=%+v operation=%+v", pending, op)
			}
			if evidence.Valid() {
				body, _ := json.Marshal(op)
				if strings.Contains(string(body), evidence.BootID) || strings.Contains(string(body), evidence.PIDNamespace) {
					t.Fatal("public operation exposed private process evidence")
				}
			}
			if tc.scope == "present" && syscall.Kill(-evidence.PGID, 0) != nil {
				t.Fatal("startup disturbed the original group")
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("startup started the denied command: %v", err)
			}
			plan, err := svc.PreviewSaved(ctx, desired.TargetRevision, "")
			if err != nil {
				t.Fatal(err)
			}
			reopen, err := svc.ApplySaved(ctx, settings.ApplyRequest{Revision: desired.TargetRevision, Confirmation: plan.Confirmation, IdempotencyKey: "startup-mcp-reopen"})
			if err != nil {
				t.Fatal(err)
			}
			want := "pending_cleanup"
			if tc.verify {
				want = "applied"
			}
			wait, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			for {
				op, err := svc.Operation(wait, reopen.ID)
				if err != nil {
					t.Fatalf("waiting for %q: %v", want, err)
				}
				if op.Status == want {
					break
				}
				select {
				case <-wait.Done():
					t.Fatalf("re-enable = %q; want %q", op.Status, want)
				case <-time.After(5 * time.Millisecond):
				}
			}
			status, _ = manager.RuntimeStatus("example")
			if status.AdmissionOpen != tc.verify {
				t.Fatalf("admission after explicit apply = %+v", status)
			}
		})
	}
}

const replacementCrashExit = 73

func TestSettingsMCPReplacementAcrossProcessExit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("durable process scope is Linux-only")
	}
	for _, phase := range []string{"config-before", "config-after", "reconnect-before", "reconnect-after"} {
		t.Run(phase, func(t *testing.T) {
			before := strings.HasSuffix(phase, "before")
			reconnect := strings.HasPrefix(phase, "reconnect")
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			layout, loc := bootstrapLayout(t)
			cfg, err := factorySettings(layout, loc)
			if err != nil {
				t.Fatal(err)
			}
			fixture := t.TempDir()
			oldMarker, newMarker := filepath.Join(fixture, "old"), filepath.Join(fixture, "new")
			cfg.Mode = config.ExecModeLocal
			cfg.MCPServers = map[string]config.MCPServerCfg{"example": {
				Transport: "stdio", Command: os.Args[0], Args: []string{"-test.run=^TestSettingsMCPReplacementServer$"},
				Env: map[string]string{"AGENT_COMPUTER_TEST_MCP_STARTS": oldMarker},
			}}
			if err := initializeSettings(loc, cfg, false, "mcp-replacement-test-owner", "factory", true); err != nil {
				t.Fatal(err)
			}
			location, _ := json.Marshal(loc)
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSettingsMCPReplacementCrashWorker$")
			cmd.Env = append(os.Environ(), "AGENT_COMPUTER_TEST_MCP_CRASH="+phase, "AGENT_COMPUTER_TEST_MCP_FIXTURE="+fixture, "AGENT_COMPUTER_TEST_MCP_LOCATION="+string(location))
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			defer func() {
				if !waited {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			var pgid int
			if before {
				waitMCPFixture(t, ctx, func() bool {
					_, err := os.Stat(filepath.Join(fixture, "intent"))
					return err == nil
				})
				pids, err := os.ReadFile(oldMarker)
				if err != nil {
					t.Fatal(err)
				}
				pgid, err = strconv.Atoi(strings.TrimSpace(string(pids)))
				if err != nil || pgid <= 1 {
					t.Fatalf("invalid fixture group %q: %v", pids, err)
				}
				member := exec.CommandContext(ctx, "/bin/sh", "-c", "read x; exit 0")
				member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
				input, err := member.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := member.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = input.Close(); _ = member.Wait() }()
				if err := os.WriteFile(filepath.Join(fixture, "exit"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			err = cmd.Wait()
			waited = true
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != replacementCrashExit {
				t.Fatalf("did not exit at injected point: %v\n%s", err, output.String())
			}
			launches := func(path string) int {
				body, err := os.ReadFile(path)
				if errors.Is(err, os.ErrNotExist) {
					return 0
				}
				if err != nil {
					t.Fatal(err)
				}
				return len(strings.Fields(string(body)))
			}
			if launches(oldMarker) != 1 || launches(newMarker) != 0 {
				t.Fatal("a new session started ahead of the durable result")
			}
			svc, baseline := openMCPReplacementFixture(t, ctx, loc)
			entry := baseline.MCPServers["example"]
			if entry.IsEnabled() == before || entry.Env["AGENT_COMPUTER_TEST_MCP_STARTS"] != oldMarker {
				t.Fatalf("startup used the wrong admission or definition: %+v", entry)
			}
			manager := mcpclient.NewManager()
			defer manager.Close()
			if err := svc.Activate(ctx, baseline, startupMCPRuntime(nil)); err != nil {
				t.Fatal(err)
			}
			startSettingsMCP(ctx, ctx, baseline, svc, manager, nil)
			view, err := svc.View(ctx)
			wantStatus := "interrupted"
			if before && !reconnect {
				wantStatus = "unavailable"
			}
			if err != nil || view.Operation == nil || view.Operation.Status != wantStatus || view.Operation.Cancelable {
				t.Fatalf("incorrect recovery operation: %+v %v", view.Operation, err)
			}
			if before {
				status, ok := manager.RuntimeStatus("example")
				if !ok || status.AdmissionOpen || status.Connecting || !status.Reclaimed || syscall.Kill(-pgid, 0) != nil || launches(oldMarker) != 1 {
					t.Fatalf("startup replayed or touched an unverified local process: %+v", status)
				}
			} else {
				waitMCPFixture(t, ctx, func() bool { return launches(oldMarker) == 2 })
			}
			if launches(newMarker) != 0 {
				t.Fatal("startup applied the interrupted target")
			}
		})
	}
}

func TestSettingsMCPReplacementCrashWorker(t *testing.T) {
	phase := os.Getenv("AGENT_COMPUTER_TEST_MCP_CRASH")
	if phase == "" {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 17*time.Second)
	defer cancel()
	fixture := os.Getenv("AGENT_COMPUTER_TEST_MCP_FIXTURE")
	var loc settings.Location
	if err := json.Unmarshal([]byte(os.Getenv("AGENT_COMPUTER_TEST_MCP_LOCATION")), &loc); err != nil {
		t.Fatal(err)
	}
	svc, cfg := openMCPReplacementFixture(t, ctx, loc)
	manager := mcpclient.NewManager()
	defer manager.Close()
	live := &settingsRuntime{mcp: manager, busy: inflight.New(), cfg: cfg}
	crash := func() {
		if strings.HasSuffix(phase, "before") {
			if err := os.WriteFile(filepath.Join(fixture, "intent"), nil, 0600); err != nil {
				t.Error(err)
				return
			}
			waitMCPFixture(t, ctx, func() bool {
				_, err := os.Stat(filepath.Join(fixture, "exit"))
				return err == nil
			})
		}
		os.Exit(replacementCrashExit)
	}
	rt := startupMCPRuntime(func(ctx context.Context, _ settings.Group, cfg *config.Config, p settings.Progress) error {
		if err := live.applyMCP(ctx, "example", serverDefinition(cfg, "example"), nil, false, func(status string, irreversible bool) error {
			err := p(status, irreversible)
			if err == nil && irreversible && phase == "config-before" {
				crash()
			}
			return err
		}, func(activate func()) {
			if activate != nil && phase == "config-after" {
				crash()
			}
		}); err != nil {
			t.Error(err)
			return err
		}
		return errors.New("did not reach config fault injection")
	})
	if err := svc.Activate(ctx, cfg, rt); err != nil {
		t.Fatal(err)
	}
	startSettingsMCP(ctx, ctx, cfg, svc, manager, nil)
	waitMCPFixture(t, ctx, func() bool {
		status, _ := manager.RuntimeStatus("example")
		return status.State == mcpclient.StateConnected
	})
	if strings.HasPrefix(phase, "reconnect") {
		hooks := live.mcpReconnectHooks(ctx)
		original := hooks.Reconnect
		hooks.Reconnect = func(ctx context.Context, name string, g uint64, n int, record func(mcpclient.RetirementEvidence) error) (func(), error) {
			activate, err := original(ctx, name, g, n, func(e mcpclient.RetirementEvidence) error {
				err := record(e)
				if err == nil && phase == "reconnect-before" {
					crash()
				}
				return err
			})
			if err == nil && activate != nil && phase == "reconnect-after" {
				crash()
			}
			if err != nil {
				t.Error(err)
			}
			return nil, errors.New("did not reach reconnect fault injection")
		}
		svc.SetMCPReconnectHooks(hooks)
		target := settings.MCPReconnectTarget{BaseRevision: 1, Server: "example"}
		plan, err := svc.PreviewMCPReconnect(target)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ReconnectMCP(ctx, settings.MCPReconnectRequest{MCPReconnectTarget: target, IdempotencyKey: "reconnect-fault-worker", Confirmation: plan.Confirmation}); err != nil {
			t.Fatal(err)
		}
	} else {
		entry := cfg.MCPServers["example"]
		entry.Env = map[string]string{"AGENT_COMPUTER_TEST_MCP_STARTS": filepath.Join(fixture, "new")}
		req := settings.Request{BaseRevision: 1, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": &entry}, Apply: true, IdempotencyKey: "config-fault-worker"}
		plan, err := svc.Preview(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		req.Confirmation = plan.Confirmation
		if _, err := svc.Save(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	<-ctx.Done()
	t.Fatal("worker did not reach its injected exit")
}

func TestSettingsMCPReplacementServer(t *testing.T) {
	path := os.Getenv("AGENT_COMPUTER_TEST_MCP_STARTS")
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintln(file, os.Getpid())
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	if err := server.ServeStdio(server.NewMCPServer("replacement-test", "1", server.WithToolCapabilities(true))); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func openMCPReplacementFixture(t *testing.T, ctx context.Context, loc settings.Location) (*settings.Service, *config.Config) {
	t.Helper()
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc, err := settings.New(ctx, db, loc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	if err := svc.ResolveStartupMCPReplacements(ctx); err != nil {
		t.Fatal(err)
	}
	cfg, err := svc.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return svc, cfg
}

func waitMCPFixture(t *testing.T, ctx context.Context, ready func() bool) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatal("timed out waiting for MCP fixture")
		case <-ticker.C:
		}
	}
}

func differentFirstDigit(s string) string {
	if s[0] == 'a' {
		return "b" + s[1:]
	}
	return "a" + s[1:]
}

// Model an exact persisted Linux group with a real child. The test controls its
// lifetime with stdin; startup itself may only probe it.
func startupMCPGroup(t *testing.T, present bool) mcpclient.StdioRetirementEvidence {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("durable process scope is Linux-only")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		t.Fatal(err)
	}
	initStat, err := os.ReadFile("/proc/1/stat")
	if err != nil {
		t.Fatal(err)
	}
	initTick := strings.Fields(string(initStat)[strings.LastIndexByte(string(initStat), ')')+1:])[19]
	launch := func(join int) (int, func()) {
		cmd := exec.Command("/bin/sh", "-c", "read x; exit 0")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: join}
		input, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd.Process.Pid, sync.OnceFunc(func() {
			_ = input.Close()
			if err := cmd.Wait(); err != nil {
				t.Errorf("test group was disturbed: %v", err)
			}
		})
	}
	pgid, stopLeader := launch(0)
	t.Cleanup(stopLeader)
	if present {
		// A group can outlive its leader. A PID-only probe would miss it.
		_, stopMember := launch(pgid)
		t.Cleanup(stopMember)
	}
	stopLeader()
	return mcpclient.StdioRetirementEvidence{
		BootID:       strings.TrimSpace(string(boot)),
		PIDNamespace: strings.TrimSuffix(strings.TrimPrefix(ns, "pid:["), "]") + ":" + initTick,
		PGID:         pgid,
	}
}
