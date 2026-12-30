package gitcopy

// PreReceive (git-side.md, "Step by step", 4): the checks on a push while its
// objects are still in the quarantine of git, and their conversion.

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	maxCommands  = 10_000
	pushBatch    = 500
	objectCharge = 4 << 10 // the least that one object counts for upload_bytes_per_day
)

// Variables only for the tests.
var maxUnpacked int64 = 8 << 30

// maxDiff bounds the paths of one commit: more do not fit a changeset.
var maxDiff int64 = format.MaxChangesBytes

var quarantineName = regexp.MustCompile(`^tmp_objdir-incoming-[A-Za-z0-9]{6}$`)

// pushedKept is one command that PreReceive took, and what it found out.
type pushedKept struct {
	pushCommand
	new   format.GitID // zero: a deletion
	id    format.ID    // the changeset or the tag of new
	head  format.ID    // the changeset that new leads to
	fault string       // why this ref will not move, whatever the others do
}

// nameFault says why a pushed name cannot succeed.
func nameFault(cmd pushCommand) string {
	name := cmd.Ref
	if branch, ok := strings.CutPrefix(cmd.Ref, "refs/for/"); ok {
		if isZero(cmd.New) {
			return "refs/for/<branch> cannot delete a branch"
		}
		name = "refs/heads/" + branch
	} else if !strings.HasPrefix(cmd.Ref, "refs/heads/") && !strings.HasPrefix(cmd.Ref, "refs/tags/") {
		return "only branches, tags and refs/for/<branch> can be pushed"
	}
	if format.CheckRefName(name) != nil {
		return "this is not a valid name"
	}
	return ""
}

func (c *Copies) checkPush(ctx context.Context, run *pushRun, in preReceiveRequest) error {
	if len(in.Commands) > maxCommands {
		return refused("a push takes at most %d refs", maxCommands)
	}
	var kept []pushedKept
	var names []string
	ok, sends := 0, false
	for _, cmd := range in.Commands {
		if !isOID(cmd.Old) || !isOID(cmd.New) {
			return errors.New("pre-receive: a command without an id")
		}
		k := pushedKept{pushCommand: cmd, fault: nameFault(cmd)}
		hex.Decode(k.new[:], []byte(cmd.New))
		if k.fault == "" {
			ok++
			sends = sends || !isZero(cmd.New)
		} else {
			names = append(names, clean(cmd.Ref)+": "+k.fault)
		}
		kept = append(kept, k)
	}
	if ok == 0 {
		return &Refused{Line: "nothing in this push can succeed", More: names}
	}
	if sends {
		if err := c.takeObjects(ctx, run, in.Quarantine, kept); err != nil {
			return pushFault(run, err)
		}
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	run.kept, run.state = kept, "accepted"
	fault.Point("push.accepted")
	return nil
}

// pushFault gives the text for what a conversion refused.
func pushFault(run *pushRun, err error) error {
	var no *Refused
	var removed *store.RemovedError
	switch {
	case errors.As(err, &no):
		return no
	case errors.As(err, &removed):
		return refused("%s", removed.Error())
	case errors.Is(err, format.ErrInvalid), errors.Is(err, format.ErrTooLarge):
		text := err.Error()
		if i := strings.Index(text, "missing object "); i >= 0 {
			if run.shallow {
				return refused("Your clone is shallow. Run: git fetch --unshallow")
			}
			return refused("%s", text[i:])
		}
		return refused("%s", text)
	}
	return err
}

// takeObjects is steps 4.2 to 4.9 for a push that brings or names commits.
func (c *Copies) takeObjects(ctx context.Context, run *pushRun, name string, kept []pushedKept) error {
	if !quarantineName.MatchString(name) {
		return errors.New("pre-receive: the quarantine has a strange name")
	}
	repo := run.repo.Access.ID
	quarantine := filepath.Join(run.dir, "objects", name)
	stage, err := c.stage(quarantine, filepath.Join(run.dir, "objects"))
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	sent, added, pack, err := pushedObjects(ctx, stage, quarantine, run.sent)
	if err != nil {
		return err
	}
	if err := c.weigh(ctx, run, stage, sent); err != nil {
		return err
	}
	brought := make(map[format.GitID]bool, len(sent))
	for _, id := range sent {
		brought[id] = true
	}
	var tips []format.GitID
	for _, k := range kept {
		if k.fault == "" && !isZero(k.New) {
			tips = append(tips, k.new)
		}
	}
	// Git added the one list to complete a pack of differences, and the client
	// only named the other: it must be allowed to see each, before anything is
	// said about it.
	if err := c.allowed(ctx, repo, brought, append(added, tips...)); err != nil {
		return err
	}
	heads, err := commitsOf(ctx, stage, tips)
	if err != nil {
		return err
	}
	if err := c.oldHistory(ctx, stage, repo, run.repo.Pool, kept, heads); err != nil {
		return err
	}
	fresh, err := c.newCommits(ctx, stage, repo, heads)
	if err != nil {
		return err
	}
	if err := c.checkAuthors(ctx, run, stage, brought, fresh); err != nil {
		return err
	}
	if err := c.pushPointers(ctx, repo, stage, fresh); err != nil {
		var no *Refused
		if errors.As(err, &no) {
			// It names paths: the caller must be allowed to see all of them,
			// with a scope or without.
			if hidden := c.checkNamed(ctx, run, stage, brought, fresh); hidden != nil {
				return hidden
			}
		}
		return err
	}
	ids, report, err := Convert(ctx, c.Store, repo, stage, sent, tips, ConvertOptions{Workers: 1, Batch: pushBatch})
	if err != nil {
		return err
	}
	var made, last []format.ID
	var reviews []store.Review
	for _, id := range fresh {
		if n, ok := ids[id]; ok {
			made = append(made, n)
		}
	}
	for i := range kept {
		k := &kept[i]
		if k.fault != "" || isZero(k.New) {
			continue
		}
		head, ok := heads[k.new]
		if !ok || slices.Contains(report.Skipped, k.new) {
			k.fault = "a tag must lead to a commit"
			continue
		}
		k.id, k.head = ids[k.new], ids[head]
		last = append(last, k.head)
		if branch, ok := strings.CutPrefix(k.Ref, "refs/for/"); ok {
			reviews = append(reviews, store.Review{Head: k.head, Branch: "refs/heads/" + branch})
		}
	}
	if err := c.Store.Pushed(ctx, repo, run.caller, made, last, reviews); err != nil {
		return err
	}

	// Git keeps a pack that it has already, with its old time: no repack may
	// prune it before the refs are set.
	if pack != "" {
		if _, err := os.Stat(filepath.Join(run.dir, "objects", "pack", pack)); err == nil {
			wait, cancel := context.WithTimeout(ctx, bringWait)
			defer cancel()
			release, err := c.Maintenance(wait, repo)
			if err != nil {
				return refused(busyText)
			}
			run.mu.Lock()
			run.release = release
			run.mu.Unlock()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// stage is a git directory that reads the quarantine and the copy: git's
// programs and Convert then find every object of the push.
func (c *Copies) stage(quarantine, objects string) (string, error) {
	tmp := filepath.Join(c.DataDir, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return "", unavailable(err)
	}
	dir, err := os.MkdirTemp(tmp, "push-")
	if err != nil {
		return "", unavailable(err)
	}
	err = errors.Join(
		os.MkdirAll(filepath.Join(dir, "objects", "info"), 0o700),
		os.Mkdir(filepath.Join(dir, "refs"), 0o700),
		os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600),
		os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(quarantine+"\n"+objects+"\n"), 0o600))
	if err != nil {
		os.RemoveAll(dir)
		return "", unavailable(err)
	}
	return dir, nil
}

// pushedObjects lists the pack of a quarantine by offset. The first count of
// them came from the client, git added the others. pack is the file name.
func pushedObjects(ctx context.Context, stage, quarantine string, count uint32) (sent, added []format.GitID, pack string, err error) {
	found, err := filepath.Glob(filepath.Join(quarantine, "pack", "*.idx"))
	if err != nil || len(found) == 0 { // an empty pack leaves no file
		return nil, nil, "", err
	}
	if len(found) > 1 {
		return nil, nil, "", errors.New("pre-receive: the quarantine has two packs")
	}
	index, err := os.Open(found[0])
	if err != nil {
		return nil, nil, "", unavailable(err)
	}
	defer index.Close()
	var out bytes.Buffer
	if err := Run(ctx, Command{GitDir: stage, Args: []string{"show-index"}, Stdin: index, Stdout: &out}); err != nil {
		return nil, nil, "", err
	}
	type object struct {
		at int64
		id format.GitID
	}
	var all []object
	for line := range strings.Lines(out.String()) {
		f := strings.Fields(line)
		if len(f) < 2 {
			return nil, nil, "", errors.New("pre-receive: a strange line of show-index")
		}
		var o object
		if o.at, err = strconv.ParseInt(f[0], 10, 64); err == nil {
			err = o.id.UnmarshalText([]byte(f[1]))
		}
		if err != nil {
			return nil, nil, "", err
		}
		all = append(all, o)
	}
	slices.SortFunc(all, func(a, b object) int { return cmp.Compare(a.at, b.at) })
	for i, o := range all {
		if i < int(count) {
			sent = append(sent, o.id)
		} else {
			added = append(added, o.id)
		}
	}
	return sent, added, strings.TrimSuffix(filepath.Base(found[0]), ".idx") + ".pack", nil
}

// batchCheck asks git about each name; an answer of two words is "missing".
func batchCheck(ctx context.Context, stage string, names []string) ([][]string, error) {
	var out bytes.Buffer
	if err := Run(ctx, Command{GitDir: stage, Args: []string{"cat-file", "--batch-check"},
		Env: []string{"GIT_NO_REPLACE_OBJECTS=1"}, Stdin: strings.NewReader(strings.Join(names, "\n") + "\n"), Stdout: &out}); err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != len(names) {
		return nil, unavailable(errors.New("cat-file answered too little"))
	}
	answers := make([][]string, len(lines))
	for i, line := range lines {
		answers[i] = strings.Fields(line)
	}
	return answers, nil
}

// weigh refuses a push that is too large, and counts its bytes for the caller.
func (c *Copies) weigh(ctx context.Context, run *pushRun, stage string, sent []format.GitID) error {
	if len(sent) == 0 {
		return nil
	}
	names := make([]string, len(sent))
	for i, id := range sent {
		names[i] = id.String()
	}
	answers, err := batchCheck(ctx, stage, names)
	if err != nil {
		return err
	}
	var all, charge int64
	for i, a := range answers {
		if len(a) != 3 {
			return missingObject(sent[i])
		}
		size, err := strconv.ParseInt(a[2], 10, 64)
		if err != nil {
			return unavailable(err)
		}
		if a[1] == "blob" && size > store.MaxContent {
			return &Refused{Line: fmt.Sprintf("the file with the id %s has %d bytes; a file has at most %d", sent[i], size, store.MaxContent),
				More: []string{"Track it with Git LFS."}}
		}
		all += size
		charge += max(size, objectCharge)
	}
	if all > maxUnpacked {
		return refused("This push unpacks to more than 8 GiB. Push older commits first, or use an import.")
	}
	const name = "upload_bytes_per_day"
	budgets, err := c.budgets(ctx, run.caller, run.r, name)
	if err != nil {
		return err
	}
	if _, ok := c.Limiter.Take(name, budgets, charge); !ok {
		db.GitRefused.Add(1, "limit")
		return refused("too many bytes uploaded today; try again tomorrow")
	}
	return nil
}

// commitsOf gives the commit that each tip leads to. A tip that leads to none
// is left out.
func commitsOf(ctx context.Context, stage string, tips []format.GitID) (map[format.GitID]format.GitID, error) {
	out := map[format.GitID]format.GitID{}
	if len(tips) == 0 {
		return out, nil
	}
	names := make([]string, len(tips))
	for i, id := range tips {
		names[i] = id.String() + "^{commit}"
	}
	answers, err := batchCheck(ctx, stage, names)
	if err != nil {
		return nil, err
	}
	for i, a := range answers {
		var id format.GitID
		if len(a) == 3 && a[1] == "commit" && id.UnmarshalText([]byte(a[0])) == nil {
			out[tips[i]] = id
		}
	}
	return out, nil
}

// newCommits are those below the heads that the repository does not have yet.
func (c *Copies) newCommits(ctx context.Context, stage string, repo format.RowID, heads map[format.GitID]format.GitID) ([]format.GitID, error) {
	if len(heads) == 0 {
		return nil, nil
	}
	now, err := c.Store.RefsNow(ctx, repo)
	if err != nil {
		return nil, err
	}
	var ask strings.Builder
	for _, id := range heads {
		ask.WriteString(id.String() + "\n")
	}
	for _, ref := range now {
		ask.WriteString("^" + ref.Under.String() + "\n")
	}
	var out bytes.Buffer
	if err := Run(ctx, Command{GitDir: stage, Args: []string{"rev-list", "--ignore-missing", "--stdin"},
		Env: []string{"GIT_NO_REPLACE_OBJECTS=1"}, Stdin: strings.NewReader(ask.String()), Stdout: &out}); err != nil {
		return nil, err
	}
	var listed []format.GitID
	for line := range strings.Lines(out.String()) {
		var id format.GitID
		if err := id.UnmarshalText([]byte(strings.TrimSuffix(line, "\n"))); err != nil {
			return nil, unavailable(err)
		}
		listed = append(listed, id)
	}
	have, err := c.Store.Reachable(ctx, repo, listed)
	if err != nil {
		return nil, err
	}
	var fresh []format.GitID
	for i, id := range listed {
		if !have[i] {
			fresh = append(fresh, id)
		}
	}
	return fresh, nil
}

// checkAuthors is step 4.6: the right to bring new commits, their committer
// (access.md, "Emails and SSH keys") and the paths of the token.
func (c *Copies) checkAuthors(ctx context.Context, run *pushRun, stage string, brought map[format.GitID]bool, fresh []format.GitID) error {
	if len(fresh) == 0 {
		return nil
	}
	caller, repo := run.caller, run.repo
	var may access.Answer
	var allowed func(string) bool
	var account string
	var source *store.Repo // of a fork, if the caller reads it
	if err := c.view(ctx, func(tx *sql.Tx) (err error) {
		if may, err = access.May(ctx, tx, caller, access.Ask{Right: "write"}, &repo.Access); err != nil {
			return err
		}
		if allowed, err = access.PushCommitters(ctx, tx, caller, &repo.Access); err != nil {
			return err
		}
		if account, err = access.AccountName(ctx, tx, caller.Principal); err != nil {
			return err
		}
		source = nil
		if from := repo.Access.ForkedFrom; from != nil {
			s, err := store.FindRepo(ctx, tx, from.String())
			if errors.Is(err, access.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			read, err := access.May(ctx, tx, caller, access.Ask{Right: "read"}, &s.Access)
			if read == access.Yes {
				source = s
			}
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	if may != access.Yes {
		return refused("denied: you may read %s, but not push to it", repo.Name)
	}
	shown := make([]bool, len(fresh))
	if source != nil {
		var err error
		if shown, err = c.Store.Reachable(ctx, source.Access.ID, fresh); err != nil {
			return err
		}
	}
	git, err := openObjects(ctx, stage)
	if err != nil {
		return err
	}
	defer git.close()
	// The refusal of a path names what is inside a tree, also inside one that the
	// new commit only names: all of that is asked for first.
	if len(caller.Layers) > 0 {
		if err := c.checkNamed(ctx, run, stage, brought, fresh); err != nil {
			return err
		}
	}
	for i, id := range fresh {
		// The client only named it and may not see it: Convert refuses it, and
		// no answer may say anything about it before.
		if !brought[id] && !shown[i] {
			continue
		}
		_, raw, err := git.read(id, "commit", maxCommit)
		if err != nil {
			return err
		}
		_, parents, tail, err := format.SplitCommit(raw)
		if err != nil {
			return fmt.Errorf("commit %s: %w", id, err)
		}
		if email := committerOf(tail); !shown[i] && !allowed(email) {
			return &Refused{
				Line: clean(fmt.Sprintf("Commit %s has the committer %s, which is not an address of %s.", id.String()[:7], email, account)),
				More: []string{"Run: git config user.email <your address>", "     git rebase --force-rebase <remote>/<branch>"},
			}
		}
		if len(caller.Layers) > 0 {
			if err := c.checkPaths(ctx, run, stage, id, len(parents) > 1); err != nil {
				return err
			}
		}
	}
	return nil
}

// allowed is the origin rule for objects of a push: each was brought, or the
// repository may show it (git-side.md, step 4.4).
func (c *Copies) allowed(ctx context.Context, repo format.RowID, brought map[format.GitID]bool, ids []format.GitID) error {
	named := slices.DeleteFunc(slices.Clone(ids), func(id format.GitID) bool { return brought[id] })
	if len(named) == 0 {
		return nil
	}
	ok, err := c.Store.Reachable(ctx, repo, named)
	if err != nil {
		return err
	}
	if i := slices.Index(ok, false); i >= 0 {
		return missingObject(named[i])
	}
	return nil
}

// checkNamed asks allowed about every commit, directory and file of the new
// commits.
func (c *Copies) checkNamed(ctx context.Context, run *pushRun, stage string, brought map[format.GitID]bool, fresh []format.GitID) error {
	now, err := c.Store.RefsNow(ctx, run.repo.Access.ID)
	if err != nil {
		return err
	}
	var ask strings.Builder
	for _, id := range fresh {
		ask.WriteString(id.String() + "\n")
	}
	for _, ref := range now {
		ask.WriteString("^" + ref.Under.String() + "\n")
	}
	var out bytes.Buffer
	if err := Run(ctx, Command{GitDir: stage, Args: []string{"rev-list", "--objects", "--no-object-names", "--ignore-missing", "--stdin"},
		Env: []string{"GIT_NO_REPLACE_OBJECTS=1"}, Stdin: strings.NewReader(ask.String()), Stdout: &out}); err != nil {
		return err
	}
	var ids []format.GitID
	for line := range strings.Lines(out.String()) {
		var id format.GitID
		if err := id.UnmarshalText([]byte(strings.TrimSuffix(line, "\n"))); err != nil {
			return unavailable(err)
		}
		ids = append(ids, id)
	}
	return c.allowed(ctx, run.repo.Access.ID, brought, ids)
}

// committerOf is the address in the committer line of a commit.
func committerOf(tail []byte) string {
	head, _, _ := bytes.Cut(tail, []byte("\n\n"))
	_, line, _ := bytes.Cut(head, []byte("\ncommitter "))
	line, _, _ = bytes.Cut(line, []byte("\n"))
	open, end := bytes.LastIndexByte(line, '<'), bytes.LastIndexByte(line, '>')
	if open < 0 || end < open {
		return ""
	}
	return string(line[open+1 : end])
}

// checkPaths asks the token about each path that a new commit changes. In a
// merge a path counts only if it differs from every parent.
//
// shortcut: one git process for each commit of a token with a scope. One
// diff-tree that stays open when such pushes get long.
func (c *Copies) checkPaths(ctx context.Context, run *pushRun, stage string, id format.GitID, merge bool) error {
	args := []string{"diff-tree", "-r", "--root", "--no-commit-id", "--name-only", "--no-renames", "-z"}
	if merge {
		args = append(args, "-c")
	}
	var out bytes.Buffer
	if err := Run(ctx, Command{GitDir: stage, Args: append(args, id.String()),
		Env: []string{"GIT_NO_REPLACE_OBJECTS=1"}, Stdout: &out, MaxOutput: maxDiff}); errors.Is(err, format.ErrTooLarge) {
		return refused("Commit %s changes more paths than one commit may.", id.String()[:7])
	} else if err != nil {
		return err
	}
	var denied []byte
	if err := c.view(ctx, func(tx *sql.Tx) error {
		denied = nil
		for path := range bytes.SplitSeq(out.Bytes(), []byte{0}) {
			if len(path) == 0 {
				continue
			}
			answer, err := access.May(ctx, tx, run.caller, access.Ask{Right: "write", Path: &path}, &run.repo.Access)
			if err != nil {
				return err
			}
			if answer != access.Yes {
				denied = path
				return nil
			}
		}
		return nil
	}); err != nil || denied == nil {
		return err
	}
	var dirs []string
	for _, layer := range run.caller.Layers {
		for _, item := range layer {
			dirs = append(dirs, item.Paths...)
		}
	}
	slices.Sort(dirs)
	return refused("Your token may not change %s. It allows: %s.", denied, strings.Join(slices.Compact(dirs), ", "))
}

// oldHistory refuses a push of commits from before a removal, and says how to
// keep the own work (removal.md, "What clients see"). It names the newest old
// commit: with the oldest one, the advice would replay all the old history.
func (c *Copies) oldHistory(ctx context.Context, stage string, repo, pool format.RowID, kept []pushedKept,
	heads map[format.GitID]format.GitID) error {
	if had, err := c.Store.HasRetired(ctx, pool); err != nil || !had {
		return err
	}
	list := func(tips ...format.GitID) (out []format.GitID, err error) {
		var in strings.Builder
		for _, tip := range tips {
			in.WriteString(tip.String() + "\n")
		}
		var said bytes.Buffer
		if err := Run(ctx, Command{GitDir: stage, Args: []string{"rev-list", "--topo-order", "--ignore-missing", "--stdin", "--not", "--all"},
			Env: []string{"GIT_NO_REPLACE_OBJECTS=1"}, Stdin: strings.NewReader(in.String()), Stdout: &said}); err != nil {
			return nil, err
		}
		for line := range strings.Lines(said.String()) {
			var id format.GitID
			if err := id.UnmarshalText([]byte(strings.TrimSuffix(line, "\n"))); err != nil {
				return nil, unavailable(err)
			}
			out = append(out, id)
		}
		return out, nil
	}
	// One run for all refs: a push of a hundred of them asks about each commit
	// once. Which ref it is matters only when the push is refused.
	var tips []format.GitID
	for _, k := range kept {
		if tip, ok := heads[k.new]; ok && k.fault == "" {
			tips = append(tips, tip)
		}
	}
	if len(tips) == 0 {
		return nil
	}
	all, err := list(tips...)
	if err != nil {
		return err
	}
	replaced := map[format.GitID]*store.RemovedError{}
	for _, id := range all {
		var old *store.RemovedError
		if err := c.Store.Retired(ctx, repo, pool, id); errors.As(err, &old) {
			replaced[id] = old
		} else if err != nil {
			return err
		}
	}
	if len(replaced) == 0 {
		return nil
	}
	for _, k := range kept {
		tip, ok := heads[k.new]
		if !ok || k.fault != "" {
			continue
		}
		mine, err := list(tip)
		if err != nil {
			return err
		}
		for _, id := range mine {
			old := replaced[id]
			if old == nil {
				continue
			}
			no := refused("Commit %s was replaced when data was removed from this repository.", id.String()[:12])
			end := "Do not merge the old history. Removal " + old.Removal.String()
			switch {
			case old.New == (format.GitID{}):
				no.More = []string{end}
			case id == tip:
				no.More = []string{"Its new id is " + old.New.String()[:12] + ". Take the new history:", "  git fetch origin",
					clean("  git reset --hard origin/" + strings.TrimPrefix(k.Ref, "refs/heads/")), end}
			default:
				no.More = []string{"Its new id is " + old.New.String()[:12] + ". Keep your own work like this:", "  git fetch origin",
					"  git rebase --onto " + old.New.String() + " " + id.String() + " <your branch>", end}
			}
			return no
		}
	}
	return nil
}
