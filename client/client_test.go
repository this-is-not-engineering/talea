package client_test

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/client"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func refused(t *testing.T, err error, code string, status int) *client.Error {
	t.Helper()
	var e *client.Error
	if !errors.As(err, &e) || e.Code != code || e.Status != status {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
	return e
}

func TestAgainstAServer(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		database := dsn
		if !strings.HasPrefix(dsn, "postgres://") {
			database = "sqlite"
		}
		address, token, stop, err := serve(t.TempDir(), database)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := stop(); err != nil {
				t.Error(err)
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		t.Cleanup(cancel)
		c, err := client.New(address+"/", token)
		if err != nil || c.Server() != address {
			t.Fatal(c, err)
		}

		repo := must[client.Repository](t)(c.RepoCreate(ctx, client.RepoCreateInput{Repo: "ana/app"}))
		if repo.Repo != "ana/app" || repo.ID == "" || repo.DefaultBranch != "refs/heads/main" {
			t.Fatal(repo)
		}

		// Uploads, and a changeset of them and of a text.
		up := must[client.UploadOutput](t)(c.Upload(ctx, repo.Repo, 6, strings.NewReader("hello\n")))
		empty := must[client.UploadOutput](t)(c.Upload(ctx, repo.Repo, 0, strings.NewReader("")))
		if up.Size != 6 || up.ContentID == "" || empty.Size != 0 || up.ExpiresAt == 0 {
			t.Fatal(up, empty)
		}
		two := "two\n"
		in := client.ChangesetCreateInput{Repo: repo.Repo, Message: "Add files", Root: true, Changes: []client.FileChange{
			{Path: "a.txt", ContentID: up.ContentID}, {Path: "docs/b.txt", Text: &two}, {Path: "empty", ContentID: empty.ContentID}}}
		first := must[client.ChangesetCreateOutput](t)(c.ChangesetCreate(ctx, in))
		if in.Time != nil || first.Time == 0 || first.Existed {
			t.Fatal(in.Time, first)
		}
		in.Time = &first.Time
		if again := must[client.ChangesetCreateOutput](t)(c.ChangesetCreate(ctx, in)); !again.Existed || again.ChangesetID != first.ChangesetID {
			t.Fatal("the same time gives the same changeset", again)
		}
		landed := must[client.LandOutput](t)(c.Land(ctx, client.LandInput{Repo: repo.Repo, Ref: "main", Source: first.ChangesetID}))
		if landed.NewGitID == "" || landed.New != first.ChangesetID || landed.Old != nil {
			t.Fatal(landed)
		}

		// The pages of a list, to the end.
		list := client.DirListInput{Repo: repo.Repo, Limit: 1}
		var names []string
		for {
			page := must[client.DirListOutput](t)(c.DirList(ctx, list))
			for _, e := range page.Entries {
				names = append(names, e.Name)
			}
			if list.Cursor = page.Cursor; list.Cursor == "" {
				break
			}
		}
		if !slices.Equal(names, []string{"a.txt", "docs", "empty"}) {
			t.Fatal(names)
		}

		// Downloads.
		for _, path := range []string{"docs/b.txt", "/docs/b%2Etxt"} {
			file := must[*client.Download](t)(c.Raw(ctx, client.RawInput{Repo: repo.Repo, Rev: "refs/heads/main", Path: path}))
			body := must[[]byte](t)(io.ReadAll(file))
			file.Close()
			if string(body) != two || file.Size != 4 || file.ContentID == "" || file.ChangesetID != first.ChangesetID || file.Link {
				t.Fatal(path, string(body), file)
			}
		}
		_, err = c.Raw(ctx, client.RawInput{Repo: repo.Repo, Rev: "main", Path: "none"})
		refused(t, err, client.CodeNotFound, 404)
		archive := must[*client.Download](t)(c.Archive(ctx, client.ArchiveInput{Repo: repo.Repo, Rev: "main"}))
		files := tar.NewReader(archive)
		names = nil
		for {
			h, err := files.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, h.Name)
		}
		archive.Close()
		if !slices.Equal(names, []string{"a.txt", "docs/b.txt", "empty"}) || archive.ContentID != "" || archive.ChangesetID != first.ChangesetID {
			t.Fatal(names, archive)
		}

		// The events as a stream: a call waits for the next one.
		events := must[client.EventsOutput](t)(c.Events(ctx, client.EventsInput{Repo: repo.Repo}))
		if len(events.Events) == 0 || events.Events[0].Kind != "repo" || events.Events[0].By == nil || len(events.Repos) != 1 {
			t.Fatal(events)
		}
		next := make(chan client.EventsOutput, 1)
		go func() {
			out, err := c.Events(ctx, client.EventsInput{Repo: repo.Repo, After: events.Repos[0].After, WaitS: 20})
			if err != nil {
				t.Error(err)
			}
			next <- out
		}()
		main := "main"
		must[client.RefSetOutput](t)(c.RefSet(ctx, client.RefSetInput{Repo: repo.Repo, Ref: "topic", To: &main}))
		if out := <-next; len(out.Events) != 1 || out.Events[0].Kind != "ref" || !strings.Contains(string(out.Events[0].Data), "refs/heads/topic") {
			t.Fatal(out)
		}

		// A refusal has a code, a text and details.
		_, err = c.ChangesetCreate(ctx, client.ChangesetCreateInput{Repo: repo.Repo, ParentID: &first.ChangesetID, Message: "m",
			Changes: []client.FileChange{{Path: "a.txt", Text: &two}}})
		if e := refused(t, err, client.CodeInvalid, 400); !strings.Contains(string(e.Details), "base_needed") || e.Retry ||
			!strings.Contains(e.Error(), "invalid: ") || !strings.Contains(e.Error(), "base_needed") {
			t.Fatal(e)
		}
		anonymous, err := client.New(address, "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = anonymous.RepoGet(ctx, client.RepoGetInput{Repo: repo.Repo})
		refused(t, err, client.CodeDenied, 401)
		_, err = anonymous.Upload(ctx, repo.Repo, 1, strings.NewReader("x"))
		refused(t, err, client.CodeDenied, 401)

		// A forgotten To, Scope or ParentID is refused here: it would delete the
		// branch, give a token without limits, or begin a new history.
		tip := first.ChangesetID
		if _, err := c.RefSet(ctx, client.RefSetInput{Repo: repo.Repo, Ref: "topic", Expect: &tip}); err == nil || !strings.Contains(err.Error(), "Delete") {
			t.Error("a nil To:", err)
		}
		if _, err := c.RefSet(ctx, client.RefSetInput{Repo: repo.Repo, Ref: "topic", Expect: &tip, To: &main, Delete: true}); err == nil {
			t.Error("To and Delete")
		}
		if gone := must[client.RefSetOutput](t)(c.RefSet(ctx, client.RefSetInput{Repo: repo.Repo, Ref: "topic", Expect: &tip, Delete: true})); gone.New != nil {
			t.Error(gone)
		}
		forgot := client.ChangesetCreateInput{Repo: repo.Repo, Message: "m", Changes: []client.FileChange{{Path: "a.txt", Text: &two}}}
		if _, err := c.ChangesetCreate(ctx, forgot); err == nil || !strings.Contains(err.Error(), "Root") {
			t.Error("a nil ParentID:", err)
		}
		forgot.ParentID, forgot.Root = &tip, true
		if _, err := c.Call(ctx, "changeset_create", &forgot, nil); err == nil || !strings.Contains(err.Error(), "Root") {
			t.Error("ParentID and Root:", err)
		}
		if _, err := c.TokenCreate(ctx, client.TokenCreateInput{Label: "bot"}); err == nil || !strings.Contains(err.Error(), "FullScope") {
			t.Error("a nil Scope:", err)
		}
		made := must[client.NewToken](t)(c.TokenCreate(ctx, client.TokenCreateInput{Label: "bot", FullScope: true}))
		narrow := must[client.NewToken](t)(c.TokenCreate(ctx, client.TokenCreateInput{Label: "narrow", Scope: []client.ScopeItem{{In: []string{repo.Repo}, Rights: []string{"read"}}}}))
		for _, info := range must[client.TokenListOutput](t)(c.TokenList(ctx, client.TokenListInput{})).Tokens {
			if info.ID == made.ID && info.Scope != nil || info.ID == narrow.ID && (len(info.Scope) != 1 || info.Scope[0].Rights[0] != "read") {
				t.Error(info)
			}
		}

		// A conflict of Land and of ChangesetCombine has types.
		ours, theirs := "ours\n", "theirs\n"
		var drafts []string
		for _, text := range []*string{&ours, &theirs} {
			drafts = append(drafts, must[client.ChangesetCreateOutput](t)(c.ChangesetCreate(ctx, client.ChangesetCreateInput{Repo: repo.Repo, ParentID: &tip,
				Message: "edit", Changes: []client.FileChange{{Path: "docs/b.txt", Text: text, BaseContentID: contentOf(t, c, repo.Repo, tip, "docs/b.txt")}}})).ChangesetID)
		}
		must[client.LandOutput](t)(c.Land(ctx, client.LandInput{Repo: repo.Repo, Ref: "main", Source: drafts[0]}))
		_, err = c.Land(ctx, client.LandInput{Repo: repo.Repo, Ref: "main", Source: drafts[1]})
		conflict := refused(t, err, client.CodeConflict, 409).Conflict()
		if conflict == nil || len(conflict.Conflicts) != 1 || conflict.Conflicts[0].Path != "docs/b.txt" || len(conflict.Conflicts[0].Hunks) != 1 ||
			conflict.Conflicts[0].Hunks[0].Change != theirs || conflict.Onto != drafts[0] {
			t.Fatal(conflict, err)
		}
		again := conflict.Next.Arguments
		_, err = c.ChangesetCombine(ctx, again)
		if again := refused(t, err, client.CodeConflict, 409).Conflict(); again == nil || again.At != drafts[1] {
			t.Fatal(again, err)
		}
		if (&client.Error{Code: client.CodeInvalid}).Conflict() != nil {
			t.Error("a conflict of another error")
		}

		// A bundle of a git repository.
		source := t.TempDir()
		taltest.Git(t, source, "init", "-q", "-b", "main")
		if err := os.WriteFile(filepath.Join(source, "c.txt"), []byte("c\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		taltest.Git(t, source, "add", "c.txt")
		taltest.Git(t, source, "-c", "user.name=ana", "-c", "user.email=ana@example.com", "commit", "-q", "-m", "c")
		bundle := filepath.Join(t.TempDir(), "bundle")
		taltest.Git(t, source, "bundle", "create", "-q", bundle, "--branches")
		must[client.Repository](t)(c.RepoCreate(ctx, client.RepoCreateInput{Repo: "ana/imported"}))
		f := must[*os.File](t)(os.Open(bundle))
		defer f.Close()
		info := must[os.FileInfo](t)(f.Stat())
		must[client.Import](t)(c.ImportBundle(ctx, "ana/imported", info.Size(), f))
		for {
			row := must[client.Import](t)(c.ImportGet(ctx, client.ImportGetInput{Repo: "ana/imported"}))
			if row.State == "done" {
				break
			}
			if row.State != "waiting" && row.State != "running" {
				t.Fatal(row.State, string(row.Report))
			}
			time.Sleep(100 * time.Millisecond)
		}
		refs := must[client.RefListOutput](t)(c.RefList(ctx, client.RefListInput{Repo: "ana/imported"}))
		if len(refs.Refs) != 1 || refs.Refs[0].Ref != "refs/heads/main" {
			t.Fatal(refs)
		}

		// Every method reaches its operation: the server answers, or refuses
		// the empty input with a code.
		every := reflect.ValueOf(c)
		called := 0
		for i := range every.NumMethod() {
			name, m := every.Type().Method(i).Name, every.Method(i)
			if m.Type().NumIn() != 2 || m.Type().NumOut() != 2 || !strings.HasSuffix(m.Type().In(1).Name(), "Input") {
				continue
			}
			if name == "Raw" || name == "Archive" {
				continue
			}
			called++
			in := reflect.New(m.Type().In(1)).Elem()
			// Their nil is refused here without it.
			for _, flag := range []string{"FullScope", "Delete", "Root"} {
				if f := in.FieldByName(flag); f.IsValid() {
					f.SetBool(true)
				}
			}
			out := m.Call([]reflect.Value{reflect.ValueOf(ctx), in})
			if err, _ := out[1].Interface().(error); err != nil {
				var e *client.Error
				if !errors.As(err, &e) || e.Code == "" || strings.Contains(e.Message, "no such operation") {
					t.Error(name, err)
				}
			}
		}
		if called < 60 {
			t.Error("only", called, "methods of operations")
		}
	})
}

func TestRefused(t *testing.T) {
	for _, server := range []string{"", "tal.example.com", "ftp://tal.example.com", "https://ana:secret@tal.example.com",
		"https://tal.example.com/?token=x", "http://tal.example.com", "http://192.0.2.1"} {
		if _, err := client.New(server, ""); err == nil {
			t.Error("took", server)
		} else if plain := strings.HasPrefix(server, "http://"); errors.Is(err, client.ErrPlainHTTP) != plain {
			t.Error(server, err)
		}
	}
	for _, server := range []string{"https://tal.example.com", "http://localhost:8080", "http://[::1]:8080"} {
		if _, err := client.New(server, ""); err != nil {
			t.Error(server, err)
		}
	}

	// A redirect takes the token to no other host.
	reached := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer elsewhere.Close()
	redirects := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect))
	defer redirects.Close()
	c, err := client.New(redirects.URL, "made-up")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.RepoList(ctx, client.RepoListInput{}); err == nil || !strings.Contains(err.Error(), "307") || reached {
		t.Error(err, reached)
	}

	// Nothing of these is sent.
	if _, err := c.Do(ctx, "GET", ".example.com/x", nil, nil); err == nil || !strings.Contains(err.Error(), "begins with /") {
		t.Error(err)
	}
	for _, repo := range []string{"", "ana", "ana/", "/app", "../app", "ana/..", "ana/app/x"} {
		if _, err := c.Upload(ctx, repo, 0, strings.NewReader("")); err == nil || !strings.Contains(err.Error(), "owner/name") {
			t.Error(repo, err)
		}
	}
	for _, in := range []client.RawInput{{Path: ""}, {Path: "a//b"}, {Path: "../b"}, {Path: "a/."}, {Path: "/%zz"},
		{Path: "/a/%2E%2E/b"}, {Path: "a", Rev: ""}, {Path: "a", Rev: ".."}} {
		if in.Repo = "ana/app"; in.Rev == "" && in.Path != "a" {
			in.Rev = "main"
		}
		if _, err := c.Raw(ctx, in); err == nil || !strings.Contains(err.Error(), "is not ") {
			t.Error(in, err)
		}
	}
	// An answer without the error object is no *Error.
	broken := httptest.NewServer(http.NotFoundHandler())
	defer broken.Close()
	c, err = client.New(broken.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	var e *client.Error
	if _, err := c.RepoList(ctx, client.RepoListInput{}); err == nil || errors.As(err, &e) {
		t.Error(err)
	}
}

// No type of internal/ and no other module can show in the API.
func TestOnlyStandardLibrary(t *testing.T) {
	out := must[[]byte](t)(exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".").Output())
	if got := strings.Fields(string(out)); !slices.Equal(got, []string{"github.com/this-is-not-engineering/talea/client"}) {
		t.Error(got)
	}
}

// A program of another module, outside this repository.
func TestAnotherModule(t *testing.T) {
	root := must[string](t)(filepath.Abs(".."))
	dir := t.TempDir()
	for name, text := range map[string]string{
		"go.mod": `module example.com/product

go 1.27

require github.com/this-is-not-engineering/talea v0.0.0

replace github.com/this-is-not-engineering/talea => ` + root + "\n",
		"main.go": `package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/this-is-not-engineering/talea/client"
)

func main() {
	ctx := context.Background()
	c, err := client.New(os.Getenv("TAL_SERVER"), os.Getenv("TAL_TOKEN"))
	if err != nil {
		panic(err)
	}
	repo, err := c.RepoCreate(ctx, client.RepoCreateInput{Repo: "ana/product"})
	if err != nil {
		panic(err)
	}
	up, err := c.Upload(ctx, repo.Repo, 2, strings.NewReader("x\n"))
	if err != nil {
		panic(err)
	}
	draft, err := c.ChangesetCreate(ctx, client.ChangesetCreateInput{Repo: repo.Repo, Message: "x", Root: true,
		Changes: []client.FileChange{{Path: "x", ContentID: up.ContentID}}})
	if err != nil {
		panic(err)
	}
	file, err := c.Raw(ctx, client.RawInput{Repo: repo.Repo, Rev: draft.ChangesetID, Path: "x"})
	if err != nil {
		panic(err)
	}
	file.Close()
	_, err = c.Land(ctx, client.LandInput{Repo: repo.Repo})
	var refused *client.Error
	if !errors.As(err, &refused) {
		panic(err)
	}
	fmt.Println(repo.Repo, refused.Code)
}
`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = dir
	// Nothing is downloaded: the package needs no module.
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off",
		"TAL_SERVER="+exampleServer, "TAL_TOKEN="+exampleToken)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ana/product invalid" {
		t.Errorf("%v: %s", err, out)
	}
}

// contentOf is the content_id of a file, as a change that replaces it needs it.
func contentOf(t *testing.T, c *client.Client, repo, rev, path string) string {
	t.Helper()
	read := must[client.FileReadOutput](t)(c.FileRead(context.Background(), client.FileReadInput{Repo: repo, Rev: rev, Files: []client.FileReq{{Path: path}}}))
	return *read.Files[0].ContentID
}
