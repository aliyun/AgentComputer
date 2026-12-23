// Package secrets provides write-only metadata management and per-request
// decryption. It never logs values and never passes plaintext as SQL arguments.
package secrets

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/storage"
)

type SecretInfo = apitypes.SecretInfo
type Service struct {
	db    *storage.DB
	aead  cipher.AEAD
	ready atomic.Bool
}
type record struct {
	info              SecretInfo
	encryption        int64
	nonce, ciphertext []byte
}

// New cannot create a key or database. Known old schemas may migrate only with
// a previously provisioned valid key; missing initialized state fails closed.
func New(db *storage.DB, keyPath string) (*Service, error) {
	if db == nil || !db.IsReady() {
		return nil, unavailable()
	}
	key, err := readKey(keyPath)
	if err != nil {
		db.FailClosed()
		return nil, unavailable()
	}
	aead, err := newCipher(key)
	for i := range key {
		key[i] = 0
	}
	if err != nil {
		db.FailClosed()
		return nil, unavailable()
	}
	s := &Service{db: db, aead: aead}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if db.Migrate(ctx, []storage.Migration{migration(aead)}) != nil || s.validateState(ctx) != nil {
		db.FailClosed()
		return nil, unavailable()
	}
	records, err := s.snapshot(ctx, nil, true)
	if err != nil {
		db.FailClosed()
		return nil, unavailable()
	}
	// The read transaction is gone before any decrypt, including startup checks.
	for _, r := range records {
		if _, err = s.decrypt(r); err != nil {
			return nil, s.fail()
		}
	}
	s.ready.Store(true)
	return s, nil
}
func (s *Service) IsReady() bool { return s != nil && s.ready.Load() && s.db.IsReady() }
func (s *Service) fail() error   { s.ready.Store(false); s.db.FailClosed(); return unavailable() }
func (s *Service) require() error {
	if !s.IsReady() {
		return unavailable()
	}
	return nil
}

// Bounded projections do not materialize oversized fields from a corrupted DB.
const metadataColumns = `CASE WHEN length(CAST(id AS BLOB))=36 THEN id END,
 CASE WHEN length(CAST(name AS BLOB)) BETWEEN 1 AND 128 THEN name END,
 CASE WHEN length(CAST(description AS BLOB))<=1024 THEN description END,
 version,
 CASE WHEN length(CAST(created_at AS BLOB)) BETWEEN 20 AND 35 THEN created_at END,
 CASE WHEN length(CAST(updated_at AS BLOB)) BETWEEN 20 AND 35 THEN updated_at END`
const encryptedColumns = metadataColumns + `, encryption_version,
 CASE WHEN length(nonce)=12 THEN nonce END,
 CASE WHEN length(ciphertext) BETWEEN 17 AND 8208 THEN ciphertext END`

type scanner interface{ Scan(...any) error }

func scanInfo(row scanner) (SecretInfo, error) {
	var i SecretInfo
	if err := row.Scan(&i.ID, &i.Name, &i.Description, &i.Version, &i.CreatedAt, &i.UpdatedAt); err != nil {
		return i, err
	}
	if !validInfo(i) {
		return SecretInfo{}, unavailable()
	}
	i.ETag = etag(i)
	return i, nil
}
func scanRecord(row scanner) (record, error) {
	var r record
	i := &r.info
	if err := row.Scan(&i.ID, &i.Name, &i.Description, &i.Version, &i.CreatedAt, &i.UpdatedAt, &r.encryption, &r.nonce, &r.ciphertext); err != nil {
		return r, err
	}
	if !validInfo(*i) || r.encryption != 1 || len(r.nonce) != 12 || len(r.ciphertext) < 17 || len(r.ciphertext) > 8208 {
		return record{}, unavailable()
	}
	i.ETag = etag(*i)
	return r, nil
}
func validInfo(i SecretInfo) bool {
	if len(i.ID) != 36 || !strings.HasPrefix(i.ID, "sec_") || !validName(i.Name) || !validDescription(i.Description) || i.Version < 1 {
		return false
	}
	b, err := hex.DecodeString(i.ID[4:])
	if err != nil || len(b) != 16 || i.ID != strings.ToLower(i.ID) {
		return false
	}
	created, e1 := time.Parse(time.RFC3339Nano, i.CreatedAt)
	updated, e2 := time.Parse(time.RFC3339Nano, i.UpdatedAt)
	return e1 == nil && e2 == nil && len(i.CreatedAt) <= 35 && len(i.UpdatedAt) <= 35 && strings.HasSuffix(i.CreatedAt, "Z") && strings.HasSuffix(i.UpdatedAt, "Z") && !updated.Before(created)
}
func etag(i SecretInfo) string { return `"` + i.ID + ":" + strconv.FormatInt(i.Version, 10) + `"` }
func validIfMatch(value string) bool {
	if value == "" {
		return true
	}
	if len(value) < 2 || len(value) > 256 || value[0] != '"' || value[len(value)-1] != '"' {
		return false
	}
	for _, c := range value[1 : len(value)-1] {
		if c < 0x21 || c > 0x7e || c == '"' || c == ',' || c == '\\' {
			return false
		}
	}
	return true
}
func (s *Service) decrypt(r record) (string, error) {
	value, err := open(s.aead, r.nonce, r.ciphertext, aad(s.db.DatabaseID(), r.info.ID, r.info.Name, r.info.Version, false))
	if err != nil {
		return "", s.fail()
	}
	return value, nil
}

// Conversion/validation failures are corrupt data; ordinary SQL busy/I/O or
// context failures retain their transient classification in the storage layer.
func (s *Service) dataError(err error) error {
	var typed *Error
	if errors.As(err, &typed) && typed.Type == "secrets_unavailable" || strings.HasPrefix(err.Error(), "sql: Scan error") {
		return s.fail()
	}
	return err
}

func (s *Service) snapshot(ctx context.Context, names []string, all bool) ([]record, error) {
	result := make([]record, 0)
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		if all {
			rows, err := tx.QueryContext(ctx, "SELECT "+encryptedColumns+" FROM secrets ORDER BY name LIMIT ?", MaxRecords+1)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				r, err := scanRecord(rows)
				if err != nil {
					return err
				}
				result = append(result, r)
				if len(result) > MaxRecords {
					return unavailable()
				}
			}
			return rows.Err()
		}
		for _, name := range names {
			r, err := scanRecord(tx.QueryRowContext(ctx, "SELECT "+encryptedColumns+" FROM secrets WHERE name=?", name))
			if errors.Is(err, sql.ErrNoRows) {
				return problem("secret_not_found")
			}
			if err != nil {
				return err
			}
			result = append(result, r)
		}
		return nil
	})
	if err != nil {
		var typed *Error
		if errors.As(err, &typed) && typed.Type == "secrets_unavailable" {
			return nil, s.fail()
		}
		if !errors.As(err, &typed) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			// Scan conversion failures indicate corrupt owned data. Driver busy/I/O
			// errors are classified by storage; ordinary failures need not poison.
			if strings.HasPrefix(err.Error(), "sql: Scan error") {
				return nil, s.fail()
			}
		}
		return nil, safeStorage(err)
	}
	return result, nil
}
func (s *Service) Create(ctx context.Context, name, value, description string) (SecretInfo, error) {
	if !validName(name) || !validValue(value) || !validDescription(description) {
		return SecretInfo{}, invalid()
	}
	if err := s.require(); err != nil {
		return SecretInfo{}, err
	}
	var result SecretInfo
	err := s.db.Write(ctx, func(c *sql.Conn) error {
		var duplicate, count int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM secrets WHERE name=?", name).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate > 0 {
			return problem("secret_already_exists")
		}
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM secrets").Scan(&count); err != nil {
			return err
		}
		if count > MaxRecords {
			return s.fail()
		}
		if count == MaxRecords {
			return problem("secret_limit_exceeded")
		}
		random := make([]byte, 16)
		if _, err := rand.Read(random); err != nil {
			return unavailable()
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		result = SecretInfo{ID: "sec_" + hex.EncodeToString(random), Name: name, Description: description, Version: 1, CreatedAt: now, UpdatedAt: now}
		result.ETag = etag(result)
		nonce, encrypted, err := seal(s.aead, value, aad(s.db.DatabaseID(), result.ID, name, 1, false))
		if err != nil {
			return err
		}
		_, err = c.ExecContext(ctx, "INSERT INTO secrets(id,name,description,version,created_at,updated_at,encryption_version,nonce,ciphertext) VALUES(?,?,?,1,?,?,1,?,?)", result.ID, name, description, now, now, nonce, encrypted)
		return err
	})
	if err != nil {
		return SecretInfo{}, safeStorage(err)
	}
	return result, nil
}
func (s *Service) List(ctx context.Context) ([]SecretInfo, error) {
	if err := s.require(); err != nil {
		return nil, err
	}
	result := make([]SecretInfo, 0)
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT "+metadataColumns+" FROM secrets ORDER BY name LIMIT ?", MaxRecords+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			info, err := scanInfo(rows)
			if err != nil {
				return s.fail()
			}
			result = append(result, info)
			if len(result) > MaxRecords {
				return s.fail()
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, safeStorage(err)
	}
	return result, nil
}
func (s *Service) Get(ctx context.Context, name string) (SecretInfo, error) {
	if !validName(name) {
		return SecretInfo{}, invalid()
	}
	if err := s.require(); err != nil {
		return SecretInfo{}, err
	}
	var result SecretInfo
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = scanInfo(tx.QueryRowContext(ctx, "SELECT "+metadataColumns+" FROM secrets WHERE name=?", name))
		if errors.Is(err, sql.ErrNoRows) {
			return problem("secret_not_found")
		}
		if err != nil {
			return s.dataError(err)
		}
		return nil
	})
	if err != nil {
		return SecretInfo{}, safeStorage(err)
	}
	return result, nil
}
func (s *Service) Update(ctx context.Context, name string, value, description *string, ifMatch string) (SecretInfo, error) {
	if !validName(name) || !validIfMatch(ifMatch) || value == nil && description == nil || value != nil && !validValue(*value) || description != nil && !validDescription(*description) {
		return SecretInfo{}, invalid()
	}
	if err := s.require(); err != nil {
		return SecretInfo{}, err
	}
	var result SecretInfo
	err := s.db.Write(ctx, func(c *sql.Conn) error {
		r, err := scanRecord(c.QueryRowContext(ctx, "SELECT "+encryptedColumns+" FROM secrets WHERE name=?", name))
		if errors.Is(err, sql.ErrNoRows) {
			return problem("secret_not_found")
		}
		if err != nil {
			return s.dataError(err)
		}
		if ifMatch != "" && ifMatch != r.info.ETag {
			return problem("secret_version_conflict")
		}
		plain, err := s.decrypt(r)
		if err != nil {
			return err
		}
		if value != nil {
			plain = *value
		}
		if r.info.Version == math.MaxInt64 {
			return s.fail()
		}
		result = r.info
		result.Version++
		if description != nil {
			result.Description = *description
		}
		now := time.Now().UTC()
		previous, _ := time.Parse(time.RFC3339Nano, result.UpdatedAt)
		if !now.After(previous) {
			now = previous.Add(time.Nanosecond)
		}
		result.UpdatedAt = now.Format(time.RFC3339Nano)
		if !validInfo(result) {
			return s.fail()
		}
		result.ETag = etag(result)
		nonce, encrypted, err := seal(s.aead, plain, aad(s.db.DatabaseID(), result.ID, name, result.Version, false))
		if err != nil {
			return err
		}
		_, err = c.ExecContext(ctx, "UPDATE secrets SET description=?,version=?,updated_at=?,nonce=?,ciphertext=? WHERE id=?", result.Description, result.Version, result.UpdatedAt, nonce, encrypted, result.ID)
		return err
	})
	if err != nil {
		return SecretInfo{}, safeStorage(err)
	}
	return result, nil
}
func (s *Service) Delete(ctx context.Context, name, ifMatch string) error {
	if !validName(name) || !validIfMatch(ifMatch) {
		return invalid()
	}
	if err := s.require(); err != nil {
		return err
	}
	var deleted SecretInfo
	err := s.db.Write(ctx, func(c *sql.Conn) error {
		info, err := scanInfo(c.QueryRowContext(ctx, "SELECT "+metadataColumns+" FROM secrets WHERE name=?", name))
		if errors.Is(err, sql.ErrNoRows) {
			return problem("secret_not_found")
		}
		if err != nil {
			return s.dataError(err)
		}
		if ifMatch != "" && ifMatch != info.ETag {
			return problem("secret_version_conflict")
		}
		_, err = c.ExecContext(ctx, "DELETE FROM secrets WHERE id=?", info.ID)
		deleted = info
		return err
	})
	if err != nil {
		return safeStorage(err)
	}
	audit.Secret(ctx, deleted.ID, deleted.Version)
	return nil
}
