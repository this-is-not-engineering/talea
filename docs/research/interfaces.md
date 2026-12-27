# Protocol, transports, the `tal` command and import

[`docs/design/`](../design/README.md) wins where it differs from this file.

Designed on 2026-12-27, from the project owner's comments on the proposal, and corrected the same day after a review (see `repositories.md`); the corrections were not reviewed again. Nothing is built. `[P]` marks a probe on git 2.43.0.

## The published protocol

- One table of operations in Go. Each has a name, an input struct and an output struct. From it come the MCP tools at `/mcp`, the HTTP calls at `POST /v1/<operation>`, the `tal` subcommands and the published description.
- The description is an OpenAPI 3.1 file, generated from the structs and kept in the repository. A test fails when a change to it would break an existing client.
- Within `v1` changes only add: new operations, new optional inputs, new outputs. Clients ignore outputs they do not know. A breaking change is `v2`, and both are served for at least a year.
- Errors have a fixed list of codes: `not_found`, `denied`, `conflict`, `checks_missing`, `behind`, `too_large`, `invalid`, `rate_limited`, `unavailable`. Each says whether to retry. A new code may be added in `v1`, and a client treats an unknown one by its retry flag.
- Lists use a cursor. A `land` carries a request key chosen by the caller: the same key returns the first successful result, and a refusal is not remembered.
- File contents do not travel in JSON: upload with `PUT /v1/repos/<owner>/<name>/blobs`, read with `GET …/raw/<rev>/<path>`.
- Events are numbered per repository: `events(repo, after, limit, wait)`. A call for several repositories takes a position for each. One counter for the whole server would make every land wait on one row. Webhooks are a small program on top of it, and belong to a product.
- The Go package `client` is generated from the same table. It is the package `tal` itself uses.

It is called `v1beta` from step 1, and `v1` when step 5 ends, once a program outside this project has used it.

## Which kind of API

Remote calls over HTTP with JSON: `POST /v1/<operation>`. It is not REST, not GraphQL and not gRPC. File contents are the exception: they are plain `PUT` and `GET`. This is the public API; calls between our own processes are gRPC, see below.

| Style | Verdict |
|---|---|
| REST | No. The operations are verbs, such as `land` and `diff`, and MCP needs named operations with an input. REST would be a second shape of the same thing. |
| GraphQL | No. It lets the caller compose any query, so the cost of one is hard to bound, and HTTP caches do not see it. It suits a web page over many related objects; a forge product can put it in front. |
| gRPC | Not in public. MCP is JSON-RPC, so the JSON form is needed in any case, and browsers cannot call gRPC without a proxy or gRPC-Web. Used inside. |

What limits speed at a large scale is reading: file contents, trees and history. Those are answered by an HTTP cache with the content hash as the `ETag`, by many servers over one store, and by fewer round trips, such as several paths in one `file_read`. Large bytes never pass through JSON, where gRPC would win most. In a small measurement on 2026-12-27, encoding a directory of 100 entries as JSON in Go took 36 microseconds, decoding it 69, and a whole local HTTP call 126. A database read or a network hop costs more than that. Protobuf is measured in the next section.

If products ever ask for public gRPC, `connect-go` v2.2.0 serves it and JSON from one handler. In a probe a stock `grpc-go` client and a plain JSON `POST` both worked against one such server, errors and a stream of events included.

### MCP over gRPC

Checked on 2026-12-27, after the project owner shared links. It changes nothing for now: MCP stays on its two standard transports.

- [Google proposed it](https://cloud.google.com/blog/products/networking/grpc-as-a-native-transport-for-mcp) in January 2026, for companies whose services already speak gRPC and would otherwise need a translating proxy. Talea has no such services: one table of Go functions already serves MCP and `/v1`. The post gives no measurements of its own.
- The MCP maintainers [keep two official transports](https://blog.modelcontextprotocol.io/posts/2025-12-19-mcp-transport-future/), stdio and Streamable HTTP. Others are custom. The proposal for pluggable transports, [SEP-2598](https://github.com/modelcontextprotocol/modelcontextprotocol/pull/2598), was deferred in May 2026 and has a revised draft.
- Clients decide this. The MCP page of Claude Code does not mention gRPC, so an agent there could not connect to such a server.
- [JSON-RPC 2.0](https://www.jsonrpc.org/specification) defines messages and leaves the transport open, but the data format is JSON. The Go SDK v1.9.1 has a `Transport` interface that carries JSON-RPC messages. gRPC under it would therefore wrap JSON, with no gain from protobuf encoding.
- [Google's protobuf definitions](https://github.com/GoogleCloudPlatform/mcp-grpc-transport-proto) follow MCP 2026-07-28. We found a Python transport and no Go one.
- [`mcp-grpc-transport`](https://github.com/danielsmithdevelopment/ClawQL/tree/main/packages/mcp-grpc-transport) from ClawQL is TypeScript, so it cannot be used here. Its page says 1.0.0, while npm has 0.2.0 from May 2026.

Look again when a client that our users have can connect over gRPC, or when a Go transport is released. It would then be one more listener on the same table.

## Between our own processes: gRPC from step 1

Decided by the project owner on 2026-12-27: gRPC from day one, for internal calls only.

- One internal service, described in a `.proto` file and served with `grpc-go`. The public operations stay Go structs and do not come from this file.
- Who calls it:

| Caller | Calls | Step |
|---|---|---|
| The server itself, in its own process | The write path: create a changeset, land, move branches | 1 |
| The git push hook, a child process of git, over a unix socket | The checks and the branch move of a push | 4 |
| Another server, over TCP | A write forwarded to the repository's home | 6 |

- With one server there is nothing to send over a network before step 4. A call in the same process is a Go method call on the generated interface, without encoding. The tests run the same calls over a real connection as well, so that the split is proven early.
- Not on it: git traffic for another server's repository, which is forwarded as HTTP or SSH bytes; and `tal runner`, which stays on the public HTTP calls, because any script must be able to be a runner.
- **Security.** It has its own socket or port and never shares the public one. The unix socket is readable only by the server's account. Between servers it needs TLS with a certificate on both sides. A forwarded write carries the principal and rights that the first server verified, so whoever can call this service can act as anybody.
- It is not a published protocol. A rolling upgrade runs two releases side by side, so fields are only added within one release step; `buf breaking` checks this, and in a probe it reported a changed field type.
- Paths are `bytes` in it. A `string` field refused a path that is not valid UTF-8 in the probe.
- Permanent ids never depend on protobuf. The hashed encoding stays the hand-written one.

Measured on 2026-12-27 on one machine, for a directory of 100 entries: encoding took 10 microseconds with protobuf and 33 with Go's JSON package; the message was 5.9 KB against 10.4 KB; a whole call took 145 microseconds over a unix socket and 156 over local TCP. These are small numbers beside a database read. The gain is a typed, checked contract and streams, more than speed.

## Size of a tool result

A tool result goes into a model's context, where it is paid for on each following turn. Claude Code warns above 10,000 tokens and limits a result to 25,000 by default (its documentation, read on 2026-12-27). 24 KiB of text is roughly 6,000 to 8,000 tokens, so it stays below the warning; that conversion is an estimate.

The cap is a default of the MCP side: a caller may ask for up to 256 KiB, and the rest comes through a cursor. HTTP and `tal` have no such cap and stream.

## Transports for git

- HTTPS, with the token as the password.
- SSH, with a server inside `tal serve` (`golang.org/x/crypto/ssh`). It accepts exactly two commands, `git-upload-pack` and `git-receive-pack`, and runs them behind the same checks as HTTPS. No shell, no forwarding, no system accounts. It comes in step 4, together with push.
  - A key is stored like a token, with its own repositories, paths, rights and expiry. It never has more rights than the token that registered it, and registering one needs a right that agent tokens lack by default. Revoking the principal or that token revokes the key.
  - The server reads the client's requests and checks the wanted ids before git sees them, as it does over HTTPS.
- The unencrypted `git://` protocol: no.

## `tal` for people

Git stays the default for people. `tal` is an addition, never a requirement.

- From step 1: every operation as a subcommand, because it comes from the table. `tal repo create`, `tal import`, `tal log`, `tal show`, `tal cat`, `tal diff`, `tal land`, `tal check list`. No clone is needed. Text for people, `--json` for scripts.
- `tal login` keeps the token in the system's keychain and gives it to git as a credential helper. So one login covers `git` and `tal`.
- In step 6: `tal checkout`, a working copy that fetches only the directories asked for. It is for repositories too large to clone, for people and agents alike.
- Not planned: staging, rebase, branch switching, or anything else that copies git's own commands.

## Import

| Way | For | Step |
|---|---|---|
| `tal import <git url>`: the server fetches it | Most cases. It can be repeated, see below. | 3 |
| `tal import <directory or bundle file>`: uploaded from a machine | A repository the server cannot reach | 3 |
| `git push --mirror` into an empty repository | People who have only git | 4 |
| `tal import --follow <git url>` | Living beside the old host: the server fetches again on a timer and refuses other writes until the repository is switched over | 3 |

A mirror push is checked strictly and may be refused where an import is not. In a probe `[P]`, one old commit with a malformed time zone made git refuse the whole mirror push under strict checks, while a fetch kept that commit. So `tal import` runs git's strict checks with a short fixed list of exceptions, for faults in dates, names and file modes, and reports each one. Anything that can harm a client is still refused: `.git` in a path, unsafe `.gitmodules`, unsafe links. The report warns that a client with `fetch.fsckObjects=true` cannot clone such a repository, and that its history cannot be pushed into another strict one.

A repeated import never drops a commit made here. It moves a branch only if the branch is where the last import left it; otherwise it skips the branch and says so. No existing id changes. In follow mode the server also mirrors force pushes and deletions, and refuses `land`, push and branch changes. Switching over ends that mode in one transaction, and every import transaction checks the mode first.

**Kept, with the same commit ids:** all commits that a branch or tag reaches, with author, committer, dates, message and signature, byte for byte; merges with all their parents; branches; light and annotated tags, signed ones included; file modes and symbolic links; submodule entries; the small pointer files of LFS.

**Not kept:**

- Issues, merge requests, reviews, wikis, releases, permissions, hooks and CI settings. They belong to the old host, not to git. A forge product moves them.
- LFS contents, until LFS support arrives in step 5. The import lists the files concerned.
- Other refs, such as `refs/notes/*` and `refs/pull/*`, unless they are named.
- Commits that no branch or tag reaches, reflogs and stashes.

**Refused:** a shallow clone, because its history is incomplete, and SHA-256 repositories.

An import by URL makes the server open a connection on a caller's word. It needs its own right. Git reaches the network only through a proxy inside `tal serve`, which resolves the name, refuses private, link-local and cloud metadata addresses, and connects to the very address it checked, on every connection. Checking only the URL is not enough, because git resolves the name again. Redirects are off, only `https` is allowed, a path on the server's own disk is never accepted, and each import has limits on time and size. The operator can allow a host by name and port. Credentials for the old host are used once and not stored, except for `--follow`, where they are encrypted.

## Not checked

The internal service was tried only as a probe with one read call: no certificates, no hook and no second server. The SSH server, OpenAPI generation from the structs, the size of `tal`, and an import of a large repository. No LFS repository was tried.
