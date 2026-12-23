package secrets

import (
	"context"
	"database/sql"
	"strconv"
	"testing"

	"agentcomputer/internal/execopts"
)

func TestBatchResolutionUsesOneSnapshotDuringAtomicRotation(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	mustCreate(t, f, "first", "0")
	mustCreate(t, f, "second", "0")
	finished := make(chan error, 1)
	go func() {
		for n := 1; n <= 120; n++ {
			err := f.db.Write(ctx, func(c *sql.Conn) error {
				for _, name := range []string{"first", "second"} {
					r, err := scanRecord(c.QueryRowContext(ctx, "SELECT "+encryptedColumns+" FROM secrets WHERE name=?", name))
					if err != nil {
						return err
					}
					nonce, encrypted, err := seal(f.s.aead, strconv.Itoa(n), aad(f.db.DatabaseID(), r.info.ID, name, r.info.Version+1, false))
					if err != nil {
						return err
					}
					if _, err = c.ExecContext(ctx, "UPDATE secrets SET version=version+1,nonce=?,ciphertext=? WHERE name=?", nonce, encrypted, name); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	for n := 0; n < 150; n++ {
		options, err := f.s.Resolve(ctx, execopts.Options{Secrets: map[string]string{"A": "first", "B": "second", "ALIAS": "first"}}, execopts.Shell)
		if err != nil {
			t.Fatal(err)
		}
		if options.Env["A"] != options.Env["B"] || options.Env["A"] != options.Env["ALIAS"] {
			t.Fatal("mixed-version resolution snapshot")
		}
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func TestWALReadSnapshotDoesNotBlockWriter(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	mustCreate(t, f, "key", "before")
	started := make(chan struct{})
	continueRead := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- f.db.Read(ctx, func(tx *sql.Tx) error {
			var first, second int64
			if err := tx.QueryRowContext(ctx, "SELECT version FROM secrets WHERE name='key'").Scan(&first); err != nil {
				return err
			}
			close(started)
			<-continueRead
			if err := tx.QueryRowContext(ctx, "SELECT version FROM secrets WHERE name='key'").Scan(&second); err != nil {
				return err
			}
			if first != second {
				return unavailable()
			}
			return nil
		})
	}()
	<-started
	_, err := f.s.Update(ctx, "key", ptr("after"), nil, "")
	close(continueRead)
	if err != nil {
		t.Fatal("WAL reader blocked writer", err)
	}
	if err := <-finished; err != nil {
		t.Fatal("snapshot changed during commit", err)
	}
}
