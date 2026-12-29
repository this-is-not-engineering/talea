package server

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
)

// The public halves of the signing keys (access.md, "Signatures of the server").

// oldKeyLives is how long a key stays valid after the first server with a new
// one has started.
const oldKeyLives = 24 * time.Hour

func publicLine(key ed25519.PrivateKey) (string, error) {
	public, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public))), nil
}

// noteKey writes the row of the key that this server signs with, and gives the
// others an end.
func noteKey(ctx context.Context, d *db.DB, key ed25519.PrivateKey) error {
	line, err := publicLine(key)
	if err != nil {
		return err
	}
	return d.Retry(ctx, func() error {
		return d.Tx(ctx, func(tx *sql.Tx) error {
			now := time.Now()
			var until sql.NullInt64
			err := tx.QueryRowContext(ctx, `SELECT valid_until FROM signing_keys WHERE public_key = $1`, line).Scan(&until)
			switch {
			case err == nil && until.Valid && until.Int64 <= now.UnixMicro():
				return errors.New("the signing key in keys/ has ended: run tal admin key-new")
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE signing_keys SET valid_until = $1 WHERE valid_until IS NULL`,
				now.Add(oldKeyLives).UnixMicro()); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO signing_keys (public_key, valid_from) VALUES ($1,$2)`, line, now.UnixMicro())
			return err
		})
	})
}

// allowedSigners is the file for git's gpg.ssh.allowedSignersFile. A date
// without a zone is read as local time, so each side has a day of margin.
func allowedSigners(ctx context.Context, d *db.DB, host string) (string, error) {
	rows, err := d.Read.QueryContext(ctx, `SELECT public_key, valid_from, valid_until FROM signing_keys ORDER BY valid_from, public_key`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	day := func(t time.Time) string { return t.UTC().Format("20060102") }
	var b strings.Builder
	for rows.Next() {
		var key string
		var from int64
		var until sql.NullInt64
		if err := rows.Scan(&key, &from, &until); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, `tal@%s valid-after="%s",`, host, day(time.UnixMicro(from).Add(-24*time.Hour)))
		if until.Valid {
			// The date means its first moment.
			fmt.Fprintf(&b, `valid-before="%s",`, day(time.UnixMicro(until.Int64).Add(48*time.Hour)))
		}
		fmt.Fprintf(&b, "namespaces=\"git\" %s\n", key)
	}
	return b.String(), rows.Err()
}

// signingKeys is GET /v1/signing_keys, which needs no token. It counts as a call
// without one.
func signingKeys(d *db.DB, limiter *access.Limiter, host string, log *slog.Logger) http.HandlerFunc {
	return public(d, limiter, log, "signing_keys", "text/plain; charset=utf-8",
		func(ctx context.Context) (string, error) { return allowedSigners(ctx, d, host) })
}

// public answers a GET that needs no credential. It counts for the address.
func public(d *db.DB, limiter *access.Limiter, log *slog.Logger, name, contentType string,
	answer func(context.Context) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		from, _ := netip.ParseAddrPort(r.RemoteAddr)
		text, status := "", http.StatusOK
		err := func() error {
			tx, err := d.Read.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			budgets, err := access.Budgets(ctx, tx, &access.Caller{Anonymous: true}, "calls_per_minute", from.Addr())
			if err != nil {
				return err
			}
			tx.Rollback() // the next query takes its own connection
			if wait, ok := limiter.Take("calls_per_minute", budgets, 1); !ok {
				w.Header().Set("Retry-After", fmt.Sprint(int64(wait.Seconds())+1))
				status = http.StatusTooManyRequests
				return nil
			}
			text, err = answer(ctx)
			return err
		}()
		if err != nil {
			log.ErrorContext(ctx, name, "cause", err.Error())
			status = http.StatusServiceUnavailable
		}
		log.InfoContext(ctx, "request", "operation", name, "status", status, "address", from.Addr().String())
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(status)
		w.Write([]byte(text))
	}
}
