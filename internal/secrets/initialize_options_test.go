package secrets

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"agentcomputer/internal/storage"
)

// Stand in for a module which owns v3, without importing Settings or Config.
const initializationModuleSchema = `CREATE TABLE initialization_test_module (
 singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
 phase TEXT NOT NULL CHECK(length(phase) <= 16),
 initial_revision INTEGER NOT NULL
) STRICT`

func init() {
	storage.RegisterVersion(3)
	RegisterModuleValidator(3, validateInitializationModule)
}

func validateInitializationModule(ctx context.Context, db ReadOnlyDB) error {
	return db.Read(ctx, func(tx *sql.Tx) error {
		if storage.ValidateTable(ctx, tx, "initialization_test_module", initializationModuleSchema) != nil {
			return errors.New("TEST_MODULE_CORRUPTION")
		}
		var count, revision int
		var phase string
		if tx.QueryRowContext(ctx, "SELECT count(*) FROM initialization_test_module").Scan(&count) != nil || count != 1 {
			return errors.New("TEST_MODULE_CORRUPTION")
		}
		if tx.QueryRowContext(ctx, "SELECT CASE WHEN length(CAST(phase AS BLOB))<=16 THEN phase END, initial_revision FROM initialization_test_module WHERE singleton=1").Scan(&phase, &revision) != nil || revision != 1 || (phase != "pending" && phase != "served") {
			return errors.New("TEST_MODULE_CORRUPTION")
		}
		return nil
	})
}

func initializationModuleMigration() storage.Migration {
	return storage.Migration{Version: 3, Apply: func(ctx context.Context, c *sql.Conn, id string) error {
		_, err := c.ExecContext(ctx, initializationModuleSchema+"; INSERT INTO initialization_test_module VALUES(1,'pending',1)")
		return err
	}}
}

func recognizeIncompleteModule(ctx context.Context, db ReadOnlyDB) error {
	return db.Read(ctx, func(tx *sql.Tx) error {
		version, err := storage.History(ctx, tx)
		if err != nil {
			return err
		}
		if version == 2 {
			// Explicitly recognized pre-module interrupted state, not production
			// evidence. The test owner has separately confirmed never-served.
			var tables int
			if tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&tables) != nil || tables != 4 {
				return errors.New("unrecognized interrupted state")
			}
			return nil
		}
		var phase string
		var revision int
		if tx.QueryRowContext(ctx, "SELECT phase,initial_revision FROM initialization_test_module WHERE singleton=1").Scan(&phase, &revision) != nil || phase != "pending" || revision != 1 {
			return errors.New("not the original never-served revision")
		}
		return nil
	})
}

func initializationOptions() InitializeOptions {
	return InitializeOptions{
		AdditionalMigrations: []storage.Migration{initializationModuleMigration()},
		ValidateIncomplete:   recognizeIncompleteModule,
	}
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected file %s: %v", path, err)
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestInitializeWithOptionsSchemaIsOneTransaction(t *testing.T) {
	database, key, _ := paths(t)
	options := initializationOptions()
	fail := true
	apply := options.AdditionalMigrations[0].Apply
	options.AdditionalMigrations[0].Apply = func(ctx context.Context, c *sql.Conn, id string) error {
		var version, checks int
		var actualID string
		if err := c.QueryRowContext(ctx, "SELECT max(version) FROM schema_migrations").Scan(&version); err != nil || version != 2 {
			t.Fatal("module did not share v1/v2 transaction", err)
		}
		if err := c.QueryRowContext(ctx, "SELECT database_id FROM storage_meta").Scan(&actualID); err != nil || actualID != id {
			t.Fatal("module received a different identity", err)
		}
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM secrets_state").Scan(&checks); err != nil || checks != 1 {
			t.Fatal("Secrets state absent from module transaction", err)
		}
		if err := apply(ctx, c, id); err != nil {
			return err
		}
		if fail {
			return errors.New("TEST_INITIAL_MIGRATION_FAILURE")
		}
		return nil
	}
	calls := 0
	options.BeforeComplete = func(ctx context.Context, db *storage.DB) error {
		calls++
		requireAbsent(t, database+".initialized")
		if lock, err := storage.AcquireLock(database); err == nil {
			lock.Close()
			t.Fatal("BeforeComplete ran without the instance lock")
		}
		if s, err := New(db, key); err != nil || !s.IsReady() {
			t.Fatal("BeforeComplete ran before key/Secrets validation", err)
		}
		return nil
	}
	if err := InitializeWithOptions(database, key, false, options); err == nil {
		t.Fatal("failed initial migration succeeded")
	}
	if calls != 0 {
		t.Fatal("callback ran after failed schema transaction")
	}
	requireAbsent(t, database+".initialized")
	originalKey := readTestFile(t, key)
	lock, err := storage.AcquireLock(database)
	if err != nil {
		t.Fatal(err)
	}
	db, err := storage.OpenLocked(database, lock, true)
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	var tables int
	err = db.Read(context.Background(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&tables)
	})
	db.Close()
	if err != nil || tables != 0 {
		t.Fatal("partial v1/v2/module schema survived", tables, err)
	}
	fail = false
	if err := InitializeWithOptions(database, key, true, options); err != nil {
		t.Fatal("empty interrupted installation could not recover", err)
	}
	if calls != 1 || !bytes.Equal(originalKey, readTestFile(t, key)) {
		t.Fatal("recovery changed key or callback count")
	}
}

func TestInitializeBeforeCompleteFailureRetainsOriginalResidue(t *testing.T) {
	database, key, _ := paths(t)
	tokenPath := filepath.Join(filepath.Dir(key), "auth.token")
	options := initializationOptions()
	options.BeforeComplete = func(ctx context.Context, db *storage.DB) error {
		if err := storage.CreatePrivateFile(tokenPath, []byte("TEST_INITIAL_TOKEN")); err != nil {
			return err
		}
		return errors.New("TEST_CALLBACK_FAILURE")
	}
	requireSafeMaintenanceError(t, InitializeWithOptions(database, key, false, options), "TEST_CALLBACK_FAILURE", tokenPath)
	requireAbsent(t, database+".initialized")
	originalKey := readTestFile(t, key)
	originalToken := readTestFile(t, tokenPath)
	db, err := storage.Open(database)
	if err != nil {
		t.Fatal("committed schema was removed after callback failure", err)
	}
	originalID := db.DatabaseID()
	db.Close()
	calls := 0
	options.BeforeComplete = func(ctx context.Context, db *storage.DB) error {
		calls++
		if db.DatabaseID() != originalID || !bytes.Equal(originalToken, readTestFile(t, tokenPath)) {
			t.Fatal("retry did not reuse initial identity/credential")
		}
		return nil
	}
	if err := InitializeWithOptions(database, key, false, options); err == nil || calls != 0 {
		t.Fatal("unconfirmed recovery ran callback")
	}
	if err := InitializeWithOptions(database, key, true, options); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !bytes.Equal(originalKey, readTestFile(t, key)) || string(readTestFile(t, database+".initialized")) != originalID {
		t.Fatal("recovery changed identity/key or did not complete")
	}
	for _, path := range []string{database, key} {
		residue, err := filepath.Glob(path + ".initialization-residue-*")
		if err != nil || len(residue) == 0 {
			t.Fatal("explicit recovery did not retain residue", path, err)
		}
	}
}

func TestInitializeRecoveryMigratesAfterSecretValidation(t *testing.T) {
	f := setup(t)
	info := mustCreate(t, f, "original", "TEST_ORIGINAL_SECRET")
	ctx := context.Background()
	var originalNonce, originalCiphertext []byte
	if err := f.db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT nonce,ciphertext FROM secrets WHERE id=?", info.ID).Scan(&originalNonce, &originalCiphertext)
	}); err != nil {
		t.Fatal(err)
	}
	originalID := f.db.DatabaseID()
	originalKey := readTestFile(t, f.key)
	f.db.Close()
	if err := os.Remove(f.database + ".initialized"); err != nil {
		t.Fatal(err)
	}
	options := initializationOptions()
	options.BeforeComplete = func(ctx context.Context, db *storage.DB) error {
		if db.DatabaseID() != originalID {
			t.Fatal("module migration reset shared identity")
		}
		s, err := New(db, f.key)
		if err != nil || resolve(t, s, "original") != "TEST_ORIGINAL_SECRET" {
			t.Fatal("original Secret changed", err)
		}
		got, err := s.Get(ctx, "original")
		if err != nil || got != info {
			t.Fatal("original metadata/ETag changed", err)
		}
		var nonce, ciphertext []byte
		if err := db.Read(ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, "SELECT nonce,ciphertext FROM secrets WHERE id=?", info.ID).Scan(&nonce, &ciphertext)
		}); err != nil || !bytes.Equal(nonce, originalNonce) || !bytes.Equal(ciphertext, originalCiphertext) {
			t.Fatal("module migration rewrote Secret encryption", err)
		}
		return nil
	}
	if err := InitializeWithOptions(f.database, f.key, true, options); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(originalKey, readTestFile(t, f.key)) {
		t.Fatal("module migration changed master key")
	}
	backups, err := filepath.Glob(f.database + ".pre-migration-2-*")
	if err != nil || len(backups) != 1 {
		t.Fatal("recovery did not use DB.Migrate with pre-v3 backup", err)
	}
	backup, err := storage.Open(backups[0])
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	if err := backup.Read(ctx, func(tx *sql.Tx) error {
		v, err := storage.History(ctx, tx)
		if err != nil || v != 2 {
			t.Fatal("migration backup is not v2", v, err)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestInitializeExtensionRefusesUnrecognizedOrCompletedRecovery(t *testing.T) {
	for _, failure := range []string{"no-recognizer", "rejected-recognizer", "completed-v2", "served-without-marker", "corrupt-secret", "unknown-tables", "wrong-key", "bad-marker"} {
		t.Run(failure, func(t *testing.T) {
			database, key, _ := paths(t)
			if failure == "served-without-marker" {
				if err := InitializeWithOptions(database, key, false, initializationOptions()); err != nil {
					t.Fatal(err)
				}
			} else if err := Initialize(database, key, false); err != nil {
				t.Fatal(err)
			}
			db, err := storage.Open(database)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if failure == "served-without-marker" || failure == "unknown-tables" || failure == "corrupt-secret" {
				statement := "UPDATE initialization_test_module SET phase='served'"
				if failure == "unknown-tables" {
					statement = "CREATE TABLE unrecognized_residue(value TEXT) STRICT"
				}
				if failure == "corrupt-secret" {
					s, err := New(db, key)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := s.Create(ctx, "corrupt", "TEST_SECRET", ""); err != nil {
						t.Fatal(err)
					}
					statement = "UPDATE secrets SET ciphertext=zeroblob(length(ciphertext))"
				}
				if err := db.Write(ctx, func(c *sql.Conn) error { _, err := c.ExecContext(ctx, statement); return err }); err != nil {
					t.Fatal(err)
				}
			}
			db.Close()
			if failure != "completed-v2" {
				if err := os.Remove(database + ".initialized"); err != nil {
					t.Fatal(err)
				}
			}
			if failure == "bad-marker" {
				if err := storage.CreatePrivateFile(database+".initialized", []byte("not-the-database-id")); err != nil {
					t.Fatal(err)
				}
			}
			if failure == "wrong-key" {
				if err := os.WriteFile(key, make([]byte, 32), 0600); err != nil {
					t.Fatal(err)
				}
			}
			options := initializationOptions()
			if failure == "no-recognizer" {
				options.ValidateIncomplete = nil
			}
			if failure == "rejected-recognizer" {
				options.ValidateIncomplete = func(context.Context, ReadOnlyDB) error { return errors.New("not never-served") }
			}
			migrations, callbacks := 0, 0
			apply := options.AdditionalMigrations[0].Apply
			options.AdditionalMigrations[0].Apply = func(ctx context.Context, c *sql.Conn, id string) error {
				migrations++
				return apply(ctx, c, id)
			}
			options.BeforeComplete = func(context.Context, *storage.DB) error { callbacks++; return nil }
			if err := InitializeWithOptions(database, key, true, options); err == nil {
				t.Fatal("unsafe extended recovery succeeded")
			}
			if migrations != 0 || callbacks != 0 {
				t.Fatal("unsafe recovery changed module schema/credentials", migrations, callbacks)
			}
			lock, err := storage.AcquireLock(database)
			if err != nil {
				t.Fatal("failed initialization leaked lock", err)
			}
			lock.Close()
		})
	}
}

func TestCompletedAndRestoredInitializationNeverProvisionCredentials(t *testing.T) {
	for _, restored := range []bool{false, true} {
		t.Run(map[bool]string{false: "completed", true: "restored"}[restored], func(t *testing.T) {
			database, key, backupPath := paths(t)
			tokenPath := filepath.Join(filepath.Dir(key), "auth.token")
			options := initializationOptions()
			options.BeforeComplete = func(context.Context, *storage.DB) error {
				return storage.CreatePrivateFile(tokenPath, []byte("TEST_TOKEN"))
			}
			options.ValidateComplete = func(ctx context.Context, db ReadOnlyDB) error {
				// External credential IO occurs outside a DB read transaction.
				f, err := storage.OpenPrivateFile(tokenPath)
				if err != nil {
					return err
				}
				defer f.Close()
				value, err := io.ReadAll(io.LimitReader(f, 32))
				if err != nil || string(value) != "TEST_TOKEN" {
					return errors.New("invalid token")
				}
				return nil
			}
			if err := InitializeWithOptions(database, key, false, options); err != nil {
				t.Fatal(err)
			}
			calls := 0
			options.BeforeComplete = func(context.Context, *storage.DB) error {
				calls++
				return storage.CreatePrivateFile(tokenPath, []byte("TEST_REGENERATED_TOKEN"))
			}
			if err := InitializeWithOptions(database, key, true, options); err != nil || calls != 0 {
				t.Fatal("valid marker did not permit pure repeat validation", err, calls)
			}
			if restored {
				if err := BackupOffline(context.Background(), database, key, backupPath); err != nil {
					t.Fatal(err)
				}
				restoredDatabase, restoredKey, _ := paths(t)
				if err := RestoreOffline(context.Background(), backupPath, key, restoredDatabase, restoredKey); err != nil {
					t.Fatal(err)
				}
				database, key = restoredDatabase, restoredKey
			}
			marker := readTestFile(t, database+".initialized")
			if err := os.Remove(tokenPath); err != nil {
				t.Fatal(err)
			}
			if err := InitializeWithOptions(database, key, true, options); err == nil || calls != 0 {
				t.Fatal("completed/restored marker authorized lost Token regeneration", err, calls)
			}
			requireAbsent(t, tokenPath)
			if !bytes.Equal(marker, readTestFile(t, database+".initialized")) {
				t.Fatal("completed marker changed")
			}
			for _, path := range []string{database, key} {
				residue, err := filepath.Glob(path + ".initialization-residue-*")
				if err != nil || len(residue) != 0 {
					t.Fatal("completed-marker validation created recovery residue", path, err)
				}
			}
		})
	}
}

func legacyV1Fixture(t *testing.T) (*storage.DB, string, string) {
	t.Helper()
	database, key, _ := paths(t)
	lock, err := storage.AcquireLock(database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	if err := storage.CreatePrivateFile(database, nil); err != nil {
		t.Fatal(err)
	}
	db, err := storage.OpenLocked(database, lock, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.InitializeSchema(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	return db, database, key
}

func stageLegacyKeyFixture(t *testing.T, db *storage.DB, keyPath string) []byte {
	t.Helper()
	key := make([]byte, legacyKeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	if err := storage.CreatePrivateFile(keyPath+legacyStagedKeySuffix, append(key, legacyKeyProof(db, keyPath, key)...)); err != nil {
		t.Fatal(err)
	}
	return key
}

func TestPreSecretsRecoveryAcrossKeyAndCommitBoundaries(t *testing.T) {
	for _, phase := range []string{"staged", "receipted", "rolled-back", "committed", "stage-removed"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			db, database, keyPath := legacyV1Fixture(t)
			id := db.DatabaseID()
			stagePath := keyPath + legacyStagedKeySuffix
			next := initializationModuleMigration()
			var key []byte
			switch phase {
			case "staged", "receipted":
				key = stageLegacyKeyFixture(t, db, keyPath)
				if phase == "receipted" {
					if err := storage.CreatePrivateFile(database+legacyReceiptSuffix, legacyKeyProof(db, keyPath, key)); err != nil {
						t.Fatal(err)
					}
				}
				requireAbsent(t, keyPath)
			case "rolled-back":
				failing := next
				failing.Apply = func(ctx context.Context, c *sql.Conn, id string) error {
					if err := next.Apply(ctx, c, id); err != nil {
						return err
					}
					return errors.New("test interruption before commit")
				}
				if err := MigratePreSecrets(ctx, db, keyPath, failing); err == nil {
					t.Fatal("interrupted transaction succeeded")
				}
				key = readTestFile(t, keyPath)
			case "committed", "stage-removed":
				if err := prepareLegacyKey(db, keyPath); err != nil {
					t.Fatal(err)
				}
				key = readTestFile(t, keyPath)
				aead, err := newCipher(key)
				if err != nil || db.Migrate(ctx, []storage.Migration{migration(aead), next}) != nil {
					t.Fatal("could not commit migration fixture", err)
				}
				if phase == "stage-removed" {
					if err := os.Remove(stagePath); err != nil {
						t.Fatal(err)
					}
				}
			}
			requireAbsent(t, database+".initialized")
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if err := Initialize(database, keyPath, true); err == nil {
				t.Fatal("generic initialization recovered an explicit legacy import")
			}
			db, err := storage.Open(database)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if phase == "committed" || phase == "stage-removed" {
				if err := MigratePreSecrets(ctx, db, keyPath, next); err == nil {
					t.Fatal("already committed migration was admitted as v1")
				}
				if err := CompleteLegacyMigration(ctx, db, keyPath); err != nil {
					t.Fatal(err)
				}
			} else if err := MigratePreSecrets(ctx, db, keyPath, next); err != nil {
				t.Fatal(err)
			}
			if db.DatabaseID() != id || string(readTestFile(t, database+".initialized")) != id || !bytes.Equal(readTestFile(t, keyPath), key) {
				t.Fatal("retry changed the migration identity or key")
			}
			requireAbsent(t, stagePath)
		})
	}
}

func TestPreSecretsRecoveryRejectsUnrelatedOrUnsafeResidue(t *testing.T) {
	for _, residue := range []string{"key-only", "wrong-key", "partial-key", "partial-receipt", "foreign-receipt", "foreign-stage", "foreign-schema", "wrong-path", "hardlinked-stage"} {
		t.Run(residue, func(t *testing.T) {
			ctx := context.Background()
			db, database, keyPath := legacyV1Fixture(t)
			stagePath, receiptPath := keyPath+legacyStagedKeySuffix, database+legacyReceiptSuffix
			if residue == "key-only" {
				if err := storage.CreatePrivateFile(keyPath, make([]byte, legacyKeySize)); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := prepareLegacyKey(db, keyPath); err != nil {
					t.Fatal(err)
				}
				var err error
				switch residue {
				case "wrong-key":
					err = os.WriteFile(keyPath, make([]byte, legacyKeySize), 0600)
				case "partial-key":
					err = os.Truncate(keyPath, 1)
				case "partial-receipt":
					err = os.Truncate(receiptPath, 1)
				case "foreign-receipt", "foreign-stage":
					other, otherDatabase, otherKey := legacyV1Fixture(t)
					if err := prepareLegacyKey(other, otherKey); err != nil {
						t.Fatal(err)
					}
					from, to := otherDatabase+legacyReceiptSuffix, receiptPath
					if residue == "foreign-stage" {
						from, to = otherKey+legacyStagedKeySuffix, stagePath
					}
					err = os.WriteFile(to, readTestFile(t, from), 0600)
				case "foreign-schema":
					err = db.Write(ctx, func(c *sql.Conn) error {
						_, err := c.ExecContext(ctx, `CREATE TABLE sqliteX_residue (value TEXT) STRICT`)
						return err
					})
				case "wrong-path":
					keyPath += ".other"
				case "hardlinked-stage":
					err = os.Link(stagePath, stagePath+".alias")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			next := storage.Migration{Version: 3, Apply: func(context.Context, *sql.Conn, string) error {
				t.Fatal("unrecognized residue reached the migration transaction")
				return nil
			}}
			if err := MigratePreSecrets(ctx, db, keyPath, next); err == nil {
				t.Fatal("unrecognized residue was accepted")
			}
			requireAbsent(t, database+".initialized")
		})
	}
}

func TestInitializationValidationHandleIsReadOnly(t *testing.T) {
	database, key, _ := paths(t)
	options := initializationOptions()
	options.ValidateComplete = func(ctx context.Context, db ReadOnlyDB) error {
		if _, writable := any(db).(*storage.DB); writable {
			t.Fatal("validator received a writable DB handle")
		}
		return db.Read(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "UPDATE initialization_test_module SET phase='served'"); err == nil {
				t.Fatal("validator could mutate the database")
			}
			return nil
		})
	}
	if err := InitializeWithOptions(database, key, false, options); err != nil {
		t.Fatal(err)
	}
	if err := InitializeWithOptions(database, key, true, options); err != nil {
		t.Fatal(err)
	}
}
