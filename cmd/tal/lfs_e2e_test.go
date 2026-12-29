package main

// Stock git-lfs against a running server (large-files.md, "Tests that prove it").

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// reachable starts the server again with a public_url that is its real address:
// git-lfs follows the links that the server writes.
func (f *forge) reachable() {
	f.t.Helper()
	f.stop()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(f.t, err)
	addr := l.Addr().String()
	must(f.t, l.Close())
	// A proxy in front that can cut a download in the middle.
	proxy := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: addr})
			r.Out.Host = r.In.Host
		},
		ModifyResponse: func(res *http.Response) error {
			q := res.Request
			if q.Method != "GET" || !strings.Contains(q.URL.Path, "/info/lfs/objects/") {
				return nil
			}
			if part := q.Header.Get("Range"); part != "" {
				f.ranges.Store(part, true)
			}
			if f.cut.CompareAndSwap(true, false) {
				res.Body = io.NopCloser(io.MultiReader(io.LimitReader(res.Body, res.ContentLength/2), iotest.ErrReader(io.ErrUnexpectedEOF)))
			}
			return nil
		},
		ErrorLog: log.New(io.Discard, "", 0),
	})
	f.t.Cleanup(proxy.Close)
	public := proxy.Listener.Addr().String()
	b, err := os.ReadFile(f.in.config)
	must(f.t, err)
	b = bytes.Replace(b, []byte(`"https://tal.example"`), []byte(`"http://`+public+`"`), 1)
	b = bytes.Replace(b, []byte(`"http_addr":"127.0.0.1:0"`), []byte(`"http_addr":"`+addr+`"`), 1)
	must(f.t, os.WriteFile(f.in.config, b, 0o600))
	f.start()
}

func pointerOf(data string) string {
	return string(format.FormatPointer(format.Pointer{OID: sha256.Sum256([]byte(data)), Size: int64(len(data))}))
}

// sameFiles compares the files of a checkout with what they should hold.
func sameFiles(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	for name, data := range want {
		got, err := os.ReadFile(filepath.Join(dir, name))
		must(t, err)
		if string(got) != data {
			t.Errorf("%s: %d bytes, not the %d that were pushed: %.200q", name, len(got), len(data), got)
		}
	}
}

func needLFS(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed; the routes are tested in internal/gitcopy")
	}
}

func TestLFSEndToEnd(t *testing.T) {
	needLFS(t)
	databases(t, func(t *testing.T, f *forge) {
		f.reachable()
		run := func(dir string, args ...string) string {
			t.Helper()
			out, err := f.git(dir, args...)
			if err != nil {
				t.Fatalf("git %s: %v\n%s\nserver:\n%s", strings.Join(args, " "), err, out, f.p.logged())
			}
			return out
		}
		large := strings.Repeat("\x00large file ", 200_000)
		dir := f.clone(f.admin, "ana/shop")
		run(dir, "lfs", "install", "--local")
		run(dir, "lfs", "track", "*.bin")
		f.commit(dir, "large", "big.bin", large)
		f.push(dir, "origin", "HEAD:main")

		copyDir := f.clone(f.admin, "ana/shop")
		sameFiles(t, copyDir, map[string]string{"big.bin": pointerOf(large)})
		run(copyDir, "lfs", "install", "--local")
		// The first download is cut in the middle: git-lfs asks for the rest.
		f.cut.Store(true)
		if out, err := f.git(copyDir, "lfs", "pull"); err != nil {
			t.Log("the cut pull:", out)
			run(copyDir, "lfs", "pull")
		}
		sameFiles(t, copyDir, map[string]string{"big.bin": large})
		if _, asked := f.ranges.Load("bytes=" + strconv.Itoa(len(large)/2) + "-" + strconv.Itoa(len(large)-1)); !asked {
			f.ranges.Range(func(k, _ any) bool { t.Log("range:", k); return true })
			t.Error("no Range request after a cut download")
		}

		// A pointer without its object: the push says what to do.
		bare := f.clone(f.admin, "ana/shop")
		f.commit(bare, "by hand", "hand.bin", pointerOf("never sent"))
		f.refused(bare, []string{"hand.bin is a Git LFS pointer, but this repository does not have the object.",
			"Run: git lfs push --all"}, "origin", "HEAD:main")
		f.commit(bare, "elsewhere", ".lfsconfig", "[lfs]\n\turl = https://lfs.example.com/shop\n")
		// The first commit of the two has no .lfsconfig yet.
		f.refused(bare, []string{"hand.bin is a Git LFS pointer"}, "origin", "HEAD:side")
		taltest.Git(t, bare, "reset", "--quiet", "--soft", "HEAD~2")
		taltest.Git(t, bare, "commit", "--quiet", "-m", "both")
		f.push(bare, "origin", "HEAD:side")

		// changeset_create on a path that goes to LFS: a stock clone lists it
		// and is clean.
		written := strings.Repeat("written by a tool\n", 20_000)
		var list struct {
			Refs []struct {
				ChangesetID string `json:"changeset_id"`
			}
		}
		must200(t, f.p.url, f.admin, "email_set", `{"principal":"ana","email":"test@tal.invalid","primary":true,"remove":false}`, nil)
		must200(t, f.p.url, f.admin, "ref_list", `{"repo":"ana/shop","prefix":"refs/heads/main"}`, &list)
		change, err := json.Marshal(map[string]any{"repo": "ana/shop", "parent_id": list.Refs[0].ChangesetID, "message": "by a tool",
			"changes": []any{map[string]any{"path": "tool.bin", "text": written}}})
		must(t, err)
		var draft struct {
			ID string `json:"changeset_id"`
		}
		must200(t, f.p.url, f.admin, "changeset_create", string(change), &draft)
		must200(t, f.p.url, f.admin, "ref_set", fmt.Sprintf(`{"repo":"ana/shop","ref":"refs/heads/tool","expect":null,"to":%q}`, draft.ID), nil)
		after := f.clone(f.admin, "ana/shop")
		run(after, "lfs", "install", "--local")
		run(after, "checkout", "--quiet", "tool")
		run(after, "lfs", "pull")
		sameFiles(t, after, map[string]string{"tool.bin": written})
		if files := run(after, "lfs", "ls-files"); !strings.Contains(files, "tool.bin") {
			t.Error("ls-files:", files)
		}
		if status := run(after, "status", "--porcelain"); status != "" {
			t.Error("status:", status)
		}

		// tal import of a directory sends the large files before the history.
		local := filepath.Join(t.TempDir(), "local")
		taltest.Git(t, t.TempDir(), "init", "--quiet", "--initial-branch=main", local)
		run(local, "lfs", "install", "--local")
		run(local, "lfs", "track", "*.bin")
		other := strings.Repeat("\x00imported ", 50_000)
		f.commit(local, "large", "asset.bin", other)
		out := ok(t, []string{"TAL_SERVER=" + f.p.url, "TAL_TOKEN=" + f.admin}, "import", local, "ana/imported")
		if !strings.Contains(out, "1 LFS pointers") {
			t.Error(out)
		}
		imported := f.clone(f.admin, "ana/imported")
		run(imported, "lfs", "install", "--local")
		run(imported, "lfs", "pull")
		sameFiles(t, imported, map[string]string{"asset.bin": other})

		verify(t, f.in.config)
	})
}

func TestLFSOverSSHEndToEnd(t *testing.T) {
	needLFS(t)
	databases(t, func(t *testing.T, plain *forge) {
		plain.reachable()
		f := newSSHForge(t, plain)
		key, _ := f.key(f.admin, "")
		run := func(dir string, args ...string) string {
			t.Helper()
			return f.must(key, dir, args...)
		}
		large := strings.Repeat("\x00over ssh ", 100_000)
		dir := filepath.Join(t.TempDir(), "clone")
		run(t.TempDir(), "clone", "--quiet", f.url("ana/shop"), dir)
		run(dir, "config", "lfs.ssh.automultiplex", "false")
		run(dir, "lfs", "install", "--local")
		run(dir, "lfs", "track", "*.bin")
		f.commit(dir, "large", "big.bin", large)
		run(dir, "push", "origin", "HEAD:main")

		other := filepath.Join(t.TempDir(), "clone")
		run(t.TempDir(), "clone", "--quiet", f.url("ana/shop"), other)
		run(other, "config", "lfs.ssh.automultiplex", "false")
		run(other, "lfs", "install", "--local")
		run(other, "lfs", "pull")
		sameFiles(t, other, map[string]string{"big.bin": large})

		// A key that may only read gets no token that writes.
		reader, _ := f.key(f.admin, `{"in":["ana/shop"],"rights":["read"]}`)
		f.fails("you may read", reader, other, "lfs", "push", "--all", "origin")
	})
}
