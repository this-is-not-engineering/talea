package main

// ref_set over /v1, seen by the stock git client (events.md, "ref_set").

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/server"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

type refSet struct {
	Ref      string `json:"ref"`
	Old, New *string
	Forced   bool
	EventNo  int64 `json:"event_no"`
}

// set calls ref_set; an empty expect or to is null. code is that of the error.
func (f *forge) set(token, ref, expect, to, more string) (out refSet, code string) {
	f.t.Helper()
	value := func(s string) string {
		if s == "" {
			return "null"
		}
		return `"` + s + `"`
	}
	status, body, err := post(f.p.url, token, "ref_set",
		fmt.Sprintf(`{"repo":"ana/shop","ref":%q,"expect":%s,"to":%s%s}`, ref, value(expect), value(to), more), &out)
	must(f.t, err)
	if status == 200 {
		return out, ""
	}
	var refused struct {
		Error struct{ Code, Message string }
	}
	must(f.t, json.Unmarshal([]byte(body), &refused))
	f.t.Logf("ref_set %s %s: %s", ref, to, refused.Error.Message)
	return out, refused.Error.Code
}

func TestRefSetEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		must200(t, f.p.url, f.admin, "email_set", `{"principal":"ana","email":"test@tal.invalid","primary":true,"remove":false}`, nil)
		one := f.head(f.work, "HEAD")
		// A draft exists only in the rows until a ref is set to it.
		var list struct {
			Refs []struct {
				ChangesetID string `json:"changeset_id"`
			}
		}
		must200(t, f.p.url, f.admin, "ref_list", `{"repo":"ana/shop","prefix":"refs/heads/main"}`, &list)
		base := list.Refs[0].ChangesetID
		var draft struct {
			ID  string `json:"changeset_id"`
			Git string `json:"git_id"`
		}
		must200(t, f.p.url, f.admin, "changeset_create", fmt.Sprintf(
			`{"repo":"ana/shop","parent_id":%q,"message":"draft","changes":[{"path":"d.txt","text":"d\n"}]}`, base), &draft)

		out, code := f.set(f.admin, "topic", "", draft.ID, "")
		if code != "" || out.Ref != "refs/heads/topic" || out.Old != nil || *out.New != draft.ID || out.EventNo == 0 {
			t.Fatal("create:", code, out)
		}
		f.is("refs/heads/topic", draft.Git)
		// The same value again, expected: nothing to do. Not expected: conflict.
		if out, code := f.set(f.admin, "topic", draft.ID, draft.ID, ""); code != "" || out.EventNo != 0 {
			t.Error("no-op:", code, out)
		}
		if _, code := f.set(f.admin, "topic", "", draft.ID, ""); code != "conflict" {
			t.Error("create over a branch:", code)
		}
		if _, code := f.set(f.admin, "topic", base, one, ""); code != "conflict" {
			t.Error("wrong expect:", code)
		}
		// Back needs force; a git id is as good as the changeset id.
		if _, code := f.set(f.admin, "topic", draft.Git, "main", ""); code != "conflict" {
			t.Error("back without force:", code)
		}
		if out, code := f.set(f.admin, "topic", draft.Git, "main", `,"force":true`); code != "" || !out.Forced || *out.New != base {
			t.Error("forced:", code, out)
		}
		f.is("refs/heads/topic", one)
		// request_key: the first answer again.
		first, code := f.set(f.admin, "topic", base, draft.ID, `,"request_key":"k1"`)
		again, code2 := f.set(f.admin, "topic", base, draft.ID, `,"request_key":"k1"`)
		if code+code2 != "" || first.EventNo != again.EventNo {
			t.Error("replay:", code, code2, first, again)
		}
		// Refused names, values and rights.
		if _, code := f.set(f.admin, "topic/x", "", "main", ""); code != "conflict" {
			t.Error("a name inside a name:", code)
		}
		if _, code := f.set(f.admin, "refs/notes/x", "", "main", ""); code != "invalid" {
			t.Error("a note:", code)
		}
		if _, code := f.set(f.admin, "short", "", base[:20], ""); code != "invalid" {
			t.Error("a short id:", code)
		}
		reader := f.agent("ana.reader", `{"in":["ana/shop"],"rights":["read"]}`)
		if _, code := f.set(reader, "mine", "", "main", ""); code != "denied" {
			t.Error("a reader:", code)
		}
		if _, code := f.set(reader, "refs/tags/mine", "", "main", `,"tag":{"message":"no"}`); code != "denied" {
			t.Error("a tag by a reader:", code)
		}

		// Tags: lightweight and annotated, created once.
		if _, code := f.set(f.admin, "refs/tags/v1", "", "main", ""); code != "" {
			t.Fatal("tag:", code)
		}
		f.is("refs/tags/v1", one)
		out, code = f.set(f.admin, "refs/tags/v2", "", draft.ID, `,"tag":{"message":"Release 2"}`)
		if code != "" {
			t.Fatal("annotated tag:", code)
		}
		if _, code := f.set(f.admin, "tagged", "", "v2", ""); code != "invalid" {
			t.Error("a branch at a tag object:", code)
		}
		if _, code := f.set(f.admin, "refs/tags/v1", base, draft.ID, `,"force":true`); code != "denied" {
			t.Error("a moved tag:", code)
		}
		dir := f.clone(f.admin, "ana/shop")
		text := taltest.Git(t, dir, "cat-file", "-p", "v2")
		for _, want := range []string{"object " + draft.Git + "\n", "type commit\n", "tag v2\n", "tagger ", "<test@tal.invalid> ", "\n\nRelease 2\n"} {
			if !strings.Contains(text, want) {
				t.Errorf("the tag does not have %q:\n%s", want, text)
			}
		}
		taltest.Git(t, dir, "fsck", "--full", "--strict")
		// The id is that of git mktag for the same bytes.
		mktag := exec.Command("git", "-C", dir, "mktag")
		mktag.Stdin = strings.NewReader(text)
		id, err := mktag.Output()
		must(t, err)
		if strings.TrimSpace(string(id)) != f.head(dir, "v2") {
			t.Errorf("git mktag gives %s, the server %s", id, f.head(dir, "v2"))
		}
		// Delete, by the tag id.
		if _, code := f.set(f.admin, "refs/tags/v2", *out.New, "", ""); code != "" {
			t.Error("delete a tag:", code)
		}
		f.is("refs/tags/v2", "")

		// The rules of a protected branch hold here too.
		must200(t, f.p.url, f.admin, "rule_set", `{"repo":"ana/shop","ref":"refs/heads/topic","protect":true}`, nil)
		if _, code := f.set(f.admin, "topic", draft.ID, "main", `,"force":true`); code != "conflict" {
			t.Error("force on a protected branch:", code)
		}
		must200(t, f.p.url, f.admin, "rule_set", `{"repo":"ana/shop","ref":"refs/heads/main","check":"test"}`, nil)
		if _, code := f.set(f.admin, "main", base, draft.ID, ""); code != "checks_missing" {
			t.Error("without the required check:", code)
		}
		f.is("refs/heads/main", one)
		verify(t, f.in.config)

		// An archived repository takes neither.
		cfg, err := server.Load(f.in.config)
		must(t, err)
		d, err := db.Open(context.Background(), cfg.DSN())
		must(t, err)
		defer d.Close()
		_, err = d.Write.ExecContext(context.Background(), `UPDATE repos SET mode='archived' WHERE name='shop'`)
		must(t, err)
		if _, code := f.set(f.admin, "late", "", "main", ""); code != "denied" {
			t.Error("ref_set on an archived repository:", code)
		}
		f.refused(f.work, []string{"denied: ana/shop is archived"}, "origin", "HEAD:late")
	})
}
