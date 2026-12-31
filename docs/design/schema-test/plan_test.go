package t

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

const N, R = 20000, 200 // changesets and repositories

type bulk struct {
	t     testing.TB
	tx    *sql.Tx
	d     *DB
	table string
	n     int
	args  []any
	rows  int
}

func (b *bulk) add(v ...any) {
	b.n = len(v)
	b.args = append(b.args, v...)
	if b.rows++; b.rows == 100 {
		b.flush()
	}
}
func (b *bulk) flush() {
	if b.rows == 0 {
		return
	}
	var s strings.Builder
	s.WriteString("INSERT INTO " + b.table + " VALUES ")
	k := 0
	for i := 0; i < b.rows; i++ {
		if i > 0 {
			s.WriteString(",")
		}
		s.WriteString("(")
		for j := 0; j < b.n; j++ {
			k++
			if j > 0 {
				s.WriteString(",")
			}
			fmt.Fprintf(&s, "$%d", k)
		}
		s.WriteString(")")
	}
	if _, err := b.tx.Exec(b.d.q(s.String()), b.args...); err != nil {
		b.t.Fatalf("%s %s: %v", b.d.name, b.table, err)
	}
	b.args, b.rows = b.args[:0], 0
}

var pool = i16("pool")

func repoOf(i int) []byte { return i16("repo", i%R) }
func who(i int) []byte    { return i16("who", i%50) }
func csOf(i int) []byte   { return i32("cs", i) }

func load(t testing.TB, d *DB) {
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	in := func(table string, n int, row func(i int) []any) {
		b := &bulk{t: t, tx: tx, d: d, table: table}
		for i := 0; i < n; i++ {
			b.add(row(i)...)
		}
		b.flush()
	}
	in("pools", 1, func(i int) []any { return []any{pool, nil, i32("k"), 1} })
	in("principals", 50, func(i int) []any {
		return []any{who(i), "person", fmt.Sprint("p", i), "", nil, nil, 1, nil}
	})
	in("servers", 20, func(i int) []any {
		return []any{i16("server", i), fmt.Sprint("s", i), "", i32("c"), 1, 1, 1, now + int64(i%4)*1e6}
	})
	in("repos", R, func(i int) []any {
		return []any{repoOf(i), pool, "o", fmt.Sprint(i), "private", "refs/heads/main", nil, "normal", N / R, N / R, N / R, 0, 1}
	})
	in("homes", R, func(i int) []any { return []any{repoOf(i), i16("server", i%20), 1, 0} })
	in("contents", N, func(i int) []any { return []any{pool, i32("con", i), i20("con", i), 1, "f", 1, 1} })
	in("trees", N, func(i int) []any {
		var base any
		if i%32 != 0 {
			base = i32("tree", i-1)
		}
		return []any{pool, i32("tree", i), i20("tree", i), base, i % 32, []byte("data")}
	})
	in("changesets", N, func(i int) []any {
		return []any{pool, csOf(i), []byte("author a\n"), nil, i20("cs", i), i32("tree", i), i/R + 1, i % R, i/R + 1, now, now}
	})
	in("changeset_parents", N-R, func(i int) []any { return []any{pool, csOf(i + R), 0, csOf(i)} })
	in("changeset_files", N, func(i int) []any {
		return []any{pool, csOf(i), []byte(fmt.Sprintf("src/d%d/f%d.go", i%50, i%500)), 1, i32("con", i), nil}
	})
	in("changeset_trees", N, func(i int) []any { return []any{pool, csOf(i), i32("tree", i)} })
	in("tags", 2000, func(i int) []any {
		return []any{pool, i32("tag", i), i20("tag", i), csOf(i), nil, []byte("tag"), 1}
	})
	in("origins", N, func(i int) []any { return []any{pool, csOf(i), repoOf(i), who(i), nil, nil, nil, "git", now} })
	in("refs", 4000, func(i int) []any {
		var tag any
		if i%2 == 0 {
			tag = i32("tag", i/2)
		}
		return []any{repoOf(i), fmt.Sprint("refs/heads/b", i), pool, csOf(i / 2), tag, 1}
	})
	in("ref_moves", N, func(i int) []any {
		return []any{repoOf(i), i/R + 1, fmt.Sprint("refs/heads/b", i%7), nil, csOf(i), nil, nil, 0, who(i), nil, nil, nil, "git", fmt.Sprint("k", i), now}
	})
	in("landed", N, func(i int) []any {
		return []any{repoOf(i), "refs/heads/main", csOf(i), csOf((i + 1) % N), i/R + 1}
	})
	in("reached", R*20, func(i int) []any { return []any{repoOf(i), i / R, 50} })
	in("drafts", N, func(i int) []any {
		return []any{repoOf(i), csOf(i), pool, who(i), now + int64(i), now + int64(i)*day/1000}
	})
	in("uploads", 5000, func(i int) []any { return []any{repoOf(i), i32("con", i), who(i), pool, now + int64(i)*day/1000} })
	in("jobs", 5000, func(i int) []any {
		return []any{fmt.Sprint("snapshot/", i), []string{"snapshot", "expire", "follow"}[i%3], repoOf(i), "{}", now + int64(i-50)*1e6, 0, 0, nil}
	})
	in("tokens", 5000, func(i int) []any {
		var parent any
		if i%3 == 0 {
			parent = i16("tok", i-i%10)
		}
		return []any{i32("tok", i), i16("tok", i), who(i), parent, nil, "null", "", who(i), now, now + int64(i)*day/100, nil, nil}
	})
	in("events", N, func(i int) []any {
		return []any{repoOf(i), i/R + 1, "ref", i/R + 1, who(i), `{"ref":"refs/heads/main"}`, now}
	})
	in("checks", N, func(i int) []any {
		st, l := "pass", int64(0)
		if i%100 == 0 {
			st = "requested"
		}
		return []any{repoOf(i), csOf(i), "test", pool, st, "", who(i), now + int64(i), nil, l, 0, nil, now}
	})
	in("rewrites", N-1, func(i int) []any {
		return []any{repoOf(i), csOf(i + 1), csOf(i), pool, "rebase", csOf(0), who(i), 0, 0, now}
	})
	in("changes", N, func(i int) []any { return []any{repoOf(i), i16("ch", i), fmt.Sprint("I", i), "main", 1, nil, now} })
	in("change_versions", N, func(i int) []any { return []any{repoOf(i), i16("ch", i), 1, csOf(i), pool} })
	in("lfs_objects", 5000, func(i int) []any { return []any{repoOf(i), i32("con", i), pool, who(i), now} })
	in("lfs_pointers", 5000, func(i int) []any { return []any{pool, i32("con", i+5000), i32("con", i), 1} })
	in("removals", 20, func(i int) []any {
		return []any{i16("rem", i), i16("case", i), pool, nil, "done", "", nil, 0, nil, nil, "", who(i), now, nil, nil, now, nil}
	})
	in("removal_targets", 5000, func(i int) []any { return []any{i16("rem", i%20), "content", i32("gone", i), pool, nil} })
	in("retired_git_ids", N, func(i int) []any { return []any{pool, i20("old", i), "commit", csOf(i), i16("rem", i%20)} })
	in("erased", 5000, func(i int) []any { return []any{pool, csOf(i), i16("rem"), []byte("r"), nil, nil, nil, nil} })
	in("snapshots", 2000, func(i int) []any {
		return []any{i16("snap", i), repoOf(i), pool, "copy", 1, i, 0, "{}", 1, now + int64(i)}
	})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

type query struct {
	name, text string
	args       []any
	pg         string // only on PostgreSQL, added at the end
}

func queries() []query {
	r, c, w := repoOf(7), csOf(4007), who(7)
	return []query{
		{"storage: readable", readable, []any{pool, c, r, now}, ""},
		{"storage: git id to native id", `SELECT kind, native_id FROM git_ids WHERE pool_id=$1 AND git_id=$2`, []any{pool, i20("cs", 5)}, ""},
		{"storage: parents on other chains", `WITH span_rows AS MATERIALIZED (SELECT pool_id, changeset_id FROM changesets WHERE pool_id=$1 AND chain_id=$2 AND depth>$3 AND depth<=$4),
span_parents AS MATERIALIZED (SELECT e.pool_id, e.parent_id FROM span_rows CROSS JOIN changeset_parents e WHERE e.pool_id=span_rows.pool_id AND e.changeset_id=span_rows.changeset_id)
SELECT p.chain_id, max(p.depth) FROM span_parents CROSS JOIN changesets p WHERE p.pool_id=span_parents.pool_id AND p.changeset_id=span_parents.parent_id AND p.chain_id<>$2 GROUP BY p.chain_id`, []any{pool, 7, 40, 50}, ""},
		{"storage: highest depth held", `SELECT c.depth FROM changesets c WHERE c.pool_id=$1 AND c.chain_id=$2 AND c.depth<=$3 AND (
  EXISTS (SELECT 1 FROM refs r WHERE r.pool_id=c.pool_id AND r.changeset_id=c.changeset_id AND r.repo_id=$4)
  OR EXISTS (WITH kids AS MATERIALIZED (SELECT pool_id, changeset_id FROM changeset_parents
      WHERE pool_id=c.pool_id AND parent_id=c.changeset_id),
    kid_rows AS MATERIALIZED (SELECT k.chain_id, k.depth FROM kids CROSS JOIN changesets k
      WHERE k.pool_id=kids.pool_id AND k.changeset_id=kids.changeset_id)
    SELECT 1 FROM kid_rows CROSS JOIN reached h
    WHERE kid_rows.chain_id<>c.chain_id AND h.repo_id=$4 AND h.chain_id=kid_rows.chain_id AND h.depth>=kid_rows.depth)) ORDER BY c.depth DESC LIMIT 1`, []any{pool, 7, 60, r}, ""},
		{"storage: directory with bases", `WITH RECURSIVE t(base_id, git_id, data, n) AS (
  SELECT base_id, git_id, data, 0 FROM trees WHERE pool_id=$1 AND tree_id=$2
  UNION ALL SELECT b.base_id, b.git_id, b.data, t.n+1 FROM t CROSS JOIN trees b WHERE b.pool_id=$1 AND b.tree_id=t.base_id)
SELECT git_id, data FROM t ORDER BY n`, []any{pool, i32("tree", 63)}, ""},
		{"git side: directory by git id", `SELECT t.tree_id FROM trees t WHERE t.pool_id=$1 AND t.git_id=$2`, []any{pool, i20("tree", 77)}, ""},
		{"storage: next job", `UPDATE jobs SET lease_until=$1, attempts=attempts+1 WHERE lease_until<=$2 AND job_key=(
  SELECT job_key FROM jobs WHERE run_after<=$2 AND lease_until<=$2 AND kind IN ('expire','follow') ORDER BY run_after LIMIT 1) RETURNING job_key`, []any{now + 1, now}, ""},
		{"storage: expired drafts", `SELECT repo_id, changeset_id FROM drafts WHERE expires_at<=$1 ORDER BY expires_at LIMIT 200`, []any{now + day}, ""},
		{"storage: expired uploads", `SELECT repo_id, content_id FROM uploads WHERE expires_at<=$1 ORDER BY expires_at LIMIT 200`, []any{now + day}, ""},
		{"storage: moves of a ref", `SELECT move_no FROM ref_moves WHERE repo_id=$1 AND ref=$2 ORDER BY move_no DESC LIMIT 50`, []any{r, "refs/heads/b3"}, ""},
		{"storage: same request_key", `SELECT move_no FROM ref_moves WHERE repo_id=$1 AND principal_id=$2 AND request_key=$3`, []any{r, w, "k7"}, ""},
		{"storage: content still used", `SELECT 1 FROM contents c WHERE c.pool_id=$1 AND c.content_id=$2 AND NOT EXISTS (SELECT 1 FROM changeset_files f WHERE f.pool_id=c.pool_id AND f.content_id=c.content_id)
  AND NOT EXISTS (SELECT 1 FROM uploads u WHERE u.pool_id=c.pool_id AND u.content_id=c.content_id) AND NOT EXISTS (SELECT 1 FROM lfs_objects l WHERE l.pool_id=c.pool_id AND l.oid=c.content_id)`, []any{pool, i32("con", 9)}, ""},
		{"access: open drafts of an account", `SELECT count(*) FROM drafts WHERE principal_id=$1`, []any{w}, ""},
		{"access: token", `SELECT principal_id, scope, expires_at FROM tokens WHERE token_hash=$1`, []any{i32("tok", 5)}, ""},
		{"access: revoke with children", `WITH RECURSIVE x(id) AS (SELECT CAST($1 AS BYTEA) UNION SELECT t.token_id FROM x CROSS JOIN tokens t WHERE t.parent_id=x.id AND t.parent_id IS NOT NULL) SELECT id FROM x`, []any{i16("tok", 10)}, ""},
		{"access: rules of a repository", `SELECT pattern, check_name, on_result FROM ref_rules WHERE repo_id=$1`, []any{r}, ""},
		{"access: log of a repository", `SELECT operation FROM access_changes WHERE repo_id=$1 ORDER BY created_at DESC LIMIT 50`, []any{r}, ""},
		{"events: page", `SELECT event_no, kind, data FROM events WHERE repo_id=$1 AND event_no>$2 AND event_no<=$3 ORDER BY event_no LIMIT 100`, []any{r, 40, 90}, ""},
		{"events: append", eventNo, []any{r, nil}, ""},
		{"events: show", show, []any{r, 90}, ""},
		{"events: expire", `SELECT repo_id, event_no FROM events WHERE created_at<$1 LIMIT 1000`, []any{now - day}, ""},
		{"checks: gate", gate, []any{r, "refs/heads/main", c, pool}, ""},
		{"checks: repositories with waiting jobs", `SELECT c.repo_id, r.owner, r.name FROM checks c JOIN repos r ON r.repo_id = c.repo_id
WHERE c.name = $1 AND c.state IN ('requested', 'running') AND c.lease_until <= $2 AND c.attempts < 2 AND r.mode IN ('normal', 'following')
GROUP BY c.repo_id, r.owner, r.name ORDER BY MIN(c.requested_at)`, []any{"test", now + 1}, ""},
		{"checks: old output", `SELECT repo_id, changeset_id, name FROM checks WHERE output<>'' AND updated_at<$1 ORDER BY updated_at LIMIT 1000`, []any{now - 90*day}, ""},
		{"checks: claim a check", claim, []any{r, "test", now + 1, i16("x"), now + day}, ""},
		{"checks: open checks", `SELECT count(*) FROM checks WHERE state IN ('requested', 'running') AND requested_by=$1`, []any{w}, ""},
		{"checks: checks of a changeset", `SELECT name, state FROM checks WHERE repo_id=$1 AND changeset_id=$2`, []any{r, c}, ""},
		{"merging: find the candidate again", `SELECT w.changeset_id FROM rewrites w JOIN drafts d ON d.repo_id=w.repo_id AND d.changeset_id=w.changeset_id WHERE w.repo_id=$1 AND w.from_id=$2 AND w.onto_id=$3 AND w.how='rebase'`, []any{r, c, csOf(0)}, ""},
		{"merging: open change with this label", `SELECT change_id FROM changes WHERE repo_id=$1 AND label=$2 AND target=$3 AND landed_id IS NULL AND label<>''`, []any{r, "I7", "main"}, ""},
		{"merging: change of a changeset", `SELECT change_id, version FROM change_versions WHERE pool_id=$1 AND changeset_id=$2 AND repo_id=$3`, []any{pool, c, r}, ""},
		{"merging: landed as", `SELECT source_id FROM landed WHERE repo_id=$1 AND landed_id=$2`, []any{r, c}, ""},
		{"reading: history of a path", `SELECT changeset_id, path FROM changeset_files WHERE pool_id=$1 AND (path=$2 OR (path>=$3 AND path<$4))`, []any{pool, []byte("src/d7"), []byte("src/d7/"), []byte("src/d70")}, ""},
		{"reading: drafts, newest first", `SELECT changeset_id FROM drafts WHERE repo_id=$1 AND (created_at, changeset_id)<($2, $3) ORDER BY created_at DESC, changeset_id DESC LIMIT 50`, []any{r, now + 15000, c}, ""},
		{"large-files: may read", lfsRead, []any{repoOf(9), i32("con", 9)}, ""},
		{"removal: is this id blocked", `SELECT removal_id FROM removal_targets WHERE pool_id=$1 AND kind=$2 AND target_id=$3`, []any{pool, "content", i32("gone", 5)}, ""},
		{"removal: old git id", `SELECT native_id FROM retired_git_ids WHERE pool_id=$1 AND git_id=$2`, []any{pool, i20("old", 5)}, ""},
		{"removal: changesets with a content", `SELECT changeset_id FROM changeset_files WHERE pool_id=$1 AND content_id=$2`, []any{pool, i32("con", 77)}, ""},
		{"format: is it erased", `SELECT record FROM erased WHERE pool_id=$1 AND object_id=$2`, []any{pool, c}, ""},
		{"servers: claim a home", `UPDATE homes SET server_id=$1, epoch=epoch+1 WHERE repo_id=$2 AND server_id IS DISTINCT FROM $1
  AND (server_id IS NULL OR NOT EXISTS (SELECT 1 FROM servers s WHERE s.server_id=homes.server_id AND s.name<>$3 AND s.lease_until>$4)) RETURNING epoch`, []any{i16("server", 1), r, "s1", now}, ""},
		{"servers: write as the home", `SELECT r.mode, r.move_no, r.event_no, r.event_shown, r.removal_no, h.server_id, h.epoch FROM repos r JOIN homes h ON h.repo_id=r.repo_id WHERE r.repo_id=$1`, []any{r}, " FOR NO KEY UPDATE"},
		{"servers: next job of a home", `SELECT j.job_key FROM jobs j JOIN homes h ON h.repo_id=j.repo_id WHERE j.run_after<=$1 AND j.lease_until<=$1 AND j.kind IN ('snapshot','repack') AND h.server_id=$2 ORDER BY j.run_after LIMIT 1`, []any{now, i16("server", 6)}, " FOR UPDATE OF j SKIP LOCKED"},
		{"servers: homes of dead servers", `SELECT h.repo_id FROM servers s CROSS JOIN homes h WHERE s.lease_until<=$1 AND h.server_id=s.server_id LIMIT 1`, []any{now}, ""},
		{"servers: newest snapshot", `SELECT snapshot_id FROM snapshots WHERE repo_id=$1 AND kind='copy' ORDER BY created_at DESC LIMIT 3`, []any{r}, ""},
	}
}

// small tables, and tables that a query reads as a whole on purpose
var scanOK = regexp.MustCompile(`(?i)\b(scan|on) (servers|s|x|t|ref_rules|span_rows|span_parents|kids|kid_rows)\b`)

var small = regexp.MustCompile(`^(->  Seq Scan on (repos|homes|access_changes)( \w)?\n?)+$`)

func plan(t testing.TB, d *DB, q query) string {
	if d.lite {
		var out []string
		for _, r := range d.rows(t, "EXPLAIN QUERY PLAN "+q.text, q.args...) {
			f := strings.SplitN(r, "|", 4)
			out = append(out, f[3])
		}
		return strings.Join(out, "; ")
	}
	return strings.Join(d.rows(t, "EXPLAIN (COSTS OFF) "+q.text+q.pg, q.args...), "\n")
}

func bad(d *DB, p string) (out []string) {
	for _, l := range strings.FieldsFunc(p, func(r rune) bool { return r == ';' || r == '\n' }) {
		l = strings.TrimSpace(l)
		if scanOK.MatchString(l) {
			continue
		}
		if d.lite && strings.HasPrefix(l, "SCAN ") && !strings.Contains(l, "USING") && !strings.Contains(l, "CONSTANT ROW") || !d.lite && strings.Contains(l, "Seq Scan") {
			out = append(out, l)
		}
	}
	return
}

func TestPlans(t *testing.T) {
	for _, d := range both(t) {
		// without statistics SQLite must also find the index: a small server never runs ANALYZE
		if d.lite {
			for _, q := range queries() {
				if b := bad(d, plan(t, d, q)); b != nil {
					t.Errorf("sqlite, no statistics: %s: %v", q.name, b)
				}
			}
		}
		start := time.Now()
		load(t, d)
		d.do(t, "ANALYZE")
		t.Logf("%s: %d changesets loaded in %v", d.name, N, time.Since(start).Round(time.Millisecond))
		for _, q := range queries() {
			p := plan(t, d, q)
			b := bad(d, p)
			if b != nil && !d.lite && small.MatchString(strings.Join(b, "\n")) {
				// PostgreSQL reads a table of a few pages as a whole. Is there an index for it when the table grows?
				d.do(t, "SET enable_seqscan=off")
				p = plan(t, d, q)
				d.do(t, "RESET enable_seqscan")
				b = bad(d, p)
			}
			if b != nil {
				t.Errorf("%s: %s reads a whole table: %v\n%s", d.name, q.name, b, p)
			}
			tx, _ := d.Begin()
			s := time.Now()
			text := q.text
			if !d.lite {
				text += q.pg
			}
			rows, err := tx.Query(d.q(text), q.args...)
			if err != nil {
				t.Fatalf("%s: %s: %v", d.name, q.name, err)
			}
			n := 0
			for rows.Next() {
				n++
			}
			if rows.Err() != nil {
				t.Fatalf("%s: %s: %v", d.name, q.name, rows.Err())
			}
			rows.Close()
			took := time.Since(s)
			tx.Rollback()
			used := regexp.MustCompile(`(?:Index (?:Only )?Scan (?:Backward )?using |Bitmap Index Scan on |INDEX )(\w+)`).FindAllStringSubmatch(p, -1)
			var u []string
			for _, m := range used {
				u = append(u, m[1])
			}
			t.Logf("%-8s %-40s %5d rows %8v  %s", d.name, q.name, n, took.Round(10*time.Microsecond), strings.Join(u, " "))
		}
	}
}

// TestDelete: what the added indexes are worth when the collector deletes 200 changesets.
func TestDelete(t *testing.T) {
	old := func(s string) string { // the schema as the other files have it
		for _, x := range []string{"refs_by_tag", "tags_by_target"} {
			s = regexp.MustCompile(`(?m)^CREATE INDEX `+x+`.*\n`).ReplaceAllString(s, "")
		}
		s = strings.Replace(s, "PRIMARY KEY (pool_id, changeset_id, repo_id, from_id)", "PRIMARY KEY (repo_id, changeset_id, from_id)", 1)
		return strings.Replace(s, "UNIQUE (pool_id, changeset_id, repo_id)", "UNIQUE (repo_id, changeset_id)", 1)
	}
	for i, c := range [][]func(string) string{{old}, nil} {
		t.Run([]string{"before", "after"}[i], func(t *testing.T) {
			for _, d := range both(t, c...) {
				load(t, d)
				d.do(t, "ANALYZE")
				tx, _ := d.Begin()
				run := func(s string, a ...any) {
					if _, err := tx.Exec(d.q(s), a...); err != nil {
						t.Fatalf("%s %s: %v", d.name, s, err)
					}
				}
				last := N/R - 1
				run(`DELETE FROM drafts WHERE pool_id=$1`, pool)
				start := time.Now()
				for k := 0; k < 200; k++ {
					run(`DELETE FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, pool, csOf(last*R+k))
				}
				a := time.Since(start)
				// deletion of changesets that carry a tag
				run(`DELETE FROM refs WHERE pool_id=$1`, pool)
				run(`DELETE FROM changeset_parents WHERE pool_id=$1`, pool)
				start = time.Now()
				for k := 0; k < 200; k++ {
					run(`DELETE FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, pool, csOf(k))
				}
				t.Logf("%-8s %s: 200 changesets %v, 200 with a tag %v", d.name, []string{"before", "after "}[i], a.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
				tx.Rollback()
			}
		})
	}
}
