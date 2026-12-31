package gitcopy

// The conversion of git objects to the native store (import.md, "Conversion").
// This file reads git; store.Bulk writes the rows.

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	convertWorkers = 4
	convertBatch   = 1000
	// A batch also ends at this many changed paths, or when its trees and
	// commits fill so much memory.
	batchPaths = 20_000
	batchBytes = 64 << 20

	// A commit is its tail, a tree line and at most 1,024 parent lines.
	maxCommit    = format.MaxTail + 64<<10
	maxTree      = format.MaxChangesBytes
	otherTimeout = 6 * time.Hour
)

// ConvertOptions says how Convert works. The zero value is that of an import.
type ConvertOptions struct {
	Workers int // contents written at once; 0: 4
	Batch   int // commits in one transaction; 0: 1,000
	// Check runs in each transaction (store.NewBulk).
	Check func(*sql.Tx) error
	// Progress, if set, is told the number of commits done after each batch.
	Progress func(done int)
}

// Report is what Convert stored and left out.
type Report struct {
	Commits, Tags, Contents int // new in the pool
	ContentBytes            int64
	Pointers                int            // new contents that are LFS pointers
	Skipped                 []format.GitID // tips that lead to a tree or a file
}

// Convert stores the commits and annotated tags that tips reach in the git
// directory source, with what they name, as changesets and tags of repo. A
// commit that a ref of repo reaches is there already. brought is what came in
// this transfer: every other object that a new commit or tag names must be
// readable in repo, else the answer is "missing object" (the origin rule).
//
// ids holds every commit and tag that it stored or found, and every tip, for
// MoveRefs. A second run adds nothing. After an error, what finished batches
// stored stays as drafts.
//
// The objects of source are taken as checked (CheckPacks, or git's own check of
// a push). What they give is refused only if the format cannot keep it, or the
// rows would not give back its git id.
func Convert(ctx context.Context, s *store.Store, repo format.RowID, source string, brought, tips []format.GitID,
	o ConvertOptions) (ids map[format.GitID]format.ID, report Report, err error) {
	bulk, err := s.NewBulk(ctx, repo, o.Check)
	if err != nil {
		return nil, report, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := &converter{ctx: ctx, s: s, bulk: bulk, repo: repo, source: source, brought: slices.Clone(brought),
		ids: map[format.GitID]format.ID{}, seen: map[format.GitID]bool{}, work: make(chan format.GitID, 256)}
	slices.SortFunc(c.brought, compareGit)
	c.reset()
	if c.git, err = openObjects(ctx, source); err != nil {
		return nil, report, err
	}
	var workers sync.WaitGroup
	n := o.Workers
	if n <= 0 {
		n = convertWorkers
	}
	for range n {
		workers.Go(c.write)
	}
	defer func() {
		cancel() // the workers stop at their next step
		close(c.work)
		workers.Wait()
		c.git.close()
	}()

	commits, tags, err := c.peel(tips, &report)
	if err != nil {
		return nil, report, err
	}
	batch := o.Batch
	if batch <= 0 {
		batch = convertBatch
	}
	c.progress = o.Progress
	if err := c.history(commits, batch, &report); err != nil {
		return nil, report, err
	}
	tagIDs, stored, err := bulk.Tags(ctx, tags)
	if err != nil {
		return nil, report, err
	}
	report.Tags = stored
	for git, id := range tagIDs {
		c.ids[git] = id
	}
	// A tip that a ref reaches was not listed.
	for _, git := range commits {
		if _, ok := c.ids[git]; !ok {
			k, found, err := bulk.Commit(ctx, git)
			if err != nil {
				return nil, report, err
			}
			if !found || !k.Readable {
				return nil, report, missingObject(git)
			}
			c.ids[git] = k.ID
		}
	}
	return c.ids, report, nil
}

func compareGit(a, b format.GitID) int { return bytes.Compare(a[:], b[:]) }

func missingObject(id format.GitID) error {
	return fmt.Errorf("%w: missing object %s", format.ErrInvalid, id)
}

type converter struct {
	ctx      context.Context
	s        *store.Store
	bulk     *store.Bulk
	repo     format.RowID
	source   string
	brought  []format.GitID // sorted
	git      *objects
	ids      map[format.GitID]format.ID
	seen     map[format.GitID]bool // commits that are listed
	progress func(done int)

	// Of the batch that is read.
	commits []listed
	raws    map[format.GitID][]byte       // trees as git has them
	treeOf  map[format.GitID]format.GitID // of a commit
	walked  map[format.GitID]bool
	paths   int
	held    int // bytes

	// The workers that write contents.
	work    chan format.GitID
	pending sync.WaitGroup
	mu      sync.Mutex // guards the three below
	files   map[format.GitID]file
	written []*store.Content
	failed  error

	// Of the batch that is built.
	built    map[format.GitID]*format.Node
	nodes    map[format.ID]*format.Node
	gitTrees map[format.GitID][]byte
}

type listed struct {
	store.Commit
	tree  format.GitID
	found bool // the pool has it
}

type file struct {
	id   format.ID
	size uint64
}

func (c *converter) reset() {
	c.commits, c.paths, c.held, c.written = nil, 0, 0, nil
	c.raws, c.treeOf, c.walked = map[format.GitID][]byte{}, map[format.GitID]format.GitID{}, map[format.GitID]bool{}
	c.files, c.built = map[format.GitID]file{}, map[format.GitID]*format.Node{}
	c.nodes, c.gitTrees = map[format.ID]*format.Node{}, map[format.GitID][]byte{}
}

// origin is the origin rule for one object that a new commit or tag names. git
// accepts a source that names what only a private fork of the pool has.
func (c *converter) origin(id format.GitID) error {
	if _, ok := slices.BinarySearchFunc(c.brought, id, compareGit); ok {
		return nil
	}
	ok, err := c.bulk.Readable(c.ctx, id)
	if err == nil && !ok {
		err = missingObject(id)
	}
	return err
}

// peel follows each tip through its tags. It gives the commits at their ends and
// the tags, each after the one that it points to.
func (c *converter) peel(tips []format.GitID, report *Report) (commits []format.GitID, tags []store.Tag, err error) {
	ends := map[format.GitID]format.GitID{} // of a tag; zero: a tree or a file
	for _, tip := range tips {
		var chain []store.Tag
		var end format.GitID
		for id := tip; ; {
			if e, ok := ends[id]; ok {
				end = e
				break
			}
			kind, raw, err := c.git.read(id, "", maxCommit)
			if err != nil {
				return nil, nil, err
			}
			if kind == "commit" {
				end = id
				break
			}
			if kind != "tag" {
				break
			}
			if err := c.origin(id); err != nil {
				return nil, nil, err
			}
			if lines := bytes.SplitN(raw, []byte{'\n'}, 3); len(lines) == 3 &&
				(string(lines[1]) == "type tree" || string(lines[1]) == "type blob") {
				ends[id] = format.GitID{}
				break
			}
			target, targetKind, tail, err := format.SplitTag(raw)
			if err != nil {
				return nil, nil, fmt.Errorf("tag %s: %w", id, err)
			}
			chain = append(chain, store.Tag{Git: id, Target: target, Kind: targetKind, Tail: tail})
			id = target
		}
		for _, t := range slices.Backward(chain) {
			ends[t.Git] = end
			if end != (format.GitID{}) {
				tags = append(tags, t)
			}
		}
		if end == (format.GitID{}) {
			report.Skipped = append(report.Skipped, tip)
		} else {
			commits = append(commits, end)
		}
	}
	return commits, tags, nil
}

// history converts the commits that tips reach and the refs do not, parents
// first, batch by batch.
func (c *converter) history(tips []format.GitID, batch int, report *Report) error {
	if len(tips) == 0 {
		return nil
	}
	refs, err := c.bulk.Refs(c.ctx)
	if err != nil {
		return err
	}
	var in strings.Builder
	for _, id := range tips {
		in.WriteString(id.String() + "\n")
	}
	for _, id := range refs {
		in.WriteString("^" + id.String() + "\n")
	}
	// The whole list first: Run gives output that is read slowly only some
	// seconds after git has ended. The ids are 41 bytes each, and c.seen holds
	// them anyway.
	var list bytes.Buffer
	if err := Run(c.ctx, Command{
		GitDir: c.source, Args: []string{"rev-list", "--topo-order", "--reverse", "--ignore-missing", "--stdin"},
		Env: []string{"GIT_NO_REPLACE_OBJECTS=1"}, Stdin: strings.NewReader(in.String()), Stdout: &list, Timeout: otherTimeout,
	}); err != nil {
		return err
	}
	lines := bufio.NewScanner(&list)
	for lines.Scan() {
		var id format.GitID
		if err := id.UnmarshalText(lines.Bytes()); err != nil {
			return fmt.Errorf("git rev-list: %w", err)
		}
		if err := c.commit(id); err != nil {
			return fmt.Errorf("commit %s: %w", id, err)
		}
		if len(c.commits) >= batch || c.paths >= batchPaths || c.held >= batchBytes {
			if err := c.flush(report); err != nil {
				return err
			}
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return c.flush(report)
}

func (c *converter) readCommit(id format.GitID) (tree format.GitID, parents []format.GitID, tail []byte, err error) {
	_, raw, err := c.git.read(id, "commit", maxCommit)
	if err != nil {
		return tree, nil, nil, err
	}
	return format.SplitCommit(raw)
}

// commit takes one listed commit into the batch: it applies the origin rule,
// reads the trees that differ from the first parent and sends the new files to
// the workers.
func (c *converter) commit(id format.GitID) error {
	tree, parents, tail, err := c.readCommit(id)
	if err != nil {
		return err
	}
	k, found, err := c.bulk.Commit(c.ctx, id)
	if err != nil {
		return err
	}
	// git can list a history without a parent, as in a shallow source. Then the
	// parent must be readable here already.
	for _, p := range parents {
		if !c.seen[p] {
			ok, err := c.bulk.Readable(c.ctx, p)
			if err != nil {
				return err
			}
			if !ok {
				return missingObject(p)
			}
		}
	}
	next := listed{Commit: store.Commit{Git: id, Parents: parents, Tail: tail}, tree: tree, found: found}
	switch {
	case found && k.Readable:
	case found:
		// The pool has it and this repository does not read it: the rows tell
		// what it names.
		if err := c.origin(id); err != nil {
			return err
		}
		trees, blobs, err := c.bulk.Named(c.ctx, k.ID)
		if err != nil {
			return err
		}
		for _, t := range trees {
			if err := c.origin(t); err != nil {
				return err
			}
		}
		for _, b := range blobs {
			if err := c.origin(b); err != nil {
				return err
			}
		}
	default:
		if err := c.origin(id); err != nil {
			return err
		}
		var parentTree format.GitID
		if len(parents) > 0 {
			var ok bool
			if parentTree, ok = c.treeOf[parents[0]]; !ok {
				if parentTree, _, _, err = c.readCommit(parents[0]); err != nil {
					return err
				}
			}
		}
		if tree != parentTree {
			if err := c.origin(tree); err != nil {
				return err
			}
			if err := c.walk(tree, parentTree, 0); err != nil {
				return err
			}
		}
	}
	c.seen[id], c.treeOf[id] = true, tree
	c.held += len(tail)
	c.commits = append(c.commits, next)
	return nil
}

func (c *converter) tree(id format.GitID) ([]byte, error) {
	if raw, ok := c.raws[id]; ok {
		return raw, nil
	}
	_, raw, err := c.git.read(id, "tree", maxTree)
	if err != nil {
		return nil, err
	}
	c.raws[id] = raw
	c.held += len(raw)
	return raw, nil
}

func (c *converter) entries(id format.GitID) ([]format.TreeEntry, error) {
	raw, err := c.tree(id)
	if err != nil {
		return nil, err
	}
	entries, err := format.ParseTree(raw)
	if err != nil {
		return nil, fmt.Errorf("tree %s: %w", id, err)
	}
	return entries, nil
}

// walk goes down the trees of id that differ from those of old, the tree at the
// same path of the first parent; zero: none. prefix is the length of the path.
// Each tree is walked once, however often it is named.
func (c *converter) walk(id, old format.GitID, prefix int) error {
	if c.walked[id] {
		return nil
	}
	c.walked[id] = true
	entries, err := c.entries(id)
	if err != nil {
		return err
	}
	before := map[string]format.TreeEntry{}
	if old != (format.GitID{}) {
		was, err := c.entries(old)
		if err != nil {
			return err
		}
		for _, e := range was {
			before[string(e.Name)] = e
		}
	}
	for _, e := range entries {
		was, had := before[string(e.Name)]
		if had && was.Git == e.Git && (was.Mode == format.ModeDir) == (e.Mode == format.ModeDir) &&
			(was.Mode == format.ModeSubmodule) == (e.Mode == format.ModeSubmodule) {
			continue // the parent passed the same test
		}
		switch e.Mode {
		case format.ModeSubmodule:
		case format.ModeDir:
			deeper := prefix + len(e.Name) + 1
			if deeper >= format.MaxPath {
				return fmt.Errorf("%w: a path is too long", format.ErrTooLarge)
			}
			if err := c.origin(e.Git); err != nil {
				return err
			}
			var sub format.GitID
			if had && was.Mode == format.ModeDir {
				sub = was.Git
			}
			if err := c.walk(e.Git, sub, deeper); err != nil {
				return err
			}
		default:
			c.paths++
			c.mu.Lock()
			_, known := c.files[e.Git]
			c.mu.Unlock()
			if known {
				continue
			}
			if err := c.origin(e.Git); err != nil {
				return err
			}
			c.mu.Lock()
			c.files[e.Git] = file{}
			c.mu.Unlock()
			c.pending.Add(1)
			c.work <- e.Git
		}
	}
	return nil
}

// write is one worker: it finds or writes the content of each blob. After a
// fault it only takes the rest off the channel.
func (c *converter) write() {
	var git *objects
	defer func() { git.close() }()
	for id := range c.work {
		c.mu.Lock()
		failed := c.failed
		c.mu.Unlock()
		if failed == nil {
			if err := c.content(&git, id); err != nil {
				c.mu.Lock()
				c.failed = fmt.Errorf("file %s: %w", id, err)
				c.mu.Unlock()
			}
		}
		c.pending.Done()
	}
}

func (c *converter) content(git **objects, id format.GitID) error {
	native, size, found, err := c.bulk.Content(c.ctx, id)
	if err != nil {
		return err
	}
	var content *store.Content
	if !found {
		if *git == nil {
			if *git, err = openObjects(c.ctx, c.source); err != nil {
				return err
			}
		}
		kind, n, err := (*git).open(id)
		if err != nil {
			return err
		}
		if kind != "blob" {
			return fmt.Errorf("%w: it is a %s", format.ErrInvalid, kind)
		}
		// shortcut: each file is synced; one syncfs for a batch is ten times
		// faster (storage.md) when the import of large histories is timed.
		content, err = c.s.WriteContent(c.ctx, c.repo, io.LimitReader((*git).out, n), n, store.MaxContent)
		if err == nil {
			err = (*git).end()
		}
		if err != nil {
			return err // the worker does nothing more, so the stream can stay
		}
		if content.Git != id {
			return fmt.Errorf("%w: git gave other bytes", format.ErrDamaged)
		}
		native, size = content.ID, uint64(n)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.files[id] = file{native, size}
	if content != nil {
		c.written = append(c.written, content)
	}
	return nil
}

func (c *converter) node(id format.ID) (*format.Node, error) {
	if n := c.nodes[id]; n != nil {
		return n, nil
	}
	return c.bulk.Node(c.ctx, id)
}

// build makes the node of a git tree. old is the node at the same path of the
// first parent, or nil.
func (c *converter) build(id format.GitID, old *format.Node) (*format.Node, error) {
	if n := c.built[id]; n != nil {
		return n, nil
	}
	entries, err := c.entries(id)
	if err != nil {
		return nil, err
	}
	dirs := map[format.GitID]*format.Node{}
	files := map[format.GitID]file{}
	for _, e := range entries {
		var was *format.Entry
		if old != nil {
			i, ok := slices.BinarySearchFunc(old.Entries, e.Name, func(x format.Entry, name []byte) int { return bytes.Compare(x.Name, name) })
			if ok {
				was = &old.Entries[i]
			}
		}
		switch e.Mode {
		case format.ModeSubmodule:
		case format.ModeDir:
			var before *format.Node
			if was != nil && was.Mode >= format.ModeDir {
				if before, err = c.node(was.ID); err != nil {
					return nil, err
				}
			}
			if before != nil && was.Git == e.Git {
				dirs[e.Git] = before
			} else if dirs[e.Git], err = c.build(e.Git, before); err != nil {
				return nil, err
			}
		default:
			if was != nil && was.Mode < format.ModeSubmodule && was.Git == e.Git {
				files[e.Git] = file{was.ID, was.Size}
				continue
			}
			f, ok := c.files[e.Git] // the workers are done
			if !ok {
				native, size, found, err := c.bulk.Content(c.ctx, e.Git)
				if err != nil {
					return nil, err
				}
				if !found {
					return nil, missingObject(e.Git)
				}
				f = file{native, size}
			}
			files[e.Git] = f
		}
	}
	raw := c.raws[id]
	n, err := format.ReadTree(raw,
		func(g format.GitID) (format.ID, uint64, error) { return files[g].id, files[g].size, nil },
		func(g format.GitID) (*format.Node, error) { return dirs[g], nil })
	if err != nil {
		return nil, fmt.Errorf("tree %s: %w", id, err)
	}
	c.built[id], c.nodes[n.ID()] = n, n
	if n.Received != nil {
		c.gitTrees[id] = raw
	}
	return n, nil
}

// flush builds the trees of the batch and writes it.
func (c *converter) flush(report *Report) error {
	c.pending.Wait()
	if c.failed != nil {
		return c.failed
	}
	if len(c.commits) == 0 {
		return nil
	}
	roots := map[format.GitID]*format.Node{}
	in := store.Batch{}
	for _, next := range c.commits {
		if !next.found {
			var old *format.Node
			if len(next.Parents) > 0 {
				if old = roots[next.Parents[0]]; old == nil {
					k, found, err := c.bulk.Commit(c.ctx, next.Parents[0])
					if err != nil {
						return err
					}
					if !found {
						return missingObject(next.Parents[0])
					}
					if old, err = c.node(k.Tree); err != nil {
						return err
					}
				}
			}
			root := old
			if old == nil || old.GitID() != next.tree {
				var err error
				if root, err = c.build(next.tree, old); err != nil {
					return fmt.Errorf("commit %s: %w", next.Git, err)
				}
			}
			next.Root, roots[next.Git] = root, root
		}
		in.Commits = append(in.Commits, next.Commit)
	}
	in.Nodes, in.GitTrees, in.Contents = c.nodes, c.gitTrees, c.written
	out, err := c.bulk.Write(c.ctx, in)
	if err != nil {
		return err
	}
	for git, id := range out.IDs {
		c.ids[git] = id
	}
	report.Commits += out.Commits
	report.Contents += out.Contents
	report.Pointers += out.Pointers
	report.ContentBytes += out.ContentBytes
	if c.progress != nil {
		c.progress(len(c.seen))
	}
	c.reset()
	return nil
}

// objects is one "git cat-file --batch". Run cannot hold a conversation, so the
// program is started here, with the settings and the environment of Run.
type objects struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Reader
	stderr head
}

func openObjects(ctx context.Context, gitDir string) (*objects, error) {
	args := append(append([]string{"--git-dir=" + gitDir}, settings...), "cat-file", "--batch")
	o := &objects{cmd: exec.CommandContext(ctx, "git", args...)}
	o.cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "HOME=/nonexistent",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_NO_REPLACE_OBJECTS=1",
	}
	o.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	o.cmd.Cancel = func() error { return syscall.Kill(-o.cmd.Process.Pid, syscall.SIGKILL) }
	o.cmd.Stderr = &o.stderr
	in, err := o.cmd.StdinPipe()
	if err != nil {
		return nil, unavailable(err)
	}
	out, err := o.cmd.StdoutPipe()
	if err != nil {
		return nil, unavailable(err)
	}
	if err := o.cmd.Start(); err != nil {
		return nil, unavailable(err)
	}
	o.in, o.out = in, bufio.NewReader(out)
	return o, nil
}

// close takes a nil receiver. The program only reads, so it can be killed.
func (o *objects) close() {
	if o == nil {
		return
	}
	o.cmd.Process.Kill()
	o.cmd.Wait()
}

func (o *objects) broken(err error) error {
	o.close() // then stderr is whole
	return &Error{Args: []string{"cat-file", "--batch"}, Stderr: o.stderr.b, Err: err}
}

// open asks for an object. The caller reads size bytes from o.out, then calls
// end.
func (o *objects) open(id format.GitID) (kind string, size int64, err error) {
	if _, err := io.WriteString(o.in, id.String()+"\n"); err != nil {
		return "", 0, o.broken(err)
	}
	line, err := o.out.ReadString('\n')
	if err != nil {
		return "", 0, o.broken(err)
	}
	f := strings.Fields(line)
	if len(f) == 2 && f[1] == "missing" {
		return "", 0, missingObject(id)
	}
	if len(f) != 3 {
		return "", 0, o.broken(errors.New("unexpected answer " + strconv.Quote(line)))
	}
	if size, err = strconv.ParseInt(f[2], 10, 64); err != nil {
		return "", 0, o.broken(err)
	}
	return f[1], size, nil
}

func (o *objects) end() error {
	if b, err := o.out.ReadByte(); err != nil || b != '\n' {
		return o.broken(errors.New("an object did not end where announced"))
	}
	return nil
}

// read gives a whole object. want is its type, or "" for any but a blob or a
// tree, whose bytes then stay unread.
func (o *objects) read(id format.GitID, want string, limit int64) (kind string, data []byte, err error) {
	kind, size, err := o.open(id)
	if err != nil {
		return "", nil, err
	}
	skip := want == "" && (kind == "blob" || kind == "tree")
	switch {
	case want != "" && kind != want:
		err = fmt.Errorf("%w: %s is a %s and not a %s", format.ErrInvalid, id, kind, want)
	case !skip && size > limit:
		err = fmt.Errorf("%w: the %s %s has %d bytes", format.ErrTooLarge, kind, id, size)
	}
	if skip || err != nil {
		if _, serr := io.CopyN(io.Discard, o.out, size); serr != nil {
			return "", nil, o.broken(serr)
		}
	} else {
		data = make([]byte, size)
		if _, err := io.ReadFull(o.out, data); err != nil {
			return "", nil, o.broken(err)
		}
	}
	if eerr := o.end(); eerr != nil {
		return "", nil, eerr
	}
	return kind, data, err
}
