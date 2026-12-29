package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const raceFor = 6 * time.Second

// forceMove is what moveRefs will do with a forced move: the lock on the pool,
// the check that the value is there, and step 8 of storage.md, which keeps what
// the ref dropped as drafts.
func forceMove(s *Store, repo, pool format.RowID, next format.ID) error {
	const ref = "refs/heads/main"
	return s.update(ctx, func(tx *sql.Tx) error {
		if err := s.lockForCollect(ctx, tx, pool); err != nil {
			return err
		}
		if ok, err := readable(ctx, tx, pool, repo, next); err != nil || !ok {
			return err
		}
		var old []byte
		if err := tx.QueryRowContext(ctx, `SELECT changeset_id FROM refs WHERE repo_id=$1 AND name=$2`, repo[:], ref).Scan(&old); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var n int64
		if err := tx.QueryRowContext(ctx, `UPDATE repos SET move_no=move_no+1 WHERE repo_id=$1 RETURNING move_no`, repo[:]).Scan(&n); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO refs (repo_id, name, pool_id, changeset_id, move_no) VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT (repo_id, name) DO UPDATE SET changeset_id=excluded.changeset_id, move_no=excluded.move_no`,
			repo[:], ref, pool[:], next[:], n); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ref_moves (repo_id, move_no, ref, old_id, new_id, forced, principal_id, via, created_at)
			VALUES ($1,$2,$3,$4,$5,1,$6,'ref_set',$7)`, repo[:], n, ref, old, next[:], ana.Principal[:], now()); err != nil {
			return err
		}
		if old != nil {
			if err := join(ctx, tx, pool, repo, format.ID(old), next); err != nil {
				return err
			}
		}
		at := func(id []byte) ([]position, error) {
			var p position
			err := tx.QueryRowContext(ctx, `SELECT chain_id, depth FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, pool[:], id).Scan(&p.chain, &p.depth)
			return []position{p}, err
		}
		drafts := func(spans []span, stmt string, args ...any) error {
			for _, r := range spans {
				if _, err := tx.ExecContext(ctx, stmt, append([]any{repo[:], pool[:], r.chain, r.low, r.high}, args...)...); err != nil {
					return err
				}
			}
			return nil
		}
		p, err := at(next[:])
		if err != nil {
			return err
		}
		raised, err := s.advance(ctx, tx, pool, repo, p)
		if err != nil {
			return err
		}
		if err := drafts(raised, `DELETE FROM drafts WHERE repo_id=$1 AND changeset_id IN
			(SELECT changeset_id FROM changesets WHERE pool_id=$2 AND chain_id=$3 AND depth>$4 AND depth<=$5)`); err != nil {
			return err
		}
		if old == nil {
			return nil
		}
		if p, err = at(old); err != nil {
			return err
		}
		lowered, err := s.release(ctx, tx, pool, repo, p)
		if err != nil {
			return err
		}
		return drafts(lowered, `INSERT INTO drafts (repo_id, changeset_id, pool_id, created_at, expires_at)
			SELECT $1, changeset_id, $2, $6, $7 FROM changesets WHERE pool_id=$2 AND chain_id=$3 AND depth>$4 AND depth<=$5
			ON CONFLICT (repo_id, changeset_id) DO NOTHING`, now(), now()+draftLife.Microseconds())
	})
}

// storage.md, test 7: 8 creators, 3 collectors and forced moves on two
// repositories of one pool, with ten distinct contents.
func TestCollectorRaces(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		// The builder is faster than the limit of 1,000 open drafts.
		exec(t, s, `INSERT INTO limits (principal_id, name, value) VALUES ($1,'open_drafts',1000000)`, ana.Principal[:])
		repo, pool := newRepo(t, s, "r")
		base := commit(t, s, repo, "base", map[string]string{"a": "c0"})
		must(t, forceMove(s, repo, pool, base))
		repos := []format.RowID{repo, forkOf(t, s, repo, "f")}

		var mu sync.Mutex
		tips := map[format.RowID][]format.ID{}
		remember := func(repo format.RowID, id format.ID) {
			mu.Lock()
			defer mu.Unlock()
			tips[repo] = append(tips[repo], id)
			if len(tips[repo]) > 500 {
				tips[repo] = tips[repo][1:]
			}
		}
		pick := func(repo format.RowID) []format.ID {
			mu.Lock()
			defer mu.Unlock()
			if n := len(tips[repo]); n > 0 && rand.IntN(5) > 0 {
				return []format.ID{tips[repo][rand.IntN(n)]}
			}
			return []format.ID{base}
		}

		// A parent that was collected is not found. Under this load a call may
		// also give up after its repeats, or find that its draft ended already.
		var made, missed, busy, collected, moves atomic.Int64
		allowed := func(err error) bool {
			switch {
			case errors.Is(err, access.ErrNotFound):
				missed.Add(1)
			case errors.Is(err, db.ErrUnavailable):
				busy.Add(1)
			default:
				return err == nil
			}
			return true
		}

		stop := make(chan struct{})
		var wg sync.WaitGroup
		loop := func(f func() bool) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						if !f() {
							return
						}
					}
				}
			}()
		}
		for range 8 {
			loop(func() bool {
				r := repos[rand.IntN(2)]
				parents := pick(r)
				files := map[string]string{fmt.Sprintf("d%d/f%d", rand.IntN(3), rand.IntN(4)): fmt.Sprint("c", rand.IntN(10))}
				in := NewChangeset{Repo: r, Caller: ana, Via: "mcp", Parents: parents, Tail: tail(t, fmt.Sprint("m", rand.IntN(1000)))}
				for path, data := range files {
					c, err := s.WriteContent(ctx, r, strings.NewReader(data), int64(len(data)), MaxContent)
					if err != nil {
						t.Error(err)
						return false
					}
					in.Contents = append(in.Contents, c)
					in.Changes = append(in.Changes, format.Change{Path: []byte(path), Mode: format.ModeFile, Blob: c.ID})
				}
				out, err := s.StoreChangeset(ctx, in)
				if err != nil {
					if !allowed(err) {
						t.Error(err)
						return false
					}
					return true
				}
				out.Cleanup()
				made.Add(1)
				// Readable at once, and so is what it holds.
				found, err := s.ResolveParent(ctx, &Repo{Access: access.Repo{ID: r}, Pool: pool}, out.ID.String())
				if err != nil {
					t.Error("a new changeset is not readable: ", err)
					return false
				}
				for _, c := range in.Changes {
					e, err := s.Lookup(ctx, found, c.Path)
					if err != nil || e.ID != c.Blob {
						t.Error("a new file cannot be read: ", err)
						return false
					}
					f, _, err := s.OpenContent(ctx, r, pool, e.ID)
					if err != nil {
						t.Error(err)
						return false
					}
					f.Close()
				}
				remember(r, out.ID)
				return true
			})
		}
		for range 3 {
			loop(func() bool {
				// End the drafts that are older than a second.
				err := s.update(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE drafts SET expires_at=1 WHERE changeset_id IN
						(SELECT changeset_id FROM drafts WHERE created_at<$1 AND expires_at>1 ORDER BY created_at LIMIT 3)`,
						now()-time.Second.Microseconds())
					return err
				})
				if err == nil {
					_, err = s.Expire(ctx)
				}
				if !allowed(err) {
					t.Error(err)
					return false
				}
				collected.Add(1)
				time.Sleep(time.Millisecond)
				return true
			})
		}
		loop(func() bool {
			r := repos[rand.IntN(2)]
			err := forceMove(s, r, pool, pick(repos[rand.IntN(2)])[0])
			if !allowed(err) {
				t.Error(err)
				return false
			}
			moves.Add(1)
			time.Sleep(10 * time.Millisecond)
			return true
		})
		time.Sleep(raceFor)
		close(stop)
		wg.Wait()
		t.Logf("%d created, %d not found, %d unavailable, %d collector runs, %d moves", made.Load(), missed.Load(), busy.Load(), collected.Load(), moves.Load())
		if made.Load() < 20 || collected.Load() == 0 || moves.Load() == 0 {
			t.Error("the load did not run")
		}
		noFaults(t, s)

		// After all drafts ended, nothing is left that no ref reaches.
		exec(t, s, `UPDATE drafts SET expires_at=1`)
		for {
			full := runExpire(t, s)
			runJobs(t, s, "collect")
			if !full && count(t, s, "drafts") == 0 {
				break
			}
		}
		exec(t, s, `UPDATE uploads SET expires_at=1`)
		runExpire(t, s)
		if n := one[int](t, s, `WITH RECURSIVE a(id) AS (SELECT changeset_id FROM refs
			UNION SELECT p.parent_id FROM a CROSS JOIN changeset_parents p WHERE p.changeset_id=a.id)
			SELECT count(*) FROM changesets WHERE changeset_id NOT IN (SELECT id FROM a)`); n != 0 {
			t.Errorf("%d changesets that no ref reaches", n)
		}
		unlinkAll(t, s)
		sum, faults := verify(t, s)
		if len(faults) != 0 {
			t.Errorf("faults: %v", faults)
		}
		if files(t, s) != sum.Contents+sum.FilesWithoutRow {
			t.Errorf("%d files, %d contents, %d without a row", files(t, s), sum.Contents, sum.FilesWithoutRow)
		}
	})
}
