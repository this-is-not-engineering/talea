package gitcopy

// ProcReceive (git-side.md, "Step by step", 6 to 9): git has moved the objects
// into the copy, and the refs move in the rows.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	movesPerCall = 1000
	syncTime     = time.Minute
	savedText    = "The push is saved. Fetches show it in a moment."
)

// Landed is what a land of refs/for did.
type Landed struct {
	Head       format.GitID // the commit that the branch has now
	Merged     bool         // Head is a new merge commit, above what was pushed
	CopyBehind bool
}

// LandFunc lands source on a branch of repo for c. A refusal is a *Refused.
type LandFunc func(ctx context.Context, c *access.Caller, repo, ref string, source format.ID) (Landed, error)

// LandWith gives the pushes their way to land, for refs/for/<branch>. The merge
// package stands above this one, so the server hands it in.
func (c *Copies) LandWith(land LandFunc) { c.push.land = land }

// pushed is one ref while it is answered.
type pushed struct {
	pushedKept
	move   store.Move
	result refResult
}

func (c *Copies) procReceive(run *pushRun, in procReceiveRequest) (procReceiveResponse, error) {
	var out procReceiveResponse
	if !run.advance("accepted", "done") {
		return out, errors.New("proc-receive: the run is not accepted")
	}
	// Each transaction happens or not, whether the client still waits or not.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(run.ctx), hookTime)
	defer cancel()

	left := map[string]pushedKept{}
	for _, k := range run.kept {
		left[k.Ref] = k
	}
	var refs []*pushed
	for _, cmd := range in.Commands {
		k, ok := left[cmd.Ref]
		if !ok || k.pushCommand != cmd {
			return out, fmt.Errorf("proc-receive: %s is not what pre-receive took", cmd.Ref)
		}
		delete(left, cmd.Ref)
		refs = append(refs, &pushed{pushedKept: k, result: refResult{Ref: cmd.Ref, Refusal: k.fault}})
	}

	fors := func(p *pushed) bool { return strings.HasPrefix(p.Ref, "refs/for/") }
	if in.Atomic {
		whole := ""
		switch {
		case len(left) > 0: // git alone would move the others
			names := make([]string, 0, len(left))
			for name := range left {
				names = append(names, name)
			}
			whole = fmt.Sprintf("atomic push: %s was refused", clean(slices.Min(names)))
		case len(refs) > movesPerCall:
			whole = fmt.Sprintf("an atomic push moves at most %d refs", movesPerCall)
		case len(refs) > 1 && slices.ContainsFunc(refs, fors):
			whole = "atomic push: refs/for/<branch> goes alone"
		}
		if whole != "" {
			for _, p := range refs {
				p.result.Refusal = cmp.Or(p.result.Refusal, whole)
			}
		}
	}
	if err := c.movePushed(ctx, run, in.Atomic, refs, &out.Messages); err != nil {
		return out, err
	}
	for _, p := range refs {
		out.Results = append(out.Results, p.result)
	}
	return out, nil
}

// movePushed is step 7 and 8: the branches and tags in transactions of up to
// 1,000, then each refs/for in a land of its own.
func (c *Copies) movePushed(ctx context.Context, run *pushRun, atomic bool, refs []*pushed, messages *[]string) error {
	repo := run.repo.Access.ID
	now, err := c.Store.RefsNow(ctx, repo)
	if err != nil {
		return err
	}
	hadBranch := hasBranch(now)
	var plain, fors []*pushed
	for _, p := range refs {
		if strings.HasPrefix(p.Ref, "refs/for/") {
			if p.result.Refusal == "" {
				fors = append(fors, p)
			}
			continue
		}
		if p.result.Refusal != "" {
			continue
		}
		cur, ok := now[p.Ref]
		// The push may be a second one of the same: libcurl sends a request again
		// if the connection ends before an answer, also after the refs moved, as
		// when this server or another lost the home. What is done stays done.
		if isZero(p.New) && !ok || ok && cur.Git.String() == p.New {
			continue
		}
		if isZero(p.Old) == ok || ok && cur.Git.String() != p.Old {
			p.result.Refusal = "fetch first"
			continue
		}
		p.move = store.Move{Ref: p.Ref, Force: true} // the client has refused what was not forced
		if ok {
			p.move.Old = &cur.ID
		}
		if !isZero(p.New) {
			p.move.New = &p.id
		}
		plain = append(plain, p)
	}
	if atomic {
		if i := slices.IndexFunc(refs, func(p *pushed) bool { return p.result.Refusal != "" }); i >= 0 {
			others(refs, refs[i])
			plain, fors = nil, nil
		}
	}
	// A name can go and a name inside it can come in one push.
	slices.SortStableFunc(plain, func(a, b *pushed) int {
		return cmp.Compare(btoi(a.move.New != nil), btoi(b.move.New != nil))
	})
	var justStored []format.ID
	for _, p := range plain {
		if p.move.New != nil {
			justStored = append(justStored, p.id)
		}
	}

	var last int64
	batches := 0
	for part := range slices.Chunk(plain, movesPerCall) {
		if batches++; batches > 1 {
			fault.Point("push.between_refs")
		}
		epoch, err := c.Store.Epoch(ctx, repo, c.Server)
		if err != nil {
			return err
		}
		call := store.MoveCall{Repo: repo, Caller: run.caller, Epoch: epoch, Via: "git", Atomic: atomic, JustStored: justStored}
		for _, p := range part {
			call.Moves = append(call.Moves, p.move)
		}
		moved, err := c.Store.MoveRefs(ctx, call)
		var culprit *pushed
		for i, p := range part {
			switch {
			case i < len(moved) && moved[i].Refused != nil:
				p.result.Refusal, *messages = c.moveRefusal(ctx, run, p.move, moved[i].Refused, *messages)
				culprit = p
			case err != nil:
			default:
				last = max(last, moved[i].EventNo)
			}
		}
		switch {
		case err == nil:
		case atomic && culprit != nil:
			others(refs, culprit)
			fors = nil
		default: // the call as a whole was refused, or it failed
			for _, p := range part {
				if p.result.Refusal == "" {
					p.result.Refusal, *messages = c.moveRefusal(ctx, run, p.move, err, *messages)
				}
			}
		}
	}

	saved := true
	sync := func(no int64) {
		if no == 0 {
			return
		}
		wait, cancel := context.WithTimeout(ctx, syncTime)
		defer cancel()
		show := c.Sync
		run.mu.Lock()
		held := run.release != nil
		run.mu.Unlock()
		if held {
			show = c.syncHeld
		}
		if err := show(wait, repo, no); err != nil {
			c.Log.Warn("push: the copy is behind", "repo", run.repo.Name, "cause", err.Error())
			saved = false
		}
	}
	sync(last)
	// A land takes the maintenance lock itself, if it needs it.
	run.unlock()

	for _, p := range fors {
		if batches++; batches > 1 {
			fault.Point("push.between_refs")
		}
		if behind := c.landPushed(ctx, run, p, messages); behind {
			saved = false
		}
	}
	if !saved {
		*messages = append(*messages, savedText)
	}
	return c.tellDefault(ctx, run, hadBranch, messages)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// others gives the refs without a reason of their own the name of the one whose
// refusal undid an atomic push.
func others(refs []*pushed, culprit *pushed) {
	for _, p := range refs {
		p.result.Refusal = cmp.Or(p.result.Refusal, fmt.Sprintf("atomic push: %s was refused", clean(culprit.Ref)))
	}
}

func hasBranch(now map[string]store.RefNow) bool {
	for name := range now {
		if strings.HasPrefix(name, "refs/heads/") {
			return true
		}
	}
	return false
}

// landPushed is refs/for/<branch>. If the ids stay, git is told which branch
// moved; else it must not move its own, which it cannot know.
func (c *Copies) landPushed(ctx context.Context, run *pushRun, p *pushed, messages *[]string) (behind bool) {
	name := strings.TrimPrefix(p.Ref, "refs/for/")
	branch := "refs/heads/" + name
	now, err := c.Store.RefsNow(ctx, run.repo.Access.ID)
	if err == nil && c.push.land == nil {
		err = errors.New("no way to land")
	}
	var landed Landed
	if err == nil {
		landed, err = c.push.land(ctx, run.caller, run.repo.Name, branch, p.head)
	}
	var no *Refused
	switch {
	case errors.As(err, &no):
		p.result.Refusal = clean(no.Line)
		*messages = append(*messages, no.More...)
		return false
	case err != nil:
		c.Log.Error("push: land", "repo", run.repo.Name, "cause", err.Error())
		p.result.Refusal = failedPush(err)
		return false
	}
	if landed.Head.String() != p.New && landed.Merged {
		*messages = append(*messages, fmt.Sprintf("Landed on %s as %s, merged.", clean(name), landed.Head.String()[:12]),
			"Run: git pull")
		return landed.CopyBehind
	}
	if landed.Head.String() != p.New {
		*messages = append(*messages, fmt.Sprintf("Landed on %s as %s, rebased.", clean(name), landed.Head.String()[:12]),
			"Your local commits have other ids. Run: git pull --rebase")
		return landed.CopyBehind
	}
	p.result.MovedRef, p.result.New = branch, p.New
	p.result.Old = strings.Repeat("0", 40)
	if old, ok := now[branch]; ok {
		p.result.Old = old.Git.String()
	}
	return landed.CopyBehind
}

// tellDefault says what the first push did to the default branch.
func (c *Copies) tellDefault(ctx context.Context, run *pushRun, hadBranch bool, messages *[]string) error {
	if hadBranch {
		return nil
	}
	now, err := c.Store.RefsNow(ctx, run.repo.Access.ID)
	if err != nil || !hasBranch(now) {
		return err
	}
	info, err := c.info(ctx, run.repo.Access.ID)
	if err != nil {
		return err
	}
	branch := strings.TrimPrefix(info.DefaultBranch, "refs/heads/")
	switch _, there := now[info.DefaultBranch]; {
	case info.DefaultBranch != run.repo.DefaultBranch:
		*messages = append(*messages, fmt.Sprintf("The default branch is now %s.", branch))
	case !there:
		*messages = append(*messages, fmt.Sprintf("The default branch %s does not exist. A clone will be empty until you push it, or set another one with repo_set.", branch))
	}
	return nil
}

// moveRefusal is the line that git shows behind a ref that did not move.
func (c *Copies) moveRefusal(ctx context.Context, run *pushRun, m store.Move, err error, messages []string) (string, []string) {
	branch := strings.TrimPrefix(m.Ref, "refs/heads/")
	tag := strings.HasPrefix(m.Ref, "refs/tags/")
	var no *store.MoveError
	isMove := errors.As(err, &no)
	denied := errors.Is(err, access.ErrDenied)
	line := func() string {
		switch {
		case errors.Is(err, store.ErrMoved):
			return "fetch first"
		case errors.Is(err, store.ErrChecksMissing) && isMove:
			messages = append(messages, no.CheckLines()...)
			return "checks_missing"
		case isMove && no.Details["path"] != nil:
			path := no.Details["path"].(string)
			if groups, ok := no.Details["groups"].([]string); ok {
				return fmt.Sprintf("denied: %s on %s needs one of: %s", path, branch, strings.Join(groups, ", "))
			}
			return fmt.Sprintf("denied: your token may not change %s on %s", path, branch)
		case isMove && no.Details["reason"] == "archived":
			return fmt.Sprintf("denied: %s is archived", run.repo.Name)
		case isMove && no.Details["reason"] == "following":
			return fmt.Sprintf("denied: %s follows another server; push there", run.repo.Name)
		case tag && denied && !isMove && m.New == nil:
			return "denied: only repo_admin deletes a tag"
		case tag && denied && isMove && m.New != nil:
			return "a tag is never moved"
		case denied && isMove && m.New == nil && m.Ref == run.repo.DefaultBranch:
			return "the default branch cannot be deleted"
		case denied && isMove && m.New == nil:
			return "protected branch: it cannot be deleted"
		case denied && !isMove:
			return "denied: you have no right to land on " + branch
		// What is left of the conflicts of a branch that stays: the history
		// of a protected one (the push is forced, so no other asks for it).
		case isMove && errors.Is(err, access.ErrConflict) && m.Old != nil && m.New != nil && !tag:
			contains, cerr := c.Store.Contains(ctx, run.repo.Pool, *m.New, *m.Old)
			if cerr == nil && contains {
				return "protected branch: your merge hides its history; run git pull --rebase"
			}
			return "protected branch: no force push"
		case isMove:
			return no.Message
		}
		if !errors.Is(err, context.Canceled) {
			c.Log.Error("push: move", "repo", run.repo.Name, "ref", m.Ref, "cause", err.Error())
		}
		return failedPush(err)
	}()
	return clean(line), messages
}
