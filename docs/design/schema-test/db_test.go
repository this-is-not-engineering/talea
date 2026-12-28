package t

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

var schemaFile = cmp.Or(os.Getenv("SCHEMA"), "../schema.sql")

var opened = regexp.MustCompile(`/\*sqlite (.*?) \*/`)

func liteText(s string) string { // the three replacements of storage.md, nothing else
	s = strings.NewReplacer("BYTEA", "BLOB", "BIGINT", "INTEGER").Replace(s)
	return opened.ReplaceAllString(s, "$1")
}

type DB struct {
	*sql.DB
	lite bool
	name string
}

var dollar = regexp.MustCompile(`\$(\d+)`)

func (d *DB) q(s string) string {
	if d.lite {
		return dollar.ReplaceAllString(strings.NewReplacer("BYTEA", "BLOB", "BIGINT", "INTEGER").Replace(s), "?$1")
	}
	return s
}
func (d *DB) do(t testing.TB, s string, a ...any) int64 {
	t.Helper()
	r, err := d.Exec(d.q(s), a...)
	if err != nil {
		t.Fatalf("%s: %v\n%s", d.name, err, s)
	}
	n, _ := r.RowsAffected()
	return n
}
func (d *DB) bad(t testing.TB, what, s string, a ...any) {
	t.Helper()
	_, err := d.Exec(d.q(s), a...)
	if err == nil {
		t.Errorf("%s: %s: accepted", d.name, what)
		return
	}
	t.Logf("%-8s %-46s refused: %.110s", d.name, what, strings.ReplaceAll(err.Error(), "\n", " "))
}
func (d *DB) rows(t testing.TB, s string, a ...any) (out []string) {
	t.Helper()
	r, err := d.Query(d.q(s), a...)
	if err != nil {
		t.Fatalf("%s: %v\n%s", d.name, err, s)
	}
	defer r.Close()
	cols, _ := r.Columns()
	for r.Next() {
		v := make([]any, len(cols))
		p := make([]any, len(cols))
		for i := range v {
			p[i] = &v[i]
		}
		if err := r.Scan(p...); err != nil {
			t.Fatal(err)
		}
		f := make([]string, len(cols))
		for i, x := range v {
			switch x := x.(type) {
			case []byte:
				if len(x) == 16 || len(x) == 20 || len(x) == 32 {
					f[i] = fmt.Sprintf("%x", x[:3])
				} else {
					f[i] = string(x)
				}
			default:
				f[i] = fmt.Sprint(x)
			}
		}
		out = append(out, strings.Join(f, "|"))
	}
	if err := r.Err(); err != nil {
		t.Fatalf("%s: %v\n%s", d.name, err, s)
	}
	return
}
func (d *DB) one(t testing.TB, s string, a ...any) string {
	t.Helper()
	r := d.rows(t, s, a...)
	if len(r) != 1 {
		t.Fatalf("%s: want 1 row, got %d\n%s", d.name, len(r), s)
	}
	return r[0]
}

// ins("table", "col", value, "col", value, ...)
func (d *DB) ins(t testing.TB, table string, kv ...any) {
	t.Helper()
	var c, p []string
	var a []any
	for i := 0; i < len(kv); i += 2 {
		c = append(c, kv[i].(string))
		a = append(a, kv[i+1])
		p = append(p, fmt.Sprintf("$%d", len(a)))
	}
	d.do(t, "INSERT INTO "+table+" ("+strings.Join(c, ",")+") VALUES ("+strings.Join(p, ",")+")", a...)
}

func both(t testing.TB, change ...func(string) string) []*DB {
	b, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for _, f := range change {
		text = f(text)
	}
	l, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "tal.db")+
		"?_txlock=immediate&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=cache_size(-65536)")
	if err != nil {
		t.Fatal(err)
	}
	l.SetMaxOpenConns(1)
	if os.Getenv("PG") == "" {
		t.Fatal("PG is not set: start the tests with run.sh")
	}
	p, err := sql.Open("pgx", os.Getenv("PG"))
	if err != nil {
		t.Fatal(err)
	}
	p.SetMaxOpenConns(1)
	var name string // the next statements delete everything, so only a database of this name will do
	if err := p.QueryRow("SELECT current_database()").Scan(&name); err != nil || name != "schematest" {
		t.Fatalf("PG must lead to a database with the name schematest, got %q: %v", name, err)
	}
	for _, s := range []string{"DROP SCHEMA public CASCADE", "CREATE SCHEMA public", text} { // the file unchanged, in one call
		if _, err := p.Exec(s); err != nil {
			t.Fatalf("postgres: %v", err)
		}
	}
	if _, err := p.Exec(noStatistics); err != nil {
		t.Fatalf("postgres: %v", err)
	}
	if _, err := l.Exec(liteText(text)); err != nil {
		t.Fatalf("sqlite: %v", err)
	}
	t.Cleanup(func() { l.Close(); p.Close() })
	return []*DB{{l, true, "sqlite"}, {p, false, "postgres"}}
}

func id(n int, s ...any) []byte {
	h := sha256.Sum256([]byte(fmt.Sprint(s...)))
	return h[:n]
}
func i16(s ...any) []byte { return id(16, s...) }
func i20(s ...any) []byte { return id(20, append(s, "git")...) }
func i32(s ...any) []byte { return id(32, s...) }

// storage.md: the runner sends this after the migrations. A pool or repository that is newer than the last ANALYZE
// would else count as one row, and every index with pool_id in front would look equally good.
const noStatistics = `DO $$ DECLARE r record; BEGIN
  FOR r IN SELECT a.attrelid::regclass AS t, a.attname AS c
    FROM pg_attribute a JOIN pg_class k ON k.oid = a.attrelid
    WHERE k.relkind = 'r' AND k.relnamespace = current_schema()::regnamespace
      AND a.attname IN ('pool_id', 'repo_id') AND a.attstattarget IS DISTINCT FROM 0
  LOOP EXECUTE format('ALTER TABLE %s ALTER COLUMN %I SET STATISTICS 0', r.t, r.c); END LOOP;
END $$`
