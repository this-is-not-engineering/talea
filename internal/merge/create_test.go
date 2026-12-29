package merge

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	httpGo   = "package client\n\nfunc (c *Client) do(req *Request) error {\n\treturn c.do(req)\n}\n"
	retryOld = "package client\n\n// TODO\n"
	retryNew = "package client\n\nfunc retry(n int, f func() error) error {\n\treturn f()\n}\n"
)

// exampleCall is step 2 of the example in writing.md.
func exampleCall(parent format.ID) ChangesetCreate {
	call := in(parent,
		edit("client/http.go", "\treturn c.do(req)\n", "\treturn retry(3, func() error { return c.do(req) })\n"),
		text("client/retry.go", retryNew))
	call.Message = "Retry requests\n\nThree tries, then give up."
	return call
}

var httpNew = strings.Replace(httpGo, "\treturn c.do(req)\n", "\treturn retry(3, func() error { return c.do(req) })\n", 1)

func TestExample(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		first := e.create(in(root, text("client/http.go", httpGo), text("client/retry.go", retryOld)))
		call := exampleCall(first.ChangesetID)

		r := e.refused(e.ana, call, format.ErrInvalid)
		want := "client/retry.go exists at " + first.ChangesetID.String() + ". Send the content_id that you read as base_content_id."
		if r.Message != want || !reflect.DeepEqual(r.Details, map[string]any{"paths": []Fault{{Path: "client/retry.go", Reason: "base_needed"}}}) {
			t.Fatalf("%q %+v", r.Message, r.Details)
		}

		call.Changes[1] = call.Changes[1].base(retryOld)
		call.Time = ptr(time.Now().Unix())
		out := e.create(call)
		if out.Existed || out.Time != *call.Time || out.ExpiresAt <= time.Now().UnixMicro() || out.NormalizedPaths != nil {
			t.Errorf("%+v", out)
		}
		if got := e.tree(out.ChangesetID); !maps.Equal(got, map[string]string{"client/http.go": httpNew, "client/retry.go": retryNew}) {
			t.Errorf("%q", got)
		}
		j, err := json.Marshal(out)
		e.must(err)
		var keys map[string]any
		e.must(json.Unmarshal(j, &keys))
		if got := slices.Sorted(maps.Keys(keys)); !slices.Equal(got, []string{"changeset_id", "existed", "expires_at", "git_id", "time"}) {
			t.Errorf("%s", j)
		}
		if s := out.Text(); !strings.HasPrefix(s, "== draft "+out.ChangesetID.String()+", git "+out.GitID.String()+
			"\n== 2 files changed: client/http.go, client/retry.go\n== it is on no branch and expires ") {
			t.Errorf("%q", s)
		}
	})
}

// Sixty equal calls at two servers give one draft, and no file is left over.
func TestRepeat(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		first := e.create(in(root, text("a", "one\n")))
		call := in(first.ChangesetID, text("a", "two\n").base("one\n"), text("b", "new\n"))
		call.Time = ptr(time.Now().Unix())
		_, _, other := e.server()
		files := e.files()

		out := make([]ChangesetCreateOutput, 60)
		errs := make([]error, len(out))
		var wg sync.WaitGroup
		for i := range out {
			m := []*Merger{e.m, other}[i%2]
			wg.Go(func() {
				out[i], errs[i] = m.Create(ctx, e.ana, call)
				out[i].Cleanup()
			})
		}
		wg.Wait()
		created := 0
		for i, o := range out {
			e.must(errs[i])
			if o.ChangesetID != out[0].ChangesetID || o.GitID != out[0].GitID {
				t.Fatalf("two ids: %v %v", o.ChangesetID, out[0].ChangesetID)
			}
			if !o.Existed {
				created++
			}
		}
		if created != 1 || e.drafts() != 2 || e.files() != files+2 {
			t.Errorf("%d new, %d drafts, %d files more", created, e.drafts(), e.files()-files)
		}
		later := e.create(call)
		if !later.Existed || later.ExpiresAt < out[0].ExpiresAt {
			t.Errorf("%+v", later)
		}
	})
}

// One call with one fault of each kind gets all of them, and writes nothing.
func TestAllFaults(t *testing.T) {
	const pointer = "version https://git-lfs.github.com/spec/v1\noid sha256:" +
		"4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393\nsize 12\n"
	each(t, func(t *testing.T, e *env) {
		latin := "caf\xe9\n"
		first := e.create(in(root,
			text("file", "aaa\nb\n"), text("wrong", "caf\n"), Change{Path: "latin", ContentID: e.upload(latin)},
			text("dir/x", "x\n"), text("dir3/y", "y\n"), text("bin", "a\x00b"), text("Readme", "r\n"),
			text("replace", "r1\n"), text("stale", "s\n"),
			text(".gitattributes", "*.big filter=lfs diff=lfs merge=lfs -text\n"), text("y.big", "old")))
		changes := []Change{
			text("a/../b", ""),
			text("twice", "1"), text("twice", "2"),
			{Path: "two-forms", Text: ptr(""), Delete: true},
			text("mode-bad", "").as("dir"),
			text("badlink", "").as("link"),
			{Path: "subm", SubmoduleID: "xyz"},
			{Path: "gone", Delete: true},
			edit("nofile", "a", "b"),
			{Path: "dir", Delete: true},
			text("file/below", ""),
			text("dir3", ""),
			text("README", ""),
			edit("file", "", "", "zz", "", "a", "", "b\n", "", "\nb\n", ""),
			edit("wrong", "�", "e"),
			edit("bin", "a", "b"),
			text("replace", "r2\n"),
			edit("stale", "s", "t").base("another\n"),
			text("latin", "cafe\n").base(latin),
			{Path: "up", ContentID: strings.Repeat("ab", 32)},
			from("copy", first.ChangesetID, "no/where"),
			edit("y.big", "version", "v"),
			text("pointer", pointer),
			text(".gitmodules", "[submodule \"x\"]\n\tpath = x\n\turl = -u./payload\n"),
			text("good", "good\n"),
		}
		r := e.refused(e.ana, in(first.ChangesetID, changes...), format.ErrInvalid)
		want := []string{
			"a/../b path", "twice path_twice", "two-forms one_form", "mode-bad mode", "badlink link_target",
			"subm submodule_id", "gone no_such_path", "nofile no_such_file", "dir is_directory",
			"file/below file_in_the_way", "dir3 directory_in_the_way", "README case_clash",
			"file old_empty", "file old_not_found", "file old_not_unique", "file edits_overlap",
			"wrong replacement_character", "bin binary", "replace base_needed", "stale base_changed",
			"latin base_not_utf8", "up not_uploaded", "copy no_source", "y.big lfs_edits",
			"pointer lfs_object_missing", ".gitmodules git_check",
		}
		if got := reasonsOf(r); !slices.Equal(got, want) {
			t.Errorf("got %q", got)
		}
		faults := r.Details["paths"].([]Fault)
		for _, f := range faults {
			switch {
			case f.Reason == "case_clash" && f.Other != "Readme",
				f.Reason == "old_not_unique" && (f.Edit != 3 || !slices.Equal(f.Lines, []int{1, 1, 1})),
				f.Reason == "edits_overlap" && f.Edit != 5,
				f.Reason == "git_check" && !strings.HasPrefix(f.Text, "error: "):
				t.Errorf("%+v", f)
			}
		}

		// At most 50 entries.
		var many []Change
		for i := range 60 {
			many = append(many, Change{Path: "gone" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Delete: true})
		}
		r = e.refused(e.ana, in(first.ChangesetID, many...), format.ErrInvalid)
		if len(r.Details["paths"].([]Fault)) != 50 || r.Details["more"] != 10 {
			t.Errorf("%+v", r.Details)
		}
	})
}

// An old base is always refused, and the answer does not give the new id.
func TestBaseChanged(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		first := e.create(in(root, text("a", "one\n"), text("d/b", "b\n")))
		second := e.create(in(first.ChangesetID, text("a", "two\n").base("one\n"), Change{Path: "d/b", Delete: true}))
		now := e.tree(second.ChangesetID)["a"]
		id, _ := format.HashContent([]byte(now))

		for _, c := range []Change{
			text("a", "three\n").base("one\n"),
			edit("a", "one", "1").base("one\n"), // before the edit is looked for
			{Path: "a", Delete: true, BaseContentID: text("", "").base("one\n").BaseContentID},
			text("d/b", "b2\n").base("b\n"), // gone
			text("new", "n\n").base("n\n"),  // never was
		} {
			r := e.refused(e.ana, in(second.ChangesetID, c), access.ErrConflict)
			if got := reasonsOf(r); !slices.Equal(got, []string{c.Path + " base_changed"}) {
				t.Errorf("%q", got)
			}
			next := r.Details["next"].(map[string]any)
			if next["operation"] != "file_read" || strings.Contains(r.Message+r.Details["next"].(map[string]any)["text"].(string), id.String()) {
				t.Errorf("%v %+v", r, next)
			}
			args, err := json.Marshal(next["arguments"])
			e.must(err)
			want := `{"files":[{"path":"` + c.Path + `"}],"repo":"ana/shop","rev":"` + second.ChangesetID.String() + `"}`
			if string(args) != want {
				t.Errorf("%s", args)
			}
		}
		// With another fault the call is invalid.
		r := e.refused(e.ana, in(second.ChangesetID, text("a", "3").base("one\n"), edit("nofile", "a", "")), format.ErrInvalid)
		if len(reasonsOf(r)) != 2 || r.Details["next"] != nil {
			t.Errorf("%+v", r.Details)
		}
		// A delete needs no base.
		e.create(in(second.ChangesetID, Change{Path: "a", Delete: true}))
	})
}

func TestNoChanges(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		first := e.create(in(root, text("a", "one\n")))
		for _, c := range [][]Change{
			nil,
			{edit("a", "one", "one")},
			{edit("a")},
			{text("a", "one\n")}, // nothing to overwrite, so no base is needed
			{{Path: "a", ContentID: e.upload("one\n")}},
			{from("a", first.ChangesetID, "a")},
			{from("a", first.ChangesetID, "a").as("file")},
		} {
			r := e.refused(e.ana, in(first.ChangesetID, c...), format.ErrInvalid)
			if r.Details["reason"] != "no_changes" {
				t.Errorf("%+v: %v %+v", c, r, r.Details)
			}
		}
		// What changes nothing is dropped, and the rest is stored.
		out := e.create(in(first.ChangesetID, text("a", "one\n"), text("b", "b\n")))
		if !strings.Contains(out.Text(), "== 1 file changed: b\n") {
			t.Errorf("%q", out.Text())
		}
	})
}

func TestRefusedCalls(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		first := e.create(in(root, text("a", "one\n")))
		call := func(change func(*ChangesetCreate)) ChangesetCreate {
			c := in(first.ChangesetID, text("b", "b\n"))
			change(&c)
			return c
		}
		now := time.Now().Unix()
		random := strings.Repeat("cd", 32)
		for name, c := range map[string]struct {
			call    ChangesetCreate
			code    error
			details map[string]any
		}{
			"unknown repo":   {call(func(c *ChangesetCreate) { c.Repo = "ana/none" }), access.ErrNotFound, map[string]any{"field": "repo"}},
			"unknown parent": {call(func(c *ChangesetCreate) { c.ParentID = &random }), access.ErrNotFound, map[string]any{"field": "parent_id"}},
			"short parent": {call(func(c *ChangesetCreate) { c.ParentID = ptr(first.ChangesetID.String()[:20]) }), format.ErrInvalid,
				map[string]any{"field": "parent_id", "reason": "not_full_id", "full_id": first.ChangesetID}},
			"unknown from": {call(func(c *ChangesetCreate) { c.Changes = []Change{{Path: "b", From: &From{random, "a"}}} }),
				access.ErrNotFound, map[string]any{"field": "from.rev", "path": "b"}},
			"empty message": {call(func(c *ChangesetCreate) { c.Message = "" }), format.ErrInvalid,
				map[string]any{"field": "message", "reason": "message"}},
			"blank first line": {call(func(c *ChangesetCreate) { c.Message = " \n\nbody" }), format.ErrInvalid,
				map[string]any{"field": "message", "reason": "message"}},
			"NUL in message": {call(func(c *ChangesetCreate) { c.Message = "a\x00" }), format.ErrInvalid,
				map[string]any{"field": "message", "reason": "message"}},
			"long message": {call(func(c *ChangesetCreate) { c.Message = strings.Repeat("a", 1<<16+1) }), format.ErrTooLarge,
				map[string]any{"limit": "message_bytes", "max": 1 << 16, "value": 1<<16 + 1}},
			"milliseconds": {call(func(c *ChangesetCreate) { c.Time = ptr(now * 1000) }), format.ErrInvalid,
				map[string]any{"field": "time", "reason": "time"}},
			"future": {call(func(c *ChangesetCreate) { c.Time = ptr(now + 16*60) }), format.ErrInvalid,
				map[string]any{"field": "time", "reason": "time"}},
			"past": {call(func(c *ChangesetCreate) { c.Time = ptr(now - 25*3600) }), format.ErrInvalid,
				map[string]any{"field": "time", "reason": "time"}},
			"too many changes": {call(func(c *ChangesetCreate) { c.Changes = make([]Change, 2001) }), format.ErrTooLarge,
				map[string]any{"limit": "changes", "max": 2000, "value": 2001}},
			"too many edits in a file": {call(func(c *ChangesetCreate) { c.Changes = []Change{{Path: "a", Edits: make([]Edit, 101)}} }),
				format.ErrTooLarge, map[string]any{"limit": "edits_per_file", "max": 100, "value": 101, "path": "a"}},
			"too many edits": {call(func(c *ChangesetCreate) {
				c.Changes = slices.Repeat([]Change{{Path: "a", Edits: make([]Edit, 91)}}, 11)
			}), format.ErrTooLarge, map[string]any{"limit": "edits", "max": 1000, "value": 1001}},
			"large attributes": {call(func(c *ChangesetCreate) {
				c.Changes = []Change{text(".gitattributes", strings.Repeat("a text\n", 1<<18))}
			}), format.ErrTooLarge, map[string]any{"limit": "attributes_bytes", "max": 1 << 20, "value": 7 << 18}},
		} {
			r := e.refused(e.ana, c.call, c.code)
			if !reflect.DeepEqual(r.Details, c.details) {
				t.Errorf("%s: %v %+v", name, r, r.Details)
			}
		}

		// A file of more than 1 MiB takes no edits.
		large := e.create(in(root, text("large", strings.Repeat("a\n", 1<<19+1))))
		r := e.refused(e.ana, in(large.ChangesetID, edit("large", "a", "b")), format.ErrTooLarge)
		if r.Details["limit"] != "edit_file_bytes" {
			t.Errorf("%+v", r.Details)
		}

		// With no parent there is no file to edit.
		r = e.refused(e.ana, in(root, edit("a", "one", "two")), format.ErrInvalid)
		if r.Message != "a: there is no parent, so there is no file to edit" {
			t.Errorf("%q", r.Message)
		}

		defer func(d time.Duration) { callTime = d }(callTime)
		callTime = time.Nanosecond
		if _, err := e.call(e.ana, in(root, text("a", ""))); !errors.Is(err, format.ErrTooLarge) {
			t.Errorf("time: %v", err)
		}
	})
}

// A pattern that git cannot match in time refuses the file, and nothing
// unconverted is stored.
func TestSlowAttributes(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		slow := strings.Repeat("a/", 60) + "c"
		r := e.refused(e.ana, in(root, text(".gitattributes", strings.Repeat("**/a/", 30)+"b text\n"), text(slow, "a\r\n")), format.ErrInvalid)
		if got := reasonsOf(r); !slices.Equal(got, []string{slow + " attributes_slow"}) {
			t.Errorf("%q", got)
		}
	})
}

func TestRights(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		call := in(root, text("client/a", "a\n"), text("server/b", "b\n"))
		denied := func(c *access.Caller, code error, details map[string]any) {
			t.Helper()
			if r := e.refused(c, call, code); !reflect.DeepEqual(r.Details, details) {
				t.Errorf("%v %+v", r, r.Details)
			}
		}
		bob := e.account("person", "bob", nil)
		denied(bob, access.ErrNotFound, map[string]any{"field": "repo"})
		e.grant("bob", "read")
		denied(bob, access.ErrDenied, map[string]any{"right": "write", "lacks": "account"})

		token := func(scope access.ScopeItem) (c *access.Caller) {
			e.tx(func(tx *sql.Tx) error {
				made, err := access.TokenCreate(ctx, tx, e.ana, access.TokenCreateInput{Scope: []access.ScopeItem{scope}, Label: "narrow", Seconds: 600})
				if err != nil {
					return err
				}
				c, err = access.Resolve(ctx, tx, access.Credential{Token: made.Token}, "mcp")
				return err
			})
			return c
		}
		denied(token(access.ScopeItem{In: []string{"*"}, Rights: []string{"read"}}), access.ErrDenied,
			map[string]any{"right": "write", "lacks": "token"})
		narrow := token(access.ScopeItem{In: []string{"*"}, Rights: []string{"read", "write"}, Paths: []string{"client"}})
		denied(narrow, access.ErrDenied, map[string]any{"lacks": "token", "paths": []string{"server/b"}})
		if _, err := e.call(narrow, in(root, text("client/a", "a\n"))); err != nil {
			t.Error(err)
		}

		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE repos SET mode = 'archived' WHERE repo_id = $1`, e.repo.ID[:])
			return err
		})
		denied(e.ana, access.ErrDenied, map[string]any{"reason": "archived"})
	})
}

func TestLimits(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		set := func(name string, value *int64) {
			e.tx(func(tx *sql.Tx) error {
				return access.LimitSet(ctx, tx, e.ana, access.LimitSetInput{Principal: "ana", Name: name, Value: value})
			})
		}
		set("open_drafts", ptr(int64(1)))
		call := in(root, text("a", "a\n"))
		call.Time = ptr(time.Now().Unix())
		e.create(call)
		// The limit is checked in the transaction: a file can be left for the
		// sweep, a draft cannot.
		_, err := e.call(e.ana, in(root, text("b", "")))
		var r *Error
		if !errors.As(err, &r) || !errors.Is(err, access.ErrRateLimited) || r.Details["limit"] != "open_drafts" || e.drafts() != 1 {
			t.Errorf("%v", err)
		}
		e.create(call) // a repeat adds no draft
		set("open_drafts", nil)

		// Each new content counts for at least 4 KiB.
		e.m.limiter = access.NewLimiter()
		set("upload_bytes_per_day", ptr(int64(8<<10)))
		e.create(in(root, text("c", "c\n"), text("d", "d\n")))
		r = e.refused(e.ana, in(root, text("e", "e\n")), access.ErrRateLimited) // before any file is written
		if !reflect.DeepEqual(r.Details, map[string]any{"limit": "upload_bytes_per_day", "max": int64(8 << 10)}) || r.RetryAfter <= 0 {
			t.Errorf("%v %+v %v", r, r.Details, r.RetryAfter)
		}
	})
}

// A private fork shares the pool with its source. Its ids tell a caller of the
// source nothing.
func TestForks(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		first := e.create(in(root, text("a", "a\n")))
		var fork format.RowID
		e.tx(func(tx *sql.Tx) (err error) {
			fork, err = e.s.ForkRepo(ctx, tx, e.ana, e.repo.ID, store.RepoRow{Owner: "ana", Name: "fork"})
			return err
		})
		secret := in(root, text("secret", "secret\n"))
		secret.Repo = "ana/fork"
		hidden := e.create(secret)
		u, err := e.s.Upload(ctx, fork, e.ana.Principal, strings.NewReader("uploaded in the fork"), 20)
		e.must(err)
		u.Cleanup()
		own := e.upload("uploaded by ana")

		bob := e.account("person", "bob", nil)
		e.grant("bob", "write")
		for _, c := range []struct {
			name string
			call func(id string) ChangesetCreate
			id   string
			code error
		}{
			{"parent", func(id string) ChangesetCreate {
				c := in(root, text("b", ""))
				c.ParentID = &id
				return c
			}, hidden.ChangesetID.String(), access.ErrNotFound},
			{"from", func(id string) ChangesetCreate {
				return in(first.ChangesetID, Change{Path: "b", From: &From{id, "secret"}})
			}, hidden.ChangesetID.String(), access.ErrNotFound},
			{"content of the fork", func(id string) ChangesetCreate {
				return in(first.ChangesetID, Change{Path: "b", ContentID: id})
			}, u.ID.String(), format.ErrInvalid},
			{"upload of another account", func(id string) ChangesetCreate {
				return in(first.ChangesetID, Change{Path: "b", ContentID: id})
			}, own, format.ErrInvalid},
		} {
			theirs := e.refused(bob, c.call(c.id), c.code)
			random := e.refused(bob, c.call(strings.Repeat("ef", 32)), c.code)
			if theirs.Message != random.Message || !reflect.DeepEqual(theirs.Details, random.Details) {
				t.Errorf("%s: %v %+v, but for a random id %v %+v", c.name, theirs, theirs.Details, random, random.Details)
			}
		}
	})
}
