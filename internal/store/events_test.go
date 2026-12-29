package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func seen(t testing.TB, s *Store, in EventsInput) (numbers []int64) {
	t.Helper()
	out, err := s.Events(ctx, ana, in)
	must(t, err)
	for _, e := range out.Events {
		numbers = append(numbers, e.EventNo)
	}
	return numbers
}

func TestEventsShown(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		b := commit(t, s, repo, "b", map[string]string{"f": "2"}, a)
		zero := format.ID{}
		git := func(id format.ID) *format.GitID {
			g := format.GitID(one[[]byte](t, s, `SELECT git_id FROM changesets WHERE changeset_id=$1`, id[:]))
			return &g
		}
		move := func(m Move) {
			t.Helper()
			_, err := s.MoveRefs(ctx, callOf(repo, m))
			must(t, err)
		}
		rule := func(check string) {
			t.Helper()
			_, err := s.RuleSet(ctx, ana, RuleSetInput{Repo: "ana/r", BranchRule: BranchRule{Ref: "refs/heads/other", Check: check}})
			must(t, err)
		}
		all := EventsInput{Repo: "ana/r"}
		after := func(n int64) EventsInput { return EventsInput{Repo: "ana/r", After: n} }

		rule("one") // nothing is hidden: shown at once
		move(to(main_, zero, a))
		rule("two") // waits behind the move
		move(to("refs/heads/gone", zero, a))
		move(to(main_, a, b))
		move(to("refs/heads/gone", a, zero))
		if got := seen(t, s, all); !slices.Equal(got, []int64{1}) {
			t.Errorf("before syncCopy: %v", got)
		}
		// The number was given, the event is hidden: nothing new, and no loss.
		if got := seen(t, s, after(3)); got != nil {
			t.Errorf("behind a hidden event: %v", got)
		}
		last, shown, hidden, err := s.Hidden(ctx, repo)
		must(t, err)
		// One entry for each ref, and none for one that came and went.
		if last != 6 || shown != 1 || len(hidden) != 1 || hidden[0].Ref != main_ || hidden[0].Old != nil || *hidden[0].New != *git(b) {
			t.Errorf("hidden: %d %d %+v", last, shown, hidden)
		}
		if err := s.ShowEvents(ctx, repo, 2, last); !errors.Is(err, db.ErrUnavailable) {
			t.Errorf("another home: %v", err)
		}
		// A syncCopy that read up to 3 shows nothing of the move after it.
		must(t, s.ShowEvents(ctx, repo, 1, 3))
		if got := seen(t, s, all); !slices.Equal(got, []int64{1, 2, 3}) {
			t.Errorf("up to 3: %v", got)
		}
		move(to("refs/heads/next", zero, a))
		_, _, hidden, err = s.Hidden(ctx, repo)
		must(t, err)
		// main moved, next came; gone is equal to what the copy has again.
		if len(hidden) != 2 || hidden[0].Ref != main_ || *hidden[0].Old != *git(a) || hidden[1].Ref != "refs/heads/next" {
			t.Errorf("hidden: %+v", hidden)
		}
		move(to("refs/heads/next", a, zero))
		must(t, s.ShowEvents(ctx, repo, 1, 8))
		_, _, hidden, err = s.Hidden(ctx, repo)
		must(t, err)
		if hidden != nil {
			t.Errorf("after all is shown: %+v", hidden)
		}
		noFaults(t, s)
	})
}

func TestEventsDeletionsFirst(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		moveAll(t, s, callOf(repo, to("refs/heads/feat", format.ID{}, a)))
		_, err := s.MoveRefs(ctx, callOf(repo, to("refs/heads/feat", a, format.ID{}), to("refs/heads/feat/x", format.ID{}, a)))
		must(t, err)
		_, _, hidden, err := s.Hidden(ctx, repo)
		must(t, err)
		if len(hidden) != 2 || hidden[0].Ref != "refs/heads/feat" || hidden[0].New != nil || hidden[1].New == nil {
			t.Errorf("hidden: %+v", hidden)
		}
		if behind, err := s.Behind(ctx, format.RowID{7}); err != nil || behind != nil {
			t.Errorf("Behind of another server: %v %v", behind, err)
		}
		exec(t, s, `UPDATE homes SET server_id=$1`, []byte{7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
		behind, err := s.Behind(ctx, format.RowID{7})
		must(t, err)
		epoch, err := s.Epoch(ctx, repo, format.RowID{7})
		must(t, err)
		if !slices.Equal(behind, []format.RowID{repo}) || epoch != 1 {
			t.Errorf("Behind: %v, epoch %d", behind, epoch)
		}
		if _, err := s.Epoch(ctx, repo, format.RowID{8}); !errors.Is(err, db.ErrUnavailable) {
			t.Errorf("Epoch of another server: %v", err)
		}
		tips, err := s.RefTips(ctx, repo)
		must(t, err)
		if len(tips) != 1 || tips["refs/heads/feat/x"] != *hidden[1].New {
			t.Errorf("tips: %v", tips)
		}
		noFaults(t, s)
	})
}

func TestEventsWait(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		b := commit(t, s, repo, "b", map[string]string{"f": "2"}, a)
		// The call has no token, so that a wake asks for none again.
		caller := *ana
		caller.TokenID = format.RowID{}
		type answer struct {
			out EventsOutput
			err error
		}
		wait := func(s *Store, ctx context.Context, after int64) chan answer {
			c := make(chan answer, 1)
			go func() {
				out, err := s.Events(ctx, &caller, EventsInput{Repo: "ana/r", After: after, WaitS: 25})
				c <- answer{out, err}
			}()
			return c
		}
		get := func(c chan answer) answer {
			t.Helper()
			select {
			case a := <-c:
				return a
			case <-time.After(10 * time.Second):
				t.Fatal("the call is still waiting")
				return answer{}
			}
		}
		idle := func(c chan answer) {
			t.Helper()
			select {
			case a := <-c:
				t.Fatalf("the call did not wait: %+v %v", a.out, a.err)
			case <-time.After(300 * time.Millisecond):
			}
		}

		// Woken by the server that shows the event.
		first := wait(s, ctx, 0)
		idle(first)
		out, err := s.MoveRefs(ctx, callOf(repo, to(main_, format.ID{}, a)))
		must(t, err)
		idle(first) // a hidden event is nothing new
		must(t, s.ShowEvents(ctx, repo, 1, out[0].EventNo))
		if got := get(first); got.err != nil || len(got.out.Events) != 1 {
			t.Errorf("after the move: %+v", got)
		}

		// On PostgreSQL another server shows it, and the poll finds it.
		if s.db.Postgres() {
			other := New(s.db, s.dir)
			second := wait(other, ctx, 1)
			idle(second)
			moveAll(t, s, callOf(repo, to(main_, a, b)))
			if got := get(second); got.err != nil || len(got.out.Events) != 1 {
				t.Errorf("the poll: %+v", got)
			}
		}

		last := int64(one[int](t, s, `SELECT event_no FROM repos WHERE repo_id=$1`, repo[:]))
		gone, cancel := context.WithCancel(ctx)
		cancelled := wait(s, gone, last)
		idle(cancelled)
		cancel()
		if got := get(cancelled); !errors.Is(got.err, context.Canceled) {
			t.Errorf("the connection ended: %v", got.err)
		}
		stopped := wait(s, ctx, last)
		idle(stopped)
		s.StopEvents()
		s.StopEvents()
		if got := get(stopped); got.err != nil || len(got.out.Events) != 0 || got.out.Repos[0].After != last {
			t.Errorf("a server that stops: %+v", got)
		}
		noFaults(t, s)
	})
}

func TestEventsRefusedAndExpired(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		newRepo(t, s, "quiet")
		bob := person(t, s, 3, "bob", repo)
		for _, check := range []string{"a", "b", "c", "d", "e"} {
			_, err := s.RuleSet(ctx, ana, RuleSetInput{Repo: "ana/r", BranchRule: BranchRule{Ref: main_, Check: check}})
			must(t, err)
		}
		for _, in := range []EventsInput{
			{}, {Repo: "ana/r", Repos: []EventsAfter{{Repo: "ana/r"}}}, {Repos: make([]EventsAfter, 101)},
			{Repo: "ana/r", Limit: 1001}, {Repo: "ana/r", WaitS: 26}, {Repo: "ana/r", After: -1},
			{After: 1, Repos: []EventsAfter{{Repo: "ana/r"}}},
		} {
			if _, err := s.Events(ctx, ana, in); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("%+v: %v", in, err)
			}
		}
		for _, c := range []*access.Caller{bob, {Anonymous: true}} {
			if _, err := s.Events(ctx, c, EventsInput{Repo: "ana/r"}); !errors.Is(err, access.ErrNotFound) {
				t.Errorf("without read: %v", err)
			}
		}
		if _, err := s.Events(ctx, nil, EventsInput{Repo: "ana/r"}); !errors.Is(err, access.ErrDenied) {
			t.Errorf("no caller: %v", err)
		}

		// The limit is shared among the repositories.
		out, err := s.Events(ctx, ana, EventsInput{Limit: 4, Repos: []EventsAfter{{Repo: "ana/r"}, {Repo: "ana/quiet"}}})
		must(t, err)
		if len(out.Events) != 2 || !out.More || out.Repos[0].After != 2 || out.Repos[1].After != 0 {
			t.Errorf("shared limit: %+v", out)
		}

		old := now() - (91 * 24 * time.Hour).Microseconds()
		exec(t, s, `UPDATE events SET created_at=$1 WHERE event_no<>3`, old)
		must(t, s.ExpireEvents(ctx))
		// Numbers go from the start, so that what stays has no gap.
		if n := one[int](t, s, `SELECT min(event_no) FROM events`); n != 5 {
			t.Errorf("the first one left is %d", n)
		}
		// All are old: the last one stays.
		exec(t, s, `UPDATE events SET created_at=$1`, old)
		must(t, s.ExpireEvents(ctx))
		noFaults(t, s)
		if got := seen(t, s, EventsInput{Repo: "ana/r", After: 4}); !slices.Equal(got, []int64{5}) {
			t.Errorf("after 4: %v", got)
		}
		_, err = s.Events(ctx, ana, EventsInput{Repo: "ana/r", After: 1})
		var why *MoveError
		if !errors.As(err, &why) || !errors.Is(err, format.ErrInvalid) || why.Details["reason"] != "position_lost" {
			t.Errorf("a lost position: %v", err)
		}
		// A position ahead of the log is lost too.
		if _, err := s.Events(ctx, ana, EventsInput{Repo: "ana/r", After: 9}); !errors.Is(err, format.ErrInvalid) {
			t.Errorf("ahead: %v", err)
		}
		out, err = s.Events(ctx, ana, EventsInput{Repos: []EventsAfter{{Repo: "ana/r", After: 1}, {Repo: "ana/quiet"}}})
		must(t, err)
		if e := out.Repos[0].Error; e == nil || e.Code != "invalid" || e.Retry || out.Repos[1].Error != nil {
			t.Errorf("several: %+v", out.Repos)
		}
	})
}
