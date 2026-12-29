package store

import (
	"database/sql"
	"encoding/hex"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// unchecked runs statements with the foreign keys off, then f, on one
// connection. Without commit nothing stays.
func unchecked(t testing.TB, s *Store, commit bool, f func(tx *sql.Tx), stmts ...string) {
	t.Helper()
	off, on := `PRAGMA foreign_keys=OFF`, `PRAGMA foreign_keys=ON`
	if s.db.Postgres() {
		off, on = `SET session_replication_role=replica`, `SET session_replication_role=DEFAULT`
	}
	conn, err := s.db.Write.Conn(ctx)
	must(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(ctx, off)
	must(t, err)
	defer func() {
		_, err := conn.ExecContext(ctx, on)
		must(t, err)
	}()
	tx, err := conn.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	for _, stmt := range stmts {
		res, err := tx.ExecContext(ctx, stmt)
		must(t, err)
		n, err := res.RowsAffected()
		must(t, err)
		if n == 0 {
			t.Fatalf("no row to damage: %s", stmt)
		}
	}
	if f != nil {
		f(tx)
	}
	if commit {
		must(t, tx.Commit())
	}
}

// goodData has at least one row for every rule to look at.
func goodData(t *testing.T, s *Store) {
	t.Helper()
	repo, pool := newRepo(t, s, "r")
	const main = "refs/heads/main"
	pointer := string(format.FormatPointer(format.Pointer{OID: [32]byte{1}, Size: 5}))
	c1 := commit(t, s, repo, "c1", map[string]string{"a": "one", "d/e": "two", "big": pointer})
	move(t, s, repo, main, c1)
	c2 := commit(t, s, repo, "c2", map[string]string{"a": "three"}, c1)
	move(t, s, repo, main, c2)
	c3 := commit(t, s, repo, "c3", map[string]string{"d/e": "four"}, c2)
	commit(t, s, repo, "a draft", map[string]string{"a": "five"}, c3)

	p, r, who := pool[:], repo[:], ana.Principal[:]
	id := func(n byte) []byte { return append([]byte{n}, make([]byte, 15)...) }
	hash := func(n byte) []byte { return append([]byte{n}, make([]byte, 31)...) }
	person := func(n byte, kind, name string, owner []byte) {
		exec(t, s, `INSERT INTO principals (principal_id, kind, name, display, owner_id, created_at) VALUES ($1,$2,$3,'',$4,0)`, id(n), kind, name, owner)
	}
	person(3, "agent", "ana.claude", who)
	person(4, "person", "bob", nil)
	person(5, "group", "acme", nil)
	exec(t, s, `INSERT INTO group_members (group_id, principal_id, created_by, created_at) VALUES ($1,$2,$3,0)`, id(5), id(4), who)
	token := func(n byte, principal, parent []byte) {
		exec(t, s, `INSERT INTO tokens (token_hash, token_id, principal_id, parent_id, scope, label, created_by, created_at, expires_at)
			VALUES ($1,$2,$3,$4,'null','',$3,0,1)`, hash(n), id(n), principal, parent)
	}
	token(6, who, nil)
	token(7, id(3), id(6))
	for email, primary := range map[string]int{"ana@tal.invalid": 1, "a@tal.invalid": 0} {
		exec(t, s, `INSERT INTO emails (email, shown, principal_id, is_primary, proven_by, created_at) VALUES ($1,$1,$2,$3,'admin',0)`, email, who, primary)
	}
	exec(t, s, `INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at) VALUES ($1,$2,'repo_admin','',$1,0)`,
		who, "repo:"+hex.EncodeToString(r))
	exec(t, s, `INSERT INTO ref_rules (repo_id, pattern, check_name, on_result, created_by, created_at) VALUES ($1,$2,'',0,$3,0)`, r, main, who)
	exec(t, s, `INSERT INTO signing_keys (public_key, valid_from, valid_until) VALUES ('old',0,1)`)
	exec(t, s, `INSERT INTO signing_keys (public_key, valid_from) VALUES ('new',1)`)

	for n, move := range []any{1, 2, nil, nil} {
		exec(t, s, `INSERT INTO events (repo_id, event_no, kind, move_no, data, created_at) VALUES ($1,$2,'ref',$3,'{}',0)`, r, n+1, move)
	}
	exec(t, s, `UPDATE repos SET event_no=4, event_shown=4 WHERE repo_id=$1`, r)
	exec(t, s, `INSERT INTO landed (repo_id, ref, source_id, landed_id, move_no) VALUES ($1,$2,$3,$3,2)`, r, main, c2[:])

	exec(t, s, `INSERT INTO rewrites (repo_id, changeset_id, from_id, pool_id, how, onto_id, principal_id, merged_files, resolved_files, created_at)
		VALUES ($1,$2,$3,$4,'rebase',$3,$5,0,0,0)`, r, c3[:], c2[:], p, who)
	// The stored changesets have changes of their own: c3 gets the one below.
	exec(t, s, `DELETE FROM change_versions WHERE changeset_id=$1`, c3[:])
	exec(t, s, `INSERT INTO changes (repo_id, change_id, label, target, versions, created_at) VALUES ($1,$2,'x',$3,1,0)`, r, id(8), main)
	exec(t, s, `INSERT INTO change_versions (repo_id, change_id, version, changeset_id, pool_id) VALUES ($1,$2,1,$3,$4)`, r, id(8), c3[:], p)
	exec(t, s, `INSERT INTO checks (repo_id, changeset_id, name, pool_id, state, output, requested_at, lease_until, attempts, reported_by, updated_at)
		VALUES ($1,$2,'test',$3,'pass','',0,0,0,$4,0)`, r, c2[:], p, who)
	exec(t, s, `INSERT INTO imports (repo_id, url, principal_id, state, started_at, finished_at) VALUES ($1,'https://tal.invalid/r',$2,'done',0,1)`, r, who)
	exec(t, s, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
		p, hash(9), hash(9)[:20], c2[:], []byte("tag v1\n"))

	// A removal that is done, and one changeset that it erased.
	exec(t, s, `INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at, finished_at)
		VALUES ($1,$1,$2,'done','done',0,'test',$3,0,$4)`, id(10), p, who, now())
	exec(t, s, `INSERT INTO erased (pool_id, object_id, removal_id, record) VALUES ($1,$2,$3,$4)`, p, hash(11), id(10), []byte("x"))
}

// Each rule is silent on good data and reports its own damage.
func TestRules(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		goodData(t, s)
		noFaults(t, s)
		names := map[string]bool{}
		for _, r := range Rules {
			names[r.Name] = true
			t.Run(r.Name, func(t *testing.T) {
				unchecked(t, s, false, func(tx *sql.Tx) {
					faults, err := check(ctx, tx, r)
					must(t, err)
					if len(faults) == 0 {
						t.Errorf("the rule does not report: %s", r.Damage)
					}
				}, r.Damage)
			})
		}
		if len(names) != 38 {
			t.Errorf("%d rules, want the 38 of quality.md", len(names))
		}
		noFaults(t, s)
	})
}
