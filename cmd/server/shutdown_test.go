package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"
)

type shutdownFixture struct {
	called  chan struct{}
	release chan struct{}
	clean   bool
}

func (f shutdownFixture) Shutdown(ctx context.Context) bool {
	close(f.called)
	select {
	case <-f.release:
		return f.clean
	case <-ctx.Done():
		return false
	}
}
func TestShutdownWaitsForManagedCleanup(t *testing.T) {
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}
	go srv.Serve(listener)
	called := make(chan struct{})
	release := make(chan struct{})
	done := make(chan bool, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		done <- shutdownExecutionHTTP(ctx, srv, shutdownFixture{called: called, release: release, clean: true})
	}()
	<-called
	select {
	case <-done:
		t.Fatal("returned before managed cleanup")
	default:
	}
	close(release)
	if !<-done {
		t.Fatal("clean shutdown failed")
	}
}
func TestShutdownUnresolvedIsNotSuccess(t *testing.T) {
	called := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if shutdownExecutionHTTP(ctx, &http.Server{}, shutdownFixture{called: called, release: make(chan struct{}), clean: false}) {
		t.Fatal("unresolved cleanup reported success")
	}
}

func TestHTTPCanceledBeforeStartDoesNotBind(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called, release := make(chan struct{}), make(chan struct{})
	close(release)
	srv := &http.Server{Addr: listener.Addr().String()}
	clean, err := serveExecutionHTTP(ctx, srv, shutdownFixture{called: called, release: release, clean: true}, time.Second)
	if err != nil || !clean {
		t.Fatalf("canceled startup should clean without binding: clean=%v error=%v", clean, err)
	}
}

func TestStdioCancellationReturnsToOrderedShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered, releaseStdio := make(chan struct{}), make(chan struct{})
	defer close(releaseStdio)
	called, releaseManaged := make(chan struct{}), make(chan struct{})
	finished := make(chan bool, 1)
	go func() {
		clean, err := serveExecutionStdio(ctx, shutdownFixture{called: called, release: releaseManaged, clean: true}, time.Second,
			func(context.Context) error {
				close(entered)
				<-releaseStdio // simulate a handler that cannot return on cancel
				return nil
			})
		finished <- clean && err == nil
	}()
	<-entered
	cancel()
	<-called
	select {
	case <-finished:
		t.Fatal("stdio shutdown skipped managed cleanup")
	default:
	}
	close(releaseManaged)
	select {
	case clean := <-finished:
		if !clean {
			t.Fatal("managed cleanup did not finish using a fresh context")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked stdio prevented main from unwinding")
	}
}

// Publish a durable but unconfirmed denial without waiting for a real tool's
// drain timeout. The MCP closer below supplies the retirement receipt.
type shutdownPendingMCP struct{}

func (shutdownPendingMCP) Inspect() settings.RuntimeState { return settings.RuntimeState{} }

func (shutdownPendingMCP) Apply(_ context.Context, _ settings.Group, _ *config.Config, p settings.Progress) error {
	if err := p.MCPAdmissionIntent("example"); err != nil {
		return err
	}
	if err := p.MCPAdmissionClosed("example"); err != nil {
		return err
	}
	return context.DeadlineExceeded
}

func TestShutdownWritesCapturedMCPCleanupBeforeSettingsAndDatabaseClose(t *testing.T) {
	ctx := t.Context()
	layout, loc := bootstrapLayout(t)
	cfg, err := factorySettings(layout, loc)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Mode = config.ExecModeLocal
	cfg.MCPServers = map[string]config.MCPServerCfg{"example": {Transport: "stdio", Command: "example"}}
	if err := initializeSettings(loc, cfg, false, "shutdown-test-owner", "factory", true); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := settings.New(ctx, db, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	cfg, err = svc.StartupConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Activate(ctx, cfg, shutdownPendingMCP{}); err != nil {
		t.Fatal(err)
	}
	req := settings.Request{BaseRevision: 1, Scope: "mcp", Servers: map[string]*config.MCPServerCfg{"example": nil},
		Apply: true, IdempotencyKey: "shutdown-denial"}
	plan, err := svc.Preview(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = plan.Confirmation
	op, err := svc.Save(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	receipt := settings.MCPCleanup{Name: "example", OperationID: op.ID}
	deadline := time.After(3 * time.Second)
	for {
		pending := svc.PendingMCPCleanups()
		if len(pending) == 1 && pending[0] == receipt {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("denial did not leave the captured receipt pending: %+v", pending)
		case <-time.After(time.Millisecond):
		}
	}
	// A failed write must not consume the receipt, even for a verified close.
	expired, cancel := context.WithCancel(ctx)
	cancel()
	if err := svc.ConfirmMCPCleanup(expired, receipt); err == nil || len(svc.PendingMCPCleanups()) != 1 {
		t.Fatalf("failed write consumed cleanup receipt: %v", err)
	}
	var persistErr error
	closeSettingsRuntime(func() { persistErr = svc.ConfirmMCPCleanup(ctx, receipt) }, svc.Close, nil)
	if persistErr != nil {
		t.Fatalf("receipt could not be persisted during shutdown: %v", persistErr)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = storage.Open(loc.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reopened, err := settings.New(ctx, db, loc)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	stored, err := reopened.Operation(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, unit := range stored.Units {
		if unit.Unit == "mcp:example:admission" && unit.Status == "cleanup_complete" && stored.Status != "applied" {
			return
		}
	}
	t.Fatalf("verified cleanup was not durable or was treated as a full apply: %+v", stored)
}

func TestHTTPStartupFailureStillWaitsForCleanupAndReturnsError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	called := make(chan struct{})
	release := make(chan struct{})
	close(release)
	srv := &http.Server{Addr: listener.Addr().String()}
	clean, err := serveExecutionHTTP(context.Background(), srv, shutdownFixture{called: called, release: release, clean: true}, time.Second)
	if err == nil || !clean {
		t.Fatalf("startup failure lost or cleanup skipped: clean=%v error=%v", clean, err)
	}
	select {
	case <-called:
	default:
		t.Fatal("startup failure did not stop managed admission")
	}
}
