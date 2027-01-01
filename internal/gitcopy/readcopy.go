package gitcopy

// Read copies (servers.md, "Read copies"): a further git copy on a server that
// is not the home. It follows the home when a fetch finds it behind, and what it
// cannot answer goes to the home.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// What one side of a follow reads from the other, at most.
var (
	MaxFollowHave = 16 << 20        // the ids of the reader: 20 bytes each
	maxFollowHead = 64 << 20        // the refs of the home
	maxFollowPack = int64(16) << 30 // the pack of the home
)

// FollowFunc sends the ids that a read copy has, 20 bytes each, to the home of
// repo and gives its answer.
type FollowFunc func(ctx context.Context, repo format.RowID, have []byte) (io.ReadCloser, error)

// ErrToHome says that a run is for the home: this server has no read copy that
// can answer it. Nothing was written, and In of the run still has the request.
var ErrToHome = errors.New("gitcopy: this run is for the home")

// FollowWith gives the way to the homes, without which there are no read
// copies. It is called once, before the first request.
func (c *Copies) FollowWith(f FollowFunc) { c.follower = f }

// readCopy is what this process knows of a read copy.
type readCopy struct {
	// repack is held while the copy is repacked, which follows go on beside;
	// whoever deletes or renames the directory takes it too, before mu.
	repack sync.Mutex
	mu     sync.Mutex // held while the directory changes: built, followed, deleted

	// Guarded by gitCopy.at. known is false until the first follow of this
	// process: applied is in memory only.
	applied int64
	head    string
	known   bool
	follow  *following // the one that requests wait for
}

// following is one follow that all who wait share.
type following struct {
	done chan struct{}
	err  error // set before done is closed
}

// followHead is the start of the answer to a follow; the pack comes after it.
type followHead struct {
	EventNo   int64                   `json:"event_no"`
	RemovalNo int64                   `json:"removal_no"`
	Refs      map[string]format.GitID `json:"refs"`
}

// readPath is git/<repo>/read, with r.git and the file removal_no.
func (c *Copies) readPath(repo format.RowID) string {
	return filepath.Join(c.DataDir, "git", repo.String(), "read")
}

// headRefs are the branches and tags of the copy at dir.
func headRefs(ctx context.Context, dir string) (map[string]format.GitID, error) {
	var out bytes.Buffer
	if err := Run(ctx, Command{GitDir: dir, Args: []string{"for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags"}, Stdout: &out}); err != nil {
		return nil, err
	}
	refs := map[string]format.GitID{}
	for line := range strings.Lines(out.String()) {
		object, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		var id format.GitID
		if err := id.UnmarshalText([]byte(object)); err != nil {
			return nil, unavailable(err)
		}
		refs[name] = id
	}
	return refs, nil
}

// AnswerFollow is the home's side of a follow: the number of the last event
// shown, the removal number, the branches and tags, and a pack of what they
// reach beyond have. An error before the first byte of w is a refusal.
func (c *Copies) AnswerFollow(ctx context.Context, repo format.RowID, have []byte, w io.Writer) error {
	if len(have)%len(format.GitID{}) != 0 || len(have) > MaxFollowHave {
		return fmt.Errorf("%w: a list of %d bytes", format.ErrInvalid, len(have))
	}
	if _, err := c.Store.Epoch(ctx, repo, c.Server); err != nil {
		return err
	}
	info, err := c.info(ctx, repo)
	if err != nil {
		return err
	}
	if info.Mode == "removing" || info.Mode == "deleted" {
		return busy("the repository is %s", info.Mode)
	}
	ctx, ended := c.running(ctx, repo, false)
	defer ended()
	// A repack does not prune what this pack may still read.
	defer c.Reading(repo)()
	if _, err := c.ready(ctx, info); err != nil {
		return err
	}
	// A removal that begins now ends the answer.
	ctx, finished := c.Store.Serving(ctx, repo)
	defer finished()
	var head followHead
	var dir string
	// Under the mutex of syncCopy: the refs and the event that they are of.
	if err := c.with(ctx, repo, func(ctx context.Context, g *gitCopy) (err error) {
		var epoch int64
		if dir, epoch = g.opened(); dir == "" {
			return busy("the git copy is being built")
		}
		if _, head.EventNo, _, err = c.Store.Hidden(ctx, repo); err != nil {
			return err
		}
		if head.RemovalNo, err = c.Store.RemovalNo(ctx, repo); err != nil {
			return err
		}
		if head.Refs, err = headRefs(ctx, dir); err != nil {
			return err
		}
		// The role may have gone while this waited: the numbers of the event and of
		// the removal are then those of a new home, and the refs here are older.
		now, err := c.Store.Epoch(ctx, repo, c.Server)
		if err == nil && now != epoch {
			err = store.ErrNotHome
		}
		return err
	}); err != nil {
		return err
	}
	ids := make([]format.GitID, len(have)/len(format.GitID{}))
	for i := range ids {
		ids[i] = format.GitID(have[i*len(format.GitID{}):])
	}
	// What the home does not have is dropped from the list.
	here := map[format.GitID]bool{}
	if len(ids) > 0 {
		if here, err = present(ctx, dir, ids); err != nil {
			return err
		}
	}
	var want, not strings.Builder
	for _, id := range head.Refs {
		if !here[id] { // a map: refs and ids can be many
			want.WriteString(id.String() + "\n")
		}
	}
	for id := range here {
		not.WriteString("^" + id.String() + "\n")
	}
	b, err := json.Marshal(head)
	if err != nil {
		return err
	}
	if _, err := w.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)); err != nil {
		return fmt.Errorf("%w: %w", ErrCut, err)
	}
	if want.Len() == 0 {
		return nil
	}
	if err := Run(ctx, Command{GitDir: dir, Args: []string{"pack-objects", "--revs", "--thin", "--stdout", "--delta-base-offset", "-q"},
		Stdin: strings.NewReader(want.String() + not.String()), Stdout: w, Timeout: runLimit}); err != nil {
		return fmt.Errorf("%w: %w", ErrCut, err)
	}
	return nil
}

// follow brings the copy at top up to the home. also are ids that it has and no
// ref of it names: the tips of a snapshot and of a base. g.read.mu is held.
func (c *Copies) follow(ctx context.Context, repo format.RowID, top string, also []format.GitID) (eventNo int64, err error) {
	dir := filepath.Join(top, "r.git")
	if err := dropRefLocks(dir); err != nil {
		return 0, busy("%w", err)
	}
	refs, err := headRefs(ctx, dir)
	if err != nil {
		return 0, err
	}
	ids := slices.Clone(also)
	for _, id := range refs {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b format.GitID) int { return bytes.Compare(a[:], b[:]) })
	var have []byte
	for _, id := range slices.Compact(ids) {
		have = append(have, id[:]...)
	}
	body, err := c.follower(ctx, repo, have)
	if err != nil {
		return 0, err
	}
	defer body.Close()
	in := bufio.NewReader(body)
	var size [4]byte
	if _, err := io.ReadFull(in, size[:]); err != nil {
		return 0, busy("the home broke off: %w", err)
	}
	n := int(binary.BigEndian.Uint32(size[:]))
	if n > maxFollowHead {
		return 0, busy("the home sends %d bytes of refs", n)
	}
	b, err := io.ReadAll(io.LimitReader(in, int64(n)))
	var head followHead
	if err == nil && len(b) < n {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = json.Unmarshal(b, &head)
	}
	if err != nil {
		return 0, busy("the refs of the home: %w", err)
	}
	if !usable(top, head.RemovalNo) {
		return 0, busy("a removal took from the repository: this copy is not used again")
	}
	// A pack has a header of 12 bytes with the number of its objects. None, or an
	// empty pack, means that all is here.
	switch pack, err := in.Peek(12); {
	case len(pack) == 0 && err == io.EOF:
	case err != nil:
		return 0, busy("the pack of the home: %w", err)
	case binary.BigEndian.Uint32(pack[8:]) == 0:
		if _, err := io.Copy(io.Discard, io.LimitReader(in, 1<<10)); err != nil {
			return 0, busy("the pack of the home: %w", err)
		}
	default:
		if err := takePack(ctx, top, in); err != nil {
			return 0, err
		}
	}
	var deletions, rest bytes.Buffer
	for name, id := range head.Refs {
		// A name with a blank would be a further word of the command.
		if !strings.HasPrefix(name, "refs/heads/") && !strings.HasPrefix(name, "refs/tags/") || strings.ContainsAny(name, " \n\x00") {
			return 0, busy("the home sends the ref %q", name)
		}
		if refs[name] != id {
			fmt.Fprintf(&rest, "update %s %s\n", name, id)
		}
	}
	for name := range refs {
		if _, ok := head.Refs[name]; !ok {
			fmt.Fprintf(&deletions, "delete %s\n", name)
		}
	}
	// Two transactions: one fails when feat goes and feat/x comes.
	if err := c.updateRefs(ctx, dir, deletions.Bytes()); err != nil {
		return 0, err
	}
	if err := c.updateRefs(ctx, dir, rest.Bytes()); err != nil {
		return 0, err
	}
	return head.EventNo, nil
}

// takePack reads the pack of a follow into a directory of its own and moves it
// into the copy under a name that no pack had. A repack that runs deletes the
// packs that were there when it began, and index-pack would keep such a one in
// place of the new one with the same content. A pack that is not taken in whole
// leaves nothing; one stays if the refs then fail.
func takePack(ctx context.Context, top string, in io.Reader) error {
	dir, tmp := filepath.Join(top, "r.git"), filepath.Join(top, "incoming")
	// The alternates give git the objects of the copy, for the bases of a thin pack.
	if err := errors.Join(os.RemoveAll(tmp), os.MkdirAll(filepath.Join(tmp, "pack"), 0o700), os.MkdirAll(filepath.Join(tmp, "info"), 0o700),
		os.WriteFile(filepath.Join(tmp, "info", "alternates"), []byte("../r.git/objects\n"), 0o600)); err != nil {
		return busy("%w", err)
	}
	defer os.RemoveAll(tmp)
	objects, err := filepath.Abs(tmp)
	if err != nil {
		return busy("%w", err)
	}
	if err := Run(ctx, Command{GitDir: dir, Args: []string{"index-pack", "--stdin", "--fix-thin",
		fmt.Sprintf("--max-input-size=%d", maxFollowPack)}, Env: []string{"GIT_OBJECT_DIRECTORY=" + objects},
		Stdin: in, Stdout: io.Discard, Timeout: runLimit}); err != nil {
		return err
	}
	own := "-" + rand.Text()
	// The index last: git reads a pack once its index is there.
	for _, ext := range []string{".pack", ".rev", ".idx"} {
		files, err := filepath.Glob(filepath.Join(tmp, "pack", "pack-*"+ext))
		if err != nil {
			return busy("%w", err)
		}
		for _, f := range files {
			name := strings.TrimSuffix(filepath.Base(f), ext) + own + ext
			if err := os.Rename(f, filepath.Join(dir, "objects", "pack", name)); err != nil {
				return busy("%w", err)
			}
		}
	}
	return nil
}

// bring follows and sets HEAD, and notes what the copy has then. g.read.mu is
// held.
func (c *Copies) bring(ctx context.Context, repo format.RowID, top string, also []format.GitID) error {
	info, err := c.info(ctx, repo)
	if err != nil {
		return err
	}
	eventNo, err := c.follow(ctx, repo, top, also)
	if err != nil {
		return err
	}
	dir := filepath.Join(top, "r.git")
	if err := os.Remove(filepath.Join(dir, "HEAD.lock")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return busy("%w", err)
	}
	if err := Run(ctx, Command{GitDir: dir, Args: []string{"symbolic-ref", "HEAD", info.DefaultBranch}, ExtraFiles: c.held()}); err != nil {
		return err
	}
	g := c.copyOf(repo)
	g.at.Lock()
	defer g.at.Unlock()
	g.read.applied, g.read.head, g.read.known = eventNo, info.DefaultBranch, true
	return nil
}

// catchUp starts a follow, or gives the one that runs: requests that wait share
// it. It goes on after the request, and repacks the copy when that is due.
func (c *Copies) catchUp(repo format.RowID) *following {
	g := c.copyOf(repo)
	g.at.Lock()
	f := g.read.follow
	first := f == nil
	if first {
		f = &following{done: make(chan struct{})}
		g.read.follow = f
	}
	g.at.Unlock()
	if first {
		c.background(func() {
			ctx, cancel := context.WithTimeout(c.ctx, runLimit)
			defer cancel()
			top := c.readPath(repo)
			g.read.mu.Lock()
			f.err = c.bring(ctx, repo, top, nil)
			g.read.mu.Unlock()
			g.at.Lock()
			g.read.follow = nil
			g.at.Unlock()
			close(f.done)
			err := f.err
			if err == nil && g.read.repack.TryLock() {
				err = c.repackRead(ctx, repo, top)
				g.read.repack.Unlock()
			}
			if err != nil && c.ctx.Err() == nil {
				c.Log.Warn("follow the home", "repo_id", repo.String(), "cause", err.Error())
			}
		})
	}
	return f
}

// ReadRun makes a fetch on the read copy of this server, with the access checks
// of the home. It gives ErrToHome for a run that the home has to make.
func (c *Copies) ReadRun(ctx context.Context, r *GitRun) (exit int, stderr []byte, err error) {
	// A session of protocol 0 is one process: nothing in it can be passed on.
	if c.follower == nil || r.Service != "upload-pack" || !r.Stateless {
		return 1, nil, ErrToHome
	}
	if _, err := os.Stat(filepath.Join(c.readPath(r.Repo), "r.git")); err != nil {
		return 1, nil, ErrToHome
	}
	if _, err := c.Store.Epoch(ctx, r.Repo, c.Server); !errors.Is(err, store.ErrNotHome) {
		return 1, nil, ErrToHome
	}
	return c.run(ctx, r, true)
}

// readDir is steps 1 to 4 of "Serving a read": the directory of a read copy that
// is not behind the home, else ErrToHome.
func (c *Copies) readDir(ctx context.Context, repo *store.Repo) (string, error) {
	if c.Leased != nil && !c.Leased() {
		return "", ErrToHome
	}
	id := repo.Access.ID
	_, shown, _, err := c.Store.Hidden(ctx, id)
	if err != nil {
		return "", err
	}
	removalNo, err := c.Store.RemovalNo(ctx, id)
	if err != nil {
		return "", err
	}
	top, g := c.readPath(id), c.copyOf(id)
	ctx, cancel := context.WithTimeout(ctx, copyWait)
	defer cancel()
	// Twice: a follow that began before this request may end below shown.
	for try := 0; ; try++ {
		if !usable(top, removalNo) {
			c.background(func() {
				g.read.repack.Lock()
				defer g.read.repack.Unlock()
				g.read.mu.Lock()
				defer g.read.mu.Unlock()
				if no, err := c.Store.RemovalNo(c.ctx, id); err == nil && !usable(top, no) {
					c.dropRead(id)
				}
			})
			return "", ErrToHome
		}
		g.at.Lock()
		current := g.read.known && g.read.applied >= shown && g.read.head == repo.DefaultBranch
		g.at.Unlock()
		if current {
			return filepath.Join(top, "r.git"), nil
		}
		if try == 2 {
			return "", ErrToHome
		}
		f := c.catchUp(id)
		select {
		case <-f.done:
			if f.err != nil {
				return "", ErrToHome
			}
		case <-ctx.Done():
			return "", ErrToHome
		}
	}
}

// replayed is a request that was read and goes to the home now. The time limit
// of its client stays that of the stream that it came from.
type replayed struct {
	io.Reader
	from io.Reader
}

// Patience is for Relayed.
func (r replayed) Patience(d time.Duration) {
	if p, ok := r.from.(interface{ Patience(time.Duration) }); ok {
		p.Patience(d)
	}
}

// forHome says whether a read copy has to pass a request on (step 5): it names a
// draft, whose objects only the home makes, or wants an id that is not here.
func forHome(ctx context.Context, dir, command string, body []byte, ids []asked) bool {
	if command == "ls-refs" && bytes.Contains(body, []byte("ref-prefix refs/changes/")) {
		return true
	}
	var wants []format.GitID
	for _, a := range ids {
		if a.want {
			wants = append(wants, a.id)
		}
	}
	if len(wants) == 0 {
		return false
	}
	here, err := present(ctx, dir, wants)
	return err != nil || slices.ContainsFunc(wants, func(id format.GitID) bool { return !here[id] })
}

// tryRead takes both locks of the read copy, if they are free.
func (r *readCopy) tryRead() (unlock func(), ok bool) {
	if !r.repack.TryLock() {
		return nil, false
	}
	if !r.mu.TryLock() {
		r.repack.Unlock()
		return nil, false
	}
	return func() { r.mu.Unlock(); r.repack.Unlock() }, true
}

// dropRead deletes the read copy of repo. Both locks of it are held.
func (c *Copies) dropRead(repo format.RowID) error {
	c.packs.forget(repo) // they may hold what a removal took
	g := c.copyOf(repo)
	g.at.Lock()
	g.read.known = false
	g.at.Unlock()
	top := c.readPath(repo)
	if err := errors.Join(os.RemoveAll(top), os.RemoveAll(top+".tmp")); err != nil {
		return busy("%w", err)
	}
	os.Remove(filepath.Dir(top)) // fails while anything else is in it
	// A base that only this copy borrowed goes before a removal hears of the drop.
	c.dropBases(c.ctx)
	return nil
}

// adoptRead renames the read copy of this server to final: the first source of
// a new home that no other was the home of.
func (c *Copies) adoptRead(ctx context.Context, repo format.RowID, final string, removalNo int64) (bool, error) {
	top := c.readPath(repo)
	if !usable(top, removalNo) {
		return false, nil // nothing to wait for
	}
	g := c.copyOf(repo)
	unlock, ok := g.read.tryRead()
	// A round holds the locks for a moment. A repack may take long: after the wait
	// the copy is built instead.
	for end := time.Now().Add(copyWait); !ok && ctx.Err() == nil && time.Now().Before(end); unlock, ok = g.read.tryRead() {
		time.Sleep(10 * time.Millisecond)
	}
	if !ok {
		return false, nil
	}
	defer unlock()
	if !usable(top, removalNo) { // it may have gone while this waited
		return false, nil
	}
	if err := os.Rename(top, final); err != nil {
		return false, busy("%w", err)
	}
	g.at.Lock()
	g.read.known = false
	g.at.Unlock()
	return true, c.Store.DropReadCopy(ctx, repo, c.Server)
}

// SweepReadCopies deletes the read copies that this server may not keep: those
// of a removal first, then surplus ones, and what has no row.
func (c *Copies) SweepReadCopies(ctx context.Context) error {
	repos, err := c.Store.ReadCopyRepos(ctx, c.Server)
	if err != nil {
		return err
	}
	dirs, err := filepath.Glob(filepath.Join(c.DataDir, "git", "*", "read*"))
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		var repo format.RowID
		if repo.UnmarshalText([]byte(filepath.Base(filepath.Dir(dir)))) == nil && !slices.Contains(repos, repo) {
			repos = append(repos, repo)
		}
	}
	for _, repo := range repos {
		err = errors.Join(err, c.sweep(ctx, repo))
	}
	return err
}

func (c *Copies) sweep(ctx context.Context, repo format.RowID) error {
	// A removal is not done while a copy here is marked: what still sends from an
	// old one ends before the mark goes.
	if left, err := c.stopOldReads(ctx, repo); err != nil || left > 0 {
		return err // the next time
	}
	unlock, free := c.copyOf(repo).read.tryRead()
	if !free {
		return nil // it is being made, followed or repacked: the next time
	}
	defer unlock()
	row, ok, err := c.Store.ReadCopyOf(ctx, repo, c.Server)
	if err != nil {
		return err
	}
	top := c.readPath(repo)
	_, statErr := os.Stat(filepath.Join(top, "r.git"))
	there := statErr == nil
	gone, err := c.borrowsGone(ctx, filepath.Join(top, "r.git"))
	if err != nil {
		return err
	}
	switch {
	case !ok:
		// A new home renames its copy at the next use, if it has no other.
		if epoch, err := c.Store.Epoch(ctx, repo, c.Server); err == nil {
			removalNo, err := c.Store.RemovalNo(ctx, repo)
			if err != nil {
				return err
			}
			if usable(top, removalNo) && !usable(c.path(repo, epoch), removalNo) {
				return nil
			}
		}
		return c.dropRead(repo)
	case row.Ready < 0:
		if err := c.dropRead(repo); err != nil {
			return err
		}
		if row.Home || row.Unwanted {
			return c.Store.DropReadCopy(ctx, repo, c.Server)
		}
		return c.Store.ResetReadCopy(ctx, repo, c.Server)
	case row.Home:
		return c.Store.DropReadCopy(ctx, repo, c.Server)
	case row.Unwanted:
		// A fetch that runs goes on to its end.
		wait, cancel := context.WithTimeout(ctx, bringWait)
		defer cancel()
		if err := c.earlierRuns(wait, repo); err != nil {
			return nil // the next time
		}
		if err := c.dropRead(repo); err != nil {
			return err
		}
		return c.Store.DropReadCopy(ctx, repo, c.Server)
	case there && !usable(top, row.RemovalNo):
		if err := c.dropRead(repo); err != nil {
			return err
		}
		return c.Store.ResetReadCopy(ctx, repo, c.Server)
	case !there && row.Ready == 1:
		return c.Store.ResetReadCopy(ctx, repo, c.Server)
	case gone:
		wait, cancel := context.WithTimeout(ctx, bringWait)
		defer cancel()
		if err := c.earlierRuns(wait, repo); err != nil {
			return nil // the next time
		}
		if err := c.dropRead(repo); err != nil {
			return err
		}
		return c.Store.ResetReadCopy(ctx, repo, c.Server)
	}
	return nil
}

// borrowsGone says whether the copy at dir borrows from a base that has no row:
// a removal replaced it. The copy of a repository that had left the pool gets no
// new number from that removal.
func (c *Copies) borrowsGone(ctx context.Context, dir string) (bool, error) {
	b, err := os.ReadFile(filepath.Join(dir, "objects", "info", "alternates"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, busy("%w", err)
	}
	var id format.RowID
	if id.UnmarshalText([]byte(filepath.Base(filepath.Dir(filepath.Dir(strings.TrimSpace(string(b))))))) != nil {
		return false, nil
	}
	rows, err := c.Store.Bases(ctx)
	return err == nil && !rows[id], err
}

// GetReadCopies takes the rows of the copies that are missing, if take says that
// this server may have more, and makes those of its rows that are not ready.
func (c *Copies) GetReadCopies(ctx context.Context, take bool) error {
	if c.follower == nil {
		return nil
	}
	if err := c.Store.DropDeadCopies(ctx); err != nil {
		return err
	}
	if take {
		if err := c.Store.TakeReadCopies(ctx, c.Server); err != nil {
			return err
		}
	}
	repos, err := c.Store.ReadCopyRepos(ctx, c.Server)
	if err != nil {
		return err
	}
	for _, repo := range repos {
		row, ok, err := c.Store.ReadCopyOf(ctx, repo, c.Server)
		if err != nil {
			return err
		}
		if !ok || row.Ready != 0 || row.Home || row.Unwanted {
			continue
		}
		if err := c.makeRead(ctx, repo); err != nil && ctx.Err() == nil {
			c.Log.Warn("make a read copy", "repo_id", repo.String(), "cause", err.Error())
		}
	}
	return nil
}

// makeRead opens the read copy of a row, follows the home once and sets ready.
// A copy that cannot be made loses its row, so that another server may try.
func (c *Copies) makeRead(ctx context.Context, repo format.RowID) error {
	info, err := c.info(ctx, repo)
	if err != nil || info.Mode == "removing" || info.Mode == "deleted" {
		return err // later: the home sends nothing now
	}
	unlock, free := c.copyOf(repo).read.tryRead()
	if !free {
		return nil // the next time
	}
	defer unlock()
	removalNo, err := c.Store.RemovalNo(ctx, repo)
	if err != nil {
		return err
	}
	top := c.readPath(repo)
	if usable(top, removalNo) {
		err = c.bring(ctx, repo, top, nil)
	} else {
		err = c.buildRead(ctx, info, removalNo)
	}
	if err != nil {
		return errors.Join(err, c.dropRead(repo), c.Store.DropReadCopy(ctx, repo, c.Server))
	}
	// Not ready if the row is gone or a removal took from the repository since.
	if ok, err := c.Store.ReadCopyReady(ctx, repo, c.Server, removalNo); err != nil || !ok {
		return errors.Join(err, c.dropRead(repo))
	}
	return nil
}

// buildRead makes a new read copy as a home opens its copy (servers.md,
// "Opening", steps 1 and 2): from the newest snapshot, else from nothing. The
// follow brings the rest.
func (c *Copies) buildRead(ctx context.Context, info *store.Repo, removalNo int64) error {
	select {
	case c.restore <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.restore }()
	repo, top := info.Access.ID, c.readPath(info.Access.ID)
	tmp := top + ".tmp"
	dir := filepath.Join(tmp, "r.git")
	var from []store.Snapshot
	if c.Store.Bucket() != nil {
		var err error
		if from, err = c.Store.CopySnapshots(ctx, repo); err != nil {
			return err
		}
	}
	var have []format.GitID
	for i := 0; ; i++ {
		if err := errors.Join(os.RemoveAll(tmp), os.MkdirAll(tmp, 0o700)); err != nil {
			return busy("%w", err)
		}
		if err := initBare(ctx, dir); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(tmp, "removal_no"), []byte(strconv.FormatInt(removalNo, 10)+"\n"), 0o600); err != nil {
			return busy("%w", err)
		}
		how, not, err := c.borrow(ctx, info, dir)
		if err != nil {
			return err
		}
		have = nil
		for _, line := range strings.Fields(not) {
			var id format.GitID
			if err := id.UnmarshalText([]byte(strings.TrimPrefix(line, "^"))); err != nil {
				return unavailable(err)
			}
			have = append(have, id)
		}
		if i >= len(from) {
			break
		}
		err = c.unpack(ctx, info, dir, how, &from[i])
		if err == nil {
			have = append(have, from[i].Tips...)
			break
		}
		if ctx.Err() != nil {
			return err
		}
		c.Log.Warn("a snapshot cannot be used", "repo_id", repo.String(), "cause", err.Error())
	}
	if err := c.bring(ctx, repo, tmp, have); err != nil {
		return err
	}
	// As after a full repack, so that the first one comes a week from now.
	if err := os.WriteFile(filepath.Join(tmp, lastFull), nil, 0o600); err != nil {
		return busy("%w", err)
	}
	if err := errors.Join(os.RemoveAll(top), os.Rename(tmp, top)); err != nil {
		return busy("%w", err)
	}
	return nil
}

// repackRead keeps the rules of the home's repack after a follow, without a row
// in jobs. g.read.repack is held.
func (c *Copies) repackRead(ctx context.Context, repo format.RowID, top string) error {
	dir := filepath.Join(top, "r.git")
	packs, err := packsOf(dir)
	if err != nil {
		return unavailable(err)
	}
	full := len(packs) > 0 && fullDue(dir, packs)
	if !full && len(packs) <= maxPacks {
		return nil
	}
	if full {
		if err := c.earlierRuns(ctx, repo); err != nil {
			return err
		}
	}
	// Not beside a follow, which deletes the locks of refs that it finds.
	g := c.copyOf(repo)
	g.read.mu.Lock()
	err = Run(ctx, Command{GitDir: dir, Args: []string{"pack-refs", "--all"}, ExtraFiles: c.held()})
	g.read.mu.Unlock()
	if err != nil {
		return err
	}
	return c.repackDir(ctx, dir, full)
}
