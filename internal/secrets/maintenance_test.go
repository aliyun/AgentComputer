package secrets

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcomputer/internal/storage"
)

func requireSafeMaintenanceError(t *testing.T, err error, sensitive ...string) {
	t.Helper()
	status(t, err, 503)
	_, kind, message := SafeError(err)
	if kind != "secrets_unavailable" {
		t.Fatal("unexpected maintenance error kind", kind)
	}
	for _, value := range sensitive {
		if strings.Contains(message, value) || strings.Contains(err.Error(), value) {
			t.Fatal("maintenance error exposed sensitive data")
		}
	}
}

func TestSecretsBackupOfflineFailureReleasesLock(t *testing.T) {
	for _, failure := range []string{"missing-key", "wrong-key", "record-authentication", "canceled-checkpoint", "existing-destination", "unsafe-destination"} {
		t.Run(failure, func(t *testing.T) {
			f := setup(t)
			const secretValue = "TEST_MAINTENANCE_SECRET_VALUE"
			mustCreate(t, f, "first-key", secretValue)
			mustCreate(t, f, "last-key", "TEST_OTHER_MAINTENANCE_VALUE")
			ctx := context.Background()
			destination := f.backup
			keyPath := f.key
			switch failure {
			case "missing-key":
				keyPath = f.key + ".missing"
			case "wrong-key":
				keyPath = f.key + ".wrong"
				if err := storage.CreatePrivateFile(keyPath, make([]byte, 32)); err != nil {
					t.Fatal(err)
				}
			case "record-authentication":
				// Bounds and SQLite constraints still pass; every record must be
				// authenticated before any destination is written.
				if err := f.db.Write(ctx, func(c *sql.Conn) error {
					_, err := c.ExecContext(ctx, "UPDATE secrets SET ciphertext=zeroblob(length(ciphertext)) WHERE name='last-key'")
					return err
				}); err != nil {
					t.Fatal(err)
				}
			case "canceled-checkpoint":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			case "existing-destination":
				if err := storage.CreatePrivateFile(destination, []byte("preserved backup")); err != nil {
					t.Fatal(err)
				}
			case "unsafe-destination":
				destination = f.backup + "/missing.db"
			}
			assertNoPlaintext(t, f, secretValue, "TEST_OTHER_MAINTENANCE_VALUE")
			if err := f.db.Close(); err != nil {
				t.Fatal(err)
			}
			err := BackupOffline(ctx, f.database, keyPath, destination)
			requireSafeMaintenanceError(t, err, f.database, keyPath, destination, secretValue)
			assertNoPlaintext(t, f, secretValue, "TEST_OTHER_MAINTENANCE_VALUE")
			// Includes New/key/authentication errors before the storage backup,
			// and checkpoint/copy errors after ownership is consumed.
			reopened, err := storage.Open(f.database)
			if err != nil {
				t.Fatal("failed backup leaked its instance lock", err)
			}
			defer reopened.Close()
			if failure != "record-authentication" {
				s, err := New(reopened, f.key)
				if err != nil {
					reopened.Close()
					t.Fatal("failed backup damaged source state", err)
				}
				if resolve(t, s, "first-key") != secretValue {
					t.Error("failed backup changed the source secret")
				}
			}
			if err := reopened.Close(); err != nil {
				t.Fatal(err)
			}
			if failure == "existing-destination" {
				data, err := os.ReadFile(destination)
				if err != nil || !bytes.Equal(data, []byte("preserved backup")) {
					t.Fatal("backup replaced an existing destination", err)
				}
			} else if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatal("failed backup created a destination", err)
			}
		})
	}
}

func TestSecretsBackupOfflineRefusesRunningInstanceWithoutPoisoning(t *testing.T) {
	f := setup(t)
	const value = "TEST_RUNNING_MAINTENANCE_VALUE"
	mustCreate(t, f, "running-key", value)
	// A missing key would poison New if validation ran against the service DB.
	err := BackupOffline(context.Background(), f.database, f.key+".missing", f.backup)
	requireSafeMaintenanceError(t, err, f.database, f.key, f.backup, value)
	if !f.s.IsReady() || resolve(t, f.s, "running-key") != value {
		t.Fatal("rejected live backup disabled or modified the running service")
	}
	if _, err := os.Lstat(f.backup); !os.IsNotExist(err) {
		t.Fatal("rejected live backup created a destination", err)
	}
}

func TestSecretsValidationAndDBBackupShareInstanceLock(t *testing.T) {
	f := setup(t)
	const value = "TEST_VALIDATED_MAINTENANCE_VALUE"
	mustCreate(t, f, "validated-key", value)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(f.database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(db, f.key)
	if err != nil {
		t.Fatal(err)
	}
	if lock, err := storage.AcquireLock(f.database); err == nil {
		lock.Close()
		t.Fatal("validation released its instance lock")
	}
	if err := db.BackupOffline(context.Background(), f.backup); err != nil {
		t.Fatal("validated handle could not back up under its original lock", err)
	}
	if s.IsReady() {
		t.Fatal("offline backup left the consumed validation service ready")
	}
	backup, err := storage.Open(f.backup)
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	restored, err := New(backup, f.key)
	if err != nil || resolve(t, restored, "validated-key") != value {
		t.Fatal("validated backup lost authenticated data", err)
	}
	source, err := storage.Open(f.database)
	if err != nil {
		t.Fatal("successful backup leaked its instance lock", err)
	}
	source.Close()
}

func TestMaintenanceModuleValidatorsRejectCorruptBackupAndRestore(t *testing.T) {
	for _, operation := range []string{"backup", "restore"} {
		t.Run(operation, func(t *testing.T) {
			database, key, backupPath := paths(t)
			if err := InitializeWithOptions(database, key, false, initializationOptions()); err != nil {
				t.Fatal(err)
			}
			db, err := storage.Open(database)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := db.Write(ctx, func(c *sql.Conn) error {
				_, err := c.ExecContext(ctx, "UPDATE initialization_test_module SET phase='corrupt'")
				return err
			}); err != nil {
				db.Close()
				t.Fatal(err)
			}
			// Shared integrity and Secrets authentication both pass; only the
			// registered module validator can reject this damaged snapshot.
			if _, err := New(db, key); err != nil {
				db.Close()
				t.Fatal("test did not isolate module corruption", err)
			}
			if operation == "backup" {
				db.Close()
				err = BackupOffline(ctx, database, key, backupPath)
				requireSafeMaintenanceError(t, err, "TEST_MODULE_CORRUPTION", database, key, backupPath)
				requireAbsent(t, backupPath)
			} else {
				// Intentionally bypass the Secrets helper to build a corrupt but
				// fully checkpointed source for the restore rejection test.
				if err := db.BackupOffline(ctx, backupPath); err != nil {
					t.Fatal(err)
				}
				target, targetKey, _ := paths(t)
				err = RestoreOffline(ctx, backupPath, key, target, targetKey)
				requireSafeMaintenanceError(t, err, "TEST_MODULE_CORRUPTION", backupPath, target, targetKey)
				for _, path := range []string{target, targetKey, target + ".initialized"} {
					requireAbsent(t, path)
				}
				for _, path := range []string{backupPath, target} {
					lock, err := storage.AcquireLock(path)
					if err != nil {
						t.Fatal("rejected restore leaked lock", path, err)
					}
					lock.Close()
				}
			}
			lock, err := storage.AcquireLock(database)
			if err != nil {
				t.Fatal("module validation failure leaked source lock", err)
			}
			lock.Close()
		})
	}
}

func TestMaintenanceModuleValidatorsAreVersionGated(t *testing.T) {
	for _, version := range []int{2, 3} {
		t.Run(map[int]string{2: "pre-module-v2", 3: "module-v3"}[version], func(t *testing.T) {
			database, key, backupPath := paths(t)
			var err error
			if version == 2 {
				err = Initialize(database, key, false)
			} else {
				err = InitializeWithOptions(database, key, false, initializationOptions())
			}
			if err != nil {
				t.Fatal(err)
			}
			db, err := storage.Open(database)
			if err != nil {
				t.Fatal(err)
			}
			id := db.DatabaseID()
			db.Close()
			keyBackup := filepath.Join(filepath.Dir(key), "backup.key")
			if err := BackupKeyOffline(database, key, keyBackup); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := BackupOffline(ctx, database, key, backupPath); err != nil {
				t.Fatal("registered v3 validator blocked valid versioned backup", err)
			}
			target, targetKey, _ := paths(t)
			if err := RestoreOffline(ctx, backupPath, keyBackup, target, targetKey); err != nil {
				t.Fatal("registered v3 validator blocked valid versioned restore", err)
			}
			if string(readTestFile(t, target+".initialized")) != id || !bytes.Equal(readTestFile(t, targetKey), readTestFile(t, key)) {
				t.Fatal("restore changed identity/master key")
			}
			restored, err := storage.Open(target)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if err := restored.Read(ctx, func(tx *sql.Tx) error {
				v, err := storage.History(ctx, tx)
				if err != nil || v != version {
					t.Fatal("restore changed module version", v, err)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
