package t

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// catalog gives one line for each table, column, key, foreign key, index and view, in one form for both databases.
func catalog(t *testing.T, d *DB) (out []string, tables []string) {
	if d.lite {
		for _, r := range d.rows(t, `SELECT name, type, strict FROM pragma_table_list WHERE schema='main' AND name NOT LIKE 'sqlite_%'`) {
			f := strings.Split(r, "|")
			out = append(out, f[1]+" "+f[0])
			if f[1] == "view" {
				continue
			}
			if f[2] != "1" {
				t.Errorf("sqlite: %s is not STRICT", f[0])
			}
			tables = append(tables, f[0])
		}
		for _, n := range tables {
			for _, r := range d.rows(t, `SELECT name, type, "notnull", coalesce(dflt_value,'') FROM pragma_table_info($1)`, n) {
				out = append(out, "column "+n+"."+r)
			}
			pk := d.one(t, `SELECT group_concat(name, ',' ORDER BY pk) FROM pragma_table_info($1) WHERE pk > 0`, n)
			out = append(out, "primary key "+n+" ("+pk+")")
			for _, r := range d.rows(t, `SELECT group_concat("from", ',' ORDER BY seq), "table", group_concat("to", ',' ORDER BY seq), on_update, on_delete FROM pragma_foreign_key_list($1) GROUP BY id, "table", on_update, on_delete`, n) {
				out = append(out, "foreign key "+n+" "+r)
			}
			for _, r := range d.rows(t, `SELECT l.name, l."unique", l.origin, l.partial, (SELECT group_concat(i.name, ',' ORDER BY i.seqno) FROM pragma_index_info(l.name) i) FROM pragma_index_list($1) l`, n) {
				f := strings.Split(r, "|")
				switch f[2] {
				case "c":
					out = append(out, fmt.Sprintf("index %s.%s unique=%s partial=%s (%s)", n, f[0], f[1], f[3], f[4]))
				case "u":
					out = append(out, fmt.Sprintf("unique %s (%s)", n, f[4]))
				}
			}
			out = append(out, fmt.Sprintf("checks %s %d", n, strings.Count(d.one(t, `SELECT sql FROM sqlite_schema WHERE name=$1`, n), "CHECK (")))
		}
	} else {
		for _, r := range d.rows(t, `SELECT relname, relkind::text FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind IN ('r','v')`) {
			f := strings.Split(r, "|")
			if f[1] == "v" {
				out = append(out, "view "+f[0])
				continue
			}
			out = append(out, "table "+f[0])
			tables = append(tables, f[0])
		}
		cols := `(SELECT string_agg(a.attname, ',' ORDER BY k.n) FROM unnest(%s) WITH ORDINALITY k(a,n) JOIN pg_attribute a ON a.attrelid=%s AND a.attnum=k.a)`
		act := `CASE %s WHEN 'c' THEN 'CASCADE' WHEN 'a' THEN 'NO ACTION' ELSE 'other' END`
		for _, n := range tables {
			for _, r := range d.rows(t, `SELECT attname, CASE format_type(atttypid,-1) WHEN 'bytea' THEN 'BLOB' WHEN 'bigint' THEN 'INTEGER' WHEN 'text' THEN 'TEXT' ELSE 'other' END, attnotnull::int, coalesce(pg_get_expr(adbin,adrelid),'')
			  FROM pg_attribute LEFT JOIN pg_attrdef ON adrelid=attrelid AND adnum=attnum WHERE attrelid=$1::regclass AND attnum>0 ORDER BY attnum`, n) {
				out = append(out, "column "+n+"."+r)
			}
			for _, r := range d.rows(t, `SELECT contype::text, `+fmt.Sprintf(cols, "conkey", "conrelid")+`, coalesce(confrelid::regclass::text,''), coalesce(`+fmt.Sprintf(cols, "confkey", "confrelid")+`,''), `+
				fmt.Sprintf(act, "confupdtype")+`, `+fmt.Sprintf(act, "confdeltype")+` FROM pg_constraint WHERE conrelid=$1::regclass`, n) {
				f := strings.SplitN(r, "|", 2)
				g := strings.Split(f[1], "|")
				switch f[0] {
				case "p":
					out = append(out, "primary key "+n+" ("+g[0]+")")
				case "u":
					out = append(out, "unique "+n+" ("+g[0]+")")
				case "f":
					out = append(out, "foreign key "+n+" "+f[1])
				}
			}
			for _, r := range d.rows(t, `SELECT i.indexrelid::regclass::text, i.indisunique::int, (i.indpred IS NOT NULL)::int, `+fmt.Sprintf(cols, "i.indkey::int2[]", "i.indrelid")+`
			  FROM pg_index i WHERE i.indrelid=$1::regclass AND NOT EXISTS (SELECT 1 FROM pg_constraint c WHERE c.conindid=i.indexrelid AND c.contype IN ('p','u'))`, n) {
				f := strings.Split(r, "|")
				out = append(out, fmt.Sprintf("index %s.%s unique=%s partial=%s (%s)", n, f[0], f[1], f[2], f[3]))
			}
			out = append(out, "checks "+n+" "+d.one(t, `SELECT count(*) FROM pg_constraint WHERE conrelid=$1::regclass AND contype='c'`, n))
		}
	}
	sort.Strings(out)
	sort.Strings(tables)
	return
}

func TestSame(t *testing.T) {
	dbs := both(t)
	a, tables := catalog(t, dbs[0])
	b, _ := catalog(t, dbs[1])
	for _, x := range a {
		if !slices.Contains(b, x) {
			t.Errorf("only in sqlite:   %s", x)
		}
	}
	for _, x := range b {
		if !slices.Contains(a, x) {
			t.Errorf("only in postgres: %s", x)
		}
	}
	n := map[string]int{}
	for _, x := range a {
		k := strings.Fields(x)[0]
		n[k]++
	}
	t.Logf("equal in both: %v", n)

	// each foreign key: the target exists and is exactly a key of the target table
	keys := map[string][]string{}  // table -> its keys
	index := map[string][]string{} // table -> column lists of all indexes and keys
	for _, x := range a {
		m := regexp.MustCompile(`^(primary key|unique|index) (\w+)(?:\.\w+)?.*? \(([\w,]+)\)$`).FindStringSubmatch(x)
		if m == nil {
			continue
		}
		index[m[2]] = append(index[m[2]], m[3])
		if m[1] != "index" {
			keys[m[2]] = append(keys[m[2]], m[3])
		}
	}
	// parents whose rows are never deleted, or so rarely that one read of a small child table is no harm
	rare := map[string]string{"principals": "only a 'retired' row is deleted", "removals": "never deleted"}
	for _, x := range a {
		if !strings.HasPrefix(x, "foreign key ") {
			continue
		}
		child, rest, _ := strings.Cut(strings.TrimPrefix(x, "foreign key "), " ")
		f := strings.Split(rest, "|")
		if !slices.Contains(tables, f[1]) || !slices.Contains(keys[f[1]], f[2]) {
			t.Errorf("%s: no such target", x)
		}
		ok := false
		for _, ix := range index[child] {
			if p := strings.Split(ix, ","); len(p) >= strings.Count(f[0], ",")+1 {
				w := strings.Split(f[0], ",")
				p = slices.Clone(p[:len(w)])
				sort.Strings(p)
				sort.Strings(w)
				ok = ok || slices.Equal(p, w)
			}
		}
		if !ok {
			// a repository is part of the key: its rows are found by the first column repo_id, which is enough
			if strings.HasPrefix(f[0], "repo_id") && slices.ContainsFunc(index[child], func(s string) bool { return s == "repo_id" || strings.HasPrefix(s, "repo_id,") }) {
				continue
			}
			if why := rare[f[1]]; why != "" {
				t.Logf("no index, accepted: %-14s %-34s (%s)", child, rest, why)
				continue
			}
			t.Errorf("no index for foreign key: %s", x)
		}
	}
}

// TestText compares the TEXT columns with the list of free text in removal.md.
func TestText(t *testing.T) {
	b, _ := os.ReadFile("../removal.md")
	_, p, _ := strings.Cut(string(b), "**Text columns.**")
	p, _, _ = strings.Cut(p, "A test reads the schema")
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile("`(\\w+\\.\\w+)`").FindAllStringSubmatch(p, -1) {
		listed[m[1]] = false
	}
	c, _ := catalog(t, both(t)[0])
	var not []string
	for _, x := range c {
		if m := regexp.MustCompile(`^column (\w+\.\w+)\|(TEXT|BLOB)`).FindStringSubmatch(x); m != nil {
			if _, ok := listed[m[1]]; ok {
				listed[m[1]] = true
			} else if m[2] == "TEXT" {
				not = append(not, m[1])
			}
		}
	}
	for k, ok := range listed {
		if !ok {
			t.Logf("removal.md names %s, which the schema does not have", k)
		}
	}
	t.Logf("TEXT columns not named in removal.md: %v", not)
}

func TestRefuses(t *testing.T) {
	for _, d := range both(t) {
		d.ins(t, "pools", "pool_id", i16("p"), "salt_key", i32("k"), "created_at", 1)
		if d.lite {
			d.bad(t, "text in a bytes column", `INSERT INTO pools (pool_id, salt_key, created_at) VALUES ($1, $2, 1)`, "0123456789abcdef", i32("k"))
		} else {
			d.do(t, `INSERT INTO pools (pool_id, salt_key, created_at) VALUES ($1, $2, 1)`, "0123456789abcdef", i32("k"))
			t.Logf("postgres Go string for a bytes column: accepted by pgx, so only SQLite shows this mistake")
		}
		d.bad(t, "id of 15 bytes", `INSERT INTO pools (pool_id, salt_key, created_at) VALUES ($1, $2, 1)`, id(15, "x"), i32("k"))
		d.bad(t, "salt key of 31 bytes", `INSERT INTO pools (pool_id, salt_key, created_at) VALUES ($1, $2, 1)`, i16("x"), id(31, "k"))
		d.bad(t, "NULL in a key", `INSERT INTO origins (pool_id, changeset_id, repo_id, principal_id, via, created_at) VALUES ($1, NULL, $1, $1, 'mcp', 1)`, i16("p"))
		d.bad(t, "content in an unknown pool", `INSERT INTO contents VALUES ($1,$2,$3,1,'f',1,1)`, i16("no"), i32("c"), i20("c"))
		if !d.lite {
			d.bad(t, "NUL in TEXT", `INSERT INTO limits VALUES ($1, $2, 1)`, i16("p"), "a\x00b")
			d.bad(t, "invalid UTF-8 in TEXT", `INSERT INTO limits VALUES ($1, $2, 1)`, i16("p"), "a\xffb")
		} else {
			d.do(t, `INSERT INTO signing_keys VALUES ($1, 1, NULL)`, "a\x00b\xff")
			t.Logf("sqlite   NUL and invalid UTF-8 in TEXT: accepted, so Go must check")
		}
	}
}

// TestLongKeys: the longest names that the rules allow must fit into the keys of PostgreSQL.
func TestLongKeys(t *testing.T) {
	rnd := func(n int, s string) string { // text that cannot be compressed
		var b strings.Builder
		for i := 0; b.Len() < n; i++ {
			fmt.Fprintf(&b, "%s", strings.Map(func(r rune) rune { return r%94 + 33 }, string(i32(s, i))))
		}
		x := strings.ToValidUTF8(b.String(), "?")
		return x[:n]
	}
	d := both(t)[1]
	d.ins(t, "pools", "pool_id", i16("p"), "salt_key", i32("k"), "created_at", 1)
	d.ins(t, "repos", "repo_id", i16("r"), "pool_id", i16("p"), "owner", "a", "name", "b", "visibility", "private", "default_branch", "refs/heads/main", "mode", "normal", "move_no", 0, "event_no", 0, "event_shown", 0, "created_at", 1)
	d.ins(t, "principals", "principal_id", i16("u"), "kind", "person", "name", "ana", "display", "", "created_at", 1)
	rule := func(n int) (string, []any) {
		return `INSERT INTO path_rules VALUES ($1,$2,$3,$4,$4,1)`, []any{i16("r"), rnd(n, "pat"), []byte(rnd(2048, "path")), i16("u")}
	}
	s, a := rule(512)
	d.do(t, s, a...)
	s, a = rule(1000)
	d.bad(t, "path rule: pattern 1000 and path 2048", s, a...)
	mv := func(no, key, ref int) (string, []any) {
		return `INSERT INTO ref_moves (repo_id,move_no,ref,forced,principal_id,via,request_key,created_at) VALUES ($1,$2,$3,0,$1,'land',$4,1)`, []any{i16("r"), no, rnd(ref, fmt.Sprint(no)), rnd(key, "k")}
	}
	s, a = mv(1, 255, 512)
	d.do(t, s, a...)
	s, a = mv(2, 3000, 512)
	d.bad(t, "request_key of 3000 bytes", s, a...)
}
