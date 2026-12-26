# What a Go program can use to speak git

Research report written by an agent on 2026-12-26, lightly cleaned. `scratch/` paths were temporary.

Sources were read today; probes ran on Go 1.27.5, git 2.43.0, 4 cores. "(inferred)" marks inference.

## 1. go-git
- Versions (proxy.golang.org, https://github.com/go-git/go-git/releases): v5.19.5, 2026-12-16, "Latest"; v6.0.0-beta.2, 2026-12-01, pre-release. Apache-2.0. v6 final release date: not found.
- v5 server side: `plumbing/transport/server` sessions, protocol v0/v1, no HTTP handler (source read).
- v6 server side (module source read): `backend.Backend` is an `http.Handler` for smart HTTP (dumb requests get 403) and has `Serve` for SSH or TCP streams. `transport.UploadPack` and `transport.ReceivePack` take a `storage.Storer`; a `transport.Loader` maps a URL to a Storer, so the store need not be a repository on disk.
- Protocol v2: served for upload-pack. It advertises only `ls-refs`, `fetch=shallow`, `object-format`. `serve.go` lists as TODO: `unborn`, `filter`, `ref-in-want`, `sideband-all`, `packfile-uris`, `wait-for-done`, `server-option`, `object-info`. COMPATIBILITY.md (beta.2 and main) still says "pack-protocol v2 ❌"; the document lags the source. https://github.com/go-git/go-git/blob/v6.0.0-beta.2/COMPATIBILITY.md
- Packfiles: encoder and parser, pack version 2, SHA-1 and SHA-256, ofs-delta, sliding-window delta selection (`pack.window`, depth limit 50). No thin packs in either direction, no multi-pack-index.
- Partial clone: the client can fetch with a filter but cannot fetch the withheld objects later; "Not offered when serving".
- Push: `ReceivePackHooks{PreReceive, PostReceive}` run in-process after unpack. `backend.Backend` does not pass hooks, and for push it only checks that an `Authorization` header exists.
- Other gaps (compatibility document): fast-import, gc, fsck, bundle, merge beyond fast-forward.
- Large repositories: issue #1691 (serving linux.git with a 2025-10 v6 snapshot ran 176 minutes and was killed at 47 GB) was closed "not planned" by the stale bot on 2026-07-17. https://github.com/go-git/go-git/issues/1691. My own measurement is under Probes.

## 2. Driving the git binary
Checked by running each command outside a repository, except `http-backend`, `receive-pack` and `fast-export` (documentation only).

| Command | Needs | Notes |
|---|---|---|
| `git http-backend` | repositories under `GIT_PROJECT_ROOT` | CGI. v2 through `HTTP_GIT_PROTOCOL`. Push only with `REMOTE_USER` or `http.receivepack=true` (got 403). |
| `upload-pack --stateless-rpc [--http-backend-info-refs]` | repository | v2 through `GIT_PROTOCOL`. Filters need `uploadpack.allowFilter`. |
| `receive-pack --stateless-rpc` | repository | Runs hooks. Ignores v2. |
| `fast-import`, `fast-export` | repository | |
| `pack-objects`, `cat-file --batch`, `unpack-objects`, `hash-object -w`, `index-pack --stdin` | repository | `cat-file --batch`: 110,199 objects in 2.06 s. |
| `index-pack <file>`, `hash-object --stdin` | nothing | Indexed a 110,199-object pack in 0.77 s. |

Sources: `Documentation/git-http-backend.adoc` and `git-upload-pack.adoc` at https://github.com/git/git/tree/v2.98.0.

## 3. The protocol
- Current git (tags at https://github.com/git/git): 2.98.0, tagged 2026-12-21; its release notes call it the "antepenultimate release" before Git 3.0. Before it: 2.56.0, 2026-09-27. Local: 2.43.0, 2023-11-20.
- Minimum for clone and fetch (proved, probe e): answer `GET …/info/refs?service=git-upload-pack` with `version 2`, `ls-refs`, `fetch`, flush. Answer `POST …/git-upload-pack` for `command=ls-refs` (id and name per ref, `symref-target` on HEAD) and `command=fetch` (when `have` lines come without `done`: `acknowledgments`, `ACK` lines, `ready`, delimiter; then `packfile` on side-band 1). A pack without deltas is accepted. https://git-scm.com/docs/gitprotocol-v2
- Push is not in v2. git 2.43 sent no `Git-Protocol` header on push, and `receive-pack` with `GIT_PROTOCOL=version=2` printed a v0 advertisement (both observed). The server must parse the client's pack, deltas included.
- v2 capabilities in `serve.c`: 2.43 has agent, ls-refs, fetch, server-option, object-format, session-id, object-info, bundle-uri; 2.98 adds promisor-remote. Fetch features are the same in both: shallow, wait-for-done, and by configuration filter, ref-in-want, sideband-all, packfile-uris.
- packfile-uri: v2 only. The server lists http or https URIs of packs ahead of the inline pack. The client uses them only when `fetch.uriprotocols` is set (empty by default). Stock server support is `uploadpack.blobPackfileUri`, marked experimental. The design document is identical in 2.43 and 2.98.
- bundle-uri: a v2 command that lists bundles to download before the fetch. Client opt-in: `transfer.bundleURI`, default false in both versions.

## 4. Other Go git servers
All of these run the git binary for the wire protocol:
- Gitea v28.5.0 (2026-12-17): `upload-pack` and `receive-pack` with `--stateless-rpc`, passing `GIT_PROTOCOL`. go-git v5.19.2 is used only under the optional `gogit` build tag; the go.mod on `main` no longer lists go-git. https://github.com/go-gitea/gitea/blob/v28.5.0/routers/web/repo/githttp.go
- Forgejo (branch `forgejo`): same pattern. Version: not checked. https://codeberg.org/forgejo/forgejo/src/branch/forgejo/routers/web/repo/githttp.go
- Gitaly 19.7.0-rc3: executes `upload-pack --stateless-rpc`; its README requires git 2.47.0 or newer. https://gitlab.com/gitlab-org/gitaly/-/blob/master/internal/gitaly/service/smarthttp/upload_pack.go
- soft-serve v0.12.4 (2026-10-23): `exec.CommandContext(ctx, "git")`. https://github.com/charmbracelet/soft-serve/blob/main/pkg/git/service.go
- gitkit v0.4.0 (2023-07-22): executes git; `http.go` sets no `GIT_PROTOCOL`, so v0 only (inferred). https://github.com/sosedoff/gitkit/blob/master/http.go
- A Go server that implements the protocol itself, other than go-git's backend: not found.

## 5. Remote helper
- git runs `git-remote-<name> <remote> <url>` for `<name>://` URLs, sets `GIT_DIR`, and writes commands on stdin. `capabilities` is mandatory. https://git-scm.com/docs/gitremote-helpers
- Fetch needs one of: `connect` (a pipe to a server that speaks upload-pack), `stateless-connect` (v2; "experimental; for internal use only"), `fetch` (the helper writes objects into the local repository itself), `import` (the helper prints a fast-import stream). Push needs `connect`, `push`, or `export` (git pipes fast-export in; `refspec` is mandatory). Both need `list`.
- Without a local object store: yes, with `import` and `export` (proved, probe d). Costs: the helper must be installed on every client, and git ids come from the stream, so the stream must be byte-stable (inferred).

## Probes
In `scratch/go-blocks`, one directory each. Line counts exclude blanks and comments. `git fsck --strict` passed on every result.
- a1, go-git `backend`, 18 lines: clone, `--depth 1`, incremental fetch and push (with a dummy `Authorization` header) worked; v2 used. `--filter=blob:none` printed "filtering not recognized by server" and delivered a full clone.
- a2, wrapper of `upload-pack` and `receive-pack --stateless-rpc`, 66 lines, standard library: the same operations worked; v2 used. Partial clone worked (60 blobs withheld) once `uploadpack.allowFilter` was set.
- a3, `git http-backend` under `net/http/cgi`, 17 lines: clone worked; v2 used.
- One repository of 10,000 commits, 110,199 objects, 11 MiB packed, cloned through both: a2 2.1 s; a1 16.8 s with 580 MB peak server memory. With `pack.window=0`, a1 took 27.5 s and sent 150 MiB.
- b, 53 lines, `crypto/sha1` and `compress/zlib`: blob, two trees and a commit written as loose objects. Ids equal those from `git hash-object`, `mktree` and `commit-tree` (commit `f412e384…`); `cat-file` and a clone read them.
- b2, 48 lines: the same objects held only in go-git `memory.Storage` and served by `backend`. A stock clone received commit `f412e384…`. No repository on disk, no git binary.
- c, `git fast-import`, 10,000 commits of 3 files of 1 KiB: 4,800 commits/s on a 300-file tree; 1,750 commits/s on a 30,000-file tree (its first commit alone took 1.4 s). `fast-export` of the latter: 1.84 s.
- d, `git-remote-probe`, 68 lines: on `ls-remote` git sent `capabilities` and `list`; on `clone` it sent `import refs/heads/main` and built two commits from the helper's stream; on `push` it sent `export` carrying one commit.
- e, hand-written v2 server, 148 lines, standard library, objects in a map: clone worked, then `pull` with a `have` line worked.

## Recommended building blocks
1. Git ids as derived data: own canonical encoder plus `crypto/sha1`. Caveat: an imported commit reproduces its SHA only if its raw header is kept (inferred).
2. Fetch, first version: a derived bare repository per repo behind `git upload-pack --stateless-rpc`. It is the only route here with partial clone. Caveat: a second full copy that needs gc and redaction.
3. Fetch without a copy: go-git v6 `backend` over a custom `storage.Storer`. Caveat: beta, no filter, 8 times slower and memory-heavy in my test.
4. Own v2 upload-pack: only if 2 and 3 fail a measurement. Caveat: negotiation, reachability and deltas become your code.
5. Push: `git receive-pack` into a scratch repository, or go-git `ReceivePack` with `PreReceive`; then convert to changesets and land. Caveat: a land that rebases changes the SHA the client pushed (inferred).
6. Import with `fast-export` or `cat-file --batch`; bulk export with `fast-import`. Caveat: each needs a repository on disk.
7. Remote helper, packfile-uri, bundle-uri: later. Caveat: each needs an install or a setting on the client.

Not checked: SSH transport, SHA-256, Windows, concurrent clients, repositories above 11 MiB, tags and merges in probes b to e, go-git push hooks.
Risk: the probe servers have no authentication; 374 MB of scratch files remain in the probe directory.
