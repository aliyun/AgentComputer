package admin

import (
	"net/http"
	"strings"

	"agentcomputer/internal/audit"
)

// Resolve before authentication without accepting arbitrary paths as action names.
func adminHTTPPolicy(r *http.Request) audit.HTTPPolicy {
	path := r.URL.RawPath
	if path == "" {
		path = r.URL.Path
	}
	if path != "/admin/api" && !strings.HasPrefix(path, "/admin/api/") {
		return audit.HTTPPolicy{Skip: true}
	}

	if policy, ok := audit.SecretsHTTPPolicy(path, r.Method, "/admin/api/secrets"); ok {
		return policy
	}
	policy := audit.HTTPPolicy{Action: "http.request_rejected", Route: "/admin/api/*"}
	var method, action string
	var read bool
	switch path {
	case "/admin/api/login":
		method, action = http.MethodPost, "admin.login"
	case "/admin/api/logout":
		method, action = http.MethodPost, "admin.logout"
	case "/admin/api/overview":
		method, action, read = http.MethodGet, "admin.overview.read", true
	case "/admin/api/tools":
		method, action, read = http.MethodGet, "admin.tools.list", true
	case "/admin/api/mcp":
		method, action, read = http.MethodGet, "admin.mcp.list", true
	case "/admin/api/logs":
		method, action, read = http.MethodGet, "admin.logs.read", true
	case "/admin/api/config":
		method, action, read = http.MethodGet, "admin.config.read", true
		if r.Method == http.MethodPut {
			method, action, read = http.MethodPut, "admin.config.update", false
		}
	case settingsRoute, settingsRoute + "/":
		method, action, read = http.MethodGet, "admin.settings.read", true
		if r.Method == http.MethodPatch {
			method, action, read = http.MethodPatch, "admin.settings.save", false
		}
	case settingsRoute + "/preview":
		method, action = http.MethodPost, "admin.settings.preview"
	case settingsRoute + "/apply":
		method, action = http.MethodPost, "admin.settings.apply"
	case settingsRoute + "/mcp/reconnect/preview":
		method, action = http.MethodPost, "admin.settings.mcp_reconnect.preview"
	case settingsRoute + "/mcp/reconnect":
		method, action = http.MethodPost, "admin.settings.mcp_reconnect"
	case settingsRoute + "/defaults":
		method, action, read = http.MethodGet, "admin.settings.defaults", true
	case "/admin/api/containers":
		method, action, read = http.MethodGet, "admin.containers.list", true
	case "/admin/api/restart":
		method, action = http.MethodPost, "admin.server.restart"
	}
	if method != "" {
		policy.Route = path // Only the literal paths above can reach this branch.
	} else {
		parts := strings.Split(strings.TrimPrefix(path, "/admin/api/"), "/")
		switch {
		case len(parts) == 3 && parts[0] == "settings" && parts[1] == "operations" && parts[2] != "":
			policy.Route = settingsRoute + "/operations/{id}"
			method, action = http.MethodGet, "admin.settings.operation"
		case len(parts) == 4 && parts[0] == "settings" && parts[1] == "operations" && parts[2] != "" && parts[3] == "cancel":
			policy.Route = settingsRoute + "/operations/{id}/cancel"
			method, action = http.MethodPost, "admin.settings.cancel"
		case len(parts) == 3 && parts[0] == "tools" && parts[1] != "" && parts[2] == "toggle":
			policy.Route = "/admin/api/tools/{name}/toggle"
			method, action = http.MethodPost, "admin.tool.toggle"
		case len(parts) == 2 && parts[0] == "containers" && parts[1] != "":
			policy.Route = "/admin/api/containers/{id}"
			method, action = http.MethodDelete, "admin.container.stop"
		case len(parts) == 3 && parts[0] == "containers" && parts[1] != "" && parts[2] == "wake":
			policy.Route = "/admin/api/containers/{id}/wake"
			method, action = http.MethodPost, "admin.computer.wake"
		case len(parts) == 3 && parts[0] == "containers" && parts[1] != "" && parts[2] == "desktop":
			policy.Route = "/admin/api/containers/{id}/desktop"
			method, action = http.MethodGet, "admin.computer.connect"
		case len(parts) == 3 && parts[0] == "mcp" && parts[1] != "" && parts[2] != "":
			policy.Route = "/admin/api/mcp/{name}/{action}"
			method = http.MethodPost
			switch MCPServerAction(parts[2]) {
			case MCPActionEnable:
				action = "admin.mcp.enable"
			case MCPActionDisable:
				action = "admin.mcp.disable"
			case MCPActionReconnect:
				action = "admin.mcp.reconnect"
			}
		}
	}
	if r.Method == method && action != "" {
		policy.Action, policy.FailuresOnly = action, read
	}
	return policy
}

// A fallback SPA response does not mean that an admin operation ran.
func auditUnmatchedRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		policy := adminHTTPPolicy(r)
		if policy.Action == "http.request_rejected" {
			errorType := "method_not_allowed"
			if policy.Route == "/admin/api/*" {
				errorType = "not_found"
			} else if policy.Route == "/admin/api/mcp/{name}/{action}" && r.Method == http.MethodPost {
				errorType = "invalid_argument"
			}
			audit.Outcome(r.Context(), audit.Failure, errorType)
		}
		next.ServeHTTP(w, r)
	})
}
