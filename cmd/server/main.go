package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"agentcomputer/internal/admin"
	"agentcomputer/internal/api"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
	"agentcomputer/internal/docker/execsupervisor"
	"agentcomputer/internal/docker/reclaim"
	managedexecution "agentcomputer/internal/execution"
	"agentcomputer/internal/executor"
	"agentcomputer/internal/hoststats"
	"agentcomputer/internal/inflight"
	"agentcomputer/internal/mcpclient"
	"agentcomputer/internal/mcpserver"
	"agentcomputer/internal/runtimeview"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/settings"
	"agentcomputer/internal/storage"
	"agentcomputer/internal/version"
	"agentcomputer/web"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/mark3labs/mcp-go/server"
)

func main() {
	exitCode := 0
	defer func() {
		if exitCode != 0 {
			os.Exit(exitCode)
		}
	}()
	// Internal re-exec entry point: no configuration, credentials or server
	// initialization belongs inside a container's per-request supervisor.
	if len(os.Args) == 2 && os.Args[1] == execsupervisor.Argument {
		os.Exit(execsupervisor.Main())
	}
	if len(os.Args) > 1 && os.Args[1] == reclaim.Argument {
		os.Exit(reclaim.Main(os.Args[2:]))
	}
	var (
		loc                                                                      settings.Location
		showVersion, showHelp, initStorage, recoverStorage, legacyWithoutStorage bool
		backupStorage, migrateSettings, installationRoot                         string
		managedRestart                                                           bool
	)

	flag.StringVar(&loc.DatabasePath, "database-path", "/var/lib/agentcomputer/data/agentcomputer.db", "Locate the existing shared database")
	flag.StringVar(&loc.KeyPath, "secrets-key-path", "/etc/agentcomputer/secrets.key", "Locate the existing Secrets master key")
	flag.StringVar(&migrateSettings, "migrate-settings", "", "Import the actual legacy JSON configuration offline, then exit")
	flag.BoolVar(&legacyWithoutStorage, "legacy-without-storage", false, "Confirm the old instance never had Secrets storage; requires --migrate-settings")
	flag.StringVar(&installationRoot, "installation-root", "", "Use an isolated installation layout for initialization and factory defaults")
	flag.BoolVar(&managedRestart, "managed-restart", false, "Allow admin restarts only under a supervisor configured to restart after a clean exit")
	flag.BoolVar(&showVersion, "v", false, "Print version information")
	flag.BoolVar(&showHelp, "help", false, "Show help information")
	flag.BoolVar(&initStorage, "init-storage", false, "Initialize storage for an explicitly confirmed new installation, then exit")
	flag.BoolVar(&recoverStorage, "recover-storage-init", false, "Resume a confirmed interrupted first initialization using its existing key, then exit")
	flag.StringVar(&backupStorage, "backup-storage", "", "Checkpoint and back up storage to a new file while the service is stopped, then exit")

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Agent Computer - An execution service based on MCP protocol\n\n")
		fmt.Fprintf(os.Stderr, "Usage: %s [options]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Options:\n")
		flag.PrintDefaults()
	}

	flag.Parse()

	if showHelp {
		flag.Usage()
		os.Exit(0)
	}

	if showVersion {
		fmt.Printf("Agent Computer version %s\n", version.Version)
		os.Exit(0)
	}

	if flag.NArg() != 0 {
		log.Fatal("unexpected positional arguments")
	}
	layout, err := installationLayout(installationRoot)
	if err != nil {
		log.Fatal(err)
	}
	if installationRoot != "" {
		set := map[string]bool{}
		flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
		if !set["database-path"] {
			loc.DatabasePath = filepath.Join(layout.StateDir, "data", "agentcomputer.db")
		}
		if !set["secrets-key-path"] {
			loc.KeyPath = filepath.Join(layout.ConfigDir, "secrets.key")
		}
	}
	if err := (config.StartupLocation{DatabasePath: loc.DatabasePath, SecretsKeyPath: loc.KeyPath}).Validate(); err != nil {
		log.Fatal("invalid startup database or Secrets key location")
	}
	maintenance := 0
	for _, selected := range []bool{initStorage, recoverStorage, backupStorage != "", migrateSettings != ""} {
		if selected {
			maintenance++
		}
	}
	if maintenance > 1 || (legacyWithoutStorage && migrateSettings == "") {
		log.Fatal("select one storage maintenance command; --legacy-without-storage requires --migrate-settings")
	}
	ctx := context.Background()
	if initStorage || recoverStorage {
		if err := initFactorySettings(layout, loc, recoverStorage); err != nil {
			log.Fatal("storage initialization failed; preserve existing files and verify installation or restore matching backups")
		}
		fmt.Println("Storage initialized and validated.")
		return
	}
	if backupStorage != "" {
		if err := secrets.BackupOffline(ctx, loc.DatabasePath, loc.KeyPath, backupStorage); err != nil {
			log.Fatal("storage backup failed; stop the service and preserve existing database and WAL files")
		}
		fmt.Println("Storage backup completed. Protect and back up the master key separately.")
		return
	}
	if migrateSettings != "" {
		if err := migrateLegacySettings(ctx, migrateSettings, loc, legacyWithoutStorage); err != nil {
			log.Fatalf("Settings migration failed: %v", err)
		}
		fmt.Println("Settings imported and validated.")
		return
	}

	if err := initializeFirstBootIfPending(layout, loc); err != nil {
		log.Fatal(err)
	}
	database, err := storage.Open(loc.DatabasePath)
	if err != nil {
		log.Fatal("storage unavailable; initialize only a confirmed new installation or restore matching backups")
	}
	defer database.Close()
	if validateInitializationMarker(database) != nil {
		log.Fatal("shared storage initialization identity could not be verified; preserve existing files")
	}
	secretService, err := secrets.New(database, loc.KeyPath)
	if err != nil {
		log.Fatal("secrets storage validation failed; preserve existing files and restore matching backups")
	}
	settingsService, err := settings.New(ctx, database, loc)
	if err != nil {
		log.Fatal(settingsStartupError(err))
	}
	var closeMCP, closeLive, closeLogs func()
	defer func() {
		closeSettingsRuntime(closeMCP, settingsService.Close, closeLive)
		if closeLogs != nil {
			closeLogs()
		}
	}()
	processSignals, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	signalContext, stopService := context.WithCancel(processSignals)
	defer stopService()
	var cfg *config.Config
	err = settingsService.ResolveStartupMCPReplacements(ctx)
	if err == nil {
		cfg, err = settingsService.StartupConfig(ctx)
	}
	computerBlocked := new(atomic.Bool)
	if err == nil {
		var blocked bool
		cfg, blocked, err = reconcileSettingsComputer(ctx, settingsService, cfg)
		computerBlocked.Store(blocked)
		if blocked {
			log.Print("Computer recovery could not be verified; Computer admissions are closed.")
		}
	}
	tryRecovery := func(reason string) {
		log.Print(reason)
		if err := settingsService.RecordRestartBootFailure(ctx); err != nil {
			log.Print("could not record the failed replacement boot")
			exitCode = 1
			return
		}
		baseline, baselineErr := settingsService.BaselineConfig(ctx)
		if baselineErr == nil {
			log.Print("opening authenticated management recovery on the previous listener")
			if serveErr := serveSettingsRecovery(signalContext, stopService, managedRestart, baseline, layout, loc, settingsService, secretService); serveErr == nil {
				return
			}
		}
		log.Print("no safe management recovery listener is available; offline maintenance is required")
		exitCode = 1
	}
	if err != nil {
		tryRecovery(settingsStartupError(err))
		return
	}
	cfg.Auth.Token, err = config.ReadToken(cfg.Auth.TokenPath)
	if err != nil {
		tryRecovery("The startup authentication token is missing or unsafe.")
		return
	}

	var listener net.Listener
	if cfg.Transport == "http" {
		listener, err = net.Listen("tcp", cfg.ListenAddr())
		if err != nil {
			tryRecovery("The authorized HTTP listener could not be opened.")
			return
		}
		defer listener.Close()
	}
	var auditRecorder *audit.Recorder
	auditRecorder, closeLogs, err = startSettingsLogs(cfg)
	if err != nil {
		if listener != nil {
			_ = listener.Close()
		}
		tryRecovery("The authorized service or audit log could not be opened.")
		return
	}

	execution := &executionRuntime{}
	allowLegacyExecution := !cfg.IsDockerMode() || !computerBlocked.Load()
	if allowLegacyExecution {
		execution, err = initializeSettingsExecution(ctx, settingsService.ComputerOwner(), cfg)
	}
	if err != nil {
		if listener != nil {
			_ = listener.Close()
		}
		closeLogs()
		closeLogs = nil
		log.Printf("execution initialization failed without lowering isolation: %v", err)
		tryRecovery("The authorized execution prerequisites could not be established.")
		return
	}
	runner, restrictedRunner := execution.runner, execution.restricted
	cfgStore := config.NewStore(cfg)

	log.Printf("transport=%s execution_mode=%s", cfg.Transport, cfg.Mode)
	if cfg.IsDockerMode() {
		log.Printf("docker computer_image=%s network=%s",
			cfg.DockerExecution.Image,
			cfg.DockerExecution.Network,
		)
	}
	if cfg.IsLocalRestrictedMode() {
		log.Printf("restricted confine=%s network=%s readonly=%v writable=%v",
			cfg.RestrictedExecution.BinaryPath,
			cfg.RestrictedExecution.Network,
			cfg.RestrictedExecution.ReadonlyPaths,
			cfg.RestrictedExecution.WritablePaths,
		)
	}

	var shellExec *executor.ShellExecutor
	var codeExec *executor.CodeExecutor
	if allowLegacyExecution {
		shellExec, err = executor.NewShellExecutor(cfg, runner, restrictedRunner)
		if err != nil {
			log.Fatalf("failed to create shell executor: %v", err)
		}
		codeExec, err = executor.NewCodeExecutor(cfg, runner, restrictedRunner)
		if err != nil {
			log.Fatalf("failed to create code executor: %v", err)
		}
		shellExec.SetSecretsResolver(secretService)
		codeExec.SetSecretsResolver(secretService)
		if computer, ok := runner.(*docker.DockerRunner); ok && computer != nil {
			computer.RefreshRunningLanguageInventory(signalContext)
		}
	}

	// Connections start after the aggregating server exists.
	mcpManager := mcpclient.NewManager()
	closeMCP = mcpManager.Close
	if err := bindComputerMCP(cfg, runner, mcpManager, computerBlocked); err != nil {
		if runner != nil {
			_ = runner.Shutdown(context.Background())
		}
		log.Fatalf("failed to bind computer MCP: %v", err)
	}

	busy := inflight.New()
	managedExec := managedexecution.NewDispatcher(signalContext, cfg, busy)
	defer managedExec.Close()
	fsOps, err := mcpserver.NewFilesystemOps(cfg)
	if err != nil {
		log.Fatalf("failed to initialize filesystem operations: %v", err)
	}
	spec := runtimeview.Spec{
		Mode: cfg.Mode, Shell: shellExec, Code: codeExec, Filesystem: fsOps,
		DisabledTools: cfg.DisabledTools,
	}
	registry := runtimeview.NewRegistry(spec)
	live := &settingsRuntime{
		cfg: cfg, spec: spec, runner: runner, restricted: restrictedRunner,
		owner: settingsService.ComputerOwner(), registry: registry, mcp: mcpManager,
		managed: managedExec, busy: busy, secrets: secretService,
		computerBlocked: computerBlocked,
	}
	closeLive = live.Close
	mcpSrv := mcpserver.NewServerWithRuntime(registry, cfg.Auth.Token, auditRecorder, busy)
	mcpserver.RegisterSecretsTool(mcpSrv, secretService)
	mcpManager.RegisterToolsToServer(mcpSrv)

	// Read the last effective connection's transport before activation writes any
	// checkpoints. The deny overlay omits deleted names; Desired could instead
	// describe a different (not yet applied) transport. Do not load credentials.
	priorHTTP := make(map[settings.MCPCleanup]bool)
	if err := database.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT json_extract(c.config_json, '$.name'), b.operation_id
			FROM settings_resource_boundaries b
			JOIN settings_checkpoints c ON c.unit_key = substr(b.resource_key, 1, length(b.resource_key) - length(':admission')) || ':connection'
			WHERE b.kind IN ('removed', 'disabled', 'inapplicable')
				AND json_type(c.config_json, '$.deleted') = 'false'
				AND json_extract(c.config_json, '$.definition.transport') = 'streamable-http'`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var receipt settings.MCPCleanup
			if err := rows.Scan(&receipt.Name, &receipt.OperationID); err != nil {
				return err
			}
			priorHTTP[receipt] = true
		}
		return rows.Err()
	}); err != nil {
		priorHTTP = nil
		log.Print("Could not verify previous MCP transports; startup cleanup will remain pending.")
	}
	if err := settingsService.Activate(ctx, cfg, live); err != nil {
		log.Print(settingsStartupError(err))
		exitCode = 1
		return
	}
	startSettingsMCP(ctx, signalContext, cfg, settingsService, mcpManager, priorHTTP)
	if computer, ok := runner.(*docker.DockerRunner); cfg.IsDockerMode() && !computerBlocked.Load() && ok && computer != nil {
		startComputerWarmup(signalContext, registry, computer.WarmComputer)
	}

	cleanupTimeout := managedexecution.CleanupSeconds * time.Second
	var clean bool
	var serveErr error
	switch cfg.Transport {
	case "stdio":
		stdio := server.NewStdioServer(mcpSrv)
		clean, serveErr = serveExecutionStdio(signalContext, managedExec, cleanupTimeout, func(ctx context.Context) error {
			return stdio.Listen(ctx, os.Stdin, os.Stdout)
		})
	case "http":
		r := chi.NewRouter()
		r.Use(wireManagedSettingsRestart(managedRestart, signalContext, stopService, settingsService, listener, busy, live.drainComputerBackground))
		r.Use(api.SecretsNoStore)
		r.Use(audit.HTTPContextMiddleware)
		r.Use(chimw.RequestLogger(secretsAccessLog{&chimw.DefaultLogFormatter{
			Logger: log.New(os.Stdout, "", log.LstdFlags),
		}}))
		r.Use(chimw.Recoverer)
		r.Use(auditUnknownHTTPMethod(auditRecorder))

		// MCP endpoint (context func attributes tool calls to caller IP for auditing)
		mcpHTTPServer := server.NewStreamableHTTPServer(mcpSrv,
			server.WithHTTPContextFunc(mcpserver.HTTPContextFunc),
		)
		r.Handle("/mcp", mcpHTTPServer)
		r.Handle("/mcp/", mcpHTTPServer)

		// REST API
		apiRouter := api.NewRouterWithRuntime(registry, cfg.Auth.Token, busy, auditRecorder, secretService)
		r.Mount("/api/v1", apiRouter)
		r.Mount("/api/v2", api.NewExecutionRouter(managedExec, cfg.Auth.Token, busy, auditRecorder))

		// Admin console
		sessionMgr := admin.NewSessionManager(cfg.Auth.Token, 24*time.Hour)

		// Queried on every render rather than snapshotted here, so the admin
		// console reflects the live tool set once external MCP servers can
		// connect and disconnect at runtime.
		toolsProvider := func() []admin.ToolInfo {
			return runtimeToolInfos(mcpSrv, mcpManager, registry.Current().ToolDisabled)
		}

		hostSampler := hoststats.NewSampler(signalContext)
		defer hostSampler.Close()
		adminHandler := admin.NewAdminHandler(cfgStore, runner, toolsProvider)
		adminHandler.SetHostStatsProvider(hostSampler.Snapshot)
		adminHandler.SetRuntimeConfig(cfg)
		adminHandler.SetComputerProvider(live.Computer)
		adminHandler.SetExecutionDiagnostics(newSettingsDiagnostics(live))
		adminHandler.SetSecrets(secretService)
		adminHandler.SetInFlightGate(busy)
		adminHandler.SetSettings(settingsService, func(scope string) (map[string]json.RawMessage, error) {
			return settingsDefaults(layout, loc, settingsService.Effective(), scope)
		})
		settingsService.SetMCPReconnectHooks(live.mcpReconnectHooks(signalContext))
		adminHandler.SetMCPServers(func() []admin.MCPServerInfo { return collectMCPServerInfos(mcpManager) })

		// web/embed.go anchors on web/console so that the Go toolchain builds
		// without Node. fs.Sub therefore succeeds even when no bundle was built;
		// NewConsoleHandler is what reports that case.
		consoleFS, err := fs.Sub(web.ConsoleFS, "console/dist")
		if err != nil {
			log.Fatalf("failed to load admin console: %v", err)
		}

		admin.RegisterRoutes(r, sessionMgr, cfg.Auth.Token, adminHandler, consoleFS, auditRecorder)

		// Documentation site, public: it explains how to obtain a token, so
		// requiring one would be circular. Registered on the root router, which
		// carries no session middleware.
		docsFS, err := fs.Sub(web.DocsFS, "docsite/dist")
		if err != nil {
			log.Fatalf("failed to load docs: %v", err)
		}
		// A plain `go build` does not run `make docs`, so the site may be missing.
		if _, err := fs.Stat(docsFS, "index.html"); err != nil {
			log.Printf("documentation site not built, /docs/ will return 404 (run 'make docs')")
		}
		// chi does not match a bare /docs against /docs/*, same as /mcp above.
		r.Handle("/docs", http.RedirectHandler("/docs/", http.StatusMovedPermanently))
		r.Handle("/docs/*", http.StripPrefix("/docs/", http.FileServer(http.FS(docsFS))))

		// The root would otherwise answer a bare 404, which reads as a broken
		// service. Found rather than MovedPermanently: browsers cache a 301
		// indefinitely, so this could not be taken back if the root ever gains a
		// page of its own. Only the exact root matches; a mistyped path still 404s.
		r.Handle("/", http.RedirectHandler("/admin/", http.StatusFound))

		httpSrv := &http.Server{Addr: cfg.ListenAddr(), Handler: r}
		log.Printf("starting HTTP server on %s", cfg.ListenAddr())
		clean, serveErr = serveBoundExecutionHTTP(signalContext, httpSrv, listener, managedExec, cleanupTimeout)
	case "sse":
		httpSrv := &http.Server{
			Addr: cfg.ListenAddr(), Handler: server.NewSSEServer(mcpSrv),
			BaseContext: func(net.Listener) context.Context { return signalContext },
		}
		log.Printf("starting SSE server on %s", cfg.ListenAddr())
		clean, serveErr = serveExecutionHTTP(signalContext, httpSrv, managedExec, cleanupTimeout)
	default:
		log.Printf("unknown transport %q; supported: stdio, http, sse", cfg.Transport)
		exitCode = 1
		return
	}
	if !clean {
		log.Println("managed cleanup unresolved; ownership journal retained")
	}
	if serveErr != nil {
		log.Printf("%s server failed: %v", cfg.Transport, serveErr)
		exitCode = 1
	}
}

func startComputerWarmup(parent context.Context, registry *runtimeview.Registry, warm func(context.Context) (bool, error)) {
	ctx, cancel := context.WithTimeout(parent, docker.ComputerImagePullTimeout+3*time.Minute)
	registry.OnChange(func() {
		if ctx.Err() == nil && registry.Current().Draining(runtimeview.ScopeExecution) {
			cancel()
		}
	})
	go func() {
		defer cancel()
		view, release, err := registry.Acquire(func(view runtimeview.Snapshot) runtimeview.Scope {
			if view.Mode == config.ExecModeDocker {
				return runtimeview.ScopeExecution
			}
			return ""
		})
		if err != nil {
			return
		}
		defer release()
		if view.Mode != config.ExecModeDocker || ctx.Err() != nil {
			return
		}
		created, err := warm(ctx)
		if err != nil {
			if ctx.Err() != context.Canceled {
				log.Printf("[pool] event=warmup status=failed error=%q", err)
			}
		} else if created {
			log.Print("[pool] event=warmup status=ready")
		}
	}()
}

// startSettingsMCP runs before the server accepts requests, with the startup
// deny overlay already installed in cfg. It must never replay retirement.
func startSettingsMCP(ctx, runCtx context.Context, cfg *config.Config, service *settings.Service, manager *mcpclient.MCPClientManager, priorHTTP map[settings.MCPCleanup]bool) {
	confirm := func(ctx context.Context, receipt settings.MCPCleanup) {
		if err := service.ConfirmMCPCleanup(ctx, receipt); err != nil {
			log.Printf("Could not record verified MCP cleanup for %q: %v", receipt.Name, err)
		}
	}
	manager.StartWithCleanupJournal(runCtx, cfg.MCPServers, cfg.Mode, func(name string) mcpclient.CleanupJournal {
		// Bind both journal writes to this generation's operation token while
		// the manager still holds the service gate, not when retirement runs.
		for _, receipt := range service.PendingMCPCleanups() {
			if receipt.Name == name {
				return mcpclient.CleanupJournal{
					RecordStdio: func(ctx context.Context, evidence mcpclient.StdioRetirementEvidence) error {
						return service.RecordMCPStdioRetirement(ctx, receipt, evidence)
					},
					ConfirmDeferred: func(ctx context.Context, _ mcpclient.RuntimeStatus) { confirm(ctx, receipt) },
				}
			}
		}
		return mcpclient.CleanupJournal{}
	})
	for _, receipt := range service.PendingMCPCleanups() {
		evidence, needsStdioProof := service.MCPStartupStdioEvidence(receipt)
		var verified bool
		if needsStdioProof {
			verified = manager.StartupStdioCleanupVerified(receipt.Name, evidence)
		} else if priorHTTP[receipt] {
			verified = manager.StartupCleanupVerified(receipt.Name, "streamable-http")
		}
		if verified {
			confirm(ctx, receipt)
		} else {
			log.Printf("MCP cleanup for %q remains pending: prior transport retirement could not be verified.", receipt.Name)
		}
	}
}

func serveSettingsRecovery(ctx context.Context, stopService context.CancelFunc, managedRestart bool, cfg *config.Config, layout config.InstallationContext, loc settings.Location, service *settings.Service, secretService *secrets.Service) error {
	if cfg.Transport != "http" {
		return fmt.Errorf("no HTTP management baseline")
	}
	token, err := config.ReadToken(cfg.Auth.TokenPath)
	if err != nil {
		return err
	}
	cfg.Auth.Token = token
	listener, err := net.Listen("tcp", cfg.ListenAddr())
	if err != nil {
		return err
	}
	defer listener.Close()
	auditRecorder, closeLogs, err := startSettingsLogs(cfg)
	if err != nil {
		return err
	}
	defer closeLogs()
	consoleFS, err := fs.Sub(web.ConsoleFS, "console/dist")
	if err != nil {
		return err
	}
	modeRuntime := &settingsRuntime{cfg: cfg, registry: runtimeview.NewRegistry(runtimeview.Spec{Mode: cfg.Mode})}
	service.ActivateRecovery(cfg, modeRuntime)
	busy := inflight.New()
	hostSampler := hoststats.NewSampler(ctx)
	defer hostSampler.Close()
	handler := admin.NewAdminHandler(config.NewStore(cfg), nil, nil)
	handler.SetHostStatsProvider(hostSampler.Snapshot)
	handler.SetSecrets(secretService)
	handler.SetInFlightGate(busy)
	handler.SetExecutionDiagnostics(newSettingsDiagnostics(modeRuntime))
	handler.SetSettings(service, func(scope string) (map[string]json.RawMessage, error) {
		return settingsDefaults(layout, loc, service.Effective(), scope)
	})
	r := chi.NewRouter()
	r.Use(wireManagedSettingsRestart(managedRestart, ctx, stopService, service, listener, busy, nil))
	r.Use(audit.HTTPContextMiddleware)
	r.Handle("/", http.RedirectHandler("/admin/", http.StatusFound))
	admin.RegisterRoutes(r, admin.NewSessionManager(token, 24*time.Hour), token, handler, consoleFS, auditRecorder)
	srv := &http.Server{Handler: r}
	shutdownDone := make(chan struct{})
	stopShutdown := context.AfterFunc(ctx, func() {
		defer close(shutdownDone)
		stop, cancel := context.WithTimeout(context.Background(), settingsDrainTimeout)
		defer cancel()
		_ = srv.Shutdown(stop)
	})
	err = srv.Serve(listener)
	if !stopShutdown() {
		<-shutdownDone
	}
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

type secretsAccessLog struct{ chimw.LogFormatter }

func (l secretsAccessLog) NewLogEntry(r *http.Request) chimw.LogEntry {
	for _, prefix := range []string{"/api/v1/secrets", "/admin/api/secrets"} {
		if policy, ok := audit.SecretsHTTPPolicy(r.URL.Path, r.Method, prefix); ok {
			request := *r
			request.RequestURI = policy.Route
			return l.LogFormatter.NewLogEntry(&request)
		}
	}
	return l.LogFormatter.NewLogEntry(r)
}

func auditUnknownHTTPMethod(recorder *audit.Recorder) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// chi rejects nonstandard methods before entering any mounted router.
			switch r.Method {
			case http.MethodConnect, http.MethodDelete, http.MethodGet, http.MethodHead,
				http.MethodOptions, http.MethodPatch, http.MethodPost, http.MethodPut, http.MethodTrace:
				next.ServeHTTP(w, r)
				return
			}
			var source, route string
			switch {
			case r.URL.Path == "/api/v1" || strings.HasPrefix(r.URL.Path, "/api/v1/"):
				source, route = "rest", "/api/v1/*"
			case r.URL.Path == "/api/v2" || strings.HasPrefix(r.URL.Path, "/api/v2/"):
				source, route = "rest", "/api/v2/*"
			case r.URL.Path == "/admin/api" || strings.HasPrefix(r.URL.Path, "/admin/api/"):
				source, route = "admin", "/admin/api/*"
			default:
				next.ServeHTTP(w, r)
				return
			}
			audit.HTTP(recorder, source, func(*http.Request) audit.HTTPPolicy {
				return audit.HTTPPolicy{Action: "http.request_rejected", Route: route}
			})(next).ServeHTTP(w, r)
		})
	}
}

var createDockerRunner = func(ctx context.Context, cfg docker.PoolConfig) (docker.ContainerRunner, error) {
	return docker.NewDockerRunner(ctx, cfg)
}

func initializeOwnedDocker(ctx context.Context, owner string, cfg *config.Config) (docker.ContainerRunner, error) {
	poolCfg, err := ownedDockerPoolConfig(owner, cfg)
	if err != nil {
		return nil, err
	}
	runner, err := createDockerRunner(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	log.Printf("[pool] instance=%s role=computer-v1 name=%s", poolCfg.Owner, poolCfg.ContainerName)
	return runner, nil
}

type computerRunner interface {
	AcquireComputer(context.Context) (string, func(), error)
	ComputerRunning() bool
	SetBeforeFreeze(func(context.Context) error)
	SetFreezeRollback(func(context.Context) error)
	SetAfterDestroy(func(context.Context) error)
}

type computerLifecycle struct {
	runner  computerRunner
	blocked *atomic.Bool
}

func (c computerLifecycle) Acquire(ctx context.Context) (string, func(), error) {
	if c.runner == nil || c.blocked != nil && c.blocked.Load() {
		return "", nil, settings.ErrRuntimeUnavailable
	}
	return c.runner.AcquireComputer(ctx)
}

func (c computerLifecycle) Running() bool {
	return c.runner != nil && (c.blocked == nil || !c.blocked.Load()) && c.runner.ComputerRunning()
}

func (c computerLifecycle) PinRunning() (string, func(), error) {
	if runner, ok := c.runner.(*docker.DockerRunner); ok && (c.blocked == nil || !c.blocked.Load()) {
		return runner.PinRunningComputer()
	}
	return "", nil, settings.ErrRuntimeUnavailable
}

func validateComputerMCP(cfg *config.Config) error {
	_, err := config.ComputerMCPNames(cfg)
	return err
}

func bindComputerMCP(cfg *config.Config, runner any, manager *mcpclient.MCPClientManager, blocked *atomic.Bool) error {
	if manager == nil {
		return nil
	}
	managed, err := config.ComputerMCPNames(cfg)
	if err != nil || len(managed) == 0 {
		return err
	}
	computer, ok := runner.(computerRunner)
	if !ok && (blocked == nil || !blocked.Load()) {
		return fmt.Errorf("docker runner does not expose computer lifecycle")
	}
	lifecycle := computerLifecycle{runner: computer, blocked: blocked}
	for _, name := range managed {
		if err := manager.BindComputer(name, lifecycle); err != nil {
			return err
		}
	}
	if ok {
		attachComputerMCPHooks(lifecycle, manager)
	}
	return nil
}

func attachComputerMCPHooks(lifecycle computerLifecycle, manager *mcpclient.MCPClientManager) {
	computer := lifecycle.runner
	computer.SetBeforeFreeze(manager.SuspendComputers)
	computer.SetFreezeRollback(manager.ResumeComputers)
	computer.SetAfterDestroy(manager.ForgetComputers)
	if runner, ok := computer.(*docker.DockerRunner); ok {
		runner.SetComputerReadyHook(func() { manager.ComputerReady(lifecycle) })
	}
}

func dockerConfigPath(configPath string) (string, error) {
	path, err := filepath.Abs(configPath)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func dockerOwner(configPath string) (string, error) {
	path, err := dockerConfigPath(configPath)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(path))), nil
}

func dockerPoolConfig(configPath string, cfg *config.Config) (docker.PoolConfig, error) {
	owner, err := dockerOwner(configPath)
	if err != nil {
		return docker.PoolConfig{}, err
	}
	return ownedDockerPoolConfig(owner, cfg)
}

func ownedDockerPoolConfig(owner string, cfg *config.Config) (docker.PoolConfig, error) {
	ports, err := docker.ParsePortMappings(cfg.DockerExecution.Ports)
	if err != nil {
		return docker.PoolConfig{}, err
	}
	env := make(map[string]string, len(cfg.DockerExecution.Env))
	for key, value := range cfg.DockerExecution.Env {
		env[key] = value
	}
	policy := docker.ContainerPolicy{Options: docker.RunOptions{
		Memory: cfg.DockerExecution.Memory, CPUs: cfg.DockerExecution.CPUs,
		Network: cfg.DockerExecution.Network, WorkingDir: cfg.DockerExecution.WorkingDir,
		Env: env, Ports: ports,
	}}
	volumes, err := config.ResolvedDockerVolumes(cfg)
	if err != nil {
		return docker.PoolConfig{}, err
	}
	for _, volume := range volumes {
		policy.Volumes = append(policy.Volumes, docker.VolumeMount{
			HostPath: volume.HostPath, ContainerPath: volume.ContainerPath, ReadOnly: volume.ReadOnly,
		})
	}
	idleTimeout, err := time.ParseDuration(cfg.DockerExecution.IdleTimeout)
	if err != nil {
		return docker.PoolConfig{}, fmt.Errorf("parse docker idle_timeout: %w", err)
	}
	return docker.PoolConfig{
		Image: cfg.DockerExecution.Image, OfficialImage: cfg.DockerExecution.TemplateID != "", Policy: policy,
		Owner: owner, StateDir: cfg.DockerExecution.StateDir,
		ContainerName: ownedDockerComputerName(owner),
		IdleTimeout:   idleTimeout, AutoPull: cfg.DockerExecution.AutoPull,
	}, nil
}

func ownedDockerComputerName(owner string) string {
	if len(owner) > 16 {
		owner = owner[:16]
	}
	return "agentcomputer-computer-" + owner
}

func startSettingsLogs(cfg *config.Config) (*audit.Recorder, func(), error) {
	var serviceFile, auditFile *os.File
	var err error
	if cfg.LogFile != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.LogFile), 0755); err != nil {
			return nil, nil, err
		}
		serviceFile, err = os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			return nil, nil, err
		}
	}
	if cfg.AuditLogFile != "" {
		auditFile, err = initAuditLogFile(cfg.AuditLogFile)
		if err != nil {
			if serviceFile != nil {
				_ = serviceFile.Close()
			}
			return nil, nil, err
		}
	}
	previous, flags := log.Writer(), log.Flags()
	if serviceFile != nil {
		log.SetOutput(io.MultiWriter(previous, serviceFile))
		log.SetFlags(log.LstdFlags | log.Lshortfile)
	}
	writer := log.Writer()
	if auditFile != nil {
		writer = auditFile
	}
	return audit.New(writer), func() {
		if serviceFile != nil {
			log.SetOutput(previous)
			log.SetFlags(flags)
			_ = serviceFile.Close()
		}
		if auditFile != nil {
			_ = auditFile.Close()
		}
	}, nil
}

func initAuditLogFile(logPath string) (*os.File, error) {
	dir := filepath.Dir(logPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create audit log directory %q: %w", dir, err)
	}

	auditFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("failed to open audit log file %q: %w", logPath, err)
	}
	return auditFile, nil
}

// collectMCPServerInfos translates the manager's view of the external servers
// into the shape the console renders. Called on every render, so a server that
// dropped since the last page load shows up as such.
func collectMCPServerInfos(mcpManager *mcpclient.MCPClientManager) []admin.MCPServerInfo {
	statuses := mcpManager.Statuses()
	infos := make([]admin.MCPServerInfo, 0, len(statuses))
	for _, s := range statuses {
		infos = append(infos, admin.MCPServerInfo{
			Name:        s.Name,
			State:       string(s.State),
			Transport:   s.Transport,
			Endpoint:    s.Endpoint,
			Applicable:  s.Applicable,
			Associated:  s.Associated,
			ContainerID: s.ContainerID,
			Command:     s.Command,
			Version:     s.Version,
			ToolCount:   s.ToolCount,
			Registered:  s.Registered,
			Skipped:     s.Skipped,
			LastError:   s.LastError,
			ConnectedAt: s.ConnectedAt,
			Attempts:    s.Attempts,
			NextRetry:   s.NextRetry,
		})
	}
	return infos
}

// collectToolInfos snapshots the tools currently registered on the MCP server
// and attributes each one to its source.
//
// Attribution is authoritative rather than inferred: the external MCP manager
// reports which proxy tool names it registered, and the built-in execution
// tools are a fixed, exported list. Anything left over is a filesystem tool,
// whose name comes from configuration and so cannot be enumerated up front.
// Matching on name prefixes instead would misfile tools like the filesystem's
// "search_within_files".
func collectToolInfos(mcpSrv *server.MCPServer, mcpManager *mcpclient.MCPClientManager, gate *mcpserver.ToolGate) []admin.ToolInfo {
	return runtimeToolInfos(mcpSrv, mcpManager, gate.IsDisabled)
}

func runtimeToolInfos(mcpSrv *server.MCPServer, mcpManager *mcpclient.MCPClientManager, disabled func(string) bool) []admin.ToolInfo {
	var owners map[string]string
	if mcpManager != nil {
		owners = mcpManager.ToolOwners()
	}

	builtinExec := make(map[string]bool)
	for _, name := range mcpserver.BuiltinExecToolNames() {
		builtinExec[name] = true
	}

	var infos []admin.ToolInfo
	for name, st := range mcpSrv.ListTools() {
		source := admin.SourceBuiltinFS
		if owner, ok := owners[name]; ok {
			source = admin.SourceMCPPrefix + owner
		} else if builtinExec[name] {
			source = admin.SourceBuiltinExec
		}

		infos = append(infos, admin.ToolInfo{
			Name:        name,
			Description: st.Tool.Description,
			InputSchema: st.Tool.InputSchema,
			Source:      source,
			Disabled:    disabled(name),
		})
	}
	return infos
}
