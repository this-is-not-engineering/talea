package taltest

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/this-is-not-engineering/talea/internal/db"
)

// EachDB runs f on an empty database of each kind, with the complete schema.
// dsn is what db.Open takes.
func EachDB(t *testing.T, f func(t *testing.T, dsn string)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		dsn := filepath.Join(t.TempDir(), "tal.db")
		if err := migrate(dsn); err != nil {
			t.Fatal(err)
		}
		f(t, dsn)
	})
	t.Run("postgres", func(t *testing.T) {
		pg.once.Do(startPostgres)
		if pg.err != nil {
			t.Fatalf("PostgreSQL 16 or newer is needed (install the package postgresql): %v", pg.err)
		}
		name := "t" + strconv.FormatInt(pg.databases.Add(1), 10)
		if _, err := pg.admin.ExecContext(background, "CREATE DATABASE "+name+" TEMPLATE tpl"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := pg.admin.ExecContext(background, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
				t.Error(err)
			}
		})
		f(t, pgURL(name))
	})
}

func migrate(dsn string) error {
	d, err := db.Open(background, dsn)
	if err != nil {
		return err
	}
	return errors.Join(d.Migrate(background), d.Close())
}

var background = context.Background()

var pg struct {
	once      sync.Once
	err       error
	dir       string
	pipe      io.Closer // closing it stops the server
	done      chan struct{}
	admin     *sql.DB
	databases atomic.Int64
}

func pgURL(database string) string {
	return "postgres://postgres@/" + database + "?port=5432&sslmode=disable&host=" + url.QueryEscape(pg.dir)
}

// The shell outlives the test program, also after kill -9: the pipe closes, cat
// ends, and the shell stops PostgreSQL and removes its directory. SIGINT is the
// fast shutdown. It is sent again until it arrives, because a shell starts a
// background job with SIGINT ignored.
const script = `trap '' HUP INT TERM PIPE
dir=$1 bin=$2
trap 'rm -rf "$dir"' EXIT
"$bin/initdb" -D "$dir/data" -U postgres -A trust -E UTF8 --locale=C >"$dir/log" 2>&1 || { cat "$dir/log" >&2; exit 1; }
"$bin/postgres" -D "$dir/data" -k "$dir" -p 5432 -c listen_addresses= -c max_connections=300 >>"$dir/log" 2>&1 & p=$!
cat >/dev/null
i=0
while kill -INT "$p" 2>/dev/null && [ "$i" -lt 300 ]; do sleep 0.1; i=$((i+1)); done
kill -KILL "$p" 2>/dev/null
wait "$p"
`

func startPostgres() {
	pg.err = func() (err error) {
		bin, err := pgBin()
		if err != nil {
			return err
		}
		// Directly in /tmp: the path of a unix socket is short, and the account
		// postgres can reach it.
		dir, err := os.MkdirTemp("/tmp", "tal-pg-")
		if err != nil {
			return err
		}
		cmd := exec.Command("/bin/sh", "-c", script, "sh", dir, bin)
		cmd.Dir = dir
		// Its own group: a Ctrl-C in the terminal must not stop the cleanup.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if os.Getuid() == 0 { // PostgreSQL refuses root
			if cmd.SysProcAttr.Credential, err = postgresAccount(dir); err != nil {
				os.RemoveAll(dir)
				return err
			}
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		pipe, err := cmd.StdinPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			os.RemoveAll(dir)
			return err
		}
		done := make(chan struct{})
		var exit error
		go func() { exit = cmd.Wait(); close(done) }()
		pg.dir, pg.pipe, pg.done = dir, pipe, done

		if pg.admin, err = sql.Open("pgx", pgURL("postgres")); err != nil {
			return err
		}
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
			if err = pg.admin.PingContext(background); err == nil {
				break
			}
			select {
			case <-done:
				return fmt.Errorf("it did not start: %v: %s", exit, stderr.String())
			default:
			}
			if time.Now().After(deadline) {
				log, _ := os.ReadFile(filepath.Join(dir, "log"))
				StopPostgres()
				return fmt.Errorf("it does not answer: %v\n%s", err, log)
			}
		}
		if _, err := pg.admin.ExecContext(background, "CREATE DATABASE tpl"); err != nil {
			return err
		}
		return migrate(pgURL("tpl"))
	}()
}

// StopPostgres stops the server of this test program and waits until its
// directory is gone. It does nothing if none was started.
func StopPostgres() {
	if pg.pipe == nil {
		return
	}
	if pg.admin != nil {
		pg.admin.Close()
	}
	pg.pipe.Close()
	<-pg.done
}

func postgresAccount(dir string) (*syscall.Credential, error) {
	u, err := user.Lookup("postgres")
	if err != nil {
		return nil, err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return nil, err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return nil, err
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, os.Chown(dir, uid, gid)
}

// pgBin finds the programs in PATH, or else those of the newest release.
func pgBin() (string, error) {
	if p, err := exec.LookPath("initdb"); err == nil {
		p, err = filepath.EvalSymlinks(p)
		return filepath.Dir(p), err
	}
	found, err := filepath.Glob("/usr/lib/postgresql/*/bin/initdb")
	if err != nil || len(found) == 0 {
		return "", errors.New("initdb is not in PATH or in /usr/lib/postgresql/*/bin")
	}
	release := func(p string) int {
		n, _ := strconv.Atoi(filepath.Base(filepath.Dir(filepath.Dir(p))))
		return n
	}
	return filepath.Dir(slices.MaxFunc(found, func(a, b string) int { return release(a) - release(b) })), nil
}
