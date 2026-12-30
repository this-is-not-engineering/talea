package gitcopy

// One run of a follow (events.md, "Phase A: one run"): a run of import.md with
// other rules for the refs. follow_switch and the mirror are not built.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	followEvery = time.Minute // between two good runs
	longestWait = time.Hour   // between two failed ones
)

// failingReasons are tried again by themselves; with any other one a person must
// look.
var failingReasons = []string{"unreachable", "limit", "disk", "diverged", "refused"}

// errNotContained: the first run has stopped the follow and said why.
var errNotContained = errors.New("the source does not contain what is here")

// followJob is the work of the job of one follow. An error puts the job back;
// every other end is written into the row.
func (im *Importer) followJob(ctx context.Context, j *store.Job) (time.Duration, error) {
	f, err := im.Store.FollowRow(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	if f == nil || f.Direction != "in" || f.State == "stopped" {
		return store.Once, nil
	}
	repo, err := im.Store.RepoByID(ctx, j.Repo)
	switch {
	case errors.Is(err, access.ErrNotFound):
		return store.Once, nil
	case err != nil:
		return 0, err
	case f.State == "switching" || repo.Mode == "removing":
		return followEvery, nil
	case repo.Mode != "following":
		return store.Once, nil
	}
	x, err := im.following(ctx, j, f)
	if err != nil {
		return 0, err
	}
	if err := im.Store.FollowTried(ctx, j.Repo, f.CreatedAt); err != nil {
		return 0, err
	}
	defer im.cleanup(ctx, j.Repo, nil)
	err = x.followRun(ctx, repo)
	if err == nil {
		skipped, err := json.Marshal(x.skippedNow())
		if err != nil {
			return 0, err
		}
		return followEvery, im.Store.FollowEnd(ctx, j.Repo, f.CreatedAt, store.FollowOutcome{State: "running", Skipped: skipped})
	}
	if ctx.Err() != nil { // the server stops, or the job has another worker
		return 0, ctx.Err()
	}
	if errors.Is(err, errNotContained) {
		return store.Once, nil
	}
	// A person or a removal may have changed the row or the mode meanwhile.
	now, rerr := im.Store.FollowRow(ctx, j.Repo)
	if rerr != nil {
		return 0, rerr
	}
	if now == nil || now.CreatedAt != f.CreatedAt || now.State == "stopped" {
		return store.Once, nil
	}
	if repo, rerr = im.Store.RepoByID(ctx, j.Repo); rerr != nil {
		return 0, rerr
	}
	if repo.Mode != "following" {
		return followEvery, nil
	}
	return x.failed(ctx, err)
}

// following is a run of the job of a follow, a mirror or a switch.
func (im *Importer) following(ctx context.Context, j *store.Job, f *store.FollowRow) (x *importRun, err error) {
	x = &importRun{Importer: im, j: j, row: &f.ImportRun, follow: f}
	x.report.OtherRefs = map[string]int{}
	x.report.LFS.Missing = []string{}
	x.epoch, err = im.Store.Epoch(ctx, j.Repo, im.Server)
	return x, err
}

func (x *importRun) skippedNow() []skippedRef {
	return append([]skippedRef{}, x.report.Skipped[:min(len(x.report.Skipped), maxListed)]...)
}

// reasonOf is err as a reason of a follow. false: a fault of this server, or a
// lost job.
func reasonOf(err error) (*problem, bool) {
	var p *problem
	if !errors.As(err, &p) {
		if !errors.Is(err, access.ErrDenied) {
			return nil, false
		}
		p = failure("denied", "%v", err)
	}
	if p.Reason == "removed" {
		p.Reason = "removal"
	}
	return p, true
}

// failed writes why a run of a follow or of a mirror did not reach its end, and
// gives the pause until the next one.
func (x *importRun) failed(ctx context.Context, err error) (time.Duration, error) {
	p, ok := reasonOf(err)
	if !ok {
		return 0, err
	}
	out := store.FollowOutcome{State: "stopped", Failures: x.follow.Failures + 1}
	pause := store.Once
	if slices.Contains(failingReasons, p.Reason) {
		out.State = "failing"
		pause = min(longestWait, time.Minute<<min(x.follow.Failures, 6))
	}
	if out.Problem, err = problemJSON(p); err != nil {
		return 0, err
	}
	return pause, x.Store.FollowEnd(ctx, x.j.Repo, x.follow.CreatedAt, out)
}

// problemJSON is a problem as follows.problem keeps it, at most 4 KiB.
func problemJSON(p *problem) ([]byte, error) {
	for {
		b, err := json.Marshal(p)
		switch {
		case err != nil || len(b) <= maxProblemText:
			return b, err
		case len(p.Refs) > 0:
			p.Refs = p.Refs[:len(p.Refs)/2]
		case len(p.Diverged) > 0:
			p.Diverged = p.Diverged[:len(p.Diverged)/2]
		case len(p.Refused) > 0:
			p.Refused = p.Refused[:len(p.Refused)/2]
		default:
			p.Text = strings.ToValidUTF8(p.Text[:len(p.Text)/2], "")
		}
	}
}

// account is "whose rights" of a follow: the account that set it up, which must
// still administer the repository.
func (x *importRun) account(ctx context.Context, repo *store.Repo) (c *access.Caller, err error) {
	err = x.DB.Retry(ctx, func() error {
		tx, err := x.DB.Read.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		c, err = access.JobCaller(ctx, tx, x.row.Principal)
		var refused *access.Refused
		if errors.As(err, &refused) {
			return failure("denied", "the account that set up the follow cannot act any more: %s", refused.Reason)
		}
		if err != nil {
			return err
		}
		for _, right := range []string{"repo_admin", "import"} {
			err := access.Require(ctx, tx, c, access.Ask{Right: right}, &repo.Access, repo.Name)
			if errors.Is(err, access.ErrDenied) || errors.Is(err, access.ErrNotFound) {
				return failure("denied", "the account that set up the follow has no %s here any more", right)
			}
			if err != nil {
				return err
			}
		}
		x.budgets, err = access.Budgets(ctx, tx, c, "upload_bytes_per_day", netip.Addr{})
		return err
	})
	return c, err
}

// followRun is steps 1 to 9 after the row. nil: this repository has what the
// source has.
func (x *importRun) followRun(ctx context.Context, repo *store.Repo) (err error) {
	caller, err := x.account(ctx, repo)
	if err != nil {
		return err
	}
	if err := x.diskFree(); err != nil {
		return err
	}
	ctx, stop := x.watched(ctx)
	defer stop(&err)
	// A repack that prunes waits: git borrows from the copy during the fetch.
	defer x.Reading(x.j.Repo)()
	defer func() {
		if x.release != nil {
			x.release()
		}
	}()
	started := time.Now()
	if x.dir, err = x.Open(ctx, x.j.Repo); err != nil {
		return err
	}
	x.base = filepath.Dir(x.dir)
	x.staging = filepath.Join(x.base, "import.git")
	x.url = x.row.URL
	if x.cred, err = x.row.Credential(x.key); err != nil {
		return failure("credential", "the credential cannot be opened: follow_stop, then follow_start with it")
	}

	// Step 2. The refs of the source, without those that cannot be held here.
	refs, err := x.list(ctx)
	var p *problem
	if errors.As(err, &p) && p.Reason == "empty" {
		refs, err = nil, nil
	}
	if err != nil {
		return err
	}
	var before []skippedRef
	if err := json.Unmarshal(x.follow.Skipped, &before); err != nil {
		return fmt.Errorf("%w: follows.skipped: %v", db.ErrUnavailable, err)
	}
	var listed []sourceRef
	var passed []skippedRef // skipped before, with the same id
	skip := map[string]bool{}
	for _, r := range refs {
		i := slices.IndexFunc(before, func(s skippedRef) bool { return s.Ref == r.name && s.GitID == r.id.String() })
		switch {
		case format.CheckRefName(r.name) != nil:
			x.report.Skipped = append(x.report.Skipped, skippedRef{r.name, r.id.String(), "name"})
		case i >= 0:
			passed, skip[r.name] = append(passed, before[i]), true
		default:
			listed = append(listed, r)
		}
	}
	x.listed = listed
	here, err := x.here(ctx)
	if err != nil {
		return err
	}
	ours := 0
	for name := range here {
		if !skip[name] {
			ours++
		}
	}
	// Step 3.
	if len(listed) == 0 && ours > 0 {
		return failure("source_empty", "the source has no branch and no tag that can be held here, and this repository has %d", ours)
	}
	branch := x.report.Source.DefaultBranch
	equal := len(listed) == ours && (branch == "" || branch == repo.DefaultBranch ||
		!slices.ContainsFunc(listed, func(r sourceRef) bool { return r.name == branch }))
	for _, r := range listed {
		h, had := here[r.name]
		equal = equal && had && h.Git == r.id
	}
	if equal {
		x.report.Skipped = append(x.report.Skipped, passed...)
		if err := x.Sync(ctx, x.j.Repo, math.MaxInt64); err != nil {
			return err
		}
		// What the source did not give last time.
		return x.objects(ctx, listed)
	}

	// Steps 4 and 5.
	found, err := x.reached(ctx, repo, listed)
	if err != nil {
		return err
	}
	var ids map[format.GitID]format.ID
	var take []sourceRef
	if found != nil {
		x.report.Skipped = append(x.report.Skipped, passed...)
		ids, take = x.taken(listed, found)
	} else if ids, take, err = x.load(ctx, started); err != nil {
		return err
	}
	if len(x.report.Skipped) > maxListed {
		return failure("too_many_skipped", "%d refs cannot be held here", len(x.report.Skipped))
	}
	// Step 3 again: step 5 can find that no ref of the source can be held here.
	if len(take) == 0 && ours > 0 {
		return failure("source_empty", "the source has no branch and no tag that can be held here, and this repository has %d", ours)
	}
	if err := x.objects(ctx, take); err != nil {
		return err
	}
	// Step 6.
	if err := x.lock(ctx); err != nil {
		return err
	}
	if here, err = x.here(ctx); err != nil {
		return err
	}
	for _, s := range x.report.Skipped {
		delete(here, s.Ref)
	}
	want := map[string]format.ID{}
	for _, r := range take {
		id, ok := ids[r.id]
		if !ok {
			return fmt.Errorf("%w: no changeset for %s", db.ErrUnavailable, r.id)
		}
		want[r.name] = id
	}
	// Step 7.
	if x.follow.LastOKAt == nil {
		lost, err := x.lost(ctx, repo.Pool, here, want)
		if err != nil {
			return err
		}
		if len(lost) > 0 {
			problem, err := problemJSON(&problem{Reason: "not_contained",
				Text: "commits or tags exist only here: nothing moved, and the repository takes writes again", Refs: lost})
			if err != nil {
				return err
			}
			if err := x.Store.FollowNotContained(ctx, x.j, caller.Principal, x.follow.CreatedAt, x.epoch, problem); err != nil {
				return err
			}
			return errNotContained
		}
	}

	// Step 8. Deletions first.
	var moves []store.Move
	for _, name := range slices.Sorted(maps.Keys(here)) {
		if _, ok := want[name]; !ok {
			moves = append(moves, store.Move{Ref: name, Old: here[name].ID})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		id := want[name]
		switch h, had := here[name]; {
		case !had:
			moves = append(moves, store.Move{Ref: name, New: &id})
		case *h.ID != id:
			moves = append(moves, store.Move{Ref: name, Old: h.ID, New: &id})
		default:
			x.report.Refs.Unchanged++
		}
	}
	branch = x.report.Source.DefaultBranch
	if _, ok := want[branch]; !ok || !strings.HasPrefix(branch, "refs/heads/") || branch == repo.DefaultBranch {
		branch = "" // ours is kept
	}
	if err := x.followMoves(ctx, repo, moves, slices.Collect(maps.Values(ids)), branch); err != nil {
		return err
	}
	fault.Point("follow.moves_done")
	// Step 9.
	if err := x.syncHeld(ctx, x.j.Repo, math.MaxInt64); err != nil {
		return err
	}
	x.release()
	if n := len(x.report.Refused); n > 0 {
		p := failure("refused", "%d refs could not be moved: %s", n, x.report.Refused[0].Reason)
		for _, r := range x.report.Refused {
			p.Refs = append(p.Refs, r.Ref)
		}
		return p
	}
	if len(moves) == 0 && branch == "" {
		return nil
	}
	x.report.Result = "done"
	report, err := x.report.bytes()
	if err != nil {
		return err
	}
	if err := x.Store.FollowReport(ctx, x.j.Repo, caller.Principal, report); err != nil {
		return err
	}
	if x.follow.LastOKAt == nil {
		// As after an import: the full repack is due, and the statistics are old.
		if err := os.Remove(filepath.Join(x.base, lastFull)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			x.Log.Warn("ask for a repack", "cause", err.Error())
		} else if err := x.Store.RepackDue(ctx, x.j.Repo); err != nil {
			x.Log.Warn("ask for a repack", "cause", err.Error())
		}
		if err := x.Store.Analyze(ctx); err != nil {
			x.Log.Warn("analyze after a follow", "cause", err.Error())
		}
	}
	return nil
}

// here gives the branches and tags of this repository.
func (x *importRun) here(ctx context.Context) (map[string]store.HereRef, error) {
	moved, err := x.Store.MovedRefs(ctx, x.j.Repo)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(moved, func(name string, h store.HereRef) bool {
		return h.ID == nil || !strings.HasPrefix(name, "refs/heads/") && !strings.HasPrefix(name, "refs/tags/")
	})
	return moved, nil
}

// lost lists the refs of this repository that the source does not contain: a
// branch that is no ancestor of the one with its name there, a tag that differs.
func (x *importRun) lost(ctx context.Context, pool format.RowID, here map[string]store.HereRef, want map[string]format.ID) ([]string, error) {
	var lost []string
	for _, name := range slices.Sorted(maps.Keys(here)) {
		id, ok := want[name]
		if ok && id != *here[name].ID && strings.HasPrefix(name, "refs/heads/") {
			var err error
			if ok, err = x.Store.Contains(ctx, pool, id, *here[name].ID); err != nil {
				return nil, err
			}
		} else {
			ok = ok && id == *here[name].ID
		}
		if !ok {
			lost = append(lost, name)
		}
	}
	return lost, nil
}

// followMoves moves the refs, at most movesAtOnce in one transaction. The last
// one also sets the default branch.
func (x *importRun) followMoves(ctx context.Context, repo *store.Repo, moves []store.Move, just []format.ID, branch string) error {
	parts := slices.Collect(slices.Chunk(moves, movesAtOnce))
	if len(parts) == 0 && branch != "" {
		parts = [][]store.Move{nil}
	}
	for i, part := range parts {
		// The rights as they are now, before refs move.
		caller, err := x.account(ctx, repo)
		if err != nil {
			return err
		}
		call := store.MoveCall{Repo: x.j.Repo, Caller: caller, Epoch: x.epoch, Via: "follow", Moves: part, JustStored: just, Still: x.still(ctx)}
		if i == len(parts)-1 {
			call.DefaultBranch = branch
		}
		out, err := x.Store.MoveRefs(ctx, call)
		if err != nil {
			return err
		}
		for i, m := range out {
			switch {
			case errors.Is(m.Refused, store.ErrMoved):
				return fmt.Errorf("%w: a ref moved beside its follow: %s", db.ErrUnavailable, part[i].Ref)
			case m.Refused != nil:
				x.report.Refused = append(x.report.Refused, refusedRef{part[i].Ref, m.Refused.Error()})
			case m.MoveNo == 0:
				x.report.Refs.Unchanged++
			case part[i].Old == nil:
				x.report.Refs.Created++
			default:
				x.report.Refs.Moved++
			}
		}
	}
	return nil
}

// Probe is the first question of follow_start: it asks the source once for its
// refs, and gives the address that answered. A source without a ref is good.
func (im *Importer) Probe(ctx context.Context, c *access.Caller, address string, cred *store.ImportCredential) (string, error) {
	x := &importRun{Importer: im, url: address, cred: cred}
	x.report.OtherRefs = map[string]int{}
	err := im.DB.Retry(ctx, func() error {
		tx, err := im.DB.Read.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		x.budgets, err = access.Budgets(ctx, tx, c, "upload_bytes_per_day", netip.Addr{})
		return err
	})
	if err != nil {
		return "", err
	}
	_, err = x.list(ctx)
	var p *problem
	switch {
	case err == nil, errors.As(err, &p) && p.Reason == "empty":
		return x.url, nil
	case p == nil:
		return "", err
	case p.Reason == "unreachable" || p.Reason == "limit" || p.Reason == "memory":
		return "", fmt.Errorf("%w: the source does not answer: %s", db.ErrUnavailable, p.Text)
	case p.Reason == "redirect":
		return "", fmt.Errorf("%w: url: the address redirects", format.ErrInvalid)
	}
	return "", fmt.Errorf("%w: url: %s: %s", format.ErrInvalid, p.Reason, p.Text)
}
