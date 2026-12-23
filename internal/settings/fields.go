package settings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"agentcomputer/internal/config"
)

var fields = []Field{
	{Path: "transport", Scope: "system", Strategy: "M", Unit: "identity", ReadOnly: true},
	{Path: "mode", Scope: "mode", Strategy: "R", Unit: "mode"},
	{Path: "log_file", Scope: "system", Strategy: "C", Unit: "logging"},
	{Path: "audit_log_file", Scope: "system", Strategy: "C", Unit: "logging"},
	{Path: "http.addr", Scope: "system", Strategy: "C", Unit: "listener"},
	{Path: "http.port", Scope: "system", Strategy: "C", Unit: "listener"},
	{Path: "auth.admin_origin", Scope: "system", Strategy: "C", Unit: "listener"},
	{Path: "auth.token_path", Scope: "system", Strategy: "M", Unit: "identity", ReadOnly: true},
	{Path: "disabled_tools", Scope: "tools", Strategy: "H", Unit: "tools"},
	{Path: "filesystem.enabled", Scope: "filesystem", Strategy: "H", Unit: "filesystem"},
	{Path: "filesystem.allowed_directories", Scope: "filesystem", Strategy: "H", Unit: "filesystem"},
	{Path: "filesystem.max_upload_size", Scope: "filesystem", Strategy: "H", Unit: "filesystem"},
	{Path: "restricted_execution.binary_path", Scope: "restricted", Strategy: "C", Unit: "restricted_program"},
	{Path: "restricted_execution.bwrap_path", Scope: "restricted", Strategy: "C", Unit: "restricted_program"},
	{Path: "restricted_execution.network", Scope: "restricted", Strategy: "H", Unit: "restricted_policy"},
	{Path: "restricted_execution.readonly_paths", Scope: "restricted", Strategy: "H", Unit: "restricted_policy"},
	{Path: "restricted_execution.writable_paths", Scope: "restricted", Strategy: "H", Unit: "restricted_policy"},
	{Path: "restricted_execution.hidden_paths", Scope: "restricted", Strategy: "H", Unit: "restricted_policy"},
	{Path: "execution_specs.local_restricted.enabled", Scope: "execution_specs", Strategy: "R", Unit: "execution_specs"},
	{Path: "execution_specs.max_active_executions", Scope: "execution_specs", Strategy: "H", Unit: "execution_specs"},
	{Path: "execution_specs.state_dir", Scope: "execution_specs", Strategy: "M", Unit: "identity", ReadOnly: true},
	{Path: "execution_specs.runtime_dir", Scope: "execution_specs", Strategy: "M", Unit: "identity", ReadOnly: true},
	{Path: "docker_execution.idle_timeout", Scope: "computer", Strategy: "H", Unit: "computer_idle"},
	{Path: "docker_execution.template_id", Scope: "computer", Strategy: "R", Unit: "computer_creation"},
	{Path: "docker_execution.template_version", Scope: "computer", Strategy: "R", Unit: "computer_creation", ReadOnly: true},
	{Path: "docker_execution.memory", Scope: "computer", Strategy: "R", Unit: "computer_creation"},
	{Path: "docker_execution.cpus", Scope: "computer", Strategy: "R", Unit: "computer_creation"},
	{Path: "docker_execution.host_ports", Scope: "computer", Strategy: "R", Unit: "computer_creation"},
	{Path: "docker_execution.volumes", Scope: "computer", Strategy: "R", Unit: "computer_creation"},
	{Path: "docker_execution.env", Scope: "computer", Strategy: "R", Unit: "computer_creation", Sensitive: true},
	{Path: "docker_execution.state_dir", Scope: "computer", Strategy: "M", Unit: "identity", ReadOnly: true},
}

func Fields() []Field { return append([]Field{}, fields...) }

func coldUnit(unit string) bool {
	for _, field := range fields {
		if field.Unit == unit && field.Strategy == "C" {
			return true
		}
	}
	return false
}

func DefaultValues(c *config.Config, scope string) (map[string]json.RawMessage, error) {
	o, err := object(c)
	if err != nil {
		return nil, safeError(err)
	}
	out := map[string]json.RawMessage{}
	if scope == "mcp" {
		servers, _ := o["mcpServers"].(map[string]any)
		for name, entry := range servers {
			body, err := json.Marshal(entry)
			if err != nil {
				return nil, safeError(err)
			}
			out[name] = body
		}
		return out, nil
	}
	for _, f := range fields {
		if f.Scope != scope || f.ReadOnly {
			continue
		}
		body, err := json.Marshal(getPath(o, f.Path))
		if err != nil {
			return nil, safeError(err)
		}
		out[f.Path] = body
	}
	if len(out) == 0 {
		return nil, problem(422, "invalid_scope", "Select a supported settings group.")
	}
	return out, nil
}

func encode(c *config.Config) ([]byte, error) {
	return config.EncodeBusinessSnapshot(c)
}

func decode(body []byte, l Location) (*config.Config, error) {
	if len(body) == 0 || len(body) > MaxPayloadBytes {
		return nil, fmt.Errorf("invalid settings payload size")
	}
	return config.DecodeBusinessSnapshot(body, config.StartupLocation{DatabasePath: l.DatabasePath, SecretsKeyPath: l.KeyPath})
}

func object(c *config.Config) (map[string]any, error) {
	body, err := encode(c)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	err = d.Decode(&out)
	return out, err
}

func getPath(o map[string]any, path string) any {
	parts := strings.Split(path, ".")
	for _, key := range parts[:len(parts)-1] {
		next, ok := o[key].(map[string]any)
		if !ok {
			return nil
		}
		o = next
	}
	return o[parts[len(parts)-1]]
}

func setPath(o map[string]any, path string, value any) {
	parts := strings.Split(path, ".")
	for _, key := range parts[:len(parts)-1] {
		next, ok := o[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			o[key] = next
		}
		o = next
	}
	o[parts[len(parts)-1]] = value
}

func unitKeys(c *config.Config) []string {
	seen := map[string]bool{}
	for _, f := range fields {
		seen[f.Unit] = true
	}
	for name := range c.MCPServers {
		for _, part := range []string{"admission", "connection", "policy"} {
			seen["mcp:"+name+":"+part] = true
		}
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func ParseMCPUnit(unit string) (name, part string, ok bool) {
	rest, prefixed := strings.CutPrefix(unit, "mcp:")
	last := strings.LastIndexByte(rest, ':')
	if !prefixed || last < 0 {
		return "", "", false
	}
	name, part = rest[:last], rest[last+1:]
	return name, part, part == "admission" || part == "connection" || part == "policy"
}

func project(c *config.Config, unit string) ([]byte, error) {
	o, err := object(c)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if name, part, ok := ParseMCPUnit(unit); ok {
		servers, _ := o["mcpServers"].(map[string]any)
		raw, exists := servers[name].(map[string]any)
		out["name"], out["deleted"] = name, !exists
		if exists {
			keys := []string{"transport", "command", "args", "env", "url", "bearer_token_file"}
			switch part {
			case "admission":
				keys = []string{"enabled", "modes"}
			case "policy":
				keys = []string{"call_timeout", "init_timeout", "health_interval"}
			case "connection":
			default:
				return nil, fmt.Errorf("invalid unit")
			}
			definition := map[string]any{}
			for _, key := range keys {
				if value, ok := raw[key]; ok {
					definition[key] = value
				}
			}
			out["definition"] = definition
		}
	} else {
		found := false
		for _, f := range fields {
			if f.Unit == unit {
				setPath(out, f.Path, getPath(o, f.Path))
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("invalid unit")
		}
	}
	return json.Marshal(out)
}

func mergeConfigUnits(current, target *config.Config, units []string, l Location) (*config.Config, error) {
	o, err := object(current)
	if err != nil {
		return nil, err
	}
	for _, unit := range units {
		body, err := project(target, unit)
		if err != nil {
			return nil, err
		}
		if err := mergeProjection(o, unit, body); err != nil {
			return nil, err
		}
	}
	body, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	next, err := decode(body, l)
	if err != nil {
		return nil, err
	}
	next.Auth.Token = current.Auth.Token
	return next, nil
}

func mergeProjection(o map[string]any, unit string, body []byte) error {
	if len(body) > MaxPayloadBytes {
		return fmt.Errorf("invalid projection")
	}
	var p map[string]any
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if err := d.Decode(&p); err != nil || p == nil {
		return fmt.Errorf("invalid projection")
	}
	if strings.HasPrefix(unit, "mcp:") {
		name, part, valid := ParseMCPUnit(unit)
		if !valid || p["name"] != name {
			return fmt.Errorf("invalid projection")
		}
		servers, ok := o["mcpServers"].(map[string]any)
		if !ok {
			servers = map[string]any{}
			o["mcpServers"] = servers
		}
		if deleted, ok := p["deleted"].(bool); !ok {
			return fmt.Errorf("invalid projection")
		} else if deleted {
			delete(servers, name)
			return nil
		}
		definition, ok := p["definition"].(map[string]any)
		if !ok {
			return fmt.Errorf("invalid projection")
		}
		entry, ok := servers[name].(map[string]any)
		if !ok {
			entry = map[string]any{}
			servers[name] = entry
		}
		keys := []string{"transport", "command", "args", "env", "url", "bearer_token_file"}
		switch part {
		case "admission":
			keys = []string{"enabled", "modes"}
		case "policy":
			keys = []string{"call_timeout", "init_timeout", "health_interval"}
		case "connection":
		default:
			return fmt.Errorf("invalid projection")
		}
		for _, key := range keys {
			delete(entry, key)
		}
		for key, value := range definition {
			entry[key] = value
		}
		return nil
	}
	for _, f := range fields {
		if f.Unit == unit {
			setPath(o, f.Path, getPath(p, f.Path))
		}
	}
	return nil
}
