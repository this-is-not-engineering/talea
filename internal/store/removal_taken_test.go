package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// A commit or tag that is byte for byte the new form of one in the removal
// takes its git id. The removal chooses another one and ends (removal.md,
// "Step 7").
func TestRemovalNewIDTaken(t *testing.T) {
	const masked = "S=***REMOVED***"
	for _, point := range []string{"removal.rewrite", "removal.searched", "removal.switch_round", "removal.in_switch"} {
		for _, kind := range []string{"commits", "tag", "tag on a commit", "again and again"} {
			// Inside the switch the pool is held: what comes then waits.
			if point == "removal.in_switch" && kind == "again and again" {
				continue
			}
			t.Run(point+"/"+kind, func(t *testing.T) {
				eachStore(t, func(t *testing.T, s *Store) {
					owner(t, s)
					serverAdminAccount(t, s, ana)
					app, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app"})
					must(t, err)
					pool := poolID(t, s, app.ID)
					base := commit(t, s, app.ID, "base", map[string]string{"b": "b"})
					first_ := commit(t, s, app.ID, "one", map[string]string{"s": "S=" + shortSecret}, base)
					two := commit(t, s, app.ID, "two", map[string]string{"o": "o"}, first_)
					move(t, s, app.ID, main_, two)
					git := func(table, column string, id format.ID) format.GitID {
						return format.GitID(one[[]byte](t, s, `SELECT git_id FROM `+table+` WHERE pool_id=$1 AND `+column+`=$2`, pool[:], id[:]))
					}
					gitOf := func(id format.ID) format.GitID { return git("changesets", "changeset_id", id) }
					tagOn := func(repo format.RowID, target format.GitID, name, message string) (format.ID, format.GitID) {
						text := []byte("tag " + name + "\ntagger ana <ana@example.com> 1700000000 +0000\n\n" + message + "\n")
						id := format.GitHash("tag", format.TagBytes(target, format.TargetChangeset, text))
						b, err := s.NewBulk(ctx, repo, nil)
						must(t, err)
						ids, _, err := b.Tags(ctx, []Tag{{Git: id, Target: target, Kind: format.TargetChangeset, Tail: text}})
						must(t, err)
						return ids[id], id
					}
					v1, _ := tagOn(app.ID, gitOf(base), "v1", shortSecret)
					v2, _ := tagOn(app.ID, gitOf(two), "v2", "clean")
					fork := forkOf(t, s, app.ID, "copy")

					made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", Literals: theText.Literals})
					must(t, err)
					id := made.RemovalID
					must(t, s.RemovalScan(ctx, id, func(clean []format.RowID, _ []format.GitID) error {
						for _, repo := range clean {
							must(t, s.RemovalOpenClean(ctx, id, repo))
						}
						return nil
					}))
					startNow(t, s, id)

					// The new form of the first commit, as the rows have it now.
					first := func() format.ID {
						in := input(t, s, fork, "one", map[string]string{"s": masked}, base)
						var tail []byte
						if err := s.db.Read.QueryRowContext(ctx, `SELECT new_tail FROM removal_rewrites WHERE removal_id=$1 AND object_id=$2`,
							id[:], first_[:]).Scan(&tail); err == nil && tail != nil {
							in.Tail = tail
						}
						return store(t, s, in).ID
					}
					var came []format.GitID // what arrived, by git id
					arrive := func() {
						switch kind {
						case "tag":
							_, git := tagOn(fork, gitOf(base), "v1", "***REMOVED***")
							came = append(came, git)
						default:
							a := first()
							b := commit(t, s, fork, "two", map[string]string{"o": "o"}, a)
							came = append(came, gitOf(a), gitOf(b))
							if kind == "tag on a commit" {
								_, git := tagOn(fork, gitOf(b), "v2", "clean")
								came = append(came, git)
							}
						}
					}
					times := 1
					if kind == "again and again" {
						times = 3 * 2 * maxRounds // more than one job tries
					}
					arrived, waiting := 0, make(chan struct{})
					fault.Hook = func(p string) {
						if p != point || arrived == times {
							return
						}
						arrived++
						if point != "removal.in_switch" {
							arrive()
							return
						}
						// The write waits for the switch and then finds the row.
						go func() {
							defer close(waiting)
							arrive()
						}()
					}
					defer func() { fault.Hook = nil }()
					must(t, s.RemovalRewrite(ctx, id))
					phase := func() string { return one[string](t, s, `SELECT phase FROM removals WHERE removal_id=$1`, id[:]) }
					// The job tries again after "unavailable".
					for try := 0; phase() != "open"; try++ {
						if try == 5 {
							t.Fatal("the removal does not end:", err)
						}
						if err = s.RemovalHold(ctx, id); err == nil {
							err = s.RemovalSwitch(ctx, id, nil)
						}
						if err != nil {
							t.Log(err)
						}
					}
					if arrived != times && point != "removal.searched" {
						t.Fatal("the point was reached", arrived, "times")
					}
					// Each that came took an id, so the removal went on to the next.
					if kind == "again and again" && point != "removal.searched" {
						tail, err := s.ReadTail(ctx, app.ID, pool, first_)
						must(t, err)
						ids := map[format.GitID]bool{} // of the first commit, as it came
						for i := 0; i < len(came); i += 2 {
							ids[came[i]] = true
						}
						if !strings.Contains(string(tail), fmt.Sprintf("x-duplicate %d\n", len(ids))) {
							t.Errorf("the first commit: %q", tail)
						}
						if len(ids) <= 2*maxRounds {
							t.Errorf("only %d ids were taken", len(ids))
						}
					}
					if point == "removal.in_switch" {
						<-waiting
					}
					new1, new2 := gitOf(first_), gitOf(two)
					// What waited for the switch found the rows; what came before kept its own.
					for _, git := range came {
						ids := []format.GitID{new1, new2, tagGit(t, s, pool, v1), tagGit(t, s, pool, v2)}
						if slices.Contains(ids, git) != (point == "removal.in_switch") {
							t.Error("the git id of what came:", git)
						}
					}
					message, err := s.ReadTag(ctx, app.ID, pool, v1)
					must(t, err)
					if strings.Contains(string(message), shortSecret) {
						t.Errorf("the tag says %q", message)
					}
					noFaults(t, s)
				})
			})
		}
	}
}

func tagGit(t *testing.T, s *Store, pool format.RowID, tag format.ID) format.GitID {
	t.Helper()
	return format.GitID(one[[]byte](t, s, `SELECT git_id FROM tags WHERE pool_id=$1 AND tag_id=$2`, pool[:], tag[:]))
}
