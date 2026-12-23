package settings

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"agentcomputer/internal/config"
)

func unexpectedSourceRevision() error {
	return problem(422, "invalid_source_revision", "A source revision is only supported for settings restore.")
}

// planRestore requires s.mu. It reads a single immutable Settings snapshot;
// Save still owns the CAS, operation record and publication of Desired.
func (s *Service) planRestore(ctx context.Context, req Request) (*config.Config, Plan, error) {
	if req.Apply || req.Changes != nil || req.Servers != nil || len(req.DefaultServers) != 0 {
		return nil, Plan{}, problem(422, "invalid_restore_request", "Restoring a settings revision cannot include inline edits or apply changes.")
	}
	if err := s.verifyRevision(req.BaseRevision); err != nil {
		return nil, Plan{}, err
	}
	if req.SourceRevision <= 0 || req.SourceRevision >= req.BaseRevision {
		return nil, Plan{}, problem(422, "invalid_source_revision", "Enter an earlier saved settings revision.")
	}
	var version int
	var body []byte
	if err := s.db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT payload_version, CASE WHEN length(CAST(config_json AS BLOB)) <= ? THEN config_json END
			FROM settings_revisions WHERE revision=?`, MaxPayloadBytes, req.SourceRevision).Scan(&version, &body)
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Operation history can refer to revisions whose snapshots expired.
			return nil, Plan{}, problem(422, "source_revision_not_found", "That settings revision is not available for restore.")
		}
		return nil, Plan{}, safeError(err)
	}
	invalid := problem(422, "invalid_restore_target", "The historical settings are incompatible with the current instance or its protected paths.")
	var source map[string]any
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if version != PayloadVersion || !json.Valid(body) || d.Decode(&source) != nil || source == nil {
		return nil, Plan{}, invalid
	}
	current, err := object(s.desired)
	if err != nil {
		return nil, Plan{}, safeError(err)
	}
	// Only registered business fields (and the MCP definitions) come from
	// history. In particular, keep all current identity and startup metadata.
	selected := make(map[string]bool)
	for _, field := range fields {
		if !field.ReadOnly && field.Unit != "identity" {
			setPath(current, field.Path, getPath(source, field.Path))
			selected[field.Unit] = true
		}
	}
	current["mcpServers"] = source["mcpServers"]
	merged, err := json.Marshal(current)
	if err != nil {
		return nil, Plan{}, invalid
	}
	candidate, err := decode(merged, s.location)
	if err != nil || candidate.HTTP.Port < 0 || candidate.HTTP.Port > 65535 {
		return nil, Plan{}, invalid
	}
	candidate.Auth.Token = s.desired.Auth.Token
	if err := s.validateModeTarget(ctx, candidate, Plan{}, false); err != nil {
		return nil, Plan{}, err
	}

	// Include deleted servers in the Desired diff and retain any effective-only
	// definitions in the impact assessment of this complete target.
	for _, c := range []*config.Config{candidate, s.desired, s.effective} {
		for name := range c.MCPServers {
			for _, part := range []string{"admission", "connection", "policy"} {
				selected["mcp:"+name+":"+part] = true
			}
		}
	}
	plan := s.makePlan(candidate, selected, req.BaseRevision)
	if len(plan.Changes) == 0 {
		return nil, Plan{}, problem(422, "no_changes", "The historical settings already match the current saved settings.")
	}
	plan.SourceRevision = req.SourceRevision
	plan.RequiresConfirmation = true
	// Bind this save-only approval to the validated target and the observed
	// impact from the shared planner, using a separate domain from Apply.
	plan.Confirmation = digest(struct {
		Scope, BootID, Impact        string
		BaseRevision, SourceRevision int64
		Generation                   uint64
		Target                       json.RawMessage
	}{"restore", s.bootID, plan.Confirmation, req.BaseRevision, req.SourceRevision, s.generation, merged})
	return candidate, plan, nil
}
