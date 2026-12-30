package server

import (
	"context"
	"database/sql"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	rm "runtime/metrics"
	"strconv"
	"syscall"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
)

// GET /metrics on metrics_addr, never on the public port and without a login
// (events.md, "Metrics"). What the packages count is in db; what has to be
// looked up is measured here.

// serveMetrics listens on metrics_addr until stop is called.
func (s *instance) serveMetrics(ctx context.Context, gitVersion string) (stop func(), err error) {
	listener, err := net.Listen("tcp", s.cfg.MetricsAddr)
	if err != nil {
		return nil, err
	}
	db.BuildInfo.Set(1, strconv.Itoa(db.Release), gitVersion)
	ctx, cancel := context.WithCancel(ctx)
	sized := make(chan struct{})
	go func() {
		defer close(sized)
		for {
			s.measureSizes(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		if err := s.measure(r.Context()); err != nil {
			s.log.Warn("measure", "cause", err.Error())
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		db.WriteMetrics(w)
	})
	web := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: time.Minute}
	go web.Serve(listener)
	s.log.Info("metrics listening", "addr", listener.Addr().String())
	return func() {
		web.Close()
		cancel()
		<-sized
	}, nil
}

// measure is what a scrape looks up.
func (s *instance) measure(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return err
	}
	seconds := func(t syscall.Timeval) float64 { return float64(t.Sec) + float64(t.Usec)/1e6 }
	db.ProcessCPUSeconds.Set(seconds(usage.Utime) + seconds(usage.Stime))
	heap := []rm.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	rm.Read(heap)
	db.HeapBytes.Set(float64(heap[0].Value.Uint64()))
	db.Goroutines.Set(float64(runtime.NumGoroutine()))
	_, free, err := freeShare(s.cfg.DataDir)
	if err != nil {
		return err
	}
	db.DiskFreeBytes.Set(float64(free))

	now := time.Now()
	var held int64
	var oldest sql.NullInt64
	if err := s.db.Read.QueryRowContext(ctx, `SELECT count(DISTINCT e.repo_id), min(e.created_at)
		FROM events e JOIN repos r ON r.repo_id=e.repo_id
		WHERE e.event_no > r.event_shown AND e.move_no IS NOT NULL`).Scan(&held, &oldest); err != nil {
		return err
	}
	age := 0.0
	if oldest.Valid {
		age = now.Sub(time.UnixMicro(oldest.Int64)).Seconds()
	}
	db.EventHeldRepos.Set(float64(held))
	db.EventOldestHeld.Set(age)

	if err := s.db.Read.QueryRowContext(ctx, `SELECT min(created_at) FROM removals WHERE state IN ('blocked','running')`).
		Scan(&oldest); err != nil {
		return err
	}
	age = 0
	if oldest.Valid {
		age = now.Sub(time.UnixMicro(oldest.Int64)).Seconds()
	}
	db.RemovalOldest.Set(age)
	if err := s.measureFollows(ctx, now); err != nil {
		return err
	}

	rows, err := s.db.Read.QueryContext(ctx,
		`SELECT kind, min(run_after) FROM jobs WHERE run_after < $1 AND lease_until < $1 GROUP BY kind`, now.UnixMicro())
	if err != nil {
		return err
	}
	defer rows.Close()
	db.JobLateSeconds.Reset()
	for rows.Next() {
		var kind string
		var due int64
		if err := rows.Scan(&kind, &due); err != nil {
			return err
		}
		db.JobLateSeconds.Set(now.Sub(time.UnixMicro(due)).Seconds(), kind)
	}
	return rows.Err()
}

// measureFollows is tal_follows and tal_follow_oldest_seconds. A follow that a
// person has to look at is in the first by its state, not in the second.
func (s *instance) measureFollows(ctx context.Context, now time.Time) error {
	rows, err := s.db.Read.QueryContext(ctx, `SELECT direction, state, count(*), min(coalesce(last_ok_at, created_at))
		FROM follows GROUP BY direction, state`)
	if err != nil {
		return err
	}
	defer rows.Close()
	db.Follows.Reset()
	db.FollowOldest.Reset()
	oldest := map[string]int64{}
	for rows.Next() {
		var direction, state string
		var n, since int64
		if err := rows.Scan(&direction, &state, &n, &since); err != nil {
			return err
		}
		db.Follows.Set(float64(n), direction, state)
		if at, ok := oldest[direction]; (state == "running" || state == "failing") && (!ok || since < at) {
			oldest[direction] = since
		}
	}
	for direction, since := range oldest {
		db.FollowOldest.Set(now.Sub(time.UnixMicro(since)).Seconds(), direction)
	}
	return rows.Err()
}

// measureSizes is tal_store_bytes. It walks the files, so it runs once an hour.
func (s *instance) measureSizes(ctx context.Context) {
	sizes := func(dir string) (sum int64) {
		filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
			// A file that went away just now counts nothing.
			if err != nil || e.IsDir() {
				return ctx.Err()
			}
			if info, err := e.Info(); err == nil {
				sum += info.Size()
			}
			return ctx.Err()
		})
		return sum
	}
	// Of a bucket the list says it; a failed one leaves the last value.
	if contents, err := s.store.ContentBytes(ctx); err == nil {
		db.StoreBytes.Set(float64(contents), "contents")
	}
	db.StoreBytes.Set(float64(sizes(filepath.Join(s.cfg.DataDir, "git"))), "git_copies")
	var database int64
	if s.db.Postgres() {
		if err := s.db.Read.QueryRowContext(ctx, `SELECT pg_database_size(current_database())`).Scan(&database); err != nil {
			return
		}
	} else {
		for _, path := range []string{s.cfg.DSN(), s.cfg.DSN() + "-wal"} {
			if info, err := os.Stat(path); err == nil {
				database += info.Size()
			}
		}
	}
	db.StoreBytes.Set(float64(database), "database")
}
