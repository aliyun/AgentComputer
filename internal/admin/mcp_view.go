package admin

import (
	"fmt"
	"strings"
	"time"
)

// External MCP server states, mirroring mcpclient.ServerState. They are plain
// strings here so the admin package does not depend on the MCP client.
const (
	MCPStateConnected     = "connected"
	MCPStateConnecting    = "connecting"
	MCPStateDisconnected  = "disconnected"
	MCPStateDisabled      = "disabled"
	MCPStateNotApplicable = "not_applicable"
	MCPStateSuspended     = "suspended"
)

// MCPServerInfo is the live state of one configured external MCP server.
type MCPServerInfo struct {
	Name        string
	State       string
	Transport   string
	Endpoint    string
	Applicable  bool
	Associated  bool
	ContainerID string
	// Command identifies the launched executable for connection diagnostics.
	Command string
	// Version is the upstream server's self-reported name and version, empty
	// until a handshake succeeds.
	Version string
	// ToolCount is what the upstream advertises; Registered is how many of
	// those are actually published. They differ when a name is already taken.
	ToolCount  int
	Registered int
	// Skipped names the upstream tools that lost a name collision. From the
	// agent's side they simply are not there, so the console has to say so.
	Skipped     []string
	LastError   string
	ConnectedAt time.Time
	// Attempts is how many connection attempts in a row have failed, and
	// NextRetry is when the next one is due. Both zero unless the server is
	// down and being retried.
	Attempts  int
	NextRetry time.Time
}

// MCPServersProvider reports the live state of every configured external MCP
// server. Called on each render, like ToolsProvider, because servers connect
// and drop at runtime.
type MCPServersProvider func() []MCPServerInfo

// MCPServerAction identifies recognized retired routes for errors and auditing.
type MCPServerAction string

const (
	MCPActionReconnect MCPServerAction = "reconnect"
	MCPActionEnable    MCPServerAction = "enable"
	MCPActionDisable   MCPServerAction = "disable"
)

// MCPServerView is one external MCP server with its display-ready fields
// computed.
type MCPServerView struct {
	MCPServerInfo
	// Uptime is how long the current connection has lasted, pre-formatted.
	// Empty unless connected.
	Uptime string
	// SkippedText is Skipped joined for display; empty when nothing was skipped.
	SkippedText string
	// RetryIn is how long until the next connection attempt, pre-formatted.
	// Empty unless one is scheduled. Without it "disconnected" reads as a dead
	// end, and the honest reading is "it is still trying".
	RetryIn string
}

func newMCPServerView(info MCPServerInfo) *MCPServerView {
	v := &MCPServerView{MCPServerInfo: info}
	if info.State == MCPStateConnected && !info.ConnectedAt.IsZero() {
		v.Uptime = formatDuration(time.Since(info.ConnectedAt).Round(time.Second))
	}
	if len(info.Skipped) > 0 {
		v.SkippedText = strings.Join(info.Skipped, ", ")
	}
	if !info.NextRetry.IsZero() {
		// A retry that came due between the snapshot and this call shows as
		// "0s" rather than a negative duration, which is also what it means:
		// any moment now.
		wait := time.Until(info.NextRetry).Round(time.Second)
		if wait < 0 {
			wait = 0
		}
		v.RetryIn = formatRetryWait(wait)
	}
	return v
}

// formatRetryWait renders a backoff wait. It needs its own formatter because
// the whole retry ramp — one second up to a minute — is inside the resolution
// formatDuration rounds away.
func formatRetryWait(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return formatDuration(d)
}

// Retrying reports whether the server is down but still being dialled, which
// the console shows instead of leaving "disconnected" to speak for itself.
func (v *MCPServerView) Retrying() bool { return v.RetryIn != "" }

// Enabled reports whether the server is switched on, whatever its connection
// state. It is what decides between offering enable and offering disable.
func (v *MCPServerView) Enabled() bool { return v.State != MCPStateDisabled }
