package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"agentcomputer/internal/config"
	"agentcomputer/internal/secrets"
	"agentcomputer/internal/storage"
)

const metaSchema = `CREATE TABLE settings_meta (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 computer_owner TEXT NOT NULL CHECK(length(computer_owner) BETWEEN 1 AND 256),
 desired_revision INTEGER NOT NULL REFERENCES settings_revisions(revision) CHECK(desired_revision>=1),
 payload_version INTEGER NOT NULL CHECK(payload_version>=1),
 defaults_version TEXT NOT NULL,
 initial_revision INTEGER NOT NULL REFERENCES settings_revisions(revision) CHECK(initial_revision=1),
 bootstrap_state TEXT NOT NULL CHECK(bootstrap_state IN ('activation_pending','active')),
 import_source TEXT NOT NULL,
 imported_at TEXT NOT NULL
) STRICT`

// Parent numbers are historical metadata, not links that keep snapshots alive.
const revisionsSchema = `CREATE TABLE settings_revisions (
 revision INTEGER PRIMARY KEY CHECK(revision>=1),
 parent_revision INTEGER CHECK((revision=1 AND parent_revision IS NULL) OR
   (revision>1 AND parent_revision IS NOT NULL AND parent_revision>=1 AND parent_revision<revision)),
 payload_version INTEGER NOT NULL CHECK(payload_version>=1),
 config_json TEXT NOT NULL CHECK(length(CAST(config_json AS BLOB)) BETWEEN 2 AND 1048576),
 created_at TEXT NOT NULL,
 source TEXT NOT NULL
) STRICT`
const checkpointsSchema = `CREATE TABLE settings_checkpoints (
 unit_key TEXT PRIMARY KEY NOT NULL,
 source_revision INTEGER NOT NULL REFERENCES settings_revisions(revision),
 payload_version INTEGER NOT NULL CHECK(payload_version>=1),
 config_json TEXT NOT NULL CHECK(length(CAST(config_json AS BLOB)) BETWEEN 2 AND 1048576),
 succeeded_at TEXT NOT NULL
) STRICT`

// All idempotency envelopes outlive snapshots. Old unpinned record_json details
// are compacted to metadata-only receipts, without changing this SQL schema.
// Only live work and durable resource boundaries require both snapshots.
const operationsSchema = `CREATE TABLE settings_operations (
 operation_id TEXT PRIMARY KEY NOT NULL,
 idempotency_key TEXT NOT NULL UNIQUE CHECK(length(idempotency_key) BETWEEN 1 AND 128),
 request_digest TEXT NOT NULL CHECK(length(request_digest)=64),
 base_revision INTEGER NOT NULL CHECK(base_revision>=1),
 target_revision INTEGER NOT NULL CHECK(target_revision>=base_revision AND target_revision-base_revision<=1),
 record_json TEXT NOT NULL CHECK(length(CAST(record_json AS BLOB)) BETWEEN 2 AND 1048576),
 status TEXT NOT NULL,
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 worker_active INTEGER NOT NULL DEFAULT 0 CHECK(worker_active IN (0,1)),
 cold_pending INTEGER NOT NULL DEFAULT 0 CHECK(cold_pending IN (0,1))
) STRICT`

// Config workers can have a terminal-looking status between groups. Their
// separate flag also distinguishes queued work from a save-only "pending".
const activeOperation = `worker_active=1 OR status IN ('preparing','draining','applying','restarting')`
const snapshotOperation = `(` + activeOperation + ` OR cold_pending=1)`
const snapshotOperationIndex = `CREATE INDEX settings_operations_snapshot_pins ON settings_operations(target_revision,base_revision) WHERE ` + snapshotOperation
const coldOperationIndex = `CREATE INDEX settings_operations_cold_pending ON settings_operations(operation_id) WHERE cold_pending=1`

// Retain the latest window plus references that still need full payloads.
// The CTE contains only live operations and the owners of resource receipts,
// never terminal history just because it has an idempotency key or a plan.
const pinnedOperations = `WITH pinned_operations AS (
 SELECT base_revision,target_revision FROM settings_operations WHERE ` + snapshotOperation + `
 UNION ALL
 SELECT o.base_revision,o.target_revision FROM settings_operations o JOIN settings_resource_boundaries b USING(operation_id)
)`

const recentSnapshotLimit = 64
const recentOperationLimit = recentSnapshotLimit

// Pruning runs in the caller's write transaction. Receipts keep the original
// envelope and final timestamps; compaction never looks like a new operation.
func pruneOperationDetails(ctx context.Context, conn *sql.Conn) error {
	return archiveOperationDetails(ctx, conn, "")
}

func archiveOperationDetailsByID(ctx context.Context, conn *sql.Conn, id string) error {
	return archiveOperationDetails(ctx, conn, `AND operation_id=?`, id)
}

func archiveOperationDetails(ctx context.Context, conn *sql.Conn, filter string, args ...any) error {
	// The append-only rows use SQLite insertion order, even if clocks regress.
	params := append([]any{recentOperationLimit - 1}, args...)
	params = append(params, recentOperationLimit)
	for {
		ops, err := loadStoredOperations(ctx, conn, `SELECT `+operationEnvelope+` FROM settings_operations
			WHERE rowid < (SELECT rowid FROM settings_operations ORDER BY rowid DESC LIMIT 1 OFFSET ?)
			AND NOT (`+snapshotOperation+`)
			AND operation_id NOT IN (SELECT operation_id FROM settings_resource_boundaries)
			AND json_extract(record_json,'$.details_archived') IS NOT 1 `+filter+`
			ORDER BY rowid LIMIT ?`, params...)
		if err != nil {
			return err
		}
		if len(ops) == 0 {
			return nil
		}
		for _, op := range ops {
			if op.Cancelable {
				return storage.ErrUnavailable
			}
			kind := "settings"
			if op.Restart != nil {
				kind = "restart"
			} else if op.MCPReconnect != nil {
				kind = MCPReconnectScope
			}
			receipt := Operation{ID: op.ID, BaseRevision: op.BaseRevision, TargetRevision: op.TargetRevision,
				Status: op.Status, CreatedAt: op.CreatedAt, UpdatedAt: op.UpdatedAt, DetailsArchived: true, ArchivedKind: kind}
			if !validArchivedStatus(&receipt) {
				return storage.ErrUnavailable
			}
			body, err := json.Marshal(receipt)
			if err != nil || len(body) > maxOperationReceiptBytes {
				return storage.ErrUnavailable
			}
			result, err := conn.ExecContext(ctx, `UPDATE settings_operations SET record_json=? WHERE operation_id=?`, string(body), op.ID)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return storage.ErrUnavailable
			}
		}
	}
}

func pruneSnapshots(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, pinnedOperations+`
		DELETE FROM settings_revisions
		WHERE revision < (SELECT revision FROM settings_revisions ORDER BY revision DESC LIMIT 1 OFFSET ?)
		AND revision NOT IN (SELECT initial_revision FROM settings_meta UNION ALL SELECT desired_revision FROM settings_meta
			UNION ALL SELECT source_revision FROM settings_checkpoints
			UNION ALL SELECT base_revision FROM pinned_operations UNION ALL SELECT target_revision FROM pinned_operations)`, recentSnapshotLimit-1)
	return err
}

const resourceBoundariesSchema = `CREATE TABLE settings_resource_boundaries (
 resource_key TEXT PRIMARY KEY NOT NULL,
 operation_id TEXT NOT NULL REFERENCES settings_operations(operation_id),
 group_key TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('computer','removed','disabled','inapplicable','mcp_replacement')),
 phase TEXT NOT NULL CHECK(phase IN ('intent','closed','retained','absent','replacement')),
 owner TEXT NOT NULL,
 old_id TEXT NOT NULL,
 replacement_id TEXT NOT NULL
) STRICT`

func validateSnapshotReferences(ctx context.Context, tx *sql.Tx, desired int64) error {
	var invalid bool
	err := tx.QueryRowContext(ctx, pinnedOperations+`
		SELECT EXISTS (SELECT 1 FROM pinned_operations p
			LEFT JOIN settings_revisions b ON b.revision=p.base_revision
			LEFT JOIN settings_revisions t ON t.revision=p.target_revision
			WHERE b.revision IS NULL OR t.revision IS NULL)
		OR EXISTS (SELECT 1 FROM settings_operations o WHERE o.target_revision>? OR
			(o.worker_active=1 AND NOT (`+configOperation+`)) OR
			o.cold_pending != ((`+configOperation+`) AND EXISTS (
				SELECT 1 FROM json_each(o.record_json,'$.units') u WHERE json_extract(u.value,'$.status')='pending_restart')))`, desired).Scan(&invalid)
	if err != nil || invalid {
		return storage.ErrUnavailable
	}
	return nil
}

func init() {
	storage.RegisterVersion(3)
	secrets.RegisterModuleValidator(3, func(ctx context.Context, db secrets.ReadOnlyDB) error {
		databasePath, keyPath := db.StoragePaths()
		return ValidateStored(ctx, db, Location{DatabasePath: databasePath, KeyPath: keyPath})
	})
}

func InitialMigration(c *config.Config, owner, source string) storage.Migration {
	initial := c.Clone()
	return storage.Migration{Version: 3, Apply: func(ctx context.Context, conn *sql.Conn, _ string) error {
		if initial == nil || owner == "" || len(owner) > 256 || len(source) > 4096 {
			return fmt.Errorf("invalid settings initialization")
		}
		if err := config.Validate(initial); err != nil {
			return err
		}
		body, err := encode(initial)
		if err != nil || len(body) > MaxPayloadBytes {
			return fmt.Errorf("invalid settings initialization")
		}
		for _, schema := range []string{revisionsSchema, metaSchema, checkpointsSchema, operationsSchema, resourceBoundariesSchema, snapshotOperationIndex, coldOperationIndex} {
			if _, err := conn.ExecContext(ctx, schema); err != nil {
				return err
			}
		}
		now := timestamp()
		if _, err := conn.ExecContext(ctx, `INSERT INTO settings_revisions(revision,parent_revision,payload_version,config_json,created_at,source) VALUES(1,NULL,?,?,?,?)`, PayloadVersion, string(body), now, source); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO settings_meta(singleton,computer_owner,desired_revision,payload_version,defaults_version,initial_revision,bootstrap_state,import_source,imported_at) VALUES(1,?,1,?,?,1,'activation_pending',?,?)`, owner, PayloadVersion, DefaultsVersion, source, now)
		return err
	}}
}

type snapshotReader interface {
	Read(context.Context, func(*sql.Tx) error) error
}

func schemaVersion(ctx context.Context, db snapshotReader) (int, error) {
	var version int
	err := db.Read(ctx, func(tx *sql.Tx) error {
		var err error
		version, err = storage.History(ctx, tx)
		return err
	})
	return version, err
}

func InitialTokenPath(ctx context.Context, db snapshotReader, l Location) (string, error) {
	var body []byte
	if err := db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT r.config_json FROM settings_meta m JOIN settings_revisions r ON m.initial_revision=r.revision WHERE m.singleton=1 AND m.initial_revision=1`).Scan(&body)
	}); err != nil {
		return "", safeError(err)
	}
	cfg, err := decode(body, l)
	if err != nil {
		return "", safeError(err)
	}
	return cfg.Auth.TokenPath, nil
}

func ValidateIncomplete(ctx context.Context, db snapshotReader, l Location, source string) error {
	if err := ValidateStored(ctx, db, l); err != nil {
		return err
	}
	return db.Read(ctx, func(tx *sql.Tx) error {
		var matches int
		err := tx.QueryRowContext(ctx, `SELECT count(*) FROM settings_meta m JOIN settings_revisions r ON m.initial_revision=r.revision
			WHERE m.singleton=1 AND m.bootstrap_state='activation_pending' AND m.initial_revision=1 AND m.desired_revision=1
			AND m.import_source=? AND r.source=m.import_source AND r.parent_revision IS NULL
			AND (SELECT count(*) FROM settings_revisions)=1 AND NOT EXISTS(SELECT 1 FROM settings_checkpoints) AND NOT EXISTS(SELECT 1 FROM settings_operations)`, source).Scan(&matches)
		if err != nil || matches != 1 {
			return storage.ErrUnavailable
		}
		return nil
	})
}

func ValidateStored(ctx context.Context, db snapshotReader, l Location) error {
	version, err := schemaVersion(ctx, db)
	if err != nil {
		return safeError(err)
	}
	if version < 3 {
		return problem(503, "settings_import_required", "Settings have not been imported; stop the service and explicitly migrate the existing configuration.")
	}
	return db.Read(ctx, func(tx *sql.Tx) error {
		for name, schema := range map[string]string{"settings_meta": metaSchema, "settings_revisions": revisionsSchema, "settings_checkpoints": checkpointsSchema, "settings_operations": operationsSchema, "settings_resource_boundaries": resourceBoundariesSchema} {
			if err := storage.ValidateTable(ctx, tx, name, schema); err != nil {
				return err
			}
		}
		var desired, initial int64
		var payload int
		var state, owner string
		if tx.QueryRowContext(ctx, `SELECT desired_revision,initial_revision,payload_version,bootstrap_state,computer_owner FROM settings_meta WHERE singleton=1`).Scan(&desired, &initial, &payload, &state, &owner) != nil || payload != PayloadVersion || initial != 1 || desired < initial || owner == "" {
			return storage.ErrUnavailable
		}
		var count int
		if tx.QueryRowContext(ctx, "SELECT count(*) FROM settings_meta").Scan(&count) != nil || count != 1 {
			return storage.ErrUnavailable
		}
		rows, err := tx.QueryContext(ctx, `SELECT revision,payload_version,CASE WHEN length(CAST(config_json AS BLOB))<=1048576 THEN config_json END FROM settings_revisions ORDER BY revision`)
		if err != nil {
			return err
		}
		foundDesired := false
		var initialConfig *config.Config
		for rows.Next() {
			var rev int64
			var v int
			var body []byte
			if rows.Scan(&rev, &v, &body) != nil || v != PayloadVersion || rev > desired {
				rows.Close()
				return storage.ErrUnavailable
			}
			cfg, err := decode(body, l)
			if err != nil {
				rows.Close()
				return storage.ErrUnavailable
			}
			foundDesired = foundDesired || rev == desired
			if rev == initial {
				initialConfig = cfg
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil || !foundDesired || initialConfig == nil {
			return storage.ErrUnavailable
		}
		rows, err = tx.QueryContext(ctx, `SELECT c.unit_key,c.payload_version,c.config_json,r.config_json FROM settings_checkpoints c LEFT JOIN settings_revisions r ON c.source_revision=r.revision ORDER BY CASE WHEN c.unit_key LIKE 'mcp:%:admission' THEN 1 ELSE 0 END,c.unit_key`)
		if err != nil {
			return err
		}
		keys := map[string]bool{}
		assembled := map[string]any{}
		for rows.Next() {
			var key string
			var v int
			var body, source []byte
			if rows.Scan(&key, &v, &body, &source) != nil || v != PayloadVersion || !json.Valid(body) {
				rows.Close()
				return storage.ErrUnavailable
			}
			cfg, err := decode(source, l)
			if err != nil {
				rows.Close()
				return storage.ErrUnavailable
			}
			expected, err := project(cfg, key)
			if err != nil || string(body) != string(expected) || mergeProjection(assembled, key, body) != nil {
				rows.Close()
				return storage.ErrUnavailable
			}
			keys[key] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		boundaries, err := loadResourceBoundaries(ctx, tx, owner)
		if err != nil || validateOperations(ctx, tx) != nil || validateSnapshotReferences(ctx, tx, desired) != nil {
			return storage.ErrUnavailable
		}
		if state == "activation_pending" {
			if len(keys) != 0 || len(boundaries) != 0 {
				return storage.ErrUnavailable
			}
			return nil
		}
		body, err := json.Marshal(assembled)
		if err != nil {
			return storage.ErrUnavailable
		}
		current, err := decode(body, l)
		if err != nil {
			return storage.ErrUnavailable
		}
		for _, cfg := range []*config.Config{initialConfig, current} {
			for _, key := range unitKeys(cfg) {
				if !keys[key] {
					return storage.ErrUnavailable
				}
			}
		}
		return nil
	})
}
