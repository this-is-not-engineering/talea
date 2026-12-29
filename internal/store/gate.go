package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The gate of docs/design/checks.md: a function of moveRefs.

// asking is what a refused move asks for, in a transaction of its own.
type asking struct {
	ref, via        string
	head, source    format.ID     // the new value, and the source of a land
	from            *format.RowID // the fork that the source of a land is in
	names, onSource []string

	found []askedCheck // what the transaction met, for CheckLines
}

type askedCheck struct{ name, was, output string }

// checkNeed is the names that ref requires. true: only a check on the new tip
// counts.
func checkNeed(ctx context.Context, q querier, repo format.RowID, ref string) (map[string]bool, error) {
	need := map[string]bool{}
	err := each(ctx, q, func(rows *sql.Rows) error {
		var pattern, name string
		var onResult int64
		err := rows.Scan(&pattern, &name, &onResult)
		if err == nil && access.Match(pattern, ref) {
			need[name] = need[name] || onResult == 1
		}
		return err
	}, `SELECT pattern, check_name, on_result FROM ref_rules WHERE repo_id=$1 AND check_name<>''`, repo[:])
	return need, err
}

// sameAsSources is step 4 of the gate for the lands of a call. It runs before
// the lock is taken: changesets never change, so it compares ids and reads no
// file.
func (s *Store) sameAsSources(ctx context.Context, pool format.RowID, m *MoveCall) (map[*Move]bool, error) {
	if !slices.ContainsFunc(m.Moves, func(mv Move) bool { return mv.Land != nil }) {
		return nil, nil
	}
	var rules int
	if err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM ref_rules WHERE repo_id=$1 AND check_name<>''`,
		m.Repo[:]).Scan(&rules); err != nil || rules == 0 {
		return nil, err
	}
	out := map[*Move]bool{}
	for i := range m.Moves {
		if mv := &m.Moves[i]; mv.Land != nil {
			same, err := s.sameAsSource(ctx, pool, mv)
			if err != nil {
				return nil, err
			}
			out[mv] = same
		}
	}
	return out, nil
}

// sameAsSource tells whether, for every path that a new changeset changes, its
// source has the same mode and content there.
func (s *Store) sameAsSource(ctx context.Context, pool format.RowID, mv *Move) (bool, error) {
	for _, pair := range mv.Land.Pairs {
		// A squash or a merge is made from the source of the call.
		if how := mv.Land.How; how == "squash" || how == "merge" {
			pair.From = mv.Land.Source
		}
		if pair.From == pair.To {
			continue
		}
		changes, planned := mv.Land.Planned[pair.To]
		if !planned {
			if mv.Old != nil {
				// A source with nothing left maps to what the branch has: that is not new.
				there, err := s.Contains(ctx, pool, *mv.Old, pair.To)
				if err != nil {
					return false, err
				}
				if there {
					continue
				}
			}
			var err error
			if changes, err = s.Changes(ctx, &Readable{pool: pool, id: pair.To}); err != nil {
				return false, err
			}
		}
		var tree []byte
		err := s.db.Read.QueryRowContext(ctx, `SELECT tree_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
			pool[:], pair.From[:]).Scan(&tree)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil // newValue refuses it
		}
		if err != nil {
			return false, err
		}
		for _, c := range changes {
			e, err := s.Lookup(ctx, &Readable{pool: pool, tree: format.ID(tree)}, c.Path)
			absent := errors.Is(err, access.ErrNotFound)
			if err != nil && !absent {
				return false, err
			}
			switch {
			case c.Mode == format.ModeDeleted:
				if !absent && e.Mode < format.ModeDir { // a directory there: the file is gone
					return false, nil
				}
			case absent || e.Mode != c.Mode,
				c.Mode == format.ModeSubmodule && e.Git != c.Link,
				c.Mode != format.ModeSubmodule && e.ID != c.Blob:
				return false, nil
			}
		}
	}
	return true, nil
}

func (x *mover) passed(id format.ID) (map[string]bool, error) {
	out := map[string]bool{}
	err := each(x.ctx, x.tx, func(rows *sql.Rows) error {
		var name string
		err := rows.Scan(&name)
		out[name] = true
		return err
	}, `SELECT name FROM checks WHERE repo_id=$1 AND changeset_id=$2 AND state='pass'`, x.m.Repo[:], id[:])
	return out, err
}

func shortRef(ref string) string {
	return strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
}

// gate refuses a move to head without the checks that the ref requires. It runs
// under the repository lock, which a report takes too.
func (x *mover) gate(mv *Move, head format.ID) error {
	x.retest = nil
	need, err := checkNeed(x.ctx, x.tx, x.m.Repo, mv.Ref)
	if err != nil || len(need) == 0 {
		return err
	}
	onHead, err := x.passed(head)
	if err != nil {
		return err
	}
	a := &asking{ref: mv.Ref, via: x.m.Via, head: head, onSource: []string{}}
	var onSource map[string]bool
	same := false
	if mv.Land != nil {
		a.source, a.from = mv.Land.Source, mv.Land.SourceRepo
		// Results of the source count only for what the mapping made from it.
		same = x.same[mv] && (head == a.source || slices.ContainsFunc(mv.Land.Pairs, func(p Pair) bool { return p.To == head }))
		if onSource, err = x.passed(a.source); err != nil {
			return err
		}
	}
	var retest []string
	for _, name := range slices.Sorted(maps.Keys(need)) {
		sourceCounts := same && !need[name]
		switch {
		case onHead[name]:
		case sourceCounts && onSource[name]:
			retest = append(retest, name)
		default:
			a.names = append(a.names, name)
			if sourceCounts || mv.Land != nil && head == a.source {
				a.onSource = append(a.onSource, name)
			}
		}
	}
	if a.names == nil {
		x.retest = retest
		return nil
	}
	return &MoveError{Code: ErrChecksMissing, Message: fmt.Sprintf("%s needs: %s", shortRef(mv.Ref), strings.Join(a.names, ", ")),
		Details: map[string]any{"missing": a.names, "on_source": a.onSource}, ask: a}
}

// testTip asks for the test of a new tip that only its source has passed, and
// takes back the request for the old tip, so that one such test waits for each
// branch and name (checks.md, "The new tip is tested again").
func (x *mover) testTip(cur, next *refTarget, source format.ID) error {
	ctx, tx, repo := x.ctx, x.tx, x.m.Repo
	for _, name := range x.retest {
		// A runner took it: a test. A product reported it: an approval.
		var claimed int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM checks WHERE repo_id=$1 AND changeset_id=$2 AND name=$3 AND claimed_by IS NOT NULL`,
			repo[:], source[:], name).Scan(&claimed); err != nil {
			return err
		}
		if claimed == 0 {
			continue
		}
		if cur != nil {
			if _, err := tx.ExecContext(ctx, `DELETE FROM checks WHERE repo_id=$1 AND changeset_id=$2 AND name=$3 AND state='requested' AND requested_by IS NULL`,
				repo[:], cur.changeset[:], name); err != nil {
				return err
			}
		}
		t, err := x.s.clock(ctx, tx)
		if err != nil {
			return err
		}
		// A row that the new tip has stays: only check_set and a refused move
		// ask again after a fail.
		was, err := checkState(ctx, tx, repo, next.changeset, name, t)
		if err != nil {
			return err
		}
		if was != "" {
			continue
		}
		asked, err := x.s.ask(ctx, tx, repo, x.pool, next.changeset, name, "", nil, t)
		if err != nil {
			return err
		}
		if asked {
			db.Checks.Add(1, "requested")
		}
	}
	return nil
}

// askMissing is the second transaction of a refused move: it asks for each
// missing check, and notes in the answer what it did not ask for.
func (s *Store) askMissing(ctx context.Context, m *MoveCall, refused *MoveError) error {
	a := refused.ask
	var asked int
	var notRequested []string
	err := s.update(ctx, func(tx *sql.Tx) error {
		asked, notRequested, a.found = 0, nil, nil
		pool, err := poolOf(ctx, tx, m.Repo)
		if err != nil {
			return err
		}
		r, err := s.lockChecks(ctx, tx, pool, m.Repo)
		if err != nil {
			return err
		}
		if r.Mode == "archived" {
			notRequested = a.names
			return nil
		}
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		left, _, err := openChecks(ctx, tx, m.Caller)
		if err != nil {
			return err
		}
		for _, name := range a.names {
			target := a.head
			if slices.Contains(a.onSource, name) {
				target = a.source
			}
			ok, err := readable(ctx, tx, pool, m.Repo, target)
			if err != nil {
				return err
			}
			// A source in a fork becomes a draft here, as for check_set with
			// source_repo. What stays unreadable is not asked for.
			if !ok && a.from != nil && target == a.source {
				if ok, err = readable(ctx, tx, pool, *a.from, target); err != nil {
					return err
				}
				if ok {
					if err := showFork(ctx, tx, m.Caller, pool, m.Repo, *a.from, target); err != nil {
						return err
					}
				}
			}
			found := askedCheck{name: name}
			if found.was, err = checkState(ctx, tx, m.Repo, target, name, t); err != nil {
				return err
			}
			full := false
			if found.was == "" {
				if full, err = fullOfNames(ctx, tx, m.Repo, target); err != nil {
					return err
				}
			}
			if !ok || full || (found.was == "" || found.was == "fail") && left <= 0 {
				notRequested = append(notRequested, name)
				continue
			}
			if found.was == "fail" {
				if err := tx.QueryRowContext(ctx, `SELECT output FROM checks WHERE repo_id=$1 AND changeset_id=$2 AND name=$3`,
					m.Repo[:], target[:], name).Scan(&found.output); err != nil {
					return err
				}
			}
			changed, err := s.ask(ctx, tx, m.Repo, pool, target, name, a.ref, &m.Caller.Principal, t)
			if err != nil {
				return err
			}
			if changed {
				left--
				asked++
			}
			a.found = append(a.found, found)
		}
		return nil
	})
	if err != nil {
		refused.Details["not_requested"] = a.names
		return err
	}
	if notRequested != nil {
		refused.Details["not_requested"] = notRequested
	}
	if asked > 0 {
		db.Checks.Add(float64(asked), "requested")
		s.Wake(m.Repo)
	}
	return nil
}

// NextStep is what the caller of land or ref_set does after checks_missing.
// "": another refusal.
func (e *MoveError) NextStep() string {
	switch {
	case e.ask == nil:
		return ""
	case e.ask.via == "land":
		return "wait for them with check_list, then call land again with the same source"
	}
	return "wait for them with check_list, then call " + e.ask.via + " again"
}

// logLines is how many lines of a failed log a push shows.
const logLines = 20

// CheckLines is what git prints for a ref that missing checks refused, so that a
// user without tal sees all that is needed. nil: another refusal. A log cannot
// send commands to the terminal: control and format characters are removed.
func (e *MoveError) CheckLines() []string {
	if e.ask == nil {
		return nil
	}
	clean := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029') {
				return -1
			}
			return r
		}, s)
	}
	needs := func(name, then string) string {
		return fmt.Sprintf("%s needs the check %q. %s", clean(shortRef(e.ask.ref)), name, then)
	}
	var out []string
	for _, c := range e.ask.found {
		switch c.was {
		case "":
			out = append(out, needs(c.name, "It was not requested before; it is now."))
		case "requested":
			out = append(out, needs(c.name, "It is requested."))
		case "running":
			out = append(out, needs(c.name, "It is running."))
		case "fail":
			out = append(out, needs(c.name, "It failed, and is requested again. Its log ends:"))
			lines := strings.Split(strings.TrimRight(c.output, "\n"), "\n")
			for _, l := range lines[max(0, len(lines)-logLines):] {
				out = append(out, "  "+clean(l))
			}
		default:
			out = append(out, needs(c.name, "It has passed just now."))
		}
	}
	if not, _ := e.Details["not_requested"].([]string); not != nil {
		for _, name := range not {
			out = append(out, needs(name, "It was not requested: a limit is reached."))
		}
	}
	return append(out, "Your commits are kept for 14 days. Push again when the checks have passed.")
}
