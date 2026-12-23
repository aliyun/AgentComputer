package secrets

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"strconv"

	"agentcomputer/internal/storage"
)

var stateSchema = `CREATE TABLE secrets_state (
 singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
 encryption_version INTEGER NOT NULL CHECK(encryption_version = 1),
 key_check_nonce BLOB NOT NULL CHECK(length(key_check_nonce) = 12),
 key_check_ciphertext BLOB NOT NULL CHECK(length(key_check_ciphertext) = ` + strconv.Itoa(keyCheckCiphertextLen) + `)
) STRICT`

const secretSchema = `CREATE TABLE secrets (
 id TEXT PRIMARY KEY NOT NULL CHECK(length(CAST(id AS BLOB)) = 36),
 name TEXT NOT NULL COLLATE BINARY UNIQUE CHECK(length(CAST(name AS BLOB)) BETWEEN 1 AND 128),
 description TEXT NOT NULL DEFAULT '' CHECK(length(CAST(description AS BLOB)) <= 1024),
 version INTEGER NOT NULL CHECK(version >= 1),
 created_at TEXT NOT NULL CHECK(length(CAST(created_at AS BLOB)) BETWEEN 20 AND 35),
 updated_at TEXT NOT NULL CHECK(length(CAST(updated_at AS BLOB)) BETWEEN 20 AND 35),
 encryption_version INTEGER NOT NULL CHECK(encryption_version = 1),
 nonce BLOB NOT NULL CHECK(length(nonce) = 12),
 ciphertext BLOB NOT NULL CHECK(length(ciphertext) BETWEEN 17 AND 8208)
) STRICT`

func init() { storage.RegisterVersion(2) }

func migration(aead cipher.AEAD) storage.Migration {
	return storage.Migration{Version: 2, Apply: func(ctx context.Context, c *sql.Conn, id string) error {
		for _, statement := range []string{stateSchema, secretSchema} {
			if _, err := c.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		nonce, encrypted, err := seal(aead, keyCheckText, aad(id, "", "", 0, true))
		if err != nil {
			return err
		}
		_, err = c.ExecContext(ctx, "INSERT INTO secrets_state(singleton,encryption_version,key_check_nonce,key_check_ciphertext) VALUES(1,1,?,?)", nonce, encrypted)
		return err
	}}
}
func (s *Service) validateState(ctx context.Context) error {
	var nonce, encrypted []byte
	err := s.db.Read(ctx, func(tx *sql.Tx) error {
		v, err := storage.History(ctx, tx)
		if err != nil || v < 2 {
			return unavailable()
		}
		if storage.ValidateTable(ctx, tx, "secrets_state", stateSchema) != nil || storage.ValidateTable(ctx, tx, "secrets", secretSchema) != nil {
			return unavailable()
		}
		var count int
		if tx.QueryRowContext(ctx, "SELECT count(*) FROM secrets_state").Scan(&count) != nil || count != 1 {
			return unavailable()
		}
		var enc int64
		if tx.QueryRowContext(ctx, `SELECT encryption_version,
   CASE WHEN length(key_check_nonce)=12 THEN key_check_nonce END,
   CASE WHEN length(key_check_ciphertext)=`+strconv.Itoa(keyCheckCiphertextLen)+` THEN key_check_ciphertext END
   FROM secrets_state WHERE singleton=1`).Scan(&enc, &nonce, &encrypted) != nil || enc != 1 || len(nonce) != 12 || len(encrypted) != keyCheckCiphertextLen {
			return unavailable()
		}
		return nil
	})
	if err != nil {
		return unavailable()
	}
	plain, err := open(s.aead, nonce, encrypted, aad(s.db.DatabaseID(), "", "", 0, true))
	if err != nil || plain != keyCheckText {
		return unavailable()
	}
	return nil
}
