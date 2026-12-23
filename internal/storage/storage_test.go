package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func testPath(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "data.db")
}
func testDB(t *testing.T) *DB {
	t.Helper()
	path := testPath(t)
	if err := CreatePrivateFile(path, nil); err != nil {
		t.Fatal(err)
	}
	lock, err := AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenLocked(path, lock, true)
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	if err = db.InitializeSchema(context.Background(), nil); err != nil {
		db.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
func TestConnectionPragmasAndReplacement(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	start := make(chan struct{})
	ready := make(chan struct{}, ReadPoolSize)
	release := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, ReadPoolSize)
	for i := 0; i < ReadPoolSize; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- db.Read(ctx, func(tx *sql.Tx) error {
				var foreign, synchronous, busy, temporary int
				var journal string
				for _, p := range []struct {
					query string
					dest  any
				}{{"PRAGMA foreign_keys", &foreign}, {"PRAGMA synchronous", &synchronous}, {"PRAGMA busy_timeout", &busy}, {"PRAGMA journal_mode", &journal}, {"PRAGMA temp_store", &temporary}} {
					if err := tx.QueryRowContext(ctx, p.query).Scan(p.dest); err != nil {
						return err
					}
				}
				if foreign != 1 || synchronous != 2 || busy != 5000 || journal != "wal" || temporary != 2 {
					return ErrUnavailable
				}
				ready <- struct{}{}
				<-release
				return nil
			})
		}()
	}
	close(start)
	for i := 0; i < ReadPoolSize; i++ {
		select {
		case <-ready:
		case err := <-errs:
			close(release)
			wg.Wait()
			t.Fatal(err)
		}
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	// Force all idle reader connections out and prove replacement initialization.
	db.readers.SetMaxIdleConns(0)
	for i := 0; i < 8; i++ {
		if err := db.Read(ctx, func(tx *sql.Tx) error {
			var foreign, synchronous, busy, temporary int
			var journal string
			for _, p := range []struct {
				query string
				dest  any
			}{{"PRAGMA foreign_keys", &foreign}, {"PRAGMA synchronous", &synchronous}, {"PRAGMA busy_timeout", &busy}, {"PRAGMA journal_mode", &journal}, {"PRAGMA temp_store", &temporary}} {
				if err := tx.QueryRowContext(ctx, p.query).Scan(p.dest); err != nil {
					return err
				}
			}
			if foreign != 1 || synchronous != 2 || busy != 5000 || journal != "wal" || temporary != 2 {
				return ErrUnavailable
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Write(ctx, func(c *sql.Conn) error {
		var foreign, synchronous, busy, temporary int
		var journal string
		for _, p := range []struct {
			query string
			dest  any
		}{{"PRAGMA foreign_keys", &foreign}, {"PRAGMA synchronous", &synchronous}, {"PRAGMA busy_timeout", &busy}, {"PRAGMA journal_mode", &journal}, {"PRAGMA temp_store", &temporary}} {
			if err := c.QueryRowContext(ctx, p.query).Scan(p.dest); err != nil {
				return err
			}
		}
		if foreign != 1 || synchronous != 2 || busy != 5000 || journal != "wal" || temporary != 2 {
			return ErrUnavailable
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
func TestReadPoolCannotWriteAndForeignKeysEnforced(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	if err := db.Write(ctx, func(c *sql.Conn) error {
		_, err := c.ExecContext(ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY) STRICT; CREATE TABLE child(id INTEGER PRIMARY KEY,parent_id INTEGER NOT NULL REFERENCES parent(id)) STRICT")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Read(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO parent VALUES(1)")
		return err
	}); err == nil {
		t.Fatal("read pool allowed a write")
	}
	if err := db.Write(ctx, func(c *sql.Conn) error {
		_, err := c.ExecContext(ctx, "INSERT INTO child VALUES(1,999)")
		return err
	}); err == nil {
		t.Fatal("foreign key constraint was disabled")
	}
	if !db.IsReady() {
		t.Fatal("confirmed constraint rollback disabled database")
	}
}

func TestForeignOwnerRejected(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to create a foreign-owner fixture")
	}
	path := testPath(t)
	if err := CreatePrivateFile(path, []byte("private")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, 65534, -1); err != nil {
		t.Fatal(err)
	}
	if file, err := OpenPrivateFile(path); err == nil {
		file.Close()
		t.Fatal("foreign-owner file accepted")
	}
	if err := os.Chown(path, 0, -1); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(filepath.Dir(path), 65534, -1); err != nil {
		t.Fatal(err)
	}
	if ValidateDirectory(filepath.Dir(path)) == nil {
		t.Fatal("foreign-owner directory accepted")
	}
}

func TestWriteRollbackAndUncertainCommit(t *testing.T) {
	for _, fault := range []string{"confirmed-rollback", "commit-unknown", "rollback-failed"} {
		t.Run(fault, func(t *testing.T) {
			db := testDB(t)
			ctx := context.Background()
			if err := db.Write(ctx, func(c *sql.Conn) error {
				_, err := c.ExecContext(ctx, "CREATE TABLE business(id INTEGER PRIMARY KEY, value TEXT NOT NULL) STRICT; INSERT INTO business VALUES(1,'old')")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			sentinel := errors.New("injected write failure")
			err := db.Write(ctx, func(c *sql.Conn) error {
				if _, err := c.ExecContext(ctx, "UPDATE business SET value='new' WHERE id=1"); err != nil {
					return err
				}
				if fault != "confirmed-rollback" {
					if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
						return err
					}
				}
				if fault == "commit-unknown" {
					return nil
				}
				return sentinel
			})
			if err == nil {
				t.Fatal("fault acknowledged success")
			}
			if fault == "confirmed-rollback" {
				if !db.IsReady() {
					t.Fatal("confirmed rollback disabled DB")
				}
				var value string
				if err = db.Read(ctx, func(tx *sql.Tx) error { return tx.QueryRowContext(ctx, "SELECT value FROM business").Scan(&value) }); err != nil || value != "old" {
					t.Fatal("rollback changed data", err)
				}
			} else {
				if db.IsReady() {
					t.Fatal("uncertain transaction still ready")
				}
				if err = db.Read(ctx, func(tx *sql.Tx) error { return nil }); err == nil {
					t.Fatal("poisoned storage read allowed")
				}
				path := db.Path()
				db.Close()
				reopened, err := Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				var value string
				reopened.Read(ctx, func(tx *sql.Tx) error { return tx.QueryRowContext(ctx, "SELECT value FROM business").Scan(&value) })
				if value != "old" {
					t.Fatal("uncertain transaction lost rollback atomicity")
				}
			}
		})
	}
}
func TestWritePanicRollsBack(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	if err := db.Write(ctx, func(c *sql.Conn) error {
		_, err := c.ExecContext(ctx, "CREATE TABLE panic_test(id INTEGER PRIMARY KEY)")
		return err
	}); err != nil {
		t.Fatal(err)
	}

	const insert = "INSERT INTO panic_test VALUES(1)"
	sentinel := errors.New("injected write panic")
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	func() {
		defer func() {
			if got := recover(); got != sentinel {
				t.Fatalf("recovered %v, want %v", got, sentinel)
			}
		}()
		err := db.Write(request, func(c *sql.Conn) error {
			if _, err := c.ExecContext(request, insert); err != nil {
				return err
			}
			cancel()
			panic(sentinel)
		})
		t.Errorf("write returned instead of panicking: %v", err)
	}()

	// Reusing the single-connection pool must neither hit an open transaction
	// nor conflict with the insert that was rolled back.
	if err := db.Write(ctx, func(c *sql.Conn) error {
		_, err := c.ExecContext(ctx, insert)
		return err
	}); err != nil {
		t.Fatal("write after recovered panic failed", err)
	}
}

func TestBusyDeadlineAndSuccessfulRecovery(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	external, err := sql.Open("sqlite", "file:"+db.Path()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	c, err := external.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err = c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	deadline, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = db.Write(deadline, func(c *sql.Conn) error { return nil })
	if err == nil {
		t.Fatal("external write lock ignored")
	}
	if elapsed := time.Since(start); elapsed > 750*time.Millisecond {
		t.Fatal("context busy bound not honored", elapsed)
	}
	if !db.IsReady() {
		t.Fatal("ordinary lock timeout disabled database")
	}
	c.ExecContext(ctx, "ROLLBACK")
	if err = db.Write(ctx, func(c *sql.Conn) error { return nil }); err != nil {
		t.Fatal("lock timeout did not recover", err)
	}
}
func TestCloseDrainsOperationsAndReleasesLock(t *testing.T) {
	db := testDB(t)
	started := make(chan struct{})
	finish := make(chan struct{})
	done := make(chan error, 1)
	go func() { db.Read(context.Background(), func(tx *sql.Tx) error { close(started); <-finish; return nil }) }()
	<-started
	go func() { done <- db.Close() }()
	select {
	case <-done:
		t.Fatal("close did not drain operation")
	default:
	}
	close(finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if db.IsReady() {
		t.Fatal("closed ready")
	}
	if err := db.Close(); err != nil {
		t.Fatal("idempotent close", err)
	}
	reopened, err := Open(db.Path())
	if err != nil {
		t.Fatal("lock not released", err)
	}
	reopened.Close()
}
func TestInstanceFlockAcrossProcesses(t *testing.T) {
	if path := os.Getenv("AGENT_COMPUTER_FLOCK_PATH"); path != "" {
		if lock, err := AcquireLock(path); err == nil {
			lock.Close()
			os.Exit(10)
		}
		os.Exit(0)
	}
	path := testPath(t)
	lock, err := AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(path); err == nil {
		t.Fatal("second instance lock allowed")
	}
	child := exec.Command(os.Args[0], "-test.run=^TestInstanceFlockAcrossProcesses$")
	child.Env = append(os.Environ(), "AGENT_COMPUTER_FLOCK_PATH="+path)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("child lock: %v %s", err, out)
	}
	lock.Close()
	again, err := AcquireLock(path)
	if err != nil {
		t.Fatal("stale lock file prevents restart", err)
	}
	again.Close()
}
func TestPrivateFilesAndUnsafePaths(t *testing.T) {
	for _, kind := range []string{"wide-file", "wide-directory", "symlink-file", "symlink-directory", "directory-as-file", "fifo", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			path := testPath(t)
			if err := CreatePrivateFile(path, []byte("private")); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "wide-file":
				os.Chmod(path, 0644)
			case "wide-directory":
				os.Chmod(filepath.Dir(path), 0755)
			case "symlink-file":
				os.Rename(path, path+".real")
				os.Symlink(path+".real", path)
			case "symlink-directory":
				os.Symlink(filepath.Dir(path), filepath.Dir(path)+"-link")
				path = filepath.Join(filepath.Dir(path)+"-link", "data.db")
			case "directory-as-file":
				os.Remove(path)
				os.Mkdir(path, 0600)
			case "fifo":
				os.Remove(path)
				if err := exec.Command("mkfifo", path).Run(); err != nil {
					t.Fatal(err)
				}
				os.Chmod(path, 0600)
			case "hardlink":
				if err := os.Link(path, path+".linked"); err != nil {
					t.Fatal(err)
				}
			}
			if f, err := OpenPrivateFile(path); err == nil {
				f.Close()
				t.Fatal("unsafe file accepted")
			}
		})
	}
	path := testPath(t)
	if err := CreatePrivateFile(path, []byte("private")); err != nil {
		t.Fatal(err)
	}
	if err := CreatePrivateFile(path, []byte("overwrite")); err == nil {
		t.Fatal("exclusive creation overwrote")
	}
	if err := CopyPrivateFile(path, path+".backup"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateFile(path + ".backup"); err != nil {
		t.Fatal(err)
	}
}
func TestUnsafeSQLiteSidecars(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm", "-journal", ".lock"} {
		t.Run(suffix, func(t *testing.T) {
			db := testDB(t)
			path := db.Path()
			db.Close()
			os.WriteFile(path+suffix, []byte("residue"), 0644)
			os.Chmod(path+suffix, 0644)
			if opened, err := Open(path); err == nil {
				opened.Close()
				t.Fatal("unsafe sidecar accepted")
			}
		})
	}
}
