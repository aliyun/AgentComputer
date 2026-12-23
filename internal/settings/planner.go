package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/netip"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"agentcomputer/internal/config"
)

const computerPortsPath = "docker_execution.host_ports"

// Request plans carry this non-unit marker through Save's existing planning
// call. Saved-target and apply-now plans have no marker and inspect runtime.
const saveOnlyPlan = "\x00save-only"

func (s *Service) candidate(req Request) (*config.Config, map[string]bool, error) {
	if err := s.verifyRevision(req.BaseRevision); err != nil {
		return nil, nil, err
	}
	if len(req.DefaultServers) != 0 {
		if err := bindFactoryMCP(s.desired, &req); err != nil {
			return nil, nil, err
		}
	}
	o, err := object(s.desired)
	if err != nil {
		return nil, nil, safeError(err)
	}
	allowed := map[string]Field{}
	for _, f := range fields {
		if f.Scope == req.Scope && !f.ReadOnly {
			allowed[f.Path] = f
		}
	}
	if len(allowed) == 0 && req.Scope != "mcp" {
		return nil, nil, problem(422, "invalid_scope", "Select a supported settings group.")
	}
	selected := map[string]bool{}
	for path, raw := range req.Changes {
		f, ok := allowed[path]
		if !ok {
			e := problem(422, "invalid_field", "This field cannot be changed in the selected settings group.")
			if slices.ContainsFunc(fields, func(f Field) bool { return f.Path == path }) {
				e.Field = path
			}
			return nil, nil, e
		}
		var value any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if !json.Valid(raw) || d.Decode(&value) != nil || value == nil {
			return nil, nil, &Error{Status: 422, Type: "invalid_field", Message: "Enter a valid field value; null is not supported.", Field: path}
		}
		// JSON null decodes silently to zero for strings and booleans. Do
		// not turn a mistyped env value into empty or readonly into writable.
		if (path == "docker_execution.env" || path == "docker_execution.volumes") && containsNull(value) {
			return nil, nil, &Error{Status: 422, Type: "invalid_settings", Message: "Null is not supported in this field.", Field: path}
		}
		if err := validateCandidateField(path, raw); err != nil {
			return nil, nil, candidateValidationError(err)
		}
		if path == "docker_execution.template_id" {
			id, _ := value.(string)
			template, ok := config.LookupComputerTemplate(id)
			if !ok {
				return nil, nil, &Error{Status: 422, Type: "invalid_settings", Field: path, Message: "Select an official Computer template."}
			}
			setPath(o, "docker_execution.template_version", template.Version)
		}
		setPath(o, path, value)
		selected[f.Unit] = true
	}
	if _, editPorts := req.Changes[computerPortsPath]; editPorts {
		if err := linkComputerPorts(o, s.desired, selected, req.Servers); err != nil {
			return nil, nil, err
		}
	} else if len(req.Servers) > 0 && req.Scope != "mcp" {
		return nil, nil, problem(422, "invalid_scope", "MCP definitions must be edited in the MCP settings group.")
	}
	servers, _ := o["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
		o["mcpServers"] = servers
	}
	for name, entry := range req.Servers {
		_, existing := s.desired.MCPServers[name]
		_, running := s.effective.MCPServers[name]
		if name == "" || !existing && !running && !validServerName(name) {
			return nil, nil, problem(422, "invalid_server_name", "Use a nonempty MCP service identifier containing only letters, digits, underscores or hyphens.")
		}
		if entry == nil {
			delete(servers, name)
		} else {
			body, err := json.Marshal(entry)
			if err != nil {
				return nil, nil, problem(422, "invalid_server", "The MCP definition is invalid.")
			}
			var value any
			json.Unmarshal(body, &value)
			servers[name] = value
		}
		for _, part := range []string{"admission", "connection", "policy"} {
			selected["mcp:"+name+":"+part] = true
		}
	}
	body, err := json.Marshal(o)
	if err != nil {
		return nil, nil, problem(422, "invalid_settings", "Settings could not be decoded.")
	}
	c, err := decode(body, s.location)
	if err != nil {
		return nil, nil, candidateValidationError(err)
	}
	if !req.Apply {
		selected[saveOnlyPlan] = true
	}
	return c, selected, nil
}

func containsNull(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case []any:
		return slices.ContainsFunc(v, containsNull)
	case map[string]any:
		for _, item := range v {
			if containsNull(item) {
				return true
			}
		}
	}
	return false
}

// Decode each allowed edit at its known field boundary before decoding the full
// snapshot. encoding/json's nested type errors can omit collection/map context,
// and unknown-field errors are untyped strings. Neither is safe to parse for a
// field name. This uses the actual config wire types and attributes any decoding
// failure only to the submitted, allowlisted field (not an env or runtime key).
func validateCandidateField(path string, raw json.RawMessage) error {
	boundary := map[string]any{}
	setPath(boundary, path, raw)
	body, err := json.Marshal(boundary)
	if err == nil {
		var c config.Config
		d := json.NewDecoder(bytes.NewReader(body))
		d.DisallowUnknownFields()
		err = d.Decode(&c)
	}
	if err != nil {
		return &config.ValidationError{Field: path, Message: "Enter a value of the expected field type without unknown nested fields."}
	}
	return nil
}

func candidateValidationError(err error) *Error {
	e := problem(422, "invalid_settings", "The settings are invalid or conflict with protected paths, ports or associated services.")
	var validation *config.ValidationError
	if errors.As(err, &validation) {
		e.Field, e.Message = validation.Field, validation.Message
	}
	return e
}

func FactoryMCPDefinition(current *config.Config, factory config.MCPServerCfg) (config.MCPServerCfg, bool) {
	if factory.BearerTokenFile == "" {
		return factory, true
	}
	token := filepath.Join(current.DockerExecution.StateDir, "api-token")
	endpoint, err := config.ComputerMCPEndpoint(current.DockerExecution.Ports)
	if factory.Transport != "streamable-http" || factory.BearerTokenFile != token || err != nil || endpoint == "" {
		return config.MCPServerCfg{}, false
	}
	factory.URL = endpoint
	return factory, true
}

func bindFactoryMCP(current *config.Config, req *Request) error {
	invalid := problem(422, "invalid_settings", "Restore only the current factory definitions; reload defaults before saving.")
	if req.Scope != "mcp" || len(req.Changes) != 0 {
		return invalid
	}
	if req.FactoryServers == nil {
		return problem(503, "settings_unavailable", "Factory settings are unavailable; verify the service and storage state before retrying.")
	}
	entries := maps.Clone(req.Servers)
	seen := make(map[string]bool, len(req.DefaultServers))
	for _, name := range req.DefaultServers {
		given, factory := entries[name], req.FactoryServers[name]
		if seen[name] || given == nil || factory == nil {
			return invalid
		}
		seen[name] = true
		bound, ok := FactoryMCPDefinition(current, *factory)
		if !ok {
			return problem(422, "factory_mcp_unavailable", "Restore a loopback Computer MCP port mapping before restoring the factory Computer service.")
		}
		public := bound
		public.BearerTokenFile = ""
		if !reflect.DeepEqual(*given, public) {
			return invalid
		}
		entries[name] = &bound
	}
	req.Servers = entries
	return nil
}

func validServerName(name string) bool {
	if len(name) == 0 || len(name) > 128 {
		return false
	}
	for _, c := range name {
		if c != '_' && c != '-' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func linkComputerPorts(o map[string]any, old *config.Config, selected map[string]bool, explicit map[string]*config.MCPServerCfg) error {
	invalidPorts := &Error{Status: 422, Type: "invalid_settings", Field: computerPortsPath, Message: "Use distinct host port numbers from 1 through 65535."}
	var hostPorts config.ComputerHostPorts
	body, _ := json.Marshal(getPath(o, computerPortsPath))
	if err := json.Unmarshal(body, &hostPorts); err != nil {
		return invalidPorts
	}
	ports, err := hostPorts.Bindings()
	if err != nil {
		return candidateValidationError(err)
	}
	after, err := config.ComputerMCPEndpoint(ports)
	if err != nil {
		return invalidPorts
	}
	before, names, err := config.ComputerMCPAssociations(old)
	if err != nil {
		return invalidPorts
	}
	for name := range explicit {
		if before == "" || after != "" || !slices.Contains(names, name) {
			return problem(422, "invalid_scope", "Only MCP definitions associated with a removed Computer port mapping may be edited in this settings group.")
		}
	}
	if before == after {
		return nil
	}
	servers, _ := o["mcpServers"].(map[string]any)
	for _, name := range names {
		if after == "" {
			if _, provided := explicit[name]; !provided {
				return &Error{Status: 422, Type: "associated_mcp_required", Field: computerPortsPath, Message: "Removing the Computer MCP port requires explicitly removing or reconfiguring each associated MCP service in the same request."}
			}
			continue
		}
		if server, ok := servers[name].(map[string]any); ok {
			server["url"] = after
			selected["mcp:"+name+":connection"] = true
		}
	}
	return nil
}

func ModeMCPBlockers(current, target *config.Config, pending []string) []MCPModeBlocker {
	if current.Mode == target.Mode {
		return nil
	}
	blocked := map[string]string{}
	for _, cfg := range []*config.Config{current, target} {
		_, associated, _ := config.ComputerMCPAssociations(cfg)
		for name, entry := range cfg.MCPServers {
			if entry.IsEnabled() && (!entry.AppliesToMode(target.Mode) || target.Mode != config.ExecModeDocker && slices.Contains(associated, name)) {
				blocked[name] = "enabled"
			}
		}
	}
	for _, name := range pending {
		if blocked[name] == "" {
			blocked[name] = "pending_cleanup"
		}
	}
	return sortedMCPBlockers(blocked)
}

func sortedMCPBlockers(blocked map[string]string) []MCPModeBlocker {
	var blockers []MCPModeBlocker
	for name, reason := range blocked {
		blockers = append(blockers, MCPModeBlocker{Server: name, Reason: reason})
	}
	slices.SortFunc(blockers, func(a, b MCPModeBlocker) int { return strings.Compare(a.Server, b.Server) })
	return blockers
}

func MCPModeError(blockers []MCPModeBlocker) error {
	if len(blockers) == 0 {
		return nil
	}
	return &Error{Status: 409, Type: "mcp_mode_blocked", Field: "mode", BlockingMCP: blockers,
		Message: "Disable and apply the blocking MCP services, then wait for existing calls and connection cleanup before switching execution mode."}
}

func modePlanError(plan Plan) error {
	for _, group := range plan.Groups {
		if err := MCPModeError(group.BlockingMCP); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) modeMCPBlockers(target *config.Config, observed *RuntimeState) []MCPModeBlocker {
	if s.effective.Mode == target.Mode {
		return nil
	}
	var pending []string
	if observed != nil {
		pending = slices.Clone(observed.MCPPendingCleanup)
	}
	blocked := map[string]string{}
	for _, boundary := range s.resources {
		name, admission := mcpAdmissionName(boundary.key)
		if boundary.kind == mcpReplacementKind {
			name, admission = boundary.replacementName(), true
		}
		if !admission {
			continue
		}
		if !boundary.cleanupComplete {
			pending = append(pending, name)
		} else if boundary.kind == "inapplicable" {
			blocked[name] = "pending_disable"
		}
	}
	for _, blocker := range ModeMCPBlockers(s.effective, target, pending) {
		blocked[blocker.Server] = blocker.Reason
	}
	return sortedMCPBlockers(blocked)
}

func (s *Service) manualMCPRetirement(unit string, target *config.Config) bool {
	name, part, mcp := ParseMCPUnit(unit)
	entry, present := target.MCPServers[name]
	boundary, exists := s.resources[unit]
	return mcp && part == "admission" && exists && boundary.kind == "inapplicable" && boundary.cleanupComplete && (!present || !entry.IsEnabled())
}

func (s *Service) inspectPlanRuntime() *RuntimeState {
	if s.runtime == nil {
		return nil
	}
	state := s.runtime.Inspect()
	return &state
}

func (s *Service) makePlan(c *config.Config, selected map[string]bool, base int64) Plan {
	var state *RuntimeState
	if !selected[saveOnlyPlan] {
		state = s.inspectPlanRuntime()
	}
	return s.planWithState(c, selected, base, state)
}

func (s *Service) planWithState(c *config.Config, selection map[string]bool, base int64, observed *RuntimeState) Plan {
	plan := Plan{BaseRevision: base, Changes: []Change{}, Groups: []Group{}}
	// Computer linkage adds units below. Keep the input unchanged so explicit
	// previews and offline persistence can use the same selection.
	selected := make(map[string]bool, len(selection))
	for unit, include := range selection {
		if unit != saveOnlyPlan {
			selected[unit] = include
		}
	}
	state := RuntimeState{}
	if observed != nil {
		state = *observed
	}
	modeChanged := selected["mode"] && s.effective.Mode != c.Mode
	if modeChanged && c.IsDockerMode() && !selection[saveOnlyPlan] {
		selected["computer_creation"] = true
		selected["computer_idle"] = true
	}
	oldCreation, _ := project(s.effective, "computer_creation")
	newCreation, _ := project(c, "computer_creation")
	targetDocker := s.effective.IsDockerMode()
	if modeChanged {
		targetDocker = c.IsDockerMode()
	}
	if !targetDocker && !selection[saveOnlyPlan] && selected["computer_creation"] {
		delete(selected, "computer_creation")
		delete(selected, "computer_idle")
		oldEndpoint, names, _ := config.ComputerMCPAssociations(s.effective)
		newEndpoint, newNames, _ := config.ComputerMCPAssociations(c)
		if oldEndpoint != newEndpoint {
			for _, name := range names {
				if slices.Contains(newNames, name) {
					delete(selected, "mcp:"+name+":connection")
				}
			}
		}
	}
	creationChanged := selected["computer_creation"] && !bytes.Equal(oldCreation, newCreation)
	var effectiveComputerMCP []string
	computerMCP := map[string]bool{}
	if creationChanged || modeChanged {
		_, effectiveComputerMCP, _ = config.ComputerMCPAssociations(s.effective)
	}
	if creationChanged {
		oldEndpoint, _ := config.ComputerMCPEndpoint(s.effective.DockerExecution.Ports)
		newEndpoint, newNames, _ := config.ComputerMCPAssociations(c)
		oldNames := effectiveComputerMCP
		for _, name := range newNames {
			computerMCP[name] = true
		}
		for _, name := range oldNames {
			remainsAssociated := computerMCP[name]
			computerMCP[name] = true
			if oldEndpoint != newEndpoint {
				// A saved port change still needs its linked connection when
				// a later Computer edit applies the whole creation unit.
				selected["mcp:"+name+":connection"] = true
				if !remainsAssociated {
					// Carry the full explicit removal or replacement, rather than
					// applying its connection under the old admission rules.
					selected["mcp:"+name+":admission"] = true
					selected["mcp:"+name+":policy"] = true
				}
			}
		}
	}
	before, _ := object(s.desired)
	after, _ := object(c)
	strategies := map[string]string{}
	for _, f := range fields {
		if !reflect.DeepEqual(getPath(before, f.Path), getPath(after, f.Path)) {
			plan.Changes = append(plan.Changes, Change{Path: f.Path, Strategy: f.Strategy, Unit: f.Unit, Sensitive: f.Sensitive})
		}
		if strategies[f.Unit] == "" || f.Strategy == "R" || f.Strategy == "C" {
			strategies[f.Unit] = f.Strategy
		}
	}
	for key := range selected {
		name, part, ok := ParseMCPUnit(key)
		if !ok {
			continue
		}
		x, _ := project(s.desired, key)
		y, _ := project(c, key)
		strategy := "R"
		if part == "policy" {
			strategy = "H"
		}
		strategies[key] = strategy
		if string(x) != string(y) {
			plan.Changes = append(plan.Changes, Change{Path: "mcpServers." + name + "." + part, Strategy: strategy, Unit: key, Sensitive: part == "connection"})
		}
	}
	_, canPrepare := s.runtime.(ComputerImagePreparer)
	prepareCreation := canPrepare && creationChanged && targetDocker && !selection[saveOnlyPlan]
	groups := map[string]*Group{}
	for unit, include := range selected {
		if !include {
			continue
		}
		a, _ := project(s.effective, unit)
		b, _ := project(c, unit)
		name, _, mcp := ParseMCPUnit(unit)
		if string(a) == string(b) && unit != "mode" && !s.manualMCPRetirement(unit, c) {
			continue
		}
		if unit == "mode" && s.effective.Mode == c.Mode {
			continue
		}
		strategy := strategies[unit]
		if unit == "execution_specs" && (!c.ExecutionSpecs.LocalRestricted.Enabled || s.effective.ExecutionSpecs.LocalRestricted.Enabled) {
			strategy = "H"
		}
		key := unit
		if mcp {
			key = "mcp:" + name
			entry := c.MCPServers[name]
			modeDependency := modeChanged && entry.AppliesToMode(s.effective.Mode) != entry.AppliesToMode(c.Mode)
			if modeDependency || computerMCP[name] {
				key = "environment"
			}
		}
		if unit == "mode" || unit == "computer_creation" {
			key = "environment"
		}
		g := groups[key]
		if g == nil {
			g = &Group{Key: key, Units: []string{}, Warnings: []string{}, Strategy: strategy}
			groups[key] = g
		}
		g.Units = append(g.Units, unit)
		if strategy == "R" || strategy == "C" {
			g.Strategy = strategy
		}
		if !mcp {
			g.Active += state.Active[unit]
		}
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	mcpActivity := map[string]int{}
	for _, key := range keys {
		g := groups[key]
		sort.Strings(g.Units)
		if key == "environment" && !slices.Contains(g.Units, "mode") {
			// Environment updates quiesce default execution even for a
			// creation-only change.
			g.Active += state.Active["mode"]
		}
		g.AffectedMCP = affectedMCP(g, s.effective, c, effectiveComputerMCP, modeChanged, creationChanged)
		if g.Strategy == "R" {
			for _, name := range g.AffectedMCP {
				active := state.Active["mcp:"+name]
				g.Active += active
				mcpActivity[name] = active
			}
		}
		g.Confirmation = g.Strategy == "R" || g.Strategy == "C"
		if g.Strategy == "R" {
			g.Warnings = append(g.Warnings, "New requests in the affected scope are paused while existing work drains; no tasks are forcibly terminated.")
		}
		g.describeImpact(s.effective, c, observed, effectiveComputerMCP, computerMCP, prepareCreation)
		if slices.Contains(g.Units, "mode") {
			g.BlockingMCP = s.modeMCPBlockers(c, observed)
		}
		if key == "environment" && modeChanged && c.Mode == config.ExecModeLocal {
			g.Warnings = append(g.Warnings, "Direct local execution has no execution isolation.")
		}
		if g.Strategy == "C" {
			g.Warnings = append(g.Warnings, "This change requires an explicitly authorized next startup; saving alone does not restart the service.")
		}
		if key == "restricted_policy" {
			g.Warnings = append(g.Warnings, "Shared defaults affect both local-restricted execution and request-level execution specifications. Explicit requests retain their supported overrides.")
			if !s.effective.IsLocalRestrictedMode() && s.effective.ExecutionSpecs.LocalRestricted.Enabled {
				g.Warnings = append(g.Warnings, "Request-level execution specifications use this policy even though the default execution mode does not.")
			}
		}
		plan.Groups = append(plan.Groups, *g)
	}
	plan.PrepareComputer = prepareCreation
	sort.Slice(plan.Changes, func(i, j int) bool { return plan.Changes[i].Path < plan.Changes[j].Path })
	body, _ := encode(c)
	if prepareCreation {
		plan.Confirmation = digest([]any{base, string(body), preparationPlanKey(plan)})
	} else {
		plan.Confirmation = digest(struct {
			Revision    int64
			Config      string
			SaveOnly    bool
			Groups      []Group
			MCPActivity map[string]int
		}{base, string(body), selection[saveOnlyPlan], plan.Groups, mcpActivity})
	}
	return plan
}

func affectedMCP(g *Group, old, target *config.Config, oldComputerMCP []string, modeChanged, creationChanged bool) []string {
	names := map[string]bool{}
	for _, unit := range g.Units {
		if name, _, ok := ParseMCPUnit(unit); ok {
			names[name] = true
		}
	}
	if g.Key == "environment" {
		if modeChanged {
			for name, entry := range old.MCPServers {
				if entry.IsEnabled() && entry.AppliesToMode(old.Mode) != entry.AppliesToMode(target.Mode) {
					names[name] = true
				}
			}
		}
		for _, name := range oldComputerMCP {
			entry := old.MCPServers[name]
			managedBindingChanges := modeChanged && old.IsDockerMode() != target.IsDockerMode() && entry.AppliesToMode(config.ExecModeDocker)
			if entry.IsEnabled() && (managedBindingChanges || creationChanged && entry.AppliesToMode(old.Mode)) {
				names[name] = true
			}
		}
	}
	var out []string
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func observedComputer(mode string, state *RuntimeState) ComputerState {
	if state == nil || state.ComputerID != "" && (!state.ComputerExists || !resourceID(state.ComputerID)) {
		return ComputerStateUnverified
	}
	if !state.ComputerExists {
		return ComputerStateOnDemand
	}
	if mode != config.ExecModeDocker {
		return ComputerStateRetained
	}
	return ComputerStatePresent
}

func (g *Group) describeImpact(old, target *config.Config, observed *RuntimeState, oldComputerMCP []string, computerMCP map[string]bool, prepareCreation bool) {
	computer := observedComputer(old.Mode, observed)
	desiredMode := old.Mode
	creationChanged := slices.Contains(g.Units, "computer_creation")
	modeChanged := slices.Contains(g.Units, "mode")
	if modeChanged {
		desiredMode = target.Mode
	}
	deps := map[Dependency]bool{}
	if g.Key == "environment" {
		g.CurrentMode, g.TargetMode = old.Mode, desiredMode
		if creationChanged || old.IsDockerMode() || desiredMode == config.ExecModeDocker {
			g.ComputerState = computer
		}
		if modeChanged && desiredMode == config.ExecModeDocker || creationChanged && computer != ComputerStateOnDemand {
			deps[DependencyDocker], deps[DependencyComputerLock] = true, true
		}
		if creationChanged {
			if observed != nil {
				g.ComputerID = observed.ComputerID
				if computer == ComputerStateUnverified {
					// Preserve the runtime's fail-closed marker without ever
					// emitting arbitrary inventory output into an operation.
					g.ComputerID = string(ComputerStateUnverified)
				}
			}
			if prepareCreation {
				deps[DependencyDocker], deps[DependencyComputerLock], deps[DependencyComputerImage] = true, true, true
			}
			if computer == ComputerStateOnDemand {
				if prepareCreation {
					g.Warnings = append(g.Warnings, "No Computer was observed. After image preparation and confirmation, a new Computer will be created and started.")
				} else {
					g.Warnings = append(g.Warnings, "No Computer was observed. The new policy will be used when a Computer is created on demand.")
				}
			} else {
				deps[DependencyComputerImage] = true
				switch target.DockerExecution.Network {
				case "", "bridge", "host", "none":
				default:
					deps[DependencyComputerNetwork] = true
				}
				g.Warnings = append(g.Warnings, "Computer replacement may interrupt direct browser and desktop sessions and discard the writable container layer, even when active task count is zero. Mounted data is not moved or deleted.")
			}
			if computer == ComputerStateRetained {
				g.Warnings = append(g.Warnings, "A Computer is retained outside the default execution mode and still needs maintenance for this change.")
			}
			if computer == ComputerStateUnverified && observed != nil {
				g.Warnings = append(g.Warnings, "Current Computer state could not be verified. The runtime must verify ownership and identity before changing it.")
			}
			if bindingsOverlapListener(target.DockerExecution.Ports, old.HTTP) {
				g.warnPortConflict(PortConflictCurrentListener, "A target Computer port overlaps the current Agent Computer HTTP listener. Move the listener before applying the Computer settings.")
			}
			if computer != ComputerStateOnDemand && widensComputerBinding(old.DockerExecution.Ports, target.DockerExecution.Ports) {
				g.warnPortConflict(PortConflictWidenedBinding, "A target wildcard Computer port overlaps a narrower current Computer binding. The old binding may prevent replacement preflight.")
			}
		} else if modeChanged && old.IsDockerMode() && desiredMode != config.ExecModeDocker && computer == ComputerStatePresent {
			g.Warnings = append(g.Warnings, "Switching the default execution mode does not remove the existing Computer or release its published ports.")
		}
	}
	if modeChanged && desiredMode == config.ExecModeLocalRestricted || g.Key == "restricted_program" ||
		g.Key == "restricted_policy" && (old.IsLocalRestrictedMode() || old.ExecutionSpecs.LocalRestricted.Enabled) ||
		g.Key == "execution_specs" && g.Strategy == "R" {
		deps[DependencyConfine], deps[DependencyBubblewrap] = true, true
	}
	switch g.Key {
	case "computer_pull", "computer_idle", "computer_languages":
		g.ComputerState = computer
		if computer == ComputerStateRetained {
			g.Warnings = append(g.Warnings, "A Computer is retained outside the default execution mode. This policy change does not replace it.")
		}
	case "execution_specs":
		if g.Strategy == "R" {
			deps[DependencyExecutionJournal] = true
		}
	case "listener":
		deps[DependencyHTTPListener] = true
		if target.HTTP.Port == 0 {
			g.Warnings = append(g.Warnings, "The target HTTP port is assigned dynamically. A managed restart requires a fixed port.")
		}
		if old.HTTP != target.HTTP && bindingsOverlapListener(old.DockerExecution.Ports, target.HTTP) {
			g.ComputerState = computer
			g.warnPortConflict(PortConflictCurrentComputer, "The target HTTP listener overlaps current Computer port settings. Move the Computer binding before authorizing the listener change if possible.")
		}
	case "logging":
		if target.LogFile != "" || target.AuditLogFile != "" {
			deps[DependencyLogDestination] = true
		}
	}
	if g.Strategy == "R" {
		// Derive requirements from what this group actually publishes, not
		// unrelated drafts which happen to be in the desired snapshot.
		for _, name := range g.AffectedMCP {
			if g.Key == "environment" && (computerMCP[name] || slices.Contains(oldComputerMCP, name)) {
				deps[DependencyComputerMCP] = true
			}
			entry, exists := old.MCPServers[name]
			incoming, wanted := target.MCPServers[name]
			prefix := "mcp:" + name + ":"
			if slices.Contains(g.Units, prefix+"connection") {
				entry.Transport, entry.BearerTokenFile = incoming.Transport, incoming.BearerTokenFile
				exists = wanted
			}
			if slices.Contains(g.Units, prefix+"admission") {
				entry.Enabled, entry.Modes, exists = incoming.Enabled, incoming.Modes, wanted
			}
			if !exists || !entry.IsEnabled() || !entry.AppliesToMode(desiredMode) {
				continue
			}
			switch entry.Transport {
			case "stdio":
				deps[DependencyMCPExecutable] = true
			case "streamable-http":
				deps[DependencyMCPEndpoint] = true
				if entry.BearerTokenFile != "" {
					deps[DependencyMCPTokenFile] = true
				}
			}
		}
	}
	for dep := range deps {
		g.RequiredDependencies = append(g.RequiredDependencies, dep)
	}
	slices.Sort(g.RequiredDependencies)
}

func (g *Group) warnPortConflict(conflict PortConflict, warning string) {
	g.PortConflicts = append(g.PortConflicts, conflict)
	g.Warnings = append(g.Warnings, warning)
}

// Inspect only configured TCP bind points. The runtime owns real port checks
// at apply/restart, so preview does not resolve DNS, dial or reserve any port.
func bindingsOverlapListener(mappings []string, listener config.HTTPConfig) bool {
	if listener.Port < 1 || listener.Port > 65535 {
		return false
	}
	host := strings.Trim(strings.TrimSpace(listener.Addr), "[]")
	ip, _ := netip.ParseAddr(host)
	for _, mapping := range mappings {
		bind, port := computerBinding(mapping)
		if port != uint16(listener.Port) {
			continue
		}
		if bind.IsUnspecified() {
			return true
		}
		if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
			if bind.IsLoopback() {
				return true
			}
		} else if !ip.IsValid() || ip.IsUnspecified() || ip.Unmap() == bind {
			// Unknown hostnames are treated conservatively; never resolve them.
			return true
		}
	}
	return false
}

func widensComputerBinding(old, target []string) bool {
	for _, value := range target {
		bind, port := computerBinding(value)
		if port == 0 || !bind.IsUnspecified() {
			continue
		}
		for _, current := range old {
			oldBind, oldPort := computerBinding(current)
			if oldPort == port && !oldBind.IsUnspecified() {
				return true
			}
		}
	}
	return false
}

func computerBinding(mapping string) (netip.Addr, uint16) {
	host, rest, _ := strings.Cut(mapping, ":")
	port, _, _ := strings.Cut(rest, ":")
	ip, _ := netip.ParseAddr(host)
	n, _ := strconv.ParseUint(port, 10, 16)
	return ip, uint16(n)
}

func (s *Service) Preview(ctx context.Context, req Request) (Plan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return Plan{}, err
	}
	if req.ApplyScope != "" {
		return Plan{}, problem(422, "invalid_scope", "An apply scope is only supported for saved settings.")
	}
	if req.Scope == "restore" {
		_, plan, err := s.planRestore(ctx, req)
		return plan, err
	}
	if req.SourceRevision != 0 {
		return Plan{}, unexpectedSourceRevision()
	}
	c, selected, err := s.candidate(req)
	if err != nil {
		return Plan{}, err
	}
	// Read-only previews can show the current impact even for a save-only
	// request. Its confirmation authorizes only the persisted target and
	// linked edits, not whatever runtime effect this observation describes.
	plan := s.planWithState(c, selected, s.revision, s.inspectPlanRuntime())
	if err := s.validateModeTarget(ctx, c, plan, req.Apply); err != nil {
		return Plan{}, err
	}
	if err := s.validateCandidate(ctx, c, plan); err != nil {
		return Plan{}, err
	}
	plan.RequiresConfirmation = plan.RequiresConfirmation || len(req.DefaultServers) != 0
	if selected[saveOnlyPlan] {
		plan.Confirmation = s.planWithState(c, selected, s.revision, nil).Confirmation
	}
	return plan, nil
}

func confirmationRequired(plan Plan) bool {
	for _, g := range plan.Groups {
		if g.Confirmation {
			return true
		}
	}
	return false
}

func (s *Service) PreviewSaved(ctx context.Context, revision int64, scope string) (Plan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return Plan{}, err
	}
	if err := s.verifyRevision(revision); err != nil {
		return Plan{}, err
	}
	plan, err := s.planSaved(scope)
	if err != nil {
		return Plan{}, err
	}
	if err := s.validateModeTarget(ctx, s.desired, plan, true); err != nil {
		return Plan{}, err
	}
	if err := s.validateCandidate(ctx, s.desired, plan); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

func (s *Service) planSaved(scope string) (Plan, error) {
	selected := map[string]bool{}
	switch scope {
	case "":
		for _, key := range unitKeys(s.desired) {
			selected[key] = key != "identity"
		}
		for name := range s.effective.MCPServers {
			for _, part := range []string{"admission", "connection", "policy"} {
				selected["mcp:"+name+":"+part] = true
			}
		}
	case "computer", "restricted", "mode":
		for _, f := range fields {
			if f.Scope == scope && !f.ReadOnly {
				selected[f.Unit] = true
			}
		}
	default:
		return Plan{}, problem(422, "invalid_scope", "Select a supported settings group.")
	}
	plan := s.makePlan(s.desired, selected, s.revision)
	if scope != "" && len(plan.Groups) == 0 {
		return Plan{}, problem(422, "no_changes", "There are no saved changes to apply in this group.")
	}
	included := map[string]bool{}
	for _, group := range plan.Groups {
		for _, unit := range group.Units {
			included[unit] = true
		}
	}
	old, _ := object(s.effective)
	target, _ := object(s.desired)
	for _, f := range fields {
		if included[f.Unit] && !reflect.DeepEqual(getPath(old, f.Path), getPath(target, f.Path)) {
			plan.Changes = append(plan.Changes, Change{Path: f.Path, Strategy: f.Strategy, Unit: f.Unit, Sensitive: f.Sensitive})
		}
	}
	for _, group := range plan.Groups {
		for _, unit := range group.Units {
			if name, part, ok := ParseMCPUnit(unit); ok {
				strategy := "R"
				if part == "policy" {
					strategy = "H"
				}
				plan.Changes = append(plan.Changes, Change{Path: "mcpServers." + name + "." + part, Strategy: strategy, Unit: unit, Sensitive: part == "connection"})
			}
		}
	}
	sort.Slice(plan.Changes, func(i, j int) bool { return plan.Changes[i].Path < plan.Changes[j].Path })
	if scope != "" {
		plan.RequiresConfirmation = true
		plan.Confirmation = digest([]string{scope, plan.Confirmation})
	}
	return plan, nil
}

func validIdempotencyKey(key string) bool {
	if len(key) < 1 || len(key) > 128 {
		return false
	}
	for _, c := range key {
		if c < 33 || c > 126 {
			return false
		}
	}
	return true
}

func (s *Service) busyError() error {
	if s.active != nil {
		e := problem(409, "maintenance_busy", "A settings operation is already running; wait for it to finish and preview again.")
		e.OperationID = s.active.ID
		return e
	}
	// Inspect may query Docker. Check the local gate independently so even
	// saving a linked draft never probes or acquires runtime resources.
	if gate, ok := s.runtime.(RuntimeMaintenance); ok && gate.MaintenanceBusy() {
		return problem(409, "maintenance_busy", "An instance maintenance operation is running.")
	}
	return nil
}

func invalidConfirmation() error {
	return problem(409, "preview_expired", "The target or runtime impact changed; preview again and confirm the current impact.")
}

func revisionSource(revision int64) string { return "settings:" + strconv.FormatInt(revision, 10) }
