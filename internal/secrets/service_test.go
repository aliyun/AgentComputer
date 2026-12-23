package secrets

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/storage"
)

type fixture struct {
	db                    *storage.DB
	s                     *Service
	database, key, backup string
}

func paths(t *testing.T) (string, string, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"data", "keys", "backups"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(root, "data", "agentcomputer.db"), filepath.Join(root, "keys", "secrets.key"), filepath.Join(root, "backups", "backup.db")
}
func setup(t *testing.T) *fixture {
	t.Helper()
	database, key, backup := paths(t)
	if err := Initialize(database, key, false); err != nil {
		t.Fatal("initialize:", err)
	}
	db, err := storage.Open(database)
	if err != nil {
		t.Fatal("open:", err)
	}
	s, err := New(db, key)
	if err != nil {
		db.Close()
		t.Fatal("new:", err)
	}
	f := &fixture{db: db, s: s, database: database, key: key, backup: backup}
	t.Cleanup(func() { db.Close() })
	return f
}
func status(t *testing.T, err error, want int) {
	t.Helper()
	got, _, _ := SafeError(err)
	if err == nil || got != want {
		t.Fatalf("expected status %d; got %d (%v)", want, got, err)
	}
}
func ptr(s string) *string { return &s }
func mustCreate(t *testing.T, f *fixture, name, value string) SecretInfo {
	t.Helper()
	i, err := f.s.Create(context.Background(), name, value, "description")
	if err != nil {
		t.Fatal(err)
	}
	return i
}
func resolve(t *testing.T, s *Service, name string) string {
	t.Helper()
	o, err := s.Resolve(context.Background(), execopts.Options{Secrets: map[string]string{"KEY": name}}, execopts.Shell)
	if err != nil {
		t.Fatal(err)
	}
	return o.Env["KEY"]
}
func TestResolvedAndDeletedSnapshotAudit(t *testing.T) {
	f := setup(t)
	info := mustCreate(t, f, "audit-key", "TEST_ONLY_AUDIT_VALUE")
	var logs bytes.Buffer
	ctx, span := audit.Begin(context.Background(), audit.New(&logs), "http", "run_shell_cmd")
	_, err := f.s.Resolve(ctx, execopts.Options{Secrets: map[string]string{"FIRST": info.Name, "SECOND": info.Name}}, execopts.Shell)
	if err != nil {
		t.Fatal(err)
	}
	if err := span.Finish(); err != nil {
		t.Fatal(err)
	}
	var event audit.Event
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatal(err)
	}
	refs := event.Details["secret_refs"].([]any)
	ref := refs[0].(map[string]any)
	if len(refs) != 1 || ref["id"] != info.ID || ref["version"] != float64(info.Version) || event.Details["secret_ref_count"] != float64(2) {
		t.Fatal("resolved snapshot identity was not preserved")
	}
	logs.Reset()
	ctx, span = audit.Begin(context.Background(), audit.New(&logs), "http", "secret.delete")
	if err := f.s.Delete(ctx, info.Name, `"stale"`); err == nil {
		t.Fatal("stale delete succeeded")
	}
	if err := span.Finish(); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(logs.Bytes(), []byte("secret_id")) {
		t.Fatal("failed delete recorded a committed identity")
	}
	logs.Reset()
	ctx, span = audit.Begin(context.Background(), audit.New(&logs), "http", "secret.delete")
	if err := f.s.Delete(ctx, info.Name, info.ETag); err != nil {
		t.Fatal(err)
	}
	if err := span.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatal(err)
	}
	if event.Resource["secret_id"] != info.ID || event.Details["secret_version"] != float64(info.Version) {
		t.Fatal("deleted transaction identity was not preserved")
	}
	for _, private := range []string{"TEST_ONLY_AUDIT_VALUE", "audit-key", "description"} {
		if strings.Contains(logs.String(), private) {
			t.Fatal("audit copied private input")
		}
	}
}

func TestCRUDEncryptionETagAndABA(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	value := "TEST_ONLY_SECRET_$()_'\"=\nwith trailing newline\n"
	first := mustCreate(t, f, "z-key", value)
	mustCreate(t, f, "a-key", "other")
	items, err := f.s.List(ctx)
	if err != nil || len(items) != 2 || items[0].Name != "a-key" {
		t.Fatal("sorted list", err)
	}
	data, _ := json.Marshal(items)
	if bytes.Contains(data, []byte(value)) || bytes.Contains(data, []byte("ciphertext")) || bytes.Contains(data, []byte(`"value"`)) {
		t.Fatal("metadata leaked sensitive fields")
	}
	got, err := f.s.Get(ctx, first.Name)
	if err != nil || !reflect.DeepEqual(got, first) {
		t.Fatal("get metadata", err)
	}
	var beforeNonce []byte
	if err := f.db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT nonce FROM secrets WHERE name=?", first.Name).Scan(&beforeNonce)
	}); err != nil {
		t.Fatal(err)
	}
	second, err := f.s.Update(ctx, first.Name, nil, ptr("new description"), first.ETag)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.Version != 2 || second.ETag == first.ETag || second.CreatedAt != first.CreatedAt {
		t.Fatal("revision metadata")
	}
	if resolve(t, f.s, first.Name) != value {
		t.Fatal("description-only update changed value")
	}
	var afterNonce []byte
	f.db.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT nonce FROM secrets WHERE name=?", first.Name).Scan(&afterNonce)
	})
	if bytes.Equal(beforeNonce, afterNonce) {
		t.Fatal("nonce reused")
	}
	_, err = f.s.Update(ctx, first.Name, ptr("replacement"), nil, first.ETag)
	status(t, err, 412)
	status(t, f.s.Delete(ctx, first.Name, first.ETag), 412)
	third, err := f.s.Update(ctx, first.Name, ptr(value), nil, second.ETag)
	if err != nil || third.Version != 3 {
		t.Fatal("same value must revise", err)
	}
	assertNoPlaintext(t, f, value)
	if err := f.s.Delete(ctx, first.Name, third.ETag); err != nil {
		t.Fatal(err)
	}
	status(t, f.s.Delete(ctx, first.Name, ""), 404)
	rebuilt := mustCreate(t, f, first.Name, "replacement")
	if rebuilt.ID == first.ID {
		t.Fatal("stable ID reused after deletion")
	}
	_, err = f.s.Update(ctx, first.Name, ptr("bad"), nil, third.ETag)
	status(t, err, 412)
	status(t, f.s.Delete(ctx, first.Name, third.ETag), 412)
	if resolve(t, f.s, first.Name) != "replacement" {
		t.Fatal("ABA modified new record")
	}
	assertNoPlaintext(t, f, value)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(f.database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(db, f.key)
	if err != nil || resolve(t, s, first.Name) != "replacement" {
		t.Fatal("restart persistence", err)
	}
}
func assertNoPlaintext(t *testing.T, f *fixture, values ...string) {
	t.Helper()
	files := 0
	for _, root := range []string{filepath.Dir(f.database), filepath.Dir(f.backup)} {
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			if !entry.Type().IsRegular() {
				return errors.New("nonregular file in private persistence directory")
			}
			if err := storage.ValidateFile(path); err != nil {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, value := range values {
				if bytes.Contains(raw, []byte(value)) {
					return errors.New("plaintext in persistent state")
				}
			}
			files++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("encrypted persistence scan: %d regular files; %d test values; database and backup directories only", files, len(values))
}
func TestInputBoundariesAndSafeErrors(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for _, name := range []string{"", "A", "a b", " a", "a/", "a.", "a=", strings.Repeat("a", 129), "é"} {
		_, err := f.s.Create(ctx, name, "ok", "")
		status(t, err, 400)
	}
	for _, value := range []string{"", strings.Repeat("x", 8193), "nul\x00", string([]byte{255})} {
		_, err := f.s.Create(ctx, "invalid-value", value, "")
		status(t, err, 400)
	}
	_, err := f.s.Create(ctx, "description", "ok", strings.Repeat("é", 513))
	status(t, err, 400)
	_, err = f.s.Create(ctx, "utf-description", "ok", string([]byte{255}))
	status(t, err, 400)
	name := strings.Repeat("a", 128)
	info, err := f.s.Create(ctx, name, strings.Repeat("é", 4096), strings.Repeat("é", 512))
	if err != nil {
		t.Fatal("byte boundaries", err)
	}
	_, err = f.s.Update(ctx, name, nil, nil, "")
	status(t, err, 400)
	for _, match := range []string{"*", `W/"x"`, `"x", "y"`, "unquoted", `"x\y"`} {
		_, err := f.s.Update(ctx, name, nil, ptr("new"), match)
		status(t, err, 400)
	}
	_, err = f.s.Update(ctx, name, nil, ptr(""), `"different"`)
	status(t, err, 412)
	updated, err := f.s.Update(ctx, name, nil, ptr(""), info.ETag)
	if err != nil || updated.Description != "" {
		t.Fatal("clear description", err)
	}
	_, err = f.s.Create(ctx, name, "other", "")
	status(t, err, 409)
	unknown := errors.New("TEST_SECRET_PATH_AND_VALUE")
	statusCode, typ, message := SafeError(unknown)
	if statusCode != 500 || typ != "internal_error" || strings.Contains(message, "TEST_") {
		t.Fatal("unsafe unknown error")
	}
	forged := &Error{Status: 400, Type: "invalid_argument", Message: "TEST_SECRET_PATH_AND_VALUE"}
	if strings.Contains(forged.Error(), "TEST_") {
		t.Fatal("unsafe typed error")
	}
}
func TestConcurrentCreateAndConditionalUpdate(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	errorsCh := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := f.s.Create(ctx, "same", "test", ""); errorsCh <- err }()
	}
	wg.Wait()
	close(errorsCh)
	success := 0
	for err := range errorsCh {
		if err == nil {
			success++
		} else {
			status(t, err, 409)
		}
	}
	if success != 1 {
		t.Fatal("duplicate create successes", success)
	}
	original, _ := f.s.Get(ctx, "same")
	errorsCh = make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.s.Update(ctx, "same", nil, ptr("changed"), original.ETag)
			errorsCh <- err
		}()
	}
	wg.Wait()
	close(errorsCh)
	success = 0
	for err := range errorsCh {
		if err == nil {
			success++
		} else {
			status(t, err, 412)
		}
	}
	if success != 1 {
		t.Fatal("conditional update successes", success)
	}
	final, _ := f.s.Get(ctx, "same")
	if final.Version != 2 {
		t.Fatal("failed transactions advanced revision")
	}
}
func TestTransactionalCapacityAndCorruptOverLimit(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for i := 0; i < MaxRecords-1; i++ {
		mustCreate(t, f, fmt.Sprintf("item-%04d", i), "test")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, err := f.s.Create(ctx, fmt.Sprintf("last-%02d", n), "test", "")
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	success := 0
	for err := range errs {
		if err == nil {
			success++
		} else {
			code, typ, _ := SafeError(err)
			if code != 409 || typ != "secret_limit_exceeded" {
				t.Fatal(err)
			}
		}
	}
	if success != 1 {
		t.Fatal("capacity race", success)
	}
	items, err := f.s.List(ctx)
	if err != nil || len(items) != 1000 {
		t.Fatal("full list", err)
	}
	if err := f.s.Delete(ctx, items[0].Name, items[0].ETag); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, f, "after-delete", "test")
	// A damaged/external writer bypassing business limits must not yield a
	// silently truncated successful list or startup.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := f.db.Write(ctx, func(c *sql.Conn) error {
		_, err := c.ExecContext(ctx, "INSERT INTO secrets VALUES(?,?,?,1,?,?,1,?,?)", "sec_"+strings.Repeat("0", 32), "over-limit", "", now, now, make([]byte, 12), make([]byte, 17))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.List(ctx)
	status(t, err, 503)
	if f.s.IsReady() {
		t.Fatal("over-limit corruption did not fail closed")
	}
}
func TestResolverLimitsIsolationAndSnapshot(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	mustCreate(t, f, "key", "before")
	options := execopts.Options{Env: map[string]string{"PLAIN": "ordinary"}, Secrets: map[string]string{"A": "key", "B": "key"}}
	resolved, err := f.s.Resolve(ctx, options, execopts.Shell)
	if err != nil || resolved.Env["A"] != "before" || resolved.Env["B"] != "before" || len(resolved.Secrets) != 0 {
		t.Fatal("resolution", err)
	}
	resolved.Env["PLAIN"] = "changed"
	if options.Env["PLAIN"] != "ordinary" || len(options.Secrets) != 2 {
		t.Fatal("caller map mutated")
	}
	cases := []execopts.Options{
		{Secrets: map[string]string{"A": "key", "B": "missing"}},
		{Env: map[string]string{"A": "ordinary"}, Secrets: map[string]string{"A": "key"}},
		{Secrets: map[string]string{"PWD": "key"}},
		{Secrets: map[string]string{"A": "BAD"}},
	}
	for i, o := range cases {
		out, err := f.s.Resolve(ctx, o, execopts.Shell)
		want := 400
		if i == 0 {
			want = 404
		}
		status(t, err, want)
		if out.Env != nil {
			t.Fatal("partial resolution escaped")
		}
	}
	for _, name := range []string{"TMPDIR", "GOCACHE", "GOTMPDIR"} {
		_, err = f.s.Resolve(ctx, execopts.Options{Secrets: map[string]string{name: "key"}}, execopts.Code)
		status(t, err, 400)
	}
	mustCreate(t, f, "large", strings.Repeat("x", 8192))
	refs := map[string]string{}
	for i := 0; i < 4; i++ {
		refs[fmt.Sprintf("KEY%d", i)] = "large"
	}
	_, err = f.s.Resolve(ctx, execopts.Options{Secrets: refs}, execopts.Shell)
	status(t, err, 400)
	refs = map[string]string{}
	for i := 0; i < 65; i++ {
		refs[fmt.Sprintf("KEY%d", i)] = "key"
	}
	_, err = f.s.Resolve(ctx, execopts.Options{Secrets: refs}, execopts.Shell)
	status(t, err, 400)
	// The copied snapshot remains usable after rotation/deletion, and does not
	// keep a read transaction alive or block a checkpoint.
	records, err := f.s.snapshot(ctx, []string{"key"}, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.s.Update(ctx, "key", ptr("after"), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if resolve(t, f.s, "key") != "after" {
		t.Fatal("new resolution used stale value")
	}
	if err = f.s.Delete(ctx, "key", ""); err != nil {
		t.Fatal(err)
	}
	if err = f.db.Checkpoint(ctx); err != nil {
		t.Fatal("snapshot retained transaction", err)
	}
	old, err := f.s.decrypt(records[0])
	if err != nil || old != "before" {
		t.Fatal("snapshot did not preserve version", err)
	}
	noSecrets, err := (*Service)(nil).Resolve(ctx, execopts.Options{Env: map[string]string{"X": "ordinary"}}, execopts.Shell)
	if err != nil || noSecrets.Env["X"] != "ordinary" {
		t.Fatal("empty reference compatibility", err)
	}
}
func TestTamperingAndMetadataProjection(t *testing.T) {
	for _, attack := range []string{"ciphertext", "version", "name", "id", "cross-record", "state"} {
		t.Run(attack, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			mustCreate(t, f, "first", "value-first")
			mustCreate(t, f, "second", "value-second")
			err := f.db.Write(ctx, func(c *sql.Conn) error {
				statement := ""
				switch attack {
				case "ciphertext":
					statement = "UPDATE secrets SET ciphertext=zeroblob(length(ciphertext)) WHERE name='first'"
				case "version":
					statement = "UPDATE secrets SET version=version+1 WHERE name='first'"
				case "name":
					statement = "UPDATE secrets SET name='renamed' WHERE name='first'"
				case "id":
					statement = "UPDATE secrets SET id='sec_00000000000000000000000000000000' WHERE name='first'"
				case "cross-record":
					statement = "UPDATE secrets SET nonce=(SELECT nonce FROM secrets WHERE name='second'),ciphertext=(SELECT ciphertext FROM secrets WHERE name='second') WHERE name='first'"
				case "state":
					statement = "DELETE FROM secrets_state"
				}
				_, err := c.ExecContext(ctx, statement)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if attack != "state" {
				// Discovery/get do not read/decrypt ciphertext, even when values are bad.
				if _, err = f.s.List(ctx); err != nil {
					t.Fatal("metadata read decrypted", err)
				}
				name := "first"
				if attack == "name" {
					name = "renamed"
				}
				_, err = f.s.Get(ctx, name)
				if err != nil {
					t.Fatal("metadata get decrypted", err)
				}
				_, err = f.s.Resolve(ctx, execopts.Options{Secrets: map[string]string{"KEY": name}}, execopts.Shell)
				status(t, err, 503)
				if f.s.IsReady() {
					t.Fatal("authentication failure did not disable service")
				}
			}
			f.db.Close()
			db, err := storage.Open(f.database)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			_, err = New(db, f.key)
			status(t, err, 503)
		})
	}
}
func TestWrongKeyDetectedWithEmptyDatabase(t *testing.T) {
	f := setup(t)
	f.db.Close()
	replacement := make([]byte, 32)
	rand.Read(replacement)
	if err := os.WriteFile(f.key, replacement, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(f.database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = New(db, f.key)
	status(t, err, 503)
	if db.IsReady() {
		t.Fatal("wrong key did not poison DB")
	}
}
