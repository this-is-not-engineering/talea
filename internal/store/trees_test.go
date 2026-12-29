package store

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// A large directory that changes a little is stored as a diff, at most 31 deep,
// and reads back as it was.
func TestTreeBases(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "r")
		files := map[string]string{}
		for i := range 60 {
			files[fmt.Sprintf("wide/file-%03d", i)] = "same"
		}
		last := commit(t, s, repo, "start", files)
		want := []format.ID{last}
		for i := range 40 {
			change := map[string]string{fmt.Sprintf("wide/file-%03d", i): fmt.Sprint(i), fmt.Sprintf("wide/added-%03d", i): "new"}
			if i > 0 {
				change[fmt.Sprintf("wide/added-%03d", i-1)] = gone
			}
			last = commit(t, s, repo, fmt.Sprint(i), change, last)
			want = append(want, last)
		}
		if deepest := one[int](t, s, `SELECT max(base_depth) FROM trees`); deepest != maxBases {
			t.Errorf("deepest chain %d, want %d", deepest, maxBases)
		}
		if n := one[int](t, s, `SELECT count(*) FROM trees WHERE base_id IS NOT NULL AND length(data) > 500`); n != 0 {
			t.Errorf("%d diffs are not small", n)
		}
		fresh := New(s.db, s.dir) // no cache
		for step, id := range want {
			root := format.ID(one[[]byte](t, s, `SELECT tree_id FROM changesets WHERE changeset_id=$1`, id[:]))
			nodes, err := fresh.ReadTrees(ctx, pool, []format.ID{root})
			must(t, err)
			sub, err := fresh.ReadTrees(ctx, pool, []format.ID{nodes[0].Entries[0].ID})
			must(t, err)
			if nodes[0].ID() != root || sub[0].ID() != nodes[0].Entries[0].ID {
				t.Fatalf("step %d reads back as other trees", step)
			}
			count := 60
			if step > 0 {
				count++ // one added file at a time
			}
			if len(sub[0].Entries) != count {
				t.Fatalf("step %d has %d files, want %d", step, len(sub[0].Entries), count)
			}
		}

		if _, err := s.ReadTrees(ctx, pool, make([]format.ID, maxReadTree+1)); !errors.Is(err, format.ErrInvalid) {
			t.Errorf("65 trees: %v", err)
		}
		if _, err := s.ReadTrees(ctx, pool, []format.ID{{9}}); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("unknown tree: %v", err)
		}
		// A damaged list is reported, not read as something else.
		exec(t, s, `UPDATE trees SET data=$1`, []byte{200})
		if _, err := New(s.db, s.dir).ReadTrees(ctx, pool, []format.ID{format.ID(one[[]byte](t, s, `SELECT tree_id FROM changesets WHERE changeset_id=$1`, last[:]))}); !errors.Is(err, format.ErrDamaged) {
			t.Errorf("damaged tree: %v", err)
		}
	})
}

// entriesFrom makes a sorted list of valid entries from any bytes.
func entriesFrom(data []byte) []format.Entry {
	modes := []format.Mode{format.ModeFile, format.ModeExecutable, format.ModeLink, format.ModeSubmodule, format.ModeDir, format.ModeDirReceived}
	byName := map[string]format.Entry{}
	for len(data) >= 3 {
		e := format.Entry{Name: data[:1], Mode: modes[int(data[1])%len(modes)]}
		v := data[2]
		if e.Mode != format.ModeSubmodule {
			e.ID[0] = v
		}
		if e.Mode < format.ModeSubmodule {
			e.Size = uint64(v) * 1000
		}
		e.Git[19] = v
		byName[string(e.Name)] = e
		data = data[3:]
	}
	var out []format.Entry
	for _, e := range byName {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b format.Entry) int { return bytes.Compare(a.Name, b.Name) })
	return out
}

func same(a, b []format.Entry) bool { return bytes.Equal(encodeEntries(a), encodeEntries(b)) }

func FuzzTreeDelta(f *testing.F) {
	f.Add([]byte("a01b12"), []byte("a01c23"), []byte{3, 'a'})
	f.Add([]byte{}, []byte("x40y51"), []byte{})
	f.Fuzz(func(t *testing.T, a, b, raw []byte) {
		base, next := entriesFrom(a), entriesFrom(b)
		for _, list := range [][]format.Entry{base, next} {
			got, err := decodeEntries(encodeEntries(list))
			if err != nil || !same(got, list) {
				t.Fatalf("round trip of %v gave %v, %v", list, got, err)
			}
		}
		diff, err := decodeEntries(diffEntries(base, next))
		if err != nil {
			t.Fatal(err)
		}
		if got := applyEntries(base, diff); !same(got, next) {
			t.Fatalf("apply(base, diff(base, x)) = %v, want %v", got, next)
		}
		decodeEntries(raw) // any bytes: an error, never a panic
	})
}
