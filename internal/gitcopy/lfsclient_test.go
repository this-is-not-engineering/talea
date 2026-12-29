package gitcopy

// large-files.md, "Tests that prove it" 9: an import from a source whose LFS
// server lacks one object and sends another to an address that is not allowed.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func TestImportLFS(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const direct, lacking, away, moved = "kept at the source", "not there at first", "sent to a private address", "behind a redirect"
		var mu sync.Mutex
		var other []http.Header  // what the second host got
		var loading format.RowID // the repository of the run that asks
		second := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			mu.Lock()
			other = append(other, q.Header.Clone())
			mu.Unlock()
			w.Write([]byte(moved))
		}))
		t.Cleanup(second.Close)

		r := newRemote(t)
		r.password = oidOf("any password")
		git := r.Config.Handler
		have := map[string]string{oidOf(direct): direct, oidOf(away): away, oidOf(moved): moved}
		r.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasSuffix(q.URL.Path, "/info/lfs/objects/batch"):
				if user, password, ok := q.BasicAuth(); !ok || user != "ana" || password != r.password {
					w.WriteHeader(401)
					return
				}
				// Maintenance does not wait for the downloads.
				ctx, cancel := context.WithTimeout(q.Context(), 5*time.Second)
				defer cancel()
				if release, err := e.c.Maintenance(ctx, loading); err != nil {
					t.Error("the maintenance lock is held during the downloads:", err)
				} else {
					release()
				}
				var in struct{ Objects []lfsObject }
				json.NewDecoder(q.Body).Decode(&in)
				var out []lfsAnswer
				for _, o := range in.Objects {
					a := lfsAnswer{lfsObject: o}
					switch data, ok := have[o.OID]; {
					case !ok:
						a.Error = &lfsFault{404, "no"}
					case data == away:
						a.Actions = map[string]lfsAction{"download": {Href: "https://127.0.0.2/x"}}
					default:
						a.Actions = map[string]lfsAction{"download": {Href: r.URL + "/object/" + o.OID, Header: map[string]string{"X-Link": "for this host"}}}
					}
					out = append(out, a)
				}
				json.NewEncoder(w).Encode(map[string]any{"objects": out})
			case strings.HasPrefix(q.URL.Path, "/object/"):
				switch data := have[strings.TrimPrefix(q.URL.Path, "/object/")]; {
				case q.Header.Get("X-Link") == "" || q.Header.Get("Authorization") == "":
					w.WriteHeader(401)
				case data == moved:
					http.Redirect(w, q, second.URL+"/elsewhere", http.StatusFound)
				default:
					w.Write([]byte(data))
				}
			default:
				git.ServeHTTP(w, q)
			}
		})

		source := t.TempDir()
		taltest.Git(t, source, "init", "-q", "-b", "main")
		for i, data := range []string{direct, lacking, away, moved} {
			if err := os.WriteFile(filepath.Join(source, string(rune('a'+i))), []byte(pointerFor(data)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		taltest.Git(t, source, "add", "-A")
		taltest.Git(t, source, "commit", "-q", "-m", "pointers")
		r.add(t, "app.git", source)

		repo := e.repo("ana/app")
		loading = repo
		im := e.importer(r.host(), second.Listener.Addr().String())
		held := func(data string) bool {
			t.Helper()
			_, ok, err := e.s.ObjectReadable(bg, repo, format.ID(sha256.Sum256([]byte(data))))
			e.must(err)
			return ok
		}
		e.start("ana/app", r.URL+"/app.git", r.password)
		report := e.wantDone(im, "ana/app")
		missing := []string{oidOf(away), oidOf(lacking)}
		slices.Sort(missing)
		slices.Sort(report.LFS.Missing)
		if report.LFS.Pointers != 4 || report.LFS.Fetched != 2 || !slices.Equal(report.LFS.Missing, missing) {
			t.Errorf("report: %+v", report.LFS)
		}
		if !held(direct) || !held(moved) || held(lacking) || held(away) {
			t.Error("objects:", held(direct), held(moved), held(lacking), held(away))
		}
		if len(other) != 1 || other[0].Get("Authorization") != "" || other[0].Get("X-Link") != "" {
			t.Errorf("the second host got %v", other)
		}

		// A second run gets what was missing.
		mu.Lock()
		have[oidOf(lacking)] = lacking
		mu.Unlock()
		e.start("ana/app", r.URL+"/app.git", r.password)
		report = e.wantDone(im, "ana/app")
		if report.LFS.Fetched != 1 || !slices.Equal(report.LFS.Missing, []string{oidOf(away)}) || !held(lacking) {
			t.Errorf("second run: %+v", report.LFS)
		}

		// A follow tries what is missing again, also when the source did not move.
		const late = "comes later"
		source2 := t.TempDir()
		taltest.Git(t, source2, "init", "-q", "-b", "main")
		if err := os.WriteFile(filepath.Join(source2, "a"), []byte(pointerFor(late)), 0o600); err != nil {
			t.Fatal(err)
		}
		taltest.Git(t, source2, "add", "-A")
		taltest.Git(t, source2, "commit", "-q", "-m", "late")
		r.add(t, "late.git", source2)
		following := e.repo("ana/following")
		loading = following
		e.followStart("ana/following", r.URL+"/late.git", r.password)
		wantFollow(t, e.followed(im, "ana/following"), "running", "")
		mu.Lock()
		have[oidOf(late)] = late
		mu.Unlock()
		wantFollow(t, e.followed(im, "ana/following"), "running", "")
		if _, ok, err := e.s.ObjectReadable(bg, following, format.ID(sha256.Sum256([]byte(late)))); err != nil || !ok {
			t.Error("a follow did not try again:", ok, err)
		}

		// .lfsconfig names another server: the objects stay there.
		if err := os.WriteFile(filepath.Join(source, ".lfsconfig"), []byte("[lfs]\n\turl = https://lfs.example.com/a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		taltest.Git(t, source, "add", "-A")
		taltest.Git(t, source, "commit", "-q", "-m", "elsewhere")
		r.add(t, "moved.git", source)
		loading = e.repo("ana/elsewhere")
		e.start("ana/elsewhere", r.URL+"/moved.git", r.password)
		report = e.wantDone(im, "ana/elsewhere")
		if report.LFS.Fetched != 0 || len(report.LFS.Missing) != 0 || report.LFS.Pointers != 4 {
			t.Errorf("elsewhere: %+v", report.LFS)
		}
	})
}

// A follow runs every minute. It does not load a removed object at all, and one
// that came with other bytes not again for a while: both count against
// upload_bytes_per_day.
func TestFollowLFSLoadsOnce(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const removed, wrong = "removed here", "what the pointer names"
		var mu sync.Mutex
		got := map[string]int{}
		r := newRemote(t)
		git := r.Config.Handler
		r.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasSuffix(q.URL.Path, "/info/lfs/objects/batch"):
				var in struct{ Objects []lfsObject }
				json.NewDecoder(q.Body).Decode(&in)
				var out []lfsAnswer
				for _, o := range in.Objects {
					out = append(out, lfsAnswer{lfsObject: o, Actions: map[string]lfsAction{"download": {Href: r.URL + "/object/" + o.OID}}})
				}
				json.NewEncoder(w).Encode(map[string]any{"objects": out})
			case strings.HasPrefix(q.URL.Path, "/object/"):
				oid := strings.TrimPrefix(q.URL.Path, "/object/")
				got[oid]++
				if oid == oidOf(wrong) {
					w.Write([]byte(strings.ToUpper(wrong)))
				} else {
					w.Write([]byte(removed))
				}
			default:
				git.ServeHTTP(w, q)
			}
		})

		source := t.TempDir()
		taltest.Git(t, source, "init", "-q", "-b", "main")
		for name, data := range map[string]string{"a": removed, "b": wrong} {
			if err := os.WriteFile(filepath.Join(source, name), []byte(pointerFor(data)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		taltest.Git(t, source, "add", "-A")
		taltest.Git(t, source, "commit", "-q", "-m", "pointers")
		r.add(t, "app.git", source)

		repo := e.repo("ana/app")
		var pool []byte
		e.must(e.d.Read.QueryRowContext(bg, `SELECT pool_id FROM repos WHERE repo_id=$1`, repo[:]).Scan(&pool))
		oid := sha256.Sum256([]byte(removed))
		e.tx(func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(bg, `INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at)
				VALUES ($1,$1,$2,'done','',0,'test',$3,1)`, repo[:], pool, e.ana.Principal[:]); err != nil {
				return err
			}
			_, err := tx.ExecContext(bg, `INSERT INTO removal_targets (removal_id, kind, target_id, pool_id) VALUES ($1,'lfs',$2,$3)`,
				repo[:], oid[:], pool)
			return err
		})
		im := e.importer(r.host())
		e.followStart("ana/app", r.URL+"/app.git", "")
		for range 3 {
			wantFollow(t, e.followed(im, "ana/app"), "running", "")
		}
		mu.Lock()
		defer mu.Unlock()
		if got[oidOf(removed)] != 0 || got[oidOf(wrong)] != 1 {
			t.Errorf("downloads: removed %d, wrong bytes %d", got[oidOf(removed)], got[oidOf(wrong)])
		}
	})
}
