package secrets

import (
	"context"
	"database/sql"
	"sort"
	"sync"

	"agentcomputer/internal/storage"
)

// ReadOnlyDB exposes snapshot reads and shared identity, but not migration,
// writes, lock ownership or Close. Validators must close rows inside Read and
// perform decoding/other validation after the short read transaction ends.
type ReadOnlyDB interface {
	Read(context.Context, func(*sql.Tx) error) error
	DatabaseID() string
	StoragePaths() (databasePath, keyPath string)
}

type validationDB struct {
	db      *storage.DB
	keyPath string
}

func (v validationDB) Read(ctx context.Context, fn func(*sql.Tx) error) error {
	return v.db.Read(ctx, fn)
}
func (v validationDB) DatabaseID() string             { return v.db.DatabaseID() }
func (v validationDB) StoragePaths() (string, string) { return v.db.Path(), v.keyPath }

// ModuleValidator is pure validation. It must never provision credentials,
// repair data, open another DB, retain the handle or publish module readiness.
// The supplied handle cannot be asserted to *storage.DB; Read uses query-only
// connections. External credential checks must also be strictly read-only.
type ModuleValidator func(context.Context, ReadOnlyDB) error

var moduleValidators = struct {
	sync.Mutex
	byVersion map[int]ModuleValidator
}{byVersion: make(map[int]ModuleValidator)}

// RegisterModuleValidator is called by the owning module in package init, after
// its storage.RegisterVersion. No secrets -> module import is needed. A validator
// runs only when its version is already present, so a v2 pre-import backup is not
// blocked by Settings validation. Duplicate/invalid registrations panic.
func RegisterModuleValidator(version int, validate ModuleValidator) {
	moduleValidators.Lock()
	defer moduleValidators.Unlock()
	if version < 2 || validate == nil || moduleValidators.byVersion[version] != nil {
		panic("invalid or duplicate module validator")
	}
	moduleValidators.byVersion[version] = validate
}

func validateModule(ctx context.Context, db *storage.DB, keyPath string, validate ModuleValidator) error {
	if validate != nil && validate(ctx, validationDB{db: db, keyPath: keyPath}) != nil {
		db.FailClosed()
		return unavailable()
	}
	return nil
}

func validateModules(ctx context.Context, db *storage.DB, keyPath string) error {
	var version int
	if db.Read(ctx, func(tx *sql.Tx) error {
		var err error
		version, err = storage.History(ctx, tx)
		return err
	}) != nil {
		return unavailable()
	}
	moduleValidators.Lock()
	versions := make([]int, 0, len(moduleValidators.byVersion))
	validators := make(map[int]ModuleValidator, len(moduleValidators.byVersion))
	for v, validate := range moduleValidators.byVersion {
		if v <= version {
			versions = append(versions, v)
			validators[v] = validate
		}
	}
	moduleValidators.Unlock()
	sort.Ints(versions)
	for _, v := range versions {
		if validateModule(ctx, db, keyPath, validators[v]) != nil {
			return unavailable()
		}
	}
	return nil
}

// BackupOffline verifies the key, all Secrets and all present registered modules,
// then checkpoints, closes
// SQLite and copies the database under the same continuously held instance lock.
// The key must be separately copied/protected with BackupKeyOffline.
func BackupOffline(ctx context.Context, databasePath, keyPath, destination string) error {
	db, err := storage.Open(databasePath)
	if err != nil {
		return unavailable()
	}
	defer db.Close()
	if _, err = New(db, keyPath); err != nil {
		return unavailable()
	}
	if validateModules(ctx, db, keyPath) != nil {
		return unavailable()
	}
	if db.BackupOffline(ctx, destination) != nil {
		return unavailable()
	}
	return nil
}
func BackupKeyOffline(databasePath, keyPath, destination string) error {
	lock, err := storage.AcquireLock(databasePath)
	if err != nil {
		return unavailable()
	}
	defer lock.Close()
	if _, err = readKey(keyPath); err != nil {
		return unavailable()
	}
	if storage.CopyPrivateFile(keyPath, destination) != nil {
		return unavailable()
	}
	return nil
}

// RestoreOffline restores into an empty target while holding its instance lock,
// validates the complete pair before readiness, and never clears target files.
// Source files must be an offline checkpointed backup and its matching key.
func RestoreOffline(ctx context.Context, backupPath, backupKeyPath, databasePath, keyPath string) error {
	if !distinctKeyPath(databasePath, keyPath) || backupPath == databasePath || backupKeyPath == keyPath {
		return invalid()
	}
	lock, err := storage.AcquireLock(databasePath)
	if err != nil {
		return unavailable()
	}
	defer lock.Close()
	for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".initialized", legacyReceiptSuffix} {
		exists, err := storage.Exists(databasePath + suffix)
		if err != nil || exists {
			return unavailable()
		}
	}
	for _, path := range []string{keyPath, keyPath + legacyStagedKeySuffix} {
		exists, err := storage.Exists(path)
		if err != nil || exists {
			return unavailable()
		}
	}
	// Verify the source pair first. No target data is written on a wrong key.
	source, err := storage.Open(backupPath)
	if err != nil {
		return unavailable()
	}
	defer source.Close()
	if _, err = New(source, backupKeyPath); err != nil {
		return unavailable()
	}
	if validateModules(ctx, source, backupKeyPath) != nil {
		return unavailable()
	}
	if storage.CopyPrivateFile(backupKeyPath, keyPath) != nil || source.BackupOffline(ctx, databasePath) != nil {
		return unavailable()
	}
	db, err := storage.OpenLocked(databasePath, lock, false)
	if err != nil {
		return unavailable()
	}
	defer db.Close()
	if _, err = New(db, keyPath); err != nil {
		return unavailable()
	}
	if db.Validate(ctx) != nil || validateModules(ctx, db, keyPath) != nil {
		return unavailable()
	}
	if db.DatabaseID() != source.DatabaseID() {
		return unavailable()
	}
	return writeMarker(databasePath, db.DatabaseID())
}
