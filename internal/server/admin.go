package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
)

// The commands that work directly on the files and the database. Whoever can
// read the configuration can run them; they need no token.

// Init is tal admin init: it creates the schema and the missing key files, and
// returns the first token of the person name. noSigningKey: the database knows a
// key that is not there, and none was made.
func Init(ctx context.Context, cfg *Config, name string) (token string, noSigningKey bool, err error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return "", false, err
	}
	if err := CheckOwner(cfg.DataDir); err != nil {
		return "", false, err
	}
	access.Host = cfg.Host()
	// A running server holds the lock, and it has run the migrations.
	lock, err := Lock(cfg.DataDir, 0)
	if err != nil && !errors.Is(err, errLocked) {
		return "", false, err
	}
	d, err := db.Open(ctx, cfg.DSN())
	if err != nil {
		return "", false, err
	}
	defer d.Close()
	if lock != nil {
		defer lock.Close()
		if err := d.Migrate(ctx); err != nil {
			return "", false, err
		}
	}
	var known int
	if err := d.Read.QueryRowContext(ctx, `SELECT count(*) FROM signing_keys`).Scan(&known); err != nil {
		return "", false, err
	}
	for _, key := range []string{signingKey, credentialKey, hostKey} {
		_, err := os.Stat(keyPath(cfg.DataDir, key))
		switch {
		case err == nil:
		case !errors.Is(err, fs.ErrNotExist):
			return "", false, err
		case key == signingKey && known > 0:
			noSigningKey = true
		default:
			if err := writeKey(cfg.DataDir, key); err != nil {
				return "", false, err
			}
		}
	}
	err = d.Retry(ctx, func() error {
		return d.Tx(ctx, func(tx *sql.Tx) (err error) {
			token, err = access.Init(ctx, tx, name, name)
			return err
		})
	})
	return token, noSigningKey, err
}

// KeyNew is tal admin key-new: a new signing_key file. The server that starts
// with it ends the old key one day later.
func KeyNew(cfg *Config) error {
	if err := CheckOwner(cfg.DataDir); err != nil {
		return err
	}
	return writeKey(cfg.DataDir, signingKey)
}

// KeyRevoke is tal admin key-revoke, for a stolen key: all commits that it
// signed stop verifying. key is the public key or its SHA256 fingerprint.
func KeyRevoke(ctx context.Context, cfg *Config, key string) error {
	d, err := db.Open(ctx, cfg.DSN())
	if err != nil {
		return err
	}
	defer d.Close()
	// The next start would write the key of the file back.
	current := ""
	if private, err := checkKeys(cfg.DataDir); err == nil {
		if current, err = publicLine(private); err != nil {
			return err
		}
	}
	return d.Retry(ctx, func() error {
		return d.Tx(ctx, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, `SELECT public_key FROM signing_keys`)
			if err != nil {
				return err
			}
			defer rows.Close()
			found := ""
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					return err
				}
				public, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
				if err != nil {
					return err
				}
				if strings.TrimSpace(key) == line || key == ssh.FingerprintSHA256(public) {
					found = line
				}
			}
			if err := rows.Err(); err != nil {
				return err
			}
			rows.Close()
			switch found {
			case "":
				return fmt.Errorf("the database knows no such key; GET /v1/signing_keys lists them")
			case current:
				return fmt.Errorf("this is the key in use: run tal admin key-new and restart the server first")
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM signing_keys WHERE public_key = $1`, found)
			return err
		})
	})
}
