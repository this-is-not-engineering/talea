package store

import (
	"errors"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func TestDraftKeep(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		top := commit(t, s, f.app, "on the draft", map[string]string{"dir/d": "4"}, f.draft)
		ends := func(id format.ID) int64 {
			return one[int64](t, s, `SELECT expires_at FROM drafts WHERE repo_id=$1 AND changeset_id=$2`, f.app[:], id[:])
		}
		keep := func(repo string, id format.ID, days int) (DraftKeepOutput, error) {
			return s.DraftKeep(ctx, ana, DraftKeepInput{Repo: repo, ChangesetID: id, Days: days})
		}
		out, err := keep("ana/app", top, 90)
		must(t, err)
		long := now() + (89 * 24 * time.Hour).Microseconds()
		if out.ExpiresAt < long || ends(top) != out.ExpiresAt || ends(f.draft) != out.ExpiresAt {
			t.Error("not kept:", out.ExpiresAt, ends(top), ends(f.draft))
		}
		shorter, err := keep("ana/app", top, 1)
		must(t, err)
		if shorter != out {
			t.Error("shortened:", shorter)
		}
		for name, days := range map[string]int{"none": 0, "too many": 91} {
			if _, err := keep("ana/app", top, days); !errors.Is(err, format.ErrInvalid) {
				t.Error(name, err)
			}
		}
		// The draft of one repository is none of another.
		if _, err := keep("ana/copy", top, 2); !errors.Is(err, access.ErrNotFound) {
			t.Error("another repository:", err)
		}
		if _, err := s.DraftKeep(ctx, &access.Caller{Anonymous: true}, DraftKeepInput{Repo: "ana/app", ChangesetID: top, Days: 1}); !errors.Is(err, access.ErrDenied) {
			t.Error("anonymous:", err)
		}
		exec(t, s, `UPDATE repos SET mode='archived' WHERE repo_id=$1`, f.app[:])
		if _, err := keep("ana/app", top, 2); !errors.Is(err, access.ErrDenied) {
			t.Error("archived:", err)
		}
		exec(t, s, `UPDATE repos SET mode='normal' WHERE repo_id=$1`, f.app[:])
		exec(t, s, `UPDATE drafts SET expires_at=1 WHERE changeset_id=$1`, top[:])
		if _, err := keep("ana/app", top, 2); !errors.Is(err, access.ErrNotFound) {
			t.Error("a draft that has ended:", err)
		}
	})
}
