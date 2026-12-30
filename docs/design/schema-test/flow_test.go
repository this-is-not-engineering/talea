package t

import (
	"fmt"
	"strings"
	"testing"
)

const now = int64(1798340412345678)
const day = int64(86400) * 1e6

// changeset with one file, one content and one root tree. parent nil: a root.
func (d *DB) cs(t testing.TB, pool []byte, name string, parent any, chain, depth int64, path string) []byte {
	t.Helper()
	c, tr, x := i32("content", name), i32("tree", name), i32("cs", name)
	d.ins(t, "contents", "pool_id", pool, "content_id", c, "git_id", i20("content", name), "size", 10, "file_name", fmt.Sprintf("%x/%x.%x.gz", c[:1], c, id(8, name)), "stored_size", 9, "created_at", now)
	d.ins(t, "trees", "pool_id", pool, "tree_id", tr, "git_id", i20("tree", name), "base_depth", 0, "data", []byte("entries"))
	d.ins(t, "changesets", "pool_id", pool, "changeset_id", x, "tail", []byte("author Ana <ana@x> 1 +0000\n\n"+name+"\n"), "git_id", i20("cs", name), "tree_id", tr,
		"generation", depth, "chain_id", chain, "depth", depth, "committed_at", now, "created_at", now)
	if parent != nil {
		d.ins(t, "changeset_parents", "pool_id", pool, "changeset_id", x, "position", 0, "parent_id", parent)
	}
	d.ins(t, "changeset_files", "pool_id", pool, "changeset_id", x, "path", []byte(path), "mode", 1, "content_id", c)
	d.ins(t, "changeset_trees", "pool_id", pool, "changeset_id", x, "tree_id", tr)
	return x
}

const takeNumbers = `UPDATE repos SET move_no = move_no + 1 WHERE repo_id = $1 RETURNING move_no`
const eventNo = `UPDATE repos SET event_no = event_no + 1,
  event_shown = CASE WHEN CAST($2 AS BIGINT) IS NULL AND event_shown = event_no THEN event_no + 1 ELSE event_shown END
  WHERE repo_id = $1 RETURNING event_no` // events.md
const show = `UPDATE repos SET event_shown = COALESCE((SELECT MIN(event_no) - 1 FROM events
  WHERE repo_id = $1 AND event_no > $2 AND move_no IS NOT NULL), event_no) WHERE repo_id = $1 AND event_shown < $2`
const readable = `SELECT 1 FROM changesets c WHERE c.pool_id=$1 AND c.changeset_id=$2 AND (
  EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$3 AND h.chain_id=c.chain_id AND h.depth>=c.depth)
  OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id=$3 AND d.changeset_id=c.changeset_id AND d.expires_at>$4))`

func (d *DB) event(t testing.TB, repo []byte, kind string, move any, who any, data string) string {
	no := d.one(t, eventNo, repo, move)
	d.ins(t, "events", "repo_id", repo, "event_no", no, "kind", kind, "move_no", move, "principal_id", who, "data", data, "created_at", now)
	return no
}

// move is the storage part of moveRefs: number, compare and swap, reached, log, event.
func (d *DB) move(t testing.TB, repo, pool []byte, ref string, old, new any, chain, depth int64, who []byte, via string, key any) string {
	t.Helper()
	no := d.one(t, takeNumbers, repo)
	if old == nil {
		d.ins(t, "refs", "repo_id", repo, "name", ref, "pool_id", pool, "changeset_id", new, "move_no", no)
	} else if n := d.do(t, `UPDATE refs SET changeset_id=$3, move_no=$4 WHERE repo_id=$1 AND name=$2 AND changeset_id=$5`, repo, ref, new, no, old); n != 1 {
		t.Fatalf("%s: lost compare and swap", d.name)
	}
	d.do(t, `INSERT INTO reached VALUES ($1,$2,$3) ON CONFLICT (repo_id, chain_id) DO UPDATE SET depth=excluded.depth`, repo, chain, depth)
	d.ins(t, "ref_moves", "repo_id", repo, "move_no", no, "ref", ref, "old_id", old, "new_id", new, "forced", 0, "principal_id", who, "token_id", i16("token ana"), "acting_for", "model=x run=812", "via", via, "request_key", key, "created_at", now)
	d.do(t, show, repo, d.event(t, repo, "ref", no, who, `{"ref":"`+ref+`"}`)) // in the program: after the git copy follows
	return no
}

type world struct {
	pool, shop, fork, ana, agent, runner, c1, c2, src, land, other []byte
}

func fill(t *testing.T, d *DB) (w world) {
	w = world{pool: i16("pool"), shop: i16("shop"), fork: i16("fork"), ana: i16("ana"), agent: i16("agent"), runner: i16("runner")}
	acme := i16("acme")
	d.ins(t, "schema_migrations", "version", 101, "applied_at", now)
	// accounts
	for _, p := range [][]any{{acme, "group", "acme", nil}, {w.ana, "person", "ana", nil}, {w.agent, "agent", "ana.claude", w.ana}, {w.runner, "service", "acme.runner", acme}} {
		d.ins(t, "principals", "principal_id", p[0], "kind", p[1], "name", p[2], "display", "", "owner_id", p[3], "created_at", now)
	}
	d.ins(t, "group_members", "group_id", acme, "principal_id", w.ana, "created_by", w.ana, "created_at", now)
	d.ins(t, "emails", "email", "ana@x.example", "shown", "Ana@x.example", "principal_id", w.ana, "is_primary", 1, "proven_by", "admin", "created_at", now)
	d.ins(t, "emails", "email", "ana@y.example", "shown", "ana@y.example", "principal_id", w.ana, "is_primary", 0, "proven_by", "admin", "created_at", now)
	d.ins(t, "identities", "issuer", "https://login.example", "subject", "17", "principal_id", w.ana, "created_at", now)
	d.ins(t, "tokens", "token_hash", i32("text ana"), "token_id", i16("token ana"), "principal_id", w.ana, "scope", "null", "label", "", "created_by", w.ana, "created_at", now, "expires_at", now+7*day)
	d.ins(t, "tokens", "token_hash", i32("text run"), "token_id", i16("token run"), "principal_id", w.agent, "parent_id", i16("token ana"), "scope", "[]", "label", "model=x run=812", "created_by", w.ana, "created_at", now, "expires_at", now+day)
	d.ins(t, "ssh_keys", "fingerprint", i32("key"), "key_id", i16("key"), "principal_id", w.ana, "token_id", i16("token ana"), "public_key", []byte("k"), "scope", "null", "label", "laptop", "created_at", now, "expires_at", now+366*day)
	d.ins(t, "trusts", "trust_id", i16("trust"), "principal_id", w.runner, "issuer", "https://ci.example", "claims", "{}", "scope", "[]", "created_by", w.ana, "created_at", now)
	d.ins(t, "grants", "principal_id", acme, "scope", fmt.Sprintf("repo:%x", w.shop), "right_name", "land", "pattern", "refs/heads/*", "created_by", w.ana, "created_at", now)
	d.ins(t, "limits", "principal_id", w.ana, "name", "open_drafts", "value", 5000)
	d.ins(t, "signing_keys", "public_key", "ssh-ed25519 AAAA", "valid_from", now)
	d.ins(t, "signing_keys", "public_key", "ssh-ed25519 BBBB", "valid_from", now-day, "valid_until", now)
	// a server, a repository, its home and its first import job
	d.ins(t, "servers", "server_id", i16("server"), "name", "one", "addr", "", "cert_sha256", i32("cert"), "release", 1, "disk_free", 1<<40, "started_at", now, "lease_until", now+15e6)
	d.ins(t, "pools", "pool_id", w.pool, "salt_key", i32("salt"), "created_at", now)
	repo := func(r []byte, owner string, from any) {
		d.ins(t, "repos", "repo_id", r, "pool_id", w.pool, "owner", owner, "name", "shop", "visibility", "private", "default_branch", "refs/heads/main", "forked_from", from, "mode", "normal", "move_no", 0, "event_no", 0, "event_shown", 0, "created_at", now)
		d.ins(t, "homes", "repo_id", r, "server_id", i16("server"), "epoch", 1, "read_copies", 0)
		d.ins(t, "ref_rules", "repo_id", r, "pattern", "refs/heads/main", "check_name", "", "on_result", 0, "created_by", w.ana, "created_at", now)
		d.event(t, r, "repo", nil, w.ana, `{"change":"created"}`)
	}
	repo(w.shop, "acme", nil)
	d.ins(t, "ref_rules", "repo_id", w.shop, "pattern", "refs/heads/main", "check_name", "test", "on_result", 1, "created_by", w.ana, "created_at", now)
	d.ins(t, "path_rules", "repo_id", w.shop, "pattern", "refs/heads/main", "path", []byte("docs"), "principal_id", acme, "created_by", w.ana, "created_at", now)
	d.ins(t, "access_changes", "change_id", i16("ac"), "created_at", now, "principal_id", w.ana, "repo_id", w.shop, "operation", "rule_set", "input", "{}")
	d.ins(t, "jobs", "job_key", "expire", "kind", "expire", "payload", "{}", "run_after", now, "lease_until", 0, "attempts", 0)
	// history: c1, c2 on main, an annotated tag that names a tag, a kept git tree
	w.c1 = d.cs(t, w.pool, "c1", nil, 7, 1, "a.txt")
	w.c2 = d.cs(t, w.pool, "c2", w.c1, 7, 2, "b.txt")
	d.ins(t, "git_trees", "pool_id", w.pool, "git_id", i20("odd"), "data", []byte("raw"))
	for i, target := range []any{nil, i32("tag", 0)} {
		d.ins(t, "tags", "pool_id", w.pool, "tag_id", i32("tag", i), "git_id", i20("tag", i), "changeset_id", w.c1, "target_tag_id", target, "tail", []byte("tag v1\n"), "created_at", now)
	}
	d.move(t, w.shop, w.pool, "refs/heads/main", nil, w.c1, 7, 1, w.ana, "import", nil)
	d.move(t, w.shop, w.pool, "refs/heads/main", w.c1, w.c2, 7, 2, w.ana, "git", nil)
	no := d.one(t, takeNumbers, w.shop)
	d.ins(t, "refs", "repo_id", w.shop, "name", "refs/tags/v1", "pool_id", w.pool, "changeset_id", w.c1, "tag_id", i32("tag", 1), "move_no", no)
	d.ins(t, "ref_moves", "repo_id", w.shop, "move_no", no, "ref", "refs/tags/v1", "new_id", w.c1, "new_tag_id", i32("tag", 1), "forced", 0, "principal_id", w.ana, "via", "ref_set", "request_key", "rel-1", "created_at", now)
	d.do(t, show, w.shop, d.event(t, w.shop, "ref", no, w.ana, "{}"))
	// a fork: refs, reached and moves are copied
	repo(w.fork, "ana", w.shop)
	d.do(t, `INSERT INTO refs SELECT $1, name, pool_id, changeset_id, tag_id, 1 FROM refs WHERE repo_id=$2 AND name='refs/heads/main'`, w.fork, w.shop)
	d.do(t, `INSERT INTO reached SELECT $1, chain_id, depth FROM reached WHERE repo_id=$2`, w.fork, w.shop)
	d.one(t, takeNumbers, w.fork)
	d.ins(t, "ref_moves", "repo_id", w.fork, "move_no", 1, "ref", "refs/heads/main", "new_id", w.c2, "forced", 0, "principal_id", w.ana, "via", "fork", "created_at", now)
	d.event(t, w.fork, "ref", 1, w.ana, "{}")
	d.do(t, show, w.fork, 2)
	// the import that brought the history has ended; one of the fork runs, with its job
	d.ins(t, "imports", "repo_id", w.shop, "url", "https://old.example/shop.git", "principal_id", w.ana, "token_id", i16("token ana"), "state", "done", "report", `{"result":"done"}`, "started_at", now, "finished_at", now)
	d.ins(t, "imports", "repo_id", w.fork, "url", "https://old.example/fork.git", "credential", []byte("sealed"), "principal_id", w.ana, "state", "running", "progress", `{"phase":"fetch"}`, "started_at", now)
	d.ins(t, "jobs", "job_key", fmt.Sprintf("import/%x", w.fork), "kind", "import", "repo_id", w.fork, "payload", "{}", "run_after", now, "lease_until", now+300e6, "attempts", 1)
	// a draft on c1 in the fork, with its verified account, an upload, and a change name in the target
	w.src = d.cs(t, w.pool, "src", w.c1, 8, 2, "c.txt")
	origin := func(c, r []byte, via string) {
		d.ins(t, "origins", "pool_id", w.pool, "changeset_id", c, "repo_id", r, "principal_id", w.agent, "token_id", i16("token run"), "acting_for", "model=x run=812", "via", via, "created_at", now)
	}
	draft := func(r, c []byte) {
		d.ins(t, "drafts", "repo_id", r, "changeset_id", c, "pool_id", w.pool, "principal_id", w.agent, "created_at", now, "expires_at", now+14*day)
	}
	origin(w.src, w.fork, "mcp")
	draft(w.fork, w.src)
	d.ins(t, "uploads", "repo_id", w.fork, "content_id", i32("content", "src"), "principal_id", w.agent, "pool_id", w.pool, "expires_at", now+day)
	if d.one(t, readable, w.pool, w.src, w.fork, now) != "1" || len(d.rows(t, readable, w.pool, w.src, w.shop, now)) != 0 {
		t.Fatal("readable is wrong")
	}
	// land from the fork: rebased onto c2, refused for the missing check, tested, landed
	w.land = d.cs(t, w.pool, "land", w.c2, 7, 3, "c.txt")
	origin(w.land, w.shop, "land")
	draft(w.shop, w.land)
	d.ins(t, "rewrites", "repo_id", w.shop, "changeset_id", w.land, "from_id", w.src, "pool_id", w.pool, "how", "rebase", "onto_id", w.c2, "principal_id", w.agent, "merged_files", 0, "resolved_files", 0, "created_at", now)
	d.ins(t, "changes", "repo_id", w.shop, "change_id", i16("change"), "label", "I0123", "target", "main", "versions", 1, "created_at", now)
	d.ins(t, "change_versions", "repo_id", w.shop, "change_id", i16("change"), "version", 1, "changeset_id", w.land, "pool_id", w.pool)
	if d.one(t, gate, w.shop, "refs/heads/main", w.land, w.pool) != "test" {
		t.Fatal("gate: the check should be missing")
	}
	d.ins(t, "checks", "repo_id", w.shop, "changeset_id", w.land, "name", "test", "pool_id", w.pool, "state", "requested", "output", "", "requested_by", w.agent, "requested_at", now, "lease_until", 0, "attempts", 0, "updated_at", now)
	d.event(t, w.shop, "check", nil, w.agent, "{}")
	if got := d.one(t, claim, w.shop, "test", now, i16("token runner"), now+60e6); !strings.HasPrefix(got, fmt.Sprintf("%x|1|", w.land[:3])) {
		t.Fatalf("%s: claim gave %s", d.name, got)
	}
	if len(d.rows(t, claim, w.shop, "test", now, i16("token runner"), now+60e6)) != 0 {
		t.Fatal("claimed twice")
	}
	if len(d.rows(t, claim, w.shop, "test", now+61e6, i16("token two"), now+200e6)) != 1 || len(d.rows(t, claim, w.shop, "test", now+201e6, i16("token 3"), now+400e6)) != 0 {
		t.Fatal("a lost claim must be given out once more and not twice")
	}
	for _, r := range []struct {
		tok     string
		attempt int
		rows    int
	}{
		{"token runner", 0, 0}, // the first runner lost the job
		{"token two", 1, 0},    // it names the job of the first
		{"token two", 2, 1},
	} {
		if n := len(d.rows(t, report, w.shop, w.land, "test", w.pool, "pass", "ok", now+62e6, w.runner, i16(r.tok), now, r.attempt)); n != r.rows {
			t.Fatalf("%s: report of %s for attempt %d gave %d rows", d.name, r.tok, r.attempt, n)
		}
	}
	if len(d.rows(t, gate, w.shop, "refs/heads/main", w.land, w.pool)) != 0 {
		t.Fatal("gate: nothing should be missing")
	}
	mv := d.move(t, w.shop, w.pool, "refs/heads/main", w.c2, w.land, 7, 3, w.agent, "land", "k1")
	for _, s := range [][]byte{w.src, w.land} {
		d.ins(t, "landed", "repo_id", w.shop, "ref", "refs/heads/main", "source_id", s, "landed_id", w.land, "move_no", mv)
	}
	d.do(t, `UPDATE changes SET landed_id=$2 WHERE repo_id=$1 AND change_id=$3`, w.shop, w.land, i16("change"))
	d.do(t, `DELETE FROM drafts WHERE repo_id=$1 AND changeset_id=$2`, w.shop, w.land)
	d.bad(t, "same request_key again", `INSERT INTO ref_moves (repo_id,move_no,ref,forced,principal_id,via,request_key,created_at) VALUES ($1,99,'refs/heads/main',0,$2,'land','k1',1)`, w.shop, w.agent)
	// a mirror, a snapshot, a second copy
	d.ins(t, "follows", "repo_id", w.shop, "direction", "out", "url", "https://forge.example/a/b", "principal_id", w.ana, "state", "running", "failures", 0, "pushed_move", 0, "last_try_at", 0, "skipped", "[]", "created_at", now)
	d.ins(t, "snapshots", "snapshot_id", i16("snap"), "repo_id", w.shop, "pool_id", w.pool, "kind", "copy", "epoch", 1, "event_no", 1, "removal_no", 0, "files", "{}", "bytes", 1, "created_at", now)
	d.ins(t, "copies", "repo_id", w.shop, "server_id", i16("server 2"), "ready", 1, "created_at", now)
	// an LFS object: the pointer is a content of a draft, the bytes are another content
	w.other = d.cs(t, w.pool, "other", w.c2, 9, 3, "logo.psd")
	draft(w.shop, w.other)
	obj := i32("content", "big")
	d.ins(t, "contents", "pool_id", w.pool, "content_id", obj, "git_id", i20("big"), "size", 12345, "file_name", "x", "stored_size", 12345, "created_at", now)
	d.ins(t, "lfs_pointers", "pool_id", w.pool, "content_id", i32("content", "other"), "oid", obj, "size", 12345)
	d.ins(t, "lfs_objects", "repo_id", w.shop, "oid", obj, "pool_id", w.pool, "principal_id", w.ana, "created_at", now)
	if d.one(t, lfsRead, w.shop, obj) != "12345" {
		t.Fatal("lfs object is not readable")
	}
	d.do(t, `INSERT INTO lfs_objects SELECT $1, oid, pool_id, $1, $2 FROM lfs_objects WHERE repo_id=$3`, w.fork, now, w.shop)
	if len(d.rows(t, lfsRead, w.fork, obj)) != 0 {
		t.Fatal("the fork has no pointer to the object")
	}
	// a removal of the content of c2: block, prepare, switch
	rem := i16("removal")
	d.ins(t, "removals", "removal_id", rem, "case_id", i16("case"), "pool_id", w.pool, "state", "running", "phase", "switch", "whole_repo", 0, "request", []byte("{}"), "reason", "ticket", "created_by", w.ana, "created_at", now)
	d.ins(t, "removal_targets", "removal_id", rem, "kind", "content", "target_id", i32("content", "c2"), "pool_id", w.pool, "replacement", i32("content", "c2 masked"))
	d.ins(t, "removal_prints", "print_id", i16("print"), "removal_id", rem, "pool_id", w.pool, "key", i32("pk"), "length", 20, "roll", id(8, "roll"), "mac", i32("mac"))
	d.ins(t, "removal_repos", "removal_id", rem, "repo_id", w.shop, "old_mode", "normal", "state", "built")
	d.ins(t, "contents", "pool_id", w.pool, "content_id", i32("content", "c2 masked"), "git_id", i20("masked"), "size", 9, "file_name", "y", "stored_size", 9, "created_at", now)
	d.ins(t, "trees", "pool_id", w.pool, "tree_id", i32("tree", "c2 masked"), "git_id", i20("tree masked"), "base_id", i32("tree", "c1"), "base_depth", 1, "data", []byte("difference"))
	d.ins(t, "removal_rewrites", "removal_id", rem, "object_id", w.c2, "kind", "commit", "new_git_id", i20("c2 new"), "new_tree_id", i32("tree", "c2 masked"), "record", []byte("record"), "tail_salt", i16("s"))
	d.do(t, `INSERT INTO retired_git_ids SELECT c.pool_id, c.git_id, 'commit', c.changeset_id, x.removal_id FROM removal_rewrites x JOIN changesets c ON c.pool_id=$1 AND c.changeset_id=x.object_id WHERE x.removal_id=$2`, w.pool, rem)
	d.do(t, `INSERT INTO erased SELECT $1, object_id, removal_id, record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt FROM removal_rewrites WHERE removal_id=$2 AND record IS NOT NULL`, w.pool, rem)
	d.do(t, `UPDATE changesets SET git_id=(SELECT new_git_id FROM removal_rewrites WHERE removal_id=$2 AND object_id=changeset_id), tree_id=(SELECT new_tree_id FROM removal_rewrites WHERE removal_id=$2 AND object_id=changeset_id)
	  WHERE pool_id=$1 AND changeset_id IN (SELECT object_id FROM removal_rewrites WHERE removal_id=$2)`, w.pool, rem)
	d.do(t, `UPDATE changeset_files SET content_id=$3 WHERE pool_id=$1 AND content_id=$2`, w.pool, i32("content", "c2"), i32("content", "c2 masked"))
	d.do(t, `UPDATE changeset_trees SET tree_id=$3 WHERE pool_id=$1 AND tree_id=$2`, w.pool, i32("tree", "c2"), i32("tree", "c2 masked"))
	d.do(t, `DELETE FROM contents WHERE pool_id=$1 AND content_id=$2`, w.pool, i32("content", "c2"))
	d.do(t, `DELETE FROM trees WHERE pool_id=$1 AND tree_id=$2`, w.pool, i32("tree", "c2"))
	d.do(t, `UPDATE repos SET removal_no = removal_no + 1 WHERE pool_id=$1`, w.pool)
	d.event(t, w.shop, "removal", nil, w.ana, "{}")
	if got := d.rows(t, `SELECT kind FROM git_ids WHERE pool_id=$1 AND git_id=$2`, w.pool, i20("cs", "c2")); len(got) != 0 {
		t.Fatal("the old git id is still in git_ids")
	}
	if got := d.one(t, `SELECT c.git_id FROM retired_git_ids r JOIN changesets c ON c.pool_id=r.pool_id AND c.changeset_id=r.native_id WHERE r.pool_id=$1 AND r.git_id=$2`, w.pool, i20("cs", "c2")); got != fmt.Sprintf("%x", i20("c2 new")[:3]) {
		t.Fatal("lookup of the old git id is wrong")
	}
	return
}

// TestFill puts at least one row into every table and gives the same rows in both databases.
func TestFill(t *testing.T) {
	var all [2]string
	for i, d := range both(t) {
		fill(t, d)
		_, tables := catalog(t, d)
		for _, n := range tables {
			r := d.rows(t, "SELECT * FROM "+n)
			if len(r) == 0 {
				t.Errorf("%s: no row in %s", d.name, n)
			}
			x := map[string]bool{}
			for _, s := range r {
				x[s] = true
			}
			all[i] += fmt.Sprintln(n, len(r), x)
		}
		t.Logf("%s: events of the shop: %v", d.name, d.rows(t, `SELECT event_no, kind, move_no FROM events WHERE repo_id=$1 ORDER BY event_no`, i16("shop")))
		t.Logf("%s: shop: %s", d.name, d.one(t, `SELECT move_no, event_no, event_shown, removal_no FROM repos WHERE repo_id=$1`, i16("shop")))
	}
	if all[0] != all[1] {
		t.Errorf("rows differ:\n%s\n%s", all[0], all[1])
	}
}

// TestLife: collect a draft, split the pool, purge a repository and the pool.
func TestLife(t *testing.T) {
	for _, d := range both(t) {
		w := fill(t, d)
		// the collector may not delete what a ref, a draft or a child names
		d.bad(t, "delete a changeset with a ref", `DELETE FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, w.pool, w.land)
		// a changeset that only a draft holds; its LFS pointer, tags, checks, change version and rewrite go with it
		x := d.cs(t, w.pool, "x", w.c2, 10, 3, "x")
		d.ins(t, "checks", "repo_id", w.shop, "changeset_id", x, "name", "test", "pool_id", w.pool, "state", "pass", "output", "", "requested_at", now, "lease_until", 0, "attempts", 0, "updated_at", now)
		d.ins(t, "rewrites", "repo_id", w.shop, "changeset_id", x, "from_id", w.src, "pool_id", w.pool, "how", "pick", "onto_id", w.c2, "principal_id", w.ana, "merged_files", 0, "resolved_files", 0, "created_at", now)
		d.ins(t, "changes", "repo_id", w.shop, "change_id", i16("x"), "label", "", "target", "", "versions", 1, "created_at", now)
		d.ins(t, "change_versions", "repo_id", w.shop, "change_id", i16("x"), "version", 1, "changeset_id", x, "pool_id", w.pool)
		for i, target := range []any{nil, i32("xtag", 0)} {
			d.ins(t, "tags", "pool_id", w.pool, "tag_id", i32("xtag", i), "git_id", i20("xtag", i), "changeset_id", x, "target_tag_id", target, "tail", []byte("tag x\n"), "created_at", now)
		}
		d.do(t, `DELETE FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, w.pool, x)
		for _, n := range []string{"checks", "rewrites", "change_versions", "tags", "changeset_files", "changeset_trees", "changeset_parents"} {
			if got := d.one(t, `SELECT count(*) FROM `+n+` WHERE changeset_id=$1`, x); got != "0" {
				t.Errorf("%s: %s kept %s rows of a deleted changeset", d.name, n, got)
			}
		}
		// split: the fork leaves the pool. y was a draft of the fork that expired; the shop still has it, so it stays in the old pool,
		// and so do the fork's rows in checks, rewrites and change_versions.
		y := d.cs(t, w.pool, "y", w.c2, 11, 3, "y")
		d.ins(t, "drafts", "repo_id", w.shop, "changeset_id", y, "pool_id", w.pool, "principal_id", w.ana, "created_at", now, "expires_at", now+day)
		d.ins(t, "rewrites", "repo_id", w.fork, "changeset_id", y, "from_id", w.src, "pool_id", w.pool, "how", "pick", "onto_id", w.c2, "principal_id", w.ana, "merged_files", 0, "resolved_files", 0, "created_at", now)
		// dropped by a forced push: a draft that counts for nobody
		d.do(t, `INSERT INTO drafts (repo_id,changeset_id,pool_id,created_at,expires_at) SELECT $1, changeset_id, pool_id, $2, $3 FROM changesets WHERE pool_id=$4 AND chain_id=11 AND depth>2 AND depth<=3
		  ON CONFLICT (repo_id, changeset_id) DO UPDATE SET expires_at=excluded.expires_at WHERE drafts.expires_at<excluded.expires_at`, w.shop, now, now+14*day, w.pool)
		if got := d.one(t, `SELECT count(*) FROM drafts WHERE repo_id=$1 AND changeset_id=$2 AND principal_id IS NOT NULL AND expires_at=$3`, w.shop, y, now+14*day); got != "1" {
			t.Errorf("%s: a dropped changeset must keep the account of its draft and get the later date", d.name)
		}
		np := i16("new pool")
		d.do(t, `INSERT INTO pools SELECT $1, pool_id, salt_key, $2 FROM pools WHERE pool_id=$3`, np, now, w.pool)
		reach := `(SELECT changeset_id FROM changesets c WHERE c.pool_id=$2 AND (EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$3 AND h.chain_id=c.chain_id AND h.depth>=c.depth) OR EXISTS (SELECT 1 FROM drafts x WHERE x.repo_id=$3 AND x.changeset_id=c.changeset_id)))`
		d.do(t, `INSERT INTO contents SELECT $1, content_id, git_id, size, file_name, stored_size, created_at FROM contents WHERE pool_id=$2 AND (content_id IN (SELECT content_id FROM changeset_files WHERE pool_id=$2 AND changeset_id IN `+reach+`) OR content_id IN (SELECT oid FROM lfs_objects WHERE repo_id=$3) OR content_id IN (SELECT content_id FROM uploads WHERE repo_id=$3))`, np, w.pool, w.fork)
		d.do(t, `INSERT INTO trees SELECT $1, tree_id, git_id, base_id, base_depth, data FROM trees WHERE pool_id=$2`, np, w.pool)
		d.do(t, `INSERT INTO changesets SELECT $1, changeset_id, tail, git_tree_fix, git_id, tree_id, generation, chain_id, depth, committed_at, created_at FROM changesets WHERE pool_id=$2 AND changeset_id IN `+reach, np, w.pool, w.fork)
		d.do(t, `INSERT INTO tags SELECT $1, tag_id, git_id, changeset_id, target_tag_id, tail, created_at FROM tags WHERE pool_id=$2 AND changeset_id IN `+reach, np, w.pool, w.fork)
		// a move changed the chain of src after it was copied
		d.do(t, `UPDATE changesets SET chain_id=12 WHERE pool_id=$1 AND changeset_id=$2`, w.pool, w.src)
		if n := d.do(t, `UPDATE changesets SET chain_id=(SELECT o.chain_id FROM changesets o WHERE o.pool_id=$2 AND o.changeset_id=changesets.changeset_id)
		  WHERE pool_id=$1 AND chain_id<>(SELECT o.chain_id FROM changesets o WHERE o.pool_id=$2 AND o.changeset_id=changesets.changeset_id)`, np, w.pool); n != 1 {
			t.Errorf("%s: %d chains brought up to date, want 1", d.name, n)
		}
		d.bad(t, "split with a rewrites row of another's draft", `UPDATE repos SET pool_id=$1 WHERE repo_id=$2`, np, w.fork)
		for _, n := range []string{"rewrites", "change_versions", "checks"} {
			d.do(t, `DELETE FROM `+n+` WHERE repo_id=$1 AND NOT EXISTS (SELECT 1 FROM changesets c WHERE c.pool_id=$2 AND c.changeset_id=`+n+`.changeset_id)`, w.fork, np)
		}
		d.do(t, `UPDATE repos SET pool_id=$1 WHERE repo_id=$2`, np, w.fork)
		t.Logf("%-8s split: refs, drafts, uploads, lfs_objects of the fork are now in %v", d.name, d.rows(t, `SELECT pool_id FROM refs WHERE repo_id=$1 UNION SELECT pool_id FROM drafts WHERE repo_id=$1 UNION SELECT pool_id FROM uploads WHERE repo_id=$1 UNION SELECT pool_id FROM lfs_objects WHERE repo_id=$1`, w.fork))
		// the block list goes along, or a removed secret could come back through the new pool
		for _, q := range []string{
			`INSERT INTO removal_targets SELECT removal_id, kind, target_id, $1, replacement FROM removal_targets WHERE pool_id=$2`,
			`INSERT INTO retired_git_ids SELECT $1, git_id, kind, native_id, removal_id FROM retired_git_ids WHERE pool_id=$2`,
			`INSERT INTO erased SELECT $1, object_id, removal_id, record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt FROM erased WHERE pool_id=$2 AND object_id IN (SELECT changeset_id FROM changesets WHERE pool_id=$1 UNION SELECT tag_id FROM tags WHERE pool_id=$1)`,
			`INSERT INTO lfs_pointers SELECT $1, content_id, oid, size FROM lfs_pointers WHERE pool_id=$2 AND content_id IN (SELECT content_id FROM contents WHERE pool_id=$1)`} {
			d.do(t, q, np, w.pool)
		}
		d.do(t, `INSERT INTO removal_prints (print_id, removal_id, pool_id, repo_id, key, length, roll, mac) SELECT $1, removal_id, $2, repo_id, key, length, roll, mac FROM removal_prints WHERE pool_id=$3`, i16("print 2"), np, w.pool)
		for _, n := range []string{"removal_targets", "retired_git_ids", "removal_prints"} {
			if got := d.one(t, `SELECT count(*) FROM `+n+` WHERE pool_id=$1`, np); got == "0" {
				t.Errorf("%s: no %s in the new pool", d.name, n)
			}
		}
		// purge the shop: everything that carries the repository, repos last, then the pool
		for _, n := range []string{"events", "checks", "landed", "ref_moves", "refs", "reached", "drafts", "uploads", "lfs_objects", "change_versions", "changes", "rewrites", "follows", "imports", "ref_rules", "path_rules", "snapshots", "repos"} {
			x := ""
			if n == "snapshots" {
				x = " AND kind<>'base'" // the forks still borrow from it
			}
			d.do(t, `DELETE FROM `+n+` WHERE repo_id=$1`+x, w.shop)
		}
		for _, n := range []string{"homes", "copies"} {
			if len(d.rows(t, `SELECT 1 FROM `+n+` WHERE repo_id=$1`, w.shop)) != 0 {
				t.Errorf("%s: %s kept its row", d.name, n)
			}
		}
		for g := 3; g > 0; g-- {
			d.do(t, `DELETE FROM changesets WHERE pool_id=$1 AND generation=$2`, w.pool, g)
		}
		d.do(t, `DELETE FROM trees WHERE pool_id=$1 AND base_id IS NOT NULL`, w.pool)
		for _, n := range []string{"trees", "contents", "git_trees"} {
			d.do(t, `DELETE FROM `+n+` WHERE pool_id=$1`, w.pool)
		}
		d.bad(t, "delete the pool with a row left in erased", `DELETE FROM pools WHERE pool_id=$1`, w.pool)
		d.do(t, `DELETE FROM erased WHERE pool_id=$1`, w.pool) // collect does it with each object
		d.do(t, `DELETE FROM pools WHERE pool_id=$1`, w.pool)
		if d.lite {
			if r := d.rows(t, `PRAGMA foreign_key_check`); len(r) != 0 {
				t.Errorf("foreign_key_check: %v", r)
			}
		}
	}
}
