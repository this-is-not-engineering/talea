package merge

import (
	"errors"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// countLanded counts a land that moved a branch (events.md, "Metrics").
func countLanded(via string, out LandOutput) {
	if out.dryRun || out.Already {
		return
	}
	result := "ok"
	if out.CopyBehind {
		result = "copy_behind"
	}
	db.Moves.Add(1, via, result)
	db.Changesets.Add(float64(len(out.Mapping)), "landed")
}

// countRefused counts a land that the branch or its rules refused. A call that
// is wrong by itself is no move.
func countRefused(via string, dryRun bool, err error) {
	switch {
	case dryRun:
	case errors.Is(err, store.ErrChecksMissing):
		db.Moves.Add(1, via, "checks_missing")
	case errors.Is(err, access.ErrConflict):
		db.Moves.Add(1, via, "conflict")
	case errors.Is(err, access.ErrDenied):
		db.Moves.Add(1, via, "rule")
	}
}

func countCreated(s *store.Stored) {
	if !s.Existed {
		db.Changesets.Add(1, "created")
	}
}
