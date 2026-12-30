package gitcopy

// One run of an import (import.md, "One run"). The rows of imports are in store,
// the conversion is Convert, the way out is the proxy of outgoing.go.

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Variables only for the tests. The values are those of import.md.
var (
	lsRemoteTimeout = 60 * time.Second
	slowSeconds     = 600
	watchEvery      = 2 * time.Second
	diskShare       = freeShare
	movesAtOnce     = 1000
	importCA        = "" // a certificate that git trusts besides those of the machine
	// Of the disk. Exported for the tests of package server, which run whole
	// servers on any disk.
	LeastFreeImport = 0.10
)

const (
	maxRefList      = 64 << 20
	maxListed       = 1000 // entries of a list of the report
	maxProblemText  = 4 << 10
	unreachableRuns = 6 // the first and five more, after 2, 4, 8, 16 and 32 minutes
)

// Importer runs the imports of the repositories whose home is this server.
type Importer struct {
	*Copies
	key    []byte // credential_key
	out    Outgoing
	strict string

	files sync.Mutex // guards a bundle and staging against a newer import
	runs  sync.Map   // RowID to the *sync.Mutex of one run
	// Objects whose download was counted and not kept, by rejected.
	// shortcut: in memory, a restart tries each once more.
	bad sync.Map
}

// NewImporter asks git once which messages of the strict check it knows. hosts
// is outgoing_hosts.
func NewImporter(ctx context.Context, c *Copies, key []byte, hosts []string) (*Importer, error) {
	strict, err := Strict(ctx)
	if err != nil {
		return nil, err
	}
	return &Importer{Copies: c, key: key, out: Outgoing{hosts}, strict: strict}, nil
}

// Bundle keeps the size bytes of body as the bundle of a new import of the
// repository repo, named name, and starts it. The caller has checked the right,
// the mode and the limits.
func (im *Importer) Bundle(ctx context.Context, c *access.Caller, name string, repo format.RowID, body io.Reader, size int64) (store.Import, error) {
	var none store.Import
	dir, err := im.Open(ctx, repo)
	if err != nil {
		return none, err
	}
	base := filepath.Dir(dir)
	f, err := os.CreateTemp(base, "tmp_bundle_*")
	if err != nil {
		return none, unavailable(err)
	}
	defer os.Remove(f.Name()) // gone already after the rename
	defer f.Close()
	n, err := io.Copy(f, io.LimitReader(body, size))
	if err == nil && n != size {
		err = fmt.Errorf("%w: the body ended before Content-Length", format.ErrInvalid)
	}
	if err == nil {
		err = errors.Join(f.Sync(), f.Close())
	}
	if err != nil {
		return none, err
	}
	im.files.Lock()
	defer im.files.Unlock()
	last, err := im.Store.ImportRun(ctx, repo)
	if err != nil {
		return none, err
	}
	if last != nil && (last.State == "waiting" || last.State == "running") {
		return none, fmt.Errorf("%w: another import of this repository runs: tal import --stop ends it", access.ErrConflict)
	}
	// A run that was stopped can still read the file: it keeps the bytes that it
	// has checked.
	run, _ := im.runs.LoadOrStore(repo, &sync.Mutex{})
	if !run.(*sync.Mutex).TryLock() {
		return none, fmt.Errorf("%w: the last import of this repository is still ending: try again", access.ErrConflict)
	}
	defer run.(*sync.Mutex).Unlock()
	bundle := filepath.Join(base, "import.bundle")
	if err := os.Rename(f.Name(), bundle); err != nil {
		return none, unavailable(err)
	}
	out, err := im.Store.ImportBundle(ctx, c, name)
	if err != nil {
		os.Remove(bundle)
	}
	return out, err
}

// isBundle says whether a file begins as a bundle does. git takes other files
// for other things: one with "gitdir:" names a repository on this disk, and a
// fetch from it would read what the caller may not.
func isBundle(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var head [len("# v2 git bundle\n")]byte
	n, err := io.ReadFull(f, head[:])
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
	}
	s := string(head[:n])
	return s == "# v2 git bundle\n" || s == "# v3 git bundle\n", err
}

// problem is why a run failed, as the report says it.
type problem struct {
	Reason string   `json:"reason"`
	Text   string   `json:"text"`
	Object string   `json:"object,omitempty"`
	Refs   []string `json:"refs,omitempty"`
	// Only for a mirror: what the forge has that was not expected, and what it
	// refused.
	Diverged []divergedRef `json:"diverged,omitempty"`
	Refused  []refusedRef  `json:"refused,omitempty"` // of a follow that found commits which exist only here
}

func (p *problem) Error() string { return p.Reason + ": " + p.Text }

func failure(reason, format string, args ...any) *problem {
	return &problem{Reason: reason, Text: fmt.Sprintf(format, args...)}
}

// The report of import.md, "The report".
type importReport struct {
	Result string `json:"result"`
	Source struct {
		DefaultBranch string `json:"default_branch,omitempty"`
		Refs          int    `json:"refs"`
		Bytes         int64  `json:"bytes"`
	} `json:"source"`
	Refs struct {
		Created   int `json:"created"`
		Moved     int `json:"moved"`
		Unchanged int `json:"unchanged"`
	} `json:"refs"`
	Kept         []keptRef      `json:"kept"`
	KeptTotal    int            `json:"kept_total,omitempty"`
	Refused      []refusedRef   `json:"refused"`
	RefusedTotal int            `json:"refused_total,omitempty"`
	Skipped      []skippedRef   `json:"skipped"`
	SkippedTotal int            `json:"skipped_total,omitempty"`
	OtherRefs    map[string]int `json:"other_refs"`
	New          struct {
		Commits      int   `json:"commits"`
		Tags         int   `json:"tags"`
		Contents     int   `json:"contents"`
		ContentBytes int64 `json:"content_bytes"`
	} `json:"new"`
	Warnings      []reportWarning `json:"warnings"`
	WarningsTotal int             `json:"warnings_total,omitempty"`
	LFS           struct {
		Pointers int      `json:"pointers"`
		Fetched  int      `json:"fetched"`
		Missing  []string `json:"missing"`
	} `json:"lfs"`
	Seconds struct {
		Fetch   int64 `json:"fetch"`
		Check   int64 `json:"check"`
		Convert int64 `json:"convert"`
		Refs    int64 `json:"refs"`
	} `json:"seconds"`
	Problem *problem `json:"problem,omitempty"`
}

type keptRef struct {
	Ref    string `json:"ref"`
	Here   string `json:"here"` // "": deleted here
	Source string `json:"source"`
}

type refusedRef struct {
	Ref    string `json:"ref"`
	Reason string `json:"reason"`
}

type skippedRef struct {
	Ref    string `json:"ref"`
	GitID  string `json:"git_id"`
	Reason string `json:"reason"` // "name" or "target"
}

type reportWarning struct {
	Message string         `json:"message"`
	Count   int            `json:"count"`
	Objects []format.GitID `json:"objects"`
}

// bytes is the report as it is stored: each list cut, with its total.
func (r *importReport) bytes() ([]byte, error) {
	r.Kept, r.KeptTotal = cutList(r.Kept)
	r.Refused, r.RefusedTotal = cutList(r.Refused)
	r.Skipped, r.SkippedTotal = cutList(r.Skipped)
	r.Warnings, r.WarningsTotal = cutList(r.Warnings)
	return json.Marshal(r)
}

func cutList[T any](list []T) ([]T, int) {
	if len(list) <= maxListed {
		return append([]T{}, list...), 0
	}
	return list[:maxListed], len(list)
}

// importRun is one run.
type importRun struct {
	*Importer
	j       *store.Job
	row     *store.ImportRun
	epoch   int64
	dir     string // of the git copy
	base    string // of the epoch: staging and bundle
	staging string
	url     string // of the source, or the path of the bundle
	bundle  bool
	cred    *store.ImportCredential
	budgets []access.Budget
	listed  []sourceRef // of the source before the fetch, without those skipped by name
	report  importReport
	release func()           // of the maintenance lock; nil: not held
	loaded  bool             // staging has what the source sent; the copy gets it with the lock
	follow  *store.FollowRow // nil: an import
}

// busyPause is the pause of a job whose repository has another one running.
const busyPause = 5 * time.Second

// Run is the work of the job of one import or follow (store.RunJob). An error
// puts the job back; every other end is written into the row.
func (im *Importer) Run(ctx context.Context, j *store.Job) (time.Duration, error) {
	mu, _ := im.runs.LoadOrStore(j.Repo, &sync.Mutex{})
	// A job that waited here would hold a worker: it goes back.
	if !mu.(*sync.Mutex).TryLock() {
		return busyPause, nil
	}
	defer mu.(*sync.Mutex).Unlock()
	switch j.Kind {
	case "follow":
		return im.followJob(ctx, j)
	case "mirror":
		return im.mirrorJob(ctx, j)
	case "follow_switch":
		return im.switchJob(ctx, j)
	}
	row, err := im.Store.ImportRun(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	if row == nil || row.State != "waiting" && row.State != "running" {
		im.cleanup(ctx, j.Repo, row)
		return store.Once, nil
	}
	x := &importRun{Importer: im, j: j, row: row}
	x.report.OtherRefs = map[string]int{}
	x.report.LFS.Missing = []string{}
	err = x.run(ctx)
	var failed *problem
	switch {
	case err == nil:
		return store.Once, nil
	case ctx.Err() != nil: // the server stops, or the job has another worker
		return 0, ctx.Err()
	case errors.Is(err, store.ErrImportStopped):
		// A lost job gives this too: then the files belong to who has it now.
		now, rerr := im.Store.ImportRun(ctx, j.Repo)
		if rerr != nil {
			return 0, rerr
		}
		if now != nil && now.StartedAt == row.StartedAt && (now.State == "waiting" || now.State == "running") {
			return 0, err
		}
		im.cleanup(ctx, j.Repo, row)
		return store.Once, nil
	case errors.Is(err, store.ErrImportMode) && !strings.HasSuffix(err.Error(), ": removing"):
		failed = failure("denied", "%v", err)
	case errors.Is(err, access.ErrDenied):
		failed = failure("denied", "%v", err)
	case errors.As(err, &failed):
	default:
		return 0, err
	}
	// Only the job keeps this: no text of git reaches the log.
	if failed.Reason == "unreachable" && j.Attempts < unreachableRuns {
		return 0, fmt.Errorf("import: %w: the source is unreachable", db.ErrUnavailable)
	}
	x.report.Result, x.report.Problem = "failed", failed
	report, err := x.report.bytes()
	if err != nil {
		return 0, err
	}
	if err := im.Store.ImportEnd(ctx, j.Repo, row.StartedAt, "failed", report); err != nil {
		return 0, err
	}
	im.cleanup(ctx, j.Repo, row)
	return store.Once, nil
}

// cleanup deletes staging and bundle, unless a newer import of this repository
// runs.
func (im *Importer) cleanup(ctx context.Context, repo format.RowID, mine *store.ImportRun) {
	im.files.Lock()
	defer im.files.Unlock()
	now, err := im.Store.ImportRun(ctx, repo)
	if err != nil || now != nil && (mine == nil || now.StartedAt != mine.StartedAt) && (now.State == "waiting" || now.State == "running") {
		return
	}
	for _, name := range []string{"import.git", "import.bundle"} {
		found, _ := filepath.Glob(filepath.Join(im.DataDir, "git", repo.String(), "*", name))
		for _, path := range found {
			if err := os.RemoveAll(path); err != nil {
				im.Log.Warn("delete the staging of an import", "cause", err.Error())
			}
		}
	}
}

// authorize is "whose rights": the account and the scope of the token that
// started the import, without its expiry.
func (x *importRun) authorize(ctx context.Context) (c *access.Caller, repo *store.Repo, err error) {
	if repo, err = x.Store.RepoByID(ctx, x.j.Repo); err != nil {
		return nil, nil, err
	}
	err = x.DB.Retry(ctx, func() error {
		tx, err := x.DB.Read.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		c, err = access.Resolve(ctx, tx, access.Credential{TokenID: x.row.Token, NoExpiry: true}, "import")
		var refused *access.Refused
		if errors.As(err, &refused) || errors.Is(err, access.ErrToken) {
			return failure("denied", "the token that started the import does not work any more")
		}
		if err != nil {
			return err
		}
		if err := access.Require(ctx, tx, c, access.Ask{Right: "import"}, &repo.Access, repo.Name); err != nil {
			return err
		}
		x.budgets, err = access.Budgets(ctx, tx, c, "upload_bytes_per_day", netip.Addr{})
		return err
	})
	return c, repo, err
}

func (x *importRun) check(tx *sql.Tx, ctx context.Context) error {
	if x.follow != nil {
		return store.FollowCheck(ctx, tx, x.j, x.follow.CreatedAt, x.epoch)
	}
	return store.ImportCheck(ctx, tx, x.j, x.row.StartedAt, x.epoch)
}

// still is check in the transaction that moves the refs.
func (x *importRun) still(ctx context.Context) func(*sql.Tx) error {
	return func(tx *sql.Tx) error { return x.check(tx, ctx) }
}

func (x *importRun) progress(ctx context.Context, phase string, done, total int) error {
	if x.follow != nil {
		return nil // shortcut: a follow shows no progress, only its report
	}
	return x.Store.ImportProgress(ctx, x.j, x.row.StartedAt, x.epoch, phase, int64(done), int64(total))
}

// watch ends the run within two seconds of a stop, or when the disk fills up.
func (x *importRun) watch(ctx context.Context, end context.CancelCauseFunc) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(watchEvery):
		}
		if err := x.diskFree(); err != nil {
			end(err)
			return
		}
		tx, err := x.DB.Read.BeginTx(ctx, nil)
		if err != nil {
			continue
		}
		err = x.check(tx, ctx)
		tx.Rollback()
		// A push must not go on while a removal closes the repository.
		pushes := x.j.Kind == "mirror" || x.j.Kind == "follow_switch"
		if errors.Is(err, store.ErrImportStopped) || pushes && errors.Is(err, store.ErrImportMode) {
			end(err)
			return
		}
	}
}

func (x *importRun) diskFree() error {
	share, err := diskShare(x.DataDir)
	if err != nil {
		return unavailable(err)
	}
	if share < LeastFreeImport {
		return failure("disk", "less than %d %% of the disk is free", int(LeastFreeImport*100))
	}
	return nil
}

func freeShare(dir string) (float64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, err
	}
	return float64(s.Bavail) / float64(s.Blocks), nil
}

type sourceRef struct {
	name string
	id   format.GitID
}

func (x *importRun) run(ctx context.Context) (err error) {
	if x.epoch, err = x.Store.Epoch(ctx, x.j.Repo, x.Server); err != nil {
		return err
	}
	_, repo, err := x.authorize(ctx)
	if err != nil {
		return err
	}
	if err := x.progress(ctx, "fetch", 0, 0); err != nil {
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
	x.url, x.bundle = x.row.URL, x.row.URL == ""
	if x.bundle {
		x.url = filepath.Join(x.base, "import.bundle")
		info, err := os.Stat(x.url)
		if errors.Is(err, fs.ErrNotExist) {
			return failure("bundle_lost", "the uploaded file is gone: send it again")
		}
		if err != nil {
			return unavailable(err)
		}
		x.report.Source.Bytes = info.Size()
		// Before git sees the file.
		if ok, err := isBundle(x.url); err != nil {
			return unavailable(err)
		} else if !ok {
			return failure("not_git", "the uploaded file is no git bundle")
		}
	} else if x.cred, err = x.row.Credential(x.key); err != nil {
		return failure("credential", "the credential cannot be opened: start the import again")
	}

	refs, err := x.list(ctx)
	if err != nil {
		return err
	}
	var listed []sourceRef
	for _, r := range refs {
		if format.CheckRefName(r.name) != nil {
			x.report.Skipped = append(x.report.Skipped, skippedRef{r.name, r.id.String(), "name"})
		} else {
			listed = append(listed, r)
		}
	}
	x.listed = listed
	found, err := x.reached(ctx, repo, listed)
	if err != nil {
		return err
	}
	var ids map[format.GitID]format.ID
	var take []sourceRef // the refs that may move
	if found != nil {
		x.report.Seconds.Fetch = seconds(started)
		ids, take = x.taken(listed, found)
	} else if ids, take, err = x.load(ctx, started); err != nil {
		return err
	}
	if len(x.report.Skipped) > maxListed {
		return failure("too_many_skipped", "%d refs cannot be held here", len(x.report.Skipped))
	}

	if err := x.objects(ctx, take); err != nil {
		return err
	}

	started = time.Now()
	if err := x.move(ctx, take, ids); err != nil {
		return err
	}
	if err := x.syncHeld(ctx, x.j.Repo, math.MaxInt64); err != nil {
		return err
	}
	x.release()
	x.report.Seconds.Refs = seconds(started)

	x.report.Result = "done"
	report, err := x.report.bytes()
	if err != nil {
		return err
	}
	if err := x.Store.ImportEnd(ctx, x.j.Repo, x.row.StartedAt, "done", report); err != nil {
		return err
	}
	x.cleanup(ctx, x.j.Repo, x.row)
	// The full repack makes the bitmap, and it is due at once.
	if err := os.Remove(filepath.Join(x.base, lastFull)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		x.Log.Warn("ask for a repack", "cause", err.Error())
	} else if err := x.Store.RepackDue(ctx, x.j.Repo); err != nil {
		x.Log.Warn("ask for a repack", "cause", err.Error())
	}
	if err := x.Store.Analyze(ctx); err != nil {
		x.Log.Warn("analyze after an import", "cause", err.Error())
	}
	return nil
}

// watched ends the context when the watcher says so. The caller defers stop with
// its error.
func (x *importRun) watched(ctx context.Context) (context.Context, func(*error)) {
	ctx, end := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.watch(ctx, end)
	}()
	return ctx, func(err *error) {
		// What the watcher saw is why the steps failed.
		if cause := context.Cause(ctx); *err != nil && cause != nil && !errors.Is(cause, context.Canceled) {
			*err = cause
		}
		end(nil)
		<-done
	}
}

// taken gives the refs that may move, of a list whose objects the refs here reach.
func (x *importRun) taken(listed []sourceRef, found map[format.GitID]store.GitFound) (ids map[format.GitID]format.ID, take []sourceRef) {
	ids = map[format.GitID]format.ID{}
	for _, r := range listed {
		f := found[r.id]
		if f.Kind == "commit" || f.Kind == "tag" && strings.HasPrefix(r.name, "refs/tags/") {
			ids[r.id], take = f.ID, append(take, r)
		} else {
			x.report.Skipped = append(x.report.Skipped, skippedRef{r.name, r.id.String(), "target"})
		}
	}
	return ids, take
}

func seconds(since time.Time) int64 { return int64(time.Since(since).Round(time.Second) / time.Second) }

// list is step 2: the branches and tags of the source.
func (x *importRun) list(ctx context.Context) ([]sourceRef, error) {
	var out bytes.Buffer
	ask := func() error {
		out.Reset()
		return x.network(ctx, Command{Plain: true, Dir: "/", Args: []string{"ls-remote", "--symref", x.url},
			Stdout: &out, MaxOutput: maxRefList, Timeout: lsRemoteTimeout})
	}
	err := ask()
	var p *problem
	if errors.As(err, &p) && p.Reason == "redirect" && !strings.HasSuffix(x.url, ".git") {
		x.url = strings.TrimSuffix(x.url, "/") + ".git"
		err = ask()
	}
	if err != nil {
		return nil, err
	}
	var refs []sourceRef
	var head, symref string
	clear(x.report.OtherRefs)
	for line := range strings.Lines(out.String()) {
		value, name, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if !ok || strings.HasSuffix(name, "^{}") {
			continue
		}
		if target, ok := strings.CutPrefix(value, "ref: "); ok {
			if name == "HEAD" {
				symref = target
			}
			continue
		}
		if len(value) == 64 {
			return nil, failure("sha256", "the source uses SHA-256 object ids")
		}
		var id format.GitID
		if err := id.UnmarshalText([]byte(value)); err != nil {
			return nil, failure("not_git", "the source gave no list of refs")
		}
		switch {
		case name == "HEAD":
			head = value
		case strings.HasPrefix(name, "refs/heads/"), strings.HasPrefix(name, "refs/tags/"):
			refs = append(refs, sourceRef{name, id})
		default:
			parts := strings.SplitN(name, "/", 3)
			kind := strings.Join(parts[:min(2, len(parts))], "/")
			// The source chooses the names: the report stays bounded.
			if _, ok := x.report.OtherRefs[kind]; !ok && (len(x.report.OtherRefs) >= maxListed || len(kind) > 250) {
				kind = "other"
			}
			x.report.OtherRefs[kind]++
		}
	}
	if len(refs) == 0 {
		return nil, failure("empty", "the source has no branch and no tag")
	}
	// A bundle tells no symbolic ref, only the commit of HEAD.
	if symref == "" && head != "" {
		for _, name := range []string{"refs/heads/main", "refs/heads/master", ""} {
			i := slices.IndexFunc(refs, func(r sourceRef) bool {
				return r.id.String() == head && strings.HasPrefix(r.name, "refs/heads/") && (name == "" || r.name == name)
			})
			if i >= 0 {
				symref = refs[i].name
				break
			}
		}
	}
	x.report.Source.DefaultBranch, x.report.Source.Refs = symref, len(refs)
	return refs, nil
}

// reached says whether the refs of this repository already reach every id of the
// list. Then it gives what the pool has under each, else nil. A draft does not
// count: the git copy may lack its objects.
func (x *importRun) reached(ctx context.Context, repo *store.Repo, refs []sourceRef) (map[format.GitID]store.GitFound, error) {
	tips, err := x.Store.RefTips(ctx, repo.Access.ID)
	if err != nil {
		return nil, err
	}
	is := map[format.GitID]bool{}
	for _, id := range tips {
		is[id] = true
	}
	var rest []format.GitID // not the tip of a ref
	var all []format.GitID
	for _, r := range refs {
		all = append(all, r.id)
		if !is[r.id] {
			rest = append(rest, r.id)
		}
	}
	found, err := x.Store.GitObjects(ctx, repo.Pool, all)
	if err != nil {
		return nil, err
	}
	var in strings.Builder
	for _, id := range rest {
		// A tag object counts only as the value of a ref: a walk would peel it.
		if found[id].Kind != "commit" {
			return nil, nil
		}
		in.WriteString(id.String() + "\n")
	}
	if len(rest) == 0 {
		return found, nil
	}
	var missing, unreached bytes.Buffer
	if err := Run(ctx, Command{GitDir: x.dir, Args: []string{"cat-file", "--batch-check"}, Stdin: strings.NewReader(in.String()), Stdout: &missing}); err != nil {
		return nil, err
	}
	if strings.Contains(missing.String(), " missing\n") {
		return nil, nil
	}
	err = Run(ctx, Command{GitDir: x.dir, Args: []string{"rev-list", "--max-count=1", "--stdin", "--not", "--all"},
		Stdin: strings.NewReader(in.String()), Stdout: &unreached})
	if err != nil || unreached.Len() > 0 {
		return nil, err
	}
	return found, nil
}

// load is steps 3 to 7: fetch, check, convert, and the packs to the git copy. It
// gives the native id of each value and the refs that may move.
func (x *importRun) load(ctx context.Context, started time.Time) (map[format.GitID]format.ID, []sourceRef, error) {
	refs, err := x.fetch(ctx)
	if err != nil {
		return nil, nil, err
	}
	brought, err := x.brought(ctx)
	if err != nil {
		return nil, nil, err
	}
	x.report.Seconds.Fetch = seconds(started)

	started = time.Now()
	if err := x.progress(ctx, "check", 0, 0); err != nil {
		return nil, nil, err
	}
	warned, err := CheckPacks(ctx, x.staging, x.strict, memoryLimit())
	var bad *ObjectError
	switch {
	case errors.As(err, &bad):
		return nil, nil, &problem{Reason: "bad_object", Text: x.safe(bad.Line), Object: objectID.FindString(bad.Line)}
	case outOfMemory(err):
		return nil, nil, failure("memory", "git needs more memory than a quarter of the machine")
	case err != nil:
		return nil, nil, err
	}
	x.report.Warnings = nil
	for _, w := range warned {
		x.report.Warnings = append(x.report.Warnings, reportWarning{w.Message, w.Count, w.Objects})
	}
	x.report.Seconds.Check = seconds(started)

	started = time.Now()
	var take []sourceRef
	var tips []format.GitID
	for _, r := range refs {
		if r.kind == "commit" || r.kind == "tag" && strings.HasPrefix(r.name, "refs/tags/") {
			take, tips = append(take, r.sourceRef), append(tips, r.id)
		} else {
			x.report.Skipped = append(x.report.Skipped, skippedRef{r.name, r.id.String(), "target"})
		}
	}
	slices.SortFunc(tips, compareGit)
	tips = slices.Compact(tips)
	ids, converted, err := x.convert(ctx, brought, tips)
	if err != nil {
		return nil, nil, err
	}
	x.report.New.Commits, x.report.New.Tags = converted.Commits, converted.Tags
	x.report.New.Contents, x.report.New.ContentBytes = converted.Contents, converted.ContentBytes
	x.report.LFS.Pointers = converted.Pointers
	no := map[format.GitID]bool{}
	for _, id := range converted.Skipped {
		no[id] = true
	}
	take = slices.DeleteFunc(take, func(r sourceRef) bool {
		if no[r.id] {
			x.report.Skipped = append(x.report.Skipped, skippedRef{r.name, r.id.String(), "target"})
		}
		return no[r.id]
	})
	x.loaded = true
	x.report.Seconds.Convert = seconds(started)
	return ids, take, nil
}

type stagedRef struct {
	sourceRef
	kind string
}

// staged gives the branches and tags of staging.
func (x *importRun) staged(ctx context.Context) ([]stagedRef, error) {
	var out bytes.Buffer
	if err := Run(ctx, Command{GitDir: x.staging, Args: []string{"for-each-ref", "--format=%(objectname) %(objecttype) %(refname)",
		"refs/heads", "refs/tags"}, Stdout: &out}); err != nil {
		return nil, err
	}
	var refs []stagedRef
	for line := range strings.Lines(out.String()) {
		f := strings.SplitN(strings.TrimSuffix(line, "\n"), " ", 3)
		var r stagedRef
		if len(f) != 3 || r.id.UnmarshalText([]byte(f[0])) != nil {
			return nil, fmt.Errorf("%w: git for-each-ref: %q", db.ErrUnavailable, line)
		}
		r.kind, r.name = f[1], f[2]
		if format.CheckRefName(r.name) != nil {
			continue // listed by name already
		}
		refs = append(refs, r)
	}
	return refs, nil
}

// prepare makes staging, or keeps what a crash left.
func (x *importRun) prepare(ctx context.Context) error {
	packs, err := filepath.Glob(filepath.Join(x.staging, "objects", "pack", "*.pack"))
	if err != nil {
		return unavailable(err)
	}
	// What another import or follow left is not of this source: its objects would
	// count as sent to this repository.
	at := x.row.StartedAt
	if x.follow != nil {
		at = x.follow.CreatedAt // the row of a follow has no start
	}
	mark, run := filepath.Join(x.staging, "tal-run"), strconv.FormatInt(at, 10)
	if had, err := os.ReadFile(mark); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return unavailable(err)
	} else if string(had) != run {
		if err := os.RemoveAll(x.staging); err != nil {
			return unavailable(err)
		}
		packs = nil
	}
	// A pack without the number of objects that were sent, left by a crash, is
	// fetched again.
	for _, p := range packs {
		if _, err := os.Stat(strings.TrimSuffix(p, ".pack") + ".count"); err != nil {
			if err := os.RemoveAll(x.staging); err != nil {
				return unavailable(err)
			}
			break
		}
	}
	err = filepath.WalkDir(x.staging, func(path string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() && (strings.HasSuffix(path, ".lock") || strings.HasPrefix(e.Name(), "tmp_")) {
			err = os.Remove(path)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
	if err != nil {
		return unavailable(err)
	}
	if _, err := os.Stat(filepath.Join(x.staging, "HEAD")); err != nil {
		if err := Run(ctx, Command{Args: []string{"init", "--bare", "--quiet", "--template=", "--object-format=sha1", x.staging}}); err != nil {
			return err
		}
	}
	if err := os.WriteFile(mark, []byte(run), 0o600); err != nil {
		return unavailable(err)
	}
	info := filepath.Join(x.staging, "objects", "info")
	// The path is relative: a restart renames the directory of the epoch.
	err = errors.Join(os.MkdirAll(info, 0o700), os.WriteFile(filepath.Join(info, "alternates"), []byte("../../r.git/objects\n"), 0o600))
	if err != nil {
		return unavailable(err)
	}
	return nil
}

// fetch is step 3. It gives the branches and tags of staging.
func (x *importRun) fetch(ctx context.Context) ([]stagedRef, error) {
	if err := x.prepare(ctx); err != nil {
		return nil, err
	}
	if err := x.transfer(ctx); err != nil {
		return nil, err
	}
	refs, err := x.staged(ctx)
	if err != nil {
		return nil, err
	}
	// git can end with 0 and bring nothing: a shallow source does that. A ref
	// that the source got or lost meanwhile is no sign of it.
	have := map[string]bool{}
	for _, r := range refs {
		have[r.name] = true
	}
	gone := map[string]bool{}
	for _, r := range x.listed {
		if !have[r.name] {
			gone[r.name] = true
		}
	}
	if len(gone) > 0 {
		again, err := x.list(ctx)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(again, func(r sourceRef) bool { return gone[r.name] }) {
			return nil, failure("shallow", "the source sends no history for some of its refs, as a shallow repository does")
		}
	}
	// git does not load an object that it can borrow. What is borrowed and not
	// readable here has to come from the source, so that the origin rule can see it.
	brought, err := x.brought(ctx)
	if err != nil {
		return nil, err
	}
	var borrowed []format.GitID
	for _, r := range refs {
		if _, ok := slices.BinarySearchFunc(brought, r.id, compareGit); !ok {
			borrowed = append(borrowed, r.id)
		}
	}
	readable, err := x.Store.Reachable(ctx, x.j.Repo, borrowed)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(readable, false) {
		return refs, nil
	}
	if err := x.transfer(ctx, "--refetch"); err != nil {
		return nil, err
	}
	return x.staged(ctx)
}

var packHeader = regexp.MustCompile(`^--pack_header=\d+,(\d+)$`)

// sentCount reads from the trace of git fetch how many objects the sender put
// into the pack: an argument of its index-pack. The trace holds the address and
// text of the source too, so nothing else counts. nil: there is none.
func sentCount(trace []byte) []byte {
	for line := range bytes.Lines(trace) {
		var e struct {
			Event string
			Argv  []string
		}
		if json.Unmarshal(line, &e) != nil || e.Event != "child_start" || !slices.Contains(e.Argv, "index-pack") {
			continue
		}
		for _, arg := range e.Argv {
			if m := packHeader.FindStringSubmatch(arg); m != nil {
				return []byte(m[1])
			}
		}
	}
	return nil
}

// transfer is one git fetch into staging. Beside each new pack it keeps the
// number of objects that the sender put into it.
func (x *importRun) transfer(ctx context.Context, more ...string) error {
	trace := filepath.Join(x.base, "import.trace")
	defer os.Remove(trace)
	if err := os.Remove(trace); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return unavailable(err)
	}
	args := append([]string{"-c", "fetch.unpackLimit=1", "fetch", "--prune", "--no-tags", "--no-write-fetch-head",
		"--no-auto-gc", "--no-recurse-submodules"}, more...)
	args = append(args, x.url, "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
	err := x.network(ctx, Command{GitDir: x.staging, Args: args, Env: []string{"GIT_TRACE2_EVENT=" + trace},
		DataLimit: memoryLimit(), Timeout: otherTimeout})
	if err != nil {
		return err
	}
	if loose, _ := filepath.Glob(filepath.Join(x.staging, "objects", "[0-9a-f][0-9a-f]", "*")); len(loose) > 0 {
		return failure("not_git", "the source serves plain files and not the git protocol")
	}
	packs, err := filepath.Glob(filepath.Join(x.staging, "objects", "pack", "*.pack"))
	if err != nil {
		return unavailable(err)
	}
	var sent []byte
	for _, p := range packs {
		count := strings.TrimSuffix(p, ".pack") + ".count"
		if _, err := os.Stat(count); err == nil {
			continue
		}
		if sent == nil {
			if x.bundle {
				sent, err = bundleCount(x.url)
			} else {
				var b []byte
				b, err = os.ReadFile(trace)
				sent = sentCount(b)
			}
			if err != nil || sent == nil {
				return failure("not_git", "the source did not say how many objects it sends")
			}
		}
		if err := os.WriteFile(count, sent, 0o600); err != nil {
			return unavailable(err)
		}
	}
	return nil
}

// bundleCount reads the number of objects from the pack header of a bundle,
// which stands after its first empty line.
func bundleCount(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
		if len(line) == 1 && line[0] == '\n' {
			break
		}
	}
	var hdr [12]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil || string(hdr[:4]) != "PACK" {
		return nil, fmt.Errorf("no pack in the bundle")
	}
	return strconv.AppendUint(nil, uint64(binary.BigEndian.Uint32(hdr[8:])), 10), nil
}

// brought is the sorted list of the objects that came in the transfers: of each
// pack the first N by offset. What git added to complete a difference does not
// count.
func (x *importRun) brought(ctx context.Context) ([]format.GitID, error) {
	counts, err := filepath.Glob(filepath.Join(x.staging, "objects", "pack", "*.count"))
	if err != nil {
		return nil, unavailable(err)
	}
	var out []format.GitID
	for _, path := range counts {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, unavailable(err)
		}
		n, err := strconv.Atoi(string(b))
		if err != nil {
			return nil, unavailable(err)
		}
		idx, err := os.Open(strings.TrimSuffix(path, ".count") + ".idx")
		if err != nil {
			return nil, unavailable(err)
		}
		var list bytes.Buffer
		err = Run(ctx, Command{GitDir: x.staging, Args: []string{"show-index"}, Stdin: idx, Stdout: &list})
		idx.Close()
		if err != nil {
			return nil, err
		}
		type object struct {
			offset int64
			id     format.GitID
		}
		var all []object
		for line := range strings.Lines(list.String()) {
			var o object
			f := strings.Fields(line)
			if len(f) < 2 || o.id.UnmarshalText([]byte(f[1])) != nil {
				return nil, fmt.Errorf("%w: git show-index: %q", db.ErrUnavailable, line)
			}
			if o.offset, err = strconv.ParseInt(f[0], 10, 64); err != nil {
				return nil, unavailable(err)
			}
			all = append(all, o)
		}
		slices.SortFunc(all, func(a, b object) int { return int(a.offset - b.offset) })
		for _, o := range all[:min(n, len(all))] {
			out = append(out, o.id)
		}
	}
	slices.SortFunc(out, compareGit)
	return slices.Compact(out), nil
}

var objectID = regexp.MustCompile(`\b[0-9a-f]{40}\b`)

// convert is step 5.
func (x *importRun) convert(ctx context.Context, brought, tips []format.GitID) (map[format.GitID]format.ID, Report, error) {
	var total bytes.Buffer
	if len(tips) > 0 {
		var in strings.Builder
		for _, id := range tips {
			in.WriteString(id.String() + "\n")
		}
		if err := Run(ctx, Command{GitDir: x.staging, Args: []string{"rev-list", "--count", "--ignore-missing", "--stdin"},
			Stdin: strings.NewReader(in.String()), Stdout: &total, Timeout: otherTimeout}); err != nil {
			return nil, Report{}, err
		}
	}
	n, _ := strconv.Atoi(strings.TrimSpace(total.String()))
	if err := x.progress(ctx, "convert", 0, n); err != nil {
		return nil, Report{}, err
	}
	ids, report, err := Convert(ctx, x.Store, x.j.Repo, x.staging, brought, tips, ConvertOptions{
		// Two runs share the processors.
		Workers: max(1, runtime.NumCPU()/2),
		Check: func(tx *sql.Tx) error {
			if err := x.diskFree(); err != nil {
				return err
			}
			return x.check(tx, ctx)
		},
		Progress: func(done int) { x.progress(ctx, "convert", done, n) }, // the next batch checks again
	})
	var removed *store.RemovedError
	switch {
	case err == nil:
	case errors.As(err, &removed):
		err = failure("removed", "the source has what a removal took out of this server")
	case errors.Is(err, format.ErrTooLarge):
		err = failure("too_large", "%s", x.safe(err.Error()))
	case errors.Is(err, format.ErrInvalid):
		p := failure("bad_object", "%s", x.safe(err.Error()))
		if _, id, ok := strings.Cut(err.Error(), "missing object "); ok {
			p.Reason, p.Object = "missing_object", objectID.FindString(id)
		}
		err = p
	}
	return ids, report, err
}

// lock takes the maintenance lock, if the run has not got it, and gives the copy
// the packs of staging. It is held until the copy has the refs. The downloads of
// LFS objects come before it: maintenance does not wait for them.
func (x *importRun) lock(ctx context.Context) (err error) {
	if x.release != nil {
		return nil
	}
	if x.release, err = x.Maintenance(ctx, x.j.Repo); err != nil || !x.loaded {
		return err
	}
	return x.give()
}

// give is step 7: the packs of staging go into the git copy.
func (x *importRun) give() error {
	indexes, err := filepath.Glob(filepath.Join(x.staging, "objects", "pack", "*.idx"))
	if err != nil {
		return unavailable(err)
	}
	to := filepath.Join(x.dir, "objects", "pack")
	for _, idx := range indexes {
		stem := strings.TrimSuffix(idx, ".idx")
		// git sees a pack when its index is there, so that one comes last.
		for _, ext := range []string{".pack", ".rev", ".idx"} {
			// A new time: no ref reaches the objects yet, and a repack deletes
			// such objects of an old pack.
			now := time.Now()
			target := filepath.Join(to, filepath.Base(stem)+ext)
			if err := os.Chtimes(stem+ext, now, now); err != nil {
				if ext == ".rev" && errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return unavailable(err)
			}
			if err := os.Link(stem+ext, target); errors.Is(err, fs.ErrExist) {
				err = os.Chtimes(target, now, now)
				if err != nil {
					return unavailable(err)
				}
			} else if err != nil {
				return unavailable(err)
			}
		}
	}
	d, err := os.Open(to)
	if err != nil {
		return unavailable(err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return unavailable(err)
	}
	return nil
}

// The moves after which an import may still move a ref (import.md, "Which refs
// move").
var jobVias = map[string]bool{"import": true, "follow": true, "fork": true}

// move is steps 8 and 9.
func (x *importRun) move(ctx context.Context, refs []sourceRef, ids map[format.GitID]format.ID) error {
	fault.Point("import.before_refs")
	// Also without new packs: what a ref reached may have no ref by now.
	if err := x.lock(ctx); err != nil {
		return err
	}
	_, repo, err := x.authorize(ctx)
	if err != nil {
		return err
	}
	here, err := x.Store.MovedRefs(ctx, x.j.Repo)
	if err != nil {
		return err
	}
	// Only a repository without a branch takes a default branch from an import.
	tips, err := x.Store.RefTips(ctx, x.j.Repo)
	if err != nil {
		return err
	}
	branch := defaultOf(refs, x.report.Source.DefaultBranch, repo.DefaultBranch)
	for name := range tips {
		if strings.HasPrefix(name, "refs/heads/") {
			branch = ""
		}
	}
	// The default branch goes first, so that the first transaction can set it.
	slices.SortFunc(refs, func(a, b sourceRef) int {
		if a.name == branch || b.name == branch {
			if a.name == branch {
				return -1
			}
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	var moves []store.Move
	source := map[string]format.GitID{}
	for _, r := range refs {
		id, ok := ids[r.id]
		if !ok {
			return fmt.Errorf("%w: no changeset for %s", db.ErrUnavailable, r.id)
		}
		source[r.name] = r.id
		h, had := here[r.name]
		switch {
		case had && h.ID != nil && h.Git == r.id:
			x.report.Refs.Unchanged++
		case had && !jobVias[h.Via]:
			x.kept(r.name, h, r.id)
		default:
			moves = append(moves, store.Move{Ref: r.name, Old: h.ID, New: &id, Force: true})
		}
	}
	just := slices.Collect(maps.Values(ids))
	done := 0
	for part := range slices.Chunk(moves, movesAtOnce) {
		caller, _, err := x.authorize(ctx)
		if err != nil {
			return err
		}
		if err := x.progress(ctx, "refs", done, len(moves)); err != nil {
			return err
		}
		out, err := x.Store.MoveRefs(ctx, store.MoveCall{Repo: x.j.Repo, Caller: caller, Epoch: x.epoch, Via: "import",
			Moves: part, JustStored: just, DefaultBranch: branch, Still: x.still(ctx)})
		if err != nil {
			return err
		}
		branch = "" // once
		for i, m := range out {
			name := part[i].Ref
			switch {
			case errors.Is(m.Refused, store.ErrMoved):
				x.kept(name, here[name], source[name])
			case m.Refused != nil:
				x.report.Refused = append(x.report.Refused, refusedRef{name, m.Refused.Error()})
			case m.MoveNo == 0:
				x.report.Refs.Unchanged++
			case part[i].Old == nil:
				x.report.Refs.Created++
			default:
				x.report.Refs.Moved++
			}
		}
		done += len(part)
	}
	return nil
}

func (x *importRun) kept(name string, h store.HereRef, source format.GitID) {
	k := keptRef{Ref: name, Source: source.String()}
	if h.ID != nil {
		k.Here = h.Git.String()
	}
	x.report.Kept = append(x.report.Kept, k)
}

// defaultOf is the default branch of a repository that had no branch: that of
// the source if it came, else ours if it came, else master, else the first.
func defaultOf(refs []sourceRef, source, ours string) string {
	var branches []string
	for _, r := range refs {
		if strings.HasPrefix(r.name, "refs/heads/") {
			branches = append(branches, r.name)
		}
	}
	for _, name := range []string{source, ours, "refs/heads/master"} {
		if slices.Contains(branches, name) {
			return name
		}
	}
	if len(branches) == 0 {
		return ""
	}
	return slices.Min(branches)
}

// network runs one git command that reaches the source: an address through the
// proxy, or the bundle file.
func (x *importRun) network(ctx context.Context, cmd Command) error {
	settings := [][2]string{}
	var p *proxy
	if !x.bundle {
		var err error
		if p, err = startProxy(ctx, x.out, func(n int) bool {
			_, ok := x.Limiter.Take("upload_bytes_per_day", x.budgets, int64(n))
			return ok
		}); err != nil {
			return err
		}
		settings = append(settings, [2]string{"http.proxy", p.url}, [2]string{"http.proxyAuthMethod", "basic"},
			[2]string{"http.followRedirects", "false"}, [2]string{"http.lowSpeedLimit", "1000"},
			[2]string{"http.lowSpeedTime", strconv.Itoa(slowSeconds)})
		if x.cred != nil {
			// In the environment, so that it stands in no process list.
			settings = append(settings, [2]string{"http." + x.url + ".extraHeader", "Authorization: Basic " + x.basic()})
		}
		cmd.Env = append(cmd.Env, "GIT_ALLOW_PROTOCOL=https")
		if importCA != "" {
			cmd.Env = append(cmd.Env, "GIT_SSL_CAINFO="+importCA)
		}
	} else {
		cmd.Env = append(cmd.Env, "GIT_ALLOW_PROTOCOL=file")
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT="+strconv.Itoa(len(settings)))
	for i, s := range settings {
		cmd.Env = append(cmd.Env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, s[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, s[1]))
	}
	err := Run(ctx, cmd)
	var refused error
	if p != nil {
		var n int64
		n, refused = p.close()
		x.report.Source.Bytes += n
	}
	if err == nil && refused == nil || ctx.Err() != nil {
		return err
	}
	var git *Error
	var text string
	if errors.As(err, &git) {
		text = string(git.Stderr)
	}
	reason := x.reason(text, refused, err)
	if reason == "" {
		return err
	}
	if text == "" {
		text = fmt.Sprint(errors.Join(refused, err))
	}
	return &problem{Reason: reason, Text: x.safe(text)}
}

func (x *importRun) basic() string {
	return base64.StdEncoding.EncodeToString([]byte(x.cred.User + ":" + x.cred.Password))
}

var (
	redirected = regexp.MustCompile(`returned error: 30[12378]\b|unable to update url base from redirection`)
	noAccess   = regexp.MustCompile(`Authentication failed|could not read (Username|Password)|returned error: 40[134]\b|repository '[^\n]*' not found`)
)

// reason is the word of the report for a git command that reached no good end.
// "": a fault of this server.
func (x *importRun) reason(stderr string, refused, err error) string {
	switch {
	case errors.Is(refused, errBytes):
		return "limit"
	case errors.Is(refused, ErrAddress):
		return "address"
	case errors.Is(err, format.ErrTooLarge):
		return "too_large"
	case outOfMemory(err):
		return "memory"
	case errors.Is(err, context.DeadlineExceeded):
		return "unreachable"
	case !verdict(err):
		return ""
	case redirected.MatchString(stderr):
		return "redirect"
	case noAccess.MatchString(stderr):
		return "credential"
	case x.bundle, strings.Contains(stderr, "not valid: is this a git repository"), strings.Contains(stderr, "does not appear to be a git repository"):
		return "not_git"
	}
	return "unreachable"
}

func outOfMemory(err error) bool {
	var git *Error
	if !errors.As(err, &git) {
		return false
	}
	text := strings.ToLower(string(git.Stderr))
	return strings.Contains(text, "out of memory") || strings.Contains(text, "cannot allocate memory") || strings.Contains(text, "mmap failed")
}

// safe is text of git as it may stand in a report: without the credential and
// control characters, at most 4 KiB.
func (x *importRun) safe(text string) string {
	if x.cred != nil {
		for _, secret := range []string{x.basic(), x.cred.Password} {
			if secret != "" {
				text = strings.ReplaceAll(text, secret, "…")
			}
		}
	}
	text = strings.Map(func(r rune) rune {
		if r != '\n' && !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(text))
	if len(text) > maxProblemText {
		text = strings.ToValidUTF8(text[:maxProblemText], "")
	}
	return text
}
