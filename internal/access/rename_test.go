package access

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Test 16: renames, new repositories and changes of rules at once, on
// PostgreSQL. SQLite has one writer. The writes of repo_create and rule_set are
// those that access.md gives the store.
func TestRenameRace(t *testing.T) {
	eachDB(t, func(e *env) {
		if !e.d.Postgres() {
			return
		}
		e.account("group", "acme")
		e.account("person", "eve")
		e.repo("acme", "first", "private", nil)

		var name atomic.Value
		name.Store("acme")
		var created, renamed atomic.Int64
		var wg sync.WaitGroup
		end := time.Now().Add(10 * time.Second)
		loop := func(step func(i int) error) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; time.Now().Before(end); i++ {
					if err := step(i); err != nil {
						t.Error(err)
						return
					}
				}
			}()
		}
		for g := range 6 {
			loop(func(i int) error {
				owner := name.Load().(string)
				return e.do(func(tx *sql.Tx) error {
					var one int
					err := tx.QueryRowContext(ctx, `SELECT 1 FROM principals WHERE name = $1 AND kind = 'group' FOR KEY SHARE`, owner).Scan(&one)
					if errors.Is(err, sql.ErrNoRows) {
						return nil // renamed meanwhile
					}
					if err != nil {
						return err
					}
					pool, id := newID(), newID()
					if err := exec(ctx, tx, `INSERT INTO pools (pool_id, salt_key, created_at) VALUES ($1, $2, 1)`, pool[:], make([]byte, 32)); err != nil {
						return err
					}
					created.Add(1)
					return exec(ctx, tx, `INSERT INTO repos (repo_id, pool_id, owner, name, visibility, default_branch, mode, move_no, event_no, event_shown, created_at)
						VALUES ($1, $2, $3, $4, 'private', 'refs/heads/main', 'normal', 0, 0, 0, 1)`, id[:], pool[:], owner, fmt.Sprintf("r%d-%d", g, i))
				})
			})
		}
		for range 4 {
			loop(func(i int) error {
				return e.do(func(tx *sql.Tx) error {
					var id []byte
					err := tx.QueryRowContext(ctx, `SELECT repo_id FROM repos WHERE name = 'first' FOR NO KEY UPDATE`).Scan(&id)
					if err != nil {
						return err
					}
					return exec(ctx, tx, `INSERT INTO ref_rules (repo_id, pattern, check_name, on_result, created_by, created_at)
						VALUES ($1, $2, '', 0, $1, 1) ON CONFLICT DO NOTHING`, id, fmt.Sprintf("refs/heads/%d", i%50))
				})
			})
		}
		loop(func(i int) error {
			next := fmt.Sprintf("acme%d", i)
			err := e.do(func(tx *sql.Tx) error {
				_, err := PrincipalSet(ctx, e.d, tx, e.root, PrincipalSetInput{Name: name.Load().(string), NewName: &next})
				return err
			})
			if err == nil {
				name.Store(next)
				renamed.Add(1)
				time.Sleep(20 * time.Millisecond)
			}
			return err
		})
		wg.Wait()

		var lost int
		e.must(func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT count(*) FROM repos r WHERE NOT EXISTS (SELECT 1 FROM principals p
				WHERE p.name = r.owner AND p.kind IN ('person', 'group') AND p.owner_id IS NULL)`).Scan(&lost)
		})
		t.Logf("%d repositories, %d renames", created.Load(), renamed.Load())
		if lost != 0 || created.Load() == 0 || renamed.Load() == 0 {
			t.Errorf("%d repositories kept an old name", lost)
		}

		yes := PrincipalSetInput{Name: "eve", Erase: true}
		get(e, func(tx *sql.Tx) (PrincipalSetOutput, error) { return PrincipalSet(ctx, e.d, tx, e.root, yes) })
		e.refused("the name of an erased person", ErrConflict, func(tx *sql.Tx) error {
			_, err := PrincipalCreate(ctx, tx, e.root, PrincipalCreateInput{Kind: "person", Name: "eve"})
			return err
		})
	})
}
