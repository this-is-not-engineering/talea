package store_test

// Convert (internal/gitcopy) against this store: every git id that the rows
// give equals the original.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

var bg = context.Background()

var owner = &access.Caller{Principal: format.RowID{7}, For: format.RowID{7}, TokenID: format.RowID{8}}

// world is one database with its store.
type world struct {
	t   testing.TB
	db  *db.DB
	s   *store.Store
	dsn string
	dir string
}

func openWorld(t testing.TB, dsn, dir string) *world {
	t.Helper()
	d, err := db.Open(bg, dsn)
	ok(t, err)
	t.Cleanup(func() { d.Close() })
	return &world{t: t, db: d, s: store.New(d, dir), dsn: dsn, dir: dir}
}

func eachWorld(t *testing.T, f func(t *testing.T, newWorld func(t *testing.T) *world)) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		used := false
		f(t, func(t *testing.T) *world {
			if used {
				t.Fatal("one database for each subtest")
			}
			used = true
			w := openWorld(t, dsn, t.TempDir())
			w.exec(`INSERT INTO principals (principal_id, kind, name, display, created_at) VALUES ($1,'person','ana','',0)`, owner.Principal[:])
			return w
		})
	})
}

func ok(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (w *world) exec(stmt string, args ...any) {
	w.t.Helper()
	ok(w.t, w.db.Tx(bg, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(bg, stmt, args...)
		return err
	}))
}

// repo makes a repository, in a new pool if pool is zero.
func (w *world) repo(name string, pool format.RowID) (repo, in format.RowID) {
	w.t.Helper()
	ok(w.t, w.db.Tx(bg, func(tx *sql.Tx) (err error) {
		if pool == (format.RowID{}) {
			if pool, err = store.InsertPool(bg, tx); err != nil {
				return err
			}
		}
		repo, err = store.InsertRepo(bg, tx, store.RepoRow{Pool: pool, Owner: "ana", Name: name, Visibility: "private", DefaultBranch: "refs/heads/main"})
		return err
	}))
	return repo, pool
}

// verify runs every rule for rows and bytes.
func (w *world) verify() {
	w.t.Helper()
	sum, err := w.s.Verify(bg, false, func(f store.Fault) { w.t.Errorf("verify: %+v", f) })
	ok(w.t, err)
	if sum.Faults != 0 {
		w.t.Fatalf("%d faults", sum.Faults)
	}
}

func (w *world) query(stmt string, args ...any) (out []string) {
	w.t.Helper()
	rows, err := w.db.Read.QueryContext(bg, stmt, args...)
	ok(w.t, err)
	defer rows.Close()
	cols, err := rows.Columns()
	ok(w.t, err)
	for rows.Next() {
		values := make([]any, len(cols))
		for i := range values {
			values[i] = new([]byte)
		}
		ok(w.t, rows.Scan(values...))
		var line []string
		for _, v := range values {
			if b := *v.(*[]byte); b == nil {
				line = append(line, "-")
			} else {
				line = append(line, hex.EncodeToString(b))
			}
		}
		out = append(out, strings.Join(line, " "))
	}
	ok(w.t, rows.Err())
	return out
}

// rows is everything that a conversion writes, without chain_id, times, file
// names and the ids of repository and pool.
func (w *world) rows() map[string][]string {
	out := map[string][]string{}
	for table, columns := range map[string]string{
		"contents":          "content_id, git_id, size, stored_size",
		"lfs_pointers":      "content_id, oid, size",
		"changesets":        "changeset_id, git_id, tree_id, tail, git_tree_fix, generation, depth, committed_at",
		"changeset_parents": "changeset_id, position, parent_id",
		"changeset_files":   "changeset_id, path, mode, content_id, submodule_id",
		"changeset_trees":   "changeset_id, tree_id",
		"trees":             "tree_id, git_id, base_id, base_depth, data",
		"git_trees":         "git_id, data",
		"tags":              "tag_id, git_id, changeset_id, target_tag_id, tail",
		"drafts":            "changeset_id, principal_id",
		"origins":           "changeset_id",
	} {
		lines := w.query("SELECT " + columns + " FROM " + table)
		slices.Sort(lines)
		out[table] = lines
	}
	return out
}

func sameRows(t testing.TB, got, want map[string][]string) {
	t.Helper()
	for _, table := range slices.Sorted(maps.Keys(want)) {
		if !slices.Equal(got[table], want[table]) {
			t.Errorf("table %s: %d rows, want %d, or other values", table, len(got[table]), len(want[table]))
		}
	}
}

// source is a bare git repository that a test writes into.
type source struct {
	dir  string
	all  []format.GitID // every object that was added
	tips []format.GitID
}

func newSource(t testing.TB) *source {
	t.Helper()
	dir := t.TempDir()
	taltest.Git(t, dir, "init", "-q", "--bare", "--template=", ".")
	ok(t, os.MkdirAll(dir+"/objects/pack", 0o700))
	return &source{dir: dir}
}

// write adds, as one pack, the objects that fill makes.
func (s *source) write(t testing.TB, fill func(add func(kind string, data []byte) format.GitID)) {
	t.Helper()
	ok(t, gitcopy.WritePack(bg, s.dir, func(add gitcopy.Add) error {
		var failed error
		fill(func(kind string, data []byte) format.GitID {
			id, err := add(kind, int64(len(data)), bytes.NewReader(data))
			failed = errors.Join(failed, err)
			s.all = append(s.all, id)
			return id
		})
		return failed
	}))
}

// reachable is what git lists below the tips: commits, tags, trees and files.
func (s *source) reachable(t testing.TB, tips []format.GitID) []string {
	t.Helper()
	args := []string{"rev-list", "--objects", "--no-object-names"}
	for _, id := range tips {
		args = append(args, id.String())
	}
	out := strings.Fields(taltest.Git(t, s.dir, args...))
	slices.Sort(out)
	return slices.Compact(out)
}

// fromRows computes, from the native rows alone, every git object below the
// changesets and tags of the pool, and gives their ids.
func (w *world) fromRows(repo, pool format.RowID) []string {
	t := w.t
	t.Helper()
	seen := map[string]bool{}
	check := func(want []byte, kind string, body []byte) {
		t.Helper()
		if got := format.GitHash(kind, body); !bytes.Equal(got[:], want) {
			t.Errorf("%s %x: the rows give %s", kind, want, got)
		}
		seen[hex.EncodeToString(want)] = true
	}
	blob := func(content format.ID, want format.GitID) {
		if seen[want.String()] {
			return
		}
		r, _, err := w.s.OpenContent(bg, repo, pool, content)
		ok(t, err)
		defer r.Close()
		data, err := io.ReadAll(r)
		ok(t, err)
		check(want[:], "blob", data)
		if sum, _ := format.HashContent(data); sum != content {
			t.Errorf("content %s has other bytes", content)
		}
	}
	// A received tree is walked by its bytes: it can name a tree without files,
	// which is no directory of ours.
	var raw func(id format.GitID)
	raw = func(id format.GitID) {
		if seen[id.String()] {
			return
		}
		var data []byte
		if id != format.GitHash("tree", nil) {
			var err error
			data, err = w.s.GitTreeBytes(bg, pool, id)
			ok(t, err)
		}
		check(id[:], "tree", data)
		entries, err := format.ParseTree(data)
		ok(t, err)
		for _, e := range entries {
			if e.Mode == format.ModeDir {
				raw(e.Git)
			}
		}
	}
	var tree func(id format.ID)
	tree = func(id format.ID) {
		nodes, err := w.s.ReadTrees(bg, pool, []format.ID{id})
		ok(t, err)
		n := nodes[0]
		git := n.GitID()
		if seen[git.String()] {
			return
		}
		for _, e := range n.Entries {
			switch {
			case e.Mode >= format.ModeDir:
				tree(e.ID)
			case e.Mode != format.ModeSubmodule:
				blob(e.ID, e.Git)
			}
		}
		if n.Received == nil {
			check(git[:], "tree", n.StandardTree())
			return
		}
		data, err := w.s.GitTreeBytes(bg, pool, git)
		ok(t, err)
		check(git[:], "tree", data)
		entries, err := format.ParseTree(data)
		ok(t, err)
		for _, e := range entries {
			if e.Mode == format.ModeDir {
				raw(e.Git) // done already if it is an entry of ours
			}
		}
	}

	rows, err := w.db.Read.QueryContext(bg, `SELECT c.changeset_id, c.git_id, c.tail, COALESCE(c.git_tree_fix, t.git_id), c.tree_id
		FROM changesets c JOIN trees t ON t.pool_id=c.pool_id AND t.tree_id=c.tree_id WHERE c.pool_id=$1`, pool[:])
	ok(t, err)
	defer rows.Close()
	type changeset struct{ id, git, tail, root, tree []byte }
	var all []changeset
	for rows.Next() {
		var c changeset
		ok(t, rows.Scan(&c.id, &c.git, &c.tail, &c.root, &c.tree))
		all = append(all, c)
	}
	ok(t, rows.Err())
	rows.Close()
	for _, c := range all {
		var parents []format.GitID
		for _, line := range w.query(`SELECT p.git_id FROM changeset_parents e JOIN changesets p
			ON p.pool_id=e.pool_id AND p.changeset_id=e.parent_id WHERE e.pool_id=$1 AND e.changeset_id=$2 ORDER BY e.position`, pool[:], c.id) {
			var git format.GitID
			ok(t, git.UnmarshalText([]byte(line)))
			parents = append(parents, git)
		}
		check(c.git, "commit", format.CommitBytes(format.GitID(c.root), parents, c.tail))
		tree(format.ID(c.tree))
		if nodes, err := w.s.ReadTrees(bg, pool, []format.ID{format.ID(c.tree)}); err != nil || nodes[0].GitID() != format.GitID(c.root) {
			t.Errorf("commit %x: its tree has another git id than the commit names (%v)", c.git, err)
		}
	}
	for _, line := range w.query(`SELECT g.git_id, g.tail, CASE WHEN g.target_tag_id IS NULL THEN c.git_id ELSE x.git_id END,
		g.target_tag_id FROM tags g JOIN changesets c ON c.pool_id=g.pool_id AND c.changeset_id=g.changeset_id
		LEFT JOIN tags x ON x.pool_id=g.pool_id AND x.tag_id=g.target_tag_id WHERE g.pool_id=$1`, pool[:]) {
		f := strings.Fields(line)
		git, _ := hex.DecodeString(f[0])
		tail, _ := hex.DecodeString(f[1])
		var target format.GitID
		ok(t, target.UnmarshalText([]byte(f[2])))
		kind := format.TargetChangeset
		if f[3] != "-" {
			kind = format.TargetTag
		}
		check(git, "tag", format.TagBytes(target, kind, tail))
	}
	return slices.Sorted(maps.Keys(seen))
}

func convert(w *world, repo format.RowID, src *source, batch, workers int) (map[format.GitID]format.ID, gitcopy.Report, error) {
	return gitcopy.Convert(bg, w.s, repo, src.dir, src.all, src.tips, gitcopy.ConvertOptions{Batch: batch, Workers: workers})
}

// The repository with odd objects from which format-vectors.json was made: the
// import gives its native ids.
func TestConvertVectors(t *testing.T) {
	type hexBytes []byte
	unhex := func(s string) hexBytes {
		b, err := hex.DecodeString(s)
		ok(t, err)
		return b
	}
	var v struct {
		PoolKey  string `json:"pool_key"`
		Contents []struct{ Bytes string }
		Trees    []struct {
			Raw     string       `json:"raw_git_tree"`
			GitID   format.GitID `json:"git_id"`
			Entries []struct {
				Name  string
				Mode  format.Mode
				GitID format.GitID `json:"git_id"`
			}
		}
		Changesets []struct {
			Note       string
			ID         format.ID
			Tail       string
			GitCommit  format.GitID   `json:"git_commit_id"`
			GitParents []format.GitID `json:"git_parents"`
			RootGit    format.GitID   `json:"root_git_tree_id"`
		}
		Tags []struct {
			Note   string
			ID     format.ID
			Tail   string
			Git    format.GitID      `json:"git_tag_id"`
			Target format.GitID      `json:"git_target"`
			Kind   format.TargetKind `json:"target_kind"`
		}
	}
	file, err := os.ReadFile("../../docs/design/format-vectors.json")
	ok(t, err)
	ok(t, json.Unmarshal(file, &v))

	eachWorld(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		src := newSource(t)
		src.write(t, func(add func(string, []byte) format.GitID) {
			for _, c := range v.Contents {
				add("blob", unhex(c.Bytes))
			}
			add("tree", nil)
			for _, tree := range v.Trees {
				data := []byte(unhex(tree.Raw))
				if tree.Raw == "" {
					n := &format.Node{}
					for _, e := range tree.Entries {
						n.Entries = append(n.Entries, format.Entry{Name: unhex(e.Name), Mode: e.Mode, Git: e.GitID})
					}
					data = n.StandardTree()
				}
				if got := add("tree", data); got != tree.GitID {
					t.Fatalf("tree %s was made as %s", tree.GitID, got)
				}
			}
			for _, c := range v.Changesets {
				if got := add("commit", format.CommitBytes(c.RootGit, c.GitParents, unhex(c.Tail))); got != c.GitCommit {
					t.Fatalf("%s: made as %s", c.Note, got)
				}
				src.tips = append(src.tips, c.GitCommit)
			}
			for _, g := range v.Tags {
				add("tag", format.TagBytes(g.Target, g.Kind, unhex(g.Tail)))
				src.tips = append(src.tips, g.Git)
			}
		})

		w := newWorld(t)
		repo, pool := w.repo("odd", format.RowID{})
		w.exec(`UPDATE pools SET salt_key=$1 WHERE pool_id=$2`, []byte(unhex(v.PoolKey)), pool[:])
		ids, report, err := convert(w, repo, src, 0, 0)
		ok(t, err)
		for _, c := range v.Changesets {
			if ids[c.GitCommit] != c.ID {
				t.Errorf("%s: id %s, want %s", c.Note, ids[c.GitCommit], c.ID)
			}
		}
		for _, g := range v.Tags {
			if ids[g.Git] != g.ID {
				t.Errorf("%s: id %s, want %s", g.Note, ids[g.Git], g.ID)
			}
		}
		if report.Commits != len(v.Changesets) || report.Tags != len(v.Tags) {
			t.Errorf("report %+v", report)
		}
		if got, want := w.fromRows(repo, pool), src.reachable(t, src.tips); !slices.Equal(got, want) {
			t.Errorf("%d objects from the rows, git has %d", len(got), len(want))
		}
		w.verify()
	})
}

// history makes a random history with all the odd things that an import keeps.
type history struct {
	r   *rand.Rand
	add func(string, []byte) format.GitID
}

type gnode struct {
	mode string // as written into the tree
	blob format.GitID
	dir  map[string]*gnode // nil: no directory
	// form of a directory
	unsorted bool
}

func (n *gnode) clone() *gnode {
	out := *n
	if n.dir != nil {
		out.dir = map[string]*gnode{}
		for name, c := range n.dir {
			out.dir[name] = c.clone()
		}
	}
	return &out
}

func (h *history) write(n *gnode) format.GitID {
	names := slices.SortedFunc(maps.Keys(n.dir), func(a, b string) int {
		x, y := a, b
		if n.dir[a].dir != nil {
			x += "/"
		}
		if n.dir[b].dir != nil {
			y += "/"
		}
		return strings.Compare(x, y)
	})
	if n.unsorted {
		slices.Reverse(names)
	}
	var b []byte
	for _, name := range names {
		c := n.dir[name]
		id := c.blob
		if c.dir != nil {
			id = h.write(c)
		}
		b = append(append(append(append(b, c.mode...), ' '), name...), 0)
		b = append(b, id[:]...)
	}
	return h.add("tree", b)
}

var names = []string{"a", "a-b", "a.c", "a0", "b", "-x", "Makefile", "with space", "new\nline", "\xff\xfe", "ümlaut", "HEAD",
	strings.Repeat("n", 200), "x.y.z", ".hidden", "..."}

func (h *history) pick(of []string) string { return of[h.r.IntN(len(of))] }

func (h *history) file() *gnode {
	var data []byte
	switch h.r.IntN(8) {
	case 0: // empty
	case 1:
		data = []byte("version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("ab", 32) + "\nsize 3\n")
	case 2:
		data = bytes.Repeat([]byte("compresses well\n"), 1+h.r.IntN(500))
	default:
		data = fmt.Appendf(nil, "file %d\n", h.r.IntN(60)) // few values, so contents repeat
	}
	mode := h.pick([]string{"100644", "100644", "100644", "100755", "100664", "100600", "120000", "0100644"})
	return &gnode{mode: mode, blob: h.add("blob", data)}
}

// change does one thing to a tree, to its files or to its form only.
func (h *history) change(n *gnode, depth int) {
	have := slices.Sorted(maps.Keys(n.dir))
	switch op := h.r.IntN(14); {
	case op == 0 && len(have) > 0:
		delete(n.dir, h.pick(have))
	case op == 1 && len(have) > 0: // the form of a mode only
		c := n.dir[h.pick(have)]
		if c.mode == "160000" {
			return // a submodule stays one
		}
		c.mode = map[string]string{"100644": "100664", "100664": "100644", "40000": "040000", "040000": "40000", "0100644": "100644"}[c.mode]
		if c.mode == "" {
			c.mode = map[bool]string{true: "40000", false: "100644"}[c.dir != nil]
		}
	case op == 2:
		n.unsorted = !n.unsorted // the order only
	case op == 3: // an empty directory, or one with only empty ones
		empty := &gnode{mode: "40000", dir: map[string]*gnode{}}
		if h.r.IntN(2) == 0 {
			empty = &gnode{mode: "40000", dir: map[string]*gnode{"in": empty}, unsorted: false}
		}
		n.dir[h.pick([]string{"empty", "hollow"})] = empty
	case op == 4:
		n.dir[h.pick(names)] = &gnode{mode: "160000", blob: format.GitHash("commit", fmt.Append(nil, h.r.IntN(5)))}
	case op <= 7 && depth < 4:
		name := h.pick(names)
		c := n.dir[name]
		if c == nil || c.dir == nil {
			c = &gnode{mode: h.pick([]string{"40000", "40000", "040000"}), dir: map[string]*gnode{}}
			n.dir[name] = c
		}
		for range 1 + h.r.IntN(3) {
			h.change(c, depth+1)
		}
	default:
		n.dir[h.pick(names)] = h.file()
	}
}

func (h *history) tail(i int) []byte {
	when := fmt.Sprint(1700000000+h.r.IntN(1000)-h.r.IntN(2000), " +0000")
	when = h.pick([]string{when, when, when, "-5 +0100", "99999999999999999999 +0000", "12 +051800", "yesterday +0000", ""})
	who := h.pick([]string{"A <a@x>", "A <a@x>", " <> ", "no email", "B <b@x>"})
	author, committer := "author "+who+" "+when+"\n", "committer "+who+" "+when+"\n"
	extra := h.pick([]string{"", "", "", "encoding latin1\n", "gpgsig -----BEGIN PGP SIGNATURE-----\n \n abc\n -----END PGP SIGNATURE-----\n",
		"mergetag object " + strings.Repeat("0", 40) + "\n type commit\n tag x\n", "x-unknown 1\nx-unknown 2\n", "change-id 123\n"})
	message := h.pick([]string{"\nm %d\n", "\nm %d", "\n", "\nnul\x00 %d\n", "\ngpgsig not a header %d\n", "", "\n\n\nm %d\n\n"})
	if strings.Contains(message, "%d") {
		message = fmt.Sprintf(message, i)
	}
	return []byte(author + committer + extra + message)
}

// generate writes commits with merges and tags into src.
func generate(t testing.TB, src *source, seed uint64, commits int) {
	src.write(t, func(add func(string, []byte) format.GitID) {
		h := &history{r: rand.New(rand.NewPCG(seed, 1)), add: add}
		type made struct {
			id   format.GitID
			tree *gnode
		}
		var all []made
		for i := range commits {
			var parents []format.GitID
			tree := &gnode{dir: map[string]*gnode{}}
			if len(all) > 0 && h.r.IntN(20) != 0 { // else one more root
				first := all[len(all)-1-h.r.IntN(min(len(all), 3))]
				parents, tree = []format.GitID{first.id}, first.tree.clone()
				if h.r.IntN(5) == 0 {
					for range 1 + h.r.IntN(3) { // merges; the same parent can come twice
						other := all[h.r.IntN(len(all))]
						parents = append(parents, other.id)
						for _, name := range slices.Sorted(maps.Keys(other.tree.dir)) {
							if h.r.IntN(2) == 0 {
								tree.dir[name] = other.tree.dir[name].clone()
							}
						}
					}
				}
			}
			if i%10 == 9 && len(all) > 0 { // the form of the tree only
				first := all[len(all)-1]
				parents, tree = []format.GitID{first.id}, first.tree.clone()
				tree.unsorted = !tree.unsorted
			} else {
				for range h.r.IntN(4) { // none: the same tree
					h.change(tree, 0)
				}
			}
			id := add("commit", format.CommitBytes(h.write(tree), parents, h.tail(i)))
			all = append(all, made{id, tree})
		}
		// Every commit without a child is a tip.
		src.tips = src.tips[:0]
		for _, m := range all[len(all)-8:] {
			src.tips = append(src.tips, m.id)
		}

		tag := func(target format.GitID, kind, name, rest string) format.GitID {
			return add("tag", fmt.Appendf(nil, "object %s\ntype %s\ntag %s\n%s", target, kind, name, rest))
		}
		one := tag(all[len(all)/3].id, "commit", "one", "tagger A <a@x> 1 +0000\n\none\n")
		two := tag(one, "tag", "two", "tagger A <a@x> 1 +0000\n\ntwo\n-----BEGIN PGP SIGNATURE-----\nxyz\n-----END PGP SIGNATURE-----\n")
		three := tag(two, "tag", "three", "\nwithout a tagger\n")
		blob := add("blob", []byte("a tagged file\n"))
		onFile := tag(blob, "blob", "file", "\n")
		onTagOfFile := tag(onFile, "tag", "file2", "\n")
		src.tips = append(src.tips, three, one, onFile, onTagOfFile, blob)
	})
}

// good are the tips that lead to a commit: all but the last three.
func (s *source) good() []format.GitID { return s.tips[:len(s.tips)-3] }

func TestConvertGenerated(t *testing.T) {
	eachWorld(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		for seed := range uint64(3) {
			src := newSource(t)
			generate(t, src, seed+1, 90)
			repo, pool := w.repo(fmt.Sprint("r", seed), format.RowID{})
			batch := []int{0, 7, 1}[seed]
			ids, report, err := convert(w, repo, src, batch, []int{0, 1, 4}[seed])
			ok(t, err)
			if len(report.Skipped) != 3 || report.Tags != 3 || report.Pointers == 0 {
				t.Errorf("seed %d: report %+v", seed, report)
			}
			want := src.reachable(t, src.good())
			if got := w.fromRows(repo, pool); !slices.Equal(got, want) {
				t.Errorf("seed %d: %d objects from the rows, git has %d", seed, len(got), len(want))
			}
			for _, tip := range src.good() {
				if _, has := ids[tip]; !has {
					t.Errorf("seed %d: no id for the tip %s", seed, tip)
				}
			}
			// The history has the shapes that the test is for.
			for name, stmt := range map[string]string{
				"a merge":                          `SELECT 1 FROM changeset_parents WHERE pool_id=$1 AND position=1`,
				"a received tree":                  `SELECT 1 FROM git_trees WHERE pool_id=$1`,
				"a git_tree part":                  `SELECT 1 FROM changesets WHERE pool_id=$1 AND git_tree_fix IS NOT NULL`,
				"a time before 1970":               `SELECT 1 FROM changesets WHERE pool_id=$1 AND committed_at<0`,
				"a committer time that is no time": `SELECT 1 FROM changesets WHERE pool_id=$1 AND committed_at=0`,
				"a tree that differs only in form": `SELECT 1 FROM changesets c JOIN changeset_parents e ON e.pool_id=c.pool_id AND e.changeset_id=c.changeset_id AND e.position=0
					JOIN changesets p ON p.pool_id=c.pool_id AND p.changeset_id=e.parent_id WHERE c.pool_id=$1 AND p.tree_id<>c.tree_id
					AND NOT EXISTS (SELECT 1 FROM changeset_files f WHERE f.pool_id=c.pool_id AND f.changeset_id=c.changeset_id)`,
			} {
				if len(w.query(stmt, pool[:])) == 0 {
					t.Errorf("seed %d: no %s", seed, name)
				}
			}

			// A second run adds nothing.
			before := w.rows()
			again, report, err := convert(w, repo, src, batch, 0)
			ok(t, err)
			if report.Commits != 0 || report.Contents != 0 || report.Tags != 0 || !maps.Equal(ids, again) {
				t.Errorf("seed %d: the second run: %+v, %d ids, want %d", seed, report, len(again), len(ids))
			}
			sameRows(t, w.rows(), before)
		}
		w.verify()
	})
}

// After the refs have moved, a second run reads nothing of the history, and new
// commits on top are all that it stores.
func TestConvertAfterMove(t *testing.T) {
	eachWorld(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		src := newSource(t)
		generate(t, src, 5, 40)
		w := newWorld(t)
		repo, pool := w.repo("r", format.RowID{})
		w.exec(`INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at) VALUES ($1,$2,'repo_admin','',$1,0)`,
			owner.Principal[:], "owner:"+owner.Principal.String())
		ids, _, err := convert(w, repo, src, 6, 0)
		ok(t, err)
		var moves []store.Move
		for i, tip := range src.good() {
			id := ids[tip]
			name := fmt.Sprintf("refs/heads/b%02d", i)
			if i >= 8 { // the two tags
				name = fmt.Sprintf("refs/tags/t%d", i)
			}
			moves = append(moves, store.Move{Ref: name, New: &id})
		}
		moved, err := w.s.MoveRefs(bg, store.MoveCall{Repo: repo, Caller: owner, Epoch: 1, Via: "import", Moves: moves,
			JustStored: slices.Collect(maps.Values(ids))})
		ok(t, err)
		for i, m := range moved {
			if m.Refused != nil {
				t.Fatalf("%s: %v", moves[i].Ref, m.Refused)
			}
		}
		before := w.rows()
		// Only what is new came in this transfer: the rest must be readable.
		old, good := src.all, src.good()
		src.all, src.tips = nil, good
		ids2, report, err := convert(w, repo, src, 0, 0)
		ok(t, err)
		if report.Commits != 0 || report.Contents != 0 {
			t.Errorf("the second run: %+v", report)
		}
		for _, tip := range good {
			if ids2[tip] != ids[tip] {
				t.Errorf("tip %s: %s, want %s", tip, ids2[tip], ids[tip])
			}
		}
		sameRows(t, w.rows(), before)

		// A commit on a branch, with the parent's files and one new one.
		base := good[0]
		body := taltest.Git(t, src.dir, "cat-file", "commit", base.String())
		tree, _, _, err := format.SplitCommit([]byte(body))
		ok(t, err)
		was := []byte(taltest.Git(t, src.dir, "cat-file", "tree", tree.String()))
		var top format.GitID
		src.write(t, func(add func(string, []byte) format.GitID) {
			blob := add("blob", []byte("one more\n"))
			// "~" sorts after every name of the generator that starts with ASCII.
			next := add("tree", append(append(slices.Clone(was), "100644 ~new\x00"...), blob[:]...))
			top = add("commit", format.CommitBytes(next, []format.GitID{base}, []byte("author A <a@x> 1 +0000\ncommitter A <a@x> 1 +0000\n\ntop\n")))
		})
		src.tips = []format.GitID{top}
		_, report, err = convert(w, repo, src, 0, 0)
		ok(t, err)
		if report.Commits != 1 || report.Contents != 1 {
			t.Errorf("one new commit: %+v", report)
		}
		src.all = append(old, src.all...)
		got := w.fromRows(repo, pool)
		for _, id := range src.reachable(t, src.tips) {
			if _, found := slices.BinarySearch(got, id); !found {
				t.Errorf("the rows do not give %s", id)
			}
		}
		w.verify()
	})
}

// The child of TestConvertKill. It does nothing in a normal run.
func TestConvertChild(t *testing.T) {
	dsn := os.Getenv("TAL_CONVERT_DSN")
	if dsn == "" {
		return
	}
	taltest.SetHook()
	w := openWorld(t, dsn, os.Getenv("TAL_CONVERT_DIR"))
	var repo format.RowID
	var id []byte
	ok(t, w.db.Read.QueryRowContext(bg, `SELECT repo_id FROM repos`).Scan(&id))
	copy(repo[:], id)
	src := &source{dir: os.Getenv("TAL_CONVERT_SRC")}
	for _, list := range []struct {
		to  *[]format.GitID
		env string
	}{{&src.all, "TAL_CONVERT_ALL"}, {&src.tips, "TAL_CONVERT_TIPS"}} {
		data, err := os.ReadFile(os.Getenv(list.env))
		ok(t, err)
		ok(t, json.Unmarshal(data, list.to))
	}
	_, _, err := convert(w, repo, src, 10, 0)
	t.Fatal("not killed", err)
}

// A kill in the middle and a new run end in the rows of an unbroken one.
func TestConvertKill(t *testing.T) {
	src := newSource(t)
	generate(t, src, 9, 70)
	files := map[string]string{}
	for env, list := range map[string][]format.GitID{"TAL_CONVERT_ALL": src.all, "TAL_CONVERT_TIPS": src.tips} {
		data, err := json.Marshal(list)
		ok(t, err)
		files[env] = t.TempDir() + "/ids"
		ok(t, os.WriteFile(files[env], data, 0o600))
	}
	key := bytes.Repeat([]byte{3}, 32)
	var want map[string][]string
	eachWorld(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		repo, pool := w.repo("r", format.RowID{})
		w.exec(`UPDATE pools SET salt_key=$1 WHERE pool_id=$2`, key, pool[:])
		if want == nil { // an unbroken run; both databases must give it
			taltest.EachDB(t, func(t *testing.T, dsn string) {
				if want != nil {
					return
				}
				ref := openWorld(t, dsn, t.TempDir())
				ref.exec(`INSERT INTO principals (principal_id, kind, name, display, created_at) VALUES ($1,'person','ana','',0)`, owner.Principal[:])
				repo, pool := ref.repo("r", format.RowID{})
				ref.exec(`UPDATE pools SET salt_key=$1 WHERE pool_id=$2`, key, pool[:])
				_, _, err := convert(ref, repo, src, 10, 0)
				ok(t, err)
				want = ref.rows()
			})
		}
		// Before the rows of the second batch, after its commit, and after the
		// fourth.
		for _, point := range []string{"content.renamed:15", "import.batch:2", "import.batch:4"} {
			ctx, stop := context.WithTimeout(bg, 90*time.Second)
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConvertChild$")
			cmd.Env = append(os.Environ(), "TAL_TEST_KILL="+point, "TAL_CONVERT_DSN="+w.dsn, "TAL_CONVERT_DIR="+w.dir, "TAL_CONVERT_SRC="+src.dir)
			for env, path := range files {
				cmd.Env = append(cmd.Env, env+"="+path)
			}
			out, err := cmd.CombinedOutput()
			stop()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("%s: %v\n%s", point, err, out)
			}
			w.verify()
		}
		_, _, err := convert(w, repo, src, 10, 0)
		ok(t, err)
		sameRows(t, w.rows(), want)
		w.verify()
	})
}

// The origin rule: a source cannot name what only another fork of the pool has.
func TestConvertOrigin(t *testing.T) {
	const who = "author A <a@x> 1 +0000\ncommitter A <a@x> 1 +0000\n\n"
	eachWorld(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		private, pool := w.repo("private", format.RowID{})
		fork, _ := w.repo("fork", pool)

		src := newSource(t)
		var secret, secretDir, secretTree, hidden format.GitID
		src.write(t, func(add func(string, []byte) format.GitID) {
			secret = add("blob", []byte("the secret\n"))
			secretDir = add("tree", append([]byte("100644 key\x00"), secret[:]...))
			secretTree = add("tree", append([]byte("40000 vault\x00"), secretDir[:]...))
			hidden = add("commit", format.CommitBytes(secretTree, nil, []byte(who+"hidden\n")))
		})
		src.tips = []format.GitID{hidden}
		_, _, err := convert(w, private, src, 0, 0)
		ok(t, err)

		// What a hostile source sends: its own objects, which name the others.
		// git has them all, because staging borrows from the pool.
		var cases []struct {
			name string
			tip  format.GitID
			sent []format.GitID
		}
		add := func(name string, make func(add func(string, []byte) format.GitID) format.GitID) {
			before := len(src.all)
			var tip format.GitID
			src.write(t, func(a func(string, []byte) format.GitID) { tip = make(a) })
			cases = append(cases, struct {
				name string
				tip  format.GitID
				sent []format.GitID
			}{name, tip, slices.Clone(src.all[before:])})
		}
		commit := func(a func(string, []byte) format.GitID, tree format.GitID, parents ...format.GitID) format.GitID {
			return a("commit", format.CommitBytes(tree, parents, []byte(who+"mine\n")))
		}
		add("the file", func(a func(string, []byte) format.GitID) format.GitID {
			return commit(a, a("tree", append([]byte("100644 stolen\x00"), secret[:]...)))
		})
		add("the directory", func(a func(string, []byte) format.GitID) format.GitID {
			return commit(a, a("tree", append([]byte("40000 stolen\x00"), secretDir[:]...)))
		})
		add("the whole tree", func(a func(string, []byte) format.GitID) format.GitID { return commit(a, secretTree) })
		add("the parent", func(a func(string, []byte) format.GitID) format.GitID {
			return commit(a, a("tree", nil), hidden)
		})
		add("a tag of the commit", func(a func(string, []byte) format.GitID) format.GitID {
			return a("tag", fmt.Appendf(nil, "object %s\ntype commit\ntag t\n\n", hidden))
		})
		cases = append(cases, struct {
			name string
			tip  format.GitID
			sent []format.GitID
		}{"a ref to the commit", hidden, nil})

		before := w.rows()
		for _, c := range cases {
			_, _, err := gitcopy.Convert(bg, w.s, fork, src.dir, c.sent, []format.GitID{c.tip}, gitcopy.ConvertOptions{})
			if !errors.Is(err, format.ErrInvalid) || !strings.Contains(err.Error(), "missing object") {
				t.Errorf("%s: %v", c.name, err)
			}
		}
		sameRows(t, w.rows(), before)

		// An object that does not exist at all gives the same answer.
		var unknown format.GitID
		src.write(t, func(a func(string, []byte) format.GitID) {
			unknown = commit(a, format.GitHash("tree", []byte("no such tree")))
		})
		_, _, err = gitcopy.Convert(bg, w.s, fork, src.dir, []format.GitID{unknown}, []format.GitID{unknown}, gitcopy.ConvertOptions{})
		if !errors.Is(err, format.ErrInvalid) || !strings.Contains(err.Error(), "missing object") {
			t.Errorf("unknown tree: %v", err)
		}

		// A source that sends everything may have the commit: the pool has its
		// rows, and the fork now reads it.
		ids, report, err := gitcopy.Convert(bg, w.s, fork, src.dir, []format.GitID{hidden, secretTree, secretDir, secret},
			[]format.GitID{hidden}, gitcopy.ConvertOptions{})
		ok(t, err)
		if report.Commits != 0 || report.Contents != 0 {
			t.Errorf("report %+v", report)
		}
		if can, err := w.s.Readable(bg, fork, []format.ID{ids[hidden]}); err != nil || !can[0] {
			t.Errorf("not readable in the fork: %v", err)
		}
		// The same without one of the objects that its rows name.
		other, _ := w.repo("other", pool)
		_, _, err = gitcopy.Convert(bg, w.s, other, src.dir, []format.GitID{hidden, secretTree, secretDir},
			[]format.GitID{hidden}, gitcopy.ConvertOptions{})
		if !errors.Is(err, format.ErrInvalid) {
			t.Errorf("without the file: %v", err)
		}
		w.verify()
	})
}

// The list of commits is read as slowly as they are converted, also long after
// git has ended: more than the 10 seconds that a run waits for what git left open.
func TestConvertSlowly(t *testing.T) {
	eachWorld(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		repo, _ := w.repo("r", format.RowID{})
		src := newSource(t)
		src.write(t, func(add func(string, []byte) format.GitID) {
			tree := add("tree", nil)
			var parents []format.GitID
			for n := range 200 { // more ids than one read takes
				parents = []format.GitID{add("commit", format.CommitBytes(tree, parents,
					[]byte(fmt.Sprintf("author A <a@x> %d +0000\ncommitter A <a@x> 1 +0000\n\nm\n", n))))}
			}
			src.tips = parents
		})
		waited := false
		ids, _, err := gitcopy.Convert(bg, w.s, repo, src.dir, src.all, src.tips, gitcopy.ConvertOptions{Batch: 1,
			Progress: func(int) {
				if !waited {
					waited = true
					time.Sleep(11 * time.Second)
				}
			}})
		if err != nil || len(ids) != 200 {
			t.Fatal(len(ids), err)
		}
	})
}

func TestConvertRefuses(t *testing.T) {
	const who = "author A <a@x> 1 +0000\ncommitter A <a@x> 1 +0000\n\n"
	eachWorld(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		repo, pool := w.repo("r", format.RowID{})
		src := newSource(t)
		tips := map[string]format.GitID{}
		src.write(t, func(add func(string, []byte) format.GitID) {
			blob := add("blob", []byte("x\n"))
			entry := func(mode, name string) []byte { return append([]byte(mode+" "+name+"\x00"), blob[:]...) }
			commit := func(tree []byte, tail string) format.GitID {
				return add("commit", format.CommitBytes(add("tree", tree), nil, []byte(tail)))
			}
			tips[".git in a tree"] = commit(entry("100644", ".git"), who+"m\n")
			tips["a name twice"] = commit(append(entry("100644", "a"), entry("100755", "a")...), who+"m\n")
			tips["no committer"] = commit(entry("100644", "b"), "author A <a@x> 1 +0000\n\nm\n")
			tips["a slash in a name"] = commit(entry("100644", "a/b"), who+"m\n")
			tips["a mode that is none"] = commit(entry("10644", "a"), who+"m\n")
			tips["no tree line"] = add("commit", []byte(who+"m\n"))
			tips["a tag line out of place"] = add("tag", []byte("object "+blob.String()+"\nno type\n"))
		})
		for name, tip := range tips {
			src.tips = []format.GitID{tip}
			if _, _, err := convert(w, repo, src, 0, 0); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("%s: %v", name, err)
			}
		}

		src.write(t, func(add func(string, []byte) format.GitID) {
			blob := add("blob", []byte("fine\n"))
			src.tips = []format.GitID{add("commit", format.CommitBytes(add("tree", append([]byte("100644 f\x00"), blob[:]...)), nil, []byte(who+"fine\n")))}
		})
		// The check of the job stops the batch.
		stop := errors.New("the lease is lost")
		_, _, err := gitcopy.Convert(bg, w.s, repo, src.dir, src.all, src.tips,
			gitcopy.ConvertOptions{Check: func(*sql.Tx) error { return stop }})
		if !errors.Is(err, stop) {
			t.Errorf("check: %v", err)
		}
		if rows := w.query(`SELECT 1 FROM changesets`); len(rows) != 0 {
			t.Errorf("%d changesets after refusals", len(rows))
		}
		// A git id that a removal retired.
		removal := format.RowID{9}
		w.exec(`INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at)
			VALUES ($1,$1,$2,'done','',0,'test',$3,0)`, removal[:], pool[:], owner.Principal[:])
		w.exec(`INSERT INTO retired_git_ids (pool_id, git_id, kind, native_id, removal_id) VALUES ($1,$2,'commit',$3,$4)`,
			pool[:], src.tips[0][:], make([]byte, 32), removal[:])
		var removed *store.RemovedError
		if _, _, err := convert(w, repo, src, 0, 0); !errors.As(err, &removed) {
			t.Errorf("retired: %v", err)
		}
	})
}

// A file above the size that is compressed goes through as a stream, and a new
// changeset on top of an imported tree in another form keeps every git id.
func TestConvertThenStore(t *testing.T) {
	eachWorld(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		repo, pool := w.repo("r", format.RowID{})
		src := newSource(t)
		src.write(t, func(add func(string, []byte) format.GitID) {
			big := add("blob", bytes.Repeat([]byte("0123456789abcdef"), 600_000))
			small := add("blob", []byte("s\n"))
			old := add("tree", append([]byte("100664 old\x00"), small[:]...))
			tree := append([]byte("100644 big\x00"), big[:]...)
			tree = append(append(tree, "040000 dir\x00"...), old[:]...)
			src.tips = []format.GitID{add("commit", format.CommitBytes(add("tree", tree), nil,
				[]byte("author A <a@x> 1 +0000\ncommitter A <a@x> 1 +0000\n\nold\n")))}
		})
		ids, _, err := convert(w, repo, src, 0, 0)
		ok(t, err)

		c, err := w.s.WriteContent(bg, repo, strings.NewReader("new\n"), 4, store.MaxContent)
		ok(t, err)
		made, err := w.s.StoreChangeset(bg, store.NewChangeset{Repo: repo, Caller: owner, Via: "mcp",
			Parents: []format.ID{ids[src.tips[0]]}, Contents: []*store.Content{c},
			Changes: []format.Change{{Path: []byte("new"), Mode: format.ModeFile, Blob: c.ID}},
			Tail:    []byte("author A <a@x> 2 +0000\ncommitter A <a@x> 2 +0000\n\nnew\n")})
		ok(t, err)
		// The old directory keeps its form, so the new root needs the part git_tree.
		if fix := w.query(`SELECT 1 FROM changesets WHERE changeset_id=$1 AND git_tree_fix IS NOT NULL`, made.ID[:]); len(fix) != 1 {
			t.Error("git_tree_fix is not written")
		}
		w.fromRows(repo, pool)
		w.verify()

		// verify sees a wrong git_tree_fix.
		w.exec(`UPDATE changesets SET git_tree_fix=NULL WHERE changeset_id=$1`, made.ID[:])
		sum, err := w.s.Verify(bg, false, func(store.Fault) {})
		ok(t, err)
		if sum.Faults == 0 {
			t.Error("a missing git_tree_fix is no fault")
		}
	})
}

// The git copy that is built from the imported rows has every object of the
// source, also the directories without files that received trees name.
func TestConvertThenCopy(t *testing.T) {
	eachWorld(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		w.exec(`INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at) VALUES ($1,$2,'repo_admin','',$1,0)`,
			owner.Principal[:], "owner:"+owner.Principal.String())
		server := format.RowID{9}
		var repo format.RowID
		ok(t, w.db.Tx(bg, func(tx *sql.Tx) error {
			pool, err := store.InsertPool(bg, tx)
			if err != nil {
				return err
			}
			repo, err = store.InsertRepo(bg, tx, store.RepoRow{Pool: pool, Owner: "ana", Name: "c", Visibility: "private",
				DefaultBranch: "refs/heads/b00", Server: server})
			return err
		}))
		src := newSource(t)
		generate(t, src, 1, 90)
		ids, _, err := convert(w, repo, src, 13, 0)
		ok(t, err)
		var moves []store.Move
		for i, tip := range src.good() {
			id := ids[tip]
			name := fmt.Sprintf("refs/heads/b%02d", i)
			if i >= 8 { // the two tags
				name = fmt.Sprintf("refs/tags/t%d", i)
			}
			moves = append(moves, store.Move{Ref: name, New: &id})
		}
		_, err = w.s.MoveRefs(bg, store.MoveCall{Repo: repo, Caller: owner, Epoch: 1, Via: "import", Moves: moves,
			JustStored: slices.Collect(maps.Values(ids))})
		ok(t, err)
		c := gitcopy.New(bg, gitcopy.Config{DB: w.db, Store: w.s, Limiter: access.NewLimiter(), DataDir: w.dir, Server: server})
		defer c.Close()
		dir, err := c.Open(bg, repo)
		ok(t, err)
		got := strings.Fields(taltest.Git(t, dir, "rev-list", "--objects", "--no-object-names", "--all"))
		slices.Sort(got)
		if want := src.reachable(t, src.good()); !slices.Equal(slices.Compact(got), want) {
			t.Errorf("the copy has %d objects, the source %d", len(got), len(want))
		}
	})
}
