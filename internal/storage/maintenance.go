package storage

import (
	"context"
	"database/sql"
	"net/url"
)

func (db *DB) checkpoint(ctx context.Context) error {
	var busy, log, done int
	if err := db.writer.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &done); err != nil || busy != 0 || log != 0 || done != 0 {
		return ErrUnavailable
	}
	return nil
}

// Checkpoint drains operations and checks all checkpoint result fields. It is
// maintenance, not a prerequisite for acknowledging every business write.
func (db *DB) Checkpoint(ctx context.Context) error {
	db.lifecycle.Lock()
	defer db.lifecycle.Unlock()
	if db.closed || db.failed.Load() {
		return ErrUnavailable
	}
	return db.checkpoint(ctx)
}

func (db *DB) reopenPools(ctx context.Context) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		if ensurePrivateFile(db.path+suffix) != nil {
			return ErrUnavailable
		}
	}
	q := url.Values{"mode": {"rw"}, "_pragma": {"journal_mode(WAL)", "foreign_keys(ON)", "synchronous(FULL)", "busy_timeout(5000)", "temp_store(MEMORY)"}}
	u := url.URL{Scheme: "file", Path: db.path, RawQuery: q.Encode()}
	var err error
	db.writer, err = sql.Open("sqlite", u.String())
	if err != nil {
		return ErrUnavailable
	}
	db.writer.SetMaxOpenConns(1)
	db.writer.SetMaxIdleConns(1)
	q.Add("_pragma", "query_only(ON)")
	u.RawQuery = q.Encode()
	db.readers, err = sql.Open("sqlite", u.String())
	if err != nil {
		db.writer.Close()
		return ErrUnavailable
	}
	db.readers.SetMaxOpenConns(ReadPoolSize)
	db.readers.SetMaxIdleConns(ReadPoolSize)
	if db.checkConnections(ctx) != nil || db.checkFiles() != nil {
		db.readers.Close()
		db.writer.Close()
		return ErrUnavailable
	}
	return nil
}

// backup excludes all operations, checkpoints through SQLite, closes every
// connection, copies the DB, then reopens the pools while keeping the flock.
func (db *DB) backup(ctx context.Context, destination string) error {
	db.lifecycle.Lock()
	defer db.lifecycle.Unlock()
	if db.closed || db.failed.Load() {
		return ErrUnavailable
	}
	if db.checkpoint(ctx) != nil {
		return ErrUnavailable
	}
	e1 := db.readers.Close()
	e2 := db.writer.Close()
	if e1 != nil || e2 != nil {
		db.FailClosed()
		return ErrUnavailable
	}
	copyErr := CopyPrivateFile(db.path, destination)
	if db.reopenPools(ctx) != nil {
		db.FailClosed()
		return ErrUnavailable
	}
	return copyErr
}

// BackupOffline consumes an exclusively opened offline DB. Its original instance
// flock stays held from the caller's validation through checkpoint, SQLite close
// and copy. The DB and flock are closed on both success and failure; a later
// Close is harmless. This must not be called on a running service's shared DB.
func (db *DB) BackupOffline(ctx context.Context, destination string) error {
	return db.backupOffline(ctx, destination, CopyPrivateFile)
}

func (db *DB) backupOffline(ctx context.Context, destination string, copyFile func(string, string) error) (err error) {
	db.lifecycle.Lock()
	defer db.lifecycle.Unlock()
	if db.closed {
		return ErrUnavailable
	}
	db.closed = true
	poolsClosed := false
	defer func() {
		// closed makes DB.Close a no-op, so this method owns all cleanup.
		// Keep it inside lifecycle to serialize concurrent Close calls too.
		if !poolsClosed {
			e1 := db.readers.Close()
			e2 := db.writer.Close()
			if e1 != nil || e2 != nil {
				err = ErrUnavailable
			}
		}
		if db.lock.Close() != nil {
			err = ErrUnavailable
		}
	}()
	if db.failed.Load() || db.checkpoint(ctx) != nil {
		return ErrUnavailable
	}
	e1 := db.readers.Close()
	e2 := db.writer.Close()
	poolsClosed = true
	if e1 != nil || e2 != nil || copyFile(db.path, destination) != nil {
		return ErrUnavailable
	}
	return nil
}

// BackupOffline requires the service to be stopped and obtains its same lock.
// No online endpoint or live DB-file copying is offered.
func BackupOffline(ctx context.Context, databasePath, destination string) error {
	db, err := Open(databasePath)
	if err != nil {
		return ErrUnavailable
	}
	return db.BackupOffline(ctx, destination)
}

// RestoreOffline is exclusive into a new target, never replaces an existing
// database or deletes target WAL/SHM. The matching key is handled separately by
// the Secrets offline helper, which additionally verifies AEAD authentication.
func RestoreOffline(ctx context.Context, backupPath, databasePath string) error {
	lock, err := AcquireLock(databasePath)
	if err != nil {
		return ErrUnavailable
	}
	defer lock.Close()
	for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".initialized"} {
		exists, err := Exists(databasePath + suffix)
		if err != nil || exists {
			return ErrUnavailable
		}
	}
	if CopyPrivateFile(backupPath, databasePath) != nil {
		return ErrUnavailable
	}
	db, err := OpenLocked(databasePath, lock, false)
	if err != nil {
		return ErrUnavailable
	}
	if err = db.validateShared(ctx); err != nil {
		db.Close()
		return ErrUnavailable
	}
	return db.Close()
}
