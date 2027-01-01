package merge

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// land: docs/design/merging.md, "How land works". Step 2 builds rebase and
// exact.

// Exact lands source itself, or nothing.
const Exact How = "exact"

const (
	maxKey      = 255
	landRepeats = 3 // when the branch moved under the call
)

// Variables only for the tests.
var (
	lockWait  = 10 * time.Second
	eventWait = 2 * time.Second // for the git copy to show the move
)

// ErrBehind is "behind": the branch is not on the chain below source.
var ErrBehind = errors.New("behind")

// GitCopy is what land needs of the git copies of this server;
// *gitcopy.Copies is one.
type GitCopy interface {
	// Bring writes into the copy the git objects of ids and of their ancestors.
	// A copy that is absent or closed is no error: nothing is written. If Bring
	// took the maintenance lock (merging.md, "How land works", step 7), release
	// gives it back, else it is nil. held says that the caller has it already.
	Bring(ctx context.Context, repo format.RowID, held bool, ids ...format.ID) (release func(), err error)
	// Sync is syncCopy(repo, eventNo) of events.md. When ctx ends first it goes
	// on, and returns an error: the copy does not show the move yet.
	Sync(ctx context.Context, repo format.RowID, eventNo int64) error
}

// AtHome tells the merger which server it runs in, and gives it the git copies
// of that server. land needs the first.
func (m *Merger) AtHome(server format.RowID, copies GitCopy) { m.server, m.copies = server, copies }

// Land is the input of land.
type Land struct {
	Repo       string `json:"repo"`
	Ref        string `json:"ref"`
	Source     string `json:"source" jsonschema:"changeset id"`
	SourceRepo string `json:"source_repo,omitempty" jsonschema:"the fork that holds source"`
	How        string `json:"how,omitempty" jsonschema:"rebase (default), merge, squash or exact"`
	Message    string `json:"message,omitempty"`
	DryRun     bool   `json:"dry_run,omitempty"`
	RequestKey string `json:"request_key,omitempty"`
}

// LandedPair is one entry of mapping. A zero To is left out: a dry run does not
// know it.
type LandedPair struct {
	From format.ID `json:"from"`
	To   format.ID `json:"to,omitzero"`
}

// LandOutput is the answer of land. In a dry run MoveNo and EventNo are 0, and
// an id that does not exist yet is zero and left out.
type LandOutput struct {
	Ref         string       `json:"ref"`
	Old         *format.ID   `json:"old"`
	New         format.ID    `json:"new,omitzero"`
	NewGitID    format.GitID `json:"new_git_id,omitzero"`
	MoveNo      int64        `json:"move_no"`
	EventNo     int64        `json:"event_no"`
	Mapping     []LandedPair `json:"mapping"`
	MergedFiles []MergedFile `json:"merged_files"`
	Already     bool         `json:"already"`
	CopyBehind  bool         `json:"copy_behind,omitempty"`

	dryRun   bool
	keeps    bool // of an already: New contains source, so no id of it changed
	cleanups []func()
}

// Keeps tells whether source landed before as it is, or merged.
func (o LandOutput) Keeps() bool { return o.keeps }

// SetDryRun marks the answer of a dry run that another server made, for Text.
func (o *LandOutput) SetDryRun() { o.dryRun = true }

// Cleanup deletes the files that no row needs. Call it after the answer is sent.
func (o LandOutput) Cleanup() {
	for _, f := range o.cleanups {
		f()
	}
}

// Text is the answer for an agent.
func (o LandOutput) Text() string {
	var b strings.Builder
	name := strings.TrimPrefix(o.Ref, "refs/heads/")
	to := "new changesets"
	if o.New != (format.ID{}) {
		to = o.New.String()
	}
	switch {
	case o.Already:
		fmt.Fprintf(&b, "== already on %s as %s; nothing moved\n", name, to)
	case o.dryRun:
		fmt.Fprintf(&b, "== dry run: land would move %s to %s; nothing was written\n", name, to)
	default:
		fmt.Fprintf(&b, "== landed: %s is now %s, git %s\n", name, to, o.NewGitID)
	}
	for i, p := range o.Mapping {
		if i == maxShown {
			fmt.Fprintf(&b, "== and %d more\n", len(o.Mapping)-i)
			break
		}
		if p.To != (format.ID{}) && p.To != p.From {
			fmt.Fprintf(&b, "== %s is now %s\n", p.From, p.To)
		}
	}
	if len(o.MergedFiles) > 0 {
		var paths []string
		for _, f := range o.MergedFiles {
			paths = append(paths, string(f.Path))
		}
		fmt.Fprintf(&b, "== contents merged by the server: %s\n", shown(paths))
	}
	if o.CopyBehind {
		b.WriteString("== the git copy is behind: a fetch may not see this yet\n")
	}
	return b.String()
}

// lander is one call of land.
type lander struct {
	m      *Merger
	c      *access.Caller
	in     Land // Ref is the full name
	how    How
	repo   *store.Repo
	from   *store.Repo // where source is read; repo, unless source_repo names another
	source *store.Readable
	o      Options
	left   time.Duration // of combineTime, for all plans together
	out    LandOutput
	held   []func() // releases of the maintenance lock, until the call ends
}

// prepare is what land does before it writes anything: it checks the input, the
// right and the mode, and finds what the input names.
func (m *Merger) prepare(ctx context.Context, c *access.Caller, in Land) (*lander, error) {
	how := How(cmp.Or(in.How, string(Rebase)))
	if in.Ref != "" && !strings.HasPrefix(in.Ref, "refs/") {
		in.Ref = "refs/heads/" + in.Ref
	}
	switch {
	case in.Ref == "":
		return nil, badField("ref", "required", "ref is required")
	case !strings.HasPrefix(in.Ref, "refs/heads/") || format.CheckRefName(in.Ref) != nil:
		return nil, badField("ref", "ref", "ref is the name of a branch")
	case in.Source == "":
		return nil, badField("source", "required", "source is required")
	case how != Rebase && how != Merge && how != Squash && how != Exact:
		return nil, badField("how", "how", "how is rebase, merge, squash or exact; for pick and revert, make a draft with changeset_combine")
	case in.Message != "" && (how == Rebase || how == Exact):
		return nil, badField("message", "message", "rebase and exact keep the message of each changeset")
	case in.Message == "" && how == Squash:
		return nil, badField("message", "required", "a squash needs a message")
	case in.Message != "" && format.CheckMessage(in.Message) != nil:
		return nil, badField("message", "message", "a message is at most 64 KiB of UTF-8 without NUL")
	case len(in.RequestKey) > maxKey || !utf8.ValidString(in.RequestKey) || strings.ContainsRune(in.RequestKey, 0):
		return nil, badField("request_key", "request_key", "request_key is at most 255 bytes of text")
	}
	l := &lander{m: m, c: c, in: in, how: how, left: combineTime,
		o: Options{Caller: c, Key: m.key, Into: in.Ref, Message: in.Message}}
	if err := m.view(ctx, func(tx *sql.Tx) (err error) {
		if l.repo, err = landable(ctx, tx, c, in.Repo, in.Ref); err != nil {
			return err
		}
		l.o.Name, l.o.Email, err = access.Ident(ctx, tx, c.Principal)
		return err
	}); err != nil {
		return nil, err
	}
	var err error
	l.from = l.repo
	if in.SourceRepo != "" {
		if l.from, err = m.forkOf(ctx, c, l.repo, in.SourceRepo); err != nil {
			return nil, err
		}
	}
	if l.source, err = m.store.ResolveParent(ctx, l.from, in.Source); err != nil {
		return nil, revisionError(err, "source", "")
	}
	return l, nil
}

// ResolveLand is land's first look, with the names of in turned into ids, so that
// the home of the repository finds the same things even after a rename.
func (m *Merger) ResolveLand(ctx context.Context, c *access.Caller, in Land) (Land, error) {
	l, err := m.prepare(ctx, c, in)
	if err != nil {
		return in, err
	}
	out := l.in
	out.Repo, out.Source = l.repo.Access.ID.String(), l.source.ID().String()
	if in.SourceRepo != "" {
		out.SourceRepo = l.from.Access.ID.String()
	}
	return out, nil
}

// Land puts source, and what is below it and not on the branch yet, on a
// branch. It is safe to call again: what has landed does not land twice.
func (m *Merger) Land(ctx context.Context, c *access.Caller, in Land) (out LandOutput, err error) {
	l, err := m.prepare(ctx, c, in)
	if err != nil {
		return out, err
	}
	in = l.in
	defer func() {
		if err != nil {
			l.out.Cleanup()
		}
		for _, release := range l.held {
			release()
		}
	}()

	release := func() {}
	if !in.DryRun {
		tip, _, err := l.tip(ctx)
		if err != nil {
			return out, err
		}
		// No lock for a name that is no branch, so that the locks stay few.
		if tip != nil || in.Ref == l.repo.DefaultBranch {
			if release, err = m.lockRef(ctx, l.repo.Access.ID, in.Ref); err != nil {
				return out, err
			}
		}
	}
	err = func() error {
		defer release()
		for try := 0; ; try++ {
			err := l.attempt(ctx)
			if !errors.Is(err, store.ErrMoved) {
				return err
			}
			db.Moves.Add(1, c.Via, "lost_race")
			if try == landRepeats {
				return fmt.Errorf("%w: %s keeps moving: call land again", db.ErrUnavailable, in.Ref)
			}
		}
	}()
	if err != nil {
		countRefused(c.Via, in.DryRun, err)
		return out, err
	}
	if in.DryRun {
		l.out.MoveNo, l.out.EventNo = 0, 0
	}
	// The ref is free for others while git catches up.
	if l.out.EventNo > 0 {
		l.out.CopyBehind = !m.show(ctx, l.repo.Access.ID, l.out.EventNo)
	}
	countLanded(c.Via, l.out)
	return l.out, nil
}

// show waits until the git copy has the move and its event is shown. The move
// is committed, so it does not matter whether the caller still waits.
func (m *Merger) show(ctx context.Context, repo format.RowID, eventNo int64) bool {
	if m.copies == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventWait)
	defer cancel()
	return m.copies.Sync(ctx, repo, eventNo) == nil
}

// lockRef lets one land of a branch work at a time. It saves work; that no land
// is lost comes from the compare-and-swap of MoveRefs.
func (m *Merger) lockRef(ctx context.Context, repo format.RowID, ref string) (release func(), err error) {
	v, _ := m.locks.LoadOrStore(repo.String()+" "+ref, make(chan struct{}, 1))
	lock := v.(chan struct{})
	wait := time.NewTimer(lockWait)
	defer wait.Stop()
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-wait.C:
		return nil, fmt.Errorf("%w: other lands on %s take too long: call land again", db.ErrUnavailable, ref)
	}
}

// landable finds the repository and checks the right land and the mode, before
// anything is written. MoveRefs asks again.
func landable(ctx context.Context, tx *sql.Tx, c *access.Caller, name, ref string) (*store.Repo, error) {
	repo, err := permitted(ctx, tx, c, name, access.Ask{Right: "land", Arg: ref})
	if err != nil {
		return nil, err
	}
	if repo.Mode == "following" {
		return nil, refuse(access.ErrDenied, map[string]any{"reason": "following"},
			"%s follows another forge: land there", repo.Name)
	}
	return repo, nil
}

// tip is the branch as it is now; nil: there is no such branch.
func (l *lander) tip(ctx context.Context) (tip *format.ID, moveNo int64, err error) {
	var id []byte
	err = l.m.db.Read.QueryRowContext(ctx, `SELECT changeset_id, move_no FROM refs WHERE repo_id=$1 AND name=$2`,
		l.repo.Access.ID[:], l.in.Ref).Scan(&id, &moveNo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	at := format.ID(id)
	return &at, moveNo, nil
}

// attempt is steps 2 and 4 to 9, on the branch as it is now.
func (l *lander) attempt(ctx context.Context) error {
	repo, ref := l.repo, l.in.Ref
	l.out = LandOutput{Ref: ref, Mapping: []LandedPair{}, MergedFiles: []MergedFile{},
		dryRun: l.in.DryRun, cleanups: l.out.cleanups}
	tip, tipMove, err := l.tip(ctx)
	if err != nil {
		return err
	}
	if done, err := l.earlier(ctx, tip); done || err != nil {
		return err
	}
	epoch, err := l.m.store.Epoch(ctx, repo.Access.ID, l.m.server)
	if err != nil {
		return err
	}

	var fork *format.RowID
	if l.from != repo {
		l.o.From, fork = l.from, &l.from.Access.ID
		// The LFS objects go first: every changeset stored or landed below needs them.
		if !l.in.DryRun {
			if err := l.m.store.BringFork(ctx, l.c, repo.Pool, repo.Access.ID, *fork, l.source.ID(), false); err != nil {
				return err
			}
		}
	}

	var onto format.ID // zero: the branch is created
	var plan *Plan
	exists := false // the new changesets of the plan are stored already
	switch {
	case tip == nil && (l.how == Merge || l.how == Squash):
		return badField("how", "how", "the first land of a repository is rebase or exact")
	case tip == nil:
		if ref != repo.DefaultBranch {
			return refuse(access.ErrNotFound, map[string]any{"field": "ref"},
				"there is no branch %s: ref_set creates it", strings.TrimPrefix(ref, "refs/heads/"))
		}
		plan, err = l.asItIs(ctx, onto)
	case l.how == Exact:
		onto = *tip
		plan, err = l.asItIs(ctx, onto)
	default:
		onto = *tip
		plan, exists, err = l.plan(ctx, onto)
	}
	if err != nil {
		return err
	}

	head := plan.Head(onto)
	if fork != nil {
		if err := l.m.takenPointers(ctx, repo, l.from, head, plan.New); err != nil {
			return err
		}
		// A merge has source as a parent, so source must be a draft of repo:
		// only now, or a land from repo itself could take it unchecked.
		if l.how == Merge && !l.in.DryRun {
			if err := l.m.store.BringFork(ctx, l.c, repo.Pool, repo.Access.ID, *fork, l.source.ID(), true); err != nil {
				return err
			}
		}
	}
	move := store.MoveCall{Repo: repo.Access.ID, Caller: l.c, Epoch: epoch, Via: "land",
		RequestKey: l.in.RequestKey, Atomic: true,
		Moves: []store.Move{{Ref: ref, Old: tip, New: &head, Land: &store.Landing{
			Source: l.source.ID(), SourceRepo: fork, How: string(l.how), MergedFiles: len(plan.Merged), Pairs: plan.Mapping,
			Lost: plan.Lost}}}}
	for _, n := range plan.New {
		move.JustStored = append(move.JustStored, n.ID)
	}
	made := map[format.ID]bool{} // changesets that only this plan knows
	if l.in.DryRun {
		var planned []access.Step
		if len(plan.New) > 0 && !exists {
			changes := map[format.ID][]format.Change{}
			move.Moves[0].Land.Planned = changes // the gate compares them with their sources
			for _, n := range slices.Backward(plan.New) {
				made[n.ID], changes[n.ID] = true, n.Body.Changes
				step := access.Step{Changeset: n.ID}
				for _, c := range n.Body.Changes {
					step.Paths = append(step.Paths, c.Path)
				}
				planned = append(planned, step)
			}
			move.Moves[0].New = tip
		}
		if err := l.m.store.CheckMove(ctx, move, planned); err != nil {
			candidate := head
			if made[head] || head == l.source.ID() {
				candidate = format.ID{}
			}
			return moveRefusal(err, candidate)
		}
		l.out.Old, l.out.Already = tip, tip != nil && head == *tip
		if !made[head] {
			if err := l.newIs(ctx, head); err != nil {
				return err
			}
		}
	} else {
		if len(plan.New) > 0 {
			cleanup, err := l.m.storePlan(ctx, l.c, repo, l.how, onto, plan, "land", func(tx *sql.Tx) error {
				_, err := landable(ctx, tx, l.c, repo.Access.ID.String(), ref)
				return err
			})
			if err != nil {
				return err
			}
			l.out.cleanups = append(l.out.cleanups, cleanup)
		}
		// git refuses a branch whose commit is not in the copy.
		if l.m.copies != nil && (tip == nil || head != *tip) {
			start := time.Now()
			release, err := l.m.copies.Bring(ctx, repo.Access.ID, len(l.held) > 0, head)
			db.MoveSeconds.Since(start, "objects")
			if err != nil {
				return err
			}
			if release != nil {
				l.held = append(l.held, release)
			}
		}
		start := time.Now()
		moved, err := l.m.store.MoveRefs(ctx, move)
		db.MoveSeconds.Since(start, "commit")
		if err != nil {
			candidate := head
			if head == l.source.ID() {
				candidate = format.ID{}
			}
			return moveRefusal(err, candidate)
		}
		// The move is committed: a caller that goes away now changes nothing.
		ctx = context.WithoutCancel(ctx)
		if l.in.RequestKey != "" {
			// A call with the same key may have moved first, on another server.
			e, err := l.m.store.Requested(ctx, repo.Access.ID, l.c, l.in.RequestKey, ref)
			if err == nil && e != nil && e.New != nil && *e.New != head {
				return l.keyed(ctx, e)
			}
		}
		if moved[0].MoveNo == 0 { // every change is on the branch already
			eventNo, err := l.eventOf(ctx, tipMove)
			if err != nil {
				return err
			}
			l.out.Already, l.out.MoveNo, l.out.EventNo = true, tipMove, eventNo
		} else {
			l.out.MoveNo, l.out.EventNo = moved[0].MoveNo, moved[0].EventNo
		}
		l.out.Old = tip
		if err := l.newIs(ctx, head); err != nil {
			return err
		}
	}
	for _, p := range plan.Mapping {
		if made[p.To] {
			p.To = format.ID{}
		}
		l.out.Mapping = append(l.out.Mapping, LandedPair{p.From, p.To})
	}
	for _, f := range plan.Merged {
		if made[f.Changeset] {
			f.Changeset = format.ID{}
		}
		l.out.MergedFiles = append(l.out.MergedFiles, f)
	}
	return nil
}

// plan is steps 4 and 5: what source becomes on onto. An earlier land of the
// same caller may have stored it, when a check refused it for instance. Its
// time gives the same ids again.
func (l *lander) plan(ctx context.Context, onto format.ID) (plan *Plan, exists bool, err error) {
	repo := l.repo
	candidates, err := l.m.store.LandCandidates(ctx, repo.Access.ID, l.c, l.source.ID(), onto, string(l.how))
	if err != nil {
		return nil, false, err
	}
	// With a message, only a candidate that has it counts.
	if l.in.Message != "" {
		var with []format.ID
		for _, id := range candidates {
			h, err := l.header(ctx, id)
			if errors.Is(err, access.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, false, err
			}
			if _, text, _ := bytes.Cut(h.Tail, []byte("\n\n")); strings.TrimRight(string(text), "\n") == strings.TrimRight(l.in.Message, "\n") {
				with = append(with, id)
			}
		}
		candidates = with
	}
	o := l.o
	o.Time = clock().Unix()
	if len(candidates) > 0 {
		h, err := l.header(ctx, candidates[0])
		switch {
		case errors.Is(err, access.ErrNotFound): // it expired just now
			candidates = nil
		case err != nil:
			return nil, false, err
		default:
			o.Time = h.CommittedAt / 1_000_000
		}
	}

	start := time.Now()
	limited, cancel := context.WithTimeout(ctx, l.left)
	defer cancel()
	plan, conflict, err := l.m.combine(limited, repo.Access.ID, repo.Pool, l.how, l.source.ID(), format.ID{}, onto, o)
	l.left -= time.Since(start)
	if err != nil {
		if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = refuse(format.ErrTooLarge, map[string]any{"limit": "time", "max": int(combineTime.Seconds())},
				"the call took too long: land fewer changesets at a time")
		}
		return nil, false, err
	}
	if conflict != nil {
		return nil, false, l.conflict(ctx, plan, conflict, onto)
	}
	return plan, len(candidates) > 0 && plan.Head(onto) == candidates[0], nil
}

// conflict stores what is done below the conflict, unless this is a dry run,
// and gives the answer with the call that goes on.
func (l *lander) conflict(ctx context.Context, plan *Plan, conflict *Conflict, onto format.ID) error {
	// With the names as the repository has them now: the call may have arrived
	// from another server, with ids in their place.
	next := Combine{Repo: l.repo.Name, How: string(l.how), Source: l.source.ID().String(),
		Onto: onto.String(), Message: l.in.Message}
	if l.in.SourceRepo != "" {
		next.SourceRepo = l.from.Name
	}
	var done []store.Pair
	if !l.in.DryRun {
		if l.from != l.repo {
			if err := l.m.takenPointers(ctx, l.repo, l.from, plan.Head(onto), plan.New); err != nil {
				return err
			}
		}
		cleanup, err := l.m.storePlan(ctx, l.c, l.repo, l.how, onto, plan, "land", func(tx *sql.Tx) error {
			_, err := landable(ctx, tx, l.c, l.repo.Access.ID.String(), l.in.Ref)
			return err
		})
		if err != nil {
			return err
		}
		cleanup()
		done, next = plan.Mapping, nextAfter(next, conflict, plan, onto)
		return conflictError(conflict, done, next, l.c.Via, 0)
	}
	// Nothing is stored: next is the whole range, and it cannot be paged.
	next = nextAfter(next, conflict, &Plan{}, onto)
	if len(plan.Mapping) > 0 {
		h, err := l.header(ctx, plan.Mapping[0].From)
		if err != nil {
			return err
		}
		next.Since = ""
		if len(h.Parents) > 0 {
			next.Since = h.Parents[0].ID.String()
		}
	}
	e := conflictError(conflict, done, next, l.c.Via, 0)
	delete(e.Details, "cursor")
	return e
}

// asItIs is the plan that keeps every id: source and its first parents down to
// below, which must be one of them. A zero below means down to the root.
func (l *lander) asItIs(ctx context.Context, below format.ID) (*Plan, error) {
	behind := refuse(ErrBehind, map[string]any{"current": below},
		"%s is not on the first-parent chain of source: land with how rebase", l.in.Ref)
	if below != (format.ID{}) {
		has, err := l.m.store.Contains(ctx, l.repo.Pool, l.source.ID(), below)
		if err != nil {
			return nil, err
		}
		if !has {
			return nil, behind
		}
	}
	// shortcut: a source that has below only through a merge is walked to its
	// root before it is refused; stop by generation when that is too slow.
	p := &Plan{}
	for at := l.source; ; {
		h, err := l.m.store.Header(ctx, at)
		if err != nil {
			return nil, err
		}
		p.Mapping = append(p.Mapping, store.Pair{From: at.ID(), To: at.ID()})
		if len(h.Parents) == 0 {
			if below != (format.ID{}) {
				return nil, behind
			}
			break
		}
		if h.Parents[0].ID == below {
			break
		}
		if at, err = l.m.store.Ancestor(ctx, at, h.Parents[0].ID); err != nil {
			return nil, err
		}
	}
	slices.Reverse(p.Mapping)
	return p, nil
}

// earlier is step 2: it answers with the old result if the request_key or
// source has landed already and the branch still has it.
func (l *lander) earlier(ctx context.Context, tip *format.ID) (done bool, err error) {
	repo := l.repo.Access.ID
	if l.in.RequestKey != "" {
		e, err := l.m.store.Requested(ctx, repo, l.c, l.in.RequestKey, l.in.Ref)
		if err != nil {
			return false, moveRefusal(err, format.ID{})
		}
		if e != nil {
			return true, l.keyed(ctx, e)
		}
	}
	if tip == nil {
		return false, nil
	}
	landed, moveNo, err := l.landedRow(ctx, l.source.ID())
	if err != nil {
		return false, err
	}
	if landed != (format.ID{}) {
		has, err := l.m.store.Contains(ctx, l.repo.Pool, *tip, landed)
		if err != nil {
			return false, err
		}
		if has {
			var old []byte
			if err := l.m.db.Read.QueryRowContext(ctx, `SELECT old_id FROM ref_moves WHERE repo_id=$1 AND move_no=$2`,
				repo[:], moveNo).Scan(&old); err != nil {
				return false, err
			}
			eventNo, err := l.eventOf(ctx, moveNo)
			if err != nil {
				return false, err
			}
			var before *format.ID
			if old != nil {
				id := format.ID(old)
				before = &id
			}
			return true, l.answer(ctx, before, landed, moveNo, eventNo)
		}
	}
	has, err := l.m.store.Contains(ctx, l.repo.Pool, *tip, l.source.ID())
	if err != nil || !has {
		return false, err
	}
	// Contained is not landed if a merge brought it in and resolved it.
	merged, err := l.m.store.ResolvedMerge(ctx, l.repo.Pool, *tip, l.source.ID())
	if err != nil {
		return false, err
	}
	if merged != (format.ID{}) {
		return false, refuse(format.ErrInvalid, map[string]any{"reason": "resolved_in_merge", "changeset_id": merged},
			"a merge with a resolution brought source in, and land cannot restore what it left out: "+
				"make a draft with changeset_combine, how pick")
	}
	return true, l.answer(ctx, nil, l.source.ID(), 0, 0)
}

// keyed answers with the move that request_key made before, if it was a land of
// source: a key belongs to one source.
func (l *lander) keyed(ctx context.Context, e *store.Earlier) error {
	other := badField("request_key", "request_key", "another call used this request_key: send a new one")
	if e.New == nil { // ref_set deleted the ref with this key
		return other
	}
	to, moveNo, err := l.landedRow(ctx, l.source.ID())
	if err != nil {
		return err
	}
	if to == (format.ID{}) || moveNo != e.MoveNo {
		has, err := l.m.store.Contains(ctx, l.repo.Pool, *e.New, l.source.ID())
		if err != nil {
			return err
		}
		if !has {
			return other
		}
		// A resolved merge contains source, but its move was not the land of it.
		merged, err := l.m.store.ResolvedMerge(ctx, l.repo.Pool, *e.New, l.source.ID())
		if err != nil {
			return err
		}
		if merged != (format.ID{}) {
			return other
		}
	}
	return l.answer(ctx, e.Old, *e.New, e.MoveNo, e.EventNo)
}

// answer is the result of a move of the past. Its mapping are the changesets of
// the chain of source that the rows of landed give to that move. The paths that
// were merged then are kept nowhere.
func (l *lander) answer(ctx context.Context, old *format.ID, new format.ID, moveNo, eventNo int64) error {
	l.out.Old, l.out.MoveNo, l.out.EventNo, l.out.Already = old, moveNo, eventNo, true
	if err := l.newIs(ctx, new); err != nil {
		return err
	}
	var err error
	if l.out.keeps, err = l.m.store.Contains(ctx, l.repo.Pool, new, l.source.ID()); err != nil {
		return err
	}
	l.out.Mapping = []LandedPair{}
	for at := l.source; ; {
		to, no, err := l.landedRow(ctx, at.ID())
		if err != nil {
			return err
		}
		if to == (format.ID{}) || no != moveNo {
			break
		}
		l.out.Mapping = append(l.out.Mapping, LandedPair{at.ID(), to})
		h, err := l.m.store.Header(ctx, at)
		if err != nil {
			return err
		}
		if len(h.Parents) == 0 {
			break
		}
		if at, err = l.m.store.Ancestor(ctx, at, h.Parents[0].ID); err != nil {
			return err
		}
	}
	slices.Reverse(l.out.Mapping)
	return nil
}

func (l *lander) newIs(ctx context.Context, id format.ID) error {
	h, err := l.header(ctx, id)
	// A later push may have made the result of an old move unreadable by its
	// own id; the answer then has no git id.
	if errors.Is(err, access.ErrNotFound) {
		l.out.New = id
		return nil
	}
	if err != nil {
		return err
	}
	l.out.New, l.out.NewGitID = id, h.Git
	return nil
}

func (l *lander) header(ctx context.Context, id format.ID) (*store.Header, error) {
	at, err := l.m.store.Resolve(ctx, l.repo, id.String())
	if errors.Is(err, access.ErrNotFound) && l.from != l.repo {
		at, err = l.m.store.Resolve(ctx, l.from, id.String())
	}
	if err != nil {
		return nil, err
	}
	return l.m.store.Header(ctx, at)
}

// landedRow is where a changeset landed on the branch; zero: it did not.
func (l *lander) landedRow(ctx context.Context, source format.ID) (landed format.ID, moveNo int64, err error) {
	var id []byte
	err = l.m.db.Read.QueryRowContext(ctx, `SELECT landed_id, move_no FROM landed WHERE repo_id=$1 AND ref=$2 AND source_id=$3`,
		l.repo.Access.ID[:], l.in.Ref, source[:]).Scan(&id, &moveNo)
	if errors.Is(err, sql.ErrNoRows) {
		return landed, 0, nil
	}
	if err != nil {
		return landed, 0, err
	}
	return format.ID(id), moveNo, nil
}

// eventOf is the number of the event of a move; 0: the event is gone.
func (l *lander) eventOf(ctx context.Context, moveNo int64) (no int64, err error) {
	err = l.m.db.Read.QueryRowContext(ctx, `SELECT COALESCE(max(event_no), 0) FROM events WHERE repo_id=$1 AND move_no=$2`,
		l.repo.Access.ID[:], moveNo).Scan(&no)
	return no, err
}

// moveRefusal gives the refusals of the store the form of the API, with what the
// caller is to do next. candidate is the draft that would have landed; zero:
// none, or source itself.
func moveRefusal(err error, candidate format.ID) error {
	var refused *store.MoveError
	if errors.Is(err, store.ErrMoved) || !errors.As(err, &refused) {
		return err
	}
	details, message := maps.Clone(refused.Details), refused.Message
	if errors.Is(err, store.ErrChecksMissing) {
		if candidate != (format.ID{}) {
			details["candidate"] = candidate
		}
		message += "; " + refused.NextStep()
	}
	out := refuse(refused.Code, details, "%s", message)
	out.GitLines = refused.CheckLines()
	return out
}
