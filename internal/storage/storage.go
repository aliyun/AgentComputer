// Package storage owns the shared SQLite lifecycle. Business modules use short
// snapshot reads and serialized IMMEDIATE writes, never independent DB handles.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

const BusyTimeout = 5 * time.Second
const ReadPoolSize = 4

type DB struct {
	path            string
	lock            *Lock
	readers, writer *sql.DB
	lifecycle       sync.RWMutex
	writeGate       chan struct{}
	failed          atomic.Bool
	closed          bool
	databaseID      atomic.Value
}

// Open only opens an existing, initialized shared database. No CREATE flag is
// passed to SQLite. Secrets validates its own schema and key before readiness.
func Open(databasePath string) (*DB, error) {
	lock, err := AcquireLock(databasePath)
	if err != nil {
		return nil, ErrUnavailable
	}
	db, err := OpenLocked(databasePath, lock, false)
	if err != nil {
		lock.Close()
		return nil, ErrUnavailable
	}
	return db, nil
}

// OpenLocked transfers lock ownership on success. allowEmpty is exclusively for
// the explicit offline initializer; it does not create a missing database.
func OpenLocked(path string, lock *Lock, allowEmpty bool) (*DB, error) {
	if lock == nil || lock.file == nil || lock.file.Name() != path+".lock" || ValidateFile(path) != nil {
		return nil, ErrUnavailable
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		exists, err := Exists(path + suffix)
		if err != nil {
			return nil, ErrUnavailable
		}
		if !exists && suffix != "-journal" {
			if ensurePrivateFile(path+suffix) != nil {
				return nil, ErrUnavailable
			}
		}
	}
	q := url.Values{"mode": {"rw"}, "_pragma": {"journal_mode(WAL)", "foreign_keys(ON)", "synchronous(FULL)", "busy_timeout(5000)", "temp_store(MEMORY)"}}
	u := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}
	writer, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, ErrUnavailable
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	q.Add("_pragma", "query_only(ON)")
	u.RawQuery = q.Encode()
	readers, err := sql.Open("sqlite", u.String())
	if err != nil {
		writer.Close()
		return nil, ErrUnavailable
	}
	readers.SetMaxOpenConns(ReadPoolSize)
	readers.SetMaxIdleConns(ReadPoolSize)
	db := &DB{path: path, lock: lock, writer: writer, readers: readers, writeGate: make(chan struct{}, 1)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Eagerly open and check every initial connection; DSN pragmas also run on
	// every replacement connection, not just the initial pool.
	if db.checkConnections(ctx) != nil || db.checkFiles() != nil {
		writer.Close()
		readers.Close()
		return nil, ErrUnavailable
	}
	if !allowEmpty {
		if db.validateShared(ctx) != nil {
			writer.Close()
			readers.Close()
			return nil, ErrUnavailable
		}
	}
	return db, nil
}

func (db *DB) checkConnections(ctx context.Context) error {
	var conns []*sql.Conn
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for i := 0; i < ReadPoolSize+1; i++ {
		pool := db.readers
		if i == ReadPoolSize {
			pool = db.writer
		}
		c, err := pool.Conn(ctx)
		if err != nil {
			return err
		}
		conns = append(conns, c)
		var journal string
		var foreign, synchronous, busy int
		for _, p := range []struct {
			query string
			dest  any
		}{{"PRAGMA journal_mode", &journal}, {"PRAGMA foreign_keys", &foreign}, {"PRAGMA synchronous", &synchronous}, {"PRAGMA busy_timeout", &busy}} {
			if err := c.QueryRowContext(ctx, p.query).Scan(p.dest); err != nil {
				return err
			}
		}
		if journal != "wal" || foreign != 1 || synchronous != 2 || busy != 5000 {
			return ErrUnavailable
		}
	}
	return nil
}

func (db *DB) checkFiles() error {
	if ValidateFile(db.path) != nil {
		return ErrUnavailable
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := Exists(db.path + suffix); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) DatabaseID() string {
	id := db.databaseID.Load()
	if id == nil {
		return ""
	}
	return id.(string)
}
func (db *DB) IsReady() bool {
	if db == nil || db.failed.Load() {
		return false
	}
	db.lifecycle.RLock()
	defer db.lifecycle.RUnlock()
	return !db.closed
}

// FailClosed disables all modules sharing this DB until it is reopened and
// validated. It is used for corruption and uncertain transaction outcomes.
func (db *DB) FailClosed() { db.failed.Store(true) }

func boundBusy(ctx context.Context, c *sql.Conn) error {
	ms := int64(BusyTimeout / time.Millisecond)
	if deadline, ok := ctx.Deadline(); ok {
		left := time.Until(deadline).Milliseconds()
		if left < 1 {
			return context.DeadlineExceeded
		}
		if left < ms {
			ms = left
		}
	}
	_, err := c.ExecContext(ctx, "PRAGMA busy_timeout="+strconv.FormatInt(ms, 10))
	return err
}

// Read copies a coherent snapshot during fn. fn must close rows and must not
// decrypt values or perform external work. The transaction ends before return.
func (db *DB) Read(ctx context.Context, fn func(*sql.Tx) error) error {
	db.lifecycle.RLock()
	defer db.lifecycle.RUnlock()
	if db.closed || db.failed.Load() {
		return ErrUnavailable
	}
	c, err := db.readers.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if err = boundBusy(ctx, c); err != nil {
		return err
	}
	tx, err := c.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		db.classify(err)
		return err
	}
	err = fn(tx)
	if err != nil {
		rollback := tx.Rollback()
		if rollback != nil && !errors.Is(rollback, sql.ErrTxDone) {
			db.FailClosed()
		}
		db.classify(err)
		return err
	}
	if err = tx.Commit(); err != nil {
		db.classify(err)
		return err
	}
	return nil
}

// Write runs on one controlled connection with BEGIN IMMEDIATE. There is no
// business retry. COMMIT/rollback uncertainty poisons the shared handle.
func (db *DB) Write(ctx context.Context, fn func(*sql.Conn) error) error {
	db.lifecycle.RLock()
	defer db.lifecycle.RUnlock()
	if db.closed || db.failed.Load() {
		return ErrUnavailable
	}
	select {
	case db.writeGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-db.writeGate }()
	if db.failed.Load() {
		return ErrUnavailable
	}
	c, err := db.writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if err = boundBusy(ctx, c); err != nil {
		return err
	}
	if _, err = c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		db.classify(err)
		return err
	}
	committed := false
	// End the manual transaction before returning the connection, even when
	// the callback panics or the request context has been canceled.
	defer func() {
		if committed {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), BusyTimeout)
		defer cancel()
		if _, rollback := c.ExecContext(cleanup, "ROLLBACK"); rollback != nil {
			db.FailClosed()
		}
	}()
	if err = fn(c); err != nil {
		db.classify(err)
		return err
	}
	if _, err = c.ExecContext(ctx, "COMMIT"); err != nil {
		db.FailClosed()
		return err
	}
	committed = true
	return nil
}

func (db *DB) classify(err error) {
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		switch coded.Code() & 255 {
		case 11, 26:
			db.FailClosed()
		} // SQLITE_CORRUPT / NOTADB
	}
}

func (db *DB) Close() error {
	db.lifecycle.Lock()
	defer db.lifecycle.Unlock()
	if db.closed {
		return nil
	}
	db.closed = true
	// Closing readers first releases snapshots. SQLite owns its sidecar cleanup.
	e1 := db.readers.Close()
	e2 := db.writer.Close()
	e3 := db.lock.Close()
	if e1 != nil || e2 != nil || e3 != nil {
		return ErrUnavailable
	}
	return nil
}

// Path is intended for offline orchestration, never an API response.
func (db *DB) Path() string { return filepath.Clean(db.path) }
