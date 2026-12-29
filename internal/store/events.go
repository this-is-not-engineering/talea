package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The log of events (events.md).

const (
	maxWaitS    = 25
	maxWatched  = 100 // repositories of one call
	eventsPoll  = 500 * time.Millisecond
	eventsKept  = 90 * 24 * time.Hour
	lostDetails = "position_lost"
)

// AppendEvent is appendEvent: the only code that raises event_no. The caller
// holds the lock on the repository row. moveNo is set for a move, which stays
// hidden until the git copy has it; any other event is shown at once unless it
// waits behind a move. After the commit of such an event the caller calls Wake.
func (s *Store) AppendEvent(ctx context.Context, tx *sql.Tx, repo format.RowID, kind string, moveNo *int64, principal *format.RowID, data any) (int64, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return 0, err
	}
	var no int64
	if err := tx.QueryRowContext(ctx, `UPDATE repos SET event_no = event_no + 1,
		  event_shown = CASE WHEN CAST($1 AS BIGINT) IS NULL AND event_shown = event_no THEN event_no + 1 ELSE event_shown END
		WHERE repo_id = $2 RETURNING event_no`, moveNo, repo[:]).Scan(&no); err != nil {
		return 0, err
	}
	var by any
	if principal != nil {
		by = principal[:]
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO events (repo_id, event_no, kind, move_no, principal_id, data, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`, repo[:], no, kind, moveNo, by, string(b), now())
	return no, err
}

// hub holds the calls that wait for events.
type hub struct {
	mu      sync.Mutex
	waiting map[format.RowID]map[chan struct{}]bool
	stopped chan struct{} // closed: the server stops
	stop    sync.Once
	polling bool
}

func (h *hub) done() chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped == nil {
		h.stopped = make(chan struct{})
	}
	return h.stopped
}

// Wake tells the calls that wait for events of this repository to look again.
func (s *Store) Wake(repo format.RowID) {
	s.events.mu.Lock()
	defer s.events.mu.Unlock()
	for c := range s.events.waiting[repo] {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// StopEvents answers all waiting calls of Events at once, for a server that
// stops.
func (s *Store) StopEvents() {
	done := s.events.done()
	s.events.stop.Do(func() { close(done) })
}

func (s *Store) watch(repos []format.RowID) (wake chan struct{}, forget func()) {
	h := &s.events
	wake = make(chan struct{}, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waiting == nil {
		h.waiting = map[format.RowID]map[chan struct{}]bool{}
	}
	for _, r := range repos {
		if h.waiting[r] == nil {
			h.waiting[r] = map[chan struct{}]bool{}
		}
		h.waiting[r][wake] = true
	}
	// Another server cannot wake this one: PostgreSQL is asked.
	if s.db.Postgres() && !h.polling {
		h.polling = true
		go s.poll()
	}
	return wake, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, r := range repos {
			delete(h.waiting[r], wake)
			if len(h.waiting[r]) == 0 {
				delete(h.waiting, r)
			}
		}
	}
}

// poll looks for new events while somebody waits.
func (s *Store) poll() {
	h := &s.events
	seen := map[format.RowID][2]int64{}
	tick := time.NewTicker(eventsPoll)
	defer tick.Stop()
	for range tick.C {
		h.mu.Lock()
		var args []any
		var marks []string
		for r := range h.waiting {
			args = append(args, append([]byte(nil), r[:]...))
			marks = append(marks, fmt.Sprintf("$%d", len(args)))
		}
		if len(args) == 0 {
			h.polling = false
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
			var id []byte
			var n [2]int64
			if err := rows.Scan(&id, &n[0], &n[1]); err != nil {
				return err
			}
			// A repository that is seen for the first time is woken too: it may
			// have changed since its caller looked.
			if old, ok := seen[format.RowID(id)]; !ok || old != n {
				seen[format.RowID(id)] = n
				s.Wake(format.RowID(id))
			}
			return nil
		}, `SELECT repo_id, event_no, event_shown FROM repos WHERE repo_id IN (`+strings.Join(marks, ",")+`)`, args...)
		cancel()
		if err != nil {
			slog.Error("cannot look for new events", "error", err)
		}
	}
}

// EventsInput is the input of events: Repo and After, or Repos.
type EventsInput struct {
	Repo  string        `json:"repo,omitempty"`
	After int64         `json:"after,omitempty"`
	Repos []EventsAfter `json:"repos,omitempty"`
	Limit int           `json:"limit,omitempty"`  // default 100, at most 1,000
	WaitS int           `json:"wait_s,omitempty"` // at most 25
}

// EventsAfter is a position in the log of one repository.
type EventsAfter struct {
	Repo  string       `json:"repo"`
	After int64        `json:"after"`
	Error *EventsError `json:"error,omitempty"` // in an answer only
}

// EventsError is why one repository of several gives no events.
type EventsError struct {
	Code    string         `json:"code"`
	Retry   bool           `json:"retry"`
	Details map[string]any `json:"details,omitempty"`
}

// Event is one entry of the log.
type Event struct {
	RepoID  format.RowID    `json:"repo_id"`
	Repo    string          `json:"repo"`
	EventNo int64           `json:"event_no"`
	Kind    string          `json:"kind"`
	At      int64           `json:"at"`
	By      *EventBy        `json:"by"` // nil: the server did it by itself
	Data    json.RawMessage `json:"data"`
}

// EventBy is who did what an event tells.
type EventBy struct {
	ID   format.RowID `json:"id"`
	Name string       `json:"name"`
}

// EventsOutput is the output of events.
type EventsOutput struct {
	Events []Event       `json:"events"`
	Repos  []EventsAfter `json:"repos"`
	More   bool          `json:"more"`
}

type watched struct {
	id    format.RowID // zero: the name leads nowhere
	name  string
	after int64
}

// Events is the operation events. It holds no database connection while it
// waits.
func (s *Store) Events(ctx context.Context, c *access.Caller, in EventsInput) (EventsOutput, error) {
	out := EventsOutput{Events: []Event{}, Repos: []EventsAfter{}}
	single := in.Repo != ""
	asked := in.Repos
	if single {
		asked = []EventsAfter{{Repo: in.Repo, After: in.After}}
	}
	switch {
	case c == nil:
		return out, fmt.Errorf("%w: sign in first", access.ErrDenied)
	case single == (len(in.Repos) > 0) || len(asked) > maxWatched:
		return out, fmt.Errorf("%w: give repo, or repos with 1 to %d entries", format.ErrInvalid, maxWatched)
	case in.Limit < 0 || in.Limit > 1000 || in.WaitS < 0 || in.WaitS > maxWaitS:
		return out, fmt.Errorf("%w: limit is 1 to 1000 and wait_s 0 to %d", format.ErrInvalid, maxWaitS)
	case in.Limit == 0:
		in.Limit = 100
	}
	repos := make([]watched, len(asked))
	var ids []format.RowID
	if err := s.view(ctx, func(tx *sql.Tx) error {
		ids = nil
		for i, a := range asked {
			if a.After < 0 || (!single && in.After != 0) {
				return fmt.Errorf("%w: after is 0 or more, and with repos it is given for each one", format.ErrInvalid)
			}
			repos[i] = watched{name: a.Repo, after: a.After}
			r, err := findRepo(ctx, tx, a.Repo)
			if errors.Is(err, access.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			repos[i].id = r.Access.ID
			ids = append(ids, r.Access.ID)
		}
		return nil
	}); err != nil {
		return out, err
	}
	done := s.events.done()
	wake, forget := s.watch(ids) // before the first read
	defer forget()
	end := time.NewTimer(time.Duration(in.WaitS) * time.Second)
	defer end.Stop()
	timeUp := in.WaitS == 0
	for woken := false; ; woken = true {
		// A token that was revoked during the wait sees nothing more.
		if woken && c.TokenID != (format.RowID{}) {
			if err := s.view(ctx, func(tx *sql.Tx) (err error) {
				c, err = access.Resolve(ctx, tx, access.Credential{TokenID: c.TokenID}, c.Via)
				return err
			}); err != nil {
				return out, err
			}
		}
		failed, err := s.readEvents(ctx, c, repos, in.Limit, &out)
		if err != nil {
			return out, err
		}
		if single && failed != nil {
			return out, failed
		}
		if len(out.Events) > 0 || failed != nil || timeUp {
			return out, nil
		}
		select {
		case <-wake:
		case <-end.C:
			timeUp = true
		case <-done:
			return out, nil
		case <-ctx.Done():
			return out, ctx.Err()
		}
	}
}

// readEvents is steps 3 to 6 for every repository. failed is the error of one
// of them.
func (s *Store) readEvents(ctx context.Context, c *access.Caller, repos []watched, limit int, out *EventsOutput) (failed, err error) {
	share := max(1, limit/len(repos))
	err = s.view(ctx, func(tx *sql.Tx) error {
		failed = nil
		out.Events, out.Repos, out.More = []Event{}, []EventsAfter{}, false
		for _, w := range repos {
			position := EventsAfter{Repo: w.name, After: w.after}
			events, more, err := eventsOf(ctx, tx, c, w, share)
			var refused *MoveError
			switch {
			case errors.As(err, &refused):
				position.Error, failed = &EventsError{Code: refused.Code.Error(), Details: refused.Details}, err
			case errors.Is(err, access.ErrNotFound):
				position.Error, failed = &EventsError{Code: access.ErrNotFound.Error()}, err
			case err != nil:
				return err
			}
			if n := len(events); n > 0 {
				position.After = events[n-1].EventNo
			}
			out.Events, out.Repos, out.More = append(out.Events, events...), append(out.Repos, position), out.More || more
		}
		return nil
	})
	return failed, err
}

func eventsOf(ctx context.Context, tx *sql.Tx, c *access.Caller, w watched, limit int) (events []Event, more bool, err error) {
	if w.id == (format.RowID{}) {
		return nil, false, noRepo()
	}
	r, err := findRepo(ctx, tx, w.id.String())
	if err != nil {
		return nil, false, err
	}
	// A deleted repository still gives its events, so that readers see the last.
	if r.Mode == "purging" {
		return nil, false, noRepo()
	}
	if err := access.Require(ctx, tx, c, access.Ask{Right: "read"}, &r.Access, r.Name); err != nil {
		return nil, false, err
	}
	var last, shown int64
	if err := tx.QueryRowContext(ctx, `SELECT event_no, event_shown FROM repos WHERE repo_id=$1`, w.id[:]).Scan(&last, &shown); err != nil {
		return nil, false, err
	}
	// The number was given, but the event may still be hidden: no loss.
	if shown <= w.after && w.after <= last {
		return nil, false, nil
	}
	next := w.after
	err = each(ctx, tx, func(rows *sql.Rows) error {
		e := Event{RepoID: w.id, Repo: r.Name}
		var by []byte
		var name sql.NullString
		var data string
		if err := rows.Scan(&e.EventNo, &e.Kind, &e.At, &by, &name, &data); err != nil {
			return err
		}
		if e.EventNo != next+1 { // never pass over a number that is gone
			return nil
		}
		next = e.EventNo
		if by != nil {
			e.By = &EventBy{ID: format.RowID(by), Name: name.String}
		}
		e.Data = json.RawMessage(data)
		events = append(events, e)
		return nil
	}, `SELECT e.event_no, e.kind, e.created_at, e.principal_id, p.name, e.data FROM events e
		LEFT JOIN principals p ON p.principal_id=e.principal_id
		WHERE e.repo_id=$1 AND e.event_no>$2 AND e.event_no<=$3 ORDER BY e.event_no LIMIT $4`, w.id[:], w.after, shown, limit)
	if err != nil {
		return nil, false, err
	}
	if len(events) == 0 {
		return nil, false, noMove(format.ErrInvalid, map[string]any{"reason": lostDetails}, "the events after %d are gone", w.after)
	}
	return events, next < shown, nil
}

// HiddenMove is what the git copy lacks of one ref. nil: the ref is absent.
type HiddenMove struct {
	Ref      string
	Old, New *format.GitID
}

// Hidden is steps 2 and 3 of syncCopy: the numbers of a repository, and for
// each ref of its hidden events the value before the first and after the last.
// The deletions come first.
func (s *Store) Hidden(ctx context.Context, repo format.RowID) (last, shown int64, moves []HiddenMove, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		moves = nil
		if err := tx.QueryRowContext(ctx, `SELECT event_no, event_shown FROM repos WHERE repo_id=$1`, repo[:]).Scan(&last, &shown); err != nil {
			return err
		}
		at := map[string]int{}
		var all []HiddenMove
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var data string
			var e refEvent
			if err := rows.Scan(&data); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(data), &e); err != nil {
				return err
			}
			i, ok := at[e.Ref]
			if !ok {
				i = len(all)
				at[e.Ref] = i
				all = append(all, HiddenMove{Ref: e.Ref})
				if e.Old != nil {
					all[i].Old = e.Old.GitID
				}
			}
			all[i].New = nil
			if e.New != nil {
				all[i].New = e.New.GitID
			}
			return nil
		}, `SELECT data FROM events WHERE repo_id=$1 AND event_no>$2 AND event_no<=$3 AND move_no IS NOT NULL ORDER BY event_no`,
			repo[:], shown, last); err != nil {
			return err
		}
		// git refuses a deletion of what is absent, and feat/x cannot come
		// before feat is gone.
		for _, deletion := range []bool{true, false} {
			for _, m := range all {
				same := m.Old == nil && m.New == nil || m.Old != nil && m.New != nil && *m.Old == *m.New
				if !same && (m.New == nil) == deletion {
					moves = append(moves, m)
				}
			}
		}
		return nil
	})
	return last, shown, moves, err
}

// ShowEvents is steps 5 and 6 of syncCopy: the git copy has all moves up to
// last. epoch is that of the home.
func (s *Store) ShowEvents(ctx context.Context, repo format.RowID, epoch, last int64) error {
	err := s.update(ctx, func(tx *sql.Tx) error {
		lock := `SELECT h.epoch FROM repos r JOIN homes h ON h.repo_id=r.repo_id WHERE r.repo_id=$1`
		// A statement of its own: else the update can show a move that came
		// while it waited for the lock (events.md).
		if s.db.Postgres() {
			lock += ` FOR NO KEY UPDATE`
		}
		var has int64
		if err := tx.QueryRowContext(ctx, lock, repo[:]).Scan(&has); err != nil {
			return err
		}
		if has != epoch {
			return fmt.Errorf("%w: this server is not the home of the repository", db.ErrUnavailable)
		}
		n, err := affected(ctx, tx, `UPDATE repos SET event_shown = COALESCE(
			  (SELECT MIN(event_no) - 1 FROM events WHERE repo_id = $1 AND event_no > $2 AND move_no IS NOT NULL), event_no)
			WHERE repo_id = $1 AND event_shown < $2`, repo[:], last)
		if err != nil || n == 0 {
			return err
		}
		// A mirror sends what the copy has now (events.md, "Phase B: one run").
		var mirrors int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM follows
			WHERE repo_id=$1 AND direction='out' AND state IN ('running','failing')`, repo[:]).Scan(&mirrors); err != nil || mirrors == 0 {
			return err
		}
		return s.due(ctx, tx, MirrorJobKey(repo), "mirror", repo, 0)
	})
	if err != nil {
		return err
	}
	fault.Point("move.shown")
	s.Wake(repo)
	return nil
}

// ExpireEvents is the job events_expire: it deletes the events that are older
// than 90 days and shown, by their number, so that what stays has no gap. The
// last one of a repository stays: the row rule event_last asks for it.
func (s *Store) ExpireEvents(ctx context.Context) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		upTo := map[format.RowID]int64{}
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var repo []byte
			var no int64
			err := rows.Scan(&repo, &no)
			if err == nil {
				upTo[format.RowID(repo)] = no
			}
			return err
		}, `SELECT e.repo_id, max(e.event_no) FROM events e JOIN repos r ON r.repo_id=e.repo_id
			WHERE e.created_at<$1 AND e.event_no<=r.event_shown AND e.event_no<r.event_no GROUP BY e.repo_id`, t-eventsKept.Microseconds()); err != nil {
			return err
		}
		for repo, no := range upTo {
			if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE repo_id=$1 AND event_no<=$2`, repo[:], no); err != nil {
				return err
			}
		}
		return nil
	})
}
