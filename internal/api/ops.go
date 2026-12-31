package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// operation is one entry of the table.
type operation struct {
	name    string
	text    string // of the MCP tool; empty: not a tool
	reads   bool   // changes nothing: a caller without a token may use it on a public repository
	open    bool   // needs no credential: the input has its own proof
	scope   string // of a tool: the right that an access token of the identity provider needs
	in, out *jsonschema.Schema
	decode  func([]byte) (any, error) // the body of /v1
	it, ot  reflect.Type              // of the input and the answer
	at      func(any) (repo string, revs []string)
	run     func(context.Context, *api, *access.Caller, any) (any, error)
	addTool func(*api, *mcp.Server)
}

// The ids are [n]byte that marshal as text.
var schemaTypes = map[reflect.Type]*jsonschema.Schema{
	reflect.TypeFor[format.ID]():       {Type: "string"},
	reflect.TypeFor[format.GitID]():    {Type: "string"},
	reflect.TypeFor[format.RowID]():    {Type: "string"},
	reflect.TypeFor[json.RawMessage](): {},
	// It writes itself, without json tags.
	reflect.TypeFor[merge.MergedFile](): {Type: "object", Properties: map[string]*jsonschema.Schema{
		"changeset_id": {Type: "string"}, "path": {Type: "string"}}},
}

func schemaOf[T any]() *jsonschema.Schema {
	s, err := jsonschema.ForType(reflect.TypeFor[T](), &jsonschema.ForOptions{TypeSchemas: schemaTypes})
	if err != nil {
		panic(err) // a type of the table cannot be described: a fault of the program
	}
	return s
}

// op makes an entry. The schema of In is the one that both doors check. at gives
// the repository and the revisions of an input; nil: it names none.
func op[In, Out any](name string, at func(In) (string, []string),
	f func(context.Context, *api, *access.Caller, In) (Out, error)) *operation {
	o := &operation{name: name, in: schemaOf[In](), out: schemaOf[Out](),
		it: reflect.TypeFor[In](), ot: reflect.TypeFor[Out]()}
	resolved, err := o.in.Resolve(nil)
	if err != nil {
		panic(err)
	}
	o.decode = func(body []byte) (any, error) {
		var v any
		var in In
		err := json.Unmarshal(body, &v)
		if err == nil {
			err = resolved.Validate(v)
		}
		if err == nil {
			err = json.Unmarshal(body, &in)
		}
		if err != nil {
			return nil, invalidError(cut(err.Error(), maxMessage))
		}
		return in, nil
	}
	if at != nil {
		o.at = func(in any) (string, []string) { return at(in.(In)) }
	}
	o.run = func(ctx context.Context, a *api, c *access.Caller, in any) (any, error) {
		out, err := f(ctx, a, c, in.(In))
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	o.addTool = func(a *api, srv *mcp.Server) {
		schema := o.in
		if o.name == "repo_list" { // two fields are for /v1 only (reading.md)
			schema = without(schema, "deleted", "limit")
		}
		mcp.AddTool(srv, &mcp.Tool{Name: o.name, Description: o.text, InputSchema: schema},
			func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
				if ran, ok := ctx.Value(ranKey{}).(*bool); ok {
					*ran = true
				}
				st := state(ctx)
				out, failure := a.invoke(ctx, st, o, func() (any, error) { return in, nil })
				if failure != nil {
					return errorResult(failure), nil, nil
				}
				return textResult(out.(interface{ Text() string }).Text()), nil, nil
			})
	}
	return o
}

func without(s *jsonschema.Schema, fields ...string) *jsonschema.Schema {
	s = s.CloneSchemas()
	for _, f := range fields {
		delete(s.Properties, f)
		s.PropertyOrder = slices.DeleteFunc(slices.Clone(s.PropertyOrder), func(name string) bool { return name == f })
	}
	return s
}

func (o *operation) read() *operation { o.reads, o.scope = true, "read"; return o }

func (o *operation) needs(right string) *operation { o.scope = right; return o }

func (o *operation) tool(text string) *operation { o.text = text; return o }

// reading and writing run an operation of access in one transaction.
func reading[In, Out any](f func(context.Context, *sql.Tx, *access.Caller, In) (Out, error)) func(context.Context, *api, *access.Caller, In) (Out, error) {
	return func(ctx context.Context, a *api, c *access.Caller, in In) (out Out, err error) {
		err = a.view(ctx, func(tx *sql.Tx) (err error) {
			out, err = f(ctx, tx, c, in)
			return err
		})
		return out, err
	}
}

func writing[In, Out any](f func(context.Context, *sql.Tx, *access.Caller, In) (Out, error)) func(context.Context, *api, *access.Caller, In) (Out, error) {
	return func(ctx context.Context, a *api, c *access.Caller, in In) (out Out, err error) {
		err = a.write(ctx, func(tx *sql.Tx) (err error) {
			out, err = f(ctx, tx, c, in)
			return err
		})
		return out, err
	}
}

// operations is the table. The order is that of the tools and of the OpenAPI text.
func operations() []*operation {
	table := []*operation{
		op("repo_list", nil, func(ctx context.Context, a *api, c *access.Caller, in store.RepoListInput) (repoList, error) {
			rows, next, err := a.Store.RepoList(ctx, c, in)
			return repoList{rows, next}, err
		}).read().tool("List the repositories you can read."),
		op("file_read", func(in read.FileRead) (string, []string) { return in.Repo, []string{in.Rev} },
			func(ctx context.Context, a *api, c *access.Caller, in read.FileRead) (read.FileReadOutput, error) {
				return a.read.FileRead(ctx, c, in)
			}).read().tool("Read one or more text files, or line ranges of them, at a revision."),
		op("dir_list", func(in read.DirList) (string, []string) { return in.Repo, []string{in.Rev} },
			func(ctx context.Context, a *api, c *access.Caller, in read.DirList) (read.DirListOutput, error) {
				return a.read.DirList(ctx, c, in)
			}).read().tool("List a directory, or find files by a glob pattern."),
		op("changeset_get", func(in read.ChangesetGet) (string, []string) { return in.Repo, []string{in.Rev} },
			func(ctx context.Context, a *api, c *access.Caller, in read.ChangesetGet) (read.Changeset, error) {
				return a.read.ChangesetGet(ctx, c, in)
			}).read().tool("Show one changeset: message, author, who sent it, parents, and where it landed."),
		op("changeset_create", func(in merge.ChangesetCreate) (string, []string) {
			var revs []string
			if in.ParentID != nil {
				revs = append(revs, *in.ParentID)
			}
			for _, c := range in.Changes {
				if c.From != nil {
					revs = append(revs, c.From.Rev)
				}
			}
			return in.Repo, revs
		}, func(ctx context.Context, a *api, c *access.Caller, in merge.ChangesetCreate) (merge.ChangesetCreateOutput, error) {
			return a.merge.Create(ctx, c, in)
		}).tool("Make a changeset (commit) from edits, without a checkout. All changes apply to parent_id at once. " +
			"The result is a draft until land puts it on a branch.").needs("write"),
		op("draft_keep", func(in store.DraftKeepInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.DraftKeepInput) (store.DraftKeepOutput, error) {
				return a.Store.DraftKeep(ctx, c, in)
			}),
		op("draft_list", func(in read.DraftList) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in read.DraftList) (read.DraftListOutput, error) {
				return a.read.DraftList(ctx, c, in)
			}).read(),

		op("repo_create", func(in store.RepoCreateInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RepoCreateInput) (store.Repository, error) {
				return a.Store.RepoCreate(ctx, c, a.Server, in)
			}),
		op("repo_get", func(in store.RepoGetInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RepoGetInput) (store.Repository, error) {
				return a.Store.RepoGet(ctx, c, in)
			}).read(),
		op("repo_fork", func(in store.RepoForkInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RepoForkInput) (store.Repository, error) {
				return a.Store.RepoFork(ctx, c, a.Server, in)
			}),
		op("repo_rename", func(in store.RepoRenameInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RepoRenameInput) (store.Repository, error) {
				return a.Store.RepoRename(ctx, c, in)
			}),
		op("repo_set", func(in store.RepoSetInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RepoSetInput) (store.Repository, error) {
				out, err := a.Store.RepoSet(ctx, c, in)
				// HEAD of the git copy follows at once: tal verify compares it.
				if err == nil && in.DefaultBranch != nil && a.Copies != nil {
					a.Copies.Sync(ctx, out.ID, 0) // one that is not ready follows at its next use
				}
				return out, err
			}),
		op("repo_delete", func(in store.RepoGetInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RepoGetInput) (store.RepoDeleteOutput, error) {
				return a.Store.RepoDelete(ctx, c, in)
			}),
		op("repo_restore", func(in store.RepoGetInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RepoGetInput) (store.Repository, error) {
				return a.Store.RepoRestore(ctx, c, in)
			}),
		op("server_list", nil, func(ctx context.Context, a *api, c *access.Caller, in store.ServerListInput) (store.ServerListOutput, error) {
			return a.Store.ServerList(ctx, c, in)
		}),
		op("repo_place", func(in store.RepoPlaceInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RepoPlaceInput) (store.RepoPlaceOutput, error) {
				return a.Store.RepoPlace(ctx, c, in)
			}),

		op("whoami", func(in access.WhoamiInput) (string, []string) { return in.Repo, nil }, reading(whoami)),
		op("token_create", nil, writing(tokenCreate)),
		op("token_list", nil, reading(tokenList)),
		op("token_revoke", nil, writing(tokenRevoke)),
		op("principal_create", nil, writing(access.PrincipalCreate)),
		op("principal_set", nil, setPrincipal),
		op("member_set", nil, writing(memberSet)),
		op("grant_set", nil, grantSet),
		op("grant_list", nil, reading(grantList)),
		op("limit_set", nil, writing(func(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.LimitSetInput) (access.LimitSetInput, error) {
			return in, access.LimitSet(ctx, tx, c, in) // the row
		})),
		op("access_change_list", func(in accessChangeListInput) (string, []string) { return in.Repo, nil }, reading(accessChangeList)),
		op("email_set", nil, writing(func(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.EmailSetInput) (emails, error) {
			rows, err := access.EmailSet(ctx, tx, c, in)
			return emails{append([]access.Email{}, rows...)}, err
		})),
	}
	// The tools of history stand after changeset_create.
	i := slices.IndexFunc(table, func(o *operation) bool { return o.name == "changeset_create" }) + 1
	return slices.Concat(slices.Insert(table, i, historyTools()...), historyCalls(), importCalls(), followCalls(), keyCalls(), checkCalls(),
		signInCalls(), removalCalls())
}

// The answers that are lists, and repo_list as text for an agent.

type repoList struct {
	Repos  []store.Repository `json:"repos"`
	Cursor string             `json:"cursor,omitempty"`
}

// Text is the answer for an agent.
func (o repoList) Text() string {
	var b strings.Builder
	for _, r := range o.Repos {
		fmt.Fprintf(&b, "== %s  %s  %s", r.Repo, r.Visibility, read.Show(r.DefaultBranch))
		if r.Mode != "normal" {
			b.WriteString("  " + r.Mode)
		}
		b.WriteByte('\n')
	}
	if len(o.Repos) == 0 {
		b.WriteString("== no repositories\n")
	}
	if o.Cursor != "" {
		fmt.Fprintf(&b, "== more: cursor %s\n", o.Cursor)
	}
	return b.String()
}

type emails struct {
	Emails []access.Email `json:"emails"`
}

// Every time in an answer of /v1 is in microseconds since 1970 (reading.md), so
// the answers of access that hold a time are written anew here.

func micro(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMicro()
}

func microAt(t *time.Time) *int64 {
	if t == nil {
		return nil
	}
	v := t.UnixMicro()
	return &v
}

func timeAt(v *int64) *time.Time {
	if v == nil {
		return nil
	}
	t := time.UnixMicro(*v).UTC()
	return &t
}

type whoAmI struct {
	Account   string         `json:"account"`
	Owner     string         `json:"owner,omitempty"`
	Launcher  string         `json:"launched_by,omitempty"`
	Label     string         `json:"label"`
	ExpiresAt int64          `json:"expires_at"`
	Rights    []access.Right `json:"rights,omitempty"`
}

func whoami(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.WhoamiInput) (whoAmI, error) {
	w, err := access.WhoAmI(ctx, tx, c, in)
	return whoAmI{w.Account, w.Owner, w.Launcher, w.Label, micro(w.Expires), w.Rights}, err
}

type newToken struct {
	Token     string       `json:"token"`
	ID        format.RowID `json:"id"`
	Account   string       `json:"account"`
	ExpiresAt int64        `json:"expires_at"`
}

func tokenCreate(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.TokenCreateInput) (newToken, error) {
	t, err := access.TokenCreate(ctx, tx, c, in)
	return newToken{t.Token, t.ID, t.Account, micro(t.Expires)}, err
}

type tokenInfo struct {
	ID         format.RowID    `json:"id"`
	Account    string          `json:"account"`
	Parent     *format.RowID   `json:"parent,omitempty"`
	Scope      json.RawMessage `json:"scope"`
	Label      string          `json:"label"`
	CreatedBy  string          `json:"created_by"`
	CreatedAt  int64           `json:"created_at"`
	ExpiresAt  int64           `json:"expires_at"`
	RevokedAt  *int64          `json:"revoked_at,omitempty"`
	LastUsedAt *int64          `json:"last_used_at,omitempty"`
}

func tokens(in []access.TokenInfo) []tokenInfo {
	out := make([]tokenInfo, len(in))
	for i, t := range in {
		out[i] = tokenInfo{t.ID, t.Account, t.Parent, t.Scope, t.Label, t.CreatedBy, micro(t.Created), micro(t.Expires),
			microAt(t.Revoked), microAt(t.LastUsed)}
	}
	return out
}

type tokenPage struct {
	Tokens []tokenInfo `json:"tokens"`
	Cursor string      `json:"cursor,omitempty"`
}

func tokenList(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.TokenListInput) (tokenPage, error) {
	rows, next, err := access.TokenList(ctx, tx, c, in)
	return tokenPage{tokens(rows), next}, err
}

type stopped struct {
	Stopped int64 `json:"stopped"`
}

func tokenRevoke(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.TokenRevokeInput) (stopped, error) {
	n, err := access.TokenRevoke(ctx, tx, c, in)
	return stopped{n}, err
}

type memberRow struct {
	Group     string      `json:"group"`
	Principal string      `json:"principal"`
	Left      []tokenInfo `json:"left,omitempty"`
	Trusts    []trustRow  `json:"left_trusts,omitempty"`
}

func memberSet(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.MemberSetInput) (memberRow, error) {
	out, err := access.MemberSet(ctx, tx, c, in)
	return memberRow{out.Group, out.Principal, tokens(out.Left), trustRows(out.Trusts)}, err
}

type principalSet struct {
	Account access.Account `json:"account"`
	Left    []tokenInfo    `json:"left,omitempty"`
	Trusts  []trustRow     `json:"left_trusts,omitempty"`
}

// PrincipalSet and GrantSet take the database too, to write their change in the
// access log in the same transaction.
func setPrincipal(ctx context.Context, a *api, c *access.Caller, in access.PrincipalSetInput) (principalSet, error) {
	var out access.PrincipalSetOutput
	err := a.write(ctx, func(tx *sql.Tx) (err error) {
		out, err = access.PrincipalSet(ctx, a.DB, tx, c, in)
		return err
	})
	return principalSet{out.Account, tokens(out.Left), trustRows(out.Trusts)}, err
}

type grantSetInput struct {
	Principal string `json:"principal"`
	In        string `json:"in"`
	Right     string `json:"right"`
	Pattern   string `json:"pattern,omitempty"`
	Expires   *int64 `json:"expires,omitempty" jsonschema:"microseconds since 1970; without it the grant has no end"`
	Remove    bool   `json:"remove,omitempty"`
}

type grant struct {
	Principal string `json:"principal"`
	Owner     string `json:"owner,omitempty"`
	In        string `json:"in"`
	Right     string `json:"right"`
	Pattern   string `json:"pattern,omitempty"`
	ExpiresAt *int64 `json:"expires_at,omitempty"`
}

func grantOf(g access.Grant) grant {
	return grant{g.Principal, g.Owner, g.In, g.Right, g.Pattern, microAt(g.Expires)}
}

func grantSet(ctx context.Context, a *api, c *access.Caller, in grantSetInput) (grant, error) {
	var out access.Grant
	err := a.write(ctx, func(tx *sql.Tx) (err error) {
		out, err = access.GrantSet(ctx, a.DB, tx, c, access.GrantSetInput{Principal: in.Principal, In: in.In,
			Right: in.Right, Pattern: in.Pattern, Expires: timeAt(in.Expires), Remove: in.Remove})
		return err
	})
	return grantOf(out), err
}

type grantPage struct {
	Grants []grant `json:"grants"`
	Cursor string  `json:"cursor,omitempty"`
}

func grantList(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.GrantListInput) (grantPage, error) {
	rows, next, err := access.GrantList(ctx, tx, c, in)
	out := grantPage{make([]grant, len(rows)), next}
	for i, g := range rows {
		out.Grants[i] = grantOf(g)
	}
	return out, err
}

type accessChangeListInput struct {
	Repo   string `json:"repo,omitempty"`
	After  *int64 `json:"after,omitempty" jsonschema:"microseconds since 1970"`
	Cursor string `json:"cursor,omitempty"`
}

type accessChange struct {
	ID        format.RowID  `json:"id"`
	At        int64         `json:"at"`
	Account   string        `json:"account"`
	TokenID   *format.RowID `json:"token_id,omitempty"`
	Operation string        `json:"operation"`
	Input     string        `json:"input"`
}

type changePage struct {
	Changes []accessChange `json:"changes"`
	Cursor  string         `json:"cursor,omitempty"`
}

func accessChangeList(ctx context.Context, tx *sql.Tx, c *access.Caller, in accessChangeListInput) (changePage, error) {
	rows, next, err := access.AccessChangeList(ctx, tx, c,
		access.AccessChangeListInput{Repo: in.Repo, After: timeAt(in.After), Cursor: in.Cursor})
	out := changePage{make([]accessChange, len(rows)), next}
	for i, r := range rows {
		out.Changes[i] = accessChange{r.ID, micro(r.At), r.Account, r.TokenID, r.Operation, r.Input}
	}
	return out, err
}
