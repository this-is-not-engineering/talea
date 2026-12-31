package gitcopy

import (
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// A follow and a mirror go on at the new home of their repository.
func TestFollowAndMirrorAtANewHome(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		other, _ := pair(t, e)
		r := newRemote(t)
		source := r.add(t, "app.git", generated(t))
		forge := emptyForge(t, r, "forge.git")
		followed, mirrored := e.repo("ana/app"), e.repo("ana/out")
		e.followStart("ana/app", r.URL+"/app.git", "")
		wantFollow(t, e.followed(e.importer(r.host()), "ana/app"), "running", "")
		e.set(mirrored, "refs/heads/main", format.ID{}, e.commit(mirrored, "a", map[string]string{"f": "1\n"}))
		e.mirrorStart("ana/out", r.URL+"/forge.git", "p")
		wantFollow(t, e.mirrored(e.importer(r.host()), "ana/out"), "running", "")
		e.matches(forge, "ana/out")

		e.exec(`UPDATE homes SET server_id = $1, epoch = epoch + 1`, other.server[:])
		e.must(e.c.DropForeign(bg))
		trunk := trimmed(t, source, "rev-parse", "refs/heads/trunk~1")
		taltest.Git(t, source, "update-ref", "refs/heads/trunk", trunk)
		wantFollow(t, other.followed(other.importer(r.host()), "ana/app"), "running", "")
		now, err := other.s.RefsNow(bg, followed)
		other.must(err)
		if len(now) == 0 {
			t.Fatal("no refs")
		}
		if got := trimmed(t, ".", "ls-remote", other.url("ana/app"), "refs/heads/trunk"); got != trunk+"\trefs/heads/trunk" {
			t.Error("the follow at the new home:", got, "want", trunk)
		}
		was, err := other.s.RefsNow(bg, mirrored)
		other.must(err)
		other.set(mirrored, "refs/heads/main", was["refs/heads/main"].ID,
			other.commit(mirrored, "b", map[string]string{"f": "2\n"}, was["refs/heads/main"].ID))
		wantFollow(t, other.mirrored(other.importer(r.host()), "ana/out"), "running", "")
		other.matches(forge, "ana/out")
		st := other.follow("ana/out")
		if st.LastOKAt == nil {
			t.Error("no run of the mirror at the new home")
		}
	})
}
