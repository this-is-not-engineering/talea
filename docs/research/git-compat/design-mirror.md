# Candidate design: mirror

One of three independent designs for the git compatibility layer. The shape both reviewers chose; `../git-compat.md` records what was kept and what was changed. `[P]` marks a probe the designer ran.

## 1. Thesis
The native store stays the only primary; a deterministic exporter keeps one ordinary bare git repository per native repository, and stock `git upload-pack` and `git receive-pack` serve it, so protocol, packs, deltas, shallow and partial clone are git's code. Writes enter through one door, git's `pre-receive` and `proc-receive` hooks, which turn pushed commits into changesets and call the same ref-move function as `land`; git itself never moves a mirror ref.

## 2. Shape
[P] = probe run today, Go 1.27.5, git 2.43.0.
- Processes: `tal serve` gains an exporter goroutine and one HTTP handler. A git client talks only to git's own `upload-pack` and `receive-pack`, run as children.
- Mirror: `<data>/git/<repo>.git`, rebuildable from native rows alone, never backed up. Each server replica keeps its own; deterministic derivation makes them agree.
- Endpoints: `GET /<org>/<repo>.git/info/refs?service=git-upload-pack|git-receive-pack`, `POST …/git-upload-pack`, `POST …/git-receive-pack`. The handler checks HTTP Basic (token as password, same scopes as MCP), then runs `git upload-pack|receive-pack --stateless-rpc <dir>` with `GIT_PROTOCOL` and `REMOTE_USER`. [P] 54 lines: protocol v2, shallow and partial clone and a 3 MiB push worked. `git http-backend` under `net/http/cgi` answered that push with HTTP 400 (chunked body, inferred), so it is not used.
- Export: a ref-row insert notifies the exporter. Under a per-repository lock it derives objects for changesets newly reachable from a ref, then runs `git unpack-objects`, `git update-ref --stdin` with old values, `git pack-objects --revs --thin | git index-pack --stdin --fix-thin`, `git prune-packed`. Drafts on no ref are never exported.
- Push: `receive-pack`, `pre-receive` (inside git's quarantine), objects migrate, `proc-receive`. Both hooks are `tal git-hook`, calling the server over a unix socket.
- Mirror config: `receive.procReceiveRefs=refs` ([P] git then moved no ref itself), `receive.fsckObjects=true`, `receive.fsck.badFilemode=error`, `receive.advertiseAtomic=false`, `uploadpack.allowFilter=true`.

## 3. Identity
- Native rows, written once with `InsertIfAbsent`: `git/cs/<repo>/<epoch>/<csid>` to SHA-1; `git/sha/<repo>/<epoch>/<sha1>` to kind and native id (epoch: section 8); `git/blob/<blobid>` to SHA-1, computed in the upload hash pass. Git trees exist only in the mirror.
- When: a git-born commit gets its rows at push or import, with the client's id; a native-born changeset at first export, when a ref first reaches it (asynchronous derived data).
- Derivation: commit bytes = `tree <T>\n`, one `parent <P>\n` per parent, then `Tail` (section 4). Only T and P are derived. T is the canonical git encoding of the native directory, recomputed along changed paths; unchanged entries come from the first parent's git tree.
- Stability: the tail is never reformatted. Before `update-ref` the exporter compares each derived id with the stored row and, on mismatch, stops that repository; it never publishes a second id.
- Ref-move events carry `git_sha` once the row exists. The handler waits up to 2 s for exporter catch-up before serving.

## 4. Fidelity
- Import: `git clone --mirror <source>` into the mirror directory, then the push converter over `git rev-list --reverse --topo-order --all`, using `git cat-file --batch` and `git diff-tree -r -z --raw <p1> <c>`.
- The changeset must keep: ordered `Parents`; `Changes` with byte paths and modes Regular, Executable, Symlink, Gitlink; and `Tail`, the raw commit bytes after the last `parent` line: the author line (name, email, time, zone as written), the committer line, every further header in original order with repeats and continuation lines (`encoding`, `gpgsig`, `gpgsig-sha256`, `mergetag`, unknown ones), the separator as written, and the message bytes untouched.
- [P] 10,012 commits, including a fake `gpgsig`, a repeated header, no blank line and a bad timezone: every id reproduced.
- Annotated tag: native object `Tag{Target, Tail}`.
- Non-canonical trees (zero-padded modes, 100664, 100744): import compares each source tree with the derivation and, on mismatch, stores the raw bytes in `gitraw/<repo>/<sha1>` with a row `gitfix/<repo>/<csid>/<path>` for the exporter. Two commits differing only in tree encoding become one changeset; the second id is an alias row.
- On push git's fsck refuses such objects ([P] zeroPaddedFilemode, badFilemode, duplicateEntries, treeNotSorted, hasDotgit, badTimezone). Catch-all: `pre-receive` re-derives each pushed commit id and refuses on mismatch.

## 5. Consequences for the permanent changeset format
Must decide before the encoding is frozen:
- Replace `Author`, `AuthorTime`, `Committer`, `Message` and `Extra` with one hashed field `Tail []byte`; typed values become parsed views.
- Committer rule: the committer becomes a claim inside the id. The native API still writes the committer line from the token; a pushed commit keeps its own. The verified identity moves outside the hash: row `origin/<csid>` (principal, door, receive time) and `actor` on the ref row. Audits and rules read those, never the tail.
- Both ident lines need a time. The caller passes `time` (skew-bounded) to keep retry-stable ids; otherwise the server clock is used and a retry can mint a second draft.
- The git SHA is not in the hashed bytes; redaction must be able to change it.
- Reserve mode `Gitlink`: blob content is the commit id, exempt from fetch.
- `Changes` may be empty (empty commits); several roots are allowed.
- Every native object must export fsck-clean: no `.git` path component, ident shape `Name <email>`.
- Ref rows: target is a changeset or a tag, zero means deleted, a `force` flag, full git names (`refs/heads/main`, alias `main`).

Can be added later: the `Tag` kind, `gitraw` and `gitfix`, the epoch, a mapping key per object format (SHA-256), LFS.

## 6. Reads
- Clone and fetch are stock `upload-pack` v2 with shallow, `filter` and wants by id. `HEAD` is set by `git symbolic-ref`.
- Native sparse and lazy checkout appears as `git clone --filter=blob:none --sparse` plus `git sparse-checkout set <dirs>`; missing blobs are fetched by id.
- Large monorepo: `git repack --geometric=2 -d --write-midx --write-bitmap-index` and `git commit-graph write --reachable` on a timer; `bundle-uri` later.
- [P] a 12 MiB source (110,199 objects) exported without deltas took 152 MiB; `git gc` only reached 82 MiB. With git building thin packs as in section 2, then one geometric repack: 16 MiB, at 105 to 238 commits a second.

## 7. Writes
- `git push origin <branch|tag>` is a compare-and-swap ref move that keeps the pushed ids and never rebases. Protected refs take fast-forwards only. [P] a stale push fails in the client (`! [rejected] (fetch first)`); a lost race returns `ng <ref> stale`.
- Borrowed from Gerrit, through git's own `proc-receive`: `git push origin HEAD:refs/for/main` is `land(source, main)`. The server may rebase, so ids change. The hook answers `ok refs/for/main` and `remote: landed as <sha> on main; run: git pull --rebase`. [P] the client printed `* [new reference] HEAD -> refs/for/main`, and `git pull --rebase` dropped the local commit ("patch contents already upstream"). `option new-oid` made git 2.43 print an error, so it is not sent. A rebased changeset keeps the tail except the committer line, `gpgsig*` and `mergetag`.
- Refs: every git branch or tag is a native ref row; a token lists the patterns it may move. Forge-owned namespaces (`refs/pull/*`) are written natively and refused on push.
- Force-push and delete: a row with `force`, on unprotected refs, if the token allows.
- Meeting point: push and `land` call one `refMove` under the per-ref mutex. The loser sees `conflict` (agent) or non-fast-forward (human). The hook waits for export before replying, so the next fetch shows both.

## 8. Security
- Identity: the pusher is the token principal, recorded in `origin/<csid>` and on the ref row. Author and committer are claims; the forge's admission callback can require the committer email to be the pusher's. Signatures survive plain pushes.
- Path write rules run in `refMove` over the converted changesets, as for agents.
- Read: git read is whole-repository read. A repository with path read rules has no mirror; clone gets 403.
- Wants by id: [P] stock v2 served an unreachable commit left by a refused push. So admission and the round-trip check run in `pre-receive`, where a refusal discards the quarantine ([P]). Later refusals leave objects, also present as native drafts, until `git gc --prune`.
- Redaction: native tombstone, a placeholder blob, epoch + 1, rebuild into a new directory, `rename`, delete the old one. `GET /<org>/<repo>.git/tal/sha-map/<epoch>` lists old and new ids. Descendant ids change, signatures die, old clones keep the secret.

## 9. Unsupported on purpose
- Rebase inside a plain push. `--atomic`, `--signed`: "fatal: the receiving end does not support --atomic push" [P].
- Non-canonical objects: `remote: error: object <id>: zeroPaddedFilemode…` [P].
- Other ref namespaces: `! [remote rejected] … (namespace is not writable over git)` [P].
- Merges on `refs/for/*`, tags of trees or blobs, submodules until Gitlink ships: `ng <ref> <reason>`.
- LFS batch API: 404; pointers travel as ordinary blobs.
- SHA-256 repositories, user server hooks, per-directory read.

## 10. Go building blocks
- Protocol, packs, deltas, shallow, filter, bitmaps: the git binary. Not go-git: no filter, 8 times slower in the research.
- HTTP front and mirror reads: `net/http`, `os/exec`, `compress/gzip`, a long-lived `git cat-file --batch`.
- Object bytes and ids: own encoder, `crypto/sha1`, `compress/zlib`; a pack writer without deltas is about 25 lines [P].
- Hooks: `tal git-hook`, pkt-line by hand; the probe hook is 111 lines.
- SSH: OpenSSH with `AuthorizedKeysCommand`. No new module dependency.

## 11. Milestones
Line counts are estimates; total about 2,950.
- G0, inside design step 1: the section 5 decisions, blob SHA-1 at upload. 200.
- G1, after step 2: exporter and read-only serving. Demo: an agent lands over MCP; `git clone`, `git pull`, `--depth 1`, `git fsck --strict`. 700.
- G2, is step 4: import and `tal git-export --rebuild --verify`. Demo: `git ls-remote` equals the source after a rebuild from native rows. 600.
- G3: push door. Demo: push from an editor, an agent lands on top, `git pull`; a protected path is refused. 500.
- G4: `refs/for/*`. Demo: two clones push at once, both land. 150.
- G5, with step 5: maintenance, catch-up gate, replica mirrors. Demo: partial clone of a 1M-object repository. 250.
- G6: events with `git_sha`, admission callback, SSH, `?go-get=1`. 300.
- G7, with step 6: redaction rebuild and id map. 250.

## 12. Testing
- Round trip: scripted random repositories (octopus merges, roots, mode flips, file-directory swaps, non-UTF-8 paths, odd headers, tags), import, rebuild from native rows into an empty directory; `git for-each-ref` and `git rev-list --objects --all | sort` must equal the source; `git fsck --strict` passes.
- Golden vectors from changeset bytes to commit id, checked with `git hash-object`. Real repositories (git, linux): every id reproduced or listed with a `gitfix` row.
- Differential: one client script against a plain bare repository and the system; compare exit codes and refs.
- Faults: `kill -9` between the native ref move and `update-ref`; pushers and landers racing on one ref; two exporters must agree.

## 13. Top five risks
1. `Tail` puts git's commit syntax inside the permanent native id: no derivation drift, but irreversible.
2. Lag: the mirror trails the native ref; when an export is slow or stuck, git readers see stale refs.
3. A second full copy with its own maintenance; a rebuild is O(history), over an hour per 1M commits at the probed rate.
4. The door has two steps and no multi-ref atomicity; refused pushes leave objects fetchable by id until gc.
5. Redaction changes every descendant id; a plain push to a busy trunk loses races, so people must learn `refs/for`.

Not checked: tree derivation from real changesets (the probes copied git objects), SSH, concurrent pushes, repositories above 12 MiB, clients other than git 2.43.
