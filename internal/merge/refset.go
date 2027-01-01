package merge

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// ref_set (events.md, "ref_set").

// RefSet is the input of ref_set. expect and to must both be present.
type RefSet struct {
	Repo       string  `json:"repo"`
	Ref        string  `json:"ref" jsonschema:"full ref name; a name without refs/ is a branch"`
	Expect     *string `json:"expect" jsonschema:"full id that the ref has now; null to create it"`
	To         *string `json:"to" jsonschema:"revision that the ref shall have; null to delete it"`
	Force      bool    `json:"force,omitempty" jsonschema:"move to a changeset that does not contain the present one"`
	Tag        *NewTag `json:"tag,omitempty" jsonschema:"make an annotated tag"`
	RequestKey string  `json:"request_key,omitempty"`
}

// NewTag is the annotated tag that the server writes.
type NewTag struct {
	Message string `json:"message"`
}

// RefSetOutput is the output of ref_set. nil: the ref is absent.
type RefSetOutput struct {
	Ref        string     `json:"ref"`
	Old        *format.ID `json:"old"`
	New        *format.ID `json:"new"`
	Forced     bool       `json:"forced"`
	EventNo    int64      `json:"event_no"`
	CopyBehind bool       `json:"copy_behind,omitempty"`
	MoveNo     int64      `json:"-"` // for MovedRef between servers; 0: nothing moved
}

// Text is the answer for an agent.
func (o RefSetOutput) Text() string {
	var b strings.Builder
	switch {
	case o.Old == nil && o.New == nil:
		fmt.Fprintf(&b, "== %s is absent; nothing moved\n", o.Ref)
	case o.New == nil:
		fmt.Fprintf(&b, "== deleted %s, was %s\n", o.Ref, o.Old)
	case o.Old == nil:
		fmt.Fprintf(&b, "== created %s at %s\n", o.Ref, o.New)
	case *o.Old == *o.New:
		fmt.Fprintf(&b, "== %s is already at %s; nothing moved\n", o.Ref, o.New)
	default:
		forced := ""
		if o.Forced {
			forced = " (forced)"
		}
		fmt.Fprintf(&b, "== %s is now %s, was %s%s\n", o.Ref, o.New, o.Old, forced)
	}
	if o.CopyBehind {
		b.WriteString("== the git copy is behind: a fetch may not see this yet\n")
	}
	return b.String()
}

// refSetting is one call of ref_set, as far as it only reads.
type refSetting struct {
	in     RefSet // Ref is the full name
	repo   *store.Repo
	tagger format.Ident
	expect *format.ID      // nil: the input has none
	to     *store.Readable // nil: the input has none
}

// value is what the ref gets, unless an annotated tag is made: the tag that led
// to the changeset, else the changeset.
func (r *refSetting) value() format.ID {
	if r.in.Tag == nil && r.to.Tag() != (format.ID{}) {
		return r.to.Tag()
	}
	return r.to.ID()
}

// prepareRefSet checks the input, the right and the mode, and finds what the
// input names.
func (m *Merger) prepareRefSet(ctx context.Context, c *access.Caller, in RefSet) (*refSetting, error) {
	if in.Ref != "" && !strings.HasPrefix(in.Ref, "refs/") {
		in.Ref = "refs/heads/" + in.Ref
	}
	tag := strings.HasPrefix(in.Ref, "refs/tags/")
	switch {
	case in.Ref == "":
		return nil, badField("ref", "required", "ref is required")
	case !tag && !strings.HasPrefix(in.Ref, "refs/heads/") || format.CheckRefName(in.Ref) != nil:
		return nil, badField("ref", "ref", "ref is the name of a branch or a tag")
	case in.Expect != nil && !fullID(*in.Expect):
		return nil, badField("expect", "not_full_id", "expect is the full id that the ref has now, or null")
	case in.Tag != nil && (!tag || in.To == nil):
		return nil, badField("tag", "tag", "tag goes with a new ref under refs/tags/")
	case in.Tag != nil && (len(in.Tag.Message) > format.MaxMessage || !utf8.ValidString(in.Tag.Message) || strings.ContainsRune(in.Tag.Message, 0)):
		return nil, badField("tag.message", "message", "the message is at most 64 KiB of text")
	case len(in.RequestKey) > maxKey || !utf8.ValidString(in.RequestKey) || strings.ContainsRune(in.RequestKey, 0):
		return nil, badField("request_key", "request_key", "request_key is at most 255 bytes of text")
	}
	r := &refSetting{in: in}
	if err := m.view(ctx, func(tx *sql.Tx) (err error) {
		// The first check of the right and of the mode, before anything is
		// written. MoveRefs asks again.
		if r.repo, err = permitted(ctx, tx, c, in.Repo, access.Ask{Right: "land", Arg: in.Ref}); err != nil {
			return err
		}
		if r.repo.Mode == "following" || r.repo.Mode == "archived" {
			return refuse(access.ErrDenied, map[string]any{"reason": r.repo.Mode}, "%s is %s", r.repo.Name, r.repo.Mode)
		}
		r.tagger.Name, r.tagger.Email, err = access.Ident(ctx, tx, c.Principal)
		return err
	}); err != nil {
		return nil, err
	}
	// The present value, by any of its ids. No match: the zero id, which no ref
	// has, so MoveRefs refuses the move, unless request_key replays it.
	if in.Expect != nil {
		cur, ok, err := m.store.RefAt(ctx, r.repo.Access.ID, in.Ref)
		if err != nil {
			return nil, err
		}
		var expect format.ID
		switch want := strings.ToLower(*in.Expect); want {
		case cur.ID.String(), cur.Head.String(), cur.Git.String():
			if ok {
				expect = cur.ID
			}
		default:
			if len(want) == 64 {
				hex.Decode(expect[:], []byte(want)) // a replay names what it expected
			}
		}
		r.expect = &expect
	}
	if in.To != nil {
		to, err := m.store.ResolveWrite(ctx, r.repo, *in.To)
		if err != nil {
			return nil, revisionError(err, "to", "")
		}
		r.to = to
	}
	return r, nil
}

// ResolveRefSet is ref_set's first look, with the names of in turned into ids.
// expect is resolved here, once: a later look could find the ref moved by this
// very call.
func (m *Merger) ResolveRefSet(ctx context.Context, c *access.Caller, in RefSet) (RefSet, error) {
	r, err := m.prepareRefSet(ctx, c, in)
	if err != nil {
		return in, err
	}
	out := r.in
	out.Repo = r.repo.Access.ID.String()
	if r.expect != nil {
		s := r.expect.String()
		out.Expect = &s
	}
	if r.to != nil {
		s := r.value().String()
		out.To = &s
	}
	return out, nil
}

// SetRef creates, moves or deletes one branch or tag.
func (m *Merger) SetRef(ctx context.Context, c *access.Caller, in RefSet) (out RefSetOutput, err error) {
	r, err := m.prepareRefSet(ctx, c, in)
	if err != nil {
		return out, err
	}
	in, repo := r.in, r.repo
	id := repo.Access.ID
	move := store.Move{Ref: in.Ref, Old: r.expect, Force: in.Force}
	var stored []format.ID // by this call: readable before a ref reaches it
	if r.to != nil {
		value := r.value()
		if in.Tag != nil {
			if value, err = m.newTag(ctx, c, repo, r.to, r.tagger, in); err != nil {
				return out, err
			}
			stored = []format.ID{value}
		}
		move.New = &value
	}

	// git takes no ref whose objects are not in the copy.
	if m.copies != nil && move.New != nil {
		release, err := m.copies.Bring(ctx, id, false, *move.New)
		if err != nil {
			return out, err
		}
		if release != nil {
			defer release() // after show: the lock is kept until syncCopy has ended
		}
	}
	epoch, err := m.store.Epoch(ctx, id, m.server)
	if err != nil {
		return out, err
	}
	moved, err := m.store.MoveRefs(ctx, store.MoveCall{Repo: id, Caller: c, Epoch: epoch, Via: "ref_set",
		Atomic: true, RequestKey: in.RequestKey, Moves: []store.Move{move}, JustStored: stored})
	if err != nil {
		return out, moveRefusal(err, format.ID{})
	}
	out = RefSetOutput{Ref: in.Ref, Old: move.Old, New: move.New, MoveNo: moved[0].MoveNo, EventNo: moved[0].EventNo}
	if out.MoveNo == 0 { // the ref had the value already
		return out, nil
	}
	// The values of the move, not those of this call: a replay of request_key
	// made another annotated tag, which no ref has.
	var forced int64
	var oldID, newID, oldTag, newTag []byte
	if err := m.db.Read.QueryRowContext(ctx, `SELECT forced, old_id, new_id, old_tag_id, new_tag_id FROM ref_moves
		WHERE repo_id=$1 AND move_no=$2`, id[:], out.MoveNo).Scan(&forced, &oldID, &newID, &oldTag, &newTag); err != nil {
		return out, err
	}
	out.Old, out.New, out.Forced = store.EitherID(oldTag, oldID), store.EitherID(newTag, newID), forced == 1
	// Also for a replay: the first answer may have gone before git had the move.
	if out.EventNo > 0 {
		out.CopyBehind = !m.show(ctx, id, out.EventNo)
	}
	return out, nil
}

// newTag stores the annotated tag over the changeset that to led to. The same
// input of the same account in the same second gives the same tag.
func (m *Merger) newTag(ctx context.Context, c *access.Caller, repo *store.Repo, to *store.Readable,
	tagger format.Ident, in RefSet) (format.ID, error) {
	header, err := m.store.Header(ctx, to)
	if err != nil {
		return format.ID{}, err
	}
	tagger.Time = time.Now().Unix()
	tail, err := format.NewTagTail(strings.TrimPrefix(in.Ref, "refs/tags/"), tagger, in.Tag.Message)
	if err != nil {
		return format.ID{}, badField("tag", "tag", err.Error())
	}
	git := format.GitHash("tag", format.TagBytes(header.Git, format.TargetChangeset, tail))
	bulk, err := m.store.NewBulk(ctx, repo.Access.ID, func(tx *sql.Tx) error {
		_, err := landable(ctx, tx, c, repo.Access.ID.String(), in.Ref)
		return err
	})
	if err != nil {
		return format.ID{}, err
	}
	ids, _, err := bulk.Tags(ctx, []store.Tag{{Git: git, Target: header.Git, Kind: format.TargetChangeset, Tail: tail}})
	return ids[git], err
}

// fullID tells a changeset id, a tag id or a git id, written out.
func fullID(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil && (len(s) == 40 || len(s) == 64)
}
