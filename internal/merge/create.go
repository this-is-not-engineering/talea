// Package merge makes changesets for callers who have no checkout: in step 1
// changeset_create. docs/design/writing.md is the specification.
package merge

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"maps"
	"net/netip"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The limits of writing.md, "Limits". The api package limits the request body.
const (
	maxChanges    = 2000
	maxEdits      = 1000
	maxFileEdits  = 100
	maxEditFile   = 1 << 20
	maxAttributes = 1 << 20
	maxLink       = 4095
	maxShown      = 50 // entries of details.paths
	minCharge     = 4 << 10
)

// Variables only for the tests.
var (
	callTime = 50 * time.Second
	clock    = time.Now
)

// Merger makes the changesets of one server.
type Merger struct {
	graph   *read.Reader // merge bases
	db      *db.DB
	store   *store.Store
	limiter *access.Limiter
	key     ed25519.PrivateKey

	// For land: this server, its git copies and the locks of its branches.
	server format.RowID
	copies GitCopy
	locks  sync.Map

	// PublicURL is the address of this server: a .lfsconfig that names it
	// names no other one.
	PublicURL string
}

// New gives the merger of a server. key signs the commits that it writes.
func New(d *db.DB, s *store.Store, l *access.Limiter, key ed25519.PrivateKey) *Merger {
	// shortcut: a second commit graph beside the one of package read; share it
	// if its memory matters.
	return &Merger{db: d, store: s, limiter: l, key: key, graph: read.New(s)}
}

// ChangesetCreate is the input of changeset_create.
type ChangesetCreate struct {
	Repo     string   `json:"repo"`
	ParentID *string  `json:"parent_id" jsonschema:"changeset at which you read the files; null for the first one of a repository"`
	Message  string   `json:"message"`
	Changes  []Change `json:"changes" jsonschema:"one for each path, with one of edits, text, content_id, from, submodule_id, delete"`
	Replaces string   `json:"replaces,omitempty" jsonschema:"draft that this is a new version of"`
	Time     *int64   `json:"time,omitempty" jsonschema:"whole seconds since 1970, default now; the same call with the same time gives the same changeset"`
}

// Change is what happens to one path.
type Change struct {
	Path          string  `json:"path"`
	Edits         []Edit  `json:"edits,omitempty" jsonschema:"each old text must stand exactly once in the parent's file"`
	Text          *string `json:"text,omitempty" jsonschema:"whole file, or target of a link"`
	ContentID     string  `json:"content_id,omitempty" jsonschema:"uploaded bytes"`
	From          *From   `json:"from,omitempty" jsonschema:"copy this entry; with delete of the old path, a move"`
	SubmoduleID   string  `json:"submodule_id,omitempty"`
	Delete        bool    `json:"delete,omitempty"`
	BaseContentID string  `json:"base_content_id,omitempty" jsonschema:"content_id you read here; needed to replace a file without edits"`
	Mode          string  `json:"mode,omitempty" jsonschema:"file, exec or link; default as in the parent"`
}

// From names an entry of a readable revision.
type From struct {
	Rev  string `json:"rev"`
	Path string `json:"path"`
}

// ChangesetCreateOutput is the answer of changeset_create.
type ChangesetCreateOutput struct {
	ChangesetID     format.ID    `json:"changeset_id"`
	GitID           format.GitID `json:"git_id"`
	Time            int64        `json:"time"` // of the commit, in seconds
	Existed         bool         `json:"existed"`
	ExpiresAt       int64        `json:"expires_at"` // of the draft, in microseconds
	NormalizedPaths []string     `json:"normalized_paths,omitempty"`
	LFSPaths        []string     `json:"lfs_paths,omitempty"` // stored as pointers

	changed []string // paths, for Text
	cleanup func()
}

// Cleanup deletes the files that no row needs. Call it after the answer is sent.
func (o ChangesetCreateOutput) Cleanup() {
	if o.cleanup != nil {
		o.cleanup()
	}
}

// Text is the answer for an agent.
func (o ChangesetCreateOutput) Text() string {
	var b strings.Builder
	files := "files"
	if len(o.changed) == 1 {
		files = "file"
	}
	fmt.Fprintf(&b, "== draft %s, git %s\n== %d %s changed: %s\n", o.ChangesetID, o.GitID, len(o.changed), files, shown(o.changed))
	if len(o.NormalizedPaths) > 0 {
		fmt.Fprintf(&b, "== line ends changed to LF by .gitattributes: %s\n", shown(o.NormalizedPaths))
	}
	if len(o.LFSPaths) > 0 {
		fmt.Fprintf(&b, "== stored in Git LFS by .gitattributes: %s\n", shown(o.LFSPaths))
	}
	fmt.Fprintf(&b, "== it is on no branch and expires %s\n", time.UnixMicro(o.ExpiresAt).UTC().Format(time.DateOnly))
	return b.String()
}

// maxListed keeps the text for an agent within its 24 KiB (reading.md).
const maxListed = 8 << 10

// shown keeps hidden characters out of the text for an agent.
func shown(paths []string) string {
	var b strings.Builder
	for i, p := range paths {
		s := read.PathOut([]byte(p))
		if i > 0 {
			if b.Len()+len(s) > maxListed {
				fmt.Fprintf(&b, " and %d more", len(paths)-i)
				break
			}
			b.WriteString(", ")
		}
		b.WriteString(s)
	}
	return b.String()
}

// Error refuses a whole call. errors.Is finds its code.
type Error struct {
	Code       error // ErrNotFound, ErrDenied, ErrConflict, ErrInvalid, ErrTooLarge or ErrRateLimited
	Message    string
	Details    map[string]any
	RetryAfter time.Duration // for a limit that waiting helps
	GitLines   []string      // what git prints for checks_missing
}

func (e *Error) Error() string { return e.Code.Error() + ": " + e.Message }
func (e *Error) Unwrap() error { return e.Code }

func refuse(code error, details map[string]any, message string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(message, args...), Details: details}
}

func tooLarge(limit string, max, value int, path string) *Error {
	d := map[string]any{"limit": limit, "max": max}
	if value > 0 {
		d["value"] = value
	}
	if path != "" {
		d["path"] = path
	}
	return refuse(format.ErrTooLarge, d, "the limit %s is %d", limit, max)
}

func badField(field, reason, message string) *Error {
	return refuse(format.ErrInvalid, map[string]any{"field": field, "reason": reason}, "%s", message)
}

// change is one entry of changes on its way to a format.Change.
type change struct {
	in     *Change
	path   []byte        // nil: the input cannot be used
	old    *format.Entry // the entry of the parent; nil: none
	source *store.Readable
	mode   format.Mode // of the new entry; ModeDeleted: removed
	id     format.ID
	link   format.GitID // of a submodule
	data   []byte       // new bytes that this call brings; nil: none
	object *object      // the LFS object that data is the pointer of
	faults []Fault
	// normalized: .gitattributes changed the bytes. same: nothing changes.
	normalized, same bool
}

func (c *change) fault(f Fault) {
	f.Path = c.in.Path
	c.faults = append(c.faults, f)
}

func (c *change) refuse(reason string) { c.fault(Fault{Reason: reason}) }

func (c *change) ok() bool { return len(c.faults) == 0 }

// sentBytes is the size of the text or the edited file of c.
func (c *change) sentBytes() int64 {
	if c.object != nil {
		return int64(len(c.object.data))
	}
	return int64(len(c.data))
}

// written: c brings a new entry that would be stored.
func (c *change) written() bool { return c.ok() && !c.same && c.mode != format.ModeDeleted }

func (c *change) regular() bool { return c.mode == format.ModeFile || c.mode == format.ModeExecutable }

// object is the large file of a change on an LFS path: history gets its pointer,
// and the repository its bytes.
type object struct {
	id   format.ID
	data []byte // nil: an upload of the caller
}

// stored writes the bytes that came with the call, for store.NewChangeset.
func (m *Merger) stored(ctx context.Context, repo format.RowID, o *object) (store.Object, *store.Content, error) {
	out := store.Object{ID: o.id}
	if o.data == nil {
		return out, nil, nil
	}
	content, err := m.store.WriteContent(ctx, repo, bytes.NewReader(o.data), int64(len(o.data)), store.MaxContent)
	out.Content = content
	return out, content, err
}

// call is one run of Create.
type call struct {
	m       *Merger
	repo    *store.Repo
	parent  *store.Readable // nil: parent_id is null
	changes []*change
	byPath  map[string]*change
	// pointer remembers which contents are Git LFS pointers: to read a
	// compressed one costs all of it.
	pointer map[format.ID]*format.Pointer
}

// Create stores the changes against parent_id as one draft. It moves no branch.
// All faults of the changes are collected, and a refused call writes nothing.
func (m *Merger) Create(ctx context.Context, c *access.Caller, in ChangesetCreate) (out ChangesetCreateOutput, err error) {
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, callTime)
	defer func() {
		if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && outer.Err() == nil {
			err = refuse(format.ErrTooLarge, map[string]any{"limit": "time", "max": int(callTime.Seconds())},
				"the call took too long: send fewer files")
		}
		cancel()
	}()

	k := &call{m: m, byPath: map[string]*change{}, pointer: map[format.ID]*format.Pointer{}}
	var name, email string
	if err := m.view(ctx, func(tx *sql.Tx) (err error) {
		if k.repo, err = writable(ctx, tx, c, in.Repo); err != nil {
			return err
		}
		name, email, err = access.Ident(ctx, tx, c.Principal)
		return err
	}); err != nil {
		return out, err
	}
	now := clock()
	seconds, err := checkCall(in, now)
	if err != nil {
		return out, err
	}
	var parents []format.ID
	if in.ParentID != nil {
		if k.parent, err = m.store.ResolveParent(ctx, k.repo, *in.ParentID); err != nil {
			return out, revisionError(err, "parent_id", "")
		}
		parents = []format.ID{k.parent.ID()}
	}
	var replaces format.ID
	if in.Replaces != "" {
		old, err := m.store.ResolveParent(ctx, k.repo, in.Replaces)
		if err != nil {
			return out, revisionError(err, "replaces", "")
		}
		replaces = old.ID()
	}
	if err := k.collect(ctx, c, in.Changes); err != nil {
		return out, err
	}

	var changes []format.Change
	var charge int64
	charged := map[format.ID]bool{}
	for _, ch := range k.changes {
		if !ch.ok() {
			return out, k.refusal(ctx, in)
		}
		if ch.same {
			continue
		}
		changes = append(changes, format.Change{Path: ch.path, Mode: ch.mode, Blob: ch.id, Link: ch.link})
		if ch.data != nil && (ch.in.Text != nil || ch.in.Edits != nil) && !charged[ch.id] {
			charged[ch.id] = true
			charge += max(ch.sentBytes(), minCharge)
		}
	}
	if len(changes) == 0 {
		return out, badField("changes", "no_changes", "nothing would change")
	}
	if err := m.spend(ctx, c, charge); err != nil {
		return out, err
	}

	var contents []*store.Content
	var objects []store.Object
	written, given := map[format.ID]bool{}, map[format.ID]bool{}
	for _, ch := range k.changes {
		if ch.same {
			continue
		}
		out.changed = append(out.changed, ch.in.Path)
		if ch.normalized {
			out.NormalizedPaths = append(out.NormalizedPaths, ch.in.Path)
		}
		if o := ch.object; o != nil {
			out.LFSPaths = append(out.LFSPaths, ch.in.Path)
			if !given[o.id] {
				stored, _, err := m.stored(ctx, k.repo.Access.ID, o)
				if err != nil {
					return out, err
				}
				objects, given[o.id] = append(objects, stored), true
			}
		}
		if ch.data == nil || written[ch.id] {
			continue
		}
		content, err := m.store.WriteContent(ctx, k.repo.Access.ID, bytes.NewReader(ch.data), int64(len(ch.data)), store.MaxContent)
		if err != nil {
			return out, err
		}
		contents, written[ch.id] = append(contents, content), true
	}

	who := format.Ident{Name: name, Email: email, Time: seconds}
	tail, err := format.NewTail(who, who, in.Message)
	if err != nil {
		return out, err
	}
	stored, err := m.store.StoreChangeset(ctx, store.NewChangeset{
		Repo: k.repo.Access.ID, Caller: c, Via: c.Via, Parents: parents, Tail: tail, Changes: changes, Contents: contents, Objects: objects,
		Replaces: replaces,
		Sign:     func(commit []byte) ([]byte, error) { return access.Sign(m.key, commit) },
		Check: func(tx *sql.Tx) error {
			_, err := writable(ctx, tx, c, k.repo.Access.ID.String())
			return err
		},
	})
	var removed *store.RemovedError
	var limit *store.LimitError
	var refused *Error
	var landed *store.LandedError
	switch {
	case errors.As(err, &refused): // from Check
		return out, err
	case errors.As(err, &landed):
		return out, refuse(access.ErrConflict, map[string]any{"reason": "landed", "landed_id": landed.As},
			"replaces: that change has landed: start from the branch")
	case errors.As(err, &removed):
		var paths []string
		for _, p := range removed.Paths {
			paths = append(paths, k.byPath[string(p)].in.Path)
		}
		d := map[string]any{"reason": "removed", "removal_id": removed.Removal}
		listPaths(d, paths)
		return out, refuse(access.ErrDenied, d, "this content or name was removed from the server")
	case errors.As(err, &limit):
		return out, refuse(access.ErrRateLimited, map[string]any{"limit": limit.Limit, "max": limit.Max},
			"the limit %s is %d: land drafts or let them expire", limit.Limit, limit.Max)
	case errors.Is(err, access.ErrNotFound): // the parent draft or an upload has ended
		return out, k.ended(ctx, c, in, err)
	case err != nil:
		return out, err
	}
	out.ChangesetID, out.GitID, out.Time = stored.ID, stored.Git, seconds
	out.Existed, out.ExpiresAt, out.cleanup = stored.Existed, stored.ExpiresAt, stored.Cleanup
	countCreated(stored)
	return out, nil
}

// ended tells which of the things that the store no longer found had a life of
// its own: an upload of this call, or else the parent.
func (k *call) ended(ctx context.Context, c *access.Caller, in ChangesetCreate, err error) error {
	gone := false
	for _, ch := range k.changes {
		id := ch.id
		if ch.object != nil {
			id = ch.object.id
		}
		if ch.in.ContentID == "" || ch.data != nil && ch.object == nil || ch.same {
			continue
		}
		ok, failed := k.m.store.Uploaded(ctx, k.repo.Access.ID, c.Principal, id)
		if failed != nil {
			return failed
		}
		if !ok {
			ch.refuse("not_uploaded")
			gone = true
		}
	}
	if gone {
		return k.refusal(ctx, in) // it looks at the parent first
	}
	return revisionError(err, "parent_id", "")
}

// view runs fn in a transaction that only reads. fn calls no method of the
// store, which would take a second connection.
func (m *Merger) view(ctx context.Context, fn func(*sql.Tx) error) error {
	return m.db.Retry(ctx, func() error {
		tx, err := m.db.Read.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return fn(tx)
	})
}

// writable finds the repository and checks the right and the mode. The
// transaction of the write asks again.
func writable(ctx context.Context, tx *sql.Tx, c *access.Caller, name string) (*store.Repo, error) {
	return permitted(ctx, tx, c, name, access.Ask{Right: "write"})
}

// permitted is writable for any right that a write of this package needs.
func permitted(ctx context.Context, tx *sql.Tx, c *access.Caller, name string, ask access.Ask) (*store.Repo, error) {
	repo, err := store.FindRepo(ctx, tx, name)
	if errors.Is(err, access.ErrNotFound) {
		return nil, refuse(access.ErrNotFound, map[string]any{"field": "repo"}, "no such repository")
	}
	if err != nil {
		return nil, err
	}
	switch err := access.Require(ctx, tx, c, ask, &repo.Access, repo.Name); {
	case errors.Is(err, access.ErrNotFound):
		return nil, refuse(access.ErrNotFound, map[string]any{"field": "repo"}, "no such repository")
	case errors.Is(err, access.ErrDenied):
		lacks := "account"
		if answer, err := access.May(ctx, tx, c, ask, &repo.Access); err != nil {
			return nil, err
		} else if answer == access.NoScope {
			lacks = "token"
		}
		return nil, refuse(access.ErrDenied, map[string]any{"right": ask.Right, "lacks": lacks},
			"the %s has no right %s on %s", lacks, ask.Right, repo.Name)
	case err != nil:
		return nil, err
	}
	if repo.Mode == "archived" {
		return nil, refuse(access.ErrDenied, map[string]any{"reason": "archived"}, "%s is archived", repo.Name)
	}
	return repo, nil
}

// checkCall judges the fields that need no file. It gives the time of the commit.
func checkCall(in ChangesetCreate, now time.Time) (int64, error) {
	switch {
	case len(in.Changes) == 0:
		return 0, badField("changes", "no_changes", "changes is empty")
	case len(in.Changes) > maxChanges:
		return 0, tooLarge("changes", maxChanges, len(in.Changes), "")
	case len(in.Message) > format.MaxMessage:
		return 0, tooLarge("message_bytes", format.MaxMessage, len(in.Message), "")
	}
	edits := 0
	for _, c := range in.Changes {
		if len(c.Edits) > maxFileEdits {
			return 0, tooLarge("edits_per_file", maxFileEdits, len(c.Edits), c.Path)
		}
		edits += len(c.Edits)
	}
	if edits > maxEdits {
		return 0, tooLarge("edits", maxEdits, edits, "")
	}
	first, _, _ := strings.Cut(in.Message, "\n")
	if format.CheckMessage(in.Message) != nil || strings.TrimSpace(first) == "" {
		return 0, badField("message", "message", "a message is UTF-8 without NUL, and its first line is not blank")
	}
	if in.Time == nil {
		return now.Unix(), nil
	}
	// Seconds stay below this until the year 5138.
	if *in.Time > 1e11 {
		return 0, badField("time", "time", "time is in seconds since 1970; this looks like milliseconds or microseconds")
	}
	if format.CheckTime(time.Unix(*in.Time, 0), now) != nil {
		return 0, badField("time", "time", "time is at most 15 minutes ahead and 24 hours behind the server")
	}
	return *in.Time, nil
}

// revisionError puts the field of the call into the error of a revision.
func revisionError(err error, field, at string) error {
	d := map[string]any{"field": field}
	if at != "" {
		d["path"] = at
	}
	var short *store.NotFullID
	switch {
	case errors.As(err, &short):
		d["reason"] = "not_full_id"
		if short.Full != (format.ID{}) {
			d["full_id"] = short.Full
		}
		return refuse(format.ErrInvalid, d, "%s: %v", field, err)
	case errors.Is(err, access.ErrNotFound):
		return refuse(access.ErrNotFound, d, "%s: no such changeset", field)
	case errors.Is(err, format.ErrInvalid):
		return refuse(format.ErrInvalid, d, "%s: %v", field, err)
	}
	return err
}

// collect runs steps 4 to 10 of writing.md, "From request to row". The faults
// stay in the changes; an error ends the call at once.
func (k *call) collect(ctx context.Context, c *access.Caller, in []Change) error {
	if err := k.sources(ctx, in); err != nil {
		return err
	}
	for _, ch := range k.changes {
		k.checkForm(ch)
	}
	if err := k.checkTokenPaths(ctx, c); err != nil {
		return err
	}
	for _, ch := range k.changes {
		if ch.ok() {
			if err := k.content(ctx, c, ch); err != nil {
				return err
			}
		}
	}
	if slow, err := k.convert(ctx); slow || err != nil {
		return err
	}
	for _, ch := range k.changes {
		if ch.ok() {
			if err := k.compare(ctx, ch); err != nil {
				return err
			}
		}
	}
	if err := k.names(ctx); err != nil {
		return err
	}
	if err := k.pointers(ctx); err != nil {
		return err
	}
	return k.strict(ctx)
}

// sources resolves each from.rev: one that is not readable ends the call.
func (k *call) sources(ctx context.Context, in []Change) error {
	revs := map[string]*store.Readable{}
	for i := range in {
		ch := &change{in: &in[i]}
		k.changes = append(k.changes, ch)
		from := ch.in.From
		if from == nil {
			continue
		}
		if ch.source = revs[from.Rev]; ch.source != nil {
			continue
		}
		var err error
		if ch.source, err = k.m.store.ResolveWrite(ctx, k.repo, from.Rev); err != nil {
			return revisionError(err, "from.rev", ch.in.Path)
		}
		revs[from.Rev] = ch.source
	}
	return nil
}

var modes = map[string]format.Mode{"file": format.ModeFile, "exec": format.ModeExecutable, "link": format.ModeLink}

// checkForm is what a change shows by itself.
func (k *call) checkForm(c *change) {
	in := c.in
	p, err := read.PathIn(in.Path)
	if err != nil || format.CheckPath(p, format.ModeDeleted) != nil {
		c.refuse("path")
		return
	}
	if k.byPath[string(p)] != nil {
		c.refuse("path_twice")
		return
	}
	c.path, k.byPath[string(p)] = p, c
	forms := 0
	for _, sent := range []bool{in.Edits != nil, in.Text != nil, in.ContentID != "", in.From != nil, in.SubmoduleID != "", in.Delete} {
		if sent {
			forms++
		}
	}
	switch {
	case forms != 1:
		c.refuse("one_form")
	case in.Mode != "" && (modes[in.Mode] == 0 || in.Delete || in.SubmoduleID != ""):
		c.refuse("mode")
	case in.SubmoduleID != "" && (c.link.UnmarshalText([]byte(in.SubmoduleID)) != nil || c.link == format.GitID{}):
		c.refuse("submodule_id")
	}
}

// checkTokenPaths refuses the call if a token covers only some of the paths.
func (k *call) checkTokenPaths(ctx context.Context, c *access.Caller) error {
	narrow := slices.ContainsFunc(c.Layers, func(layer []access.ScopeItem) bool {
		return slices.ContainsFunc(layer, func(s access.ScopeItem) bool { return len(s.Paths) > 0 })
	})
	if !narrow {
		return nil
	}
	var refused []string
	if err := k.m.view(ctx, func(tx *sql.Tx) error {
		refused = nil
		for _, ch := range k.changes {
			if ch.path == nil {
				continue
			}
			answer, err := access.May(ctx, tx, c, access.Ask{Right: "write", Path: &ch.path}, &k.repo.Access)
			if err != nil {
				return err
			}
			if answer != access.Yes {
				refused = append(refused, ch.in.Path)
			}
		}
		return nil
	}); err != nil || refused == nil {
		return err
	}
	d := map[string]any{"lacks": "token"}
	listPaths(d, refused)
	return refuse(access.ErrDenied, d, "the token does not allow write on %s", refused[0])
}

func listPaths[T any](details map[string]any, paths []T) {
	if more := len(paths) - maxShown; more > 0 {
		paths, details["more"] = paths[:maxShown], more
	}
	details["paths"] = paths
}

// at is the entry of a readable revision at a path; nil: none.
func (k *call) at(ctx context.Context, r *store.Readable, p []byte) (*format.Entry, error) {
	if r == nil {
		return nil, nil
	}
	e, err := k.m.store.Lookup(ctx, r, p)
	if errors.Is(err, access.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// bytesOf reads a content of this repository. It gives nil for one above limit.
func (k *call) bytesOf(ctx context.Context, id format.ID, limit int64) ([]byte, error) {
	r, size, err := k.m.store.OpenContent(ctx, k.repo.Access.ID, k.repo.Pool, id)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if size > limit {
		return nil, nil
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, fmt.Errorf("%w: content %s: %w", db.ErrUnavailable, id, err)
	}
	return b, nil
}

// current is the bytes of the new entry of c, or nil if they are above limit.
func (k *call) current(ctx context.Context, c *change, limit int64) ([]byte, error) {
	if c.data == nil {
		return k.bytesOf(ctx, c.id, limit)
	}
	if int64(len(c.data)) > limit {
		return nil, nil
	}
	return c.data, nil
}

// content gets the new entry of one change: steps 6 of writing.md.
func (k *call) content(ctx context.Context, caller *access.Caller, c *change) error {
	old, err := k.at(ctx, k.parent, c.path)
	if err != nil {
		return err
	}
	c.old = old
	in := c.in
	isDir := old != nil && old.Mode >= format.ModeDir
	isFile := old != nil && old.Mode <= format.ModeLink
	if isDir && (in.Delete || in.Edits != nil) {
		c.refuse("is_directory")
		return nil
	}
	// A base that was sent comes first: the other faults of a stale read say
	// nothing.
	if in.BaseContentID != "" && !(isFile && in.BaseContentID == old.ID.String()) {
		c.refuse("base_changed")
		return nil
	}
	if isFile {
		c.mode = old.Mode
	} else {
		c.mode = format.ModeFile
	}
	if in.Mode != "" {
		c.mode = modes[in.Mode]
	}
	switch {
	case in.Delete:
		c.mode = format.ModeDeleted
		if old == nil {
			c.refuse("no_such_path")
		}
	case in.SubmoduleID != "":
		c.mode = format.ModeSubmodule
	case in.From != nil:
		p, err := read.PathIn(in.From.Path)
		if err != nil || format.CheckPath(p, format.ModeDeleted) != nil {
			c.refuse("no_source")
			return nil
		}
		source, err := k.at(ctx, c.source, p)
		if err != nil {
			return err
		}
		switch {
		case source == nil || source.Mode >= format.ModeDir:
			c.refuse("no_source")
		case source.Mode == format.ModeSubmodule && in.Mode != "":
			c.refuse("mode")
		case source.Mode == format.ModeSubmodule:
			c.mode, c.link = format.ModeSubmodule, source.Git
		default:
			c.id = source.ID
			if c.mode = source.Mode; in.Mode != "" {
				c.mode = modes[in.Mode]
			}
			if c.mode == format.ModeLink && source.Mode != format.ModeLink {
				return k.checkLink(ctx, c)
			}
		}
	case in.Edits != nil:
		if !isFile || old.Mode == format.ModeLink {
			c.refuse("no_such_file")
			return nil
		}
		if old.Size > maxEditFile {
			return tooLarge("edit_file_bytes", maxEditFile, int(old.Size), in.Path)
		}
		b, err := k.bytesOf(ctx, old.ID, maxEditFile)
		if err != nil {
			return err
		}
		out, faults := ApplyEdits(b, in.Edits)
		for _, f := range faults {
			c.fault(f)
		}
		c.data = out
	case in.Text != nil:
		c.data = []byte(*in.Text)
		if isFile && old.Mode != format.ModeLink {
			b, err := k.bytesOf(ctx, old.ID, store.MaxContent)
			if err != nil {
				return err
			}
			switch {
			case !utf8.Valid(b):
				c.refuse("base_not_utf8")
			case c.mode != format.ModeLink && crlfFile(b):
				c.data = []byte(toCRLF(*in.Text))
			}
		}
	default: // content_id
		if c.id.UnmarshalText([]byte(in.ContentID)) != nil {
			c.refuse("not_uploaded")
			return nil
		}
		ok, err := k.m.store.Uploaded(ctx, k.repo.Access.ID, caller.Principal, c.id)
		if err != nil {
			return err
		}
		if !ok {
			c.refuse("not_uploaded")
			return nil
		}
	}
	if c.ok() && c.mode == format.ModeLink && in.From == nil {
		return k.checkLink(ctx, c)
	}
	return nil
}

func (k *call) checkLink(ctx context.Context, c *change) error {
	b, err := k.current(ctx, c, maxLink)
	if err != nil {
		return err
	}
	if len(b) == 0 || bytes.ContainsAny(b, "\x00\n") {
		c.refuse("link_target")
	}
	return nil
}

var attributeNames = []string{"text", "crlf", "eol", "filter"}

// convert is step 8: the line ends that git add would store. slow: git did not
// answer for a path, so no later step can judge the bytes.
func (k *call) convert(ctx context.Context) (slow bool, err error) {
	var converted []*change
	var paths [][]byte
	// Equal results are held once: many paths may name one large upload.
	held := map[format.ID][]byte{}
	for _, c := range k.changes {
		in := c.in
		if c.ok() && c.regular() && (in.Edits != nil || in.Text != nil || in.ContentID != "") {
			converted, paths = append(converted, c), append(paths, c.path)
		}
	}
	files, err := k.attributeFiles(ctx, paths)
	// Without such a file nothing is converted, and git need not run.
	if err != nil || len(files) == 0 {
		return false, err
	}
	attributes, err := gitcopy.Attributes(ctx, files, paths, attributeNames...)
	var slowError *gitcopy.SlowError
	if errors.As(err, &slowError) {
		k.byPath[string(slowError.Path)].refuse("attributes_slow")
		return true, nil
	}
	if errors.Is(err, format.ErrTooLarge) {
		return false, tooLarge("attributes_bytes", maxAttributes, 0, "")
	}
	if err != nil {
		return false, err
	}
	for i, c := range converted {
		a := attributes[i]
		if a["filter"] == "lfs" { // the filter stops the line ends too
			if err := k.toLFS(ctx, c); err != nil {
				return false, err
			}
			continue
		}
		if a["text"] == "unspecified" && a["crlf"] == "unspecified" && a["eol"] == "unspecified" {
			continue
		}
		b, err := k.current(ctx, c, store.MaxContent)
		if err != nil {
			return false, err
		}
		if !bytes.Contains(b, []byte("\r\n")) {
			continue
		}
		var before []byte
		if c.old != nil && c.old.Mode <= format.ModeLink {
			if before, err = k.bytesOf(ctx, c.old.ID, store.MaxContent); err != nil {
				return false, err
			}
		}
		if next := format.ToStored(a, b, before); !bytes.Equal(next, b) {
			id, _ := format.HashContent(next)
			if held[id] == nil {
				held[id] = next
			}
			c.data, c.normalized = held[id], true
		}
	}
	return false, nil
}

// toLFS makes the change of an LFS path: the caller sent the large file, history
// gets its pointer. A pointer that was sent stays, and an empty file is its own.
func (k *call) toLFS(ctx context.Context, c *change) error {
	if c.in.Edits != nil {
		c.refuse("lfs_edits")
		return nil
	}
	if c.data == nil { // content_id
		blob, err := k.m.store.Blob(ctx, k.repo.Pool, c.id)
		if err != nil || blob.Size == 0 {
			return err
		}
		if blob.Size <= maxPointer {
			b, err := k.current(ctx, c, maxPointer)
			if err != nil {
				return err
			}
			if _, is := format.ParsePointer(b); is {
				return nil
			}
		}
		c.object = &object{id: c.id}
		c.data = format.FormatPointer(format.Pointer{OID: c.id, Size: int64(blob.Size)})
		return nil
	}
	if _, is := format.ParsePointer(c.data); is || len(c.data) == 0 {
		return nil
	}
	id, _ := format.HashContent(c.data)
	c.object = &object{id: id, data: c.data}
	c.data = format.FormatPointer(format.Pointer{OID: id, Size: int64(len(c.data))})
	return nil
}

const maxPointer = 1023 // a pointer file is under 1024 bytes

const attributesName = ".gitattributes"

// attributeFiles gives the .gitattributes files of the new tree that lie above
// one of the paths. git reads no link of this name.
func (k *call) attributeFiles(ctx context.Context, paths [][]byte) (map[string][]byte, error) {
	// The directories above the paths, each with "/" at its end, and whether the
	// parent has it. Those of one path share its bytes: a string for each level
	// would be the square of its length.
	dirs := map[string]bool{}
	names := map[string]bool{}
	for _, p := range paths {
		s, inParent := string(p), k.parent != nil
		for end := 0; end >= 0; {
			dir := s[:end]
			has, seen := dirs[dir]
			if !seen {
				if inParent {
					var err error
					if has, err = k.attributesIn(ctx, p[:max(end-1, 0)], dir, names); err != nil {
						return nil, err
					}
				}
				dirs[dir] = has
			}
			inParent = has
			if i := strings.IndexByte(s[end:], '/'); i >= 0 {
				end += i + 1
			} else {
				end = -1
			}
		}
	}
	for name, c := range k.byPath {
		if dir, ok := strings.CutSuffix(name, attributesName); ok && c.ok() && (dir == "" || strings.HasSuffix(dir, "/")) {
			if _, above := dirs[dir]; above {
				names[name] = true
			}
		}
	}
	files := map[string][]byte{}
	total := 0
	for _, name := range slices.Sorted(maps.Keys(names)) {
		var id format.ID
		var data []byte
		if c := k.byPath[name]; c != nil && c.ok() {
			if !c.regular() {
				continue
			}
			id, data = c.id, c.data
		} else {
			e, err := k.at(ctx, k.parent, []byte(name))
			if err != nil {
				return nil, err
			}
			if e == nil || e.Mode > format.ModeExecutable {
				continue
			}
			id = e.ID
		}
		if data == nil {
			var err error
			if data, err = k.bytesOf(ctx, id, maxAttributes); err != nil {
				return nil, err
			}
			if data == nil {
				return nil, tooLarge("attributes_bytes", maxAttributes, 0, name)
			}
		}
		if total += len(data); total > maxAttributes {
			return nil, tooLarge("attributes_bytes", maxAttributes, total, "")
		}
		files[name] = data
	}
	return files, nil
}

// attributesIn tells whether the parent has the directory at path, and adds the
// name of its .gitattributes file to names. prefix is path with "/" at its end.
func (k *call) attributesIn(ctx context.Context, path []byte, prefix string, names map[string]bool) (bool, error) {
	e, err := k.at(ctx, k.parent, path)
	if err != nil || e == nil || e.Mode < format.ModeDir {
		return false, err
	}
	nodes, err := k.m.store.ReadTrees(ctx, k.repo.Pool, []format.ID{e.ID})
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(nodes[0].Entries, func(e format.Entry) bool { return string(e.Name) == attributesName }) {
		names[prefix+attributesName] = true
	}
	return true, nil
}

// compare is step 9: the content id, the pointer rule, the base that is needed,
// and whether anything changes.
func (k *call) compare(ctx context.Context, c *change) error {
	if c.mode == format.ModeDeleted {
		return nil
	}
	if c.data != nil {
		c.id, _ = format.HashContent(c.data)
	}
	old := c.old
	if old != nil && old.Mode == c.mode {
		if c.mode == format.ModeSubmodule {
			c.same = c.link == old.Git
		} else {
			c.same = c.id == old.ID
		}
	}
	in := c.in
	changed := old == nil || c.mode == format.ModeSubmodule || c.id != old.ID
	// What an import or a push brought may be larger; an upload may not.
	if changed && in.ContentID != "" && c.data == nil && c.mode != format.ModeSubmodule {
		blob, err := k.m.store.Blob(ctx, k.repo.Pool, c.id)
		if err != nil {
			return err
		}
		if size := int64(blob.Size); size > store.MaxContent {
			return refuse(format.ErrTooLarge, map[string]any{"limit": "content_bytes", "max": store.MaxContent, "value": size, "path": in.Path},
				"%s: a file that is not in LFS has at most %d bytes: track the path with Git LFS in .gitattributes", in.Path, store.MaxContent)
		}
	}
	replaces := in.Text != nil || in.ContentID != "" || in.From != nil
	if replaces && changed && in.BaseContentID == "" && old != nil && old.Mode <= format.ModeLink {
		c.refuse("base_needed")
	}
	return nil
}

// pointers is the pointer rule (large-files.md): a new pointer needs its object
// here, or a .lfsconfig that names another server.
func (k *call) pointers(ctx context.Context) error {
	var wanted []store.NewPointer
	var of []*change
	for _, c := range k.changes {
		// The object of a pointer that this call made comes with the call.
		if !c.written() || !c.regular() || c.object != nil {
			continue
		}
		p, seen := k.pointer[c.id]
		if !seen {
			b, err := k.current(ctx, c, maxPointer)
			if err != nil {
				return err
			}
			if parsed, is := format.ParsePointer(b); is {
				p = &parsed
			}
			k.pointer[c.id] = p
		}
		if p != nil {
			wanted, of = append(wanted, store.NewPointer{Path: c.path, Content: c.id, Pointer: *p}), append(of, c)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	missing, err := k.m.store.MissingPointers(ctx, k.repo.Access.ID, format.RowID{}, wanted)
	if err != nil || len(missing) == 0 {
		return err
	}
	if elsewhere, err := k.lfsElsewhere(ctx); err != nil || elsewhere {
		return err
	}
	for i, c := range of {
		if slices.ContainsFunc(missing, func(m store.NewPointer) bool { return bytes.Equal(m.Path, wanted[i].Path) }) {
			c.refuse("lfs_object_missing")
		}
	}
	return nil
}

const lfsConfigName = ".lfsconfig"

// lfsElsewhere reads .lfsconfig of the new tree.
func (k *call) lfsElsewhere(ctx context.Context) (bool, error) {
	var b []byte
	if c := k.byPath[lfsConfigName]; c != nil && c.ok() {
		if !c.regular() {
			return false, nil
		}
		var err error
		if b, err = k.current(ctx, c, maxAttributes); err != nil {
			return false, err
		}
	} else {
		e, err := k.at(ctx, k.parent, []byte(lfsConfigName))
		if err != nil || e == nil || e.Mode > format.ModeExecutable {
			return false, err
		}
		if b, err = k.bytesOf(ctx, e.ID, maxAttributes); err != nil {
			return false, err
		}
	}
	if b == nil {
		return false, nil
	}
	return gitcopy.LFSElsewhere(ctx, b, k.m.PublicURL)
}

// walk visits what is in a directory of the parent, one level or all.
func (k *call) walk(ctx context.Context, dir string, deep bool, visit func(p []byte, e format.Entry) error) error {
	enter := func([]byte) bool { return deep }
	return k.m.store.Walk(ctx, k.parent, []byte(dir), nil, enter, visit)
}

type level struct{ dir, here, name string }

// levels gives each component of a path with the directory that holds it and the
// path down to it. All are parts of p, so that a deep path costs no copy for
// each level.
func levels(p string) iter.Seq[level] {
	return func(yield func(level) bool) {
		for start := 0; ; {
			end, more := len(p), false
			if i := strings.IndexByte(p[start:], '/'); i >= 0 {
				end, more = start+i, true
			}
			if !yield(level{p[:max(start-1, 0)], p[:end], p[start:end]}) || !more {
				return
			}
			start = end + 1
		}
	}
}

// names is step 7: no file below a file or instead of a directory that stays,
// and no new name that differs from another one only in case.
func (k *call) names(ctx context.Context) error {
	deleted := map[string]bool{}
	deletedIn := map[string]bool{} // directories with a deleted file below
	added := map[string][]string{} // directory to the names that the call adds in it
	listed := map[string]bool{}    // the paths of those names
	for _, c := range k.changes {
		switch {
		case c.path == nil:
		case c.in.Delete:
			deleted[string(c.path)] = true
			for dir := path.Dir(string(c.path)); dir != "."; dir = path.Dir(dir) {
				deletedIn[dir] = true
			}
		case c.in.Edits == nil: // edits add no name
			for l := range levels(string(c.path)) {
				if !listed[l.here] {
					listed[l.here] = true
					added[l.dir] = append(added[l.dir], l.name)
				}
			}
		}
	}
	// emptied: the call deletes every file below the directory and adds none.
	emptied := func(dir string) (bool, error) {
		if added[dir] != nil {
			return false, nil
		}
		all := true
		err := k.walk(ctx, dir, true, func(p []byte, e format.Entry) error {
			if e.Mode < format.ModeDir && !deleted[string(p)] {
				all = false
				return fs.SkipAll
			}
			return nil
		})
		return all, err
	}
	folded := map[string]map[string][]string{} // directory to the names of the new tree, by their folded form
	namesIn := func(dir string) (map[string][]string, error) {
		if m := folded[dir]; m != nil {
			return m, nil
		}
		all := map[string]bool{}
		for _, name := range added[dir] {
			all[name] = true
		}
		e, err := k.at(ctx, k.parent, []byte(dir))
		if err != nil {
			return nil, err
		}
		if e != nil && e.Mode >= format.ModeDir {
			if err := k.walk(ctx, dir, false, func(p []byte, e format.Entry) error {
				gone := deleted[string(p)]
				// Without the first test every new name would cost a walk
				// into each directory beside it.
				if e.Mode >= format.ModeDir && deletedIn[string(p)] {
					var err error
					if gone, err = emptied(string(p)); err != nil {
						return err
					}
				}
				if !gone {
					all[string(e.Name)] = true
				}
				return nil
			}); err != nil {
				return nil, err
			}
		}
		m := map[string][]string{}
		for _, name := range slices.Sorted(maps.Keys(all)) {
			fold := string(access.FoldPath([]byte(name)))
			m[fold] = append(m[fold], name)
		}
		folded[dir] = m
		return m, nil
	}

	for _, c := range k.changes {
		if !c.ok() || c.mode == format.ModeDeleted {
			continue
		}
		p := string(c.path)
		for i := range len(p) {
			if p[i] != '/' {
				continue
			}
			above := k.byPath[p[:i]]
			if above != nil && above.in.Delete {
				continue
			}
			e, err := k.at(ctx, k.parent, c.path[:i])
			if err != nil {
				return err
			}
			// Edits add no file: only every other form does.
			if above != nil && above.in.Edits == nil || e != nil && e.Mode < format.ModeDir {
				c.refuse("file_in_the_way")
				break
			}
		}
		if c.ok() && c.old != nil && c.old.Mode >= format.ModeDir {
			gone, err := emptied(p)
			if err != nil {
				return err
			}
			if !gone {
				c.refuse("directory_in_the_way")
			}
		}
		if !c.ok() || c.old != nil {
			continue
		}
		// Only a new path has to follow the rules for new paths.
		if format.CheckPath(c.path, c.mode) != nil || format.CheckToolPath(c.path, c.mode) != nil {
			c.refuse("path")
			continue
		}
		// Below a name that the parent does not have, it has nothing: only the
		// names of this call can clash there.
		missing := false
		for l := range levels(p) {
			if missing && len(added[l.dir]) < 2 {
				continue
			}
			if !missing {
				// A name that the parent has here is no new one.
				e, err := k.at(ctx, k.parent, c.path[:len(l.here)])
				if err != nil {
					return err
				}
				if e != nil {
					continue
				}
				missing = true
			}
			m, err := namesIn(l.dir)
			if err != nil {
				return err
			}
			same := m[string(access.FoldPath([]byte(l.name)))]
			if i := slices.IndexFunc(same, func(o string) bool { return o != l.name }); i >= 0 {
				c.fault(Fault{Reason: "case_clash", Other: read.PathOut([]byte(path.Join(l.dir, same[i])))})
				break
			}
		}
	}
	// An old path keeps its name, but a new mode can make that name one that
	// git refuses.
	for _, c := range k.changes {
		if c.ok() && c.old != nil && c.mode != format.ModeDeleted && format.CheckPath(c.path, c.mode) != nil {
			c.refuse("path")
		}
	}
	return nil
}

// strict is step 10: git judges each .gitmodules and .gitattributes file that
// changes.
func (k *call) strict(ctx context.Context) error {
	files := map[string][]byte{}
	held := map[format.ID][]byte{} // one copy for all paths that have a content
	for _, c := range k.changes {
		if !c.written() || !c.regular() || !gitcopy.IsGitFile([]byte(path.Base(string(c.path)))) {
			continue
		}
		b := held[c.id]
		if b == nil {
			var err error
			if b, err = k.current(ctx, c, store.MaxContent); err != nil {
				return err
			}
			held[c.id] = b
		}
		files[string(c.path)] = b
	}
	err := gitcopy.CheckGitFiles(ctx, files)
	var check *gitcopy.CheckError
	if !errors.As(err, &check) {
		return err
	}
	for _, f := range check.Faults {
		p := f.Path
		if p == "" { // git named no file
			p = slices.Sorted(maps.Keys(files))[0]
		}
		k.byPath[p].fault(Fault{Reason: "git_check", Text: f.Line})
	}
	return nil
}

var reasons = map[string]string{
	"path":                  "this is not a path that a new file can have",
	"path_twice":            "the path stands twice in changes",
	"one_form":              "give exactly one of edits, text, content_id, from, submodule_id and delete",
	"mode":                  "mode is file, exec or link, and not with delete, submodule_id or a submodule",
	"link_target":           "the target of a link is 1 to 4,095 bytes without NUL and line feed",
	"submodule_id":          "submodule_id is a commit id of 40 hex digits",
	"no_such_path":          "there is nothing at this path",
	"no_such_file":          "there is no file to edit at this path",
	"is_directory":          "this is a directory; name each file",
	"file_in_the_way":       "a file stands where a directory is needed",
	"directory_in_the_way":  "a directory stands here; delete each of its files in the same call",
	"case_clash":            "another name differs from this one only in case",
	"old_empty":             "old is empty",
	"old_not_found":         "the old text is not in the file",
	"old_not_unique":        "the old text stands more than once; send more text around it",
	"edits_overlap":         "two edits touch the same text",
	"replacement_character": "U+FFFD stands for bytes that you did not see; edit other lines or upload the file",
	"binary":                "a binary file cannot be edited",
	"base_needed":           "", // its message names the parent
	"base_changed":          "this is not what you read. Read it at parent_id and send the call again",
	"base_not_utf8":         "the file is not UTF-8, so a whole text would damage it; upload it and send content_id",
	"not_uploaded":          "this account has not uploaded these bytes here in the last 24 hours",
	"no_source":             "from names no file, link or submodule",
	"lfs_edits":             "this is a large file and the parent has only its pointer: read it with lfs: true and send the whole file",
	"lfs_object_missing":    "this is a Git LFS pointer, and the repository does not have its object",
	"attributes_slow":       "a pattern in .gitattributes takes too long for this path",
	"git_check":             "git refuses this file",
}

// refusal is the error for the faults of the changes.
func (k *call) refusal(ctx context.Context, in ChangesetCreate) error {
	// A parent draft that expired during the call explains any fault.
	if k.parent != nil {
		ok, err := k.m.store.Readable(ctx, k.repo.Access.ID, []format.ID{k.parent.ID()})
		if err != nil {
			return err
		}
		if !ok[0] {
			return refuse(access.ErrNotFound, map[string]any{"field": "parent_id"}, "parent_id: no such changeset")
		}
	}
	var faults []Fault
	for _, c := range k.changes {
		faults = append(faults, c.faults...)
	}
	code := access.ErrConflict
	for _, f := range faults {
		if f.Reason != "base_changed" {
			code = format.ErrInvalid
		}
	}
	first := faults[0]
	text := reasons[first.Reason]
	if first.Reason == "no_such_file" && k.parent == nil {
		text = "there is no parent, so there is no file to edit"
	}
	name := read.PathOut([]byte(first.Path))
	message := name + ": " + text
	if first.Reason == "base_needed" {
		message = fmt.Sprintf("%s exists at %s. Send the content_id that you read as base_content_id.", name, k.parent.ID())
	}
	if len(faults) > 1 {
		message += fmt.Sprintf(" (and %d more)", len(faults)-1)
	}
	d := map[string]any{}
	listPaths(d, faults)
	if code == access.ErrConflict {
		// Not the present content id: the caller would put it in and overwrite
		// a file that it has not seen.
		var files []map[string]string
		for _, f := range faults[:min(len(faults), maxShown)] {
			files = append(files, map[string]string{"path": f.Path})
		}
		d["next"] = map[string]any{"operation": "file_read",
			"arguments": map[string]any{"repo": in.Repo, "rev": in.ParentID, "files": files},
			"text":      "Read these files at parent_id and send the call again."}
	}
	return &Error{Code: code, Message: message, Details: d}
}

// spend counts the text of the call for upload_bytes_per_day.
func (m *Merger) spend(ctx context.Context, c *access.Caller, n int64) error {
	if n == 0 {
		return nil
	}
	const name = "upload_bytes_per_day"
	var budgets []access.Budget
	if err := m.view(ctx, func(tx *sql.Tx) (err error) {
		budgets, err = access.Budgets(ctx, tx, c, name, netip.Addr{})
		return err
	}); err != nil {
		return err
	}
	wait, ok := m.limiter.Take(name, budgets, n)
	if ok {
		return nil
	}
	smallest := slices.MinFunc(budgets, func(a, b access.Budget) int { return cmp.Compare(a.Max, b.Max) })
	e := refuse(access.ErrRateLimited, map[string]any{"limit": name, "max": smallest.Max}, "the limit %s is %d", name, smallest.Max)
	e.RetryAfter = wait
	return e
}
