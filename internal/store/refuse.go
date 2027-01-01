package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// What refuses a new changeset: the block list of a removal and the limit
// open_drafts.

// ErrBlocked is what OpenContent, ReadTail and ReadTag answer for what an open
// removal blocks.
var ErrBlocked = fmt.Errorf("%w: blocked by a removal", db.ErrUnavailable)

// RemovedError is "denied" with the reason "removed": the call brings what a
// removal took out of this server.
type RemovedError struct {
	Removal  format.RowID
	Old, New format.GitID // a commit or tag that was replaced, and its present id
	Paths    [][]byte
}

func (e *RemovedError) Error() string {
	return fmt.Sprintf("%v: this content or name was removed from the server (removal %s)", access.ErrDenied, e.Removal)
}

func (e *RemovedError) Is(target error) bool { return target == access.ErrDenied }

// LimitError is "rate_limited" for a limit on a count of things.
type LimitError struct {
	Limit string
	Max   int64
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("%v: the limit %s is %d", access.ErrRateLimited, e.Limit, e.Max)
}

func (e *LimitError) Is(target error) bool { return target == access.ErrRateLimited }

// targeted gives the removal that has the object in its block list for this
// repository, open or, with done, also finished. A text has its new form after
// the switch and is not blocked then.
func targeted(ctx context.Context, q querier, pool, repo format.RowID, id []byte, kind, other string, done bool) (format.RowID, bool, error) {
	last := "running"
	if done {
		last = "done"
	}
	var removal []byte
	err := q.QueryRowContext(ctx, `SELECT t.removal_id FROM removal_targets t JOIN removals m ON m.removal_id=t.removal_id
		WHERE t.pool_id=$1 AND t.kind IN ($2,$3) AND t.target_id=$4 AND m.state IN ('blocked','running',$5)
		AND (m.repo_id IS NULL OR m.repo_id=$6)
		AND (t.kind NOT IN ('tail','tag') OR m.phase NOT IN ('open','purge')) LIMIT 1`, pool[:], kind, other, id, last, repo[:]).Scan(&removal)
	if errors.Is(err, sql.ErrNoRows) {
		return format.RowID{}, false, nil
	}
	if err != nil {
		return format.RowID{}, false, err
	}
	return format.RowID(removal), true, nil
}

// refuseRemoved is checks 2 of removal.md for a new changeset: no content and no
// path component that a removal keeps out. Deleting a file is always allowed.
// The check of the text for removed literals comes with removals in step 5.
func refuseRemoved(ctx context.Context, q querier, pool, repo format.RowID, changes []format.Change) error {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM removals WHERE pool_id=$1 AND state<>'cancelled' LIMIT 1`, pool[:]).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var refused *RemovedError
	for _, c := range changes {
		if c.Mode == format.ModeDeleted {
			continue
		}
		var removal format.RowID
		found := false
		if c.Mode != format.ModeSubmodule {
			if removal, found, err = targeted(ctx, q, pool, repo, c.Blob[:], "content", "lfs", true); err != nil {
				return err
			}
		}
		for part := range strings.SplitSeq(string(c.Path), "/") {
			if found {
				break
			}
			hash := sha256.Sum256([]byte(part))
			if removal, found, err = targeted(ctx, q, pool, repo, hash[:], "name", "name", true); err != nil {
				return err
			}
		}
		if found {
			if refused == nil {
				refused = &RemovedError{Removal: removal}
			}
			refused.Paths = append(refused.Paths, slices.Clone(c.Path))
		}
	}
	if refused != nil {
		return refused
	}
	return nil
}

// keptPrints gives what no new data of a repository may hold.
func keptPrints(ctx context.Context, q querier, pool, repo format.RowID) (needles, []format.RowID, error) {
	var out needles
	var from []format.RowID
	err := each(ctx, q, func(rows *sql.Rows) error {
		var removal, key, roll, sum []byte
		p := &Print{}
		err := rows.Scan(&removal, &key, &p.Len, &roll, &sum)
		if err == nil {
			p.Key, p.Roll, p.Mac = [32]byte(key), binary.BigEndian.Uint64(roll), [32]byte(sum)
			out, from = append(out, needle{print: p}), append(from, format.RowID(removal))
		}
		return err
	}, `SELECT removal_id, key, length, roll, mac FROM removal_prints WHERE pool_id=$1 AND (repo_id IS NULL OR repo_id=$2)`,
		pool[:], repo[:])
	return out, from, err
}

// refuseText is check 3 of removal.md for bytes that are at hand: a message, an
// author line or the names of paths.
func refuseText(ctx context.Context, q querier, pool, repo format.RowID, tail []byte, changes []format.Change) error {
	ns, from, err := keptPrints(ctx, q, pool, repo)
	if err != nil || len(ns) == 0 {
		return err
	}
	var refused *RemovedError
	m := ns.matcher()
	if i := m.find(tail); i >= 0 {
		refused = &RemovedError{Removal: from[i]}
	}
	for _, c := range changes {
		if c.Mode == format.ModeDeleted {
			continue
		}
		if i := m.find(c.Path); i >= 0 {
			if refused == nil {
				refused = &RemovedError{Removal: from[i]}
			}
			refused.Paths = append(refused.Paths, slices.Clone(c.Path))
		}
	}
	if refused != nil {
		return refused
	}
	return nil
}

// searched is what was looked for before the write transaction: with many
// fingerprints and long paths a search takes seconds.
type searched struct {
	prints  []format.RowID // the removals that had a fingerprint
	refused error          // what refuseText found
	running []byte         // the running removal whose request was searched
	held    bool           // and whether its texts are there
}

func printRemovals(ctx context.Context, q querier, pool, repo format.RowID) ([]format.RowID, error) {
	return rowIDs(ctx, q, `SELECT DISTINCT removal_id FROM removal_prints WHERE pool_id=$1
		AND (repo_id IS NULL OR repo_id=$2) ORDER BY removal_id`, pool[:], repo[:])
}

func searchText(ctx context.Context, q querier, pool, repo format.RowID, tail []byte, changes []format.Change) (x searched, err error) {
	if x.prints, err = printRemovals(ctx, q, pool, repo); err != nil {
		return x, err
	}
	if len(x.prints) > 0 {
		var removed *RemovedError
		if err = refuseText(ctx, q, pool, repo, tail, changes); errors.As(err, &removed) {
			x.refused = err
		} else if err != nil {
			return x, err
		}
	}
	// Also before the phase hold, which may begin before the transaction does.
	var id, stored []byte
	err = q.QueryRowContext(ctx, `SELECT removal_id, request FROM removals WHERE pool_id=$1 AND state='running'
		ORDER BY CASE WHEN phase='hold' THEN 0 ELSE 1 END, started_at, removal_id LIMIT 1`, pool[:]).Scan(&id, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return x, nil
	}
	if err != nil {
		return x, err
	}
	req, err := parseRequest(stored)
	if err != nil {
		return x, err
	}
	x.running, x.held = id, holdsText(req.needles(), tail, changes) || newVersion(req, changes)
	return x, nil
}

// newVersion says whether a change brings a version of a path of which the
// removal takes every version: the switch would have to wait for it.
func newVersion(req *request, changes []format.Change) bool {
	return slices.ContainsFunc(changes, func(c format.Change) bool {
		return c.Mode != format.ModeDeleted && c.Mode != format.ModeSubmodule && req.erasesPath(c.Path)
	})
}

// check is refuseText in the transaction. It searches again only if another
// removal has fingerprints now.
func (x *searched) check(ctx context.Context, tx *sql.Tx, pool, repo format.RowID, tail []byte, changes []format.Change) error {
	present, err := printRemovals(ctx, tx, pool, repo)
	if err != nil {
		return err
	}
	if !slices.Equal(present, x.prints) {
		return refuseText(ctx, tx, pool, repo, tail, changes)
	}
	return x.refused
}

// errRemovalBegan is for a content that was searched before a removal came and
// gets its row after that: the bytes are not at hand to search again.
var errRemovalBegan = fmt.Errorf("%w: a removal began while the content was stored; send it again", db.ErrUnavailable)

// searchedFor is what a content was searched for before it was stored.
type searchedFor struct {
	repo   format.RowID
	prints []format.RowID // the removals that had a fingerprint
}

// unsearched tells whether a removal got a fingerprint since c was searched.
func unsearched(ctx context.Context, q querier, c *Content) (bool, error) {
	if c.searched == nil {
		return false, nil
	}
	present, err := printRemovals(ctx, q, c.pool, c.searched.repo)
	return slices.ContainsFunc(present, func(id format.RowID) bool { return !slices.Contains(c.searched.prints, id) }), err
}

// refuseBytes is check 3 for a content that is being stored.
func (s *Store) refuseBytes(ctx context.Context, repo format.RowID, c *Content, f *os.File) error {
	// The list first: a removal that comes between the two is in it or refused.
	present, err := printRemovals(ctx, s.db.Read, c.pool, repo)
	if err != nil {
		return err
	}
	c.searched = &searchedFor{repo, present}
	ns, from, err := keptPrints(ctx, s.db.Read, c.pool, repo)
	if err != nil {
		return err
	}
	held, err := heldNeedles(ctx, s.db.Read, c.pool)
	if err != nil || len(ns)+len(held) == 0 {
		return err
	}
	r, err := decode(f, c.gzipped(), c.Size)
	if err != nil {
		return disk(err)
	}
	found, err := ns.inReader(r)
	if err == nil && found >= 0 {
		return &RemovedError{Removal: from[found]}
	}
	if err == nil && len(held) > 0 {
		if _, err = r.Seek(0, io.SeekStart); err == nil {
			found, err = held.inReader(r)
		}
		if err == nil && found >= 0 {
			return errHeld
		}
	}
	return disk(err)
}

// errHeld is for a content with a literal in the phase hold. It names neither
// the text nor the removal.
var errHeld = fmt.Errorf("%w: a removal is rewriting history: try again", db.ErrUnavailable)

// heldNeedles gives the literals of the removal that is in the phase hold, those
// without a print too: an upload alone would keep its switch away.
func heldNeedles(ctx context.Context, q querier, pool format.RowID) (needles, error) {
	var stored []byte
	err := q.QueryRowContext(ctx, `SELECT request FROM removals WHERE pool_id=$1 AND state='running' AND phase='hold'`,
		pool[:]).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	req, err := parseRequest(stored)
	if err != nil {
		return nil, err
	}
	return req.needles(), nil
}

// An account and its agents; an agent has none.
const openDraftsOf = `SELECT count(*) FROM drafts WHERE principal_id IN
  (SELECT principal_id FROM principals WHERE principal_id=$1 OR (owner_id=$1 AND kind='agent'))`

// The drafts of a shared identity that runs of one starter made.
const openDraftsOfRun = `SELECT count(*) FROM drafts d JOIN origins o
  ON o.pool_id=d.pool_id AND o.changeset_id=d.changeset_id AND o.repo_id=d.repo_id
  WHERE d.principal_id=$1 AND o.launched_by=$2`

// roomForDraft refuses a new draft above open_drafts. A call of an agent counts
// for the agent and for its owner.
func roomForDraft(ctx context.Context, tx *sql.Tx, c *access.Caller) error {
	check := func(account format.RowID, query string, args ...any) error {
		limit, err := access.Limit(ctx, tx, account, "open_drafts")
		if err != nil {
			return err
		}
		var open int64
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&open); err != nil {
			return err
		}
		if open >= limit {
			return &LimitError{Limit: "open_drafts", Max: limit}
		}
		return nil
	}
	if c.Launcher != (format.RowID{}) {
		return check(c.Principal, openDraftsOfRun, c.Principal[:], c.Launcher[:])
	}
	if err := check(c.Principal, openDraftsOf, c.Principal[:]); err != nil || c.For == c.Principal {
		return err
	}
	return check(c.For, openDraftsOf, c.For[:])
}
