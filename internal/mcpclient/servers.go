package mcpclient

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"time"

	"agentcomputer/internal/config"
)

// ServerState is where a configured external MCP server currently stands.
type ServerState string

const (
	// StateConnected: the handshake succeeded and the tools are live.
	StateConnected ServerState = "connected"
	// StateConnecting: a connection attempt is in flight. Brief, but the
	// handshake is allowed 30s and the console should not claim "down" during it.
	StateConnecting ServerState = "connecting"
	// StateDisconnected: configured and wanted, but not currently usable. The
	// reason is in LastError.
	StateDisconnected ServerState = "disconnected"
	// StateDisabled: switched off on purpose, so no reconnect is attempted.
	StateDisabled ServerState = "disabled"
	// StateNotApplicable: enabled in configuration, but excluded from this
	// process by its execution-mode filter.
	StateNotApplicable ServerState = "not_applicable"
	// StateSuspended retains the known tools while the associated computer is
	// frozen and no maintenance traffic is allowed.
	StateSuspended ServerState = "suspended"
	StateDeleted   ServerState = "deleted"
)

// serverState is the mutable per-server bookkeeping behind ServerStatus. Guarded
// by MCPClientManager.mu.
type serverState struct {
	state       ServerState
	lastError   string
	connectedAt time.Time
	lastAttempt time.Time
	containerID string
	version     string
	toolCount   int
	// skipped lists upstream tool names that were not registered because the
	// proxied name was already taken. Surfacing them matters: from the outside
	// the tool simply is not there.
	skipped []string
	// attempts counts consecutive failed connection attempts, and nextRetry is
	// when the supervisor will try again. Both zero while connected. Together
	// they are what turns "disconnected" from a dead end into "it is working on
	// it, and here is when" — the difference between a user waiting and a user
	// restarting the service.
	attempts  int
	nextRetry time.Time
}

// ServerStatus is a snapshot of one configured external MCP server.
type ServerStatus struct {
	Name        string
	State       ServerState
	Transport   string
	Endpoint    string
	Applicable  bool
	Associated  bool
	ContainerID string
	Command     string
	Args        []string
	// Version is the upstream server's self-reported name and version, known
	// only after a successful handshake.
	Version string
	// ToolCount is how many tools the upstream advertises; Registered is how
	// many of them are actually published. They differ when names collide.
	ToolCount   int
	Registered  int
	Skipped     []string
	LastError   string
	ConnectedAt time.Time
	LastAttempt time.Time
	// Attempts is how many connection attempts in a row have failed, and
	// NextRetry is when the next one is due. Both zero when the server is up,
	// disabled, or unstartable.
	Attempts  int
	NextRetry time.Time
}

// Connected reports whether the server is usable right now.
func (s ServerStatus) Connected() bool { return s.State == StateConnected }

// remember records the configuration a server was last seen with, so that a
// later reconnect does not need it passed in again.
func (m *MCPClientManager) remember(name string, cfg config.MCPServerCfg) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.configs[name] = cfg
	m.stateLocked(name)
}

// stateLocked returns the bookkeeping for name, creating it on first use.
// Callers must hold the write lock.
func (m *MCPClientManager) stateLocked(name string) *serverState {
	st, ok := m.states[name]
	if !ok {
		st = &serverState{state: StateDisconnected}
		m.states[name] = st
	}
	return st
}

// retryScheduled records that a server is down and when it will be tried
// again. Called only by its supervisor.
func (m *MCPClientManager) retryScheduled(name, reason string, attempts int, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	life := m.lifetimes[name]
	if life == nil || !m.canAdmitLocked(name, life) {
		return
	}
	st := m.stateLocked(name)
	st.state = StateDisconnected
	st.lastError = reason
	st.attempts = attempts
	st.nextRetry = at
}

// retryCleared forgets the retry bookkeeping, after a success or once the
// server is no longer being retried at all.
func (m *MCPClientManager) retryCleared(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	st := m.stateLocked(name)
	st.attempts = 0
	st.nextRetry = time.Time{}
}

// noteCallFailure records a proxy call that did not come back. It is the only
// health signal available for stdio: there is no connection to watch, and a
// child that is wedged rather than dead looks alive from the outside. It does
// not change the state — one failed call is not proof the server is gone, and
// downgrading it here would fight with a reconnect the user just triggered.
func (m *MCPClientManager) noteCallFailure(name, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.states[name]; ok {
		st.lastError = detail
	}
}

// Statuses snapshots every configured server, sorted by name. Servers that
// never connected are included: their absence is exactly what a user is trying
// to explain when they open this page.
func (m *MCPClientManager) Statuses() []ServerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()

	registered := make(map[string]int, len(m.configs))
	for _, owner := range m.owners {
		registered[owner]++
	}

	out := make([]ServerStatus, 0, len(m.configs))
	for name, cfg := range m.configs {
		status := ServerStatus{
			Name:       name,
			State:      StateDisconnected,
			Transport:  cfg.Transport,
			Endpoint:   displayEndpoint(cfg),
			Applicable: cfg.AppliesToMode(m.mode),
			Associated: m.computers[name] != nil,
			Command:    cfg.Command,
			Args:       append([]string(nil), cfg.Args...),
			Registered: registered[name],
		}
		if st, ok := m.states[name]; ok {
			status.State = st.state
			status.LastError = st.lastError
			status.ConnectedAt = st.connectedAt
			status.LastAttempt = st.lastAttempt
			status.ContainerID = st.containerID
			status.Version = st.version
			status.ToolCount = st.toolCount
			status.Skipped = append([]string(nil), st.skipped...)
			status.Attempts = st.attempts
			status.NextRetry = st.nextRetry
		}
		if wrapper, ok := m.clients[name]; ok {
			status.ToolCount = len(wrapper.Tools)
			status.Version = fmt.Sprintf("%s %s", wrapper.ServerInfo.Name, wrapper.ServerInfo.Version)
		}
		out = append(out, status)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func displayEndpoint(cfg config.MCPServerCfg) string {
	if cfg.Transport != "streamable-http" {
		return cfg.Command
	}
	endpoint, err := url.Parse(cfg.URL)
	if err != nil {
		return ""
	}
	endpoint.User = nil
	endpoint.RawQuery = ""
	endpoint.Fragment = ""
	return endpoint.String()
}

// Reconnect drains and retires the current connection before allowing the
// supervisor to dial again. It does not wait for the new upstream handshake.
func (m *MCPClientManager) Reconnect(name string) error {
	_, err := m.ReconnectContext(context.Background(), name)
	return err
}

func (m *MCPClientManager) ReconnectContext(ctx context.Context, name string) (ApplyResult, error) {
	return m.reconnect(ctx, name, serverApplyOptions{force: true})
}

// ReconnectInstalled resets only the named running definition at the reviewed
// generation. Unlike the legacy reconnect, discovery may pin a running Computer
// but is never authorized to start or wake one.
func (m *MCPClientManager) ReconnectInstalled(ctx context.Context, name string, generation uint64, maxActive int, beforeRetire func() error) (ApplyResult, error) {
	var hooks ReplacementHooks
	if beforeRetire != nil {
		hooks.BeforeRetire = func(RetirementEvidence) error { return beforeRetire() }
	}
	return m.ReconnectInstalledStaged(ctx, name, generation, maxActive, hooks)
}

func (m *MCPClientManager) ReconnectInstalledStaged(ctx context.Context, name string, generation uint64, maxActive int, hooks ReplacementHooks) (ApplyResult, error) {
	return m.reconnect(ctx, name, serverApplyOptions{force: true, reconnectGeneration: &generation, reconnectMaxActive: maxActive, replacement: hooks})
}

func (m *MCPClientManager) reconnect(ctx context.Context, name string, opts serverApplyOptions) (ApplyResult, error) {
	return m.applyServer(ctx, name, func(cfg config.MCPServerCfg, known bool) (*config.MCPServerCfg, error) {
		if !known {
			return nil, fmt.Errorf("unknown MCP server %q", name)
		}
		if !cfg.IsEnabled() {
			return nil, fmt.Errorf("MCP server %q is disabled", name)
		}
		if !cfg.AppliesToMode(m.mode) {
			return nil, fmt.Errorf("MCP server %q is not applicable to the current execution mode", name)
		}
		return &cfg, nil
	}, opts)
}

// SetEnabled shares the reliable per-service apply path. Callers that need to
// distinguish admission from resource retirement should use SetEnabledContext.
func (m *MCPClientManager) SetEnabled(name string, enabled bool) error {
	_, err := m.SetEnabledContext(context.Background(), name, enabled)
	return err
}

func (m *MCPClientManager) SetEnabledContext(ctx context.Context, name string, enabled bool) (ApplyResult, error) {
	return m.applyServer(ctx, name, func(cfg config.MCPServerCfg, known bool) (*config.MCPServerCfg, error) {
		if !known {
			return nil, fmt.Errorf("unknown MCP server %q", name)
		}
		cfg.Enabled = &enabled
		return &cfg, nil
	}, serverApplyOptions{})
}

// configFor returns the configuration a server was last seen with.
func (m *MCPClientManager) configFor(name string) (config.MCPServerCfg, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cfg, ok := m.configs[name]
	return cfg, ok
}

// publish registers the tools of an already-connected server.
func (m *MCPClientManager) publish(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publishLocked(name)
}

func (m *MCPClientManager) publishLocked(name string) {
	if m.srv == nil || m.clients[name] == nil || !m.canAdmitLocked(name, m.lifetimeLocked(name)) {
		return
	}
	old := make(map[string]struct{})
	for tool, owner := range m.owners {
		if owner == name {
			old[tool] = struct{}{}
		}
	}
	batch := m.registerLocked(name)
	for _, entry := range batch {
		delete(old, entry.Tool.Name)
	}
	if len(old) > 0 {
		stale := make([]string, 0, len(old))
		for tool := range old {
			stale = append(stale, tool)
			delete(m.owners, tool)
		}
		sort.Strings(stale)
		m.srv.DeleteTools(stale...)
	}
	if len(batch) > 0 {
		m.srv.AddTools(batch...)
	}
}
