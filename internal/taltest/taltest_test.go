package taltest_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	taltest.StopPostgres()
	os.Exit(code)
}

func TestEachDB(t *testing.T) {
	var kinds []bool
	var first string
	for range 2 {
		taltest.EachDB(t, func(t *testing.T, dsn string) {
			d, err := db.Open(context.Background(), dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			kinds = append(kinds, d.Postgres())
			// Empty, also the second time.
			if _, err := d.Write.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (102, 0)`); err != nil {
				t.Fatal(err)
			}
			if d.Postgres() {
				if first == dsn {
					t.Fatal("the same database again")
				}
				first = dsn
				var fsync string
				if err := d.Read.QueryRow(`SHOW fsync`).Scan(&fsync); err != nil || fsync != "on" {
					t.Fatal(fsync, err)
				}
			}
		})
	}
	if !slices.Equal(kinds, []bool{false, true, false, true}) {
		t.Fatalf("ran on %v", kinds)
	}
}

// TestHelperPostgres starts a server, says where it is and then stops it or waits to be killed.
func TestHelperPostgres(t *testing.T) {
	mode := os.Getenv("TAL_TEST_HOLD")
	if mode == "" {
		return
	}
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, err := db.Open(context.Background(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		if !d.Postgres() {
			d.Close()
			return
		}
		var data string
		if err := d.Read.QueryRow(`SHOW data_directory`).Scan(&data); err != nil {
			t.Fatal(err)
		}
		fmt.Println("DATA", data)
		if mode == "kill" {
			time.Sleep(time.Minute)
		}
		d.Close()
	})
	taltest.StopPostgres()
	// StopPostgres waited, so the directory is already gone.
	fmt.Println("STOPPED")
}

// runs reports whether a process still names dir or has the given pid.
func runs(t *testing.T, dir string, pid int) bool {
	t.Helper()
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err == nil {
		return true
	}
	all, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(all, func(p string) bool {
		b, err := os.ReadFile(p)
		return err == nil && bytes.Contains(b, []byte(dir))
	})
}

func TestNothingStaysBehind(t *testing.T) {
	for _, mode := range []string{"stop", "kill"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperPostgres$")
			cmd.Env = append(os.Environ(), "TAL_TEST_HOLD="+mode, "TMPDIR="+t.TempDir())
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer cmd.Process.Kill()
			var data string
			var seen []string
			lines := bufio.NewScanner(out)
			for data == "" && lines.Scan() {
				seen = append(seen, lines.Text())
				data, _ = strings.CutPrefix(lines.Text(), "DATA ")
			}
			if data == "" {
				t.Fatalf("the helper did not start a server:\n%s", strings.Join(seen, "\n"))
			}
			dir := filepath.Dir(data)
			pid := 0
			if mode == "kill" {
				b, err := os.ReadFile(filepath.Join(data, "postmaster.pid"))
				if err != nil {
					t.Fatal(err)
				}
				line, _, _ := strings.Cut(string(b), "\n")
				if pid, err = strconv.Atoi(line); err != nil || !runs(t, dir, pid) {
					t.Fatal("no server to watch", err)
				}
				if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
			}
			rest, _ := io.ReadAll(out)
			err = cmd.Wait()
			if mode == "stop" {
				if err != nil || !bytes.Contains(rest, []byte("STOPPED")) {
					t.Fatalf("%v\n%s", err, rest)
				}
				if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("the directory is still there")
				}
				return
			}
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
				_, err := os.Stat(dir)
				if errors.Is(err, os.ErrNotExist) && !runs(t, dir, pid) {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("still there after kill -9: %s, directory: %v", dir, err)
				}
			}
		})
	}
}

// TestHelperHook passes a point five times.
func TestHelperHook(t *testing.T) {
	if os.Getenv("TAL_TEST_HOOK") == "" {
		return
	}
	taltest.SetHook()
	for i := range 5 {
		fault.Point("other.point")
		fault.Point("some.point")
		fmt.Println("PASSED", i+1)
	}
}

func TestSetHook(t *testing.T) {
	run := func(spec string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHook$")
		cmd.Env = append(os.Environ(), "TAL_TEST_HOOK=1", "TAL_TEST_KILL="+spec)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run("some.point:3")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL ||
		!strings.Contains(out, "PASSED 2") || strings.Contains(out, "PASSED 3") {
		t.Fatal(err, out)
	}
	if out, err := run(""); err != nil || !strings.Contains(out, "PASSED 5") {
		t.Fatal(err, out)
	}
	for _, bad := range []string{"some.point", "some.point:0", ":2", "some.point:x"} {
		if out, err := run(bad); err == nil || !strings.Contains(out, "not point:count") {
			t.Errorf("%q was accepted: %s", bad, out)
		}
	}
}

func TestGit(t *testing.T) {
	commit := func() string {
		dir := t.TempDir()
		taltest.Git(t, dir, "init", "-q")
		taltest.Git(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
		return taltest.Git(t, dir, "log", "-1", "--format=%H %an %ae %at %cn %ce %ct")
	}
	a, b := commit(), commit()
	if a != b || !strings.HasSuffix(a, "Tal Test test@tal.invalid 1700000000 Tal Test test@tal.invalid 1700000000\n") {
		t.Fatal(a, b)
	}
}

type record struct {
	testing.TB
	said string
}

func (r *record) Helper()                   {}
func (r *record) Skipf(f string, a ...any)  { r.said = "skip " + fmt.Sprintf(f, a...) }
func (r *record) Fatalf(f string, a ...any) { r.said = "fail " + fmt.Sprintf(f, a...) }
func said(ok bool) string                   { r := &record{}; taltest.Need(r, ok, "a thing"); return r.said }

func TestNeed(t *testing.T) {
	t.Setenv("TAL_TEST_FULL", "")
	if said(true) != "" || !strings.HasPrefix(said(false), "skip ") {
		t.Fatal(said(true), said(false))
	}
	t.Setenv("TAL_TEST_FULL", "1")
	if said(true) != "" || !strings.HasPrefix(said(false), "fail ") {
		t.Fatal(said(true), said(false))
	}
}

// Every package that opens a database runs its tests on both.
func TestEveryUserOfDBRunsBoth(t *testing.T) {
	cmd := exec.Command("go", "list", "-e", "-json=ImportPath,Dir,Imports", "./...")
	cmd.Dir = "../.."
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	users := 0
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var p struct {
			ImportPath, Dir string
			Imports         []string
		}
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		// Without database/sql it runs no statement: it takes only the errors of db.
		if !slices.Contains(p.Imports, "database/sql") ||
			!slices.Contains(p.Imports, "github.com/this-is-not-engineering/talea/internal/db") {
			continue
		}
		users++
		tests, err := filepath.Glob(filepath.Join(p.Dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(tests, func(f string) bool {
			b, err := os.ReadFile(f)
			return err == nil && bytes.Contains(b, []byte("taltest.EachDB("))
		}) {
			t.Errorf("%s imports db and no test of it calls taltest.EachDB", p.ImportPath)
		}
	}
	if users == 0 {
		t.Fatal("found no package that imports db")
	}
}

// TestHelperMinio makes a bucket and then ends or waits to be killed.
func TestHelperMinio(t *testing.T) {
	mode := os.Getenv("TAL_TEST_HOLD_S3")
	if mode == "" {
		return
	}
	taltest.NewS3(t)
	fmt.Println("READY")
	if mode == "kill" {
		time.Sleep(time.Minute)
	}
}

// MinIO and its data end with the test program, also after kill -9.
func TestNoMinioStaysBehind(t *testing.T) {
	for _, mode := range []string{"exit", "kill"} {
		t.Run(mode, func(t *testing.T) {
			tmp := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperMinio$")
			cmd.Env = append(os.Environ(), "TAL_TEST_HOLD_S3="+mode, "TMPDIR="+tmp)
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer cmd.Process.Kill()
			lines := bufio.NewScanner(out)
			var seen []string
			for lines.Scan() && lines.Text() != "READY" {
				seen = append(seen, lines.Text())
			}
			if lines.Text() != "READY" {
				t.Fatalf("the helper did not start a server:\n%s", strings.Join(seen, "\n"))
			}
			dirs, err := filepath.Glob(filepath.Join(tmp, "tal-minio-*"))
			if err != nil || len(dirs) != 1 {
				t.Fatal(dirs, err)
			}
			if mode == "kill" {
				if !runs(t, dirs[0], 0) {
					t.Fatal("no server to watch")
				}
				if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
			}
			io.Copy(io.Discard, out)
			if err := cmd.Wait(); mode == "exit" && err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
				_, err := os.Stat(dirs[0])
				if errors.Is(err, os.ErrNotExist) && !runs(t, dirs[0], 0) {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("still there after the program: %s, directory: %v", dirs[0], err)
				}
			}
		})
	}
}
