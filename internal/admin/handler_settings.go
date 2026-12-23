package admin

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/config"
	"agentcomputer/internal/settings"

	"github.com/go-chi/chi/v5"
)

const settingsRoute = "/admin/api/settings"

type settingsErrorDTO struct {
	Type        string                    `json:"type"`
	Message     string                    `json:"message"`
	Field       string                    `json:"field,omitempty"`
	OperationID string                    `json:"operation_id,omitempty"`
	BlockingMCP []settings.MCPModeBlocker `json:"blocking_mcp,omitempty"`
	Reason      string                    `json:"reason,omitempty"`
}

// SetSettings wires the Settings protocol and installation-specific defaults.
// Like SetRuntimeConfig, it must be called before serving requests.
func (h *AdminHandler) SetSettings(service *settings.Service, defaults func(scope string) (map[string]json.RawMessage, error)) {
	h.settings, h.settingsDefaults = service, defaults
}

func (h *AdminHandler) effectiveConfig() *config.Config {
	if h.settings != nil {
		if c := h.settings.Effective(); c != nil {
			return c
		}
	}
	return h.runtime
}

func settingsBoundary(sessionMgr *SessionManager, adminOrigin string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			defer func() {
				if recovered := recover(); recovered != nil {
					if recovered == http.ErrAbortHandler {
						panic(http.ErrAbortHandler)
					}
					settingsProblem(w, r, http.StatusInternalServerError, "internal_error", "The Settings request could not be completed.")
				}
			}()
			if !sessionMgr.auditSession(r) {
				settingsProblem(w, r, http.StatusUnauthorized, "unauthenticated", "An Admin session is required.")
				return
			}
			// Admin origin is restart-only. Use the effective startup boundary,
			// never a draft, saved target, or a proxy's forwarding headers.
			if r.Method != http.MethodGet && r.Method != http.MethodHead && !trustedSecretOrigin(r, adminOrigin) {
				settingsProblem(w, r, http.StatusForbidden, "forbidden", "Same-origin request required.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (h *AdminHandler) mountSettingsRoutes(r chi.Router, sessionMgr *SessionManager, adminOrigin string) {
	boundary := settingsBoundary(sessionMgr, adminOrigin)
	r.With(boundary).Post("/api/restart", h.handleRestart)
	r.Route("/api/settings", func(r chi.Router) {
		r.Use(boundary)
		r.NotFound(func(w http.ResponseWriter, r *http.Request) {
			settingsProblem(w, r, http.StatusNotFound, "not_found", "Settings route not found.")
		})
		r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
			settingsProblem(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed on this Settings route.")
		})
		r.Get("/", h.settingsHandler(false, h.handleSettingsView))
		r.Post("/preview", h.settingsHandler(true, h.handleSettingsPreview))
		r.Patch("/", h.settingsHandler(true, h.handleSettingsSave))
		r.Post("/apply", h.settingsHandler(true, h.handleSettingsApply))
		r.Post("/computer/prepare", h.settingsHandler(true, h.handleComputerPrepare))
		r.Get("/computer/prepare/{id}", h.settingsHandler(false, h.handleComputerPreparation))
		r.Post("/computer/prepare/{id}/cancel", h.settingsHandler(true, h.handleComputerPreparation))
		r.Post("/mcp/reconnect/preview", h.settingsHandler(true, h.handleMCPReconnectPreview))
		r.Post("/mcp/reconnect", h.settingsHandler(true, h.handleMCPReconnect))
		r.Get("/operations/{id}", h.settingsHandler(false, h.handleSettingsOperation))
		r.Post("/operations/{id}/cancel", h.settingsHandler(true, h.handleSettingsCancel))
		r.Get("/defaults", h.settingsHandler(false, h.handleSettingsDefaults))
	})
}

func (h *AdminHandler) settingsHandler(write bool, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.settings == nil {
			settingsUnavailable(w, r)
			return
		}
		if write {
			// Count the request until its response, not the asynchronous operation.
			// This is shared in-flight accounting, not an exclusive maintenance lock.
			done := h.busy.Begin()
			defer done()
		}
		handler(w, r)
	}
}

func writeSettingsError(w http.ResponseWriter, r *http.Request, status int, problem settingsErrorDTO) {
	outcome := audit.Failure
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		outcome = audit.Denied
	}
	audit.Outcome(r.Context(), outcome, problem.Type)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, struct {
		Error settingsErrorDTO `json:"error"`
	}{Error: problem})
}

func settingsProblem(w http.ResponseWriter, r *http.Request, status int, kind, message string) {
	writeSettingsError(w, r, status, settingsErrorDTO{Type: kind, Message: message})
}

func settingsUnavailable(w http.ResponseWriter, r *http.Request) {
	settingsProblem(w, r, http.StatusServiceUnavailable, "settings_unavailable", "Settings are unavailable; verify the service and storage state before retrying.")
}

func retiredSettingsRoute(w http.ResponseWriter, r *http.Request) {
	settingsProblem(w, r, http.StatusGone, "settings_route_retired", "This configuration endpoint was retired. Use /admin/api/settings with a revision and preview.")
}

func settingsServiceError(w http.ResponseWriter, r *http.Request, err error) {
	var safe *settings.Error
	if !errors.As(err, &safe) || safe == nil || safe.Status < 400 || safe.Status > 599 {
		settingsUnavailable(w, r)
		return
	}
	// The Settings service constructs safe typed messages. Its Field may be
	// supplied by the client, so only return recognized protocol field names.
	problem := settingsErrorDTO{Type: safe.Type, Message: safe.Message, BlockingMCP: safe.BlockingMCP}
	if isSettingsField(safe.Field) || isMCPSettingsField(safe.Field) {
		problem.Field = safe.Field
	}
	if safe.Type == "mode_unavailable" && safe.Field == "mode" {
		switch safe.Reason {
		case "platform_unavailable", "docker_not_installed", "docker_discovery_failed", "docker_unavailable", "docker_platform_unavailable", "confine_unavailable", "bwrap_unavailable", "bwrap_version_unsupported", "restricted_dependencies_unavailable", "isolation_probe_failed", "mode_support_unverified":
			problem.Reason = safe.Reason
		}
	}
	if validSettingsOperationID(safe.OperationID) {
		problem.OperationID = safe.OperationID
		audit.Update(r.Context(), func(e *audit.Event) {
			if _, exists := e.Resource["path"]; !exists {
				e.Resource["path"] = settingsRoute
			}
			target, _ := url.Parse(e.Resource["path"])
			query := target.Query()
			query.Set("operation_id", safe.OperationID)
			target.RawQuery = query.Encode()
			e.Resource["path"] = target.String()
		})
	}
	writeSettingsError(w, r, safe.Status, problem)
}

func decodeSettingsBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, settings.MaxPayloadBytes))
	var sizeError *http.MaxBytesError
	if errors.As(err, &sizeError) {
		settingsProblem(w, r, http.StatusRequestEntityTooLarge, "request_too_large", "Settings request body exceeds 1 MiB.")
		return false
	}
	body := bytes.TrimSpace(raw)
	if err == nil && utf8.Valid(raw) {
		if allowEmpty && len(body) == 0 {
			return true
		}
		if len(body) != 0 && body[0] == '{' {
			d := json.NewDecoder(bytes.NewReader(raw))
			d.DisallowUnknownFields()
			var extra json.RawMessage
			if d.Decode(dst) == nil && d.Decode(&extra) == io.EOF {
				return true
			}
		}
	}
	settingsProblem(w, r, http.StatusBadRequest, "invalid_argument", "Expected a single Settings JSON object with supported fields.")
	return false
}

func (h *AdminHandler) handleSettingsView(w http.ResponseWriter, r *http.Request) {
	view, err := h.settings.View(r.Context())
	if err != nil {
		settingsServiceError(w, r, err)
		return
	}
	out := settingsViewDTO{View: view, ComputerTemplates: config.OfficialComputerTemplates()}
	if h.executionDiagnostics != nil {
		diagnostics := h.executionDiagnostics(r.Context())
		out.Runtime = &diagnostics
		out.LanguageInventory = diagnostics.LanguageInventory
	}
	auditSettingsTarget(r, "", 0, view.Revision, "")
	audit.Outcome(r.Context(), audit.Success, "")
	writeJSON(w, http.StatusOK, out)
}

func (h *AdminHandler) decodeSettingsDraft(w http.ResponseWriter, r *http.Request) (settings.Request, bool) {
	var req settings.Request
	if !decodeSettingsBody(w, r, &req, false) {
		return settings.Request{}, false
	}
	if len(req.DefaultServers) == 0 || req.Scope != "mcp" || len(req.Changes) != 0 || h.settingsDefaults == nil {
		return req, true
	}
	// An unavailable factory provider must not prevent replay of a saved receipt.
	defaults, err := h.settingsDefaults("mcp")
	if err != nil {
		return req, true
	}
	definitions := make(map[string]*config.MCPServerCfg, len(defaults))
	for name, raw := range defaults {
		var entry *config.MCPServerCfg
		if json.Unmarshal(raw, &entry) != nil || entry == nil {
			return req, true
		}
		definitions[name] = entry
	}
	req.FactoryServers = definitions
	return req, true
}

func (h *AdminHandler) handleSettingsPreview(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeSettingsDraft(w, r)
	if !ok {
		return
	}
	auditSettingsRequest(r, req)
	var plan settings.Plan
	var err error
	if req.Scope == "apply" {
		if req.SourceRevision != 0 {
			settingsProblem(w, r, http.StatusUnprocessableEntity, "invalid_source_revision", "A source revision is only supported for settings restore.")
			return
		}
		if len(req.Changes) != 0 || len(req.Servers) != 0 || len(req.DefaultServers) != 0 {
			settingsProblem(w, r, http.StatusUnprocessableEntity, "invalid_scope", "Previewing saved settings cannot include draft changes.")
			return
		}
		plan, err = h.settings.PreviewSaved(r.Context(), req.BaseRevision, req.ApplyScope)
	} else {
		plan, err = h.settings.Preview(r.Context(), req)
	}
	if err != nil {
		settingsServiceError(w, r, err)
		return
	}
	auditSettingsPlan(r, plan)
	audit.Outcome(r.Context(), audit.Success, "")
	writeJSON(w, http.StatusOK, plan)
}

func (h *AdminHandler) handleSettingsSave(w http.ResponseWriter, r *http.Request) {
	req, ok := h.decodeSettingsDraft(w, r)
	if !ok {
		return
	}
	auditSettingsRequest(r, req)
	op, err := h.settings.Save(r.Context(), req)
	status := http.StatusOK
	if req.Apply {
		status = http.StatusAccepted
	}
	writeSettingsOperation(w, r, status, req.Scope, op, err)
}

func (h *AdminHandler) handleComputerPrepare(w http.ResponseWriter, r *http.Request) {
	var req settings.ApplyRequest
	if !decodeSettingsBody(w, r, &req, false) {
		return
	}
	result, err := h.settings.PrepareComputer(r.Context(), req)
	if err != nil {
		settingsServiceError(w, r, err)
		return
	}
	auditSettingsTarget(r, "computer", 0, req.Revision, result.ID)
	audit.Outcome(r.Context(), audit.Success, "")
	writeJSON(w, http.StatusAccepted, result)
}

func (h *AdminHandler) handleComputerPreparation(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && !decodeSettingsBody(w, r, &struct{}{}, true) {
		return
	}
	id := chi.URLParam(r, "id")
	result, err := h.settings.ComputerPreparation(id, r.Method == http.MethodPost)
	if err != nil {
		settingsServiceError(w, r, err)
		return
	}
	auditSettingsTarget(r, "computer", 0, result.Revision, id)
	audit.Outcome(r.Context(), audit.Success, "")
	writeJSON(w, http.StatusOK, result)
}

func (h *AdminHandler) handleSettingsApply(w http.ResponseWriter, r *http.Request) {
	var req settings.ApplyRequest
	if !decodeSettingsBody(w, r, &req, false) {
		return
	}
	scope := "apply"
	if req.ApplyScope == "computer" || req.ApplyScope == "restricted" || req.ApplyScope == "mode" {
		scope = req.ApplyScope
	}
	auditSettingsTarget(r, scope, 0, req.Revision, "")
	op, err := h.settings.ApplySaved(r.Context(), req)
	writeSettingsOperation(w, r, http.StatusAccepted, scope, op, err)
}

func (h *AdminHandler) handleMCPReconnectPreview(w http.ResponseWriter, r *http.Request) {
	var target settings.MCPReconnectTarget
	if !decodeSettingsBody(w, r, &target, false) {
		return
	}
	auditSettingsTarget(r, settings.MCPReconnectScope, target.BaseRevision, 0, "")
	plan, err := h.settings.PreviewMCPReconnect(target)
	if err != nil {
		settingsServiceError(w, r, err)
		return
	}
	audit.Outcome(r.Context(), audit.Success, "")
	writeJSON(w, http.StatusOK, plan)
}

func (h *AdminHandler) handleMCPReconnect(w http.ResponseWriter, r *http.Request) {
	var req settings.MCPReconnectRequest
	if !decodeSettingsBody(w, r, &req, false) {
		return
	}
	auditSettingsTarget(r, settings.MCPReconnectScope, req.BaseRevision, 0, "")
	op, err := h.settings.ReconnectMCP(r.Context(), req)
	writeSettingsOperation(w, r, http.StatusAccepted, settings.MCPReconnectScope, op, err)
}

func (h *AdminHandler) handleSettingsOperation(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !validSettingsOperationID(id) {
		settingsProblem(w, r, http.StatusNotFound, "operation_not_found", "Operation not found.")
		return
	}
	auditSettingsTarget(r, "", 0, 0, id)
	op, err := h.settings.Operation(r.Context(), id)
	writeSettingsOperation(w, r, http.StatusOK, "", op, err)
}

func (h *AdminHandler) handleSettingsCancel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !validSettingsOperationID(id) {
		settingsProblem(w, r, http.StatusNotFound, "operation_not_found", "Operation not found.")
		return
	}
	auditSettingsTarget(r, "", 0, 0, id)
	if !decodeSettingsBody(w, r, &struct{}{}, true) {
		return
	}
	op, err := h.settings.Cancel(r.Context(), id)
	writeSettingsOperation(w, r, http.StatusAccepted, "", op, err)
}

func writeSettingsOperation(w http.ResponseWriter, r *http.Request, status int, scope string, op *settings.Operation, err error) {
	if err != nil {
		settingsServiceError(w, r, err)
		return
	}
	if op == nil {
		settingsUnavailable(w, r)
		return
	}
	if op.MCPReconnect != nil {
		scope = settings.MCPReconnectScope
	} else if op.Plan.SourceRevision > 0 {
		scope = "restore"
	}
	auditSettingsRevisionTarget(r, scope, op.BaseRevision, op.TargetRevision, op.Plan.SourceRevision, op.ID)
	auditSettingsPlan(r, op.Plan)
	audit.Update(r.Context(), func(e *audit.Event) {
		switch op.Status {
		case "pending", "preparing", "draining", "restarting", "applying", "applied", "pending_restart", "failed", "interrupted", "canceled", "unavailable", "timed_out":
			e.Details["status"] = op.Status
		}
	})
	outcome := audit.Success
	if status == http.StatusAccepted {
		outcome = audit.Accepted
	}
	audit.Outcome(r.Context(), outcome, "")
	writeJSON(w, status, op)
}

func (h *AdminHandler) handleSettingsDefaults(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	scopes := query["scope"]
	if err != nil || len(scopes) != 1 || !isSettingsScope(scopes[0]) {
		settingsProblem(w, r, http.StatusUnprocessableEntity, "invalid_scope", "Select a supported settings group.")
		return
	}
	scope := scopes[0]
	auditSettingsTarget(r, scope, 0, 0, "")
	if h.settingsDefaults == nil {
		settingsUnavailable(w, r)
		return
	}
	defaults, err := h.settingsDefaults(scope)
	if err != nil {
		settingsUnavailable(w, r)
		return
	}
	// Only scoped, editable fields may be returned as a restore draft. In
	// particular, a provider cannot expose instance identity or startup paths.
	out := make(map[string]json.RawMessage)
	if scope == "mcp" {
		// The MCP scope returns a map of server definitions rather than flat
		// field paths. Restore drafts do not include credential file paths.
		current := h.settings.Desired()
		for name, value := range defaults {
			var server *config.MCPServerCfg
			if json.Unmarshal(value, &server) != nil || server == nil {
				settingsUnavailable(w, r)
				return
			}
			if adapted, ok := settings.FactoryMCPDefinition(current, *server); ok {
				server = &adapted
			}
			server.BearerTokenFile = ""
			body, err := json.Marshal(server)
			if err != nil {
				settingsUnavailable(w, r)
				return
			}
			out[name] = body
		}
	} else {
		for _, field := range settings.Fields() {
			if value, ok := defaults[field.Path]; ok && field.Scope == scope && !field.ReadOnly {
				if !json.Valid(value) {
					settingsUnavailable(w, r)
					return
				}
				out[field.Path] = value
			}
		}
	}
	audit.Outcome(r.Context(), audit.Success, "")
	writeJSON(w, http.StatusOK, out)
}

func isSettingsScope(scope string) bool {
	return scope == "mcp" || slices.ContainsFunc(settings.Fields(), func(f settings.Field) bool { return f.Scope == scope })
}

func isSettingsField(path string) bool {
	return slices.ContainsFunc(settings.Fields(), func(f settings.Field) bool { return f.Path == path })
}

func isMCPSettingsField(path string) bool {
	rest, ok := strings.CutPrefix(path, "mcpServers.")
	separator := strings.LastIndexByte(rest, '.')
	if !ok || separator < 1 || separator > 128 {
		return false
	}
	for _, c := range rest[:separator] {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-:.", c) {
			return false
		}
	}
	switch rest[separator+1:] {
	case "transport", "command", "args", "env", "url", "bearer_token_file", "enabled", "modes", "init_timeout", "call_timeout", "health_interval":
		return true
	default:
		return false
	}
}

func validSettingsOperationID(id string) bool {
	if len(id) != 32 || strings.ToLower(id) != id {
		return false
	}
	var decoded [16]byte
	_, err := hex.Decode(decoded[:], []byte(id))
	return err == nil
}

// The shared audit schema permits resource.path but doesn't yet have Settings
// metadata keys. Use a canonical target URI constructed only from known scope,
// numeric revisions and opaque operation IDs, never the actual request URI.
func auditSettingsTarget(r *http.Request, scope string, base, revision int64, id string) {
	auditSettingsRevisionTarget(r, scope, base, revision, 0, id)
}

func auditSettingsRevisionTarget(r *http.Request, scope string, base, revision, source int64, id string) {
	target := url.URL{Path: settingsRoute}
	if validSettingsOperationID(id) {
		target.Path += "/operations/" + id
	}
	query := make(url.Values)
	if scope == "apply" || scope == "restart" || scope == "restore" || scope == settings.MCPReconnectScope || isSettingsScope(scope) {
		query.Set("scope", scope)
	}
	if scope == "restore" && source > 0 {
		query.Set("source_revision", strconv.FormatInt(source, 10))
	}
	if base != 0 {
		query.Set("base_revision", strconv.FormatInt(base, 10))
	}
	if revision != 0 {
		query.Set("revision", strconv.FormatInt(revision, 10))
	}
	target.RawQuery = query.Encode()
	audit.Update(r.Context(), func(e *audit.Event) { e.Resource["path"] = target.String() })
}

func auditSettingsRequest(r *http.Request, req settings.Request) {
	auditSettingsRevisionTarget(r, req.Scope, req.BaseRevision, 0, req.SourceRevision, "")
	if req.Scope == "restore" {
		return // Restore has no inline fields; audit only server-derived changes.
	}
	paths := []string{}
	for _, field := range settings.Fields() {
		if _, ok := req.Changes[field.Path]; ok {
			paths = append(paths, field.Path)
		}
	}
	if len(req.Servers) != 0 {
		paths = append(paths, "mcpServers")
	}
	if len(paths) > 0 {
		auditSettingsFields(r, "paths", paths)
	}
}

func auditSettingsPlan(r *http.Request, plan settings.Plan) {
	paths := []string{}
	for _, change := range plan.Changes {
		if isSettingsField(change.Path) {
			paths = append(paths, change.Path)
		} else if _, unit, ok := settings.ParseMCPUnit(change.Unit); ok && strings.HasPrefix(change.Path, "mcpServers.") {
			paths = append(paths, "mcpServers.*."+unit)
		}
	}
	auditSettingsFields(r, "changed_fields", paths)
}

func auditSettingsFields(r *http.Request, key string, paths []string) {
	slices.Sort(paths)
	paths = slices.Compact(paths)
	// The shared audit serializer limits arrays to eight entries. For larger
	// groups, a newline-delimited string per bucket preserves every field name.
	if len(paths) > 8 {
		buckets := make([]string, 0, 8)
		for len(paths) != 0 {
			n := min(len(paths), 5)
			buckets = append(buckets, strings.Join(paths[:n], "\n"))
			paths = paths[n:]
		}
		paths = buckets
	}
	audit.Update(r.Context(), func(e *audit.Event) { e.Details[key] = paths })
}
