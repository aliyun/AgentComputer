package secrets

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"agentcomputer/internal/execopts"
	"agentcomputer/internal/storage"
)

func TestDiskFullIsUnavailableNotQuotaAndNoUncommittedMetadata(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if err := f.db.Write(ctx, func(c *sql.Conn) error {
		var pages int
		if err := c.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
			return err
		}
		_, err := c.ExecContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", pages))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	info, err := f.s.Create(ctx, "disk-full", strings.Repeat("TEST_DISK_FULL_VALUE", 400), "")
	status(t, err, 503)
	if info.ID != "" {
		t.Fatal("failed write published metadata")
	}
	_, kind, message := SafeError(err)
	if kind != "secrets_unavailable" || strings.Contains(message, "TEST_DISK") {
		t.Fatal("unsafe disk full classification")
	}
	assertNoPlaintext(t, f, strings.Repeat("TEST_DISK_FULL_VALUE", 400))
	f.db.Close()
	db, err := storage.Open(f.database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(db, f.key)
	if err != nil {
		t.Fatal(err)
	}
	list, err := s.List(ctx)
	if err != nil || len(list) != 0 {
		t.Fatal("failed write survived recovery", err)
	}
}
func TestBusyAndCanceledServiceCallsRemainSafeAndRecoverable(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	mustCreate(t, f, "key", "TEST_BUSY_VALUE")
	external, err := sql.Open("sqlite", "file:"+f.database+"?mode=rw")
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
	deadline, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	info, err := f.s.Update(deadline, "key", ptr("replacement"), nil, "")
	status(t, err, 503)
	if info.ID != "" || time.Since(start) > time.Second || !f.s.IsReady() {
		t.Fatal("busy timeout permanently disabled or returned metadata")
	}
	c.ExecContext(ctx, "ROLLBACK")
	canceled, stop := context.WithCancel(ctx)
	stop()
	_, err = f.s.Get(canceled, "key")
	status(t, err, 503)
	if !f.s.IsReady() {
		t.Fatal("canceled metadata read permanently disabled service")
	}
	if resolve(t, f.s, "key") != "TEST_BUSY_VALUE" {
		t.Fatal("busy write changed value")
	}
}
func TestCorruptBoundsAndOwnedSchemaFailClosed(t *testing.T) {
	for _, attack := range []string{"oversized-description", "oversized-nonce", "oversized-ciphertext", "unknown-encryption", "invalid-utf8", "invalid-name", "invalid-time", "trigger", "missing-constraints"} {
		t.Run(attack, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			mustCreate(t, f, "key", "TEST_CORRUPTION_VALUE")
			if err := f.db.Write(ctx, func(c *sql.Conn) error {
				if _, err := c.ExecContext(ctx, "PRAGMA ignore_check_constraints=ON"); err != nil {
					return err
				}
				statement := ""
				switch attack {
				case "oversized-description":
					statement = "UPDATE secrets SET description=CAST(zeroblob(1048576) AS TEXT)"
				case "oversized-nonce":
					statement = "UPDATE secrets SET nonce=zeroblob(1048576)"
				case "oversized-ciphertext":
					statement = "UPDATE secrets SET ciphertext=zeroblob(1048576)"
				case "unknown-encryption":
					statement = "UPDATE secrets SET encryption_version=2"
				case "invalid-utf8":
					statement = "UPDATE secrets SET description=CAST(x'ff' AS TEXT)"
				case "invalid-name":
					statement = "UPDATE secrets SET name='BAD'"
				case "invalid-time":
					statement = "UPDATE secrets SET created_at='2026-01-01T00:00:00+01:00'"
				case "trigger":
					statement = "CREATE TRIGGER unexpected AFTER UPDATE ON secrets BEGIN SELECT 1; END"
				case "missing-constraints":
					statement = "ALTER TABLE secrets RENAME TO old_secrets; CREATE TABLE secrets AS SELECT * FROM old_secrets"
				}
				_, err := c.ExecContext(ctx, statement)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			f.db.Close()
			db, err := storage.Open(f.database)
			if err != nil {
				// quick_check may reject violated SQL CHECKs before the module
				// reaches its additional bounded projections and AEAD checks.
				if err != storage.ErrUnavailable {
					t.Fatal(err)
				}
				return
			}
			defer db.Close()
			_, err = New(db, f.key)
			status(t, err, 503)
			if db.IsReady() {
				t.Fatal("corrupt initialization remained ready")
			}
		})
	}
}
func TestDatabaseIdentityAADBinding(t *testing.T) {
	first := setup(t)
	mustCreate(t, first, "same", "TEST_SOURCE_VALUE")
	database, key, _ := paths(t)
	if storage.CopyPrivateFile(first.key, key) != nil {
		t.Fatal("copy test key")
	}
	if err := Initialize(database, key, true); err != nil {
		t.Fatal(err)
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
	if _, err = s.Create(context.Background(), "same", "TEST_TARGET_VALUE", ""); err != nil {
		t.Fatal(err)
	}
	snapshot, err := first.s.snapshot(context.Background(), []string{"same"}, false)
	if err != nil {
		t.Fatal(err)
	}
	r := snapshot[0]
	if err = db.Write(context.Background(), func(c *sql.Conn) error {
		_, err := c.ExecContext(context.Background(), "UPDATE secrets SET id=?,nonce=?,ciphertext=? WHERE name='same'", r.info.ID, r.nonce, r.ciphertext)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.Resolve(context.Background(), execopts.Options{Secrets: map[string]string{"KEY": "same"}}, execopts.Shell)
	status(t, err, 503)
}
func TestMissingKeyNormalNewDoesNotRecreate(t *testing.T) {
	f := setup(t)
	f.db.Close()
	if err := os.Remove(f.key); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(f.database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = New(db, f.key)
	status(t, err, 503)
	if _, err = os.Lstat(f.key); !os.IsNotExist(err) {
		t.Fatal("normal new recreated missing key")
	}
}
