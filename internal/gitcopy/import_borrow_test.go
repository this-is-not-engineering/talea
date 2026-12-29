package gitcopy

import (
	"database/sql"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// Every branch of the source is new, but its history lies in the base of the
// pool and is not readable in the fork: it has to come from the source.
func TestImportNewOnBorrowed(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		base := e.repo("ana/base")
		e.tx(func(tx *sql.Tx) (err error) {
			info, err := e.s.RepoByID(bg, base)
			if err != nil {
				return err
			}
			_, err = e.s.ForkRepo(bg, tx, e.ana, base, store.RepoRow{Pool: info.Pool, Owner: "ana", Name: "fork", Visibility: "private",
				DefaultBranch: "refs/heads/main", Server: e.server})
			return err
		})
		r := newRemote(t)
		there := r.add(t, "app.git", source)
		im := e.importer(r.host())
		e.start("ana/base", r.URL+"/app.git", "")
		e.wantDone(im, "ana/base")
		e.copyDir(base)

		// One branch, one commit ahead of what the base has.
		tree := trimmed(t, there, "rev-parse", "trunk^{tree}")
		next := trimmed(t, there, "commit-tree", "-p", "refs/heads/trunk", "-m", "ahead", tree)
		for _, ref := range []string{"refs/heads/side", "refs/heads/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"refs/tags/light", "refs/tags/v1", "refs/tags/v1-again", "refs/tags/onfile", "refs/tags/ontree"} {
			taltest.Git(t, there, "update-ref", "-d", ref)
		}
		taltest.Git(t, there, "update-ref", "refs/heads/trunk", next)
		e.start("ana/fork", r.URL+"/app.git", "")
		report := e.wantDone(im, "ana/fork")
		if report.Refs.Created != 1 {
			t.Errorf("fork: %+v", report)
		}
		e.rows()
	})
}
