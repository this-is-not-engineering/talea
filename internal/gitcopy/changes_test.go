package gitcopy

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func TestChangeRefNames(t *testing.T) {
	line := func(s string) string { return fmt.Sprintf("%04x%s\n", len(s)+5, s) }
	name, other := strings.Repeat("k", 32), strings.Repeat("z", 32)
	body := line("command=ls-refs") + "0001" + line("ref-prefix refs/changes/") + line("ref-prefix refs/changes/"+name) +
		line("ref-prefix refs/changes/"+name+"/2") + line("ref-prefix refs/changes/"+name+"/") +
		line("ref-prefix refs/changes/*/") + line("ref-prefix refs/changes/"+other+"/") + line("ref-prefix refs/heads/") + "0000"
	if got := namedChanges([]byte(body)); !slices.Equal(got, []string{name, other}) {
		t.Error(got)
	}

	dir := t.TempDir()
	taltest.Git(t, dir, "init", "--quiet", "--bare", ".")
	tree := strings.TrimSpace(taltest.Git(t, dir, "mktree"))
	for _, ref := range []string{"refs/changes/" + name + "/1", "refs/tags/kept"} {
		taltest.Git(t, dir, "update-ref", ref, tree)
	}
	// A draft is no value of a ref: a base does not take it.
	blob := strings.TrimSpace(taltest.Git(t, dir, "hash-object", "-w", "--stdin"))
	taltest.Git(t, dir, "update-ref", "refs/changes/"+name+"/2", blob)
	if values, err := refValues(t.Context(), dir); err != nil || len(values) != 1 {
		t.Fatal(values, err)
	}
	if err := new(Copies).dropChangeRefs(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if got := taltest.Git(t, dir, "for-each-ref"); strings.Contains(got, "refs/changes") || !strings.Contains(got, "refs/tags/kept") {
		t.Error(got)
	}
}
