package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// The example under "Chains and reached" in storage.md.
func TestTwoForksWhoCanReadWhat(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		source, _ := newRepo(t, s, "source")
		fork := forkOf(t, s, source, "fork")

		var c []format.ID
		for i := range 5 {
			var parents []format.ID
			if i > 0 {
				parents = c[i-1:]
			}
			c = append(c, commit(t, s, source, fmt.Sprintf("c%d", i+1), map[string]string{"f": strconv.Itoa(i)}, parents...))
			move(t, s, source, "refs/heads/main", c[i])
		}
		d1 := commit(t, s, source, "d1", map[string]string{"d": "1"}, c[2])
		d2 := commit(t, s, source, "d2", map[string]string{"d": "2"}, d1)
		m := commit(t, s, source, "m", map[string]string{"d": "2"}, c[4], d2)

		a, b := place(t, s, c[0]).chain, place(t, s, d1).chain
		for i, id := range c {
			if p := place(t, s, id); p != (position{a, int64(i + 1)}) {
				t.Errorf("c%d is at %v, want chain A depth %d", i+1, p, i+1)
			}
		}
		if p, q := place(t, s, d1), place(t, s, d2); b == a || p != (position{b, 4}) || q != (position{b, 5}) {
			t.Errorf("d1 %v and d2 %v: want a new chain B at depths 4 and 5", p, q)
		}
		chainC := place(t, s, m).chain
		if p := place(t, s, m); p.chain == a || p.chain == b || p.depth != 6 {
			t.Errorf("m is at %v, want a new chain C at depth 6", p)
		}

		move(t, s, source, "refs/heads/main", m)
		if p := place(t, s, m); p != (position{a, 6}) {
			t.Errorf("m is at %v, want chain A: chain C %d is gone", p, chainC)
		}
		if got := reachedRows(t, s, source); len(got) != 2 || got[a] != 6 || got[b] != 5 {
			t.Errorf("reached of the source = %v, want A 6, B 5", got)
		}

		move(t, s, fork, "refs/heads/dev", d2)
		if got := reachedRows(t, s, fork); len(got) != 2 || got[b] != 5 || got[a] != 3 {
			t.Errorf("reached of the fork = %v, want B 5, A 3", got)
		}
		all := []format.ID{c[0], c[1], c[2], c[3], c[4], d1, d2, m}
		canRead(t, s, source, []bool{true, true, true, true, true, true, true, true}, all...)
		canRead(t, s, fork, []bool{true, true, true, false, false, true, true, false}, all...)

		// A later fork reads what the refs reach, and no draft.
		draft := commit(t, s, source, "draft", map[string]string{"x": "x"}, m)
		later := forkOf(t, s, source, "later")
		canRead(t, s, later, []bool{true, true, true, true, true, true, true, true, false}, append(all, draft)...)
		if got := reachedRows(t, s, later); len(got) != 2 || got[a] != 6 || got[b] != 5 {
			t.Errorf("reached of the later fork = %v, want that of the source", got)
		}
		noFaults(t, s)

		move(t, s, source, "refs/heads/main", c[4])
		if got := reachedRows(t, s, source); len(got) != 1 || got[a] != 5 {
			t.Errorf("after the forced move reached = %v, want A 5", got)
		}
		// Without its drafts the source shows only what main reaches.
		exec(t, s, `UPDATE drafts SET expires_at=0`)
		canRead(t, s, source, []bool{true, true, true, true, true, false, false, false, false}, append(all, draft)...)
		canRead(t, s, fork, []bool{true, true, true, false, false, true, true, false}, all...)
		canRead(t, s, later, []bool{true, true, true, true, true, true, true, true}, all...)
		noFaults(t, s)

		nobody := format.RowID{9}
		err := s.inTx(func(tx *sql.Tx) error {
			_, err := s.ForkRepo(ctx, tx, ana, nobody, RepoRow{Owner: "ana", Name: "x"})
			return err
		})
		if !errors.Is(err, access.ErrNotFound) {
			t.Errorf("fork of no repository: %v", err)
		}
		canRead(t, s, nobody, []bool{false}, c[0])
		canRead(t, s, source, []bool{false}, format.ID{9})
	})
}

// history is a pool of repositories with random work on it.
type history struct {
	s     *Store
	rng   *rand.Rand
	repos []format.RowID
	seq   int
}

var branches = []string{"refs/heads/main", "refs/heads/dev", "refs/heads/feat"}

func newHistory(t testing.TB, s *Store, seed uint64) *history {
	source, _ := newRepo(t, s, "source")
	h := &history{s: s, rng: rand.New(rand.NewPCG(seed, 1)), repos: []format.RowID{source}}
	root := h.commit(t, source)
	move(t, s, source, branches[0], root)
	h.repos = append(h.repos, forkOf(t, s, source, "one"), forkOf(t, s, source, "two"))
	return h
}

func ids(t testing.TB, s *Store, stmt string, args ...any) []format.ID {
	t.Helper()
	var out []format.ID
	must(t, each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		out = append(out, format.ID(id))
		return err
	}, stmt, args...))
	return out
}

// walk is what the refs of a repository reach, by a full walk.
func walk(t testing.TB, s *Store, repo format.RowID) map[format.ID]bool {
	t.Helper()
	out := map[format.ID]bool{}
	for _, id := range ids(t, s, `WITH RECURSIVE a(id) AS (
		SELECT changeset_id FROM refs WHERE repo_id=$1
		UNION SELECT p.parent_id FROM a CROSS JOIN changeset_parents p WHERE p.changeset_id=a.id)
		SELECT id FROM a`, repo[:]) {
		out[id] = true
	}
	return out
}

// visible is every changeset that the repository can name.
func (h *history) visible(t testing.TB, repo format.RowID) []format.ID {
	t.Helper()
	out := ids(t, h.s, `SELECT changeset_id FROM drafts WHERE repo_id=$1 ORDER BY created_at, changeset_id`, repo[:])
	drafts := map[format.ID]bool{}
	for _, id := range out {
		drafts[id] = true
	}
	var rest []format.ID
	for id := range walk(t, h.s, repo) {
		if !drafts[id] {
			rest = append(rest, id)
		}
	}
	slices.SortFunc(rest, func(a, b format.ID) int { return strings.Compare(a.String(), b.String()) })
	return append(out, rest...)
}

func (h *history) pick(ids []format.ID) format.ID { return ids[h.rng.IntN(len(ids))] }

// commit stores a root, a changeset on one that the repository sees, or a merge
// of two.
func (h *history) commit(t testing.TB, repo format.RowID) format.ID {
	t.Helper()
	h.seq++
	files := map[string]string{fmt.Sprintf("d%d/f%d", h.rng.IntN(3), h.rng.IntN(4)): strconv.Itoa(h.seq)}
	var parents []format.ID
	if seen := h.visible(t, repo); len(seen) > 0 {
		// Mostly a late one, so that lines grow long.
		parents = []format.ID{seen[max(0, len(seen)-1-h.rng.IntN(4))]}
		if h.rng.IntN(3) == 0 {
			parents[0] = h.pick(seen)
		}
		if h.rng.IntN(5) == 0 {
			parents = append(parents, h.pick(seen))
		}
	}
	return commit(t, h.s, repo, "c"+strconv.Itoa(h.seq), files, parents...)
}

func (h *history) tip(t testing.TB, repo format.RowID, ref string) *format.ID {
	t.Helper()
	found := ids(t, h.s, `SELECT changeset_id FROM refs WHERE repo_id=$1 AND name=$2`, repo[:], ref)
	if len(found) == 0 {
		return nil
	}
	return &found[0]
}

// checkedMove moves a ref and checks reached and the ranges that step 8 of
// moveRefs will turn into drafts.
func (h *history) checkedMove(t testing.TB, repo format.RowID, ref string, next *format.ID) {
	t.Helper()
	before := walk(t, h.s, repo)
	raised, lowered, err := moveRef(h.s, repo, ref, next, nil)
	must(t, err)
	after := walk(t, h.s, repo)
	in := func(spans []span) map[format.ID]bool {
		out := map[format.ID]bool{}
		for _, r := range spans {
			for _, id := range ids(t, h.s, `SELECT changeset_id FROM changesets WHERE chain_id=$1 AND depth>$2 AND depth<=$3`, r.chain, r.low, r.high) {
				out[id] = true
			}
		}
		return out
	}
	up, down := in(raised), in(lowered)
	for id := range after {
		if !before[id] && !up[id] {
			t.Fatalf("%v came onto a branch and is in no raised range", id)
		}
		if down[id] {
			t.Fatalf("%v is on a branch and in a lowered range", id)
		}
	}
	for id := range up {
		if !after[id] {
			t.Fatalf("%v is in a raised range and on no branch", id)
		}
	}
	for id := range before {
		if !after[id] && !down[id] {
			t.Fatalf("%v left the branches and is in no lowered range", id)
		}
	}
	for _, r := range Rules {
		if r.Name != "reached" {
			continue
		}
		faults, err := check(ctx, h.s.db.Read, r)
		must(t, err)
		if len(faults) > 0 {
			t.Fatalf("reached differs from a full walk: %v", faults)
		}
	}
}

// Stacks, merges, lands, forced moves and deletions in three repositories of
// one pool; then all refs are deleted.
func TestReached(t *testing.T) {
	// 2 makes release give up and rebuild.
	for _, limit := range []int{1000, 2} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			defer func(old int) { releaseLimit = old }(releaseLimit)
			releaseLimit = limit
			eachStore(t, func(t *testing.T, s *Store) {
				h := newHistory(t, s, uint64(limit))
				for range 80 {
					repo := h.repos[h.rng.IntN(len(h.repos))]
					ref := branches[h.rng.IntN(len(branches))]
					switch h.rng.IntN(8) {
					case 0, 1: // a draft, also on a draft
						h.commit(t, repo)
					case 2, 3, 4: // land on the tip
						var parents []format.ID
						if old := h.tip(t, repo, ref); old != nil {
							parents = []format.ID{*old}
						}
						h.seq++
						next := commit(t, s, repo, "land"+strconv.Itoa(h.seq), map[string]string{"l": strconv.Itoa(h.seq)}, parents...)
						h.checkedMove(t, repo, ref, &next)
					case 5, 6: // forced
						if seen := h.visible(t, repo); len(seen) > 0 {
							next := h.pick(seen)
							h.checkedMove(t, repo, ref, &next)
						}
					case 7:
						if h.tip(t, repo, ref) != nil {
							h.checkedMove(t, repo, ref, nil)
						}
					}
				}
				noFaults(t, s)

				type name struct {
					repo format.RowID
					ref  string
				}
				var all []name
				for _, repo := range h.repos {
					for _, ref := range branches {
						if h.tip(t, repo, ref) != nil {
							all = append(all, name{repo, ref})
						}
					}
				}
				h.rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
				for _, n := range all {
					h.checkedMove(t, n.repo, n.ref, nil)
				}
				if n := one[int](t, s, `SELECT count(*) FROM reached`); n != 0 {
					t.Errorf("%d rows left in reached", n)
				}
				noFaults(t, s)
			})
		})
	}
}

// Creates and moves at once, in three repositories of one pool.
func TestReachedAtOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		h := newHistory(t, s, 7)
		root := *h.tip(t, h.repos[0], branches[0])
		for _, repo := range h.repos {
			move(t, s, repo, "refs/heads/keep", root) // no worker moves it
		}
		var wg sync.WaitGroup
		for w := range 6 {
			wg.Go(func() {
				rng := rand.New(rand.NewPCG(uint64(w), 2))
				repo := h.repos[w%len(h.repos)]
				own := []format.ID{root}
				for i := range 8 {
					c, err := content(s, repo, fmt.Sprintf("%d %d", w, i))
					if err != nil {
						t.Error(err)
						return
					}
					out, err := s.StoreChangeset(ctx, NewChangeset{
						Repo: repo, Caller: ana, Via: "mcp", Parents: []format.ID{own[rng.IntN(len(own))]},
						Tail:     tail(t, fmt.Sprintf("%d %d", w, i)),
						Changes:  []format.Change{{Path: fmt.Appendf(nil, "w%d", rng.IntN(3)), Mode: format.ModeFile, Blob: c.ID}},
						Contents: []*Content{c},
					})
					if err != nil {
						t.Error(err)
						return
					}
					out.Cleanup()
					own = append(own, out.ID)
					next := &own[rng.IntN(len(own))]
					if rng.IntN(5) == 0 {
						next = nil
					}
					if _, _, err := moveRef(s, repo, branches[rng.IntN(len(branches))], next, nil); err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		wg.Wait()
		noFaults(t, s)
	})
}

// Agents that draft on the tip and land leave one row in reached.
func TestOneChain(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		for _, agents := range []int{1, 2, 8, 32} {
			repo, _ := newRepo(t, s, "agents"+strconv.Itoa(agents))
			const main = "refs/heads/main"
			move(t, s, repo, main, commit(t, s, repo, "root "+strconv.Itoa(agents), nil))
			const lands = 2
			var wg sync.WaitGroup
			for a := range agents {
				wg.Go(func() {
					for i := range lands {
						for {
							var tip []byte
							err := s.db.Read.QueryRowContext(ctx, `SELECT changeset_id FROM refs WHERE repo_id=$1`, repo[:]).Scan(&tip)
							if err != nil {
								t.Error(err)
								return
							}
							old := format.ID(tip)
							out, err := s.StoreChangeset(ctx, NewChangeset{
								Repo: repo, Caller: ana, Via: "land", Parents: []format.ID{old}, Tail: tail(t, fmt.Sprintf("%d %d %d", agents, a, i)),
							})
							if err != nil {
								t.Error(err)
								return
							}
							_, _, err = moveRef(s, repo, main, &out.ID, &old)
							if errors.Is(err, errMoved) {
								continue // another one landed first
							}
							if err != nil {
								t.Error(err)
								return
							}
							break
						}
					}
				})
			}
			wg.Wait()
			if got := reachedRows(t, s, repo); len(got) != 1 {
				t.Errorf("%d agents: reached = %v, want one row", agents, got)
			} else {
				for _, depth := range got {
					if depth != int64(1+agents*lands) {
						t.Errorf("%d agents: depth %d, want %d", agents, depth, 1+agents*lands)
					}
				}
			}
		}
		noFaults(t, s)
	})
}

// A pool that is newer than the last ANALYZE is where PostgreSQL chose badly.
func TestNewPoolIsFast(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		// 10 chains of 100; each starts with a merge of the one before.
		build := func(repo, pool format.RowID, salt byte) (last format.ID) {
			must(t, s.inTx(func(tx *sql.Tx) error {
				var tip []byte
				depth := 0
				for chain := range 10 {
					side := tip
					for i := range 100 {
						depth++
						id := format.ID{salt, byte(chain), byte(i)}
						if _, err := tx.ExecContext(ctx, `INSERT INTO changesets (pool_id, changeset_id, tail, git_id, tree_id, generation, chain_id, depth, committed_at, created_at)
							VALUES ($1,$2,$3,$4,$2,$5,$6,$5,0,0)`, pool[:], id[:], []byte("x"), id[:20], depth, chain); err != nil {
							return err
						}
						parents := [][]byte{tip}
						if i == 0 && side != nil {
							parents = append(parents, side)
						}
						for n, p := range parents {
							if p == nil {
								continue
							}
							if _, err := tx.ExecContext(ctx, `INSERT INTO changeset_parents VALUES ($1,$2,$3,$4)`, pool[:], id[:], n, p); err != nil {
								return err
							}
						}
						tip, last = id[:], id
					}
				}
				return nil
			}))
			return last
		}
		old, oldPool := newRepo(t, s, "old")
		build(old, oldPool, 1)
		exec(t, s, `ANALYZE`)
		repo, pool := newRepo(t, s, "new")
		tip := build(repo, pool, 2)

		timed := func(what string, f func(tx *sql.Tx, at []position) ([]span, error)) {
			t.Helper()
			var spans []span
			start := time.Now()
			must(t, s.inTx(func(tx *sql.Tx) (err error) {
				spans, err = f(tx, []position{place(t, s, tip)})
				return err
			}))
			if d := time.Since(start); d > 200*time.Millisecond*time.Duration(slow) {
				t.Errorf("%s took %v", what, d)
			}
			if len(spans) != 10 {
				t.Errorf("%s changed %d chains, want 10", what, len(spans))
			}
		}
		exec(t, s, `INSERT INTO refs (repo_id, name, pool_id, changeset_id, move_no) VALUES ($1,'refs/heads/main',$2,$3,1)`, repo[:], pool[:], tip[:])
		timed("advance", func(tx *sql.Tx, at []position) ([]span, error) { return s.advance(ctx, tx, pool, repo, at) })
		exec(t, s, `DELETE FROM refs WHERE repo_id=$1`, repo[:])
		timed("release", func(tx *sql.Tx, at []position) ([]span, error) { return s.release(ctx, tx, pool, repo, at) })
		if got := reachedRows(t, s, repo); len(got) != 0 {
			t.Errorf("reached = %v after the only ref went", got)
		}
	})
}

// Every commit, tree and blob id must be git's, and each repository reads what
// git rev-list gives from its refs, plus its drafts.
func TestIsolationAgainstGit(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		h := newHistory(t, s, 3)
		for range 40 {
			repo := h.repos[h.rng.IntN(2)+1] // the two forks work, the source stays
			next := h.commit(t, repo)
			if h.rng.IntN(3) == 0 {
				h.checkedMove(t, repo, branches[h.rng.IntN(len(branches))], &next)
			}
		}
		noFaults(t, s)

		git := t.TempDir()
		taltest.Git(t, git, "init", "-q", "--bare", ".")
		files := t.TempDir()
		objects := map[string]map[format.GitID][]byte{"blob": {}, "tree": {}, "commit": {}}
		_, pool := h.repos[0], one[[]byte](t, s, `SELECT pool_id FROM repos WHERE repo_id=$1`, h.repos[0][:])
		var tree func(id format.ID)
		tree = func(id format.ID) {
			nodes, err := s.ReadTrees(ctx, format.RowID(pool), []format.ID{id})
			must(t, err)
			objects["tree"][nodes[0].GitID()] = nodes[0].StandardTree()
			for _, e := range nodes[0].Entries {
				if e.Mode >= format.ModeDir {
					tree(e.ID)
					continue
				}
				data, ok := blobs.Load(e.ID)
				if !ok {
					t.Fatalf("unknown content %v", e.ID)
				}
				objects["blob"][e.Git] = data.([]byte)
			}
		}
		all := ids(t, s, `SELECT changeset_id FROM changesets`)
		byGit := map[string]format.ID{}
		gitID := func(id format.ID) string {
			return fmt.Sprintf("%x", one[[]byte](t, s, `SELECT git_id FROM changesets WHERE changeset_id=$1`, id[:]))
		}
		for _, id := range all {
			tree(format.ID(one[[]byte](t, s, `SELECT tree_id FROM changesets WHERE changeset_id=$1`, id[:])))
			must(t, s.inTx(func(tx *sql.Tx) error {
				raw, err := commitBytes(ctx, tx, format.RowID(pool), id)
				objects["commit"][format.GitHash("commit", raw)] = raw
				return err
			}))
			byGit[gitID(id)] = id
		}
		for kind, list := range objects {
			args := []string{"hash-object", "-w", "-t", kind}
			var want []string
			for id, data := range list {
				path := filepath.Join(files, id.String())
				must(t, os.WriteFile(path, data, 0o600))
				args, want = append(args, path), append(want, id.String())
			}
			if got := strings.Fields(taltest.Git(t, git, args...)); !slices.Equal(got, want) {
				t.Fatalf("git computes other ids for the %ss", kind)
			}
		}
		for id := range byGit {
			if _, ok := objects["commit"][func() (g format.GitID) { must(t, g.UnmarshalText([]byte(id))); return g }()]; !ok {
				t.Fatalf("the git id %s is not that of its commit bytes", id)
			}
		}

		check := func() {
			t.Helper()
			for n, repo := range h.repos {
				want := map[format.ID]bool{}
				var tips []string
				for _, ref := range branches {
					if tip := h.tip(t, repo, ref); tip != nil {
						name := fmt.Sprintf("refs/heads/r%d/%s", n, filepath.Base(ref))
						taltest.Git(t, git, "update-ref", name, gitID(*tip))
						tips = append(tips, name)
					}
				}
				if len(tips) > 0 {
					for _, c := range strings.Fields(taltest.Git(t, git, append([]string{"rev-list"}, tips...)...)) {
						want[byGit[c]] = true
					}
				}
				for _, id := range ids(t, s, `SELECT changeset_id FROM drafts WHERE repo_id=$1 AND expires_at>$2`, repo[:], now()) {
					want[id] = true
				}
				got, err := s.Readable(ctx, repo, all)
				must(t, err)
				for i, id := range all {
					if got[i] != want[id] {
						t.Errorf("repository %d: Readable(%v) = %v, git says %v", n, id, got[i], want[id])
					}
				}
			}
		}
		check()
		taltest.Git(t, git, "fsck", "--full", "--strict")
		exec(t, s, `UPDATE drafts SET expires_at=0`)
		check()
	})
}

// A tag is readable where a ref names it, directly or through a chain of tags.
func TestReadableTag(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		source, pool := newRepo(t, s, "source")
		c := commit(t, s, source, "c", nil)
		move(t, s, source, "refs/heads/main", c)
		fork := forkOf(t, s, source, "fork")
		inner, outer, loose := format.ID{1}, format.ID{2}, format.ID{3}
		for _, tag := range []struct {
			id     format.ID
			target []byte
		}{{inner, nil}, {outer, inner[:]}, {loose, nil}} {
			exec(t, s, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, target_tag_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,$6,0)`,
				pool[:], tag.id[:], tag.id[:20], c[:], tag.target, []byte("tag v\n"))
		}
		exec(t, s, `INSERT INTO refs (repo_id, name, pool_id, changeset_id, tag_id, move_no) VALUES ($1,'refs/tags/v1',$2,$3,$4,2)`,
			source[:], pool[:], c[:], outer[:])
		canRead(t, s, source, []bool{true, true, false}, inner, outer, loose)
		canRead(t, s, fork, []bool{false, false, false}, inner, outer, loose)
	})
}

// The statements of a move that join on pool_id, in a pool of 250 changesets
// after ANALYZE, where every index on pool_id looks equally good. A move holds
// the pool, so none of them may read the pool in a loop inside a loop. The rows
// that PostgreSQL reads are counted, because a time limit would depend on the
// load of the machine. It also checks which version a gained change landed as.
func TestStatementsOfAMove(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		const line, size = 70, 250
		repo, pool := newRepo(t, s, "shop")
		var root, branch, third []byte
		must(t, s.inTx(func(tx *sql.Tx) error {
			run := func(q string, args ...any) {
				_, err := tx.ExecContext(ctx, q, args...)
				must(t, err)
			}
			add := func(chain, depth int, parent []byte) []byte {
				id := format.ID{byte(chain), byte(depth)}
				run(`INSERT INTO changesets (pool_id, changeset_id, tail, git_id, tree_id, generation, chain_id, depth, committed_at, created_at)
					VALUES ($1,$2,$3,$4,$2,$5,$6,$5,0,0)`, pool[:], id[:], []byte("x"), id[:20], depth, chain)
				if parent != nil {
					run(`INSERT INTO changeset_parents VALUES ($1,$2,0,$3)`, pool[:], id[:], parent)
				}
				return id[:]
			}
			// A line of changesets, and one branch on its root for each draft
			// and change.
			root = add(0, 1, nil)
			tip := root
			for d := 2; d <= line; d++ {
				tip = add(0, d, tip)
				if d == 3 {
					third = tip
				}
			}
			for i := 1; i <= size-line; i++ {
				branch = add(i, 2, root)
				change := []byte{byte(i), 15: 0}
				run(`INSERT INTO drafts VALUES ($1,$2,$3,NULL,0,0)`, repo[:], branch, pool[:])
				run(`INSERT INTO changes VALUES ($1,$2,'','',1,NULL,0)`, repo[:], change)
				run(`INSERT INTO change_versions VALUES ($1,$2,1,$3,$4)`, repo[:], change, branch, pool[:])
			}
			// One change with two versions on the line. The newer one is lower.
			twice := []byte{255, 15: 0}
			run(`INSERT INTO changes VALUES ($1,$2,'','',2,NULL,0)`, repo[:], twice)
			run(`INSERT INTO change_versions VALUES ($1,$2,1,$3,$4)`, repo[:], twice, tip, pool[:])
			run(`INSERT INTO change_versions VALUES ($1,$2,2,$3,$4)`, repo[:], twice, third, pool[:])
			run(closeGainedChanges, repo[:], pool[:], 0, 0, line, "", "")
			return nil
		}))
		if got := one[[]byte](t, s, `SELECT landed_id FROM changes WHERE change_id=$1`, []byte{255, 15: 0}); !bytes.Equal(got, third) {
			t.Errorf("landed as %x, want the newest version %x", got, third)
		}
		if !s.db.Postgres() {
			return // SQLite follows the written order of a CROSS JOIN
		}
		exec(t, s, `ANALYZE`)

		last := size - line // the chain of the last branch
		for _, c := range []struct {
			name, stmt string
			most       float64 // rows read
			args       []any
		}{
			{"the parent below a chain", belowChain, 4 * size, []any{pool[:], last}},
			{"parents on other chains", otherChainParents, 4 * size, []any{pool[:], last, 0, 2}},
			// It looks at each changeset of the line in turn.
			{"highest depth held", highestHeld, 2 * line * size, []any{pool[:], 0, line, repo[:]}},
			{"close the pushed change", closeOpenChange, 4 * size, []any{branch, repo[:], pool[:], branch, "", ""}},
			{"close the gained changes", closeGainedChanges, 4 * size, []any{repo[:], pool[:], last, 0, 2, "", ""}},
			{"drop the gained drafts", dropGainedDrafts, 4 * size, []any{repo[:], pool[:], last, 0, 2}},
		} {
			tx, err := s.db.Write.BeginTx(ctx, nil)
			must(t, err)
			must(t, s.fixJoins(ctx, tx))
			var raw []byte
			must(t, tx.QueryRowContext(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+c.stmt, c.args...).Scan(&raw))
			must(t, tx.Rollback())
			var out []struct{ Plan map[string]any }
			must(t, json.Unmarshal(raw, &out))
			if n := rowsRead(out[0].Plan); n > c.most {
				t.Errorf("%s: read %.0f rows, at most %.0f are expected\n%s", c.name, n, c.most, raw)
			}
		}
	})
}

// rowsRead counts the rows that the scans and joins of a plan looked at.
func rowsRead(node map[string]any) float64 {
	num := func(key string) float64 { v, _ := node[key].(float64); return v }
	rows := num("Rows Removed by Join Filter")
	if node["Relation Name"] != nil || node["CTE Name"] != nil {
		rows += num("Actual Rows") + num("Rows Removed by Filter") + num("Rows Removed by Index Recheck")
	}
	rows *= num("Actual Loops")
	kids, _ := node["Plans"].([]any)
	for _, kid := range kids {
		rows += rowsRead(kid.(map[string]any))
	}
	return rows
}
