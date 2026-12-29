package gitcopy

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// packed makes a bare repository with one pack of the objects that fill adds.
func packed(t *testing.T, fill func(add func(kind, data string) format.GitID)) string {
	t.Helper()
	dir := t.TempDir()
	taltest.Git(t, dir, "init", "-q", "--bare", "--template=", ".")
	if err := os.MkdirAll(dir+"/objects/pack", 0o700); err != nil {
		t.Fatal(err)
	}
	err := WritePack(context.Background(), dir, func(add Add) error {
		fill(func(kind, data string) format.GitID {
			id, err := add(kind, int64(len(data)), strings.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			return id
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCheckPacks(t *testing.T) {
	ctx := context.Background()
	strict, err := Strict(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strict, "badTimezone=warn") || !strings.Contains(strict, "badFilemode=warn") {
		t.Fatalf("strict: %s", strict)
	}
	const who = "author A <a@x> 1 +051800\ncommitter A <a@x> yesterday +0000\n\nm\n"
	entry := func(mode, name string, id format.GitID) string { return mode + " " + name + "\x00" + string(id[:]) }

	var commit, tree format.GitID
	dir := packed(t, func(add func(string, string) format.GitID) {
		blob := add("blob", "x\n")
		tree = add("tree", entry("100664", "a", blob))
		commit = add("commit", "tree "+tree.String()+"\n"+who)
	})
	got, err := CheckPacks(ctx, dir, strict, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	for message, object := range map[string]format.GitID{"badTimezone": commit, "badDate": commit, "badFilemode": tree} {
		i := slices.IndexFunc(got, func(w Warning) bool { return w.Message == message })
		if i < 0 || got[i].Count != 1 || got[i].Objects[0] != object {
			t.Errorf("%s: %+v", message, got)
		}
	}
	// A push relaxes nothing.
	var refused *ObjectError
	if _, err := CheckPacks(ctx, dir, "", 0); !errors.As(err, &refused) {
		t.Errorf("nothing relaxed: %v", err)
	}

	bad := map[string]func(add func(string, string) format.GitID){
		".git in a tree": func(add func(string, string) format.GitID) {
			add("tree", entry("100644", ".git", add("blob", "x")))
		},
		"a name twice": func(add func(string, string) format.GitID) {
			blob := add("blob", "x")
			add("tree", entry("100644", "a", blob)+entry("100755", "a", blob))
		},
		"a bad .gitmodules": func(add func(string, string) format.GitID) {
			blob := add("blob", "[submodule \"x\"]\n\turl = -u./payload\n\tpath = x\n")
			add("tree", entry("100644", ".gitmodules", blob))
		},
		"no author": func(add func(string, string) format.GitID) {
			add("commit", "tree "+add("tree", "").String()+"\ncommitter A <a@x> 1 +0000\n\nm\n")
		},
	}
	for name, fill := range bad {
		_, err := CheckPacks(ctx, packed(t, fill), strict, 0)
		if !errors.As(err, &refused) || !errors.Is(err, format.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A loose object was checked by nobody.
	taltest.Git(t, dir, "hash-object", "-w", "--stdin")
	if _, err := CheckPacks(ctx, dir, strict, 0); err == nil || errors.As(err, &refused) {
		t.Errorf("loose object: %v", err)
	}
}

func TestObjects(t *testing.T) {
	var blob format.GitID
	dir := packed(t, func(add func(string, string) format.GitID) { blob = add("blob", strings.Repeat("y", 1000)) })
	o, err := openObjects(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer o.close()
	if _, _, err := o.read(blob, "blob", 999); !errors.Is(err, format.ErrTooLarge) {
		t.Errorf("over the limit: %v", err)
	}
	if _, _, err := o.read(blob, "commit", 1<<20); !errors.Is(err, format.ErrInvalid) {
		t.Errorf("another type: %v", err)
	}
	// Both left the stream in order.
	if kind, data, err := o.read(blob, "blob", 1000); err != nil || kind != "blob" || !bytes.Equal(data, bytes.Repeat([]byte("y"), 1000)) {
		t.Errorf("read: %s %d %v", kind, len(data), err)
	}
	if _, _, err := o.read(format.GitID{1}, "blob", 1); !errors.Is(err, format.ErrInvalid) || !strings.Contains(err.Error(), "missing object") {
		t.Errorf("missing: %v", err)
	}
}
