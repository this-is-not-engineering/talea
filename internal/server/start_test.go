package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const there = "192.0.2.9:7443" // the internal address of another server

func execute(t *testing.T, cfg *Config, stmt string, args ...any) {
	t.Helper()
	d, err := db.Open(ctx, cfg.DSN())
	must(t, err)
	defer d.Close()
	_, err = d.Write.ExecContext(ctx, stmt, args...)
	must(t, err)
}

// serverRow writes a row of another process, whose lease ends after left.
func serverRow(t *testing.T, cfg *Config, name, addr string, release int, left time.Duration) format.RowID {
	t.Helper()
	var id format.RowID
	rand.Read(id[:])
	execute(t, cfg, `INSERT INTO servers (server_id, name, addr, cert_sha256, release, disk_free, started_at, lease_until)
		VALUES ($1,$2,$3,$4,$5,0,0,$6)`, id[:], name, addr, make([]byte, 32), release, time.Now().Add(left).UnixMicro())
	return id
}

func nameOf(t *testing.T, cfg *Config) string {
	t.Helper()
	name, err := serverName(cfg.DataDir)
	must(t, err)
	return name
}

// withRepo makes the repository ana/shop with a first server, which stops.
func withRepo(t *testing.T, w world) {
	t.Helper()
	r := start(t, w.cfg)
	req, err := http.NewRequest("POST", r.url+"/v1/repo_create", strings.NewReader(`{"repo":"ana/shop"}`))
	must(t, err)
	req.Header.Set("Authorization", "Bearer "+w.token)
	res, err := http.DefaultClient.Do(req)
	must(t, err)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	r.stop()
	must(t, r.wait(t))
}

func setWait(t *testing.T, d time.Duration) {
	old := otherWait
	otherWait = d
	t.Cleanup(func() { otherWait = old })
}

// onPostgres says whether there can be several servers, which read each other's
// leases.
func onPostgres(cfg *Config) bool { return strings.HasPrefix(cfg.Database, "postgres") }

// served asks the server at url for the refs of ana/shop.
func served(t *testing.T, w world, url string) {
	t.Helper()
	req, err := http.NewRequest("GET", url+"/ana/shop.git/info/refs?service=git-upload-pack", nil)
	must(t, err)
	req.SetBasicAuth("x", w.token)
	res, err := http.DefaultClient.Do(req)
	must(t, err)
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Error("info/refs", res.Status, string(body))
	}
}

// A home must not name a server without a row: nobody would serve it.
func TestHomesAfterDaysDown(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		withRepo(t, w)
		const twoDays = 48 * time.Hour
		taken := func() bool {
			t.Helper()
			return query[int](t, w.cfg, `SELECT count(*) FROM homes h JOIN servers s ON s.server_id = h.server_id
				WHERE s.started_at = (SELECT max(started_at) FROM servers)`) == 1
		}
		restart := func(prepare string, args ...any) {
			t.Helper()
			execute(t, w.cfg, prepare, args...)
			r := start(t, w.cfg)
			r.stop()
			must(t, r.wait(t))
		}

		execute(t, w.cfg, `UPDATE servers SET lease_until = $1`, time.Now().Add(-twoDays).UnixMicro())
		r := start(t, w.cfg)
		if !taken() {
			t.Error("the home was not taken")
		}
		served(t, w, r.url)
		r.stop()
		must(t, r.wait(t))

		restart(`UPDATE homes SET server_id = NULL`)
		if !taken() {
			t.Error("a home that names nobody was not taken")
		}
		restart(`UPDATE homes SET server_id = $1`, make([]byte, 16))
		if !taken() {
			t.Error("a home without a row was not taken")
		}
		// The data directory had another name, days ago.
		execute(t, w.cfg, `DELETE FROM servers`)
		gone := serverRow(t, w.cfg, "gone", "", db.Release, -twoDays)
		restart(`UPDATE homes SET server_id = $1`, gone[:])
		if !taken() {
			t.Error("the home of an old row was not taken")
		}
		// SQLite has one server: after a new name it serves at once, however
		// long the lease in the row of the old name still is.
		if !onPostgres(w.cfg) {
			must(t, os.Remove(filepath.Join(w.cfg.DataDir, "server_name")))
			r = start(t, w.cfg)
			served(t, w, r.url)
			r.stop()
			must(t, r.wait(t))
		}

		// With internal ports only the homes of its own name are its own.
		w.cfg.InternalAddr = "192.0.2.1:7443"
		for _, id := range [][]byte{nil, make([]byte, 16)} {
			restart(`UPDATE homes SET server_id = $1`, id)
			if taken() {
				t.Error("with internal_addr a home was taken from", id)
			}
		}
		execute(t, w.cfg, `DELETE FROM servers`)
		own := serverRow(t, w.cfg, nameOf(t, w.cfg), w.cfg.InternalAddr, db.Release, -twoDays)
		restart(`UPDATE homes SET server_id = $1`, own[:])
		if !taken() {
			t.Error("with internal_addr the own home was not taken")
		}
	})
}

func TestRefusedStart(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		withRepo(t, w)
		execute(t, w.cfg, `DELETE FROM servers`)
		// A start that is not refused would now write the new key.
		must(t, KeyNew(w.cfg))
		unchanged := func() [3]int64 {
			t.Helper()
			return [3]int64{query[int64](t, w.cfg, `SELECT count(*) + max(applied_at) FROM schema_migrations`),
				query[int64](t, w.cfg, `SELECT count(*) + max(valid_from) FROM signing_keys`),
				query[int64](t, w.cfg, `SELECT count(*) FROM signing_keys WHERE valid_until IS NULL`)}
		}
		// A start that migrates before it refuses would now fail on the schema.
		version := query[int64](t, w.cfg, `SELECT max(version) FROM schema_migrations`)
		execute(t, w.cfg, `UPDATE schema_migrations SET version = 1 WHERE version = $1`, version)
		before := unchanged()
		refused := func(why string) {
			t.Helper()
			run, stop := context.WithTimeout(ctx, 30*time.Second)
			defer stop()
			err := Run(run, w.cfg, slog.New(slog.DiscardHandler), nil)
			if err == nil || !strings.Contains(err.Error(), why) {
				t.Error("want a refusal about", why, "got", err)
			}
			if unchanged() != before {
				t.Error("the refused start changed the database")
			}
			if n := query[int](t, w.cfg, `SELECT count(*) FROM servers WHERE started_at > 0`); n != 0 {
				t.Error("the refused start has a row")
			}
			execute(t, w.cfg, `DELETE FROM servers`)
		}
		// The rows of other servers count only where there can be several.
		if onPostgres(w.cfg) {
			name := nameOf(t, w.cfg)
			setWait(t, 1200*time.Millisecond)
			serverRow(t, w.cfg, name, there, db.Release, time.Hour) // a copied data directory
			refused("server_name")
			setWait(t, 0)
			// One with internal ports runs, one without starts, and the other way round.
			serverRow(t, w.cfg, "other", there, db.Release, time.Hour)
			refused("needs internal_addr")
			serverRow(t, w.cfg, "other", "", db.Release, time.Hour)
			refused("needs internal_addr")
			w.cfg.InternalAddr = "192.0.2.1:7443"
			serverRow(t, w.cfg, "other", "", db.Release, time.Hour)
			refused("without internal_addr")
			serverRow(t, w.cfg, name, there, db.Release, time.Hour)
			refused("server_name")

			// These two do not go away by waiting.
			setWait(t, time.Hour)
			serverRow(t, w.cfg, "other", there, db.Release+2, time.Hour)
			refused("release 3")
		}

		w.cfg.InternalAddr = ""
		var repo format.RowID
		copy(repo[:], query[[]byte](t, w.cfg, `SELECT repo_id FROM homes`))
		epoch := query[int64](t, w.cfg, `SELECT epoch FROM homes`)
		later := filepath.Join(w.cfg.DataDir, "git", repo.String(), strconv.FormatInt(epoch+1, 10))
		must(t, os.MkdirAll(later, 0o700))
		refused("tal db restored")
		execute(t, w.cfg, `UPDATE schema_migrations SET version = $1 WHERE version = 1`, version)
		d, err := db.Open(ctx, w.cfg.DSN())
		must(t, err)
		defer d.Close()
		must(t, store.New(d, w.cfg.DataDir).DBRestored(ctx))
		r := start(t, w.cfg) // the epochs are far above the directory now
		r.stop()
		must(t, r.wait(t))
		if unchanged() == before {
			t.Error("the start that was not refused did not write its key")
		}
	})
}

// What must not keep a server from starting.
func TestStartAlongside(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		withRepo(t, w)
		name := nameOf(t, w.cfg)
		starts := func(what string, within time.Duration) {
			t.Helper()
			began := time.Now()
			r := start(t, w.cfg)
			if took := time.Since(began); took > within {
				t.Error(what, "took", took)
			}
			r.stop()
			must(t, r.wait(t))
			execute(t, w.cfg, `DELETE FROM servers`)
		}
		setWait(t, time.Hour)
		// The row of a process that was killed: same name, same address.
		starts("a restart", 10*time.Second)
		w.cfg.InternalAddr = "192.0.2.1:7443"
		serverRow(t, w.cfg, name, w.cfg.InternalAddr, db.Release, time.Hour)
		starts("a restart with internal_addr", 10*time.Second)
		serverRow(t, w.cfg, name, "", db.Release, time.Hour)
		starts("the change to several servers", 10*time.Second)
		serverRow(t, w.cfg, "other", there, db.Release+1, time.Hour)
		starts("beside the next release", 10*time.Second)
		serverRow(t, w.cfg, "other", there, db.Release+2, -time.Second)
		starts("after a server that is gone", 10*time.Second)
		w.cfg.InternalAddr = ""
		serverRow(t, w.cfg, "other", "", db.Release, 1500*time.Millisecond)
		starts("after waiting for the lease to end", 20*time.Second)
		// The own row is of a process that is dead, whatever its release was.
		setWait(t, 0)
		serverRow(t, w.cfg, name, "", db.Release+2, time.Hour)
		starts("a restart over the own row of another release", 10*time.Second)
		// The lease of another row is read only where there can be several servers.
		if !onPostgres(w.cfg) {
			serverRow(t, w.cfg, "other", "", db.Release, time.Hour)
			starts("beside the row of another name", 10*time.Second)
			serverRow(t, w.cfg, name, there, db.Release, time.Hour)
			starts("beside the own name at another address", 10*time.Second)
			serverRow(t, w.cfg, "other", "", db.Release+2, time.Hour)
			starts("beside the row of a later release", 10*time.Second)
		}
	})
}

// enterAs runs the part of a start that reads and writes the database, for a
// server of its own data directory.
func enterAs(t *testing.T, cfg *Config, addr, name string, key ed25519.PrivateKey, log *slog.Logger) error {
	t.Helper()
	d, err := db.Open(ctx, cfg.DSN())
	if err != nil {
		return err
	}
	defer d.Close()
	c := *cfg
	c.InternalAddr = addr
	s := &instance{cfg: &c, log: log, db: d}
	rand.Read(s.id[:])
	s.renewed.Store(new(time.Time))
	return s.enter(ctx, name, key)
}

// removalFile writes what a removal of ana/shop after the last backup left.
func removalFile(t *testing.T, cfg *Config) {
	t.Helper()
	var f store.RemovalRecord
	rand.Read(f.RemovalID[:])
	rand.Read(f.CaseID[:])
	copy(f.Pool[:], query[[]byte](t, cfg, `SELECT pool_id FROM repos`))
	var repo format.RowID
	copy(repo[:], query[[]byte](t, cfg, `SELECT repo_id FROM repos`))
	f.Repositories = []format.RowID{repo}
	copy(f.CreatedBy[:], query[[]byte](t, cfg, `SELECT principal_id FROM principals`))
	f.CreatedAt, f.StartedAt = 1, 1
	b, err := json.Marshal(f)
	must(t, err)
	must(t, os.MkdirAll(filepath.Join(cfg.DataDir, "removals"), 0o700))
	must(t, os.WriteFile(filepath.Join(cfg.DataDir, "removals", f.RemovalID.String()+".json"), b, 0o600))
}

type lockedBuffer struct {
	sync.Mutex
	b bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	// Holds the first start inside its restore, so that the second one overlaps it.
	if bytes.Contains(p, []byte("it runs again")) {
		time.Sleep(500 * time.Millisecond)
	}
	l.Lock()
	defer l.Unlock()
	return l.b.Write(p)
}

// A start runs a removal again only if no other server ran just before it: else
// it would reset one that goes on.
func TestRestoreOnOneServer(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		withRepo(t, w)
		execute(t, w.cfg, `DELETE FROM servers`)
		removalFile(t, w.cfg)
		key, err := checkKeys(w.cfg.DataDir)
		must(t, err)
		quiet := slog.New(slog.DiscardHandler)
		enter := func() {
			t.Helper()
			must(t, enterAs(t, w.cfg, "192.0.2.1:7443", "b", key, quiet))
			execute(t, w.cfg, `DELETE FROM servers`)
		}
		phase := func() string {
			t.Helper()
			return query[string](t, w.cfg, `SELECT phase FROM removals WHERE state = 'running'`)
		}
		enter()
		if phase() != "scan" {
			t.Fatal("the removal did not run again")
		}
		execute(t, w.cfg, `UPDATE removals SET phase = 'rewrite'`)
		// Another server runs, or the database was away. SQLite has one server, so
		// there such a row says nothing.
		want := "rewrite"
		if !onPostgres(w.cfg) {
			want = "scan"
		}
		for _, left := range []time.Duration{time.Hour, -time.Minute} {
			execute(t, w.cfg, `UPDATE removals SET phase = 'rewrite'`)
			serverRow(t, w.cfg, "a", there, db.Release, left)
			enter()
			if got := phase(); got != want {
				t.Fatal("lease left", left, "phase", got, "want", want)
			}
		}
		execute(t, w.cfg, `UPDATE removals SET phase = 'rewrite'`)
		serverRow(t, w.cfg, "a", there, db.Release, -6*time.Minute)
		enter()
		if phase() != "scan" {
			t.Error("after a server that is long gone the removal did not run again")
		}

		if !onPostgres(w.cfg) {
			return // several servers need PostgreSQL
		}
		// Two servers start at once on a database from before the removal.
		execute(t, w.cfg, `DELETE FROM jobs`)
		execute(t, w.cfg, `DELETE FROM removal_repos`)
		execute(t, w.cfg, `UPDATE repos SET mode = 'normal'`)
		execute(t, w.cfg, `DELETE FROM removals`)
		second := *w.cfg
		second.DataDir = t.TempDir()
		must(t, os.CopyFS(filepath.Join(second.DataDir, "removals"), os.DirFS(filepath.Join(w.cfg.DataDir, "removals"))))
		out := &lockedBuffer{}
		log := slog.New(slog.NewTextHandler(out, nil))
		old := slog.Default()
		slog.SetDefault(log)
		defer slog.SetDefault(old)
		var wg sync.WaitGroup
		for _, c := range []struct {
			cfg        *Config
			addr, name string
		}{{w.cfg, "192.0.2.1:7443", "b"}, {&second, "192.0.2.2:7443", "c"}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := enterAs(t, c.cfg, c.addr, c.name, key, log); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		logged := out.b.String()
		if strings.Count(logged, "it runs again") != 1 || strings.Count(logged, "removals are left") != 1 {
			t.Error("the removal did not run exactly once:", logged)
		}
	})
}

type writerFunc func([]byte)

func (f writerFunc) Write(p []byte) (int, error) { f(p); return len(p), nil }

// heard logs into f when a line holds msg.
func heard(msg string, f func()) *slog.Logger {
	return slog.New(slog.NewTextHandler(writerFunc(func(p []byte) {
		if bytes.Contains(p, []byte(msg)) {
			f()
		}
	}), nil))
}

// A signal ends a start that waits, and that is no failure.
func TestStopWhileWaiting(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		if !onPostgres(w.cfg) {
			return // a start waits only for another server
		}
		withRepo(t, w)
		setWait(t, 20*time.Second)
		serverRow(t, w.cfg, "other", "", db.Release, time.Hour)
		run, stop := context.WithCancel(ctx)
		defer stop()
		if err := Run(run, w.cfg, heard("waiting for another server", stop), nil); err != nil {
			t.Error(err)
		}
	})
}

// A start that another one holds up says so.
func TestWaitForStartLockIsLogged(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		if !onPostgres(w.cfg) {
			return // the lock of data_dir
		}
		old := lockSlow
		lockSlow = 100 * time.Millisecond
		defer func() { lockSlow = old }()
		key, err := checkKeys(w.cfg.DataDir)
		must(t, err)
		d, err := db.Open(ctx, w.cfg.DSN())
		must(t, err)
		defer d.Close()
		other, err := d.Write.Conn(ctx)
		must(t, err)
		defer other.Close()
		_, err = other.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, startLock)
		must(t, err)
		unlock := sync.OnceFunc(func() {
			if _, err := other.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, startLock); err != nil {
				t.Error(err)
			}
		})
		defer time.AfterFunc(10*time.Second, unlock).Stop() // without the line
		var told atomic.Bool
		must(t, enterAs(t, w.cfg, "", nameOf(t, w.cfg), key, heard("waiting for the start of another server", func() {
			told.Store(true)
			unlock()
		})))
		if !told.Load() {
			t.Error("nothing was said about the wait")
		}
	})
}
