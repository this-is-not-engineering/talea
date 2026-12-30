package gitcopy

// The outgoing mirror and follow_switch (events.md, "The switch" and "Phase B:
// one run"). The fetch of a switch is a run of follow.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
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
	pushAtOnce  = 500       // refs in one git push
	pointerIDs  = 500       // git ids in one question to the database
	maxReached  = 256 << 20 // bytes of the list of git rev-list
	maxPushSaid = 1 << 20
)

var lfsTotal = otherTimeout // of the LFS uploads of one run; a test makes it short

// divergedRef is a ref of the forge that somebody else wrote. "" is an absent
// ref.
type divergedRef struct {
	Ref      string `json:"ref"`
	Expected string `json:"expected"`
	Found    string `json:"found"`
}

// mirrorJob is the work of the job of one mirror.
func (im *Importer) mirrorJob(ctx context.Context, j *store.Job) (time.Duration, error) {
	f, err := im.Store.FollowRow(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	if f == nil || f.Direction != "out" || f.State == "stopped" {
		return store.Once, nil
	}
	repo, err := im.Store.RepoByID(ctx, j.Repo)
	switch {
	case errors.Is(err, access.ErrNotFound):
		return store.Once, nil
	case err != nil:
		return 0, err
	case f.State == "switching":
		return followEvery, nil
	case repo.Mode == "removing" || repo.Mode == "deleted" || repo.Mode == "purging":
		return longestWait, nil
	}
	var payload store.MirrorPayload
	if err := json.Unmarshal(j.Payload, &payload); err != nil {
		return 0, fmt.Errorf("%w: the payload of %s: %v", db.ErrUnavailable, j.Key, err)
	}
	x, err := im.following(ctx, j, f)
	if err != nil {
		return 0, err
	}
	if err := im.Store.FollowTried(ctx, j.Repo, f.CreatedAt); err != nil {
		return 0, err
	}
	upTo, err := x.mirrorRun(ctx, repo, payload.Overwrite)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	// Used once: what the forge has after this push was not allowed.
	var p *problem
	if len(payload.Overwrite) > 0 && (err == nil || errors.As(err, &p) && (p.Reason == "diverged" || p.Reason == "refused")) {
		if uerr := im.Store.MirrorUsed(ctx, j); uerr != nil {
			return 0, uerr
		}
	}
	if err == nil {
		return longestWait, im.Store.FollowEnd(ctx, j.Repo, f.CreatedAt, store.FollowOutcome{State: "running", PushedMove: &upTo})
	}
	now, rerr := im.Store.FollowRow(ctx, j.Repo)
	switch {
	case rerr != nil:
		return 0, rerr
	case now == nil || now.CreatedAt != f.CreatedAt || now.State == "stopped":
		return store.Once, nil
	case errors.Is(err, store.ErrImportMode):
		return followEvery, nil
	}
	return x.failed(ctx, err)
}

// forge opens the credential and gives x the address of the forge.
func (x *importRun) forge() (err error) {
	x.url = x.row.URL
	if x.cred, err = x.row.Credential(x.key); err != nil {
		return failure("credential", "the credential cannot be opened: follow_stop, then follow_start with it")
	}
	return nil
}

// forgeRefs gives the branches and tags of the forge and their git ids.
func (x *importRun) forgeRefs(ctx context.Context) (map[string]string, error) {
	refs, err := x.list(ctx)
	var p *problem
	if errors.As(err, &p) && p.Reason == "empty" {
		refs, err = nil, nil
	}
	found := map[string]string{}
	for _, r := range refs {
		found[r.name] = r.id.String()
	}
	return found, err
}

// mirrorRun pushes to the forge what moved here since pushed_move (steps 2 to 9
// of "Phase B: one run"). It gives the move up to which the forge has every move
// then.
func (x *importRun) mirrorRun(ctx context.Context, repo *store.Repo, overwrite []store.Overwrite) (upTo int64, err error) {
	if _, err := x.account(ctx, repo); err != nil {
		return 0, err
	}
	upTo, refs, err := x.Store.MirrorMoves(ctx, x.j.Repo, x.follow.PushedMove)
	if err != nil {
		return 0, err
	}
	here, err := x.Store.RefsNow(ctx, x.j.Repo)
	if err != nil {
		return 0, err
	}
	allowed := map[string]string{}
	for _, o := range overwrite {
		allowed[o.Ref] = o.Found
		if !slices.ContainsFunc(refs, func(m *store.MirrorRef) bool { return m.Ref == o.Ref }) {
			m := &store.MirrorRef{Ref: o.Ref}
			if h, ok := here[o.Ref]; ok {
				m.Want = h.Git.String()
			}
			refs = append(refs, m)
		}
	}
	if len(refs) == 0 {
		return upTo, nil
	}
	if err := x.forge(); err != nil {
		return 0, err
	}
	if err := x.diskFree(); err != nil {
		return 0, err
	}
	ctx, stop := x.watched(ctx)
	defer stop(&err)
	// A repack that prunes waits: git reads the copy during the push.
	defer x.Reading(x.j.Repo)()
	if x.dir, err = x.Open(ctx, x.j.Repo); err != nil {
		return 0, err
	}
	refs, refused, err := x.sendObjects(ctx, repo, refs, here)
	if err != nil {
		return 0, err
	}
	var diverged []divergedRef
	// A second round for what changed on the forge between the two questions.
	for round := 0; len(refs) > 0; round++ {
		found, err := x.forgeRefs(ctx)
		if err != nil {
			return 0, err
		}
		var list []pushRef
		for _, m := range refs {
			f := found[m.Ref]
			ours, ok := allowed[m.Ref]
			// Made and deleted here since pushed_move.
			gone := m.Want == "" && m.Known && m.Expect == ""
			switch {
			case f == m.Want:
			case ok && ours == f:
				list = append(list, pushRef{m, f})
			case gone && x.follow.PushedMove > 0 && !m.Given[f]:
				// What is there is not from here.
			// At 0, after a removal too, the forge can have an id that no move
			// here names: a person decides. Not for a ref deleted since the run
			// before, which this server pushed itself: one refused ref keeps
			// pushed_move at 0 for good.
			// shortcut: a move has the server's time, a run the database's; a
			// skew between them shifts which deletes count as new.
			case m.Known && f == m.Expect,
				m.Given[f] && !(gone && x.follow.PushedMove == 0 && (x.follow.LastTryAt == 0 || m.At <= x.follow.LastTryAt)):
				list = append(list, pushRef{m, f})
			default:
				diverged = append(diverged, divergedRef{m.Ref, m.Expect, f})
			}
		}
		stale, no, err := x.push(ctx, list)
		if err != nil {
			return 0, err
		}
		refused = append(refused, no...)
		refs = nil
		for _, s := range stale {
			if round == 0 {
				refs = append(refs, s.MirrorRef)
			} else {
				diverged = append(diverged, divergedRef{s.Ref, s.Expect, s.found})
			}
		}
	}
	switch {
	case len(diverged) > 0:
		p := failure("diverged", "%d refs of the forge were written by someone else", len(diverged))
		p.Diverged, p.Refused = diverged, refused
		return 0, p
	case len(refused) > 0:
		p := failure("refused", "the forge refused %d refs: %s", len(refused), refused[0].Reason)
		p.Refused = refused
		return 0, p
	}
	return upTo, nil
}

// pushRef is one ref of a push: found is what the forge has, and the lease.
type pushRef struct {
	*store.MirrorRef
	found string
}

// push sends the refs, deletions first, so that feat can become feat/x. stale
// are those that the forge changed meanwhile.
func (x *importRun) push(ctx context.Context, list []pushRef) (stale []pushRef, refused []refusedRef, err error) {
	for _, deletions := range []bool{true, false} {
		part := slices.DeleteFunc(slices.Clone(list), func(p pushRef) bool { return (p.Want == "") != deletions })
		for some := range slices.Chunk(part, pushAtOnce) {
			// The mode once more, before each push.
			repo, err := x.Store.RepoByID(ctx, x.j.Repo)
			if err != nil {
				return nil, nil, err
			}
			if repo.Mode == "removing" || repo.Mode == "deleted" || repo.Mode == "purging" {
				return nil, nil, fmt.Errorf("%w: %s", store.ErrImportMode, repo.Mode)
			}
			args := []string{"push", "--porcelain", "--no-verify"}
			for _, p := range some {
				args = append(args, "--force-with-lease="+p.Ref+":"+p.found)
			}
			args = append(args, x.url)
			for _, p := range some {
				args = append(args, p.Want+":"+p.Ref)
			}
			var out bytes.Buffer
			pushed := x.network(ctx, Command{GitDir: x.dir, Args: args, Stdout: &out, MaxOutput: maxPushSaid, Timeout: otherTimeout})
			said := map[string][2]string{} // the flag and the summary of each ref
			for line := range strings.Lines(out.String()) {
				if f := strings.SplitN(strings.TrimSuffix(line, "\n"), "\t", 3); len(f) == 3 && len(f[0]) == 1 {
					said[f[1][strings.LastIndexByte(f[1], ':')+1:]] = [2]string{f[0], f[2]}
				}
			}
			for _, p := range some {
				s, ok := said[p.Ref]
				switch {
				case !ok && pushed != nil:
					return nil, nil, pushed
				case !ok:
					return nil, nil, failure("unreachable", "the forge said nothing about %s", p.Ref)
				case s[0] != "!":
				case strings.Contains(s[1], "stale info"):
					stale = append(stale, p)
				default:
					refused = append(refused, refusedRef{p.Ref, x.safe(s[1])})
				}
			}
		}
	}
	return stale, refused, ctx.Err()
}

// sendObjects uploads the LFS objects that the new changesets point to: the
// forge refuses a push without them (step 4). It gives the refs to push; those
// that reach an object which the forge did not take are in held.
func (x *importRun) sendObjects(ctx context.Context, repo *store.Repo, refs []*store.MirrorRef, here map[string]store.RefNow) (push []*store.MirrorRef, held []refusedRef, err error) {
	has, err := x.Store.HasObjects(ctx, x.j.Repo)
	if err != nil || !has {
		return refs, nil, err
	}
	// What the forge had is not walked.
	var wants, had []string
	moved := map[string]bool{}
	for _, m := range refs {
		moved[m.Ref] = true
		if m.Want != "" {
			wants = append(wants, m.Want)
		}
		if x.follow.PushedMove > 0 && m.Expect != "" {
			had = append(had, "^"+m.Expect)
		}
	}
	if x.follow.PushedMove > 0 {
		for name, h := range here {
			if !moved[name] {
				had = append(had, "^"+h.Git.String())
			}
		}
	}
	list, err := x.pointed(ctx, append(slices.Clip(wants), had...))
	if err != nil || len(list) == 0 {
		return refs, nil, err
	}
	// The .lfsconfig of the default branch can name another server.
	var head []sourceRef
	if h, ok := here[repo.DefaultBranch]; ok {
		head = []sourceRef{{repo.DefaultBranch, h.Git}}
	}
	forge, err := x.lfsSource(ctx, head)
	if err != nil || forge == nil {
		return refs, nil, err
	}
	defer forge.http.CloseIdleConnections()
	// The limit on silence alone would let a slow forge hold the job worker.
	upload, stop := context.WithTimeout(ctx, lfsTotal)
	defer stop()
	no := map[format.ID]string{} // the objects that the forge did not take
	// shortcut: one upload at a time; eight, as for a download, if mirrors with
	// many objects are slow.
	for some := range slices.Chunk(list, lfsAsk) {
		if err := forge.send(upload, some, no); err != nil {
			if ctx.Err() == nil && upload.Err() != nil {
				err = failure("limit", "the LFS uploads took more than %s", lfsTotal)
			}
			return nil, nil, err
		}
	}
	if len(no) == 0 {
		return refs, nil, nil
	}
	// shortcut: a held ref ends no later walk, so each walks all that was not
	// on the forge (after a removal: all history); share the walks if a mirror
	// with many refused refs is slow.
	for _, m := range refs {
		if m.Want == "" {
			push = append(push, m)
			continue
		}
		objects, err := x.pointed(ctx, append([]string{m.Want}, had...))
		if err != nil {
			return nil, nil, err
		}
		i := slices.IndexFunc(objects, func(o store.MissingObject) bool { return no[o.OID] != "" })
		if i < 0 {
			push = append(push, m)
			had = append(had, "^"+m.Want) // the next walk ends here
			continue
		}
		held = append(held, refusedRef{m.Ref, fmt.Sprintf("LFS object %s: %s", objects[i].OID, no[objects[i].OID])})
	}
	return push, held, nil
}

// pointed gives the LFS objects that are named by pointers which git reaches
// from revs; "^id" ends the walk there.
func (x *importRun) pointed(ctx context.Context, revs []string) ([]store.MissingObject, error) {
	in := strings.NewReader(strings.Join(revs, "\n") + "\n")
	var out bytes.Buffer
	if err := Run(ctx, Command{GitDir: x.dir, Args: []string{"rev-list", "--objects", "--no-object-names",
		"--filter=blob:limit=1024", "--ignore-missing", "--stdin"}, Stdin: in, Stdout: &out, MaxOutput: maxReached,
		Timeout: otherTimeout}); err != nil {
		return nil, err
	}
	var ids []format.GitID
	for line := range strings.Lines(out.String()) {
		var id format.GitID
		if id.UnmarshalText([]byte(strings.TrimSuffix(line, "\n"))) == nil {
			ids = append(ids, id)
		}
	}
	var list []store.MissingObject
	seen := map[format.ID]bool{}
	for some := range slices.Chunk(ids, pointerIDs) {
		objects, err := x.Store.PointedObjects(ctx, x.j.Repo, some)
		if err != nil {
			return nil, err
		}
		for _, o := range objects {
			if !seen[o.OID] {
				seen[o.OID] = true
				list = append(list, o)
			}
		}
	}
	return list, nil
}

// refusedBy is the reason for an HTTP status of the batch API of the forge.
func refusedBy(status int) error {
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return failure("credential", "the LFS server of the forge answered %d", status)
	// Not implemented, storage full, over a quota: another try ends the same, and
	// the refs without LFS objects can go.
	case status == http.StatusNotImplemented || status == http.StatusInsufficientStorage || status == 509:
		return failure("refused", "the LFS server of the forge answered %d", status)
	case status == 0 || status >= 500 || status == http.StatusTooManyRequests:
		return failure("unreachable", "the LFS server of the forge gave no answer, or %d", status)
	}
	return failure("refused", "the LFS server of the forge answered %d", status)
}

// isRefused is err if the forge refused one thing, which leaves the rest.
func isRefused(err error) (*problem, bool) {
	var p *problem
	return p, errors.As(err, &p) && p.Reason == "refused"
}

// send uploads the objects of one batch that the forge does not have. Those
// that it does not take go into no, with why.
func (s *lfsSource) send(ctx context.Context, list []store.MissingObject, no map[format.ID]string) error {
	answer, status, err := s.ask(ctx, "upload", list)
	if err == nil {
		err = refusedBy(status)
	}
	if p, ok := isRefused(err); ok {
		for _, o := range list {
			no[o.OID] = p.Text
		}
		return nil
	}
	if err != nil {
		return err
	}
	byID := map[string]lfsAnswer{}
	for _, a := range answer {
		byID[a.OID] = a
	}
	for _, o := range list {
		a, ok := byID[o.OID.String()]
		switch {
		case !ok:
			no[o.OID] = "the forge did not answer for it"
		case a.Error != nil:
			// The code: a message can be empty, and "" in no means taken.
			no[o.OID] = fmt.Sprintf("%d %s", a.Error.Code, s.x.safe(a.Error.Message))
		default:
			if err := s.put(ctx, o, a); err != nil {
				p, ok := isRefused(err)
				if !ok {
					return err
				}
				no[o.OID] = p.Text
			}
		}
	}
	return nil
}

// put uploads one object, if the forge asks for it.
func (s *lfsSource) put(ctx context.Context, o store.MissingObject, a lfsAnswer) error {
	link, ok := a.Actions["upload"]
	if !ok {
		return nil // the forge has it
	}
	var size int64
	open := func() (io.ReadCloser, error) {
		file, n, err := s.x.Store.OpenContent(ctx, s.x.j.Repo, s.pool, o.OID)
		size = n
		return file, err
	}
	// For the size; upload opens its own.
	file, err := open()
	if errors.Is(err, store.ErrBlocked) {
		return nil
	}
	if err != nil {
		return err
	}
	file.Close()
	if err := s.upload(ctx, "PUT", link, "application/octet-stream", size, open); err != nil {
		return err
	}
	verify, ok := a.Actions["verify"]
	if !ok {
		return nil
	}
	body, err := json.Marshal(lfsObject{a.OID, size})
	if err != nil {
		return err
	}
	return s.upload(ctx, "POST", verify, lfsType, int64(len(body)),
		func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil })
}

// upload sends one body to a link of the forge. open gives the body from its
// start, again after a redirect.
func (s *lfsSource) upload(ctx context.Context, method string, link lfsAction, kind string, size int64, open func() (io.ReadCloser, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A forge that stops taking is cut.
	quietly := time.AfterFunc(quiet, cancel)
	defer quietly.Stop()
	r, err := http.NewRequestWithContext(ctx, method, link.Href, http.NoBody)
	if err != nil || r.URL.Scheme != "https" {
		return failure("refused", "the LFS server of the forge gave a link that is not https")
	}
	if size > 0 {
		r.GetBody = func() (io.ReadCloser, error) {
			body, err := open()
			if err != nil {
				return nil, err
			}
			return struct {
				io.Reader
				io.Closer
			}{&alive{body, quietly}, body}, nil
		}
		if r.Body, err = r.GetBody(); err != nil {
			return err
		}
	}
	r.ContentLength = size
	r.Header.Set("Content-Type", kind)
	if method == "POST" {
		r.Header.Set("Accept", lfsType)
	}
	for name, value := range link.Header {
		r.Header.Set(name, value)
	}
	s.credential(r.Header, r.URL.Host)
	res, err := s.http.Do(r)
	if err != nil {
		return noAnswer(err)
	}
	res.Body.Close()
	// A link is signed for a time: its 401 or 403 says nothing about the credential.
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return failure("refused", "the LFS server of the forge answered %d to a link", res.StatusCode)
	}
	return refusedBy(res.StatusCode)
}

// noAnswer is the reason for a request of an upload that got no answer.
func noAnswer(err error) error {
	if errors.Is(err, ErrAddress) {
		return failure("address", "the LFS server of the forge is at an address that is not allowed")
	}
	return refusedBy(0)
}

// switchJob is the work of the job of follow_switch. Each try starts at step 1.
func (im *Importer) switchJob(ctx context.Context, j *store.Job) (time.Duration, error) {
	var p store.SwitchPayload
	if err := json.Unmarshal(j.Payload, &p); err != nil {
		return 0, fmt.Errorf("%w: the payload of %s: %v", db.ErrUnavailable, j.Key, err)
	}
	f, err := im.Store.FollowRow(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	if f == nil || f.Direction == p.Direction {
		return store.Once, nil
	}
	repo, err := im.Store.RepoByID(ctx, j.Repo)
	switch {
	case errors.Is(err, access.ErrNotFound):
		return store.Once, nil
	case err != nil:
		return 0, err
	case repo.Mode == "deleted" || repo.Mode == "purging":
		return store.Once, nil
	case repo.Mode == "removing":
		return followEvery, nil
	}
	giveUp := func(why *problem) (time.Duration, error) {
		b, err := problemJSON(why)
		if err != nil {
			return 0, err
		}
		return store.Once, im.Store.SwitchGiveUp(ctx, j.Repo, f.Principal, f.CreatedAt, b)
	}
	// A removal stops a follow, and with it the switch.
	stopped := failure("stopped", "the follow was stopped during the switch")
	if f.State != "switching" {
		return giveUp(stopped)
	}
	// repo_set can archive it during a switch; no step works then.
	if repo.Mode == "archived" {
		return giveUp(failure("denied", "the repository is archived"))
	}
	x, err := im.following(ctx, j, f)
	if err != nil {
		return 0, err
	}
	defer im.cleanup(ctx, j.Repo, nil)
	if p.Direction == "out" {
		err = x.switchOut(ctx, repo, p)
	} else {
		err = x.switchIn(ctx, repo, p)
	}
	switch {
	case err == nil:
		return store.Once, nil
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case errors.Is(err, errNotContained):
		return giveUp(failure("not_contained", "commits or tags exist only here"))
	case errors.Is(err, store.ErrImportStopped), errors.Is(err, store.ErrImportMode):
		now, rerr := im.Store.FollowRow(ctx, j.Repo)
		if rerr != nil {
			return 0, rerr
		}
		if now == nil || now.CreatedAt != f.CreatedAt {
			return store.Once, nil
		}
		if now.State != "switching" {
			return giveUp(stopped)
		}
		return 0, err // another worker has the job, or a removal began: again
	}
	why, ok := reasonOf(err)
	if !ok {
		return 0, err
	}
	return giveUp(why)
}

// switchOut is "To this server".
func (x *importRun) switchOut(ctx context.Context, repo *store.Repo, p store.SwitchPayload) error {
	if p.Credential != nil {
		x.follow.SetCredential(p.Credential)
	}
	// Step 1: all that the forge has.
	if err := x.followRun(ctx, repo); err != nil {
		return err
	}
	moveNo, err := x.Store.MoveNo(ctx, x.j.Repo)
	if err != nil {
		return err
	}
	// Step 2: the forge's write service takes the credential; nothing changes.
	var out bytes.Buffer
	if err := x.network(ctx, Command{GitDir: x.dir, Args: []string{"push", "--dry-run", "--force", "--no-verify", "--porcelain", x.url, ":"},
		Stdout: &out, MaxOutput: maxRefList, Timeout: otherTimeout}); err != nil {
		return err
	}
	// Step 3.
	skipped := x.skippedNow()
	if err := x.same(ctx, x.report.Skipped, "behind", "the forge has changed since it was read: somebody still writes there"); err != nil {
		return err
	}
	list, err := json.Marshal(skipped)
	if err != nil {
		return err
	}
	return x.switched(ctx, repo, moveNo, p, list, "behind")
}

// switchIn is "Back to the forge".
func (x *importRun) switchIn(ctx context.Context, repo *store.Repo, p store.SwitchPayload) error {
	if p.Credential != nil {
		x.follow.SetCredential(p.Credential)
	}
	caller, err := x.account(ctx, repo)
	if err != nil {
		return err
	}
	// Step 1: no move can start here from now on.
	if err := x.Store.SwitchFollowing(ctx, x.j, caller.Principal, x.follow.CreatedAt, x.epoch); err != nil {
		return err
	}
	fault.Point("follow.mode_set")
	// Step 2: the forge gets the last of it.
	if err := x.Sync(ctx, x.j.Repo, math.MaxInt64); err != nil {
		return err
	}
	if _, err := x.mirrorRun(ctx, repo, nil); err != nil {
		return err
	}
	moveNo, err := x.Store.MoveNo(ctx, x.j.Repo)
	if err != nil {
		return err
	}
	var skipped []skippedRef
	if err := json.Unmarshal(x.follow.Skipped, &skipped); err != nil {
		return fmt.Errorf("%w: follows.skipped: %v", db.ErrUnavailable, err)
	}
	if err := x.forge(); err != nil {
		return err
	}
	if err := x.same(ctx, skipped, "diverged", "the forge and this repository differ"); err != nil {
		return err
	}
	return x.switched(ctx, repo, moveNo, p, nil, "diverged")
}

// switched is the last step of a switch.
func (x *importRun) switched(ctx context.Context, repo *store.Repo, moveNo int64, p store.SwitchPayload, skipped []byte, reason string) error {
	caller, err := x.account(ctx, repo)
	if err != nil {
		return err
	}
	fault.Point("follow.compared")
	err = x.Store.SwitchDone(ctx, x.j, caller.Principal, x.follow.CreatedAt, x.epoch, moveNo, p, skipped)
	if errors.Is(err, store.ErrStillWritten) {
		return failure(reason, "%v", err)
	}
	return err
}

// same compares the branches and tags of the forge with those here, without the
// ones that cannot be held here. An error of this reason lists what differs.
func (x *importRun) same(ctx context.Context, skipped []skippedRef, reason, text string) error {
	found, err := x.forgeRefs(ctx)
	if err != nil {
		return err
	}
	now, err := x.Store.RefsNow(ctx, x.j.Repo)
	if err != nil {
		return err
	}
	here := map[string]string{}
	for name, h := range now {
		here[name] = h.Git.String()
	}
	for _, s := range skipped {
		delete(found, s.Ref)
		delete(here, s.Ref)
	}
	var differ []string
	for name, id := range found {
		if here[name] != id && format.CheckRefName(name) == nil {
			differ = append(differ, name)
		}
	}
	for name := range here {
		if _, ok := found[name]; !ok {
			differ = append(differ, name)
		}
	}
	if len(differ) == 0 {
		return nil
	}
	slices.Sort(differ)
	p := failure(reason, "%s", text)
	p.Refs = differ
	return p
}
