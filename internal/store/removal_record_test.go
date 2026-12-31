package store

// The record of a removal after a restore: signed tails, what it may hold,
// and the state that the backup had (removal.md, "Snapshots, backups and
// restore").

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// restoredStore restores a backup, brings the newest removals/ along and opens
// it, as an operator and then the server do.
// known names the rules of the faults that tal restore is known to report.
func restoredStore(t *testing.T, s *Store, dsn, backup string, known ...string) *Store {
	t.Helper()
	dir, to := t.TempDir(), target(t, s, dsn)
	passed := 0
	sum, err := Restore(ctx, to, dir, s.bucket, backup, func(f Fault) {
		if slices.Contains(known, f.Rule) {
			passed++
		} else {
			t.Error("tal restore reports", f)
		}
	})
	must(t, err)
	if int(sum.Faults) != passed {
		t.Error("tal restore counts", sum.Faults, "faults")
	}
	if s.bucket == nil {
		// The newest records, also over those that the backup held.
		must(t, os.RemoveAll(filepath.Join(dir, "removals")))
		must(t, os.CopyFS(filepath.Join(dir, "removals"), os.DirFS(filepath.Join(s.dir, "removals"))))
	}
	d, err := db.Open(ctx, to)
	must(t, err)
	t.Cleanup(func() { d.Close() })
	again := New(d, dir)
	if s.bucket != nil {
		again.UseBucket(s.bucket)
	}
	return again
}

// noTrace looks for the texts in every column of every table and in every file.
func noTrace(t *testing.T, s *Store, texts ...string) {
	t.Helper()
	var look func(where string, b []byte)
	look = func(where string, b []byte) {
		if z, err := gzip.NewReader(bytes.NewReader(b)); err == nil {
			if raw, err := io.ReadAll(z); err == nil {
				b = raw
			}
		}
		for _, text := range texts {
			if bytes.Contains(b, []byte(text)) {
				t.Errorf("%s holds %q", where, text)
			}
		}
		var v any
		if json.Unmarshal(b, &v) == nil {
			eachString(v, func(s string) {
				if raw, err := base64.StdEncoding.DecodeString(s); err == nil && len(raw) > 0 {
					look(where+" (decoded)", raw)
				}
			})
		}
	}
	// The records hold their texts in base64, also those in a bucket.
	must(t, s.objects().List(ctx, "removals/", func(name string, _ int64, _ time.Time) error {
		b, err := s.readObject(ctx, name)
		look(name, b)
		return err
	}))
	q := `SELECT name FROM sqlite_master WHERE type='table'`
	if s.db.Postgres() {
		q = `SELECT table_name FROM information_schema.tables WHERE table_schema=current_schema()`
	}
	var tables []string
	must(t, each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var name string
		err := rows.Scan(&name)
		tables = append(tables, name)
		return err
	}, q))
	for _, table := range tables {
		must(t, each(ctx, s.db.Read, func(rows *sql.Rows) error {
			columns, err := rows.Columns()
			if err != nil {
				return err
			}
			values, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				return err
			}
			for i, v := range values {
				switch v := v.(type) {
				case []byte:
					look(table+"."+columns[i], v)
				case string:
					look(table+"."+columns[i], []byte(v))
				}
			}
			return nil
		}, `SELECT * FROM `+table))
	}
	must(t, filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		look(filepath.Base(path), b)
		return err
	}))
	if s.bucket != nil {
		if fake, ok := fakes.Load(s.bucket); ok {
			for _, text := range texts {
				if fake.(interface{ Contains(string) bool }).Contains(text) {
					t.Errorf("the bucket holds %q", text)
				}
			}
		}
	}
}

func gitOfChangeset(t *testing.T, s *Store, id format.ID) format.GitID {
	t.Helper()
	return format.GitID(one[[]byte](t, s, `SELECT git_id FROM changesets WHERE changeset_id=$1`, id[:]))
}

// The first removal that runs again takes along a file of a signed commit, so
// the signature goes earlier than in the first run. The edits of the second
// removal must fit all the same.
func TestRestoreSignedCommitAfterTwoRemovals(t *testing.T) {
	quick(t)
	for _, how := range []string{"long message", "named commit", "named tag"} {
		t.Run(how, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				inBucket(t, s)
				repo := appRepo(t, s)
				serverAdminAccount(t, s, ana)
				pool := poolID(t, s, repo)
				other := commit(t, s, repo, "one", map[string]string{"first": "a " + bucketSecret})
				move(t, s, repo, "refs/heads/other", other)
				message := secondSecret + " and " + strings.Repeat("some more words ", 60)
				gone := []string{bucketSecret, secondSecret}
				if how == "named commit" {
					message = "the private words of the message\n" + strings.Repeat("some more words ", 60)
					gone = append(gone, "private words")
				}
				in := input(t, s, repo, message, map[string]string{"second": "b " + secondSecret})
				in.Tail = format.AppendHeader(in.Tail, "gpgsig",
					[]byte("-----BEGIN PGP SIGNATURE-----\nmade-up\n-----END PGP SIGNATURE-----"))
				signed := store(t, s, in).ID
				move(t, s, repo, "refs/heads/main", signed)
				if how == "named tag" {
					const sig = "-----BEGIN PGP SIGNATURE-----\nmade-up\n-----END PGP SIGNATURE-----\n"
					taggedAs(t, s, repo, signed, "tag v1\ntagger ana <ana@example.com> 1700000000 +0000\n\nthe private words of the tag\n"+sig+sig)
					gone = append(gone, "private words")
				}
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)

				removed(t, s, repo, bucketSecret)
				second := RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: secondSecret}}}
				if how == "named commit" {
					second.Changesets = []format.ID{signed}
				}
				if how == "named tag" {
					second.Tags = []string{"v1"}
				}
				made, err := s.RemovalCreate(ctx, ana, second)
				must(t, err)
				atSwitch(t, s, made.RemovalID, func() { must(t, s.RemovalWriteFile(ctx, made.RemovalID)) })
				ended(t, s, repo, made.RemovalID)

				again := restoredStore(t, s, dsn, backup)
				ran(t, again, repo)
				for _, id := range []format.ID{other, signed} {
					if got, want := gitOfChangeset(t, again, id), gitOfChangeset(t, s, id); got != want {
						t.Errorf("git id %s, the removals made %s", got, want)
					}
				}
				want, err := s.ReadTail(ctx, repo, pool, signed)
				must(t, err)
				got, err := again.ReadTail(ctx, repo, pool, signed)
				must(t, err)
				if string(got) != string(want) {
					t.Errorf("the tail %q, the removals made %q", got, want)
				}
				noTrace(t, s, gone...)
				noTrace(t, again, gone...)
				noFaults(t, again)
			})
		})
	}
}

// The record stays after later removals, so it holds only what its own removal
// wrote: here the name of a person goes, and the lines between the places.
func TestRecordHoldsNoLaterText(t *testing.T) {
	const ident = "Eve Example <eve@example.com>"
	const key = "-----BEGIN KEY-----\nmade-up-key\n-----END KEY-----"
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		pool := poolID(t, s, repo)
		in := input(t, s, repo, "x", map[string]string{"file": ident + "\n" + secondSecret + "\n" + ident})
		in.Tail = []byte("author " + ident + " 1 +0000\ncommitter " + ident + " 2 +0000\n\n" +
			"log in with " + secondSecret + "\n" + key + "\nReviewed-by: " + ident + "\n")
		head := store(t, s, in).ID
		move(t, s, repo, "refs/heads/main", head)
		tag := taggedAs(t, s, repo, head, "tag v1\ntagger "+ident+" 3 +0000\n\nlog in with "+secondSecret+"\n")
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)

		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Literals: []RemovalLiteral{{Find: ident}, {Find: key}}, Reason: "eve leaked " + secondSecret})
		must(t, err)
		atSwitch(t, s, made.RemovalID, func() { must(t, s.RemovalWriteFile(ctx, made.RemovalID)) })
		ended(t, s, repo, made.RemovalID)
		removed(t, s, repo, secondSecret)

		noTrace(t, s, secondSecret, "eve@example.com", "made-up-key")

		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		if got, want := gitOfChangeset(t, again, head), gitOfChangeset(t, s, head); got != want {
			t.Errorf("git id %s, the removals made %s", got, want)
		}
		want, err := s.ReadTail(ctx, repo, pool, head)
		must(t, err)
		got, err := again.ReadTail(ctx, repo, pool, head)
		must(t, err)
		if string(got) != string(want) {
			t.Errorf("the tail %q, the removals made %q", got, want)
		}
		if got, want := tagGit(t, again, pool, tag), tagGit(t, s, pool, tag); got != want {
			t.Errorf("tag git id %s, the removals made %s", got, want)
		}
		noTrace(t, again, secondSecret, "eve@example.com", "made-up-key")
		noFaults(t, again)
	})
}

// A server that is stopped in the scan of a removal that runs again closes the
// repository a second time at its start, and opens it at the end.
func TestRestoreStoppedInScan(t *testing.T) {
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		head := commit(t, s, repo, "one", map[string]string{"a": bucketSecret + " " + secondSecret})
		move(t, s, repo, "refs/heads/main", head)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		removed(t, s, repo, bucketSecret)
		removed(t, s, repo, secondSecret)

		again := restoredStore(t, s, dsn, backup)
		// A step "clean" from before the backup, as of a removal that was planned: it
		// would open a repository that the run again has to keep closed.
		waiting, err := rowIDs(ctx, s.db.Read, `SELECT removal_id FROM removals`)
		must(t, err)
		for _, id := range waiting {
			must(t, again.AddRemovalSteps(ctx, id, "clean", []format.RowID{repo}))
		}
		if n := one[int](t, again, `SELECT count(*) FROM jobs WHERE job_key LIKE '% clean'`); n != 2 {
			t.Fatal("steps:", n)
		}
		must(t, again.RemovalRestore(ctx))
		if n := one[int](t, again, `SELECT count(*) FROM jobs WHERE job_key LIKE '% clean'`); n != 0 {
			t.Error(n, "steps of before stay")
		}
		// Every read of the row would parse them.
		must(t, each(ctx, again.db.Read, func(rows *sql.Rows) error {
			var request []byte
			err := rows.Scan(&request)
			if bytes.Contains(request, []byte(`"edits"`)) {
				t.Error("the request holds the edits of the record")
			}
			return err
		}, `SELECT request FROM removals WHERE state='running'`))
		ids, err := rowIDs(ctx, again.db.Read, `SELECT removal_id FROM removals WHERE state='running' ORDER BY started_at, removal_id`)
		must(t, err)
		must(t, again.RemovalScan(ctx, ids[0]))
		must(t, again.RemovalRewrite(ctx, ids[0]))
		must(t, again.RemovalSwitch(ctx, ids[0], nil))
		ended(t, again, repo, ids[0])
		stopped := false
		func() {
			fault.Hook = func(point string) {
				if point == "removal.scan" {
					panic(point)
				}
			}
			defer func() {
				fault.Hook = nil
				stopped = recover() != nil
			}()
			_ = again.RemovalScan(ctx, ids[1])
		}()
		if !stopped {
			t.Fatal("the scan passed no fault point")
		}
		ran(t, again, repo)
		if mode := one[string](t, again, `SELECT mode FROM repos WHERE repo_id=$1`, repo[:]); mode != "normal" {
			t.Error("the repository stays", mode)
		}
		noFaults(t, again)
	})
}

// A backup made while a removal built its new copies names files that the
// purge deleted afterwards. The server goes on with that removal.
func TestRestoreOfBackupDuringCopies(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		repo, id, head := removalOf(t, s, map[string]string{"a": bucketSecret}, RemovalCreateInput{
			Literals: []RemovalLiteral{{Find: bucketSecret}}})
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))
		must(t, s.RemovalWriteFile(ctx, id))
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		must(t, s.RemovalSwitch(ctx, id, nil))
		ended(t, s, repo, id)

		again := restoredStore(t, s, dsn, backup)
		must(t, again.RemovalRestore(ctx))
		must(t, again.RemovalSwitch(ctx, id, nil))
		ended(t, again, repo, id)
		if got, want := gitOfChangeset(t, again, head), gitOfChangeset(t, s, head); got != want {
			t.Errorf("git id %s, the removal made %s", got, want)
		}
		noTrace(t, again, bucketSecret)
		noFaults(t, again)
	})
}

// The edits give the new tail of the first run without its signature, also from
// a tail that has lost its signature or its x-duplicate since.
func TestTailEdits(t *testing.T) {
	ns := needles{{lit: []byte("secret"), mask: []byte("***")}}
	const head = "author a <a@example.com> 1 +0000\ncommitter a <a@example.com> 1 +0000\n"
	const sig = "gpgsig made-up\n"
	for _, x := range []struct {
		old, restored, want string
		tag                 bool
	}{
		{old: head + sig + "x-duplicate 1\n\nsecret\n", restored: head + "\nsecret\n", want: head + "x-duplicate 1\n\n***\n"},
		{old: head + "\nsecret\n", restored: head + sig + "x-duplicate 2\n\nsecret\n", want: head + "\n***\n"},
		{old: "tag v1\n\nsecret\n-----BEGIN PGP SIGNATURE-----\nmade-up\n", restored: "tag v1\n\nsecret\n", want: "tag v1\n\n***\n", tag: true},
		// A removal cuts no header of a tag.
		{old: "tag v1\ngpgsig-sha256 made-up\n\nsecret\n", restored: "tag v1\ngpgsig-sha256 made-up\n\nsecret\n",
			want: "tag v1\ngpgsig-sha256 made-up\n\n***\n", tag: true},
		// A header of the writer's own is not copied into the record.
		{old: head + "x-duplicate made-up-text\n\nsecret\n", restored: head + "\nsecret\n", want: head + "\n***\n"},
	} {
		edits := tailEdits(ns, []byte(x.old), ns.replace([]byte(x.old)), x.tag)
		if got := edited(plainTail([]byte(x.restored), x.tag), edits); string(got) != x.want {
			t.Errorf("%q: got %q, want %q", x.old, got, x.want)
		}
	}
}

// eachString calls f with every string of a decoded JSON value.
func eachString(v any, f func(string)) {
	switch v := v.(type) {
	case string:
		f(v)
	case []any:
		for _, x := range v {
			eachString(x, f)
		}
	case map[string]any:
		for _, x := range v {
			eachString(x, f)
		}
	}
}

// taggedAs stores an annotated tag on a changeset and lets refs/tags/v1 name it.
func taggedAs(t *testing.T, s *Store, repo format.RowID, target format.ID, tail string) format.ID {
	t.Helper()
	git := gitOfChangeset(t, s, target)
	id := format.GitHash("tag", format.TagBytes(git, format.TargetChangeset, []byte(tail)))
	b, err := s.NewBulk(ctx, repo, nil)
	must(t, err)
	ids, _, err := b.Tags(ctx, []Tag{{Git: id, Target: git, Kind: format.TargetChangeset, Tail: []byte(tail)}})
	must(t, err)
	tag := ids[id]
	call := callOf(repo, to("refs/tags/v1", format.ID{}, tag))
	call.JustStored = []format.ID{tag}
	moveAll(t, s, call)
	return tag
}
