package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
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
// repository, open or, with done, also finished.
func targeted(ctx context.Context, q querier, pool, repo format.RowID, id []byte, kind, other string, done bool) (format.RowID, bool, error) {
	last := "running"
	if done {
		last = "done"
	}
	var removal []byte
	err := q.QueryRowContext(ctx, `SELECT t.removal_id FROM removal_targets t JOIN removals m ON m.removal_id=t.removal_id
		WHERE t.pool_id=$1 AND t.kind IN ($2,$3) AND t.target_id=$4 AND m.state IN ('blocked','running',$5)
		AND (m.repo_id IS NULL OR m.repo_id=$6) LIMIT 1`, pool[:], kind, other, id, last, repo[:]).Scan(&removal)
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
	for i := range ns {
		if ns[i].find(tail) >= 0 {
			refused = &RemovedError{Removal: from[i]}
		}
		for _, c := range changes {
			if c.Mode != format.ModeDeleted && ns[i].find(c.Path) >= 0 {
				if refused == nil {
					refused = &RemovedError{Removal: from[i]}
				}
				refused.Paths = append(refused.Paths, slices.Clone(c.Path))
			}
		}
	}
	if refused != nil {
		return refused
	}
	return nil
}

// refuseBytes is check 3 for a content that is being stored.
func (s *Store) refuseBytes(ctx context.Context, repo format.RowID, c *Content) error {
	ns, from, err := keptPrints(ctx, s.db.Read, c.pool, repo)
	if err != nil || len(ns) == 0 {
		return err
	}
	for i := range ns {
		found, err := s.searchFile(c, ns[i:i+1])
		if err != nil {
			return err
		}
		if found {
			return &RemovedError{Removal: from[i]}
		}
	}
	return nil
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
