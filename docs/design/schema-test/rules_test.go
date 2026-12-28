package t

import (
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

type rule struct{ name, damage, sql string }

// rules reads names, damages and statements from quality.md, or from the file RULES.
func rules(t *testing.T) (out []rule) {
	f := os.Getenv("RULES")
	if f == "" {
		f = "../quality.md"
	}
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	i := strings.Index(text, "-- move_numbers ")
	text, _, _ = strings.Cut(text[i:], "```")
	head := regexp.MustCompile(`(?m)^-- (\w+) {2,}(.*)\n`)
	m := head.FindAllStringSubmatchIndex(text, -1)
	for i, x := range m {
		end := len(text)
		if i+1 < len(m) {
			end = m[i+1][0]
		}
		r := rule{text[x[2]:x[3]], text[x[4]:x[5]], text[x[1]:end]}
		for strings.HasPrefix(r.sql, "--   ") { // the rest of a long damage
			l, rest, _ := strings.Cut(r.sql, "\n")
			r.damage, r.sql = r.damage+" "+strings.TrimSpace(l[2:]), rest
		}
		out = append(out, r)
	}
	return
}

// whole makes the rows of fill complete: the removal has ended, no job waits, each kind of account exists.
func whole(t *testing.T, d *DB, w world) {
	rem := i16("removal")
	d.do(t, `UPDATE removals SET state='done', phase='', request=NULL, finished_at=$1 WHERE removal_id=$2`, now+1, rem)
	d.do(t, `UPDATE removal_repos SET state='open'`)
	d.do(t, `DELETE FROM removal_rewrites`)
	d.ins(t, "principals", "principal_id", i16("bob"), "kind", "person", "name", "bob", "display", "", "created_at", now)
	d.ins(t, "group_members", "group_id", i16("acme"), "principal_id", i16("bob"), "created_by", w.ana, "created_at", now)
	d.ins(t, "grants", "principal_id", w.ana, "scope", fmt.Sprintf("repo:%x", w.shop), "right_name", "repo_admin", "pattern", "", "created_by", w.ana, "created_at", now)
	d.ins(t, "principals", "principal_id", i16("gone"), "kind", "retired", "name", "carl", "display", "", "created_at", now)
}

func hits(t *testing.T, d interface {
	Query(string, ...any) (*sql.Rows, error)
}, rs []rule) (out []string) {
	for _, r := range rs {
		x, err := d.Query(r.sql)
		if err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		if x.Next() {
			out = append(out, r.name)
		}
		if err := x.Err(); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		x.Close()
	}
	return
}

// TestRules: every rule is silent on whole data and finds its damage.
func TestRules(t *testing.T) {
	rs := rules(t)
	t.Logf("%d rules", len(rs))
	for _, d := range both(t) {
		whole(t, d, fill(t, d))
		if x := hits(t, d, rs); len(x) > 0 {
			t.Errorf("%s: not silent: %v", d.name, x)
			continue
		}
		if d.lite {
			d.do(t, `PRAGMA foreign_keys=OFF`)
		} else {
			d.do(t, `SET session_replication_role=replica`)
		}
		for _, r := range rs {
			if r.damage == "" {
				t.Errorf("no damage for %s", r.name)
				continue
			}
			tx, err := d.Begin()
			if err != nil {
				t.Fatal(err)
			}
			done, err := tx.Exec(r.damage)
			if err != nil {
				t.Fatalf("%s: damage of %s: %v", d.name, r.name, err)
			}
			n, _ := done.RowsAffected()
			x := hits(t, tx, rs)
			tx.Rollback()
			if n == 0 || !slices.Contains(x, r.name) {
				t.Errorf("%s: damage of %s changed %d rows and was not found, only %v", d.name, r.name, n, x)
			}
		}
	}
}

// TestRulesPurge: the rules stay silent between the batches of purge_repo, which deletes the lowest numbers first.
func TestRulesPurge(t *testing.T) {
	rs := rules(t)
	for _, d := range both(t) {
		w := fill(t, d)
		whole(t, d, w)
		d.do(t, `UPDATE repos SET mode='deleted' WHERE repo_id=$1`, w.shop)
		silent := func(at string) {
			if x := hits(t, d, rs); len(x) > 0 {
				t.Errorf("%s, %s: %v", d.name, at, x)
			}
		}
		silent("deleted")
		d.do(t, `UPDATE repos SET mode='purging' WHERE repo_id=$1`, w.shop)
		for _, b := range [][2]string{{"events", "event_no"}, {"checks", ""}, {"landed", ""}, {"ref_moves", "move_no"}} {
			if b[1] == "" {
				d.do(t, `DELETE FROM `+b[0]+` WHERE repo_id=$1`, w.shop)
				silent(b[0])
				continue
			}
			for {
				n := d.do(t, `DELETE FROM `+b[0]+` WHERE repo_id=$1 AND `+b[1]+` IN (SELECT `+b[1]+` FROM `+b[0]+` WHERE repo_id=$1 ORDER BY `+b[1]+` LIMIT 1)`, w.shop)
				silent(b[0])
				if n == 0 {
					break
				}
			}
		}
		// the last transaction
		d.ins(t, "jobs", "job_key", "collect/1", "kind", "collect", "payload", "{}", "run_after", now, "lease_until", 0, "attempts", 0)
		for _, n := range []string{"refs", "reached", "drafts", "uploads", "lfs_objects", "change_versions", "changes", "rewrites", "follows", "imports", "ref_rules", "path_rules", "snapshots", "repos"} {
			d.do(t, `DELETE FROM `+n+` WHERE repo_id=$1`, w.shop)
		}
		d.do(t, `DELETE FROM grants WHERE scope=$1`, fmt.Sprintf("repo:%x", w.shop))
		silent("purged")
	}
}

// TestRulesTime: all rules on 20,000 changesets, and a repository with 30,000 moves.
func TestRulesTime(t *testing.T) {
	for _, d := range both(t) {
		load(t, d)
		// one repository with a long log
		n := ` WITH RECURSIVE n(i) AS (SELECT 1001 UNION ALL SELECT i+1 FROM n WHERE i<31000) SELECT `
		d.do(t, `INSERT INTO ref_moves (repo_id,move_no,ref,new_id,forced,principal_id,via,created_at)`+n+`$1, i, 'refs/heads/long', $2, 0, $1, 'land', 1 FROM n`, repoOf(3), csOf(3))
		d.do(t, `INSERT INTO events (repo_id,event_no,kind,move_no,principal_id,data,created_at)`+n+`$1, i, 'ref', i, $1, '{}', 1 FROM n`, repoOf(3))
		d.do(t, `ANALYZE`)
		at := time.Now()
		for _, r := range rules(t) {
			a := time.Now()
			d.rows(t, r.sql)
			if x := time.Since(a); x > 300*time.Millisecond {
				t.Logf("%s %s: %v", d.name, r.name, x.Round(time.Millisecond))
			}
		}
		t.Logf("%s: all rules in %v", d.name, time.Since(at).Round(time.Millisecond))
	}
}
