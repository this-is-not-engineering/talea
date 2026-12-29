package merge

// large-files.md, "How an agent writes a large file" and "The pointer rule".

import (
	"crypto/sha256"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

func pointerText(data string) string {
	return string(format.FormatPointer(format.Pointer{OID: sha256.Sum256([]byte(data)), Size: int64(len(data))}))
}

func TestLargeFiles(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		large, typed := "\x00large\r\nbytes", "typed\r\nby hand\n"
		first := e.create(in(root,
			text(".gitattributes", "*.psd filter=lfs diff=lfs merge=lfs -text\n"),
			Change{Path: "a.psd", ContentID: e.upload(large)}, text("b.psd", typed), text("empty.psd", "")))
		if want := []string{"a.psd", "b.psd"}; !slices.Equal(first.LFSPaths, want) {
			t.Errorf("lfs_paths %q", first.LFSPaths)
		}
		if !strings.Contains(first.Text(), "Git LFS") {
			t.Error(first.Text())
		}
		tree := e.tree(first.ChangesetID)
		if tree["a.psd"] != pointerText(large) || tree["b.psd"] != pointerText(typed) || tree["empty.psd"] != "" {
			t.Errorf("tree %q", tree)
		}

		// The pointer that is here already may be copied by hand; one for bytes
		// that are not here may not, also on a path that is not in LFS.
		second := e.create(in(first.ChangesetID, text("copy.psd", pointerText(large)), text("plain", pointerText(typed))))
		if second.LFSPaths != nil {
			t.Errorf("lfs_paths %q", second.LFSPaths)
		}
		for name, c := range map[string]Change{
			"lfs_object_missing": text("x.psd", pointerText("nowhere")),
			"lfs_edits":          edit("a.psd", "version", "v"),
		} {
			r := e.refused(e.ana, in(first.ChangesetID, c), format.ErrInvalid)
			if got := reasonsOf(r); !slices.Equal(got, []string{c.Path + " " + name}) {
				t.Errorf("got %q", got)
			}
		}

		// .lfsconfig that names another server: the objects live there.
		config := "[lfs]\n\turl = https://lfs.example.com/a\n"
		e.create(in(first.ChangesetID, text(".lfsconfig", config), text("elsewhere", pointerText("nowhere"))))
		third := e.create(in(first.ChangesetID, text(".lfsconfig", "[lfs]\n\tfetchexclude = x\n")))
		e.refused(e.ana, in(third.ChangesetID, text("elsewhere", pointerText("nowhere"))), format.ErrInvalid)
		e.refused(e.ana, in(first.ChangesetID, text(".lfsconfig", "[lfs\n"), text("elsewhere", pointerText("nowhere"))), format.ErrInvalid)

		// Over 100 MiB of ordinary content.
		big := e.upload(strings.Repeat("a", 100<<20+1))
		r := e.refused(e.ana, in(first.ChangesetID, Change{Path: "big.bin", ContentID: big}), format.ErrTooLarge)
		if !strings.Contains(r.Message, "Git LFS") {
			t.Error(r.Message)
		}
		out := e.create(in(first.ChangesetID, Change{Path: "big.psd", ContentID: big}))
		if !slices.Equal(out.LFSPaths, []string{"big.psd"}) {
			t.Errorf("lfs_paths %q", out.LFSPaths)
		}
	})
}

// large-files.md, "Tests that prove it" 11: an image keeps its content id
// through from, content_id and delete.
func TestImageKeepsItsID(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		image := "\x89PNG\r\n\x1a\n\x00\x00 not a whole image"
		id, _ := format.HashContent([]byte(image))
		first := e.create(in(root, Change{Path: "a.png", ContentID: e.upload(image)}))
		moved := e.create(in(first.ChangesetID, Change{Path: "b.png", From: &From{first.ChangesetID.String(), "a.png"}}, Change{Path: "a.png", Delete: true}))
		again := e.create(in(moved.ChangesetID, Change{Path: "c.png", ContentID: id.String()}))
		if tree := e.tree(again.ChangesetID); len(tree) != 2 || tree["b.png"] != image || tree["c.png"] != image {
			t.Errorf("tree %q", tree)
		}
	})
}

// A large file of a fork comes with its changeset when it lands in the source
// repository, with its own id and rebased.
func TestLandFromForkBringsObjects(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{".gitattributes": "*.bin filter=lfs\n"})
		e.land(landIn(base))
		_, err := e.s.RepoFork(ctx, e.ana, format.RowID{}, store.RepoForkInput{Repo: "ana/shop", To: "ana/fork"})
		e.must(err)
		for _, how := range []string{"exact", "squash"} {
			data := "\x00bytes of " + how
			c := in(base, text(how+".bin", data))
			c.Repo = "ana/fork"
			call := landIn(e.create(c).ChangesetID)
			call.SourceRepo, call.How = "ana/fork", how
			if how == "squash" {
				call.Message = how
			}
			oid := format.ID(sha256.Sum256([]byte(data)))
			if _, ok, err := e.s.ObjectReadable(ctx, e.repo.ID, oid); err != nil || ok {
				t.Fatal(how, "before:", ok, err)
			}
			e.land(call)
			if _, ok, err := e.s.ObjectReadable(ctx, e.repo.ID, oid); err != nil || !ok {
				t.Error(how, "after:", ok, err)
			}
		}
	})
}
