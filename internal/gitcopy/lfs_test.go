package gitcopy

// The routes of Git LFS, asked as its protocol asks them (large-files.md).

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/this-is-not-engineering/talea/internal/taltest"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

type lfsReply struct {
	status int
	header http.Header
	body   []byte
}

func (e *served) lfs(method, path, token string, body io.Reader, header ...string) lfsReply {
	e.t.Helper()
	r, err := http.NewRequest(method, e.web.URL+path, body)
	e.must(err)
	if token != "" {
		r.SetBasicAuth("git", token)
	}
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(r)
	e.must(err)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	e.must(err)
	return lfsReply{res.StatusCode, res.Header, data}
}

// batch asks for one object and gives the answer for it.
func (e *served) batch(repo, token, operation, oid string, size int) lfsAnswer {
	e.t.Helper()
	res := e.lfs("POST", "/"+repo+".git/info/lfs/objects/batch", token, strings.NewReader(fmt.Sprintf(
		`{"operation":%q,"transfers":["basic"],"hash_algo":"sha256","objects":[{"oid":%q,"size":%d}]}`, operation, oid, size)))
	var out struct{ Objects []lfsAnswer }
	if res.status != 200 || res.header.Get("Content-Type") != lfsType || json.Unmarshal(res.body, &out) != nil || len(out.Objects) != 1 {
		e.t.Fatalf("batch: %d %s", res.status, res.body)
	}
	return out.Objects[0]
}

func oidOf(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }

func pointerFor(data string) string {
	return string(format.FormatPointer(format.Pointer{OID: sha256.Sum256([]byte(data)), Size: int64(len(data))}))
}

func TestLFSRoutes(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.c.PublicURL = e.web.URL
		repo := e.repo("ana/r")
		var bob access.NewToken
		e.tx(func(tx *sql.Tx) (err error) {
			if _, err = access.PrincipalCreate(bg, tx, e.ana, access.PrincipalCreateInput{Kind: "person", Name: "bob"}); err != nil {
				return err
			}
			bob, err = access.TokenCreate(bg, tx, e.ana, access.TokenCreateInput{For: "bob", Label: "bob", Seconds: 3600})
			return err
		})
		data := strings.Repeat("large ", 1000)
		oid, size := oidOf(data), len(data)
		object := "/ana/r.git/info/lfs/objects/" + oid
		status := func(what string, got lfsReply, want int) {
			t.Helper()
			if got.status != want {
				t.Errorf("%s: %d %s, not %d", what, got.status, got.body, want)
			}
		}

		// Requests that are refused.
		const batch = "/ana/r.git/info/lfs/objects/batch"
		post := func(token, body string) lfsReply { return e.lfs("POST", batch, token, strings.NewReader(body)) }
		up := `{"operation":"upload","objects":[{"oid":"` + oid + `","size":` + strconv.Itoa(size) + `}]}`
		anonymous := post("", up)
		status("no token", anonymous, 401)
		if anonymous.header.Get("LFS-Authenticate") != `Basic realm="Talea"` || anonymous.header.Get("WWW-Authenticate") == "" {
			t.Errorf("headers: %v", anonymous.header)
		}
		status("a stranger", post(bob.Token, up), 404)
		status("no repository", e.lfs("POST", "/ana/none.git/info/lfs/objects/batch", e.token, strings.NewReader(up)), 404)
		status("no JSON", post(e.token, "{"), 422)
		status("no operation", post(e.token, `{"operation":"delete"}`), 422)
		status("another hash", post(e.token, `{"operation":"upload","hash_algo":"sha1"}`), 409)
		status("another transfer", post(e.token, `{"operation":"upload","transfers":["tus"]}`), 422)
		many := `{"operation":"download","objects":[` + strings.Repeat(`{},`, maxBatch) + `{}]}`
		status("too many objects", post(e.token, many), 413)
		status("too large a body", post(e.token, `{"operation":"download","x":"`+strings.Repeat("a", maxBatchBody)+`"}`), 413)
		for name, a := range map[string]lfsAnswer{
			"a short oid":     e.batch("ana/r", e.token, "upload", "ab", 1),
			"a negative size": e.batch("ana/r", e.token, "download", oid, -1),
		} {
			if a.Error == nil || a.Error.Code != 422 || a.Actions != nil {
				t.Errorf("%s: %+v", name, a)
			}
		}
		if a := e.batch("ana/r", e.token, "upload", oid, 6<<30); a.Error == nil || a.Error.Code != 413 {
			t.Errorf("over 5 GiB: %+v", a)
		}

		// Upload: the action repeats the credential.
		a := e.batch("ana/r", e.token, "upload", oid, size)
		act, ok := a.Actions["upload"]
		if !ok || act.Href != e.web.URL+object || !strings.HasPrefix(act.Header["Authorization"], "Basic ") {
			t.Fatalf("upload: %+v", a)
		}
		status("put without a token", e.lfs("PUT", object, "", strings.NewReader(data)), 401)
		status("put by a stranger", e.lfs("PUT", object, bob.Token, strings.NewReader(data)), 404)
		status("put of other bytes", e.lfs("PUT", object, e.token, strings.NewReader(data[1:]+"x")), 422)
		status("put without a length", e.lfs("PUT", object, e.token, io.MultiReader(strings.NewReader(data))), 411)
		status("put to a short oid", e.lfs("PUT", "/ana/r.git/info/lfs/objects/ab", e.token, strings.NewReader(data)), 422)
		status("put", e.lfs("PUT", object, e.token, strings.NewReader(data)), 200)
		status("put again", e.lfs("PUT", object, e.token, strings.NewReader(data)), 200)
		if a := e.batch("ana/r", e.token, "upload", oid, size); a.Actions != nil || a.Error != nil {
			t.Errorf("an object that is here: %+v", a)
		}

		// Without a pointer nobody reads it.
		if a := e.batch("ana/r", e.token, "download", oid, size); a.Error == nil || a.Error.Code != 404 {
			t.Errorf("without a pointer: %+v", a)
		}
		status("get without a pointer", e.lfs("GET", object, e.token, nil), 404)
		first := e.commit(repo, "add", map[string]string{"big.bin": pointerFor(data)})
		e.set(repo, "refs/heads/main", format.ID{}, first)
		if a := e.batch("ana/r", e.token, "download", oid, size); a.Actions["download"].Href != e.web.URL+object {
			t.Errorf("download: %+v", a)
		}
		got := e.lfs("GET", object, e.token, nil)
		if got.status != 200 || string(got.body) != data || got.header.Get("Content-Type") != "application/octet-stream" ||
			got.header.Get("ETag") != `"`+oid+`"` || got.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("get: %d %v", got.status, got.header)
		}
		if got := e.lfs("GET", object, e.token, nil, "Range", "bytes=6-11"); got.status != 206 || string(got.body) != "large " {
			t.Errorf("range: %d %q", got.status, got.body)
		}
		status("get by a stranger", e.lfs("GET", object, bob.Token, nil), 404)
		status("get without a token", e.lfs("GET", object, "", nil), 401)
		status("get of an unknown oid", e.lfs("GET", "/ana/r.git/info/lfs/objects/"+oidOf("unknown"), e.token, nil), 404)

		// A repository that does not have the bytes never says that the pool has.
		e.repo("ana/other")
		if a := e.batch("ana/other", e.token, "download", oid, size); a.Error == nil || a.Error.Code != 404 {
			t.Errorf("in another repository: %+v", a)
		}

		for _, path := range []string{"/locks", "/locks/verify", "/locks/7/unlock"} {
			res := e.lfs("POST", "/ana/r.git/info/lfs"+path, "", strings.NewReader("{}"))
			if res.status != 404 || !bytes.Contains(res.body, []byte(`"message"`)) {
				t.Errorf("%s: %d %s", path, res.status, res.body)
			}
		}

		share := diskShare
		diskShare = func(string) (float64, error) { return 0.01, nil }
		more := "/ana/r.git/info/lfs/objects/" + oidOf("more")
		if a := e.batch("ana/r", e.token, "upload", oidOf("more"), 4); a.Error == nil || a.Error.Code != 507 {
			t.Errorf("a full disk: %+v", a)
		}
		status("put on a full disk", e.lfs("PUT", more, e.token, strings.NewReader("more")), 507)
		diskShare = share

		e.exec(`UPDATE repos SET mode='archived' WHERE repo_id=$1`, repo[:])
		status("upload to an archive", post(e.token, up), 403)
		status("put to an archive", e.lfs("PUT", more, e.token, strings.NewReader("more")), 403)
		status("download from an archive", e.lfs("GET", object, e.token, nil), 200)
	})
}

// A few small trees can name a million paths: the pointer rule must stop, and
// not hold them all.
func TestPushPointersTreeBomb(t *testing.T) {
	dir := t.TempDir()
	taltest.Git(t, dir, "init", "-q", "-b", "main")
	for i := range 200 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	taltest.Git(t, dir, "add", "-A")
	taltest.Git(t, dir, "commit", "-q", "-m", "many")
	var head format.GitID
	if err := head.UnmarshalText([]byte(strings.TrimSpace(taltest.Git(t, dir, "rev-parse", "HEAD")))); err != nil {
		t.Fatal(err)
	}
	git := filepath.Join(dir, ".git")
	if err := (&Copies{}).pushPointers(bg, format.RowID{}, git, []format.GitID{head}); err != nil {
		t.Fatal("a commit without a pointer:", err)
	}
	old := maxDiff
	maxDiff = 1 << 10
	defer func() { maxDiff = old }()
	var no *Refused
	if err := (&Copies{}).pushPointers(bg, format.RowID{}, git, []format.GitID{head}); !errors.As(err, &no) || !strings.Contains(no.Line, "more paths") {
		t.Fatal(err)
	}
}

// A .lfsconfig that names this server names no other one.
func TestLFSElsewhere(t *testing.T) {
	for url, want := range map[string]bool{
		"": false, "https://lfs.example.org/a": true, "git@lfs.example.org:a": true,
		"https://tal.example.com/ana/r.git/info/lfs": false, "https://TAL.example.com:443/x": false,
		"ssh://git@tal.example.com/ana/r": false, "git@tal.example.com:ana/r": false,
		"TAL.example.com:ana/r": false,
	} {
		config := ""
		if url != "" {
			config = "[lfs]\n\turl = " + url + "\n"
		}
		got, err := LFSElsewhere(bg, []byte(config), "https://tal.example.com")
		if err != nil || got != want {
			t.Errorf("%q: %v %v", url, got, err)
		}
	}
}
