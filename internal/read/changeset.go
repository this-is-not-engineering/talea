package read

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	shownMessage = 8 << 10 // over MCP
	maxSubject   = 200
	draftItems   = 100
	maxDrafts    = 1000
)

// ChangesetGet is the input of changeset_get.
type ChangesetGet struct {
	Repo string `json:"repo"`
	Rev  string `json:"rev"`
}

// Origin is who brought a changeset into this repository, verified.
type Origin struct {
	By         string `json:"by"`
	ActingFor  string `json:"acting_for,omitempty"` // a claim of the caller
	LaunchedBy string `json:"launched_by,omitempty"`
	Via        string `json:"via"`
	At         int64  `json:"at"`
}

// Landed is where a changeset landed.
type Landed struct {
	Ref      string    `json:"ref"`
	MoveNo   int64     `json:"move_no"`
	LandedID format.ID `json:"landed_id"`
}

// Draft is set for a changeset that is on no branch.
type Draft struct {
	ExpiresAt int64 `json:"expires_at"`
}

// Commit is what a commit says of itself. Author and committer are claims.
type Commit struct {
	ChangesetID format.ID    `json:"changeset_id"`
	GitID       format.GitID `json:"git_id"`
	Parents     []format.ID  `json:"parents"`
	Author      string       `json:"author"`
	AuthoredAt  int64        `json:"authored_at"`
	Committer   string       `json:"committer"`
	CommittedAt int64        `json:"committed_at"`
}

// Changeset is the answer of changeset_get.
type Changeset struct {
	Commit
	Ref     string   `json:"ref,omitempty"`
	Message string   `json:"message"`
	Signed  bool     `json:"signed"`
	Origin  *Origin  `json:"origin,omitempty"`
	Landed  []Landed `json:"landed"`
	Draft   *Draft   `json:"draft,omitempty"`
	repo    string
}

// commit reads the text of a changeset, which may come from any git program.
func commit(id format.ID, h *store.Header) (c Commit, message string, signed bool) {
	c = Commit{ChangesetID: id, GitID: h.Git, Parents: []format.ID{}, CommittedAt: h.CommittedAt}
	for _, p := range h.Parents {
		c.Parents = append(c.Parents, p.ID)
	}
	headers, body, _ := bytes.Cut(h.Tail, []byte("\n\n"))
	for line := range bytes.SplitSeq(headers, []byte{'\n'}) {
		word, value, _ := strings.Cut(string(line), " ")
		switch word {
		case "author":
			c.Author, c.AuthoredAt = ident(value)
		case "committer":
			c.Committer, _ = ident(value)
		case "gpgsig", "gpgsig-sha256":
			signed = true
		}
	}
	message, _ = lossy(string(body))
	return c, message, signed
}

// ident splits "Name <email> seconds zone". A time that cannot be read is 0.
func ident(value string) (who string, at int64) {
	i := strings.LastIndexByte(value, '>')
	who, _ = lossy(value[:i+1])
	if i < 0 {
		who, _ = lossy(value)
		return who, 0
	}
	if fields := strings.Fields(value[i+1:]); len(fields) > 0 {
		seconds, err := strconv.ParseInt(fields[0], 10, 64)
		if err == nil && seconds > -1<<43 && seconds < 1<<43 {
			at = seconds * 1_000_000
		}
	}
	return who, at
}

// clip cuts s to at most n bytes, between two characters.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// ChangesetGet is the operation changeset_get.
func (r *Reader) ChangesetGet(ctx context.Context, c *access.Caller, in ChangesetGet) (out Changeset, err error) {
	ctx, done := timed(ctx, &err)
	defer done()
	repo, err := r.store.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	if in.Rev == "" {
		return out, fmt.Errorf("%w: rev is required", format.ErrInvalid)
	}
	at, err := r.store.Resolve(ctx, repo, in.Rev)
	if err != nil {
		return out, err
	}
	h, err := r.store.Header(ctx, at)
	if err != nil {
		return out, err
	}
	out = Changeset{Ref: at.Ref(), Landed: []Landed{}, repo: repo.Name}
	out.Commit, out.Message, out.Signed = commit(at.ID(), h)
	out.Message = clip(out.Message, apiBytes)
	if o := h.Origin; o != nil {
		out.Origin = &Origin{By: o.By, ActingFor: o.ActingFor, LaunchedBy: o.LaunchedBy, Via: o.Via, At: o.At}
	}
	for _, l := range h.Landed {
		out.Landed = append(out.Landed, Landed{Ref: l.Ref, MoveNo: l.MoveNo, LandedID: l.Landed})
	}
	if h.DraftExpiresAt != 0 {
		out.Draft = &Draft{h.DraftExpiresAt}
	}
	return out, nil
}

func date(micro int64) string { return time.UnixMicro(micro).UTC().Format("2006-01-02 15:04 UTC") }

// name is an ident without its address.
func name(who string) string {
	n, _, _ := strings.Cut(who, " <")
	return show(n)
}

// Text is the answer for an agent.
func (o Changeset) Text() string {
	var b strings.Builder
	by, started := "-", ""
	if o.Origin != nil {
		by = show(o.Origin.By)
		if o.Origin.LaunchedBy != "" {
			started = ", started by " + show(o.Origin.LaunchedBy)
		}
		started += ", verified"
	}
	fmt.Fprintf(&b, "== by %s%s\n== author %s, as the commit claims\n", by, started, name(o.Author))
	fmt.Fprintf(&b, "== repo %s  changeset %s", o.repo, o.ChangesetID)
	if o.Ref != "" {
		b.WriteString("  " + show(o.Ref))
	}
	b.WriteByte('\n')
	if o.Draft != nil {
		author := ""
		if o.Origin != nil {
			author = o.Origin.By
		}
		writeDraft(&b, author)
		b.WriteString(", expires " + date(o.Draft.ExpiresAt) + "\n")
	}
	fmt.Fprintf(&b, "== git_id %s\n== parents", o.GitID)
	for _, p := range o.Parents {
		b.WriteString(" " + p.String())
	}
	if len(o.Parents) == 0 {
		b.WriteString(" none")
	}
	fmt.Fprintf(&b, "\n== committer %s, as the commit claims\n== authored %s  committed %s\n",
		name(o.Committer), date(o.AuthoredAt), date(o.CommittedAt))
	if o.Origin != nil {
		if o.Origin.ActingFor != "" {
			b.WriteString("== acting for " + show(o.Origin.ActingFor) + ", as the caller claims\n")
		}
		fmt.Fprintf(&b, "== sent over %s on %s\n", show(o.Origin.Via), date(o.Origin.At))
	}
	if o.Signed {
		b.WriteString("== signed\n")
	}
	for _, l := range o.Landed {
		fmt.Fprintf(&b, "== landed on %s as %s\n", show(l.Ref), l.LandedID)
	}
	message := clip(o.Message, shownMessage)
	b.WriteString("== message\n")
	for line := range strings.SplitSeq(strings.TrimSuffix(message, "\n"), "\n") {
		b.WriteString("    " + show(line) + "\n")
	}
	if len(message) < len(o.Message) {
		fmt.Fprintf(&b, "== message cut: %d more bytes\n", len(o.Message)-len(message))
	}
	return b.String()
}

// DraftList is the input of draft_list, which is not an MCP tool.
type DraftList struct {
	Repo   string `json:"repo"`
	By     string `json:"by,omitempty"`
	Limit  int    `json:"limit,omitempty"` // default 100, at most 1,000
	Cursor string `json:"cursor,omitempty"`
}

// DraftItem is one draft: an item of history, with by and expires_at. A draft
// whose text a removal blocks has no author, committer or subject.
type DraftItem struct {
	Commit
	Subject   string `json:"subject"`
	By        string `json:"by,omitempty"`
	ExpiresAt int64  `json:"expires_at"`
}

// DraftListOutput is the answer of draft_list.
type DraftListOutput struct {
	Items  []DraftItem `json:"items"`
	Cursor string      `json:"cursor,omitempty"`
}

// DraftList is the operation draft_list: newest first.
func (r *Reader) DraftList(ctx context.Context, c *access.Caller, in DraftList) (out DraftListOutput, err error) {
	ctx, done := timed(ctx, &err)
	defer done()
	repo, err := r.store.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	if in.Limit < 0 || in.Limit > maxDrafts {
		return out, fmt.Errorf("%w: limit is 1 to %d", format.ErrInvalid, maxDrafts)
	}
	limit := in.Limit
	if limit == 0 {
		limit = draftItems
	}
	bound := in
	bound.Limit, bound.Cursor = 0, ""
	// A list has no changeset: its cursor has zeros there, and the last draft as
	// the position.
	var after *store.Draft
	if in.Cursor != "" {
		changeset, position, err := decodeCursor(in.Cursor, opDraftList, bound)
		if err != nil {
			return out, err
		}
		if changeset != (format.ID{}) || len(position) != 8+len(format.ID{}) {
			return out, fmt.Errorf("%w: the cursor cannot be read", format.ErrInvalid)
		}
		after = &store.Draft{CreatedAt: int64(binary.BigEndian.Uint64(position)), ID: format.ID(position[8:])}
	}
	drafts, err := r.store.Drafts(ctx, repo, in.By, after, limit+1)
	if err != nil {
		return out, err
	}
	out.Items = []DraftItem{}
	left := apiBytes
	var last store.Draft
	// shortcut: a few queries for each draft; read them in one query if a list
	// of 1,000 gets slow.
	for i, d := range drafts {
		if i == limit || left <= 0 {
			position := binary.BigEndian.AppendUint64(nil, uint64(last.CreatedAt))
			out.Cursor = encodeCursor(opDraftList, format.ID{}, bound, append(position, last.ID[:]...))
			break
		}
		last = d
		item, err := r.draft(ctx, repo, d)
		if errors.Is(err, access.ErrNotFound) {
			continue // it ended since the list was read
		}
		if err != nil {
			return DraftListOutput{}, err
		}
		left -= jsonBytes(item)
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func (r *Reader) draft(ctx context.Context, repo *store.Repo, d store.Draft) (DraftItem, error) {
	item := DraftItem{Commit: Commit{ChangesetID: d.ID, Parents: []format.ID{}}, By: d.By, ExpiresAt: d.ExpiresAt}
	at, err := r.store.ResolveParent(ctx, repo, d.ID.String())
	if err != nil {
		return item, err
	}
	h, err := r.store.Header(ctx, at)
	if errors.Is(err, store.ErrBlocked) {
		return item, nil // one blocked draft must not hide the others
	}
	if err != nil {
		return item, err
	}
	var message string
	item.Commit, message, _ = commit(d.ID, h)
	subject, _, _ := strings.Cut(message, "\n")
	item.Subject = clip(subject, maxSubject)
	return item, nil
}
