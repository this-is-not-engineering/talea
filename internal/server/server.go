package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/api"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Variables only for the tests. The values are those of servers.md.
var (
	lockWait    = 30 * time.Second // for the lock on data_dir
	leaseLife   = 15 * time.Second
	leaseEvery  = 5 * time.Second
	leaseGood   = 12 * time.Second // after the last renewal that worked
	drainTime   = 5 * time.Second  // of 503 on /readyz before the ports close
	requestWait = 60 * time.Second // for running requests at a stop
)

const (
	leastFree = 0.02 // of the disk, for /readyz
	clockSkew = time.Minute
)

// instance is one running tal serve.
type instance struct {
	cfg   *Config
	log   *slog.Logger
	db    *db.DB
	store *store.Store
	id    format.RowID

	renewed  atomic.Pointer[time.Time] // when the last update that worked was sent
	draining atomic.Bool
}

// Run is tal serve. It returns when ctx ends and the server has stopped, or
// with the reason why it cannot start or go on. listening, if not nil, is called
// with the address of the public port.
func Run(ctx context.Context, cfg *Config, log *slog.Logger, listening func(net.Addr)) error {
	version, err := gitcopy.Version(ctx)
	if err != nil {
		return err
	}
	key, err := checkKeys(cfg.DataDir)
	if err != nil {
		return err
	}
	lock, err := Lock(cfg.DataDir, lockWait)
	if err != nil {
		return err
	}
	defer lock.Close()
	for _, dir := range []string{"tmp", "cache/packs"} {
		if err := empty(filepath.Join(cfg.DataDir, dir)); err != nil {
			return err
		}
	}
	name, err := serverName(cfg.DataDir)
	if err != nil {
		return err
	}
	d, err := db.Open(ctx, cfg.DSN())
	if err != nil {
		return err
	}
	defer d.Close()
	s := &instance{cfg: cfg, log: log, db: d}
	rand.Read(s.id[:])
	if err := s.checkClock(ctx); err != nil {
		return err
	}
	if err := d.Migrate(ctx); err != nil {
		return err
	}
	if err := noteKey(ctx, d, key); err != nil {
		return err
	}
	if err := s.register(ctx, name); err != nil {
		return err
	}
	access.Host, access.AnonymousRead = cfg.Host(), cfg.AnonymousRead

	st, err := cfg.Store(d)
	if err != nil {
		return err
	}
	s.store = st
	if err := st.StartJobs(ctx); err != nil {
		return err
	}
	// Before a request is answered: a database from before a removal brings
	// the removed text back (removal.md, "Snapshots, backups and restore").
	if err := st.RemovalRestore(ctx); err != nil {
		return err
	}
	limiter := access.NewLimiter()
	// run ends when the server cannot go on; jobs, git and the lease outlive ctx.
	run, fail := context.WithCancelCause(context.WithoutCancel(ctx))
	defer fail(nil)
	copies := gitcopy.New(run, gitcopy.Config{DB: d, Store: st, Limiter: limiter, DataDir: cfg.DataDir, Server: s.id,
		Lock: lock, Log: log, PublicURL: strings.TrimSuffix(cfg.PublicURL, "/")})
	defer copies.Close()
	credentials, err := readKey(cfg.DataDir, credentialKey)
	if err != nil {
		return err
	}
	imports, err := gitcopy.NewImporter(ctx, copies, credentials, cfg.OutgoingHosts)
	if err != nil {
		return err
	}
	landing := merge.New(d, st, limiter, key)
	landing.PublicURL = strings.TrimSuffix(cfg.PublicURL, "/")
	landing.AtHome(s.id, copies)
	copies.LandWith(landPushed(landing))
	if err := copies.Hooks(); err != nil {
		return err
	}
	mux := http.NewServeMux()
	copies.Register(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { answer(w, true) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) { answer(w, s.ready(r.Context())) })
	mux.HandleFunc("GET /v1/signing_keys", signingKeys(d, limiter, cfg.Host(), log))
	publicURL := strings.TrimSuffix(cfg.PublicURL, "/")
	issuers := access.NewIssuers(cfg.Issuers, publicURL, nil)
	signInRoutes(mux, d, limiter, issuers, publicURL, log)
	mux.Handle("/", api.New(api.Config{DB: d, Store: st, Limiter: limiter, Key: key, Server: s.id, DataDir: cfg.DataDir, Log: log,
		Copies: copies, CredentialKey: credentials, Importer: imports, Probe: imports.Probe,
		PublicURL: publicURL, Issuers: issuers}))
	web := &http.Server{Handler: cfg.withCallerAddr(withFollowHook(mux, followHook(d, st, limiter, log))), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: time.Minute, // an upload moves it with each read
		IdleTimeout: 2 * time.Minute, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}

	listener, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return err
	}
	if cfg.TLS.Cert == "" {
		listener = onlyTrusted{listener, cfg}
	}
	if cfg.MetricsAddr != "" {
		stopMetrics, err := s.serveMetrics(run, version)
		if err != nil {
			listener.Close()
			return err
		}
		defer stopMetrics()
	}
	jobs, stopJobs := context.WithCancel(run)
	defer stopJobs()
	jobsDone, leaseDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(jobsDone)
		defer loseChecks(jobs, st, s.leased, log)()
		runJobs(jobs, st, imports.Run, copies.Removal, map[string]work{"repack": copies.Repack, "snapshot": copies.Snapshot, "purge_repo": copies.Purge,
			"base": copies.Base, "git_copy": copies.ForkCopy, "unborrow": copies.Unborrow}, s.leased, log)
	}()
	// After the homes are taken: the copies of this server that lack a move.
	keptDone := make(chan struct{})
	go func() { defer close(keptDone); copies.KeepCurrent(jobs) }()
	go st.WatchRemovals(run)
	go func() { defer close(leaseDone); s.keepLease(run, fail) }()
	served := make(chan error, 2)
	var overSSH *sshServer
	if cfg.SSHAddr != "" {
		host, err := readKey(cfg.DataDir, hostKey)
		if err == nil {
			overSSH, err = listenSSH(cfg.SSHAddr, host, d, copies, log)
		}
		if err != nil {
			listener.Close()
			return err
		}
		go func() {
			if err := overSSH.serve(); err != nil {
				served <- err
			}
		}()
	}
	go func() {
		if cfg.TLS.Cert != "" {
			served <- web.ServeTLS(listener, cfg.TLS.Cert, cfg.TLS.Key)
		} else {
			served <- web.Serve(listener)
		}
	}()
	log.Info("listening", "addr", listener.Addr().String(), "git", version, "release", db.Release, "server_id", s.id.String())
	if listening != nil {
		listening(listener.Addr())
	}

	// Stop (servers.md): 503 on /readyz first, so that no new request comes.
	var failed error
	select {
	case <-ctx.Done():
		s.draining.Store(true)
		log.Info("stopping")
		time.Sleep(drainTime)
	case <-run.Done():
		failed = context.Cause(run)
	case failed = <-served:
	}
	st.StopEvents() // waiting calls return with what they have
	closing, cancel := context.WithTimeout(context.Background(), requestWait)
	defer cancel()
	sshClosed := make(chan struct{})
	go func() {
		defer close(sshClosed)
		if overSSH != nil {
			overSSH.close(closing)
		}
	}()
	if err := web.Shutdown(closing); err != nil {
		log.Warn("requests did not end", "cause", err.Error())
		web.Close()
	}
	<-sshClosed
	stopJobs()
	<-jobsDone
	<-keptDone
	copies.Close()         // ends the git programs that still run
	fail(context.Canceled) // ends the lease loop
	<-leaseDone
	if failed != nil {
		return failed
	}
	// A last renewal: the next start takes the same homes within seconds.
	last, cancelLast := context.WithTimeout(context.Background(), leaseEvery)
	defer cancelLast()
	return s.renew(last)
}

// empty removes what is in a directory that may be missing.
func empty(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	for _, e := range entries {
		err = errors.Join(err, os.RemoveAll(filepath.Join(dir, e.Name())))
	}
	return err
}

// serverName belongs to the data directory and is the same after a restart.
func serverName(dir string) (string, error) {
	path := filepath.Join(dir, "server_name")
	b, err := os.ReadFile(path)
	if err == nil {
		name := strings.TrimSpace(string(b))
		if len(name) != 32 {
			return "", fmt.Errorf("%s does not hold 16 bytes in hex: delete it", path)
		}
		return name, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var r [16]byte
	rand.Read(r[:])
	name := hex.EncodeToString(r[:])
	return name, writeFile(path, []byte(name+"\n"))
}

// clock is the time of leases: on PostgreSQL that of the database.
func (s *instance) clock(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (int64, error) {
	if !s.db.Postgres() {
		return time.Now().UnixMicro(), nil
	}
	var t int64
	err := q.QueryRowContext(ctx, `SELECT (extract(epoch FROM clock_timestamp()) * 1000000)::bigint`).Scan(&t)
	return t, err
}

func (s *instance) checkClock(ctx context.Context) error {
	t, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return err
	}
	if d := time.Since(time.UnixMicro(t)).Abs(); d > clockSkew {
		return fmt.Errorf("the clock of this machine and that of the database differ by %s", d.Round(time.Second))
	}
	return nil
}

func freeShare(dir string) (share float64, bytes int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	return float64(st.Bavail) / float64(st.Blocks), int64(st.Bavail) * int64(st.Bsize), nil
}

// register inserts the row of this process and takes the homes that belong to
// this data directory. Its lock proves that the old process with this name is
// dead.
func (s *instance) register(ctx context.Context, name string) error {
	_, free, err := freeShare(s.cfg.DataDir)
	if err != nil {
		return err
	}
	sent := time.Now()
	err = s.db.Retry(ctx, func() error {
		return s.db.Tx(ctx, func(tx *sql.Tx) error {
			now, err := s.clock(ctx, tx)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM servers WHERE lease_until < $1`, now-(24*time.Hour).Microseconds()); err != nil {
				return err
			}
			// Without internal ports there is no address and no certificate.
			if _, err := tx.ExecContext(ctx, `INSERT INTO servers (server_id, name, addr, cert_sha256, release, disk_free, started_at, lease_until)
				VALUES ($1,$2,'',$3,$4,$5,$6,$7)`, s.id[:], name, make([]byte, 32), db.Release, free, now, now+leaseLife.Microseconds()); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE homes SET server_id = $1, epoch = epoch + 1
				WHERE server_id IS NULL OR server_id IN (SELECT server_id FROM servers WHERE name = $2 AND server_id <> $1)`, s.id[:], name)
			return err
		})
	})
	s.renewed.Store(&sent)
	return err
}

var errNoRow = errors.New("the row of this server is gone: somebody ran tal db restored, or removed the server")

// renew writes the lease again.
func (s *instance) renew(ctx context.Context) error {
	sent := time.Now() // before the update is sent
	_, free, err := freeShare(s.cfg.DataDir)
	if err != nil {
		return err
	}
	err = s.db.Retry(ctx, func() error {
		return s.db.Tx(ctx, func(tx *sql.Tx) error {
			now, err := s.clock(ctx, tx)
			if err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `UPDATE servers SET lease_until = $1, disk_free = $2 WHERE server_id = $3`,
				now+leaseLife.Microseconds(), free, s.id[:])
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err == nil && n == 0 {
				err = errNoRow
			}
			return err
		})
	})
	if err == nil {
		s.renewed.Store(&sent)
	}
	return err
}

// keepLease renews the lease until ctx ends. A server without its row ends.
func (s *instance) keepLease(ctx context.Context, fail context.CancelCauseFunc) {
	tick := time.NewTicker(leaseEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		once, cancel := context.WithTimeout(ctx, leaseEvery)
		err := s.renew(once)
		cancel()
		if errors.Is(err, errNoRow) {
			fail(errNoRow)
			return
		}
		if err != nil && ctx.Err() == nil {
			s.log.Error("renew the lease", "cause", err.Error())
		}
	}
}

func (s *instance) leased() bool { return time.Since(*s.renewed.Load()) < leaseGood }

// ready is GET /readyz. The reason of a "no" is in the log.
func (s *instance) ready(ctx context.Context) bool {
	if s.draining.Load() {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var one int
	err := s.db.Read.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
	share, _, diskErr := freeShare(s.cfg.DataDir)
	switch {
	case !s.leased():
		err = errors.New("the lease has ended")
	case err != nil:
	case diskErr != nil:
		err = diskErr
	case share <= leastFree:
		err = fmt.Errorf("only %.1f %% of the disk is free", share*100)
	}
	if err != nil {
		s.log.Warn("not ready", "cause", err.Error())
	}
	return err == nil
}

// answer is the body of /healthz and /readyz.
func answer(w http.ResponseWriter, ok bool) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("no"))
		return
	}
	w.Write([]byte("ok"))
}
