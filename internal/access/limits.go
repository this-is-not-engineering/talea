package access

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// NoLimit is the number where an account has none.
const NoLimit = -1

// The built-in numbers: a person or a service, an agent, a call without a token.
// They are guesses to be replaced by measurements.
var limits = map[string][3]int64{
	"calls_per_minute":     {600, 300, 60},
	"calls_at_once":        {20, 10, 4},
	"git_at_once":          {10, 4, 2},
	"upload_bytes_per_day": {10 << 30, 2 << 30, 0},
	"unknown_ids_per_day":  {1000, 1000, 1000},
	"open_drafts":          {2000, 500, 0},
	"open_checks":          {100, 20, 0},
	"owned_repos":          {100, NoLimit, 0}, // an organisation has none
}

// Limit is the number of an account for one of the limits. The zero account is
// a caller without a token.
func Limit(ctx context.Context, tx *sql.Tx, account format.RowID, name string) (int64, error) {
	numbers, ok := limits[name]
	if !ok {
		return 0, invalid("there is no limit %q", name)
	}
	if account == none {
		return numbers[2], nil
	}
	var value int64
	err := tx.QueryRowContext(ctx, `SELECT value FROM limits WHERE principal_id = $1 AND name = $2`, account[:], name).Scan(&value)
	if !errors.Is(err, sql.ErrNoRows) {
		return value, err
	}
	a, err := accountByID(ctx, tx, account)
	switch {
	case err != nil:
		return 0, err
	case a.kind == "agent":
		return numbers[1], nil
	case a.kind == "group" && name == "owned_repos":
		return NoLimit, nil
	}
	return numbers[0], nil
}

// LimitSetInput is the input of limit_set. A nil value removes the row.
type LimitSetInput struct {
	Principal string `json:"principal"`
	Name      string `json:"name"`
	Value     *int64 `json:"value,omitempty"`
}

// LimitSet is the operation limit_set.
func LimitSet(ctx context.Context, tx *sql.Tx, c *Caller, in LimitSetInput) error {
	if err := notInRun(c); err != nil {
		return err
	}
	if _, ok := limits[in.Name]; !ok {
		return invalid("there is no limit %q", in.Name)
	}
	if in.Value != nil && *in.Value < 0 {
		return invalid("a limit is 0 or more")
	}
	if err := require(ctx, tx, c, "principal_admin", serverPlaces(), "the server"); err != nil {
		return err
	}
	a, err := accountByName(ctx, tx, in.Principal)
	if err != nil {
		return err
	}
	if in.Value == nil {
		err = exec(ctx, tx, `DELETE FROM limits WHERE principal_id = $1 AND name = $2`, a.id[:], in.Name)
	} else {
		err = exec(ctx, tx, `INSERT INTO limits (principal_id, name, value) VALUES ($1, $2, $3)
			ON CONFLICT (principal_id, name) DO UPDATE SET value = excluded.value`, a.id[:], in.Name, *in.Value)
	}
	if err != nil {
		return err
	}
	return Record(ctx, tx, c, none, "limit_set", in)
}

// Budget is one thing that a call counts against, with its number.
type Budget struct {
	Key string
	Max int64
}

// Budgets gives what a call counts against, for one of the first five limits:
// the account, for an agent also its owner, for a run also its starter. A call
// without a token counts for its address, an IPv6 one by its /64.
func Budgets(ctx context.Context, tx *sql.Tx, c *Caller, name string, addr netip.Addr) ([]Budget, error) {
	if c == nil || c.Anonymous {
		n, err := Limit(ctx, tx, none, name)
		if addr = addr.Unmap(); addr.Is6() {
			p, _ := addr.Prefix(64)
			addr = p.Addr()
		}
		return []Budget{{"addr:" + addr.String(), n}}, err
	}
	ids := []format.RowID{c.Principal, c.For}
	if c.Launcher != none {
		starter, err := accountByID(ctx, tx, c.Launcher)
		if err != nil {
			return nil, err
		}
		ids = append(ids, starter.id, starter.actsFor())
	}
	var out []Budget
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			continue
		}
		n, err := Limit(ctx, tx, id, name)
		if err != nil {
			return nil, err
		}
		out = append(out, Budget{id.String(), n})
	}
	return out, nil
}

// maxEntries bounds the memory of a Limiter; the oldest entry goes first.
const maxEntries = 100_000

// Limiter holds the first five limits in memory. A restart forgets them, which
// is enough to stop a loop.
type Limiter struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	used    *list.List // of *entry, last used first
}

type entry struct {
	key  string
	left float64 // of a rate
	at   time.Time
	held int64 // of a limit at once
}

// NewLimiter is an empty Limiter.
func NewLimiter() *Limiter {
	return &Limiter{entries: map[string]*list.Element{}, used: list.New()}
}

func (l *Limiter) entry(key string, max int64) *entry {
	if e, ok := l.entries[key]; ok {
		l.used.MoveToFront(e)
		return e.Value.(*entry)
	}
	if l.used.Len() == maxEntries {
		delete(l.entries, l.used.Remove(l.used.Back()).(*entry).key)
	}
	e := &entry{key: key, left: float64(max), at: time.Now()}
	l.entries[key] = l.used.PushFront(e)
	return e
}

// Take spends n of a limit per minute or per day from every budget, or from
// none. If it cannot, wait is the time for Retry-After.
func (l *Limiter) Take(name string, budgets []Budget, n int64) (wait time.Duration, ok bool) {
	period := 24 * time.Hour
	if strings.HasSuffix(name, "_per_minute") {
		period = time.Minute
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	found := make([]*entry, len(budgets))
	for i, b := range budgets {
		e := l.entry(name+" "+b.Key, b.Max)
		now := time.Now()
		e.left = min(float64(b.Max), e.left+float64(now.Sub(e.at))/float64(period)*float64(b.Max))
		e.at, found[i] = now, e
		switch {
		case e.left >= float64(n):
		case n > b.Max: // never fits; say the longest wait
			wait = period
		default:
			wait = max(wait, time.Duration((float64(n)-e.left)/float64(b.Max)*float64(period)))
		}
	}
	if wait > 0 {
		return wait, false
	}
	for _, e := range found {
		e.left -= float64(n)
	}
	return 0, true
}

// Hold counts one call at once against every budget, or against none. release
// ends it.
func (l *Limiter) Hold(name string, budgets []Budget) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	found := make([]*entry, len(budgets))
	for i, b := range budgets {
		found[i] = l.entry(name+" "+b.Key, b.Max)
		if found[i].held >= b.Max {
			return nil, false
		}
	}
	for _, e := range found {
		e.held++
	}
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, e := range found {
			e.held--
		}
	}), true
}
