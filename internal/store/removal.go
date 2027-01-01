package store

// The operations of removal.md: block, plan, start, cancel and look up.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	minLiteral  = 6
	maxLiteral  = 16 << 10
	maxLiterals = 100
	maxMask     = 200
	keepFrom    = 20 // bytes: a fingerprint of a shorter text lets a writer guess it
	defaultMask = "***REMOVED***"

	blocksInPool = 3 // open blocks of an account without server_admin
	removalLocks = 5 // tries of a transaction of a removal
)

// RemovalLiteral is one text to remove wherever it stands.
type RemovalLiteral struct {
	Find    string  `json:"find"`
	Mask    *string `json:"mask,omitempty" jsonschema:"what stands there afterwards; default ***REMOVED***"`
	KeepOut *bool   `json:"keep_out,omitempty" jsonschema:"refuse the text in future; default from 20 bytes on"`
}

// RemovalFile is a content at one place, or every version of a path.
type RemovalFile struct {
	Path string `json:"path"`
	Rev  string `json:"rev,omitempty"`
}

// RemovalCreateInput is the input of removal_create.
type RemovalCreateInput struct {
	Repo       string           `json:"repo,omitempty"`
	From       *format.RowID    `json:"from,omitempty" jsonschema:"an open block whose request this one takes over"`
	Literals   []RemovalLiteral `json:"literals,omitempty"`
	Files      []RemovalFile    `json:"files,omitempty"`
	Changesets []format.ID      `json:"changesets,omitempty"`
	Tags       []string         `json:"tags,omitempty"`
	WholeRepo  bool             `json:"whole_repo,omitempty"`
	AllPools   bool             `json:"all_pools,omitempty"`
	Reason     string           `json:"reason,omitempty"`
}

// literal is a text of a request, as the row keeps it while the removal runs.
type removalText struct {
	Find    []byte `json:"find"`
	Mask    []byte `json:"mask"`
	KeepOut bool   `json:"keep_out"`
}

// restorePrint stands for a literal or a path in the file for a restore.
type restorePrint struct {
	Len  int    `json:"len"`
	Key  []byte `json:"key,omitempty"` // never written to the file
	Roll uint64 `json:"roll"`
	Mac  []byte `json:"mac"`
	Mask []byte `json:"mask,omitempty"`
}

func (p *restorePrint) print(key [32]byte) *Print {
	return &Print{Len: p.Len, Key: key, Roll: p.Roll, Mac: [32]byte(p.Mac)}
}

// request is removals.request.
type request struct {
	Literals []removalText  `json:"literals,omitempty"`
	Prints   []restorePrint `json:"prints,omitempty"` // of a restore, in place of literals
	Paths    [][]byte       `json:"paths,omitempty"`  // every version of these is erased
	Restored []restorePrint `json:"restored_paths,omitempty"`
	Erase    []format.ID    `json:"erase,omitempty"` // contents, changesets and tags that are replaced whole
	Took     []format.RowID `json:"took,omitempty"`  // the blocks that this one took over
	Again    bool           `json:"again,omitempty"` // runs again after a restore
	// Of a restore, for the warnings (removal_restore.go, tally).
	Lost      int `json:"lost,omitempty"`
	Elsewhere int `json:"elsewhere,omitempty"`
}

func parseRequest(b []byte) (*request, error) {
	r := &request{}
	if b == nil {
		return r, nil
	}
	return r, json.Unmarshal(b, r)
}

// needles gives what is looked for in bytes, the longer ones first.
func (r *request) needles() needles {
	var out needles
	for _, l := range r.Literals {
		out = append(out, needle{lit: l.Find, mask: l.Mask})
	}
	for _, p := range r.Prints {
		out = append(out, needle{print: p.print([32]byte(p.Key)), mask: p.Mask})
	}
	return out.sort()
}

func (r *request) erasesPath(path []byte) bool {
	if slices.ContainsFunc(r.Paths, func(p []byte) bool { return bytes.Equal(p, path) }) {
		return true
	}
	return slices.ContainsFunc(r.Restored, func(p restorePrint) bool {
		return p.Len == len(path) && p.print([32]byte(p.Key)).Find(path) == 0
	})
}

// removalRow is a row of removals.
type removalRow struct {
	id, caseID, pool      format.RowID
	repo                  *format.RowID
	state, phase          string
	position              []byte
	whole                 bool
	planID, request       []byte
	reason                string
	createdBy             format.RowID
	createdAt             int64
	startedAt, finishedAt sql.NullInt64
	lastError             sql.NullString
}

const removalColumns = `removal_id, case_id, pool_id, repo_id, state, phase, position, whole_repo, plan_id, request,
	reason, created_by, created_at, started_at, finished_at, last_error`

func scanRemoval(row interface{ Scan(...any) error }) (*removalRow, error) {
	var id, caseID, pool, repo, by []byte
	var whole int
	r := &removalRow{}
	err := row.Scan(&id, &caseID, &pool, &repo, &r.state, &r.phase, &r.position, &whole, &r.planID, &r.request,
		&r.reason, &by, &r.createdAt, &r.startedAt, &r.finishedAt, &r.lastError)
	if err != nil {
		return nil, err
	}
	r.id, r.caseID, r.pool, r.createdBy, r.whole = format.RowID(id), format.RowID(caseID), format.RowID(pool), format.RowID(by), whole != 0
	if repo != nil {
		x := format.RowID(repo)
		r.repo = &x
	}
	return r, nil
}

func noRemoval() error { return fmt.Errorf("%w: no such removal", access.ErrNotFound) }

func readRemoval(ctx context.Context, q querier, id format.RowID) (*removalRow, error) {
	r, err := scanRemoval(q.QueryRowContext(ctx, `SELECT `+removalColumns+` FROM removals WHERE removal_id=$1`, id[:]))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noRemoval()
	}
	return r, err
}

func (r *removalRow) open() bool { return r.state == "blocked" || r.state == "running" }

// removalTx runs a transaction that holds pools. On PostgreSQL it gives up a
// wait for a lock after 30 s and tries again.
func (s *Store) removalTx(ctx context.Context, f func(tx *sql.Tx) error) (err error) {
	for range removalLocks {
		err = s.update(ctx, func(tx *sql.Tx) error {
			if s.db.Postgres() {
				if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '30s'`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = 0`); err != nil {
					return err
				}
			}
			return f(tx)
		})
		var state interface{ SQLState() string }
		if !errors.As(err, &state) || state.SQLState() != "55P03" {
			return err
		}
	}
	return fmt.Errorf("%w: the pool stays locked: %w", db.ErrUnavailable, err)
}

// holdPool takes the advisory lock of the pool, which has a queue, and then its
// row (removal.md, "Step 3: the block").
func (s *Store) holdPool(ctx context.Context, tx *sql.Tx, pool format.RowID) error {
	if !s.db.Postgres() {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(binary64(pool))); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `SELECT 1 FROM pools WHERE pool_id=$1 FOR UPDATE`, pool[:])
	return err
}

// lockRepos gives the repositories of a pool, locked in order of id.
func (s *Store) lockRepos(ctx context.Context, tx *sql.Tx, pool format.RowID, strength string) (out []format.RowID, err error) {
	stmt := `SELECT repo_id FROM repos WHERE pool_id=$1 ORDER BY repo_id`
	if s.db.Postgres() {
		stmt += " " + strength
	}
	err = each(ctx, tx, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			out = append(out, format.RowID(id))
		}
		return err
	}, stmt, pool[:])
	return out, err
}

// relatedPools gives the pool and all that were split from it, or it from them.
func relatedPools(ctx context.Context, q querier, pool format.RowID, all bool) (out []format.RowID, err error) {
	stmt := `WITH RECURSIVE up(id) AS (
			SELECT pool_id FROM pools WHERE pool_id=$1
			UNION SELECT p.split_from FROM pools p JOIN up ON p.pool_id=up.id WHERE p.split_from IS NOT NULL),
		tree(id) AS (
			SELECT id FROM up
			UNION SELECT p.pool_id FROM pools p JOIN tree ON p.split_from=tree.id)
		SELECT p.pool_id FROM tree JOIN pools p ON p.pool_id=tree.id ORDER BY p.pool_id`
	args := []any{pool[:]}
	if all {
		stmt, args = `SELECT pool_id FROM pools ORDER BY pool_id`, nil
	}
	err = each(ctx, q, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			out = append(out, format.RowID(id))
		}
		return err
	}, stmt, args...)
	return out, err
}

func (in *RemovalCreateInput) check() (*request, error) {
	bad := func(f string, a ...any) error { return fmt.Errorf("%w: "+f, append([]any{format.ErrInvalid}, a...)...) }
	if len(in.Literals) > maxLiterals || len(in.Files)+len(in.Changesets)+len(in.Tags) > 1000 {
		return nil, fmt.Errorf("%w: at most %d literals and 1,000 files, changesets and tags", format.ErrTooLarge, maxLiterals)
	}
	if !isText(in.Reason) || len(in.Reason) > format.MaxMessage {
		return nil, bad("the reason is not a text of at most 64 KiB")
	}
	req := &request{}
	for _, l := range in.Literals {
		if len(l.Find) < minLiteral || len(l.Find) > maxLiteral {
			return nil, bad("a literal has %d to %d bytes", minLiteral, maxLiteral)
		}
		mask, keep := defaultMask, len(l.Find) >= keepFrom
		if l.Mask != nil {
			mask = *l.Mask
		}
		if l.KeepOut != nil {
			keep = *l.KeepOut
		}
		if len(mask) > maxMask || strings.ContainsAny(mask, "\n\x00<>") || !isText(mask) {
			return nil, bad("a mask has at most %d bytes and no line end, NUL, < or >", maxMask)
		}
		req.Literals = append(req.Literals, removalText{[]byte(l.Find), []byte(mask), keep})
	}
	if err := checkTexts(req.Literals, in.Reason); err != nil {
		return nil, err
	}
	for _, f := range in.Files {
		if err := format.CheckPath([]byte(f.Path), format.ModeFile); err != nil {
			return nil, err
		}
		if f.Rev == "" {
			req.Paths = append(req.Paths, []byte(f.Path))
		}
	}
	return req, nil
}

// known is what a request names by id, resolved before the block.
type known struct {
	contents   []format.ID
	changesets []format.ID
	tags       []format.ID
}

func (s *Store) knownTargets(ctx context.Context, c *access.Caller, in *RemovalCreateInput) (k known, err error) {
	if len(in.Files) == 0 && len(in.Changesets) == 0 && len(in.Tags) == 0 {
		return k, nil
	}
	var repo repoRow
	if err := s.view(ctx, func(tx *sql.Tx) (err error) { repo, err = opened(ctx, tx, c, in.Repo); return }); err != nil {
		return k, err
	}
	for _, f := range in.Files {
		if f.Rev == "" {
			continue
		}
		r, err := s.Resolve(ctx, &repo.Repo, f.Rev)
		if err != nil {
			return k, err
		}
		e, err := s.Lookup(ctx, r, []byte(f.Path))
		if err != nil {
			return k, err
		}
		if e.Mode >= format.ModeSubmodule {
			return k, fmt.Errorf("%w: %s is not a file", format.ErrInvalid, f.Path)
		}
		k.contents = append(k.contents, e.ID)
	}
	if len(in.Changesets) > 0 {
		ok, err := s.Readable(ctx, repo.Access.ID, in.Changesets)
		if err != nil {
			return k, err
		}
		for i, id := range in.Changesets {
			if !ok[i] {
				return k, fmt.Errorf("%w: no such changeset %s", access.ErrNotFound, id)
			}
			k.changesets = append(k.changesets, id)
		}
	}
	for _, name := range in.Tags {
		if !strings.HasPrefix(name, "refs/") {
			name = "refs/tags/" + name
		}
		var tag []byte
		err := s.db.Read.QueryRowContext(ctx, `SELECT tag_id FROM refs WHERE repo_id=$1 AND name=$2 AND tag_id IS NOT NULL`,
			repo.Access.ID[:], name).Scan(&tag)
		if errors.Is(err, sql.ErrNoRows) || !isText(name) {
			return k, fmt.Errorf("%w: no such annotated tag", access.ErrNotFound)
		}
		if err != nil {
			return k, err
		}
		k.tags = append(k.tags, format.ID(tag))
	}
	return k, nil
}

// RemovalBlocked is one pool that removal_create has blocked.
type RemovalBlocked struct {
	RemovalID    format.RowID `json:"removal_id"`
	Repositories []string     `json:"repositories"`
}

// RemovalCreated is the answer of removal_create.
type RemovalCreated struct {
	RemovalID format.RowID     `json:"removal_id"`
	Blocked   []RemovalBlocked `json:"blocked"`
	Note      string           `json:"note,omitempty"`
}

func serverAdmin(ctx context.Context, tx *sql.Tx, c *access.Caller) (bool, error) {
	err := access.RequireServerAdmin(ctx, tx, c)
	if errors.Is(err, access.ErrDenied) {
		return false, nil
	}
	return err == nil, err
}

// RemovalCreate is the operation removal_create: when it returns, reads are
// blocked and git is closed.
func (s *Store) RemovalCreate(ctx context.Context, c *access.Caller, in RemovalCreateInput) (RemovalCreated, error) {
	var out RemovalCreated
	if c == nil || c.Anonymous {
		return out, fmt.Errorf("%w: sign in first", access.ErrDenied)
	}
	req, err := in.check()
	if err != nil {
		return out, err
	}
	if in.From == nil && len(in.Literals)+len(in.Files)+len(in.Changesets)+len(in.Tags) == 0 {
		return out, fmt.Errorf("%w: name a literal, a file, a changeset or a tag", format.ErrInvalid)
	}
	// The rows of a block that is taken over say which repository it is.
	if in.Repo == "" {
		if in.From == nil {
			return out, fmt.Errorf("%w: name a repository", format.ErrInvalid)
		}
		err := s.view(ctx, func(tx *sql.Tx) error {
			// Any repository of the removal; the rights are asked for below.
			repos, err := rowIDs(ctx, tx, `SELECT x.repo_id FROM removal_repos x JOIN repos r ON r.repo_id=x.repo_id
				WHERE x.removal_id=$1 AND r.mode NOT IN ('deleted','purging') ORDER BY x.repo_id LIMIT 1`, in.From[:])
			if err == nil && len(repos) == 0 {
				err = noRemoval()
			}
			if err == nil {
				in.Repo = repos[0].String()
			}
			return err
		})
		if err != nil {
			return out, err
		}
	}
	k, err := s.knownTargets(ctx, c, &in)
	if err != nil {
		return out, err
	}
	var wake []format.RowID
	caseID := newRowID()
	err = s.removalTx(ctx, func(tx *sql.Tx) error {
		out, wake = RemovalCreated{}, nil
		repo, err := opened(ctx, tx, c, in.Repo)
		if err != nil {
			return err
		}
		id := repo.Access.ID
		admin, err := serverAdmin(ctx, tx, c)
		if err != nil {
			return err
		}
		if !admin {
			if err := access.Require(ctx, tx, c, access.Ask{Right: "repo_admin"}, &repo.Access, repo.Name); err != nil {
				return err
			}
			if in.AllPools {
				return fmt.Errorf("%w: all_pools needs server_admin", access.ErrDenied)
			}
		}
		pools := []format.RowID{repo.Pool}
		if admin {
			if pools, err = relatedPools(ctx, tx, repo.Pool, in.AllPools); err != nil {
				return err
			}
		}
		whole := *req
		var from []*removalRow
		var fromKeep []removalTarget
		if in.From != nil {
			if from, err = takeOver(ctx, tx, c, *in.From, id, admin); err != nil {
				return err
			}
			whole = request{Erase: whole.Erase}
			for _, row := range from {
				old, err := parseRequest(row.request)
				if err != nil {
					return err
				}
				whole.Literals = append(whole.Literals, old.Literals...)
				whole.Paths = append(whole.Paths, old.Paths...)
				whole.Erase = append(whole.Erase, old.Erase...)
				whole.Took = append(append(whole.Took, row.id), old.Took...)
				keep, err := removalTargets(ctx, tx, row.id)
				if err != nil {
					return err
				}
				fromKeep = append(fromKeep, keep...)
				if admin && !slices.Contains(pools, row.pool) {
					pools = append(pools, row.pool)
				}
			}
			// What the call brings comes last: its mask wins for a literal that
			// the block has already.
			whole.Literals = distinctTexts(append(whole.Literals, req.Literals...))
			whole.Paths = append(whole.Paths, req.Paths...)
			if len(whole.Literals) > maxLiterals {
				return fmt.Errorf("%w: at most %d literals", format.ErrTooLarge, maxLiterals)
			}
			// A new mask must not bring back a text of the block.
			if err := checkTexts(whole.Literals, in.Reason); err != nil {
				return err
			}
		}
		slices.SortFunc(pools, func(a, b format.RowID) int { return bytes.Compare(a[:], b[:]) })
		for _, pool := range pools {
			if err := s.holdPool(ctx, tx, pool); err != nil {
				return err
			}
		}
		// Again, now that nobody else changes them.
		for _, row := range from {
			if now, err := readRemoval(ctx, tx, row.id); err != nil {
				return err
			} else if now.state != "blocked" {
				return fmt.Errorf("%w: the block %s is not open", access.ErrConflict, row.id)
			}
		}
		whole.Erase = append(append(append(whole.Erase, k.contents...), k.changesets...), k.tags...)
		named := fromKeep
		for _, x := range k.contents {
			named = append(named, removalTarget{kind: "content", id: x})
		}
		for _, x := range k.changesets {
			named = append(named, removalTarget{kind: "tail", id: x})
		}
		for _, x := range k.tags {
			named = append(named, removalTarget{kind: "tag", id: x})
		}

		// An open block of the same account on this repository: use from.
		open, err := rowIDs(ctx, tx, `SELECT r.removal_id FROM removals r JOIN removal_repos x ON x.removal_id=r.removal_id
			WHERE r.created_by=$1 AND r.state='blocked' AND x.repo_id=$2`, c.Principal[:], id[:])
		if err != nil {
			return err
		}
		for _, x := range open {
			if !slices.ContainsFunc(from, func(r *removalRow) bool { return r.id == x }) {
				return fmt.Errorf("%w: the block %s is open for this repository: use from", access.ErrConflict, x)
			}
		}
		// The block of a repo_admin that is taken over does not count.
		var except format.RowID
		if len(from) > 0 {
			except = from[0].id
		}
		var after int64
		if !admin {
			var inPool, today int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM removals WHERE created_by=$1 AND pool_id=$2
				AND state='blocked' AND removal_id<>$3`, c.Principal[:], repo.Pool[:], except[:]).Scan(&inPool); err != nil {
				return err
			}
			if inPool >= blocksInPool {
				return &LimitError{Limit: "open_blocks", Max: blocksInPool}
			}
			// A block works at once; only the scan of the fourth in a day waits.
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM removals WHERE created_by=$1 AND created_at>$2`,
				c.Principal[:], now()-day.Microseconds()).Scan(&today); err != nil {
				return err
			}
			if today >= blocksInPool {
				after = day.Microseconds()
			}
		}

		for _, pool := range pools {
			removal := newRowID()
			var repos []format.RowID
			var scope []byte
			if admin {
				if repos, err = s.lockRepos(ctx, tx, pool, "FOR NO KEY UPDATE"); err != nil {
					return err
				}
			} else {
				if s.db.Postgres() {
					if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR NO KEY UPDATE`, id[:]); err != nil {
						return err
					}
				}
				repos, scope = []format.RowID{id}, id[:]
			}
			wholeRepo := 0
			if in.WholeRepo || slices.ContainsFunc(from, func(r *removalRow) bool { return r.whole }) {
				wholeRepo = 1
			}
			stored, err := json.Marshal(&whole)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO removals
				(removal_id, case_id, pool_id, repo_id, state, phase, whole_repo, request, reason, created_by, created_at)
				VALUES ($1,$2,$3,$4,'blocked','scan',$5,$6,$7,$8,$9)`,
				removal[:], caseID[:], pool[:], scope, wholeRepo, stored, in.Reason, c.Principal[:], now()); err != nil {
				return err
			}
			if err := insertPrints(ctx, tx, removal, pool, scope, whole.Literals); err != nil {
				return err
			}
			// A named target blocks in every pool that has the object: a pool
			// that was split off holds a copy of it.
			for _, t := range named {
				has, err := poolHas(ctx, tx, pool, t)
				if err != nil {
					return err
				}
				if !has {
					continue
				}
				if err := insertTarget(ctx, tx, removal, pool, t.kind, t.id); err != nil {
					return err
				}
			}
			names, err := s.closeRepos(ctx, tx, &c.Principal, removal, repos)
			if err != nil {
				return err
			}
			if err := s.addRemovalJob(ctx, tx, "removal_scan", removal, after); err != nil {
				return err
			}
			wake = append(wake, repos...)
			out.Blocked = append(out.Blocked, RemovalBlocked{removal, names})
			if pool == repo.Pool {
				out.RemovalID = removal
			}
		}
		// Nothing opens in between: the new rows hold the repository.
		for _, r := range from {
			if err := s.cancel(ctx, tx, c, r); err != nil {
				return err
			}
		}
		if !admin {
			var others int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM repos WHERE pool_id=$1 AND repo_id<>$2 AND mode<>'purging'`,
				repo.Pool[:], id[:]).Scan(&others); err != nil {
				return err
			}
			if others > 0 {
				out.Note = "other repositories of the pool can still read it until a server_admin takes the block over"
			}
		}
		// The input without the texts and the reason (removal.md, "Operations").
		return access.Record(ctx, tx, c, id, "removal_create", map[string]any{"removal_id": out.RemovalID,
			"from": in.From, "whole_repo": in.WholeRepo, "all_pools": in.AllPools})
	})
	if err == nil {
		for _, repo := range wake {
			s.Wake(repo)
		}
	}
	return out, err
}

const day = 24 * time.Hour

// takeOver gives the rows that from stands for: the block of one repository, or,
// for a server_admin, every open row of the case.
func takeOver(ctx context.Context, tx *sql.Tx, c *access.Caller, from, repo format.RowID, admin bool) ([]*removalRow, error) {
	first, err := readRemoval(ctx, tx, from)
	if err != nil {
		return nil, err
	}
	if !admin {
		if first.repo == nil || *first.repo != repo {
			return nil, noRemoval()
		}
		// Who takes a block over can cancel it afterwards.
		if first.createdBy != c.Principal {
			return nil, fmt.Errorf("%w: only who made the block or a server_admin takes it over", access.ErrDenied)
		}
	}
	if first.state != "blocked" {
		return nil, fmt.Errorf("%w: the block %s is not open", access.ErrConflict, first.id)
	}
	rows := []*removalRow{first}
	if first.repo == nil {
		others, err := rowIDs(ctx, tx, `SELECT removal_id FROM removals WHERE case_id=$1 AND removal_id<>$2 AND state='blocked'`,
			first.caseID[:], first.id[:])
		if err != nil {
			return nil, err
		}
		for _, id := range others {
			r, err := readRemoval(ctx, tx, id)
			if err != nil {
				return nil, err
			}
			rows = append(rows, r)
		}
	}
	for _, r := range rows {
		held, err := removalRepos(ctx, tx, r.id)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(held, func(x removalRepo) bool { return x.repo == repo }) {
			return rows, nil
		}
	}
	return nil, noRemoval()
}

// poolHas says whether the pool has the object of a target. A path component is
// in no table by its hash.
func poolHas(ctx context.Context, tx *sql.Tx, pool format.RowID, t removalTarget) (bool, error) {
	var table, column string
	switch t.kind {
	case "content", "lfs":
		table, column = "contents", "content_id"
	case "tail":
		table, column = "changesets", "changeset_id"
	case "tag":
		table, column = "tags", "tag_id"
	default:
		return true, nil
	}
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE pool_id=$1 AND `+column+`=$2`, pool[:], t.id[:]).Scan(&n)
	return n > 0, err
}

// distinctTexts keeps the last of the literals with the same text.
func distinctTexts(in []removalText) (out []removalText) {
	at := map[string]int{}
	for _, l := range in {
		if i, ok := at[string(l.Find)]; ok {
			out[i] = l
			continue
		}
		at[string(l.Find)] = len(out)
		out = append(out, l)
	}
	return out
}

// checkTexts refuses a mask or a reason that holds one of the literals.
func checkTexts(literals []removalText, reason string) error {
	for _, l := range literals {
		if slices.ContainsFunc(literals, func(x removalText) bool { return bytes.Contains(x.Mask, l.Find) }) {
			return fmt.Errorf("%w: a mask holds one of the literals", format.ErrInvalid)
		}
		if strings.Contains(reason, string(l.Find)) {
			return fmt.Errorf("%w: the reason holds the text that is to be removed", format.ErrInvalid)
		}
	}
	return nil
}

func insertPrints(ctx context.Context, tx *sql.Tx, removal, pool format.RowID, scope []byte, literals []removalText) error {
	var key [32]byte
	var had []byte
	// All prints of a pool share one key.
	err := tx.QueryRowContext(ctx, `SELECT key FROM removal_prints WHERE pool_id=$1 LIMIT 1`, pool[:]).Scan(&had)
	switch {
	case err == nil:
		key = [32]byte(had)
	case errors.Is(err, sql.ErrNoRows):
		rand.Read(key[:])
	default:
		return err
	}
	for _, l := range literals {
		if !l.KeepOut {
			continue
		}
		p := NewPrint(l.Find, key)
		id := newRowID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO removal_prints
			(print_id, removal_id, pool_id, repo_id, key, length, roll, mac) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			id[:], removal[:], pool[:], scope, p.Key[:], p.Len, rollBytes(p.Roll), p.Mac[:]); err != nil {
			return err
		}
	}
	return nil
}

type removalTarget struct {
	kind        string
	id          format.ID
	replacement []byte
}

func removalTargets(ctx context.Context, q querier, removal format.RowID) (out []removalTarget, err error) {
	err = each(ctx, q, func(rows *sql.Rows) error {
		var t removalTarget
		var id []byte
		err := rows.Scan(&t.kind, &id, &t.replacement)
		if err == nil {
			t.id = format.ID(id)
			out = append(out, t)
		}
		return err
	}, `SELECT kind, target_id, replacement FROM removal_targets WHERE removal_id=$1 ORDER BY kind, target_id`, removal[:])
	return out, err
}

func insertTarget(ctx context.Context, tx *sql.Tx, removal, pool format.RowID, kind string, id format.ID) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO removal_targets (removal_id, kind, target_id, pool_id) VALUES ($1,$2,$3,$4)
		ON CONFLICT (removal_id, pool_id, kind, target_id) DO NOTHING`, removal[:], kind, id[:], pool[:])
	return err
}

// closeRepos sets the repositories to removing and gives their names. by is nil
// when the job closes one again.
func (s *Store) closeRepos(ctx context.Context, tx *sql.Tx, by *format.RowID, removal format.RowID, repos []format.RowID) ([]string, error) {
	var names []string
	for _, repo := range repos {
		r, err := findRepo(ctx, tx, repo.String())
		if err != nil {
			return nil, err
		}
		old := r.Mode
		var other string
		err = tx.QueryRowContext(ctx, `SELECT x.old_mode FROM removal_repos x JOIN removals m ON m.removal_id=x.removal_id
			WHERE x.repo_id=$1 AND x.state<>'open' AND m.state IN ('blocked','running') AND m.removal_id<>$2 LIMIT 1`,
			repo[:], removal[:]).Scan(&other)
		switch {
		case err == nil:
			if old == "removing" {
				old = other
			}
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO removal_repos (removal_id, repo_id, old_mode, state)
			VALUES ($1,$2,$3,'closed') ON CONFLICT (removal_id, repo_id)
			DO UPDATE SET old_mode=excluded.old_mode, state='closed'`, removal[:], repo[:], old); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repos SET mode='removing'
			WHERE repo_id=$1 AND mode NOT IN ('deleted','purging')`, repo[:]); err != nil {
			return nil, err
		}
		if err := s.removalEvent(ctx, tx, repo, by, removal, "started", false); err != nil {
			return nil, err
		}
		names = append(names, r.Name)
	}
	return names, nil
}

func (s *Store) removalEvent(ctx context.Context, tx *sql.Tx, repo format.RowID, by *format.RowID, removal format.RowID, state string, changed bool) error {
	_, err := s.AppendEvent(ctx, tx, repo, "removal", nil, by,
		map[string]any{"removal_id": removal.String(), "state": state, "git_ids_changed": changed})
	return err
}

// RemovalWork is the payload of the jobs removal_scan and removal_run.
type RemovalWork struct {
	Removal format.RowID `json:"removal_id"`
	Step    string       `json:"step,omitempty"` // of a job removal_repo
}

func (s *Store) addRemovalJob(ctx context.Context, tx *sql.Tx, kind string, removal format.RowID, after int64) error {
	return s.AddJob(ctx, tx, kind+" "+removal.String(), kind, format.RowID{}, RemovalWork{Removal: removal}, time.Duration(after)*time.Microsecond)
}

// cancel gives back the modes and forgets the block list.
func (s *Store) cancel(ctx context.Context, tx *sql.Tx, c *access.Caller, r *removalRow) error {
	if _, err := tx.ExecContext(ctx, `UPDATE removals SET state='cancelled', phase='', request=NULL, position=NULL,
		finished_at=$1 WHERE removal_id=$2`, now(), r.id[:]); err != nil {
		return err
	}
	repos, err := removalRepos(ctx, tx, r.id)
	if err != nil {
		return err
	}
	for _, x := range repos {
		if err := s.openRepo(ctx, tx, r.id, x.repo); err != nil {
			return err
		}
		if err := s.removalEvent(ctx, tx, x.repo, &c.Principal, r.id, "cancelled", false); err != nil {
			return err
		}
	}
	for _, table := range []string{"removal_targets", "removal_prints"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE removal_id=$1`, r.id[:]); err != nil {
			return err
		}
	}
	return nil
}

type removalRepo struct {
	repo       format.RowID
	old, state string
}

func removalRepos(ctx context.Context, q querier, removal format.RowID) (out []removalRepo, err error) {
	err = each(ctx, q, func(rows *sql.Rows) error {
		var x removalRepo
		var id []byte
		err := rows.Scan(&id, &x.old, &x.state)
		if err == nil {
			x.repo = format.RowID(id)
			out = append(out, x)
		}
		return err
	}, `SELECT repo_id, old_mode, state FROM removal_repos WHERE removal_id=$1 ORDER BY repo_id`, removal[:])
	return out, err
}

// openRepo ends the hold of one removal on a repository. The mode comes back
// when no other removal holds it.
func (s *Store) openRepo(ctx context.Context, tx *sql.Tx, removal, repo format.RowID) error {
	if _, err := tx.ExecContext(ctx, `UPDATE removal_repos SET state='open' WHERE removal_id=$1 AND repo_id=$2`,
		removal[:], repo[:]); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE repos SET mode=(SELECT old_mode FROM removal_repos WHERE removal_id=$1 AND repo_id=$2)
		WHERE repo_id=$2 AND mode='removing' AND NOT EXISTS (SELECT 1 FROM removal_repos x
		JOIN removals m ON m.removal_id=x.removal_id WHERE x.repo_id=$2 AND x.state<>'open' AND m.state IN ('blocked','running'))`,
		removal[:], repo[:])
	return err
}

// RemovalRef names a removal.
type RemovalRef struct {
	RemovalID format.RowID `json:"removal_id"`
}

// RemovalStartInput is the input of removal_start.
type RemovalStartInput struct {
	RemovalID format.RowID `json:"removal_id"`
	PlanID    format.ID    `json:"plan_id" jsonschema:"the plan_id of removal_get"`
}

// Removal is a removal without its request.
type Removal struct {
	RemovalID  format.RowID  `json:"removal_id"`
	CaseID     format.RowID  `json:"case_id"`
	Repo       *format.RowID `json:"repo_id,omitempty"` // a block of one repository
	State      string        `json:"state"`
	Phase      string        `json:"phase,omitempty"`
	WholeRepo  bool          `json:"whole_repo,omitempty"`
	PlanID     *format.ID    `json:"plan_id,omitempty"`
	Reason     string        `json:"reason,omitempty"`
	CreatedAt  int64         `json:"created_at"`
	StartedAt  int64         `json:"started_at,omitempty"`
	FinishedAt int64         `json:"finished_at,omitempty"`
	LastError  string        `json:"last_error,omitempty"`
}

func (r *removalRow) public() Removal {
	out := Removal{RemovalID: r.id, CaseID: r.caseID, Repo: r.repo, State: r.state, Phase: r.phase, WholeRepo: r.whole,
		Reason: r.reason, CreatedAt: r.createdAt, StartedAt: r.startedAt.Int64, FinishedAt: r.finishedAt.Int64, LastError: r.lastError.String}
	if r.planID != nil {
		id := format.ID(r.planID)
		out.PlanID = &id
	}
	return out
}

// shownTo leaves out what a server_admin or another administrator wrote, for
// one who has only a repository of it: a fork's administrator sees the removal,
// not why it was made.
func (r *removalRow) shownTo(c *access.Caller, all bool) Removal {
	out := r.public()
	if !all && r.createdBy != c.Principal {
		out.Reason, out.LastError = "", ""
	}
	return out
}

// sees says whether c may see the removal, and, when it is not as server_admin,
// which of its repositories c administers.
func (s *Store) sees(ctx context.Context, tx *sql.Tx, c *access.Caller, r *removalRow) (all bool, own []string, err error) {
	if c == nil || c.Anonymous {
		return false, nil, noRemoval()
	}
	if all, err = serverAdmin(ctx, tx, c); err != nil || all {
		return all, nil, err
	}
	repos, err := removalRepos(ctx, tx, r.id)
	if err != nil {
		return false, nil, err
	}
	for _, x := range repos {
		repo, err := findRepo(ctx, tx, x.repo.String())
		if errors.Is(err, access.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, nil, err
		}
		err = access.Require(ctx, tx, c, access.Ask{Right: "repo_admin"}, &repo.Access, repo.Name)
		switch {
		case err == nil:
			own = append(own, repo.Name)
		case !errors.Is(err, access.ErrDenied) && !errors.Is(err, access.ErrNotFound):
			return false, nil, err
		}
	}
	if len(own) == 0 {
		return false, nil, noRemoval()
	}
	return false, own, nil
}

// RemovalGetOutput is the answer of removal_get.
type RemovalGetOutput struct {
	Removal
	Plan *RemovalPlan `json:"plan,omitempty"`
}

// RemovalGet is the operation removal_get.
func (s *Store) RemovalGet(ctx context.Context, c *access.Caller, in RemovalRef) (out RemovalGetOutput, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		r, err := readRemoval(ctx, tx, in.RemovalID)
		if err != nil {
			return err
		}
		all, own, err := s.sees(ctx, tx, c, r)
		if err != nil {
			return err
		}
		if r.state == "blocked" || r.state == "running" {
			if err := s.noteWaiting(ctx, tx, r); err != nil {
				return err
			}
		}
		out = RemovalGetOutput{Removal: r.shownTo(c, all)}
		var p progress
		if r.position != nil {
			if err := json.Unmarshal(r.position, &p); err != nil {
				return err
			}
		}
		out.Plan = p.Plan
		if !all && out.Plan != nil {
			out.Plan = out.Plan.only(own)
		}
		return nil
	})
	return out, err
}

// RemovalListInput is the input of removal_list.
type RemovalListInput struct {
	Repo   string `json:"repo,omitempty"`
	Limit  int    `json:"limit,omitempty"` // default 100, at most 1,000
	Cursor string `json:"cursor,omitempty"`
}

// RemovalListOutput is the answer of removal_list.
type RemovalListOutput struct {
	Removals []Removal `json:"removals"`
	Cursor   string    `json:"cursor,omitempty"`
}

// RemovalList is the operation removal_list, the newest first.
func (s *Store) RemovalList(ctx context.Context, c *access.Caller, in RemovalListInput) (RemovalListOutput, error) {
	out := RemovalListOutput{Removals: []Removal{}}
	limit, at, err := page(in.Limit, in.Cursor)
	if err != nil {
		return out, err
	}
	if c == nil || c.Anonymous {
		return out, fmt.Errorf("%w: sign in first", access.ErrDenied)
	}
	err = s.view(ctx, func(tx *sql.Tx) error {
		out = RemovalListOutput{Removals: []Removal{}}
		var repo []byte
		if in.Repo != "" {
			r, err := opened(ctx, tx, c, in.Repo)
			if err != nil {
				return err
			}
			repo = r.Access.ID[:]
		}
		// shortcut: every row is read and asked for its right; page in SQL when
		// there are thousands of removals.
		var rows []*removalRow
		err := each(ctx, tx, func(x *sql.Rows) error {
			r, err := scanRemoval(x)
			if err == nil {
				rows = append(rows, r)
			}
			return err
		}, `SELECT `+removalColumns+` FROM removals ORDER BY created_at DESC, removal_id`)
		if err != nil {
			return err
		}
		skip := at != ""
		for _, r := range rows {
			if skip {
				skip = r.id.String() != at
				continue
			}
			if repo != nil {
				repos, err := removalRepos(ctx, tx, r.id)
				if err != nil {
					return err
				}
				if !slices.ContainsFunc(repos, func(x removalRepo) bool { return bytes.Equal(x.repo[:], repo) }) {
					continue
				}
			}
			all, _, err := s.sees(ctx, tx, c, r)
			if errors.Is(err, access.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if len(out.Removals) == limit {
				out.Cursor = nextPage(out.Removals[limit-1].RemovalID.String())
				return nil
			}
			out.Removals = append(out.Removals, r.shownTo(c, all))
		}
		return nil
	})
	return out, err
}

// RemovalCancel is the operation removal_cancel.
func (s *Store) RemovalCancel(ctx context.Context, c *access.Caller, in RemovalRef) (out Removal, err error) {
	var wake []removalRepo
	err = s.removalTx(ctx, func(tx *sql.Tx) error {
		r, err := readRemoval(ctx, tx, in.RemovalID)
		if err != nil {
			return err
		}
		all, _, err := s.sees(ctx, tx, c, r)
		if err != nil {
			return err
		}
		if !all && r.createdBy != c.Principal {
			return fmt.Errorf("%w: only who made the block or a server_admin cancels it", access.ErrDenied)
		}
		if err := s.holdPool(ctx, tx, r.pool); err != nil {
			return err
		}
		if r, err = readRemoval(ctx, tx, in.RemovalID); err != nil {
			return err
		}
		if r.state != "blocked" {
			return fmt.Errorf("%w: the removal is %s", access.ErrConflict, r.state)
		}
		if wake, err = removalRepos(ctx, tx, r.id); err != nil {
			return err
		}
		if err := s.cancel(ctx, tx, c, r); err != nil {
			return err
		}
		if err := access.Record(ctx, tx, c, format.RowID{}, "removal_cancel", in); err != nil {
			return err
		}
		r, err = readRemoval(ctx, tx, in.RemovalID)
		if err == nil {
			out = r.public()
		}
		return err
	})
	if err == nil {
		for _, x := range wake {
			s.Wake(x.repo)
		}
	}
	return out, err
}

// RemovalStart is the operation removal_start: the rewrite begins and there is
// no way back.
func (s *Store) RemovalStart(ctx context.Context, c *access.Caller, in RemovalStartInput) (out Removal, err error) {
	var wake []removalRepo
	err = s.removalTx(ctx, func(tx *sql.Tx) error {
		if c == nil || c.Anonymous {
			return noRemoval()
		}
		if err := access.RequireServerAdmin(ctx, tx, c); err != nil {
			return err
		}
		r, err := readRemoval(ctx, tx, in.RemovalID)
		if err != nil {
			return err
		}
		if err := s.holdPool(ctx, tx, r.pool); err != nil {
			return err
		}
		if r, err = readRemoval(ctx, tx, in.RemovalID); err != nil {
			return err
		}
		var running int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM removals WHERE pool_id=$1 AND state='running'`,
			r.pool[:]).Scan(&running); err != nil {
			return err
		}
		switch {
		case r.repo != nil:
			return fmt.Errorf("%w: a block of one repository: take it over with from", access.ErrConflict)
		case r.state != "blocked" || r.phase != "ready":
			return fmt.Errorf("%w: the removal is %s and in phase %s", access.ErrConflict, r.state, r.phase)
		case !bytes.Equal(r.planID, in.PlanID[:]):
			return fmt.Errorf("%w: the plan has changed: read it again", access.ErrConflict)
		case running > 0:
			return fmt.Errorf("%w: another removal of this pool runs", access.ErrConflict)
		}
		if wake, err = removalRepos(ctx, tx, r.id); err != nil {
			return err
		}
		if err := s.begin(ctx, tx, r, &c.Principal, wake); err != nil {
			return err
		}
		if err := access.Record(ctx, tx, c, format.RowID{}, "removal_start", in); err != nil {
			return err
		}
		if r, err = readRemoval(ctx, tx, in.RemovalID); err != nil {
			return err
		}
		out = r.public()
		return nil
	})
	if err == nil {
		for _, x := range wake {
			s.Wake(x.repo)
		}
	}
	return out, err
}

// begin starts the rewrite. The other host has the secret too and would send it
// again, so a follow ends here.
func (s *Store) begin(ctx context.Context, tx *sql.Tx, r *removalRow, by *format.RowID, repos []removalRepo) error {
	var started []byte
	if by != nil {
		started = by[:]
	}
	// A restore orders removals by started_at. The clock of this server may be
	// behind that of the server which started the one before.
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT max(started_at) FROM removals`).Scan(&last); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE removals SET state='running', phase='rewrite', started_by=$1, started_at=COALESCE(started_at,$2),
		last_error=NULL WHERE removal_id=$3`, started, max(now(), last.Int64+1), r.id[:]); err != nil {
		return err
	}
	for _, x := range repos {
		// A removal writes no ref_moves: the next mirror run has to compare every ref.
		if _, err := tx.ExecContext(ctx, `UPDATE follows SET pushed_move=0 WHERE repo_id=$1`, x.repo[:]); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE follows SET state='stopped', problem=$1 WHERE repo_id=$2 AND state<>'stopped'`,
			`{"reason":"removal"}`, x.repo[:])
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			// A follow that has ended holds no repository in the mode following,
			// also none that the scan has opened.
			if _, err := tx.ExecContext(ctx, `UPDATE repos SET mode='normal' WHERE repo_id=$1 AND mode='following'`,
				x.repo[:]); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE removal_repos SET old_mode='normal'
				WHERE repo_id=$1 AND old_mode='following'`, x.repo[:]); err != nil {
				return err
			}
		}
	}
	return s.addRemovalJob(ctx, tx, "removal_run", r.id, 0)
}

// planID names the targets and repositories of a plan.
func planID(targets []removalTarget, repos []removalRepo) format.ID {
	h := sha256.New()
	for _, t := range targets {
		h.Write([]byte(t.kind))
		h.Write(t.id[:])
	}
	for _, x := range repos {
		h.Write(x.repo[:])
	}
	return format.ID(h.Sum(nil))
}

// rowIDs reads a column of row ids.
func rowIDs(ctx context.Context, q querier, stmt string, args ...any) (out []format.RowID, err error) {
	err = each(ctx, q, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			out = append(out, format.RowID(id))
		}
		return err
	}, stmt, args...)
	return out, err
}
