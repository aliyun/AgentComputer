package secrets

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentcomputer/internal/storage"
)

func TestNoImplicitCreationAndProductionLoss(t *testing.T) {
	database, key, _ := paths(t)
	if _, err := storage.Open(database); err == nil {
		t.Fatal("normal open created database")
	}
	if _, err := os.Lstat(database); !os.IsNotExist(err) {
		t.Fatal("database appeared")
	}
	if err := Initialize(database, key, false); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(database, key, false); err == nil {
		t.Fatal("initialization not exclusive")
	}
	if err := Initialize(database, key, true); err != nil {
		t.Fatal("committed initialization recovery", err)
	}
	original, _ := os.ReadFile(key)
	if err := os.Remove(database); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(database, key, true); err == nil {
		t.Fatal("recreated lost production database")
	}
	after, _ := os.ReadFile(key)
	if !bytes.Equal(original, after) {
		t.Fatal("lost data recovery replaced key")
	}
	if _, err := storage.Open(database); err == nil {
		t.Fatal("missing database accepted")
	}
}
func TestMissingKeyAndStateFailClosed(t *testing.T) {
	for _, what := range []string{"key", "key-check", "database-id", "migration"} {
		t.Run(what, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			mustCreate(t, f, "key", "TEST_ONLY_STORED_VALUE")
			if what == "key" {
				os.Remove(f.key)
			} else {
				statement := "DELETE FROM secrets_state"
				if what == "database-id" {
					statement = "DELETE FROM storage_meta"
				}
				if what == "migration" {
					statement = "DELETE FROM schema_migrations WHERE version=1"
				}
				if err := f.db.Write(ctx, func(c *sql.Conn) error { _, err := c.ExecContext(ctx, statement); return err }); err != nil {
					t.Fatal(err)
				}
			}
			f.db.Close()
			db, err := storage.Open(f.database)
			if err == nil {
				defer db.Close()
				_, err = New(db, f.key)
			}
			if err == nil {
				t.Fatal("lost state accepted")
			}
			if err := Initialize(f.database, f.key, true); err == nil {
				t.Fatal("lost initialized state repaired automatically")
			}
		})
	}
}
func TestExplicitInterruptedInitializationRecovery(t *testing.T) {
	for _, stage := range []string{"key-only", "empty-db", "rolled-back-schema", "committed"} {
		t.Run(stage, func(t *testing.T) {
			database, key, _ := paths(t)
			if createKey(key) != nil {
				t.Fatal("create key")
			}
			original, _ := os.ReadFile(key)
			if stage != "key-only" {
				if err := storage.CreatePrivateFile(database, nil); err != nil {
					t.Fatal(err)
				}
				if stage != "empty-db" {
					lock, err := storage.AcquireLock(database)
					if err != nil {
						t.Fatal(err)
					}
					db, err := storage.OpenLocked(database, lock, true)
					if err != nil {
						t.Fatal(err)
					}
					if stage == "rolled-back-schema" {
						err = db.Write(context.Background(), func(c *sql.Conn) error { c.ExecContext(context.Background(), storage.MetaSchema); return invalid() })
						if err == nil {
							t.Fatal("expected rollback")
						}
					} else {
						aead, _ := newCipher(original)
						if err := db.InitializeSchema(context.Background(), []storage.Migration{migration(aead)}); err != nil {
							t.Fatal(err)
						}
					}
					db.Close()
				}
			}
			if err := Initialize(database, key, false); err == nil {
				t.Fatal("normal initializer reused residue")
			}
			if err := Initialize(database, key, true); err != nil {
				t.Fatal("explicit recovery", err)
			}
			current, _ := os.ReadFile(key)
			if !bytes.Equal(original, current) {
				t.Fatal("recovery replaced full key")
			}
			copies, _ := filepath.Glob(key + ".initialization-residue-*")
			if len(copies) == 0 {
				t.Fatal("recovery did not preserve residue")
			}
			db, err := storage.Open(database)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			s, err := New(db, key)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.Create(context.Background(), "recovery-check", "TEST_RECOVERY_VALUE", "")
			if err != nil || resolve(t, s, "recovery-check") != "TEST_RECOVERY_VALUE" {
				t.Fatal("recovered execution resolution", err)
			}
		})
	}
}
func TestPartialKeyUnknownAndCorruptInitializationRefused(t *testing.T) {
	for _, caseName := range []string{"partial-key", "unknown-tables", "not-sqlite", "newer-schema", "gap-history"} {
		t.Run(caseName, func(t *testing.T) {
			database, key, _ := paths(t)
			if caseName == "partial-key" {
				storage.CreatePrivateFile(key, []byte("incomplete"))
			} else {
				createKey(key)
			}
			if caseName == "not-sqlite" {
				storage.CreatePrivateFile(database, []byte("not a database"))
			} else {
				storage.CreatePrivateFile(database, nil)
				lock, err := storage.AcquireLock(database)
				if err != nil {
					t.Fatal(err)
				}
				db, err := storage.OpenLocked(database, lock, true)
				if err != nil {
					t.Fatal(err)
				}
				if caseName == "unknown-tables" {
					db.Write(context.Background(), func(c *sql.Conn) error {
						_, err := c.ExecContext(context.Background(), "CREATE TABLE other_business(value TEXT) STRICT")
						return err
					})
				}
				if caseName == "newer-schema" || caseName == "gap-history" {
					aead, _ := newCipher(make([]byte, 32))
					db.InitializeSchema(context.Background(), []storage.Migration{migration(aead)})
					statement := "INSERT INTO schema_migrations VALUES(999,'2026-01-01T00:00:00Z')"
					if caseName == "gap-history" {
						statement = "DELETE FROM schema_migrations WHERE version=1"
					}
					db.Write(context.Background(), func(c *sql.Conn) error { _, err := c.ExecContext(context.Background(), statement); return err })
				}
				db.Close()
			}
			before, _ := os.ReadFile(key)
			if err := Initialize(database, key, true); err == nil {
				t.Fatal("unsafe recovery accepted")
			}
			after, _ := os.ReadFile(key)
			if !bytes.Equal(before, after) {
				t.Fatal("unsafe recovery altered key")
			}
		})
	}
}
func createOldShared(t *testing.T, database string) {
	t.Helper()
	if err := storage.CreatePrivateFile(database, nil); err != nil {
		t.Fatal(err)
	}
	lock, err := storage.AcquireLock(database)
	if err != nil {
		t.Fatal(err)
	}
	db, err := storage.OpenLocked(database, lock, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Write(context.Background(), func(c *sql.Conn) error {
		_, err := c.ExecContext(context.Background(), "CREATE TABLE other_business(id INTEGER PRIMARY KEY, value TEXT NOT NULL) STRICT; INSERT INTO other_business VALUES(1,'preserve me')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
func TestKnownOldSchemaMigrationPreservesSharedDataAndBackup(t *testing.T) {
	database, key, _ := paths(t)
	createOldShared(t, database)
	if err := Initialize(database, key, false); err != nil {
		t.Fatal("known old schema initialization", err)
	}
	db, err := storage.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(db, key)
	if err != nil {
		t.Fatal(err)
	}
	mustValue := ""
	if err := db.Read(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT value FROM other_business WHERE id=1").Scan(&mustValue)
	}); err != nil || mustValue != "preserve me" {
		t.Fatal("migration removed other module", err)
	}
	backups, _ := filepath.Glob(database + ".pre-migration-1-*")
	if len(backups) != 1 {
		t.Fatal("migration backup missing")
	}
	old, err := storage.Open(backups[0])
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	var version int
	old.Read(context.Background(), func(tx *sql.Tx) error {
		var err error
		version, err = storage.History(context.Background(), tx)
		return err
	})
	if version != 1 {
		t.Fatal("backup not pre-migration")
	}
	if !s.IsReady() {
		t.Fatal("migrated service not ready")
	}
}
func TestMigrationFailureIsAtomic(t *testing.T) {
	database, _, _ := paths(t)
	createOldShared(t, database)
	db, err := storage.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	err = db.Migrate(context.Background(), []storage.Migration{{Version: 2, Apply: func(ctx context.Context, c *sql.Conn, id string) error {
		if _, err := c.ExecContext(ctx, "CREATE TABLE migration_partial(id INTEGER) STRICT"); err != nil {
			return err
		}
		return invalid()
	}}})
	if err == nil {
		t.Fatal("migration should fail")
	}
	var partial int
	var version int
	err = db.Read(context.Background(), func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(context.Background(), "SELECT count(*) FROM sqlite_schema WHERE name='migration_partial'").Scan(&partial); err != nil {
			return err
		}
		var err error
		version, err = storage.History(context.Background(), tx)
		return err
	})
	if err != nil || partial != 0 || version != 1 {
		t.Fatal("partial migration survived", err)
	}
	if !db.IsReady() {
		t.Fatal("confirmed rollback permanently disabled storage")
	}
}
func TestOfflineBackupRestoreWithWALAndIndependentKey(t *testing.T) {
	f := setup(t)
	mustCreate(t, f, "backup-key", "TEST_BACKUP_ORIGINAL")
	// Ensure there is committed, uncheckpointed WAL, and maintenance cannot run
	// while the instance lock is held.
	st, err := os.Stat(f.database + "-wal")
	if err != nil || st.Size() == 0 {
		t.Fatal("no active WAL", err)
	}
	assertNoPlaintext(t, f, "TEST_BACKUP_ORIGINAL")
	if err = BackupOffline(context.Background(), f.database, f.key, f.backup); err == nil {
		t.Fatal("live file backup permitted")
	}
	assertNoPlaintext(t, f, "TEST_BACKUP_ORIGINAL")
	f.db.Close()
	backupKey := filepath.Join(filepath.Dir(f.key), "backup.key")
	if err = BackupKeyOffline(f.database, f.key, backupKey); err != nil {
		t.Fatal(err)
	}
	if err = BackupOffline(context.Background(), f.database, f.key, f.backup); err != nil {
		t.Fatal("offline backup", err)
	}
	assertNoPlaintext(t, f, "TEST_BACKUP_ORIGINAL")
	database, key, restoredBackup := paths(t)
	if err = RestoreOffline(context.Background(), f.backup, backupKey, database, key); err != nil {
		t.Fatal("restore", err)
	}
	db, err := storage.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(db, key)
	if err != nil || resolve(t, s, "backup-key") != "TEST_BACKUP_ORIGINAL" {
		t.Fatal("restored authentication/resolution", err)
	}
	assertNoPlaintext(t, &fixture{database: database, backup: restoredBackup}, "TEST_BACKUP_ORIGINAL")
	if err = RestoreOffline(context.Background(), f.backup, backupKey, database, key); err == nil {
		t.Fatal("restore overwrote live target")
	}
	db.Close()
	if err = RestoreOffline(context.Background(), f.backup, backupKey, database, key); err == nil {
		t.Fatal("restore overwrote existing target")
	}
	badKey := filepath.Join(filepath.Dir(f.key), "wrong.key")
	storage.CreatePrivateFile(badKey, make([]byte, 32))
	d2, k2, _ := paths(t)
	if err = RestoreOffline(context.Background(), f.backup, badKey, d2, k2); err == nil {
		t.Fatal("wrong backup key accepted")
	}
	if _, err = os.Lstat(d2); !os.IsNotExist(err) {
		t.Fatal("wrong key wrote target DB")
	}
	// A stale target WAL is not manually deleted or mixed into the backup.
	d3, k3, _ := paths(t)
	storage.CreatePrivateFile(d3+"-wal", []byte("residue"))
	if err = RestoreOffline(context.Background(), f.backup, backupKey, d3, k3); err == nil {
		t.Fatal("restore accepted stale WAL")
	}
}

// Child exits without Close to leave real SQLite crash-recovery WAL behind.
func TestCrashRecoveryWAL(t *testing.T) {
	if database := os.Getenv("AGENT_COMPUTER_STORAGE_CRASH_DB"); database != "" {
		key := os.Getenv("AGENT_COMPUTER_STORAGE_CRASH_KEY")
		db, err := storage.Open(database)
		if err != nil {
			os.Exit(11)
		}
		s, err := New(db, key)
		if err != nil {
			os.Exit(12)
		}
		if _, err = s.Create(context.Background(), "crash-key", "TEST_CRASH_VALUE", ""); err != nil {
			os.Exit(13)
		}
		// Test both a committed record and an uncommitted modification on exit.
		db.Write(context.Background(), func(c *sql.Conn) error {
			if _, err := c.ExecContext(context.Background(), "UPDATE secrets SET version=99 WHERE name='crash-key'"); err != nil {
				os.Exit(14)
			}
			os.Exit(0)
			return nil
		})
		os.Exit(15)
	}
	database, key, backup := paths(t)
	if err := Initialize(database, key, false); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestCrashRecoveryWAL$")
	child.Env = append(os.Environ(), "AGENT_COMPUTER_STORAGE_CRASH_DB="+database, "AGENT_COMPUTER_STORAGE_CRASH_KEY="+key)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("crash child: %v %s", err, strings.TrimSpace(string(out)))
	}
	st, err := os.Stat(database + "-wal")
	if err != nil || st.Size() == 0 {
		t.Fatal("crash left no WAL", err)
	}
	assertNoPlaintext(t, &fixture{database: database, backup: backup}, "TEST_CRASH_VALUE")
	restoredDatabase, restoredKey, restoredBackup := paths(t)
	if err = RestoreOffline(context.Background(), database, key, restoredDatabase, restoredKey); err != nil {
		t.Fatal("crash checkpoint restore", err)
	}
	restored, err := storage.Open(restoredDatabase)
	if err != nil {
		t.Fatal(err)
	}
	restoredService, err := New(restored, restoredKey)
	if err != nil || resolve(t, restoredService, "crash-key") != "TEST_CRASH_VALUE" {
		restored.Close()
		t.Fatal("restore lost committed WAL or copied an uncommitted version", err)
	}
	assertNoPlaintext(t, &fixture{database: restoredDatabase, backup: restoredBackup}, "TEST_CRASH_VALUE")
	restored.Close()
	if err = BackupOffline(context.Background(), database, key, backup); err != nil {
		t.Fatal("crash checkpoint backup", err)
	}
	assertNoPlaintext(t, &fixture{database: database, backup: backup}, "TEST_CRASH_VALUE")
	db, err := storage.Open(backup)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(db, key)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Get(context.Background(), "crash-key")
	if err != nil || info.Version != 1 || resolve(t, s, "crash-key") != "TEST_CRASH_VALUE" {
		t.Fatal("crash transaction not atomic", err)
	}
}
