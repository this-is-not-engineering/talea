package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The rows of an import (import.md). The run is in gitcopy.

// Import is the row of the last import of a repository, without its secrets.
type Import struct {
	URL        string          `json:"url"` // "": an uploaded bundle
	State      string          `json:"state"`
	Progress   json.RawMessage `json:"progress"`
	Report     json.RawMessage `json:"report"`
	StartedAt  int64           `json:"started_at"`
	FinishedAt *int64          `json:"finished_at"`
}

// ImportCredential is what git sends to the source.
type ImportCredential struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// ImportStartInput is the input of import_start.
type ImportStartInput struct {
	Repo       string            `json:"repo"`
	URL        string            `json:"url"`
	Credential *ImportCredential `json:"credential,omitempty"`
}

// ImportInput is the input of import_get and import_stop.
type ImportInput struct {
	Repo string `json:"repo"`
}

// ImportRun is what the job of an import reads from its row.
type ImportRun struct {
	Repo      format.RowID
	Principal format.RowID
	Token     format.RowID
	URL       string
	State     string
	StartedAt int64
	sealed    []byte
}

// ImportJobKey is the key of the job of a repository.
func ImportJobKey(repo format.RowID) string { return "import/" + repo.String() }

// CheckImportURL takes https://host[:port]/path without a user, a query or a
// fragment.
func CheckImportURL(raw string) error {
	bad := func() error {
		return fmt.Errorf("%w: url is https://host[:port]/path, without a user, password, query or fragment", format.ErrInvalid)
	}
	if len(raw) > 2048 || strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return bad()
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(raw, "https://") || u.User != nil || u.Hostname() == "" ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || !strings.HasPrefix(u.Path, "/") {
		return bad()
	}
	return nil
}

// The credential is bound to the repository and the address: a copied row opens
// nowhere else (events.md).
func credentialCipher(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("credential_key: %w", err)
	}
	return cipher.NewGCM(block)
}

func sealCredential(key []byte, repo format.RowID, url string, c ImportCredential) ([]byte, error) {
	aead, err := credentialCipher(key)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	return aead.Seal(nonce, nonce, plain, append(repo[:], url...)), nil
}

// Credential opens the credential of the run; nil: it has none.
func (r *ImportRun) Credential(key []byte) (*ImportCredential, error) {
	if r.sealed == nil {
		return nil, nil
	}
	aead, err := credentialCipher(key)
	if err != nil {
		return nil, err
	}
	n := aead.NonceSize()
	if len(r.sealed) < n {
		return nil, fmt.Errorf("the credential cannot be opened")
	}
	plain, err := aead.Open(nil, r.sealed[:n], r.sealed[n:], append(r.Repo[:], r.URL...))
	if err != nil {
		return nil, fmt.Errorf("the credential cannot be opened: %w", err)
	}
	var c ImportCredential
	return &c, json.Unmarshal(plain, &c)
}

func readImport(ctx context.Context, q querier, repo format.RowID) (Import, error) {
	var i Import
	var progress, report sql.NullString
	var finished sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT url, state, progress, report, started_at, finished_at FROM imports WHERE repo_id=$1`,
		repo[:]).Scan(&i.URL, &i.State, &progress, &report, &i.StartedAt, &finished)
	if progress.Valid {
		i.Progress = json.RawMessage(progress.String)
	}
	if report.Valid {
		i.Report = json.RawMessage(report.String)
	}
	if finished.Valid {
		i.FinishedAt = &finished.Int64
	}
	return i, err
}

func (i Import) active() bool { return i.State == "waiting" || i.State == "running" }

// importRepo finds the repository and asks for the right import. With write it
// also asks for the mode that an import needs.
func importRepo(ctx context.Context, tx *sql.Tx, c *access.Caller, name string, write bool) (*Repo, error) {
	if c == nil || c.Anonymous {
		return nil, fmt.Errorf("%w: sign in first", access.ErrDenied)
	}
	repo, err := FindRepo(ctx, tx, name)
	if err != nil {
		return nil, err
	}
	if err := access.Require(ctx, tx, c, access.Ask{Right: "import"}, &repo.Access, repo.Name); err != nil {
		return nil, err
	}
	switch {
	case !write:
	case repo.Mode == "removing":
		return nil, fmt.Errorf("%w: a removal is running", db.ErrUnavailable)
	case repo.Mode != "normal":
		return nil, noMove(access.ErrDenied, map[string]any{"reason": repo.Mode}, "the repository is %s", repo.Mode)
	}
	return repo, nil
}

// goodCredential says whether a credential has something, and only text.
func goodCredential(c ImportCredential) bool {
	return c.User+c.Password != "" && isText(c.User) && isText(c.Password)
}

// ImportStart is import_start: it writes the row and the job, and opens no
// connection. key is credential_key.
func (s *Store) ImportStart(ctx context.Context, c *access.Caller, in ImportStartInput, key []byte) (Import, error) {
	if err := CheckImportURL(in.URL); err != nil {
		return Import{}, err
	}
	if in.Credential != nil && !goodCredential(*in.Credential) {
		return Import{}, fmt.Errorf("%w: credential is a user and a password", format.ErrInvalid)
	}
	return s.importStart(ctx, c, in.Repo, in.URL, in.Credential, key)
}

// ImportBundle writes the row and the job for a bundle file. The caller puts the
// file in its place first, and lets no second call run meanwhile.
func (s *Store) ImportBundle(ctx context.Context, c *access.Caller, repo string) (Import, error) {
	return s.importStart(ctx, c, repo, "", nil, nil)
}

func (s *Store) importStart(ctx context.Context, c *access.Caller, name, address string, cred *ImportCredential, key []byte) (Import, error) {
	var out Import
	err := s.update(ctx, func(tx *sql.Tx) error {
		repo, err := importRepo(ctx, tx, c, name, true)
		if err != nil {
			return err
		}
		id := repo.Access.ID
		// On PostgreSQL two starts would both find no row.
		if s.db.Postgres() {
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR NO KEY UPDATE`, id[:]); err != nil {
				return err
			}
		}
		last, err := readImport(ctx, tx, id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case last.active() && (last.URL != address || address == ""):
			// A second bundle cannot take the place of the one that is read.
			return fmt.Errorf("%w: another import of this repository runs: tal import --stop ends it", access.ErrConflict)
		case last.active():
			out = last
			return nil
		}
		var sealed []byte
		if cred != nil {
			if sealed, err = sealCredential(key, id, address, *cred); err != nil {
				return err
			}
		}
		// A later start than the last one, so that a worker of the last one can
		// tell them apart.
		started := max(now(), last.StartedAt+1)
		if _, err := tx.ExecContext(ctx, `INSERT INTO imports (repo_id, url, credential, principal_id, token_id, state, started_at)
			VALUES ($1,$2,$3,$4,$5,'waiting',$6)
			ON CONFLICT (repo_id) DO UPDATE SET url=excluded.url, credential=excluded.credential, principal_id=excluded.principal_id,
			token_id=excluded.token_id, state='waiting', progress=NULL, report=NULL, started_at=excluded.started_at, finished_at=NULL`,
			id[:], address, sealed, c.Principal[:], orNull(c.TokenID), started); err != nil {
			return err
		}
		// The job of a stopped import may still be there; the new one is new.
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE job_key=$1`, ImportJobKey(id)); err != nil {
			return err
		}
		if err := s.AddJob(ctx, tx, ImportJobKey(id), "import", id, struct{}{}, 0); err != nil {
			return err
		}
		out, err = readImport(ctx, tx, id)
		return err
	})
	if err != nil {
		return Import{}, err
	}
	return out, nil
}

// ImportGet is import_get.
func (s *Store) ImportGet(ctx context.Context, c *access.Caller, in ImportInput) (out Import, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		repo, err := importRepo(ctx, tx, c, in.Repo, false)
		if err != nil {
			return err
		}
		if out, err = readImport(ctx, tx, repo.Access.ID); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: this repository has no import", access.ErrNotFound)
		}
		return err
	})
	if err != nil {
		return Import{}, err
	}
	return out, nil
}

// ImportStop is import_stop. An import that has ended stays as it is.
func (s *Store) ImportStop(ctx context.Context, c *access.Caller, in ImportInput) (out Import, err error) {
	err = s.update(ctx, func(tx *sql.Tx) error {
		repo, err := importRepo(ctx, tx, c, in.Repo, false)
		if err != nil {
			return err
		}
		id := repo.Access.ID
		// The lock of moveRefs: a move of this import ends before, or sees the stop.
		if s.db.Postgres() {
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR NO KEY UPDATE`, id[:]); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE imports SET state='stopped', credential=NULL, progress=NULL, finished_at=$2
			WHERE repo_id=$1 AND state IN ('waiting','running')`, id[:], now()); err != nil {
			return err
		}
		if out, err = readImport(ctx, tx, id); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: this repository has no import", access.ErrNotFound)
		}
		return err
	})
	if err != nil {
		return Import{}, err
	}
	return out, nil
}

// ImportRun reads the row of a repository for its job. nil: there is none.
func (s *Store) ImportRun(ctx context.Context, repo format.RowID) (*ImportRun, error) {
	r := &ImportRun{Repo: repo}
	var principal, token []byte
	err := s.db.Read.QueryRowContext(ctx, `SELECT url, credential, principal_id, token_id, state, started_at FROM imports
		WHERE repo_id=$1`, repo[:]).Scan(&r.URL, &r.sealed, &principal, &token, &r.State, &r.StartedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.Principal = format.RowID(principal)
	if token != nil {
		r.Token = format.RowID(token)
	}
	return r, nil
}

// Why a worker may not write for its import any more.
var (
	ErrImportStopped = errors.New("the import was stopped, or its job has another worker")
	ErrImportMode    = errors.New("the repository cannot take an import now")
)

// ImportCheck says in the transaction of the caller whether the worker of job
// may still write: the row is that of its run, the job is its own, and the
// repository is normal on a home of this epoch. An error is ErrImportStopped,
// ErrImportMode with the mode, or that of the database.
func ImportCheck(ctx context.Context, tx *sql.Tx, j *Job, started, epoch int64) error {
	var state, mode string
	var at, home, attempts int64
	err := tx.QueryRowContext(ctx, `SELECT i.state, i.started_at, r.mode, h.epoch, j.attempts
		FROM imports i JOIN repos r ON r.repo_id=i.repo_id JOIN homes h ON h.repo_id=i.repo_id JOIN jobs j ON j.job_key=$2
		WHERE i.repo_id=$1`, j.Repo[:], j.Key).Scan(&state, &at, &mode, &home, &attempts)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrImportStopped
	case err != nil:
		return err
	case at != started || state != "waiting" && state != "running" || attempts != j.Attempts || home != epoch:
		return ErrImportStopped
	case mode != "normal":
		return fmt.Errorf("%w: %s", ErrImportMode, mode)
	}
	return nil
}

// ImportProgress sets the state running and what import_get shows meanwhile.
func (s *Store) ImportProgress(ctx context.Context, j *Job, started, epoch int64, phase string, done, total int64) error {
	progress := `{"phase":` + strconv.Quote(phase) + `,"done":` + strconv.FormatInt(done, 10) + `,"total":` + strconv.FormatInt(total, 10) + `}`
	return s.update(ctx, func(tx *sql.Tx) error {
		if err := ImportCheck(ctx, tx, j, started, epoch); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE imports SET state='running', progress=$2 WHERE repo_id=$1`, j.Repo[:], progress)
		return err
	})
}

// ImportEnd writes the report and the end state, deletes the credential and the
// job. A row that was stopped or started anew stays.
func (s *Store) ImportEnd(ctx context.Context, repo format.RowID, started int64, state string, report []byte) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE imports SET state=$3, report=$4, progress=NULL, credential=NULL, finished_at=$5
			WHERE repo_id=$1 AND started_at=$2 AND state IN ('waiting','running')`, repo[:], started, state, string(report), now())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM jobs WHERE job_key=$1`, ImportJobKey(repo))
		return err
	})
}

// HereRef is the newest move of one ref of a repository.
type HereRef struct {
	ID  *format.ID   // nil: the ref is deleted
	Git format.GitID // the object that git shows
	Via string
}

// MovedRefs gives the newest move of each ref that a repository ever had.
func (s *Store) MovedRefs(ctx context.Context, repo format.RowID) (map[string]HereRef, error) {
	pool, err := poolOf(ctx, s.db.Read, repo)
	if err != nil {
		return nil, err
	}
	out := map[string]HereRef{}
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var name, via string
		var id, tag, git []byte
		if err := rows.Scan(&name, &id, &tag, &via, &git); err != nil {
			return err
		}
		r := HereRef{Via: via}
		if tag != nil {
			id = tag
		}
		if id != nil {
			v := format.ID(id)
			r.ID = &v
		}
		if git != nil {
			r.Git = format.GitID(git)
		}
		out[name] = r
		return nil
	}, `SELECT m.ref, m.new_id, m.new_tag_id, m.via, COALESCE(g.git_id, c.git_id) FROM (
		  SELECT ref, new_id, new_tag_id, via, row_number() OVER (PARTITION BY ref ORDER BY move_no DESC) AS n
		  FROM ref_moves WHERE repo_id=$1) m
		LEFT JOIN changesets c ON c.pool_id=$2 AND c.changeset_id=m.new_id
		LEFT JOIN tags g ON g.pool_id=$2 AND g.tag_id=m.new_tag_id
		WHERE m.n=1`, repo[:], pool[:])
	return out, err
}

// GitObjects is GitObject for many ids. An id that the pool does not have is
// left out.
func (s *Store) GitObjects(ctx context.Context, pool format.RowID, ids []format.GitID) (map[format.GitID]GitFound, error) {
	out := make(map[format.GitID]GitFound, len(ids))
	for _, git := range slices.Compact(slices.Clone(ids)) {
		kind, id, err := s.GitObject(ctx, pool, git)
		if errors.Is(err, access.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[git] = GitFound{kind, id}
	}
	return out, nil
}

// GitFound is what a pool has under a git id.
type GitFound struct {
	Kind string // as GitObject gives it
	ID   format.ID
}

// Analyze brings the statistics of the database up to date, after an import.
func (s *Store) Analyze(ctx context.Context) error {
	_, err := s.db.Write.ExecContext(ctx, `ANALYZE`)
	return err
}
