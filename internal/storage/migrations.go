package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
)

const MetaSchema = `CREATE TABLE storage_meta (
 singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
 database_id TEXT NOT NULL CHECK(length(database_id) = 32)
) STRICT`
const MigrationsSchema = `CREATE TABLE schema_migrations (
 version INTEGER PRIMARY KEY CHECK(version >= 1),
 applied_at TEXT NOT NULL CHECK(length(applied_at) BETWEEN 20 AND 35)
) STRICT`

type Queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type Migration struct {
	Version int
	Apply   func(context.Context, *sql.Conn, string) error
}

var registration = struct {
	sync.Mutex
	versions map[int]bool
}{versions: map[int]bool{1: true}}

// RegisterVersion is called during module package initialization, before Open.
// Actual SQL and key-dependent migration functions remain in the module.
func RegisterVersion(version int) {
	registration.Lock()
	defer registration.Unlock()
	if version < 2 || registration.versions[version] {
		panic("duplicate storage migration version")
	}
	registration.versions[version] = true
}
func maximumVersion() int {
	registration.Lock()
	defer registration.Unlock()
	n := len(registration.versions)
	for i := 1; i <= n; i++ {
		if !registration.versions[i] {
			return 0
		}
	}
	return n
}

// ValidateTable rejects altered owned schemas and triggers. SQL is bounded
// before materialization, just like business data read from an untrusted file.
func ValidateTable(ctx context.Context, q Queryer, name, expected string) error {
	var statement string
	var size int
	if err := q.QueryRowContext(ctx, "SELECT length(CAST(sql AS BLOB)) FROM sqlite_schema WHERE type='table' AND name=?", name).Scan(&size); err != nil || size > 16384 {
		return ErrUnavailable
	}
	if err := q.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE type='table' AND name=?", name).Scan(&statement); err != nil {
		return ErrUnavailable
	}
	normalize := func(s string) string {
		return strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(s), ";")), " ")
	}
	if normalize(statement) != normalize(expected) {
		return ErrUnavailable
	}
	var triggers int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND tbl_name=?", name).Scan(&triggers); err != nil || triggers != 0 {
		return ErrUnavailable
	}
	return nil
}

func History(ctx context.Context, q interface {
	Queryer
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (int, error) {
	if ValidateTable(ctx, q, "schema_migrations", MigrationsSchema) != nil {
		return 0, ErrUnavailable
	}
	max := maximumVersion()
	if max == 0 {
		return 0, ErrUnavailable
	}
	rows, err := q.QueryContext(ctx, "SELECT version, CASE WHEN length(CAST(applied_at AS BLOB)) BETWEEN 20 AND 35 THEN applied_at END FROM schema_migrations ORDER BY version LIMIT ?", max+1)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var v int
		var date string
		if rows.Scan(&v, &date) != nil || v != count+1 || v > max || len(date) > 35 {
			return 0, ErrUnavailable
		}
		t, err := time.Parse(time.RFC3339Nano, date)
		if err != nil || t.Location() != time.UTC {
			return 0, ErrUnavailable
		}
		count++
	}
	if rows.Err() != nil || count == 0 {
		return 0, ErrUnavailable
	}
	return count, nil
}

// Validate checks shared identity, migration history and SQLite integrity.
func (db *DB) Validate(ctx context.Context) error { return db.validateShared(ctx) }

func (db *DB) validateShared(ctx context.Context) error {
	return db.Read(ctx, func(tx *sql.Tx) error {
		if ValidateTable(ctx, tx, "storage_meta", MetaSchema) != nil {
			return ErrUnavailable
		}
		var count int
		var id string
		if tx.QueryRowContext(ctx, "SELECT count(*) FROM storage_meta").Scan(&count) != nil || count != 1 {
			return ErrUnavailable
		}
		if tx.QueryRowContext(ctx, "SELECT CASE WHEN length(CAST(database_id AS BLOB))=32 THEN database_id END FROM storage_meta WHERE singleton=1").Scan(&id) != nil || len(id) != 32 {
			return ErrUnavailable
		}
		b, err := hex.DecodeString(id)
		if err != nil || len(b) != 16 || id != strings.ToLower(id) {
			return ErrUnavailable
		}
		if _, err = History(ctx, tx); err != nil {
			return err
		}
		var integrity string
		if tx.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity) != nil || integrity != "ok" {
			return ErrUnavailable
		}
		if existing := db.DatabaseID(); existing != "" && existing != id {
			return ErrUnavailable
		}
		db.databaseID.Store(id)
		return nil
	})
}

// InitializeSchema is called only with explicit owner approval for a new or
// interrupted empty database. All initial schema and module state commit once.
func (db *DB) InitializeSchema(ctx context.Context, migrations []Migration) error {
	var id string
	err := db.Write(ctx, func(c *sql.Conn) error {
		var tables int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&tables); err != nil || tables != 0 {
			return ErrUnavailable
		}
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return ErrUnavailable
		}
		id = hex.EncodeToString(b)
		for _, statement := range []string{MetaSchema, MigrationsSchema} {
			if _, err := c.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		if _, err := c.ExecContext(ctx, "INSERT INTO storage_meta(singleton,database_id) VALUES(1,?)", id); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "INSERT INTO schema_migrations(version,applied_at) VALUES(1,?)", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		return apply(ctx, c, id, 1, migrations)
	})
	if err != nil {
		return ErrUnavailable
	}
	db.databaseID.Store(id)
	return db.validateShared(ctx)
}

func apply(ctx context.Context, c *sql.Conn, id string, current int, migrations []Migration) error {
	for _, m := range migrations {
		if m.Version <= current {
			continue
		}
		if m.Version != current+1 || m.Version > maximumVersion() || m.Apply == nil {
			return ErrUnavailable
		}
		if err := m.Apply(ctx, c, id); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "INSERT INTO schema_migrations(version,applied_at) VALUES(?,?)", m.Version, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		current = m.Version
	}
	return nil
}

// Migrate runs before the module publishes readiness. Before any changes an
// offline, checkpointed copy is made while the lifecycle lock excludes work.
func (db *DB) Migrate(ctx context.Context, migrations []Migration) error {
	current := 0
	if err := db.Read(ctx, func(tx *sql.Tx) error { var err error; current, err = History(ctx, tx); return err }); err != nil {
		return ErrUnavailable
	}
	needs := false
	for _, m := range migrations {
		if m.Version > current {
			needs = true
		}
	}
	if !needs {
		return nil
	}
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return ErrUnavailable
	}
	backup := fmt.Sprintf("%s.pre-migration-%d-%x", db.path, current, random)
	if err := db.backup(ctx, backup); err != nil {
		return err
	}
	if err := db.Write(ctx, func(c *sql.Conn) error {
		v, err := History(ctx, c)
		if err != nil {
			return err
		}
		return apply(ctx, c, db.DatabaseID(), v, migrations)
	}); err != nil {
		return ErrUnavailable
	}
	return nil
}
