package api

// large-files.md, "Reading a pointer through the tools".

import (
	"archive/tar"
	"database/sql"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
)

func TestReadPointers(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.newRepo("ana/app", "private")
		large := "large line one\nlarge line two\n"
		content, pointer := e.commit(e.ana, "ana/app", "", "attributes", map[string]string{".gitattributes": "*.dat filter=lfs\n"}), ""
		content = e.commit(e.ana, "ana/app", content, "large", map[string]string{"a.dat": large})
		// A pointer whose object is elsewhere.
		gone := "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("ab", 32) + "\nsize 7\n"
		content = e.commit(e.ana, "ana/app", content, "gone", map[string]string{
			".lfsconfig": "[lfs]\n\turl = https://lfs.example.com/a\n", "gone.bin": gone, "plain": "plain\n"})
		e.branch("ana/app", "refs/heads/main", content)
		id, _ := format.HashContent([]byte(large))
		pointer = string(format.FormatPointer(format.Pointer{OID: id, Size: int64(len(large))}))

		type file struct {
			Path, Text string
			Size       int64
			ContentID  string `json:"content_id"`
			LFS        *struct {
				OID       string
				Size      int64
				Available bool
			}
			Error *struct{ Code, Message string }
		}
		read := func(lfs bool) []file {
			var out struct{ Files []file }
			e.get(e.ana, "file_read", obj{"repo": "ana/app", "lfs": lfs, "files": []obj{{"path": "a.dat"}, {"path": "gone.bin"}, {"path": "plain"}}}, &out)
			return out.Files
		}
		as := read(false)
		if as[0].Text != pointer || as[0].LFS == nil || as[0].LFS.OID != id.String() || as[0].LFS.Size != int64(len(large)) || !as[0].LFS.Available {
			t.Errorf("a pointer: %+v %+v", as[0], as[0].LFS)
		}
		if as[1].Text != gone || as[1].LFS == nil || as[1].LFS.Available || as[2].LFS != nil {
			t.Errorf("%+v", as[1:])
		}
		object := read(true)
		if object[0].Text != large || object[0].Size != int64(len(large)) || object[0].ContentID != as[0].ContentID {
			t.Errorf("the object: %+v", object[0])
		}
		if object[1].Error == nil || object[1].Error.Code != "not_found" || object[2].Text != "plain\n" {
			t.Errorf("%+v", object[1:])
		}

		// The pointer may claim another size than the object has: the size of
		// what is read is that of the object.
		wrong := string(format.FormatPointer(format.Pointer{OID: id, Size: 1}))
		e.branch("ana/app", "refs/heads/wrong", e.commit(e.ana, "ana/app", content, "claim", map[string]string{"claim.bin": wrong}))
		var claimed struct{ Files []file }
		e.get(e.ana, "file_read", obj{"repo": "ana/app", "rev": "wrong", "lfs": true, "files": []obj{{"path": "claim.bin"}}}, &claimed)
		if f := claimed.Files[0]; f.Text != large || f.Size != int64(len(large)) {
			t.Errorf("a wrong claim: %+v", f)
		}

		missing := e.v1(e.ana, "lfs_missing", `{"repo":"ana/app"}`)
		if missing.status != 200 || !strings.Contains(missing.body, strings.Repeat("ab", 32)) || !strings.Contains(missing.body, `"path":"gone.bin"`) ||
			strings.Contains(missing.body, id.String()) || strings.Contains(missing.body, `"cursor"`) {
			t.Errorf("lfs_missing: %d %s", missing.status, missing.body)
		}
		e.expect(e.v1(e.ana, "lfs_missing", `{"repo":"ana/app","cursor":"eHl6"}`), 400, "invalid")
		list := e.v1(e.ana, "dir_list", `{"repo":"ana/app"}`)
		if n := strings.Count(list.body, `"lfs":`); n != 2 {
			t.Errorf("dir_list: %s", list.body)
		}
		diff := e.v1(e.ana, "diff", `{"repo":"ana/app","rev":"main"}`)
		var d struct {
			Files []struct {
				Path, Omitted string
				New           struct{ LFS json.RawMessage }
			}
		}
		e.must(json.Unmarshal([]byte(diff.body), &d))
		for _, f := range d.Files {
			if want := map[string]string{"gone.bin": "lfs"}[f.Path]; f.Omitted != want || (len(f.New.LFS) > 0) != (want == "lfs") {
				t.Errorf("diff %s: %+v", f.Path, f)
			}
		}

		raw := func(path string) answer { return e.send("GET", "/v1/repos/ana/app/raw/main/"+path, e.ana, nil) }
		if a := raw("a.dat"); a.body != pointer {
			t.Errorf("raw: %q", a.body)
		}
		if a := raw("a.dat?lfs=true"); a.body != large || a.header.Get("ETag") != `"`+id.String()+`"` {
			t.Errorf("raw of the object: %q %v", a.body, a.header)
		}
		// An object may have 5 GiB: it is not read to find out whether it is text.
		if a := raw("a.dat?lfs=true"); a.header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("raw of the object: %q", a.header.Get("Content-Type"))
		}
		if a := raw("gone.bin?lfs=true"); a.status != 404 || !strings.Contains(a.body, noObjectText) {
			t.Errorf("raw of a missing object: %d %s", a.status, a.body)
		}

		for query, want := range map[string]string{"": pointer, "?lfs=true": large} {
			a := e.send("GET", "/v1/repos/ana/app/archive/main.tar"+query, e.ana, nil)
			if (a.header.Get("ETag") == "") != (query != "") {
				t.Errorf("%q: ETag %q", query, a.header.Get("ETag"))
			}
			files := map[string]string{}
			for r := tar.NewReader(strings.NewReader(a.body)); ; {
				h, err := r.Next()
				if err == io.EOF {
					break
				}
				e.must(err)
				data, err := io.ReadAll(r)
				e.must(err)
				files[h.Name] = string(data)
			}
			if files["a.dat"] != want || files["gone.bin"] != gone || files["plain"] != "plain\n" {
				t.Errorf("archive%s: %q", query, files)
			}
		}
	})
}

const noObjectText = "the object of this pointer is not in this repository"

// large-files.md, "The pointer rule": check_set with source_repo makes a
// changeset of a fork a draft here, so each pointer needs its object.
func TestCheckForkPointerNeedsItsObject(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.newRepo("ana/app", "private")
		base := e.commit(e.ana, "ana/app", "", "attributes", map[string]string{".gitattributes": "*.dat filter=lfs\n"})
		e.branch("ana/app", "refs/heads/main", base)
		e.get(e.ana, "repo_fork", obj{"repo": "ana/app", "to": "ana/fork"}, nil)
		ask := obj{"repo": "ana/app", "source_repo": "ana/fork", "name": "test", "state": "requested",
			"changeset_id": e.commit(e.ana, "ana/fork", base, "large", map[string]string{"a.dat": "a large file\n"})}

		e.tx(func(tx *sql.Tx) error { // the object expired in the fork
			_, err := tx.ExecContext(ctx, `DELETE FROM lfs_objects`)
			return err
		})
		body, err := json.Marshal(ask)
		e.must(err)
		a := e.v1(e.ana, "check_set", string(body))
		e.expect(a, 400, "invalid")
		if !strings.Contains(a.body, "lfs_object_missing") {
			t.Error(a.body)
		}
		var drafts int
		e.must(e.d.Read.QueryRowContext(ctx, `SELECT count(*) FROM drafts d JOIN repos r ON r.repo_id=d.repo_id
			WHERE r.name='app' AND d.changeset_id NOT IN (SELECT changeset_id FROM refs)`).Scan(&drafts))
		if drafts != 0 {
			t.Error("drafts:", drafts)
		}

		// With the object in the fork again, the call goes through.
		e.commit(e.ana, "ana/fork", base, "again", map[string]string{"a.dat": "a large file\n"})
		e.get(e.ana, "check_set", ask, nil)
	})
}
