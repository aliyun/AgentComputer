package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func requireMaintenanceLockHeld(t *testing.T, path string) {
	t.Helper()
	lock, err := AcquireLock(path)
	if err == nil {
		lock.Close()
		t.Fatal("maintenance released the instance lock")
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatal("unexpected lock error", err)
	}
}

func requireMaintenanceClosed(t *testing.T, db *DB) {
	t.Helper()
	if db.IsReady() || db.lock.file != nil {
		t.Fatal("offline backup did not close the DB and release its lock")
	}
	if db.readers.Ping() == nil || db.writer.Ping() == nil {
		t.Fatal("offline backup left SQLite connections open")
	}
	// A fresh owner must survive repeated cleanup of the consumed handle.
	reopened, err := Open(db.Path())
	if err != nil {
		t.Fatal("offline backup leaked the instance lock", err)
	}
	defer reopened.Close()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := db.Close(); err != nil {
				t.Error("repeated close failed", err)
			}
		})
	}
	wg.Wait()
	if err := db.BackupOffline(context.Background(), db.Path()+".again"); !errors.Is(err, ErrUnavailable) {
		t.Fatal("consumed DB accepted another backup", err)
	}
	requireMaintenanceLockHeld(t, db.Path())
}

func TestDBBackupOfflineKeepsOriginalLockThroughCopy(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	if err := db.Write(ctx, func(c *sql.Conn) error {
		_, err := c.ExecContext(ctx, "CREATE TABLE maintenance_data(value TEXT NOT NULL) STRICT; INSERT INTO maintenance_data VALUES('committed WAL data')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(db.Path() + "-wal"); err != nil || st.Size() == 0 {
		t.Fatal("fixture has no committed WAL", err)
	}
	originalLock := db.lock
	originalFile := db.lock.file
	requireMaintenanceLockHeld(t, db.Path())
	if err := db.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	requireMaintenanceLockHeld(t, db.Path())

	// A snapshot must drain before checkpoint/close, without releasing flock.
	reading := make(chan struct{})
	finishRead := make(chan struct{})
	var readRelease sync.Once
	releaseRead := func() { readRelease.Do(func() { close(finishRead) }) }
	defer releaseRead()
	readDone := make(chan error, 1)
	go func() {
		readDone <- db.Read(ctx, func(tx *sql.Tx) error {
			close(reading)
			<-finishRead
			return nil
		})
	}()
	<-reading
	copying := make(chan struct{})
	finishCopy := make(chan struct{})
	var copyRelease sync.Once
	releaseCopy := func() { copyRelease.Do(func() { close(finishCopy) }) }
	defer releaseCopy()
	backupDone := make(chan error, 1)
	destination := filepath.Join(filepath.Dir(db.Path()), "backup.db")
	go func() {
		backupDone <- db.backupOffline(ctx, destination, func(source, target string) error {
			// This observation is inside the copy step, after SQLite has closed.
			if db.lock != originalLock || db.lock.file != originalFile {
				t.Error("backup replaced the validated instance lock")
			}
			if _, err := originalFile.Stat(); err != nil {
				t.Error("original lock descriptor closed before copy", err)
			}
			if !db.closed || db.readers.Ping() == nil || db.writer.Ping() == nil {
				t.Error("copy began before SQLite closed")
			}
			if st, err := os.Stat(source + "-wal"); err == nil && st.Size() != 0 || err != nil && !os.IsNotExist(err) {
				t.Error("copy began with undrained WAL", err)
			}
			close(copying)
			<-finishCopy
			return CopyPrivateFile(source, target)
		})
	}()
	select {
	case <-copying:
		t.Error("backup did not drain the snapshot")
	default:
	}
	requireMaintenanceLockHeld(t, db.Path())
	releaseRead()
	if err := <-readDone; err != nil {
		t.Fatal(err)
	}
	<-copying
	requireMaintenanceLockHeld(t, db.Path())
	if db.lifecycle.TryLock() {
		db.lifecycle.Unlock()
		t.Error("copy ran outside lifecycle exclusion")
	}
	closeStarted := make(chan struct{})
	closeDone := make(chan error, 1)
	go func() {
		close(closeStarted)
		closeDone <- db.Close()
	}()
	<-closeStarted
	closeFinished := false
	select {
	case err := <-closeDone:
		closeFinished = true
		t.Error("concurrent Close returned during copy", err)
	default:
	}
	requireMaintenanceLockHeld(t, db.Path())
	releaseCopy()
	if err := <-backupDone; err != nil {
		t.Fatal(err)
	}
	if !closeFinished {
		if err := <-closeDone; err != nil {
			t.Fatal(err)
		}
	}
	requireMaintenanceClosed(t, db)

	backup, err := Open(destination)
	if err != nil {
		t.Fatal("backup cannot open without source WAL", err)
	}
	defer backup.Close()
	var value string
	if err := backup.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT value FROM maintenance_data").Scan(&value)
	}); err != nil || value != "committed WAL data" {
		t.Fatal("backup lost committed WAL data", err)
	}
}

// A real sql.DB with an injected driver Close error exercises pool-close
// failure without modifying SQLite or introducing mutable production hooks.
type maintenanceCloseDriver struct{}
type maintenanceCloseConn struct{}

func (maintenanceCloseDriver) Open(string) (driver.Conn, error) {
	return maintenanceCloseConn{}, nil
}
func (maintenanceCloseDriver) Connect(context.Context) (driver.Conn, error) {
	return maintenanceCloseConn{}, nil
}
func (d maintenanceCloseDriver) Driver() driver.Driver { return d }
func (maintenanceCloseConn) Prepare(string) (driver.Stmt, error) {
	return nil, ErrUnavailable
}
func (maintenanceCloseConn) Begin() (driver.Tx, error)  { return nil, ErrUnavailable }
func (maintenanceCloseConn) Close() error               { return errors.New("injected sensitive pool close failure") }
func (maintenanceCloseConn) Ping(context.Context) error { return nil }

func TestDBBackupOfflineFailureReleasesLock(t *testing.T) {
	for _, failure := range []string{"failed-db", "canceled-checkpoint", "readers-close", "existing-destination", "unsafe-destination", "copy-error"} {
		t.Run(failure, func(t *testing.T) {
			db := testDB(t)
			ctx := context.Background()
			destination := db.Path() + ".backup"
			copyFile := CopyPrivateFile
			switch failure {
			case "failed-db":
				db.FailClosed()
			case "canceled-checkpoint":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			case "readers-close":
				if err := db.readers.Close(); err != nil {
					t.Fatal(err)
				}
				db.readers = sql.OpenDB(maintenanceCloseDriver{})
				if err := db.readers.Ping(); err != nil {
					t.Fatal(err)
				}
			case "existing-destination":
				if err := CreatePrivateFile(destination, []byte("do not overwrite")); err != nil {
					t.Fatal(err)
				}
			case "unsafe-destination":
				destination = filepath.Join(filepath.Dir(db.Path()), "missing", "backup.db")
			case "copy-error":
				copyFile = func(string, string) error {
					requireMaintenanceLockHeld(t, db.Path())
					return errors.New("injected sensitive copy failure")
				}
			}
			if err := db.backupOffline(ctx, destination, copyFile); err != ErrUnavailable {
				t.Fatal("backup did not return its sanitized error", err)
			}
			requireMaintenanceClosed(t, db)
			if failure == "existing-destination" {
				data, err := os.ReadFile(destination)
				if err != nil || string(data) != "do not overwrite" {
					t.Fatal("backup overwrote existing destination", err)
				}
			} else if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatal("failed backup unexpectedly created a destination", err)
			}
		})
	}
}

func TestReopenPoolsClosesPoolsOnFileValidationFailure(t *testing.T) {
	db := testDB(t)
	e1, e2 := db.readers.Close(), db.writer.Close()
	if e1 != nil || e2 != nil {
		t.Fatal("close original pools", e1, e2)
	}
	// SQLite can open this file, but checkFiles must reject its permissions.
	if err := os.Chmod(db.Path(), 0644); err != nil {
		t.Fatal(err)
	}
	if err := db.reopenPools(context.Background()); err != ErrUnavailable {
		t.Fatal("expected file validation to fail", err)
	}
	if err := os.Chmod(db.Path(), 0600); err != nil {
		t.Fatal(err)
	}
	for name, pool := range map[string]*sql.DB{"reader": db.readers, "writer": db.writer} {
		if err := pool.Ping(); err == nil {
			t.Errorf("%s pool remained open after validation failure", name)
		}
	}
}

func TestBackupOfflineRefusesRunningInstance(t *testing.T) {
	db := testDB(t)
	destination := db.Path() + ".backup"
	if err := BackupOffline(context.Background(), db.Path(), destination); err != ErrUnavailable {
		t.Fatal("offline helper accepted a running instance", err)
	}
	if !db.IsReady() {
		t.Fatal("rejected backup disabled the running DB")
	}
	requireMaintenanceLockHeld(t, db.Path())
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatal("rejected live backup created a destination", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := BackupOffline(context.Background(), db.Path(), destination); err != nil {
		t.Fatal("offline helper failed after service stop", err)
	}
	reopened, err := Open(db.Path())
	if err != nil {
		t.Fatal("offline helper leaked its instance lock", err)
	}
	reopened.Close()
}
