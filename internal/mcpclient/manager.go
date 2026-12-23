package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/version"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// DefaultCallTimeout bounds a single proxied tool call when the server config
// does not override it.
const DefaultCallTimeout = 120 * time.Second

var errManagerClosed = errors.New("MCP client manager is closed")

type MCPClientManager struct {
	clients map[string]*ClientWrapper
	mu      sync.RWMutex
	mode    string
	closed  bool

	// configs is what each server was last seen configured as, kept so that a
	// reconnect triggered from the admin console does not need the caller to
	// hand the configuration back in.
	configs map[string]config.MCPServerCfg

	// states covers every configured server, including ones that never
	// connected: a server that failed at startup would otherwise be invisible,
	// and "configured but contributing nothing" is the answer to "where did my
	// tools go".
	states map[string]*serverState

	// owners maps each registered proxy tool name to the server that provides
	// it. It outlives individual connections, so withdrawing a server deletes
	// exactly the tools it added rather than everything sharing its prefix.
	owners map[string]string

	// srv is the aggregating MCP server, retained so a server that connects
	// after startup can still publish its tools. nil until RegisterToolsToServer.
	srv *server.MCPServer

	// supervisors owns the connection lifecycle, one goroutine per configured
	// server. Everything else here is state they publish; nothing outside them
	// dials or drops a connection.
	supervisors map[string]*supervisor
	computers   map[string]ComputerLifecycle
	supWG       sync.WaitGroup
	// stopAll ends every supervisor. nil until Start.
	stopAll context.CancelFunc
	runCtx  context.Context
	// lifetimes retain tombstones so deleting and re-adding a name cannot reuse
	// a connection ticket. All fields are guarded by mu.
	lifetimes map[string]*serviceLifetime
}

type ClientWrapper struct {
	Name        string
	Client      *client.Client
	ServerInfo  mcp.Implementation
	Tools       []mcp.Tool
	CallTimeout time.Duration
	// cmd is the child process behind Client, kept so a shutdown that hangs can
	// be forced. See newStdioClient.
	cmd *exec.Cmd
	// httpTransport owns authentication and the connection pool for one HTTP
	// upstream. It is nil for stdio clients.
	httpTransport *authenticatedTransport
}

func NewManager() *MCPClientManager {
	return &MCPClientManager{
		clients:     make(map[string]*ClientWrapper),
		configs:     make(map[string]config.MCPServerCfg),
		states:      make(map[string]*serverState),
		owners:      make(map[string]string),
		supervisors: make(map[string]*supervisor),
		computers:   make(map[string]ComputerLifecycle),
		lifetimes:   make(map[string]*serviceLifetime),
	}
}

// Start puts one supervisor behind each configured server and returns
// immediately. The connections happen in the background.
//
// Returning before anything is connected is the point. Dialling them here in
// turn, as this used to, meant one external server that takes its time — or
// never answers — delayed Agent Computer's own startup by up to the init timeout,
// once per server. Downstream agents learn about the tools as they arrive, via
// the tools/list_changed each server sends on publishing.
//
// Attach the aggregating MCP server (RegisterToolsToServer) before calling
// this, or the servers that connect first will have nowhere to publish to.
func (m *MCPClientManager) Start(ctx context.Context, servers map[string]config.MCPServerCfg, executionMode ...string) {
	mode := config.ExecModeLocal
	if len(executionMode) > 0 && executionMode[0] != "" {
		mode = executionMode[0]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.runCtx != nil {
		return
	}
	m.mode = mode
	m.runCtx, m.stopAll = context.WithCancel(ctx)
	// Keep the root context even with zero definitions: ApplyServer can add the
	// first supervisor later. Add to supWG under mu, before Close can wait.
	for name, cfg := range servers {
		m.configs[name] = cloneDefinition(cfg)
		st := m.stateLocked(name)
		life := m.lifetimeLocked(name)
		life.applicable = cfg.AppliesToMode(mode)
		life.admission = cfg.IsEnabled() && life.applicable
		switch {
		case !cfg.IsEnabled():
			st.state = StateDisabled
		case !life.applicable:
			st.state = StateNotApplicable
		case unusableConfig(cfg) != "":
			st.state, st.lastError = StateDisconnected, unusableConfig(cfg)
		}
		m.startSupervisorLocked(name)
	}
}

// supervisorFor returns the supervisor owning name, or nil if there is none.
func (m *MCPClientManager) supervisorFor(name string) *supervisor {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.supervisors[name]
}

// clientFor returns the live client for name, or nil when it is not connected.
func (m *MCPClientManager) clientFor(name string) *client.Client {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if w, ok := m.clients[name]; ok {
		return w.Client
	}
	return nil
}

// connect makes one attempt at bringing a server up: spawn, handshake, list
// tools. On success the client is installed; on failure the state carries the
// reason and the error is returned unchanged.
//
// Unexported on purpose. Only a supervisor may call it, which is what makes
// "one connection attempt per server at a time" hold without a lock: every
// caller is the same goroutine.
func (m *MCPClientManager) connect(ctx context.Context, name string, cfg config.MCPServerCfg) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errManagerClosed
	}
	if _, known := m.configs[name]; !known {
		m.configs[name] = cloneDefinition(cfg)
	}
	life := m.lifetimeLocked(name)
	ticket := life.epoch
	m.mu.Unlock()
	return m.connectGeneration(ctx, name, ticket, false)
}

// connectGeneration installs a result only if its connection definition is
// still current. Hot policy changes leave epoch alone, preserving an in-flight
// handshake's original deadline; lifecycle changes invalidate it immediately.
func (m *MCPClientManager) connectGeneration(ctx context.Context, name string, ticket uint64, pin bool) error {
	m.mu.Lock()
	life := m.lifetimeLocked(name)
	if life.epoch != ticket || !m.canAdmitLocked(name, life) || life.connecting {
		m.mu.Unlock()
		return errAdmissionClosed
	}
	cfg := m.configs[name]
	attemptCtx, stop := context.WithCancel(ctx)
	life.connecting, life.cancelAttempt = true, stop
	st := m.stateLocked(name)
	st.state, st.lastError, st.lastAttempt = StateConnecting, "", time.Now()
	m.mu.Unlock()
	defer func() {
		stop()
		m.mu.Lock()
		// Only the owner of this attempt can clear its cancellation handle.
		life.connecting, life.cancelAttempt = false, nil
		m.mu.Unlock()
	}()
	ctx = attemptCtx
	failed := func(err error) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.closed {
			return errManagerClosed
		}
		if life.epoch != ticket || !m.canAdmitLocked(name, life) {
			return errAdmissionClosed
		}
		st := m.stateLocked(name)
		st.state, st.lastError = StateDisconnected, err.Error()
		return err
	}
	log.Printf("[mcpclient] connecting to %q", name)

	// One deadline for the whole attempt — transport startup, handshake and first
	// tools/list together — because from the outside they are one "is this server
	// usable" question.
	initCtx, cancel := context.WithTimeout(ctx, resolveInitTimeout(name, cfg.InitTimeout))
	defer cancel()
	if computer := m.computerFor(name); computer != nil {
		if pin {
			release, err := m.acquireComputer(initCtx, name)
			if err != nil {
				return failed(err)
			}
			defer release()
		} else if running, ok := computer.(interface {
			PinRunning() (string, func(), error)
		}); ok {
			id, release, err := running.PinRunning()
			if err != nil {
				return failed(err)
			}
			defer release()
			m.mu.Lock()
			if life.epoch == ticket {
				m.stateLocked(name).containerID = id
			}
			m.mu.Unlock()
		}
	}
	if err := initCtx.Err(); err != nil {
		return failed(err)
	}

	c, cmd, httpTransport, initResult, err := m.initialize(initCtx, name, cfg)
	if err != nil {
		return failed(err)
	}
	closeFailedClient := func() { m.closeUnpublishedClient(name, c, cmd, httpTransport) }

	log.Printf("[mcpclient] connected to %q: %s %s",
		name, initResult.ServerInfo.Name, initResult.ServerInfo.Version)

	toolsReq := mcp.ListToolsRequest{}
	toolsResult, err := c.ListTools(initCtx, toolsReq)
	if err != nil {
		closeFailedClient()
		return failed(fmt.Errorf("failed to list tools: %w", err))
	}

	log.Printf("[mcpclient] %q provides %d tools", name, len(toolsResult.Tools))
	for _, tool := range toolsResult.Tools {
		log.Printf("[mcpclient]   - %s", tool.Name)
	}

	wrapper := &ClientWrapper{
		Name:          name,
		Client:        c,
		ServerInfo:    initResult.ServerInfo,
		Tools:         toolsResult.Tools,
		CallTimeout:   resolveCallTimeout(name, cfg.CallTimeout),
		cmd:           cmd,
		httpTransport: httpTransport,
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		closeMCPClient(name, c, cmd, httpTransport, true)
		return errManagerClosed
	}
	if life.epoch != ticket || !m.canAdmitLocked(name, life) || ctx.Err() != nil || m.clients[name] != nil {
		m.mu.Unlock()
		closeFailedClient()
		return errAdmissionClosed
	}
	m.clients[name] = wrapper
	st = m.stateLocked(name)
	st.state = StateConnected
	st.lastError = ""
	st.connectedAt = time.Now()
	st.version = fmt.Sprintf("%s %s", wrapper.ServerInfo.Name, wrapper.ServerInfo.Version)
	st.toolCount = len(wrapper.Tools)
	// Success ends the retry ramp; the next failure starts over at one second
	// rather than wherever the last outage left off.
	st.attempts = 0
	st.nextRetry = time.Time{}
	life.suspended = false
	m.publishLocked(name)
	m.mu.Unlock()

	return nil
}

// A drain pauses the supervisor before retiring its installed connection, but
// the supervisor can also have a canceled, unpublished connection to clean up.
func (m *MCPClientManager) closeUnpublishedClient(name string, c *client.Client, cmd *exec.Cmd, transport *authenticatedTransport) {
	if err := closeMCPClient(name, c, cmd, transport, true); err != nil {
		m.mu.Lock()
		m.lifetimes[name].closeErr = err
		m.mu.Unlock()
	}
}

// computerReadyPollMin/Max bracket the wait between handshakes while a
// computer's MCP gateway is still starting.
var (
	computerReadyPollMin = 250 * time.Millisecond
	computerReadyPollMax = 2 * time.Second
)

// VerifyComputerEndpoint checks readiness without publishing tools or opening admission.
func (m *MCPClientManager) VerifyComputerEndpoint(ctx context.Context, name string, cfg config.MCPServerCfg) error {
	endpoint, err := url.Parse(cfg.URL)
	if err != nil || !isLoopbackEndpoint(endpoint) || cfg.Transport != "streamable-http" || cfg.BearerTokenFile == "" {
		return errors.New("invalid managed Computer MCP endpoint")
	}
	c, cmd, httpTransport, _, err := m.initialize(ctx, name, cfg)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("the managed Computer MCP handshake failed")
	}
	m.closeUnpublishedClient(name, c, cmd, httpTransport)
	return nil
}

// initialize creates the client and completes the handshake. A freshly created
// or restarted computer accepts Acquire before its gateway listens, so a
// computer-managed server keeps retrying until ctx (the init budget) expires.
// A 401 is final: a wrong token does not fix itself.
func (m *MCPClientManager) initialize(ctx context.Context, name string, cfg config.MCPServerCfg) (*client.Client, *exec.Cmd, *authenticatedTransport, *mcp.InitializeResult, error) {
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{
		Name:    "agentcomputer",
		Version: version.Version,
	}

	retry := m.computerFor(name) != nil
	wait := computerReadyPollMin
	for {
		c, cmd, httpTransport, err := newConfiguredClient(ctx, cfg)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("failed to create client: %w", err)
		}
		result, err := c.Initialize(ctx, initReq)
		if err == nil {
			return c, cmd, httpTransport, result, nil
		}
		m.closeUnpublishedClient(name, c, cmd, httpTransport)
		err = fmt.Errorf("failed to initialize: %w", err)
		if !retry || errors.Is(err, transport.ErrUnauthorized) {
			return nil, nil, nil, nil, err
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, nil, nil, nil, err
		case <-timer.C:
		}
		wait = min(wait*2, computerReadyPollMax)
	}
}

// ProxyToolName returns the name a proxied tool is registered under on the
// aggregating server. It is the single source of truth for the prefix scheme:
// both registration and source attribution go through it.
func ProxyToolName(serverName, toolName string) string {
	return fmt.Sprintf("%s_%s", serverName, toolName)
}

// RegisterToolsToServer publishes the tools of every connected server and
// retains mcpServer, so servers that connect or drop later can update it in
// place instead of waiting for a restart.
func (m *MCPClientManager) RegisterToolsToServer(mcpServer *server.MCPServer) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.srv = mcpServer

	// Sorted so that a name conflict between two external servers resolves the
	// same way on every start instead of following map iteration order.
	serverNames := make([]string, 0, len(m.clients))
	for name := range m.clients {
		serverNames = append(serverNames, name)
	}
	sort.Strings(serverNames)

	var batch []server.ServerTool
	for _, serverName := range serverNames {
		batch = append(batch, m.registerLocked(serverName)...)
	}

	if len(batch) == 0 {
		return
	}
	// One call, one tools/list_changed notification to downstream clients.
	mcpServer.AddTools(batch...)
}

// registerLocked builds the proxy tools for one connected server and claims
// their names. The batch is returned rather than added, so startup can publish
// every server in a single notification.
func (m *MCPClientManager) registerLocked(serverName string) []server.ServerTool {
	wrapper, ok := m.clients[serverName]
	if !ok {
		return nil
	}
	life := m.lifetimeLocked(serverName)
	if !m.canAdmitLocked(serverName, life) {
		return nil
	}
	st := m.stateLocked(serverName)
	st.skipped = nil

	var batch []server.ServerTool
	for _, tool := range wrapper.Tools {
		name := ProxyToolName(serverName, tool.Name)

		// AddTool overwrites silently, and proxy tools are registered after the
		// built-ins. Without this guard an external server named "run" exposing
		// a tool named "code" would take over the built-in run_code, and calls
		// meant for isolated execution would leave that boundary.
		//
		// The owners map has to be consulted alongside the server's registry:
		// during startup the batch is not added yet, so the registry cannot
		// report names claimed earlier in the same pass.
		owner, taken := m.owners[name]
		if (taken && owner != serverName) || (!taken && m.srv != nil && m.srv.GetTool(name) != nil) {
			log.Printf("[mcpclient] ERROR: skipping tool %q from server %q: name already registered; "+
				"rename the server or the upstream tool to proxy it",
				tool.Name, serverName)
			st.skipped = append(st.skipped, tool.Name)
			continue
		}
		m.owners[name] = serverName

		// Copy the upstream tool wholesale rather than field by field:
		// annotations (readOnlyHint / destructiveHint), the output schema
		// and other hints are what downstream agents use to decide how a
		// tool may be called, and dropping them silently degrades every
		// proxied tool.
		proxyTool := tool
		proxyTool.Name = name
		proxyTool.Description = fmt.Sprintf("[%s] %s", serverName, tool.Description)

		batch = append(batch, server.ServerTool{
			Tool:    proxyTool,
			Handler: m.proxyHandler(serverName, tool.Name, life.catalog),
		})
		log.Printf("[mcpclient] registered proxy tool: %s", name)
	}
	return batch
}

// unregisterLocked withdraws every tool owned by serverName.
func (m *MCPClientManager) unregisterLocked(serverName string) {
	var gone []string
	for tool, owner := range m.owners {
		if owner == serverName {
			gone = append(gone, tool)
			delete(m.owners, tool)
		}
	}
	if len(gone) == 0 || m.srv == nil {
		return
	}
	sort.Strings(gone)
	// DeleteTools emits its own tools/list_changed, so agents holding the old
	// list find out rather than calling into a tool that is gone.
	m.srv.DeleteTools(gone...)
	log.Printf("[mcpclient] withdrew %d tool(s) from server %q", len(gone), serverName)
}

// resolveCallTimeout parses a per-server call timeout, falling back to the
// default when unset or unparseable.
func resolveCallTimeout(serverName, raw string) time.Duration {
	return resolveDuration(serverName, "call_timeout", raw, DefaultCallTimeout, false)
}

// resolveDuration parses one optional per-server duration, falling back to def
// when it is unset or unusable. A bad value is logged rather than rejected:
// refusing to start over a malformed timeout would take down every other server
// in the config too.
//
// allowZero distinguishes the settings where "0s" is a real answer ("never
// ping") from the ones where it is nonsense ("give the call no time at all").
func resolveDuration(serverName, field, raw string, def time.Duration, allowZero bool) time.Duration {
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	switch {
	case err != nil, d < 0, d == 0 && !allowZero:
		log.Printf("[mcpclient] invalid %s %q for server %q, using %s", field, raw, serverName, def)
		return def
	}
	return d
}

// ToolOwners maps each registered proxy tool name to the external server that
// provides it. Callers use it to attribute tools to a source instead of
// guessing from name prefixes, which is unreliable because both server names
// and tool names may contain underscores.
func (m *MCPClientManager) ToolOwners() map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	owners := make(map[string]string, len(m.owners))
	for tool, server := range m.owners {
		owners[tool] = server
	}
	return owners
}

func (m *MCPClientManager) makeProxyHandler(serverName, toolName string) server.ToolHandlerFunc {
	return m.proxyHandler(serverName, toolName, 0)
}

func (m *MCPClientManager) proxyHandler(serverName, toolName string, catalog uint64) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Enrich the outer tool event, using the registered owner, not a
		// guessed prefix. Neither arbitrary params nor upstream Meta are audit data.
		audit.Update(ctx, func(e *audit.Event) {
			e.Action, e.UpstreamServer = "external_tool_call", serverName
			e.ToolName = ProxyToolName(serverName, toolName)
		})
		timeout, releaseCall, admitErr := m.admitCall(serverName, catalog)
		if admitErr != nil {
			audit.Outcome(ctx, audit.Failure, "upstream_error")
			return mcp.NewToolResultError(admitErr.Error()), nil
		}
		defer releaseCall()
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		var wrapper *ClientWrapper
		var ok bool
		computer := m.computerFor(serverName)
		if computer != nil {
			release, err := m.acquireComputer(callCtx, serverName)
			if err != nil {
				audit.Outcome(ctx, audit.Failure, "computer_wake_error")
				return mcp.NewToolResultError(fmt.Sprintf("failed to wake computer for server %q: %v", serverName, err)), nil
			}
			defer release()
			s := m.supervisorFor(serverName)
			if s == nil {
				audit.Outcome(ctx, audit.Failure, "upstream_error")
				return mcp.NewToolResultError(fmt.Sprintf("server %q is not supervised", serverName)), nil
			}
			// A concurrent renewal can withdraw the prepared client before any tool is sent.
			for !ok {
				err := callCtx.Err()
				if err == nil {
					err = s.prepareConnection(callCtx, true)
				}
				if err != nil {
					audit.Outcome(ctx, audit.Failure, "upstream_error")
					return mcp.NewToolResultError(fmt.Sprintf("failed to connect server %q: %v", serverName, err)), nil
				}
				m.mu.RLock()
				wrapper, ok = m.clients[serverName]
				m.mu.RUnlock()
			}
		} else {
			m.mu.RLock()
			wrapper, ok = m.clients[serverName]
			m.mu.RUnlock()
		}
		if !ok {
			audit.Outcome(ctx, audit.Failure, "upstream_error")
			return mcp.NewToolResultError(fmt.Sprintf("server %q not connected", serverName)), nil
		}
		if (computer != nil || catalog != 0) && !providesTool(wrapper, toolName) {
			audit.Outcome(ctx, audit.Failure, "upstream_error")
			return mcp.NewToolResultError(fmt.Sprintf("tool %q is no longer provided by server %q", toolName, serverName)), nil
		}

		callReq := mcp.CallToolRequest{}
		callReq.Params.Name = toolName
		callReq.Params.Arguments = request.Params.Arguments

		result, err := wrapper.Client.CallTool(callCtx, callReq)
		if err != nil && computer != nil && sessionLost(err) {
			// Never replay a sent tool call. Retire this session after all of its
			// callers release their references; the next real use can prepare anew.
			m.mu.Lock()
			m.lifetimeLocked(serverName).stale = wrapper.Client
			m.mu.Unlock()
		}
		if err != nil {
			errorType := "upstream_error"
			if callCtx.Err() == context.DeadlineExceeded {
				errorType = "timeout"
			} else if callCtx.Err() == context.Canceled {
				errorType = "canceled"
			}
			audit.Outcome(ctx, audit.Failure, errorType)
			if callCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
				m.noteCallFailure(serverName, fmt.Sprintf("tool %q timed out after %s", toolName, timeout))
				return mcp.NewToolResultError(fmt.Sprintf(
					"tool %q on server %q timed out after %s", toolName, serverName, timeout)), nil
			}
			m.noteCallFailure(serverName, fmt.Sprintf("tool %q failed: %v", toolName, err))
			if !answered(err) {
				// The connection, not the tool, is what failed. Tell the
				// supervisor to look now rather than let the server sit dead
				// until the next scheduled ping — this call already paid for
				// the discovery, so the next one should not have to.
				//
				// The call itself is not retried. A transport error cannot
				// distinguish "never delivered" from "ran, and the reply was
				// lost", and silently running a non-idempotent tool twice is
				// worse than the error the caller is about to get.
				if s := m.supervisorFor(serverName); s != nil {
					s.post(cmdCheck)
				}
			}
			return mcp.NewToolResultError(fmt.Sprintf("failed to call tool: %v", err)), nil
		}

		if result != nil {
			if result.IsError {
				audit.Outcome(ctx, audit.Failure, "upstream_tool_error")
			} else {
				audit.Outcome(ctx, audit.Success, "")
			}
		}
		return result, nil
	}
}

func providesTool(wrapper *ClientWrapper, toolName string) bool {
	for _, tool := range wrapper.Tools {
		if tool.Name == toolName {
			return true
		}
	}
	return false
}

// sessionLost reports an upstream that no longer knows this client's session,
// as after a computer restart. Spec servers answer 404; the TypeScript SDK
// behind Playwright MCP answers 400 "Server not initialized" instead.
func sessionLost(err error) bool {
	return errors.Is(err, transport.ErrSessionTerminated) ||
		strings.Contains(err.Error(), "Server not initialized")
}

const cleanupReceiptBudget = 5 * time.Second

// Close stops admission and supervisors before closing connections. Only a
// drained, matching deferred denial can produce a receipt; its verified close
// and receipt write run before Close returns, unless the shutdown budget expires.
func (m *MCPClientManager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	stop := m.stopAll
	m.mu.Unlock()
	supervisorsStopped := false
	if stop != nil {
		stop()
		ctx, cancel := context.WithTimeout(context.Background(), shutdownBudget)
		supervisorsStopped = waitFor(ctx, &m.supWG)
		cancel()
		if !supervisorsStopped {
			log.Printf("[mcpclient] some supervisors did not stop within %s; closing connections without confirming cleanup", shutdownBudget)
		}
	}

	m.mu.Lock()
	verifiedCloses := make(map[string]*serviceLifetime)
	for name, life := range m.lifetimes {
		m.unregisterLocked(name)
		if supervisorsStopped && m.takeShutdownCleanupLocked(name, life) {
			verifiedCloses[name] = life
		}
	}
	clients := make(map[string]*ClientWrapper)
	for name, wrapper := range m.clients {
		if verifiedCloses[name] == nil {
			clients[name] = wrapper
			delete(m.clients, name)
		}
	}
	m.supervisors = make(map[string]*supervisor)
	for name := range m.states {
		if m.states[name].state == StateConnected {
			m.states[name].state = StateDisconnected
		}
	}
	m.mu.Unlock()

	// Close in parallel so the bound does not grow with the service count.
	// Allow both the polite exit and the post-kill reap window for stdio;
	// mcp-go gives its HTTP session DELETE five seconds.
	ctx, cancel := context.WithTimeout(context.Background(), max(2*closeTimeout, 5*time.Second)+cleanupReceiptBudget)
	defer cancel()
	var wg sync.WaitGroup
	for name, life := range verifiedCloses {
		wg.Go(func() { m.reclaimOnShutdown(ctx, name, life) })
	}
	for name, wrapper := range clients {
		wg.Go(func() { _ = closeMCPClient(name, wrapper.Client, wrapper.cmd, wrapper.httpTransport) })
	}
	if !waitFor(ctx, &wg) {
		log.Print("[mcpclient] connection shutdown timed out; unconfirmed cleanup remains pending")
	}
}

func waitFor(ctx context.Context, wg *sync.WaitGroup) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (m *MCPClientManager) GetConnectedServers() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.clients))
	for name := range m.clients {
		if life := m.lifetimes[name]; life == nil || m.canAdmitLocked(name, life) {
			names = append(names, name)
		}
	}
	return names
}
