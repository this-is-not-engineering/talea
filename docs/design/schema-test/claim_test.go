package t

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"database/sql"
)

// TestClaim: 8 runners empty a queue of 500 checks; each is given out once.
func TestClaim(t *testing.T) {
	for _, d := range both(t) {
		d.ins(t, "pools", "pool_id", pool, "salt_key", i32("k"), "created_at", 1)
		d.ins(t, "repos", "repo_id", i16("r"), "pool_id", pool, "owner", "a", "name", "b", "visibility", "private", "default_branch", "refs/heads/main", "mode", "normal", "move_no", 0, "event_no", 0, "event_shown", 0, "created_at", 1)
		d.ins(t, "changesets", "pool_id", pool, "changeset_id", csOf(1), "tail", []byte("a"), "git_id", i20("cs", 1), "tree_id", i32("t"), "generation", 1, "chain_id", 1, "depth", 1, "committed_at", 1, "created_at", 1)
		for i := 0; i < 500; i++ {
			d.ins(t, "checks", "repo_id", i16("r"), "changeset_id", csOf(1), "name", fmt.Sprint("test/", i), "pool_id", pool, "state", "requested", "output", "", "requested_at", i, "lease_until", 0, "attempts", 0, "updated_at", 1)
		}
		db := d
		if d.lite {
			d.SetMaxOpenConns(8)
		} else {
			p, err := sql.Open("pgx", os.Getenv("PG"))
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			db = &DB{p, false, "postgres"}
		}
		// here one runner takes any name: the same statement without the name
		any := `UPDATE checks SET state='running', claimed_by=$3, lease_until=$1, attempts=attempts+1, updated_at=$2
  WHERE lease_until<=$2 AND state IN ('requested', 'running') AND (repo_id, changeset_id, name) = (
    SELECT repo_id, changeset_id, name FROM checks WHERE state IN ('requested', 'running') AND lease_until<=$2 AND attempts<2
    ORDER BY requested_at LIMIT 1) RETURNING name`
		var mu sync.Mutex
		got := map[string]int{}
		var wg sync.WaitGroup
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					var n string
					err := db.QueryRow(db.q(any), now+60e6, now, i16("w", w)).Scan(&n)
					mu.Lock()
					left := 500 - len(got)
					if err == nil {
						got[n]++
						mu.Unlock()
						continue
					}
					mu.Unlock()
					if err != sql.ErrNoRows {
						t.Error(d.name, err)
						return
					}
					if left == 0 {
						return
					}
				}
			}()
		}
		wg.Wait()
		for n, c := range got {
			if c != 1 {
				t.Errorf("%s: %s given out %d times", d.name, n, c)
			}
		}
		t.Logf("%s: %d checks, each given out once", d.name, len(got))
	}
}
