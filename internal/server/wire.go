package server

// The messages of WriteService and the types that they stand for
// (internal.proto).

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/api"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/internalpb"
	"github.com/this-is-not-engineering/talea/internal/merge"
)

var vias = map[string]internalpb.Via{"mcp": internalpb.Via_VIA_MCP, "http": internalpb.Via_VIA_HTTP,
	"git_https": internalpb.Via_VIA_GIT_HTTPS, "git_ssh": internalpb.Via_VIA_GIT_SSH}

// toWire is who asked, as ids: no right travels.
func toWire(c *access.Caller) *internalpb.Caller {
	w := &internalpb.Caller{Via: vias[c.Via]}
	if !c.Anonymous {
		w.PrincipalId = c.Principal[:]
	}
	switch {
	case c.Anonymous:
		w.Credential = &internalpb.Caller_Anonymous{Anonymous: true}
	case c.OAuth != nil: // it has no row
		w.Credential = &internalpb.Caller_Oauth{Oauth: &internalpb.OAuthToken{Scopes: c.OAuth.Scopes, Client: c.OAuth.Client}}
	case c.TokenID != (format.RowID{}):
		w.Credential = &internalpb.Caller_TokenId{TokenId: c.TokenID[:]}
	case c.KeyID != (format.RowID{}):
		w.Credential = &internalpb.Caller_SshKeyId{SshKeyId: c.KeyID[:]}
	}
	return w
}

// fromWire makes the caller again from the database, as for a direct request.
func (p *peers) fromWire(ctx context.Context, w *internalpb.Caller) (*access.Caller, error) {
	refused := func(reason string) (*access.Caller, error) { return nil, &access.Refused{Reason: reason} }
	via := ""
	for name, v := range vias {
		if v == w.GetVia() {
			via = name
		}
	}
	if via == "" {
		return refused("no interface")
	}
	principal := rowOf(w.GetPrincipalId())
	var cr access.Credential
	switch x := w.GetCredential().(type) {
	case *internalpb.Caller_TokenId:
		cr.TokenID = rowOf(x.TokenId)
	case *internalpb.Caller_SshKeyId:
		cr.KeyID = rowOf(x.SshKeyId)
	case *internalpb.Caller_Oauth: // the first server has verified it
		cr.OAuth = &access.OAuthToken{Principal: principal, Scopes: x.Oauth.GetScopes(), Client: x.Oauth.GetClient()}
	case *internalpb.Caller_Anonymous:
		cr.Anonymous = x.Anonymous
	}
	var c *access.Caller
	err := p.db.Retry(ctx, func() error {
		tx, err := p.db.Read.BeginTx(ctx, &sql.TxOptions{})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		c, err = access.Resolve(ctx, tx, cr, via) // an empty credential is refused here
		return err
	})
	if err != nil {
		return nil, err
	}
	if c.Principal != principal {
		return refused("the credential is of another account")
	}
	return c, nil
}

// rowOf is an id of a message; zero for one of another length.
func rowOf(b []byte) (id format.RowID) {
	if len(b) == len(id) {
		copy(id[:], b)
	}
	return id
}

func idOf(b []byte) (id format.ID) {
	copy(id[:], b)
	return id
}

// ptrOf is nil for an id that is left out: there is no such value.
func ptrOf(b []byte) *format.ID {
	if len(b) == 0 {
		return nil
	}
	id := idOf(b)
	return &id
}

// idBytes leaves out what a dry run does not know.
func idBytes(id format.ID) []byte {
	if id == (format.ID{}) {
		return nil
	}
	return id[:]
}

// unhex is for the ids that ResolveLand and ResolveRefSet have written.
func unhex(s string) []byte {
	b, _ := hex.DecodeString(s)
	return b
}

func landRequest(c *access.Caller, repo format.RowID, in merge.Land) *internalpb.LandRequest {
	return &internalpb.LandRequest{Caller: toWire(c), RepoId: repo[:], Ref: in.Ref, SourceId: unhex(in.Source),
		SourceRepoId: unhex(in.SourceRepo), How: in.How, Message: in.Message, DryRun: in.DryRun, RequestKey: in.RequestKey}
}

func landOf(repo format.RowID, r *internalpb.LandRequest) merge.Land {
	return merge.Land{Repo: repo.String(), Ref: r.Ref, Source: hex.EncodeToString(r.SourceId),
		SourceRepo: hex.EncodeToString(r.SourceRepoId), How: r.How, Message: r.Message, DryRun: r.DryRun, RequestKey: r.RequestKey}
}

func landedResponse(o merge.LandOutput) *internalpb.LandResponse {
	m := &internalpb.Landed{Ref: o.Ref, NewId: idBytes(o.New), MoveNo: o.MoveNo, EventNo: o.EventNo,
		Already: o.Already, CopyBehind: o.CopyBehind}
	if o.Old != nil {
		m.OldId = o.Old[:]
	}
	if o.NewGitID != (format.GitID{}) {
		m.NewGitCommitId = o.NewGitID[:]
	}
	for _, p := range o.Mapping {
		m.Mapping = append(m.Mapping, &internalpb.LandedPair{SourceId: p.From[:], LandedId: idBytes(p.To)})
	}
	for _, f := range o.MergedFiles {
		m.MergedFiles = append(m.MergedFiles, &internalpb.MergedFile{ChangesetId: idBytes(f.Changeset), Path: f.Path})
	}
	return &internalpb.LandResponse{Outcome: &internalpb.LandResponse_Landed{Landed: m}}
}

func landOutput(r *internalpb.LandResponse) (merge.LandOutput, error) {
	m := r.GetLanded()
	if m == nil {
		return merge.LandOutput{}, remoteError(r.GetRefused())
	}
	o := merge.LandOutput{Ref: m.Ref, Old: ptrOf(m.OldId), New: idOf(m.NewId), MoveNo: m.MoveNo, EventNo: m.EventNo,
		Mapping: []merge.LandedPair{}, MergedFiles: []merge.MergedFile{}, Already: m.Already, CopyBehind: m.CopyBehind}
	copy(o.NewGitID[:], m.NewGitCommitId)
	for _, p := range m.Mapping {
		o.Mapping = append(o.Mapping, merge.LandedPair{From: idOf(p.SourceId), To: idOf(p.LandedId)})
	}
	for _, f := range m.MergedFiles {
		o.MergedFiles = append(o.MergedFiles, merge.MergedFile{Changeset: idOf(f.ChangesetId), Path: f.Path})
	}
	return o, nil
}

func moveRequest(c *access.Caller, repo format.RowID, in merge.RefSet) *internalpb.MoveRefRequest {
	r := &internalpb.MoveRefRequest{Caller: toWire(c), RepoId: repo[:], Ref: in.Ref, Force: in.Force, RequestKey: in.RequestKey}
	if in.Expect != nil {
		r.ExpectId = unhex(*in.Expect)
	}
	if in.To != nil {
		r.ToId = unhex(*in.To)
	}
	if in.Tag != nil {
		r.TagMessage = &in.Tag.Message
	}
	return r
}

func refSetOf(repo format.RowID, r *internalpb.MoveRefRequest) merge.RefSet {
	in := merge.RefSet{Repo: repo.String(), Ref: r.Ref, Force: r.Force, RequestKey: r.RequestKey}
	text := func(b []byte) *string {
		if len(b) == 0 {
			return nil
		}
		s := hex.EncodeToString(b)
		return &s
	}
	in.Expect, in.To = text(r.ExpectId), text(r.ToId)
	if r.TagMessage != nil {
		in.Tag = &merge.NewTag{Message: *r.TagMessage}
	}
	return in
}

func movedResponse(o merge.RefSetOutput) *internalpb.MoveRefResponse {
	m := &internalpb.MovedRef{Forced: o.Forced, MoveNo: o.MoveNo, EventNo: o.EventNo, CopyBehind: o.CopyBehind}
	if o.Old != nil {
		m.OldId = o.Old[:]
	}
	if o.New != nil {
		m.NewId = o.New[:]
	}
	return &internalpb.MoveRefResponse{Outcome: &internalpb.MoveRefResponse_Moved{Moved: m}}
}

func refSetOutput(ref string, r *internalpb.MoveRefResponse) (merge.RefSetOutput, error) {
	m := r.GetMoved()
	if m == nil {
		return merge.RefSetOutput{}, remoteError(r.GetRefused())
	}
	return merge.RefSetOutput{Ref: ref, Old: ptrOf(m.OldId), New: ptrOf(m.NewId), Forced: m.Forced,
		MoveNo: m.MoveNo, EventNo: m.EventNo, CopyBehind: m.CopyBehind}, nil
}

// errorDetail is an answer of the home that is no result. cause, for its log, is
// not empty if the caller is told nothing about the error.
func errorDetail(err error) (d *internalpb.ErrorDetail, cause string) {
	r := api.Describe(err)
	d = &internalpb.ErrorDetail{Code: r.Code, Message: r.Message, Retry: r.Retry, RetryAfterMs: int32(r.RetryAfter.Milliseconds())}
	if len(r.Details) > 0 {
		if d.DetailsJson, err = json.Marshal(r.Details); err != nil {
			r.Cause = err.Error()
		}
	}
	return d, r.Cause
}

func remoteError(d *internalpb.ErrorDetail) error {
	if d == nil { // a kind of answer of a later release
		return status.Error(codes.Internal, "the home gave no answer that this release knows")
	}
	e := &api.Remote{Code: d.Code, Message: d.Message, Retry: d.Retry, RetryAfter: time.Duration(d.RetryAfterMs) * time.Millisecond}
	if len(d.DetailsJson) > 0 {
		// Each value stays as the home wrote it: numbers, and the order of fields.
		var values map[string]json.RawMessage
		if err := json.Unmarshal(d.DetailsJson, &values); err != nil {
			return status.Error(codes.Internal, "details of the home: "+err.Error())
		}
		e.Details = map[string]any{}
		for k, v := range values {
			e.Details[k] = v
		}
	}
	return e
}
