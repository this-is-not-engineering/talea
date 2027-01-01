package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	osexec "os/exec" // the tests have a function exec
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// The points of quality.md that the store has: a child process runs one step and
// kills itself at the point. The parent looks at what stays and does the step
// again.

const crashData = "crashed upload"

// TestCrashChild is the child. In a normal run it does nothing.
func TestCrashChild(t *testing.T) {
	point := os.Getenv("TAL_CRASH")
	if point == "" {
		return
	}
	dsn, dir, extra := os.Getenv("TAL_CRASH_DSN"), os.Getenv("TAL_CRASH_DIR"), os.Getenv("TAL_CRASH_EXTRA")
	os.Setenv("TAL_TEST_KILL", point+":1")
	taltest.SetHook()
	if point == "restore.contents_copied" {
		_, err := Restore(ctx, dsn, dir, nil, extra, func(Fault) {})
		t.Fatal("not killed", err)
	}
	d, err := db.Open(ctx, dsn)
	must(t, err)
	err = crashStep(New(d, dir), point, dsn, extra)
	t.Fatal("not killed", err)
}

// crashStep is the call in which the point lies.
func crashStep(s *Store, point, dsn, extra string) error {
	switch point {
	case "content.temp_written", "content.renamed":
		var repo []byte
		if err := s.db.Read.QueryRowContext(ctx, `SELECT repo_id FROM repos`).Scan(&repo); err != nil {
			return err
		}
		_, err := s.Upload(ctx, format.RowID(repo), ana.Principal, strings.NewReader(crashData), int64(len(crashData)))
		return err
	case "changeset.in_tx", "changeset.committed":
		var repo []byte
		if err := s.db.Read.QueryRowContext(ctx, `SELECT repo_id FROM repos`).Scan(&repo); err != nil {
			return err
		}
		c, err := content(s, format.RowID(repo), crashData)
		if err != nil {
			return err
		}
		in := NewChangeset{Repo: format.RowID(repo), Caller: ana, Via: "mcp", Contents: []*Content{c},
			Changes: []format.Change{{Path: []byte("crash"), Mode: format.ModeFile, Blob: c.ID}},
			Tail:    []byte("author a <a@tal.invalid> 1 +0000\ncommitter a <a@tal.invalid> 1 +0000\n\ncrash\n")}
		_, err = s.StoreChangeset(ctx, in)
		return err
	case "move.in_tx", "move.committed", "move.shown":
		return moveStep(s, extra)
	case "fork.committed":
		_, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/r", To: "ana/copy"})
		return err
	case "split.batch", "split.before_switch":
		j, err := s.TakeJob(ctx, "split_pool")
		if err != nil || j == nil {
			return errors.Join(errors.New("no job"), err)
		}
		return s.RunJob(ctx, j, s.Work)
	case "job.done", "collect.committed", "unlink.half":
		kind := map[string]string{"job.done": "expire", "collect.committed": "collect", "unlink.half": "unlink"}[point]
		j, err := s.TakeJob(ctx, kind)
		if err != nil || j == nil {
			return errors.Join(errors.New("no job"), err)
		}
		return s.RunJob(ctx, j, s.Work)
	}
	_, err := s.Backup(ctx, dsn, extra)
	return err
}

func crash(t *testing.T, point, dsn, dir, extra string) {
	t.Helper()
	bg, stop := context.WithTimeout(ctx, 90*time.Second)
	defer stop()
	cmd := osexec.CommandContext(bg, os.Args[0], "-test.run=^TestCrashChild$")
	cmd.Env = append(os.Environ(), "TAL_CRASH="+point, "TAL_CRASH_DSN="+dsn, "TAL_CRASH_DIR="+dir, "TAL_CRASH_EXTRA="+extra)
	out, err := cmd.CombinedOutput()
	var exit *osexec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("the child did not die at %s: %v\n%s", point, err, out)
	}
}

// age makes every content file as old as the sweep wants it.
func age(t *testing.T, s *Store) {
	t.Helper()
	long := time.Now().Add(-strayKept - time.Hour)
	if s.bucket != nil {
		fakeOf(t, s).Age(strayKept + time.Hour)
		return
	}
	must(t, filepath.WalkDir(filepath.Join(s.dir, "contents"), func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		return os.Chtimes(path, long, long)
	}))
}

// sound runs all rules, and the sweep leaves no file without a row.
func sound(t *testing.T, s *Store) {
	t.Helper()
	if _, faults := verify(t, s); len(faults) != 0 {
		t.Fatalf("faults: %v", faults)
	}
	age(t, s)
	must(t, s.Sweep(ctx))
	if sum, faults := verify(t, s); len(faults) != 0 || sum.FilesWithoutRow != 0 {
		t.Fatalf("after the sweep: %+v %v", sum, faults)
	}
}

func TestCrash(t *testing.T) {
	points := []string{"content.temp_written", "content.renamed", "changeset.in_tx", "changeset.committed", "job.done",
		"collect.committed", "unlink.half", "fork.committed", "split.batch", "split.before_switch", "backup.db_copied", "backup.before_rename", "restore.contents_copied"}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) { crashAt(t, s, dsn, point) })
		})
	}
}

func crashAt(t *testing.T, s *Store, dsn, point string) {
	repo, pool := newRepo(t, s, "r")
	kept := commit(t, s, repo, "kept", map[string]string{"a": "kept", "b": "also"})
	backups := t.TempDir()
	addCollect := func(id format.ID) {
		exec(t, s, `DELETE FROM drafts WHERE changeset_id=$1`, id[:])
		must(t, s.inTx(func(tx *sql.Tx) error {
			return s.AddJob(ctx, tx, "collect/x", "collect", format.RowID{}, collectWork{Pool: pool, Changesets: []format.ID{id}}, 0)
		}))
	}
	switch point {
	case "job.done":
		dropped := commit(t, s, repo, "dropped", map[string]string{"x": "dropped"})
		expireNow(t, s, dropped)
		must(t, s.StartJobs(ctx))
	case "collect.committed":
		addCollect(commit(t, s, repo, "dropped", map[string]string{"x": "dropped"}))
	case "fork.committed":
		owner(t, s)
		move(t, s, repo, "refs/heads/main", kept)
	case "split.batch", "split.before_switch":
		owner(t, s)
		move(t, s, repo, "refs/heads/main", kept)
		_, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/r", To: "ana/copy"})
		must(t, err)
		fork := format.RowID(one[[]byte](t, s, `SELECT repo_id FROM repos WHERE name='copy'`))
		_, err = visibility(t, s, "ana/r", "public", fork.String())
		must(t, err)
	case "unlink.half":
		addCollect(commit(t, s, repo, "dropped", map[string]string{"x": "one", "y": "two", "z": "three"}))
		runJobs(t, s, "collect")
		exec(t, s, `UPDATE jobs SET run_after=0`)
	}

	switch point {
	case "restore.contents_copied":
		backup, err := s.Backup(ctx, dsn, backups)
		must(t, err)
		to, dir := target(t, s, dsn), t.TempDir()
		crash(t, point, to, dir, backup)
		if !s.db.Postgres() {
			if _, err := os.Stat(to); !os.IsNotExist(err) {
				t.Fatal("a target that is not finished has a database")
			}
		}
		// The same call again does it.
		sum, err := Restore(ctx, to, dir, nil, backup, func(f Fault) { t.Error(f) })
		must(t, err)
		if sum.Changesets != 1 {
			t.Errorf("%+v", sum)
		}
		return
	}
	crash(t, point, dsn, s.dir, backups)

	switch point {
	case "content.temp_written", "content.renamed":
		if count(t, s, "uploads") != 0 || count(t, s, "contents") != 2 {
			t.Fatal("a row without the call having ended")
		}
		if point == "content.renamed" && files(t, s) != 3 {
			t.Errorf("%d files, want one without a row", files(t, s))
		}
		sound(t, s)
		if files(t, s) != 2 {
			t.Errorf("%d files after the sweep", files(t, s))
		}
		must(t, crashStep(s, point, dsn, backups))
	case "changeset.in_tx":
		if count(t, s, "changesets") != 1 || count(t, s, "contents") != 2 {
			t.Fatal("a part of the transaction stays")
		}
		sound(t, s)
		must(t, crashStep(s, point, dsn, backups))
		if count(t, s, "changesets") != 2 {
			t.Error("the call again did not store it")
		}
	case "fork.committed":
		// A repository without a git copy: the jobs are there to make it.
		if count(t, s, "repos") != 2 || count(t, s, "jobs") != 2 {
			t.Fatal("the fork is not whole")
		}
		sound(t, s)
		if err := crashStep(s, point, dsn, backups); !errors.Is(err, access.ErrConflict) {
			t.Error("the call again:", err)
		}
	case "split.batch", "split.before_switch":
		if one[string](t, s, `SELECT visibility FROM repos WHERE repo_id=$1`, repo[:]) != "private" {
			t.Fatal("public before the switch")
		}
		sound(t, s)
		exec(t, s, `UPDATE jobs SET lease_until=0, run_after=0 WHERE kind='split_pool'`)
		runJobs(t, s, "split_pool")
		if poolID(t, s, repo) == pool || one[string](t, s, `SELECT visibility FROM repos WHERE repo_id=$1`, repo[:]) != "public" {
			t.Error("the split did not end")
		}
		sound(t, s)
	case "changeset.committed":
		// A draft that nobody heard about. The same call gives the same one.
		must(t, crashStep(s, point, dsn, backups))
		if count(t, s, "changesets") != 2 || count(t, s, "drafts") != 2 {
			t.Error("the call again stored another one")
		}
		sound(t, s)
	case "job.done", "collect.committed", "unlink.half":
		sound(t, s)
		// job.done leaves the row with its lease: it ends and the job runs again.
		exec(t, s, `UPDATE jobs SET lease_until=0, run_after=0`)
		for _, kind := range StoreJobs {
			j := take(t, s, kind)
			if j != nil {
				must(t, s.RunJob(ctx, j, s.Work))
			}
		}
		unlinkAll(t, s)
		if count(t, s, "changesets") != 1 || files(t, s) != 2 {
			t.Errorf("%d changesets, %d files", count(t, s, "changesets"), files(t, s))
		}
		sound(t, s)
	case "backup.db_copied", "backup.before_rename":
		entries, err := os.ReadDir(backups)
		must(t, err)
		if len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), partial) {
			t.Fatalf("after the kill: %v", entries)
		}
		if _, err := Restore(ctx, target(t, s, dsn), t.TempDir(), nil, filepath.Join(backups, entries[0].Name()), nil); err == nil && point == "backup.db_copied" {
			t.Error("a backup that did not finish was restored")
		}
		made, err := s.Backup(ctx, dsn, backups)
		must(t, err)
		_, sum := restore(t, target(t, s, dsn), made)
		if sum.Changesets != 1 {
			t.Errorf("%+v", sum)
		}
	}
	canRead(t, s, repo, []bool{true}, kept)
}
