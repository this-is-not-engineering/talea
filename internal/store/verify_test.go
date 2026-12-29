package store

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

func verify(t testing.TB, s *Store) (Summary, []Fault) {
	t.Helper()
	var faults []Fault
	sum, err := s.Verify(ctx, false, func(f Fault) { faults = append(faults, f) })
	must(t, err)
	if sum.Faults != len(faults) {
		t.Errorf("Faults = %d, %d told", sum.Faults, len(faults))
	}
	return sum, faults
}

type someData struct {
	repo, pool        format.RowID
	first, second     format.ID
	merged, tag       format.ID
	small, big, point format.ID // contents: kept raw, compressed, an LFS pointer
}

// someHistory is data with all that verify reads: a delta tree, a merge, a
// deletion, a pointer and an annotated tag.
func someHistory(t testing.TB, s *Store) (h someData) {
	t.Helper()
	h.repo, h.pool = newRepo(t, s, "r")
	pointer := string(format.FormatPointer(format.Pointer{OID: [32]byte{1}, Size: 5}))
	files := wide()
	files["small"], files["big"], files["p"] = "raw", strings.Repeat("compress me ", 1000), pointer
	h.first = commit(t, s, h.repo, "one", files)
	h.second = commit(t, s, h.repo, "two", map[string]string{"dir/file00": "two", "small": gone}, h.first)
	side := commit(t, s, h.repo, "side", map[string]string{"s": "side"}, h.first)
	h.merged = commit(t, s, h.repo, "merge", map[string]string{"s": "side"}, h.second, side)
	move(t, s, h.repo, "refs/heads/main", h.merged)
	h.small, _ = format.HashContent([]byte("raw"))
	h.big, _ = format.HashContent([]byte(files["big"]))
	h.point, _ = format.HashContent([]byte(pointer))

	key := one[[]byte](t, s, `SELECT salt_key FROM pools`)
	tailOfTag, err := format.NewTagTail("v1", format.Ident{Name: "ana", Email: "ana@tal.invalid", Time: 1}, "v1\n")
	must(t, err)
	tag := &format.Tag{Kind: format.TargetChangeset, Target: h.merged, Tail: tailOfTag}
	proof, err := tag.Seal(key)
	must(t, err)
	h.tag = proof.ID()
	target := format.GitID(one[[]byte](t, s, `SELECT git_id FROM changesets WHERE changeset_id=$1`, h.merged[:]))
	git := format.GitHash("tag", format.TagBytes(target, format.TargetChangeset, tailOfTag))
	exec(t, s, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
		h.pool[:], h.tag[:], git[:], h.merged[:], tailOfTag)
	return h
}

func flipped(b []byte, at int) []byte {
	b = bytes.Clone(b)
	b[(at+len(b))%len(b)] ^= 1
	return b
}

func contentFile(t testing.TB, s *Store, id format.ID) string {
	t.Helper()
	_, name, pool := fileBytes(t, s, id)
	return s.contentPath(&Content{pool: pool, name: name})
}

// storage.md, test 13, and each column that a rule reads.
func TestVerifyDamage(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		h := someHistory(t, s)
		sum, faults := verify(t, s)
		if len(faults) != 0 {
			t.Fatalf("faults on good data: %v", faults)
		}
		if sum.Changesets != 4 || sum.Tags != 1 || sum.Contents == 0 || sum.Trees == 0 || sum.Rules != len(Rules) {
			t.Errorf("summary %+v", sum)
		}

		expect := func(t *testing.T, rule string, object []byte) {
			t.Helper()
			_, faults := verify(t, s)
			if !slices.ContainsFunc(faults, func(f Fault) bool {
				return f.Rule == rule && (object == nil || f.Object[1] == hex.EncodeToString(object))
			}) {
				t.Errorf("no fault %s of %x in %v", rule, object, faults)
			}
		}
		damage := func(t *testing.T, rule string, object []byte, change, restore string, args, back []any) {
			t.Helper()
			exec(t, s, change, args...)
			expect(t, rule, object)
			exec(t, s, restore, back...)
		}
		flip := func(name, rule, table, col, key string, id []byte, at int) {
			t.Run(name, func(t *testing.T) {
				was := one[[]byte](t, s, `SELECT `+col+` FROM `+table+` WHERE `+key+`=$1`, id)
				set := `UPDATE ` + table + ` SET ` + col + `=$1 WHERE ` + key + `=$2`
				damage(t, rule, id, set, set, []any{flipped(was, at), id}, []any{was, id})
			})
		}
		root := one[[]byte](t, s, `SELECT tree_id FROM changesets WHERE changeset_id=$1`, h.first[:])
		delta := one[[]byte](t, s, `SELECT tree_id FROM trees WHERE base_id IS NOT NULL LIMIT 1`)
		flip("tail", "changeset_bytes", "changesets", "tail", "changeset_id", h.second[:], -2)
		flip("git id of a changeset", "changeset_bytes", "changesets", "git_id", "changeset_id", h.merged[:], 0)
		flip("tree data", "tree_bytes", "trees", "data", "tree_id", root, -1)
		flip("difference of a tree", "tree_bytes", "trees", "data", "tree_id", delta, -1)
		flip("git id of a tree", "tree_bytes", "trees", "git_id", "tree_id", root, 0)
		flip("git id of a content", "content_bytes", "contents", "git_id", "content_id", h.big[:], 0)
		flip("pointer", "content_bytes", "lfs_pointers", "oid", "content_id", h.point[:], 0)
		flip("tag tail", "tag_bytes", "tags", "tail", "tag_id", h.tag[:], -2)
		flip("git id of a tag", "tag_bytes", "tags", "git_id", "tag_id", h.tag[:], 0)

		for name, stmt := range map[string]string{
			"generation": `UPDATE changesets SET generation=generation+$1 WHERE changeset_id=$2`,
			"committed":  `UPDATE changesets SET committed_at=committed_at+$1 WHERE changeset_id=$2`,
		} {
			t.Run(name, func(t *testing.T) {
				damage(t, "changeset_bytes", h.second[:], stmt, stmt, []any{1, h.second[:]}, []any{-1, h.second[:]})
			})
		}
		t.Run("path of a change", func(t *testing.T) {
			set := `UPDATE changeset_files SET path=$1 WHERE changeset_id=$2 AND path=$3`
			was, is := []byte("dir/file00"), []byte("dir/file0x")
			damage(t, "changeset_bytes", h.second[:], set, set, []any{is, h.second[:], was}, []any{was, h.second[:], is})
		})
		t.Run("received git tree", func(t *testing.T) {
			git := append([]byte{1}, make([]byte, 19)...)
			damage(t, "tag_bytes", git, `INSERT INTO git_trees (pool_id, git_id, data) VALUES ($1,$2,$3)`,
				`DELETE FROM git_trees WHERE git_id=$1`, []any{h.pool[:], git, []byte("x")}, []any{git})
		})
		for name, id := range map[string]format.ID{"raw file": h.small, "compressed file": h.big} {
			t.Run(name, func(t *testing.T) {
				path := contentFile(t, s, id)
				was, err := os.ReadFile(path)
				must(t, err)
				must(t, os.WriteFile(path, flipped(was, len(was)/2), 0o600))
				expect(t, "content_bytes", id[:])
				must(t, os.Remove(path))
				expect(t, "content_bytes", id[:])
				must(t, os.WriteFile(path, was, 0o600))
			})
		}
		if _, faults := verify(t, s); len(faults) != 0 {
			t.Errorf("faults after all was put back: %v", faults)
		}

		// reached is the one thing that verify can repair.
		exec(t, s, `UPDATE reached SET depth=depth-1`)
		expect(t, "reached", nil)
		sum, err := s.Verify(ctx, true, func(f Fault) { t.Errorf("after --rebuild: %v", f) })
		must(t, err)
		if sum.Faults != 0 {
			t.Errorf("%+v", sum)
		}
	})
}

// A file without a row is a count for 7 days, then a fault, and the sweep takes
// it. A file that a job unlink names stays.
func TestSweep(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		commit(t, s, repo, "kept", map[string]string{"a": "kept"})
		dropped := commit(t, s, repo, "dropped", map[string]string{"b": "dropped"})
		expireNow(t, s, dropped)
		runExpire(t, s)
		stray, err := content(s, repo, "no row")
		must(t, err)
		junk := filepath.Join(s.dir, "contents", "junk")
		must(t, os.WriteFile(junk, nil, 0o600))

		sum, faults := verify(t, s)
		if len(faults) != 0 || sum.FilesWithoutRow != 2 {
			t.Fatalf("young files: %+v %v", sum, faults)
		}
		must(t, s.Sweep(ctx))
		if files(t, s) != 4 {
			t.Fatalf("the sweep took a young file: %d left", files(t, s))
		}
		long := time.Now().Add(-strayKept - time.Hour)
		must(t, filepath.WalkDir(filepath.Join(s.dir, "contents"), func(path string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			return os.Chtimes(path, long, long)
		}))
		_, faults = verify(t, s)
		if len(faults) != 2 || faults[0].Rule != "files_without_row" {
			t.Errorf("old files: %v", faults)
		}
		must(t, s.Sweep(ctx))
		if files(t, s) != 2 {
			t.Errorf("%d files, want the kept one and the one that unlink names", files(t, s))
		}
		if _, err := os.Stat(s.contentPath(stray)); !os.IsNotExist(err) {
			t.Error("the stray is there")
		}
	})
}
