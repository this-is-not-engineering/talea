package store

import (
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	taltest.StopPostgres()
	os.Exit(code)
}

var ctx = context.Background()

var ana = &access.Caller{Principal: format.RowID{1}, For: format.RowID{1}, TokenID: format.RowID{2}, Label: "test run"}

func eachStore(t *testing.T, f func(t *testing.T, s *Store)) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, err := db.Open(ctx, dsn)
		must(t, err)
		t.Cleanup(func() { d.Close() })
		s := New(d, t.TempDir())
		if bucketed {
			inBucket(t, s)
		}
		// The account that owns the repositories of the tests.
		exec(t, s, `INSERT INTO principals (principal_id, kind, name, display, created_at) VALUES ($1,'person','ana','',0)`, ana.Principal[:])
		f(t, s)
	})
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (s *Store) inTx(f func(tx *sql.Tx) error) error {
	return s.db.Retry(ctx, func() error { return s.db.Tx(ctx, f) })
}

func exec(t testing.TB, s *Store, stmt string, args ...any) {
	t.Helper()
	must(t, s.inTx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, stmt, args...)
		return err
	}))
}

func one[T any](t testing.TB, s *Store, stmt string, args ...any) (v T) {
	t.Helper()
	must(t, s.db.Read.QueryRowContext(ctx, stmt, args...).Scan(&v))
	return v
}

func newRepo(t testing.TB, s *Store, name string) (repo, pool format.RowID) {
	t.Helper()
	must(t, s.inTx(func(tx *sql.Tx) (err error) {
		if pool, err = InsertPool(ctx, tx); err != nil {
			return err
		}
		repo, err = InsertRepo(ctx, tx, RepoRow{Pool: pool, Owner: "ana", Name: name, Visibility: "private", DefaultBranch: "refs/heads/main"})
		return err
	}))
	return repo, pool
}

func forkOf(t testing.TB, s *Store, source format.RowID, name string) (fork format.RowID) {
	t.Helper()
	must(t, s.inTx(func(tx *sql.Tx) (err error) {
		fork, err = s.ForkRepo(ctx, tx, ana, source, RepoRow{Owner: "ana", Name: name})
		return err
	}))
	return fork
}

// The bytes of every content that a test stored, for the git side of a test.
var blobs sync.Map // format.ID -> []byte

func content(s *Store, repo format.RowID, data string) (*Content, error) {
	c, err := s.WriteContent(ctx, repo, strings.NewReader(data), int64(len(data)), MaxContent)
	if err == nil {
		blobs.Store(c.ID, []byte(data))
	}
	return c, err
}

func tail(t testing.TB, message string) []byte {
	t.Helper()
	who := format.Ident{Name: "ana", Email: "ana@tal.invalid", Time: 1_700_000_000}
	b, err := format.NewTail(who, who, message)
	must(t, err)
	return b
}

const gone = "\x00deleted"

// input writes the contents of files and names them as changes. gone deletes.
func input(t testing.TB, s *Store, repo format.RowID, message string, files map[string]string, parents ...format.ID) NewChangeset {
	t.Helper()
	in := NewChangeset{Repo: repo, Caller: ana, Via: "mcp", Parents: parents, Tail: tail(t, message)}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		change := format.Change{Path: []byte(path)}
		if data := files[path]; data != gone {
			c, err := content(s, repo, data)
			must(t, err)
			in.Contents = append(in.Contents, c)
			change.Mode, change.Blob = format.ModeFile, c.ID
		}
		in.Changes = append(in.Changes, change)
	}
	return in
}

func store(t testing.TB, s *Store, in NewChangeset) *Stored {
	t.Helper()
	out, err := s.StoreChangeset(ctx, in)
	must(t, err)
	out.Cleanup()
	return out
}

func commit(t testing.TB, s *Store, repo format.RowID, message string, files map[string]string, parents ...format.ID) format.ID {
	t.Helper()
	return store(t, s, input(t, s, repo, message, files, parents...)).ID
}

func place(t testing.TB, s *Store, id format.ID) position {
	t.Helper()
	var p position
	must(t, s.db.Read.QueryRowContext(ctx, `SELECT chain_id, depth FROM changesets WHERE changeset_id=$1`, id[:]).Scan(&p.chain, &p.depth))
	return p
}

func reachedRows(t testing.TB, s *Store, repo format.RowID) map[int64]int64 {
	t.Helper()
	out := map[int64]int64{}
	must(t, each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var p position
		err := rows.Scan(&p.chain, &p.depth)
		out[p.chain] = p.depth
		return err
	}, `SELECT chain_id, depth FROM reached WHERE repo_id=$1`, repo[:]))
	return out
}

var errMoved = errors.New("the ref moved")

// moveRef does what moveRefs will do with one ref: steps 5 to 7 of storage.md,
// with the row of the log. next nil deletes the ref. expect, if set, is the
// value that the ref must have.
func moveRef(s *Store, repo format.RowID, ref string, next, expect *format.ID) (raised, lowered []span, err error) {
	err = s.inTx(func(tx *sql.Tx) error {
		raised, lowered = nil, nil
		pool, err := poolOf(ctx, tx, repo)
		if err != nil {
			return err
		}
		if s.db.Postgres() {
			if err := s.db.LockPool(ctx, tx, pool); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR NO KEY UPDATE`, repo[:]); err != nil {
				return err
			}
		}
		var old []byte
		if err := tx.QueryRowContext(ctx, `SELECT changeset_id FROM refs WHERE repo_id=$1 AND name=$2`, repo[:], ref).Scan(&old); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if expect != nil && (old == nil || format.ID(old) != *expect) {
			return errMoved
		}
		var n int64
		if err := tx.QueryRowContext(ctx, `UPDATE repos SET move_no=move_no+1 WHERE repo_id=$1 RETURNING move_no`, repo[:]).Scan(&n); err != nil {
			return err
		}
		var new []byte
		if next != nil {
			new = next[:]
			_, err = tx.ExecContext(ctx, `INSERT INTO refs (repo_id, name, pool_id, changeset_id, move_no) VALUES ($1,$2,$3,$4,$5)
				ON CONFLICT (repo_id, name) DO UPDATE SET changeset_id=excluded.changeset_id, move_no=excluded.move_no`,
				repo[:], ref, pool[:], new, n)
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM refs WHERE repo_id=$1 AND name=$2`, repo[:], ref)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ref_moves (repo_id, move_no, ref, old_id, new_id, forced, principal_id, via, created_at)
			VALUES ($1,$2,$3,$4,$5,0,$6,'ref_set',$7)`, repo[:], n, ref, old, new, ana.Principal[:], now()); err != nil {
			return err
		}
		if old != nil && next != nil {
			if err := join(ctx, tx, pool, repo, format.ID(old), *next); err != nil {
				return err
			}
		}
		at := func(id []byte) ([]position, error) {
			var p position
			err := tx.QueryRowContext(ctx, `SELECT chain_id, depth FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, pool[:], id).Scan(&p.chain, &p.depth)
			return []position{p}, err
		}
		if new != nil {
			p, err := at(new)
			if err != nil {
				return err
			}
			if raised, err = s.advance(ctx, tx, pool, repo, p); err != nil {
				return err
			}
		}
		if old != nil {
			p, err := at(old)
			if err != nil {
				return err
			}
			lowered, err = s.release(ctx, tx, pool, repo, p)
			return err
		}
		return nil
	})
	return raised, lowered, err
}

func move(t testing.TB, s *Store, repo format.RowID, ref string, next format.ID) {
	t.Helper()
	_, _, err := moveRef(s, repo, ref, &next, nil)
	must(t, err)
}

// noFaults runs every rule.
func noFaults(t testing.TB, s *Store) {
	t.Helper()
	faults, err := s.CheckRows(ctx)
	must(t, err)
	var sum Summary
	must(t, s.erasedPlaces(ctx, &sum, func(f Fault) { faults = append(faults, f) }))
	if len(faults) > 0 {
		t.Fatalf("faults: %v", faults)
	}
}

func canRead(t testing.TB, s *Store, repo format.RowID, want []bool, ids ...format.ID) {
	t.Helper()
	got, err := s.Readable(ctx, repo, ids)
	must(t, err)
	if !slices.Equal(got, want) {
		t.Errorf("Readable = %v, want %v", got, want)
	}
}

// fileBytes reads a stored content back.
func fileBytes(t testing.TB, s *Store, id format.ID) (data []byte, name string, pool format.RowID) {
	t.Helper()
	var p []byte
	must(t, s.db.Read.QueryRowContext(ctx, `SELECT pool_id, file_name FROM contents WHERE content_id=$1`, id[:]).Scan(&p, &name))
	pool = format.RowID(p)
	f, err := os.Open(s.contentPath(&Content{pool: pool, name: name}))
	must(t, err)
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(name, ".gz") {
		r, err = gzip.NewReader(f)
		must(t, err)
	}
	data, err = io.ReadAll(r)
	must(t, err)
	return data, name, pool
}
