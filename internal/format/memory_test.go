package format

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// A few small git trees can hold many files below a very deep directory. The
// memory of Apply must grow with the changes, not with changes times depth.
func TestApplyDeepPathsMemory(t *testing.T) {
	var changes []Change
	for i := range 2000 {
		changes = append(changes, Change{Path: []byte(strings.Repeat("a/", 500) + fmt.Sprintf("f%04d", i)), Mode: ModeFile, Blob: ID{1}})
	}
	blob := func(ID) (Blob, error) { return Blob{Git: GitID{1}}, nil }
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	root, written, err := Apply(&Node{}, changes, nil, blob)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 501 || len(root.Entries) != 1 {
		t.Fatalf("%d nodes written, %d entries in the root", len(written), len(root.Entries))
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 20<<20 {
		t.Errorf("Apply allocated %d MiB for %d changes", n>>20, len(changes))
	}
}
