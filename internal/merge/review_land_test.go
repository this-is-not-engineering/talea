package merge

import (
	"context"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/fault"
)

// events.md: the caller of moveRefs calls syncCopy after its commit. A client
// that goes away just then must not leave the event hidden.
func TestLandCallerGoneAfterCommit(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		next := e.put(base, files{"a": "2\n"})
		gone, cancel := context.WithCancel(ctx)
		defer cancel()
		fault.Hook = func(name string) {
			if name == "move.committed" {
				cancel()
			}
		}
		defer func() { fault.Hook = nil }()
		out, err := e.m.Land(gone, e.ana, landIn(next))
		out.Cleanup()
		if err != nil || out.New != next || out.CopyBehind {
			t.Errorf("land: %+v, %v", out, err)
		}
		e.shownAll()
	})
}
