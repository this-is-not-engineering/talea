# MCP surface: first draft

The draft that `mcp-review.md` reviews. Several parts were rejected there; `design.md` holds the corrected tool list. `vcsd` and `vcs` are placeholder names.

## 1. Decisions

Grounded in MCP revision 2026-07-28 (current today) and go-sdk v1.9.1, compiled and run on Go 1.27.5. `vcsd`, `vcs`: placeholder names.

- **Tools are the API.** One Go table of typed functions; `add` registers each as an MCP tool (schemas inferred from its structs) and as `POST /v1/<name>`, which the command line calls.
- **Stateless:** that revision has no sessions and no `initialize` handshake.
- **Results fit a model:** output schema, byte cap, cursor.
- **Control, not bulk:** bytes use the object plane; results carry ids and URLs.
- **Writes are deterministic in (caller, arguments):** a re-issued call returns the same result.
- **Tools only;** identity comes from the token, never from arguments.

## 2. Transport and deployment

`vcsd`, one listener:

- `POST /mcp`: Streamable HTTP, `StreamableHTTPOptions{Stateless: true, JSONResponse: true}`; the SDK serves 2026-07-28 only with `Stateless` set (`mcp/streamable.go`). One JSON body per call, `GET` is 405, and 2025-11-25 clients work without a session id (tested).
- `POST /v1/<name>`: same functions, plain JSON.
- `GET`, `PUT /o/<kind>/<id>`: object plane.

Sessions: none. Cross-call state is content ids and cursors passed as arguments, as the spec directs, so any replica answers any call.

Load balancer: round-robin, no affinity. Each `tools/call` POST carries `Mcp-Method` and `Mcp-Name` headers, so it can limit or route per tool without reading bodies; the SDK rejects a header that contradicts the body (400, tested). Capabilities `{"tools":{}}`: no list-change stream.

Locally: `vcs mcp` over stdio (`StdioTransport`), started in the working copy: the same table bound to a `/v1` forwarder (tested), token from the environment, plus three `wc_*` tools.

## 3. Tools

Every tool sets `openWorldHint` false; writes set `DestructiveHint` false explicitly (unset means true).

|Tool|Purpose|Inputs|Structured output|RO/Destr/Idem|Bounds|
|---|---|---|---|---|---|
|`changeset_get`|resolve; metadata, changed paths, where it landed|`rev`, `cursor`|`id`, `parents`, `author`, `committer`, `message`, `changes[{path,op,blob,size}]`, `landed[{ref,seq,id}]`, `next_cursor`|y/n/y|500 changes per page|
|`file_read`|text file or line range|`rev`, `path`, `start_line`, `max_bytes`|`changeset`, `blob`, `size`, `text`, `next_line`, `url`|y/n/y|32 KiB default, 128 KiB max; binary or larger: `url` only|
|`dir_list`|one directory level|`rev`, `path`, `cursor`|`changeset`, `entries[{name,kind,id,size}]`, `next_cursor`|y/n/y|1,000 per page|
|`history`|first-parent log, optionally one path|`rev`, `path`, `cursor`|`items[{id,author,time,subject}]`, `next_cursor`|y/n/y|100 per page|
|`blame`|last change per line range|`rev`, `path`, `start_line`|`ranges[{start,lines,id,author,time}]`, `next_line`|y/n/y|2,000 lines; no file text|
|`diff`|two revisions, or one changeset|`head`, `base`, `paths`, `patch`, `cursor`|`files[{path,status,old,new,added,removed,patch}]`, `next_cursor`|y/n/y|200 files per page; 32 KiB patch text|
|`ancestry`|merge base, ancestor test|`a`, `b`|`merge_base`, `a_in_b`, `b_in_a`|y/n/y|fixed|
|`changeset_create`|commit without a checkout; content inline|`parent`, `message`, `author`, `author_time`, `changes[{path, text or blob or delete, mode}]`|`id`, `parent`, `paths`|n/n/y|4 MiB request|
|`rebase`|rebase a linear stack|`source`, `onto`, `resolutions`|result below|n/n/y|50 conflicts per page|
|`land`|rebase onto the ref, move it|`source`, `ref`, `resolutions`|same, plus `landed`, `ref_seq`|n/n/y|same|
|`wc_checkout`*|write directories to disk|`rev`, `dirs`|`changeset`, `files`, `bytes`, `skipped_dirty`|n/n/y|counts only|
|`wc_status`*|local changes|`cursor`|`base`, `changes[{path,op}]`, `next_cursor`|y/n/y|1,000 per page|
|`wc_commit`*|commit local changes|`message`, `paths`|`id`, `parent`, `paths`|n/n/y|ignore file applies|

*Local stdio process only.

**Revision.** `rev` is a ref name or a changeset id (64 hex). Reads accept either and return `changeset`, the resolved id; a cursor encodes that id and a position, so pages stay consistent while the ref moves. `parent` and `source` accept ids only. Cursors are plain arguments: MCP pagination covers list methods only.

**Retries.** A changeset id hashes parents, committer, author, message, changes and `author_time`, which is optional because a model has no clock: unset hashes as unset, and receive time goes in the unhashed log row (a change to the base design). `rebase` is a pure function of `source` and the resolved `onto`. `land` first reads the landed-as record for `(ref, source)`.

**Conflict.** A normal result, not `isError`:

```json
{"status":"conflict","onto":"<id>","conflicts":[{"path":"a/b.go","kind":"content",
 "base":"<blob>","ours":"<blob>","theirs":"<blob>","marked":"<diff3 text>"}],"next_cursor":""}
```

`status`: `ok` (with `head`, `mapping[{from,to}]`), `conflict`, `busy`. `kind`: `content`, `delete_modify`, `add_add`, `file_dir`, `mode`. `marked` only for text under 16 KiB. Nothing is stored: re-issue the call with `resolutions[{path, text or blob or delete}]`.

## 4. Bulk data

Not through MCP: checkouts, binary files, files over the cap, git import. Base64 in JSON adds a third, all of it model context.

Instead: `GET /o/<kind>/<id>`, immutable and cacheable; `PUT /o/blob/<id>`, hash verified; same bearer token. `vcs` is the caller: `wc_checkout` walks trees over `/o`; the model sees counts.

Pointer: fields `blob`, `size`, `url`. No `resource_link` block: the spec reserves `https://` resource URIs for what a client can fetch unaided, and a host cannot attach our token. Add `mcp.ResourceLink` once URLs are signed.

## 5. Resources and prompts

Neither. Resources are picked by the host application, not the model; `resources/read` has no range or cursor and returns whole contents; a second read path doubles the limit and permission code. Prompts are user-invoked templates. Workflow guidance goes in `ServerOptions.Instructions`, which `server/discover` returns (tested).

## 6. Authorization

Spec: authorization is optional. A remote server that has it is an OAuth 2.1 resource server: RFC 9728 metadata, 401 with `WWW-Authenticate: Bearer resource_metadata=…`, bearer token in the header only, audience bound to this server, no token forwarding, 403 `insufficient_scope`; plus `Origin` validation. stdio takes credentials from the environment.

First version: static bearer tokens in a server file (hash to principal, scopes, write prefixes, expiry) behind one `auth.TokenVerifier`. `auth.RequireBearerToken` wraps `/mcp`, `/v1` and `/o`, behind `http.NewCrossOriginProtection`; a non-loopback bind needs TLS. Later: issuer-signed tokens, and `auth.ProtectedResourceMetadataHandler` lists `AuthorizationServers`.

Checks live in the functions, shared by both surfaces. Per tool: scope `read`, `write` or `land` against `TokenInfo.Scopes`. Per path: write rules run in the one ref-move function, over every changeset moved, and early in `changeset_create`. Read is repository-wide.

Committer: `TokenInfo.UserID`, set by the verifier, never an argument. On stdio `TokenInfo` is nil; the server stamps from the forwarded token (tested).

## 7. Long-running work

- **Land retries** run inside one call: per-ref mutex, rebase, compare-and-swap, 10 s budget, then `busy`. After a dropped connection the client re-issues (spec); the landed-as record answers.
- **Git import** is not a tool: an operator runs `vcs import git`, resumable from its SHA map.
- **Backfill:** a read over 1,000 changesets ahead of derived data returns `isError` "deriving, retry in N s" and queues one job. Re-issuing is the poll.
- Tasks extension (`io.modelcontextprotocol/tasks`): unused; SDK v1.9.1 lacks it.

## 8. Go wiring

```go
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type FileReadIn struct {
	Rev  string `json:"rev" jsonschema:"ref name or changeset id"`
	Path string `json:"path"`
}
type FileReadOut struct {
	Changeset string `json:"changeset"`
	Text      string `json:"text"`
}

func add[In, Out any](s *mcp.Server, mux *http.ServeMux, name, desc string, ann *mcp.ToolAnnotations,
	fn func(context.Context, *auth.TokenInfo, In) (Out, error)) { // MCP tool + POST /v1/<name>
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc, Annotations: ann},
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
			out, err := fn(ctx, caller(req), in) // caller: req.GetExtra().TokenInfo, nil on stdio
			return nil, out, err
		})
	mux.HandleFunc("POST /v1/"+name, func(w http.ResponseWriter, r *http.Request) {
		var in In
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if out, err := fn(r.Context(), auth.TokenInfoFromContext(r.Context()), in); err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		} else {
			json.NewEncoder(w).Encode(out)
		}
	})
}
func table(s *mcp.Server, mux *http.ServeMux, v api) {
	read := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: new(false)}
	add(s, mux, "file_read", "Read a text file at a revision.", read, v.FileRead)
}
func main() {
	s, mux := mcp.NewServer(&mcp.Implementation{Name: "vcsd", Version: "0.1"}, serverOptions), http.NewServeMux()
	table(s, mux, backend())
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	run := func() error { return http.ListenAndServe("127.0.0.1:8080", guard(mux)) }
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		run = func() error { return s.Run(context.Background(), &mcp.StdioTransport{}) }
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
```

59 lines, gofmt-clean. Appendix A holds `api`, `backend`, `caller`, `serverOptions`, `guard`.

## 9. Cut

- Resources, prompts, subscriptions, tasks, elicitation, sampling, progress events: no use yet (sections 5, 7).
- `blob_put`: inline `text` and `PUT /o` cover it. A text-edit change (replace old string with new): add when agents resend whole files.
- Tools for refs, redaction, rules, import, merge, revert, search: operator command line, or later.
- `repo` argument, `x-mcp-header` routing: one repository per server.
- Per-scope tool lists; own authorization server; `mark3labs/mcp-go` (not evaluated).

## 10. Not checked

- Only stub `file_read` ran; the other twelve tools are designs, their caps and page sizes guesses.
- curl and piped stdin only: no real MCP host, load balancer or second replica.
- Spec pages not read: stdio, schema reference, subscriptions, caching, security best practices, full Tasks text.
- Unwritten: 403 scope path, issuer-signed tokens.
- One stdio reply was lost when stdin closed straight after the request.

## Appendix A: helper file compiled with the skeleton

Compiled and run with the section 8 skeleton on Go 1.27.5 against go-sdk v1.9.1. The review rejects three things in it: the store-backed fallback in `backend`, `http.NewCrossOriginProtection` as the rebinding control, and a metadata document with no authorization server.

```go
package main

// Names used in the design text but not in the 60-line skeleton. Compiled and run with it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const self = "http://127.0.0.1:8080"

// api is what the method table binds to: the store-backed svc on the server,
// the remote forwarder in the local stdio process.
type api interface {
	FileRead(context.Context, *auth.TokenInfo, FileReadIn) (FileReadOut, error)
}

func backend() api {
	if up := os.Getenv("VCS_UPSTREAM"); up != "" {
		return remote{up, os.Getenv("VCS_TOKEN")}
	}
	return svc{}
}

type remote struct{ url, token string }

func (r remote) FileRead(ctx context.Context, _ *auth.TokenInfo, in FileReadIn) (FileReadOut, error) {
	return post[FileReadOut](ctx, r, "file_read", in)
}

func post[Out any](ctx context.Context, r remote, name string, in any) (out Out, err error) {
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, "POST", r.url+"/v1/"+name, bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return out, errors.New(string(bytes.TrimSpace(msg)))
	}
	return out, json.NewDecoder(res.Body).Decode(&out)
}

type svc struct{} // real one holds the store

func (svc) FileRead(_ context.Context, who *auth.TokenInfo, in FileReadIn) (FileReadOut, error) {
	if in.Path == "missing" {
		return FileReadOut{}, errors.New("no such path at this revision")
	}
	id := "stdio"
	if who != nil {
		id = who.UserID
	}
	return FileReadOut{Changeset: in.Rev, Text: "stub read by " + id}, nil
}

func (svc) Alpha(context.Context, *auth.TokenInfo, struct{}) (struct{}, error) {
	return struct{}{}, nil
}

var serverOptions = &mcp.ServerOptions{
	Instructions: "Read with a ref name or changeset id; write with changeset ids.",
	Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}, // no logging, no listChanged
	SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) { c.TTLMs = 300000 },
}

func caller(req *mcp.CallToolRequest) *auth.TokenInfo {
	if x := req.GetExtra(); x != nil {
		return x.TokenInfo
	}
	return nil
}

func verify(_ context.Context, tok string, _ *http.Request) (*auth.TokenInfo, error) {
	if tok == "" || tok != os.Getenv("VCS_TOKEN") { // first version: static token
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{UserID: "agent-1", Scopes: []string{"read"}, Expiration: time.Now().Add(time.Hour)}, nil
}

func guard(mux *http.ServeMux) http.Handler {
	mux.Handle("/.well-known/oauth-protected-resource", auth.ProtectedResourceMetadataHandler(
		&oauthex.ProtectedResourceMetadata{Resource: self + "/mcp", ScopesSupported: []string{"read"},
			AuthorizationServers: nil})) // filled in when tokens come from an OAuth issuer
	add(mcp.NewServer(&mcp.Implementation{Name: "unused"}, nil), http.NewServeMux(), "alpha", "", nil, svc{}.Alpha)
	_ = &mcp.ToolAnnotations{DestructiveHint: new(false), IdempotentHint: true} // write tools: additive
	_ = &mcp.StreamableHTTPOptions{MaxRequestBodyBytes: mcp.DefaultMaxRequestBodyBytes}
	_ = &mcp.ResourceLink{URI: self + "/o/blob/00", Name: "blob"} // later, when object URLs are self-authorizing
	protected := auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: self + "/.well-known/oauth-protected-resource", Scopes: []string{"read"}})(mux)
	open := http.NewServeMux()
	open.Handle("/.well-known/", mux)
	open.Handle("/", protected)
	return http.NewCrossOriginProtection().Handler(open) // Origin check the transport spec requires
}
```
