package secrets

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentcomputer/internal/storage"
)

// InitializeOptions extends explicit installation without transferring ownership
// of the instance lock or exposing the master key. This is not an old-instance
// Settings import API; those imports must validate Secrets and use DB.Migrate.
type InitializeOptions struct {
	// AdditionalMigrations must be consecutive registered versions starting at 3.
	// On a fresh/empty DB they commit with v1 and v2 in InitializeSchema.
	AdditionalMigrations []storage.Migration
	// ValidateIncomplete is required to recover a nonempty DB without a marker.
	// It must recognize the same interrupted initial state (including the fixed
	// initial revision and absence of a served/activated baseline), not merely
	// accept a valid production schema. Owner confirmation is also required.
	ValidateIncomplete ModuleValidator
	// BeforeComplete runs after key/all-Secret validation, under the same lock,
	// only on a fresh install or explicitly confirmed incomplete recovery. It may
	// finish credential provisioning, but must reuse valid credentials and refuse
	// empty, corrupt or unsafe files. Errors retain all residue and omit marker.
	// It must not close/retain the DB, acquire another lock, or publish readiness.
	BeforeComplete func(context.Context, *storage.DB) error
	// ValidateComplete is pure, read-only validation of all installation
	// dependencies, including external credentials when applicable. It runs
	// before the marker and on repeated validation of an existing marker. It must
	// never create, repair or rotate credentials, even when they are missing.
	ValidateComplete ModuleValidator
}

// Initialize is an offline, explicit installation operation. recoverInitialization
// is owner confirmation that this is a never-served interrupted installation,
// NOT permission to recreate lost production data. Existing residue is retained
// and a complete key is reused. Partial keys and unknown states are refused.
// Its legacy Secrets-only behavior is unchanged.
func Initialize(databasePath, keyPath string, recoverInitialization bool) error {
	return initialize(databasePath, keyPath, recoverInitialization, nil)
}

// InitializeWithOptions holds one instance lock through schema creation,
// validation, BeforeComplete and the final marker. recoverInitialization is
// explicit owner confirmation of a never-served installation, not a deduction
// from a missing marker. An existing valid marker permits pure validation only:
// missing module versions are refused and BeforeComplete is never called.
func InitializeWithOptions(databasePath, keyPath string, recoverInitialization bool, options InitializeOptions) error {
	options.AdditionalMigrations = append([]storage.Migration(nil), options.AdditionalMigrations...)
	for i, m := range options.AdditionalMigrations {
		if m.Version != i+3 || m.Apply == nil {
			return invalid()
		}
	}
	return initialize(databasePath, keyPath, recoverInitialization, &options)
}

func initialize(databasePath, keyPath string, recoverInitialization bool, options *InitializeOptions) error {
	if !distinctKeyPath(databasePath, keyPath) {
		return invalid()
	}
	lock, err := storage.AcquireLock(databasePath)
	if err != nil {
		return unavailable()
	}
	defer lock.Close()
	dbExists, err := storage.Exists(databasePath)
	if err != nil {
		return unavailable()
	}
	keyExists, err := storage.Exists(keyPath)
	if err != nil {
		return unavailable()
	}
	markerExists, err := storage.Exists(databasePath + ".initialized")
	if err != nil {
		return unavailable()
	}
	if markerExists && (!dbExists || !keyExists) {
		return unavailable()
	}
	// Pre-Secrets migration residue is recoverable only via the legacy import.
	receiptExists, err := storage.Exists(databasePath + legacyReceiptSuffix)
	if err != nil || (receiptExists && !markerExists) {
		return unavailable()
	}
	if staged, err := storage.Exists(keyPath + legacyStagedKeySuffix); err != nil || staged {
		return unavailable()
	}
	if (dbExists || keyExists || markerExists) && !recoverInitialization {
		// Extended installation must not grant credential creation to an old
		// instance. The legacy pre-Secrets migration remains available separately.
		if options != nil {
			return unavailable()
		}
		// Explicitly support the sole recognized pre-Secrets shared schema. This
		// branch never treats an initialized Secret DB with a missing key as old.
		if !dbExists || keyExists || markerExists {
			return unavailable()
		}
		db, err := storage.OpenLocked(databasePath, lock, false)
		if err != nil {
			return unavailable()
		}
		defer db.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var version int
		if db.Read(ctx, func(tx *sql.Tx) error { var err error; version, err = storage.History(ctx, tx); return err }) != nil || version != 1 {
			return unavailable()
		}
		// History 1 must not have any partially created Secrets state.
		var tables int
		if db.Read(ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name IN ('secrets','secrets_state')").Scan(&tables)
		}) != nil || tables != 0 {
			return unavailable()
		}
		if createKey(keyPath) != nil {
			return unavailable()
		}
		s, err := New(db, keyPath)
		if err != nil || !s.IsReady() {
			return unavailable()
		}
		return writeMarker(databasePath, db.DatabaseID())
	}
	if recoverInitialization {
		// A missing/partial key is never guessed or replaced during recovery.
		if !keyExists {
			return unavailable()
		}
		if _, err = readKey(keyPath); err != nil {
			return unavailable()
		}
		// Extended completed-marker retries are validation, not recovery: do
		// not create diagnostic residue for an already completed installation.
		// Keep legacy Initialize's residue behavior unchanged.
		if (options == nil || !markerExists) && preserveResidue(databasePath, keyPath) != nil {
			return unavailable()
		}
	} else {
		// Sidecars without a DB are evidence of prior state, not a new install.
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			exists, err := storage.Exists(databasePath + suffix)
			if err != nil || exists {
				return unavailable()
			}
		}
		if createKey(keyPath) != nil {
			return unavailable()
		}
	}
	if !dbExists {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			exists, err := storage.Exists(databasePath + suffix)
			if err != nil || exists {
				return unavailable()
			}
		}
		if storage.CreatePrivateFile(databasePath, nil) != nil {
			return unavailable()
		}
	}
	db, err := storage.OpenLocked(databasePath, lock, true)
	if err != nil {
		return unavailable()
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var tables int
	if db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&tables)
	}) != nil {
		return unavailable()
	}
	if tables == 0 {
		if markerExists {
			return unavailable()
		}
		key, err := readKey(keyPath)
		if err != nil {
			return unavailable()
		}
		aead, err := newCipher(key)
		for i := range key {
			key[i] = 0
		}
		if err != nil {
			return unavailable()
		}
		migrations := []storage.Migration{migration(aead)}
		if options != nil {
			migrations = append(migrations, options.AdditionalMigrations...)
		}
		if db.InitializeSchema(ctx, migrations) != nil {
			return unavailable()
		}
	} else {
		if db.Validate(ctx) != nil {
			return unavailable()
		}
		if options != nil || receiptExists {
			// New can migrate v1; do not let a validation/recovery entry point
			// change a completed or unrecognized pre-Secrets installation.
			var version int
			if db.Read(ctx, func(tx *sql.Tx) error {
				var err error
				version, err = storage.History(ctx, tx)
				return err
			}) != nil || version < 2 {
				return unavailable()
			}
			if options != nil {
				for _, m := range options.AdditionalMigrations {
					if markerExists && m.Version > version {
						return unavailable()
					}
				}
			}
		}
	}
	s, err := New(db, keyPath)
	if err != nil || !s.IsReady() {
		return unavailable()
	}
	if markerExists {
		f, err := storage.OpenPrivateFile(databasePath + ".initialized")
		if err != nil {
			return unavailable()
		}
		marker, err := io.ReadAll(io.LimitReader(f, 33))
		f.Close()
		if err != nil || string(marker) != db.DatabaseID() {
			return unavailable()
		}
		if options != nil {
			if validateModules(ctx, db, keyPath) != nil || validateModule(ctx, db, keyPath, options.ValidateComplete) != nil {
				return unavailable()
			}
		}
		return nil
	}
	if options != nil {
		if validateModules(ctx, db, keyPath) != nil {
			return unavailable()
		}
		if tables != 0 {
			// Valid Secrets alone cannot identify an interrupted module bootstrap.
			// Only the module can recognize its never-served initial revision.
			if !recoverInitialization || options.ValidateIncomplete == nil || validateModule(ctx, db, keyPath, options.ValidateIncomplete) != nil {
				return unavailable()
			}
			if db.Migrate(ctx, options.AdditionalMigrations) != nil || validateModules(ctx, db, keyPath) != nil {
				return unavailable()
			}
		}
		if options.BeforeComplete != nil && options.BeforeComplete(ctx, db) != nil {
			return unavailable()
		}
		// Provisioning may have written module state; completion still requires
		// a valid shared DB, key, every Secret, and every present module.
		if db.Validate(ctx) != nil {
			return unavailable()
		}
		if s, err = New(db, keyPath); err != nil || !s.IsReady() {
			return unavailable()
		}
		if validateModules(ctx, db, keyPath) != nil || validateModule(ctx, db, keyPath, options.ValidateComplete) != nil {
			return unavailable()
		}
	}
	return writeMarker(databasePath, db.DatabaseID())
}

const legacyReceiptSuffix = ".pre-secrets-migration"
const legacyStagedKeySuffix = ".pre-secrets-key"
const legacyKeySize = 32

func distinctKeyPath(databasePath, keyPath string) bool {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".lock", ".initialized", legacyReceiptSuffix} {
		if path := databasePath + suffix; path == keyPath || path == keyPath+legacyStagedKeySuffix {
			return false
		}
	}
	return true
}

// MigratePreSecrets is for an explicitly authorized legacy import. The caller
// owns the offline DB (and its instance lock) until this operation returns.
func MigratePreSecrets(ctx context.Context, db *storage.DB, keyPath string, next storage.Migration) error {
	if next.Version != 3 || next.Apply == nil || !distinctKeyPath(db.Path(), keyPath) || db.Validate(ctx) != nil {
		return unavailable()
	}
	if exists, err := storage.Exists(db.Path() + ".initialized"); err != nil || exists {
		return unavailable()
	}
	if db.Read(ctx, func(tx *sql.Tx) error {
		version, err := storage.History(ctx, tx)
		if err != nil || version != 1 {
			return unavailable()
		}
		var count int
		if tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*' AND name NOT IN ('storage_meta','schema_migrations')`).Scan(&count) != nil || count != 0 {
			return unavailable()
		}
		return nil
	}) != nil {
		return unavailable()
	}
	if prepareLegacyKey(db, keyPath) != nil {
		return unavailable()
	}
	key, err := readKey(keyPath)
	if err != nil {
		return unavailable()
	}
	aead, err := newCipher(key)
	clear(key)
	if err != nil || db.Migrate(ctx, []storage.Migration{migration(aead), next}) != nil {
		return unavailable()
	}
	return CompleteLegacyMigration(ctx, db, keyPath)
}

func legacyKeyProof(db *storage.DB, keyPath string, key []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(strings.Join([]string{"agentcomputer.pre-secrets-migration.v1", db.DatabaseID(), db.Path(), keyPath}, "\x00")))
	return mac.Sum(nil)
}

// Re-sync a complete file found on retry: creation may have been interrupted
// after writing its bytes but before syncing the file or its directory.
func readDurableLegacyFile(path string, size int) ([]byte, error) {
	f, err := storage.OpenPrivateFile(path)
	if err != nil {
		return nil, unavailable()
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, int64(size)+1))
	if err != nil || len(body) != size || f.Sync() != nil || storage.SyncDirectory(filepath.Dir(path)) != nil {
		clear(body)
		return nil, unavailable()
	}
	return body, nil
}

func readStagedLegacyKey(db *storage.DB, keyPath string) ([]byte, error) {
	body, err := readDurableLegacyFile(keyPath+legacyStagedKeySuffix, legacyKeySize+sha256.Size)
	if err != nil {
		return nil, unavailable()
	}
	if !hmac.Equal(body[legacyKeySize:], legacyKeyProof(db, keyPath, body[:legacyKeySize])) {
		clear(body)
		return nil, unavailable()
	}
	return body, nil
}

func prepareLegacyKey(db *storage.DB, keyPath string) error {
	stagedPath, receiptPath := keyPath+legacyStagedKeySuffix, db.Path()+legacyReceiptSuffix
	staged, stageErr := storage.Exists(stagedPath)
	receipted, receiptErr := storage.Exists(receiptPath)
	installed, keyErr := storage.Exists(keyPath)
	if stageErr != nil || receiptErr != nil || keyErr != nil || (receipted && !staged) || (installed && !receipted) {
		return unavailable()
	}
	// Only the key directory ever contains key bytes. The durable DB-side
	// receipt pins that exact staged key and locator before publishing the key.
	// A partial file at any step is preserved and refused, never overwritten.
	if !staged {
		body := make([]byte, legacyKeySize+sha256.Size)
		defer clear(body)
		if _, err := rand.Read(body[:legacyKeySize]); err != nil {
			return unavailable()
		}
		copy(body[legacyKeySize:], legacyKeyProof(db, keyPath, body[:legacyKeySize]))
		if storage.CreatePrivateFile(stagedPath, body) != nil {
			return unavailable()
		}
	}
	body, err := readStagedLegacyKey(db, keyPath)
	if err != nil {
		return unavailable()
	}
	defer clear(body)
	key, proof := body[:legacyKeySize], body[legacyKeySize:]
	if receipted {
		receipt, err := readDurableLegacyFile(receiptPath, sha256.Size)
		if err != nil || !hmac.Equal(receipt, proof) {
			return unavailable()
		}
	} else if storage.CreatePrivateFile(receiptPath, proof) != nil {
		return unavailable()
	}
	if installed {
		current, err := readDurableLegacyFile(keyPath, legacyKeySize)
		defer clear(current)
		if err != nil || !hmac.Equal(current, key) {
			return unavailable()
		}
	} else if storage.CreatePrivateFile(keyPath, key) != nil {
		return unavailable()
	}
	return nil
}

// CompleteLegacyMigration publishes the initialization marker after a committed
// legacy import. A retry must be explicitly authorized and the caller must first
// verify the original import state and credentials under the same instance lock.
func CompleteLegacyMigration(ctx context.Context, db *storage.DB, keyPath string) error {
	if !distinctKeyPath(db.Path(), keyPath) || db.Validate(ctx) != nil {
		return unavailable()
	}
	if exists, err := storage.Exists(db.Path() + ".initialized"); err != nil || exists {
		return unavailable()
	}
	if db.Read(ctx, func(tx *sql.Tx) error {
		version, err := storage.History(ctx, tx)
		if err != nil || version < 3 {
			return unavailable()
		}
		return nil
	}) != nil {
		return unavailable()
	}
	stagedPath, receiptPath := keyPath+legacyStagedKeySuffix, db.Path()+legacyReceiptSuffix
	staged, stageErr := storage.Exists(stagedPath)
	receipted, receiptErr := storage.Exists(receiptPath)
	if stageErr != nil || receiptErr != nil || (staged && !receipted) {
		return unavailable()
	}
	if receipted {
		key, err := readDurableLegacyFile(keyPath, legacyKeySize)
		if err != nil {
			return unavailable()
		}
		defer clear(key)
		receipt, err := readDurableLegacyFile(receiptPath, sha256.Size)
		if err != nil || !hmac.Equal(receipt, legacyKeyProof(db, keyPath, key)) {
			return unavailable()
		}
		if staged {
			body, err := readStagedLegacyKey(db, keyPath)
			defer clear(body)
			if err != nil || !hmac.Equal(receipt, body[legacyKeySize:]) {
				return unavailable()
			}
		}
	}
	if _, err := New(db, keyPath); err != nil || validateModules(ctx, db, keyPath) != nil {
		return unavailable()
	}
	if staged && (os.Remove(stagedPath) != nil || storage.SyncDirectory(filepath.Dir(stagedPath)) != nil) {
		return unavailable()
	}
	// Keep the non-secret receipt; a retry after staged key cleanup uses it
	// together with the committed schema and the normal Secrets key check.
	return writeMarker(db.Path(), db.DatabaseID())
}

func createKey(path string) error {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return unavailable()
	}
	defer func() {
		for i := range key {
			key[i] = 0
		}
	}()
	if storage.CreatePrivateFile(path, key) != nil {
		return unavailable()
	}
	return nil
}
func writeMarker(path, id string) error {
	if storage.CreatePrivateFile(path+".initialized", []byte(id)) != nil {
		return unavailable()
	}
	return nil
}
func preserveResidue(databasePath, keyPath string) error {
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return unavailable()
	}
	suffix := ".initialization-residue-" + hex.EncodeToString(random)
	// These retained files are pre-recovery diagnostic residue, not a consistent
	// backup. The key remains beside its original in its separate private dir.
	if storage.CopyPrivateFile(keyPath, keyPath+suffix) != nil {
		return unavailable()
	}
	for _, extra := range []string{"", "-wal", "-shm", "-journal", ".initialized"} {
		exists, err := storage.Exists(databasePath + extra)
		if err != nil {
			return unavailable()
		}
		if exists && storage.CopyPrivateFile(databasePath+extra, databasePath+suffix+extra) != nil {
			return unavailable()
		}
	}
	return nil
}
