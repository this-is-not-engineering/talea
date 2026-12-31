# Import: bringing a git repository in

`tal import <url>` copies branches, tags and their whole history from another git server, and every commit keeps its git id. The main decision: git itself fetches into a separate staging repository, we check and convert there, and the refs move only at the very end. The conversion of git commits to changesets is one function, `Convert`, which a push and a follow use as well.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| An import is a job. It runs again from the start after a crash, and each step is cheap when its work is done. | Rows are found by git id, so there is no second record of how far it came. A run killed at two different places ended with the same rows as an unbroken one `[P]`. | A table of finished batches. It could disagree with the rows. |
| `git fetch` does the transfer. | It knows every server, both protocols and all details of packs. | A fetch client in Go. |
| Staging is a repository of its own. It borrows objects from the git copy. | A bad or half transfer never touches the copy. A repeated import still loads only what is new. | A fetch straight into the copy. |
| An explicit `git index-pack --verify --strict=…` checks every pack. | The checks of `git fetch` do not run for a bundle: a tree with `.git` came through `[P]`. | `fetch.fsckObjects` alone. |
| One bad object stops the whole import. No ref moves. | Half a history is worse than none, and its ids could not be complete. | Import the good branches. |
| Git reaches the network only through a proxy inside `tal serve`. | Git resolves a name itself. A check of the URL before the start proves nothing about the address that git uses. | A check of the URL. A firewall rule that each operator must write. |
| Only branches and tags. | Pull request refs and notes belong to the old host's product, and they can bring more history than the branches. | A list of ref patterns as input. |
| A repeated import moves a ref only if nobody here has moved it. It deletes none. | It never drops work made here. | A `force` field. For an exact mirror there is `follow_start` ([events.md](events.md)). |

## Operations

Each is a `/v1` call and part of `tal import`. None is an MCP tool: an agent that needs another repository asks a person.

| Operation | Input | Output | Right | Errors | Step |
|---|---|---|---|---|---|
| `import_start` | `repo`, `url`, `credential?` = `{"user","password"}` | the row, as in `import_get` | `import` | `not_found`, `denied`, `invalid`, `conflict`, `rate_limited`, `unavailable` | 3 |
| `PUT /v1/repos/<owner>/<name>/import` | a bundle file as the body, with `Content-Length` | the same | `import` | the same, and `too_large` | 3 |
| `import_get` | `repo` | `url`, `state`, `progress`, `report`, `started_at`, `finished_at` | `import` | `not_found`, `denied` | 3 |
| `import_stop` | `repo` | the row | `import` | `not_found`, `denied` | 3 |

- The repository must exist and have the mode `normal`. Mode `following` or `archived` gives `denied` with `details.reason`, mode `removing` gives `unavailable`.
- If an import of the same address waits or runs, `import_start` returns it. If the address differs, the answer is `conflict`.
- `url` is `https://host[:port]/path`. A user, password, query or fragment inside it is `invalid`. So is every other scheme and a path on the server's disk.
- `import_start` opens no connection. The home of the repository runs the job ([servers.md](servers.md)), and the caller asks `import_get`.

**On the command line:**

```
tal import https://old.example/team/app.git team/app      the server fetches
tal import ./app team/app                                  a directory or a bundle file, sent from here
tal import --follow https://old.example/team/app.git team/app
```

1. `tal` calls `repo_create` if the repository does not exist.
2. For a URL it asks the person's own git for the credential, with `git credential fill`, and sends it in the call. It never takes a password as an argument.
3. For a directory it runs `git bundle create` with `--branches --tags`, first sends the LFS objects of `.git/lfs/objects` (from step 5 on, [large-files.md](large-files.md)), and then the bundle. The body may go to any server, which passes it on to the home as bytes, like a push.
4. It shows the progress once a second and prints the report. Ctrl-C ends only the display. `tal import --stop` ends the import.

`--follow` calls `follow_start` in place of `import_start`.

**Many repositories** need no operation: a shell loop starts one import for each. They wait in the job table. One server runs two at once, each with half of the processors.

## Data

```sql
-- [import.md, step 3] the last import of a repository; a follow writes its last report here too
CREATE TABLE imports (
  repo_id      BYTEA  NOT NULL PRIMARY KEY REFERENCES repos (repo_id),
  url          TEXT   NOT NULL,          -- https only, no user or password inside; '' for an uploaded bundle
  credential   BYTEA,                    -- encrypted {"user","password"}; NULL: none, or the import has ended
  principal_id BYTEA  NOT NULL,          -- who started it; the author of the moves it makes
  token_id     BYTEA,
  state        TEXT   NOT NULL,          -- 'waiting', 'running', 'done', 'failed', 'stopped'
  progress     TEXT,                     -- JSON {"phase","done","total"}; NULL when it has ended
  report       TEXT,                     -- JSON, NULL until it has ended
  started_at   BIGINT NOT NULL,
  finished_at  BIGINT                    -- NULL: it waits or runs
) /*sqlite STRICT */;
```

`import_start` writes this row and the job `import/<repo hex>` in one transaction. A new import replaces the row of the last one.

**The credential** is encrypted like that of a follow, with the same key file and with `repo_id` and `url` as additional data ([events.md](events.md)). It is stored because the job must go on after a crash, perhaps on another server. The transaction that ends the import sets it to NULL. No call returns it. Git gets it in its environment as `http.<url>.extraHeader`, so it is in no process list.

**Whose rights.** The job acts with the account and the scope of the token that started it. It checks the right `import` at the start of each run and again before refs move. A revoked token or a disabled account ends it. An expired token does not, because an import can outlive a short token. These calls take only `tal_…` tokens, so the row names one. In a row that a follow wrote, `token_id` is NULL.

## One run

The staging repository is `git/<repo>/<epoch>/import.git`, beside the git copy `r.git`, so both are on one file system. An uploaded bundle lies there as `import.bundle`.

1. **Read the row.** End if the state is not `waiting` or `running`. Check mode and right. Set `running`.
2. **Ask the source:** `git ls-remote --symref <url>`. The list may have at most 64 MiB. Leave out all refs but `refs/heads/*` and `refs/tags/*`, and count the others by their first two parts. No branch and no tag: the import fails with `empty`. An id with 64 digits: `sha256`. If a redirect (301 or 302) comes back and the address does not end in `.git`, try once with `.git` on the same host, and use the address that worked for this run. The row keeps the old one, because the credential is bound to it. Then bring the git copy up to date with `syncCopy`. If the refs of this repository already reach every id in the list, skip steps 3 to 5 and 7; the list then stands for the refs in staging. An id that is only a draft here does not count: the git copy may lack its objects.
3. **Fetch.** Make the staging repository if it is not there: `git init --bare --template=`, with the line `../../r.git/objects` in `objects/info/alternates`. The path is relative, because a restart renames the directory `<epoch>` ([servers.md](servers.md)); staging still worked after such a rename, also for a fork with a base `[P]`. If a crash left it, keep it, and delete only lock files and `tmp_*`. Then:

   ```
   git -c fetch.unpackLimit=1 fetch --prune --no-tags --no-write-fetch-head --no-auto-gc \
     --no-recurse-submodules <url> '+refs/heads/*:refs/heads/*' '+refs/tags/*:refs/tags/*'
   ```

   Compare the refs in staging with the source. **Git can end with 0 and bring nothing:** a shallow source does that `[P]`. If refs are missing, ask the source once more. If they are still there, the import fails with `shallow`. From here on the refs in staging count, not the list of step 2.

   Git does not load an object that it can borrow. So a source can have a branch that lies in the base of the pool and is not readable here, and then nothing comes `[P]`. If a ref in staging has a value that is not readable here and did not come in this transfer, run the fetch once more with `--refetch`. The source then sends everything `[P]`, and the origin rule below can decide.
4. **Check** every pack in staging, see "The check". Staging must have no loose object.
5. **Convert** the commits that no ref of this repository reaches, then the tags. See "Conversion". Leave out refs that cannot exist here, and list them.
6. **LFS objects** (step 5 of the plan): [large-files.md](large-files.md) has the algorithm. Before that, the report only counts the pointers.
7. **Give the packs to the git copy.** Take the maintenance lock of the repository ([servers.md](servers.md)) and hold it until `syncCopy` in step 10 has ended, or until the run ends earlier. Set the time of the staging packs to now. Both are needed because no ref reaches the new objects yet: a link keeps the time of its file, and the weekly repack deletes such objects when their pack is older than one day `[P]`. Then make hard links of the staging packs in `objects/pack`: `.pack`, then `.rev`, then `.idx`, and sync the directory. Git sees a pack when its `.idx` is there. Links and not renames, so a run that is repeated from here still finds its packs in staging.
8. **Move the refs** with `moveRefs` and `via = 'import'`, at most 1,000 in one transaction. It also gets the set of ids from step 5, because the tip of an old branch is often an inner commit of another branch and so not readable by its id yet. See "Which refs move".
9. **Default branch.** Only if the repository had no branch before: take the source's, if it came. Else keep ours if it exists, else `master`, else the first branch by name. The protecting rule moves with it, as after a first push ([events.md](events.md)).
10. **Finish.** `syncCopy`. In one transaction write the report, set `state = 'done'`, `credential = NULL`, and delete the job. Then delete staging and bundle, run `ANALYZE`, and add the jobs `repack` (it makes the bitmap) and `snapshot` ([servers.md](servers.md)).

**Several servers.** Only the home runs the job. Every transaction checks the epoch, the mode, and that `jobs.lease_until` is still the value that this worker wrote last ([storage.md](storage.md), "Jobs"), so a worker that lost its lease can write nothing. If the home moves, the new one has no staging and fetches again. The rows are there already. An uploaded bundle is lost with its home: the import then fails and asks for the file again.

**Stop.** `import_stop` sets `stopped` and `credential = NULL`. The job sees it at the next batch, or within two seconds while git runs, and kills the process group of git. Converted rows stay as drafts and expire after 14 days. A new import within that time loads the packs again and finds the rows. An import that has stopped or failed for good also deletes staging and bundle.

**Limits.**

| What | Limit | Over it |
|---|---|---|
| Bytes from the source | `upload_bytes_per_day` of the account ([access.md](access.md)), counted by the proxy or the upload | `failed`, `limit` |
| `git ls-remote` | 60 s | try again later |
| One other git program | 6 hours, also in the first run of a follow | try again later |
| Silence | `http.lowSpeedLimit=1000`, `http.lowSpeedTime=600`, as for a follow | try again later |
| Memory of git | `RLIMIT_DATA`: a quarter of the machine for each run, because two can run at once | `failed`, `memory` |
| Free disk | At least 10 % must stay free; asked every two seconds during the fetch and at each batch | `failed`, `disk` |

**Memory.** Git needs up to 0.7 KB for each object while it checks a pack: 427,041 objects passed with 300 MB and failed with 200 MB `[P]`. Ten million objects therefore need up to 7 GB, so a machine with 32 GB (calculation).

**Other settings of git** are those of [servers.md](servers.md), and for the network: `http.proxy`, `http.proxyAuthMethod=basic` and the credential through `GIT_CONFIG_COUNT`, `http.followRedirects=false`, `GIT_TERMINAL_PROMPT=0`, `GIT_ALLOW_PROTOCOL=https`, or `file` for an uploaded bundle.

## The check

For each pack in staging:

```
git --git-dir=<staging> index-pack --verify --strict=badDate=warn,badTimezone=warn,… <pack>
```

- The list of messages that are lowered to a warning is the one in [format.md](format.md), "What an import may relax". Everything else ends the import with `bad_object`, git's message and the object id.
- **At its start the server asks git which message ids it knows,** with `git index-pack --strict=<id>=warn --stdin </dev/null`, and leaves out those answered with `Unhandled message id`. For this option an unknown id is fatal. Git 2.43 does not know `badGpgsig` and `badHeaderContinuation` `[P]`. It then does not complain about these faults either.
- The program must run inside a repository. Without `--git-dir`, git 2.43 crashed on one of four public histories; with it, it passed `[P]`.
- Git can print one warning twice. The report counts each pair of message and object once.
- The check also reads `.gitmodules`, even if the file itself is only in the borrowed objects `[P]`.

**What git does not check: where an object comes from.** Staging borrows from the git copy, and the copy of a fork borrows from the base of its pool. So a source can name a commit that only a private fork has, and git accepts it `[P]`. `Convert` therefore has its own rule, the **origin rule**:

> Every object that a new commit or tag names, and every value of a ref, came in this transfer, or it is readable in **this** repository. Otherwise: `invalid`, `missing object <id>`, the same text as for an object that exists nowhere.

**What came in this transfer** is a sorted list of ids, 20 bytes for each. It is not simply the list of the pack. A source may send a difference against an object that it does not send. Git then takes that object from the borrowed store and adds it at the end of the pack. So only the first N objects by offset (`git show-index`) count, and N is the number that the sender wrote into the pack header:

- **Fetch:** git passes it on as `--pack_header=2,N` to `index-pack`. The server reads it from the file of `GIT_TRACE2_EVENT` `[P]` and stores it beside the pack. A pack without the number, left by a crash, is fetched again. A server that only offers plain files ("dumb" HTTP) never gives the number, so it is refused with `not_git`.
- **Bundle:** the server reads the header itself, at the byte after the empty line.
- **Push:** [git-side.md](git-side.md).

**Readable** is `Reachable` of [git-side.md](git-side.md). Of the entries of a tree, only those that differ from the first parent are asked, because the parent has passed the same test. The rule also covers a commit that the pool has already; then its rows are read and not git.

## Conversion

`Convert(ctx, repo, source, brought, tips) (ids, report, error)` in `internal/gitcopy`. `source` is a git directory: the quarantine of a push, or staging. `brought` is the list of the origin rule. `ids` are all commits and tags that it stored or found, for `moveRefs`.

1. `git rev-list --topo-order --reverse --stdin` lists the commits that `tips` reach and the refs of this repository do not. Parents come before children.
2. Take the next 1,000 commits. End the batch earlier at 20,000 changed paths. One commit with more is a batch of its own.
3. Look up their git ids: in `retired_git_ids` (`RefuseRemoved` of [removal.md](removal.md), an error), and in `changesets`. Commits that are there are done, after the origin rule.
4. Read the other commits. Read their trees from the root down, but only trees that the cache lacks. Compare each root with that of the first parent and skip entries with equal ids. The result is the list of changed paths and of new trees.
5. Read each new file content, compute SHA-1 and SHA-256, compress and write it (the content function of [storage.md](storage.md)). Contents above 8 MiB go through as a stream. Find LFS pointers. At the end call `syncfs` once for the batch.
6. Compute the tree nodes, children first, one level after the other.
7. Compute the native ids in order, because each needs those of its parents. Derive the git commit from the record and compare its id with the received one ([format.md](format.md), "Creating a changeset"). A difference ends the import with `invalid`.
8. Insert all rows of the batch in **one transaction**: `contents`, `lfs_pointers`, `git_trees`, `trees`, `changesets`, their parents, files and trees, and the drafts that [storage.md](storage.md) asks for: in an import one for each new changeset without a child in the batch, with `principal_id` NULL. Fault point `import.batch`.
9. After the last batch, tags: from the inner tag outwards, in transactions of 1,000. A tag that leads to a tree or a file is listed and left out.

**On several cores.** Steps 4 to 6 split the batch between the workers, each with its own `git cat-file --batch`. Neighbouring commits go to the same worker, because their trees are alike. Step 7 has one goroutine and takes 1 % of the time. Step 8 has one goroutine too, and runs while the next batch is computed. One batch may wait. A push uses the same code with one worker and batches of 500.

**Two traps, both found in the probe:**

- The cache of trees is bounded, so an old tree can be read again. Before a tree gets a row, ask the database for its id and use the `base_depth` that it finds there. **Ask also the batches that are not committed yet.** The first probe did not, and one of its runs stored a wrong depth.
- If a transaction meets a row of somebody else, such as a push of the same commit to a fork, it rolls back, looks up again, and runs once more.

**Chains** follow the rule in [storage.md](storage.md). A line of history becomes one chain, so `advance` has little to do: for the 1,031 refs of git's repository it wrote 13,626 rows of `reached` in 2.1 s on SQLite and 7.0 s on PostgreSQL `[P]`.

**On SQLite an import slows other writers.** A batch holds the only write lock for half a second `[P]`. Reads go on.

## Which refs move

| Ref in the source | What happens |
|---|---|
| Branch or tag with a name that breaks "Ref names" in [format.md](format.md) | listed in `skipped`, reason `name` |
| Tag on a tree or file | `skipped`, `target` |
| Branch whose value is a tag object | `skipped`, `target` |
| Every other name: `refs/pull/*`, `refs/merge-requests/*`, `refs/changes/*`, `refs/notes/*`, `refs/replace/*` | not fetched, counted in `other_refs` |
| Not here yet | created |
| Here with the same value | nothing |
| Here with another value, and its newest move is `via` `import`, `follow` or `fork` | moved, also backwards |
| Here with another value, and somebody here moved it, or deleted it | `kept`, with both ids |
| Deleted in the source | nothing |

`refs/replace/*` stays out also because it would change what git shows for a commit. The refs with the reasons `name` and `target` are exactly those that a follow leaves out of its comparisons ([events.md](events.md)).

**Rules of the branch.** As long as every row in `ref_moves` of this repository has `via` `import`, `follow` or `fork`, nobody works here yet, and the import needs only the right `import`. From the first move of another kind on, each move passes all rules of [access.md](access.md) with the rights of the person who started the import. A refused ref stands in `refused` with the reason. The others move.

## The report

```json
{
  "result": "done",
  "source": {"default_branch": "refs/heads/main", "refs": 1031, "bytes": 335900000},
  "refs": {"created": 1030, "moved": 0, "unchanged": 0},
  "kept":    [{"ref": "refs/heads/dev", "here": "<git id>", "source": "<git id>"}],
  "refused": [{"ref": "refs/heads/main", "reason": "denied: a rule protects this branch"}],
  "skipped": [{"ref": "refs/tags/junio-gpg-pub", "git_id": "<git id>", "reason": "target"}],
  "other_refs": {"refs/pull": 1873, "refs/notes": 1},
  "new": {"commits": 86839, "tags": 1020, "contents": 168175, "content_bytes": 5770000000},
  "warnings": [{"message": "badTimezone", "count": 1, "objects": ["<git id>"]}],
  "lfs": {"pointers": 0, "fetched": 0, "missing": []},
  "seconds": {"fetch": 32, "check": 35, "convert": 109, "refs": 3}
}
```

- Each list has at most 1,000 entries, and `objects` at most 20. A field `<list>_total` gives the full number if a list is cut. A source with more than 1,000 skipped refs fails with `too_many_skipped`, as a follow does.
- If there are warnings, `tal` says what they mean: a client with `fetch.fsckObjects=true` cannot clone this repository, and nobody can push this history to a server with strict checks.
- If `result` is `failed`, there is `problem`: `{"reason", "text", "object?"}`. The reasons:

| Reason | Again by itself? |
|---|---|
| `unreachable` (no answer, 5xx, cut, too slow) | yes, five times: after 2, 4, 8, 16 and 32 minutes |
| `credential` (401, 403, and 404, because hosts hide private repositories so) | no |
| `address` (the proxy refused it), `redirect`, `not_git`, `empty`, `shallow`, `sha256` | no |
| `bad_object`, `missing_object`, `too_large`, `too_many_skipped`, `removed` (a commit that a removal retired) | no |
| `limit`, `memory`, `disk`, `denied`, `bundle_lost` | no |

The text of git goes into the report only after the credential and control characters are taken out, at most 4 KiB.

## The outgoing proxy

Everything that this server opens to an address that a caller chose goes through one function, `Outgoing.Dial`: imports, follows, the mirror push, and LFS.

**For git** there is a small proxy in `tal serve`:

1. Before each git program, listen on `127.0.0.1` with a free port, and make a random password. Git gets both in `http.proxy`, through the environment. Close it when git ends.
2. Accept only `CONNECT host:port` with this password. Everything else is 405 or 407. So other programs on the machine cannot use the proxy.
3. Call `Outgoing.Dial(host, port)`. If it refuses, answer 403.
4. Copy bytes in both directions, count them, and cut the connection when the limit of the account is reached.

TLS runs between git and the source. The proxy sees no content and no credential.

**`Outgoing.Dial`:**

1. If `host:port` is in `outgoing_hosts` of the configuration, connect. The operator names a forge in the internal network there, for example `["git.internal:8443"]`. The default is an empty list.
2. Otherwise the port must be 443.
3. Resolve and connect with `net.Dialer`. Its `Control` function runs for each address **after** the name is resolved and before the connection starts, and refuses if the address is not public. There is no second lookup, so a name that changes its answer gains nothing.

**Public** means, after an IPv4 address inside IPv6 (`::ffff:…`) is unpacked: not in `0/8`, `10/8`, `100.64/10`, `127/8`, `168.63.129.16`, `169.254/16`, `172.16/12`, `192.0.0/24`, `192.0.2/24`, `192.88.99/24`, `192.168/16`, `198.18/15`, `198.51.100/24`, `203.0.113/24`, `224/4`, `240/4`; for IPv6 inside `2000::/3`, and not in `2001::/23`, `2001:db8::/32`, `2002::/16`, `3fff::/20`; and without a zone. The metadata addresses of the clouds are among the refused; `168.63.129.16` is an internal service of Azure with a public number.

The LFS client is Go code in the same process. It uses `Outgoing.Dial` directly as the `DialContext` of its transport, so each redirect passes the same test.

## Forks and follows

**Forks of one project** share a pool only if they are made here as forks. So import the main repository first. Then for each fork: `repo_fork` (step 5), and `tal import <url of the fork> <new repository>`. The pool has the common commits, so only new ones are fetched and stored. The refs came `via` `fork`, so the import may move them. Two repositories that were imported on their own stay in two pools. Pools never merge.

**A follow** runs steps 2 to 7 of "One run" with its own rules for the refs: it also deletes, and it moves every ref ([events.md](events.md)). It writes `progress` and `report` into `imports`, with `url = ''` and no credential, when a run brought something new. A repository is either followed or imported, never both at once, because `import_start` needs the mode `normal`. To end a follow and keep the repository, call `follow_stop`. To make this server the main one, call `follow_switch`.

**A push** calls `Convert` on its quarantine. It does not use the relaxed list, and it refuses where an import skips ([git-side.md](git-side.md)).

## What is not imported

- Issues, pull requests, reviews, releases, wikis, permissions, hooks and CI settings. They are not in git. A product reads them through the old host's API and writes them into its own database. Git ids stay the same, so links to commits still work.
- Commits that no branch or tag reaches, for example the commits of a pull request that was squashed.
- Reflogs, stashes, notes.
- The repositories of submodules. The entries are kept. Each is an import of its own.

## How fast

Measured with git's own repository: 86,839 commits, 22,022 merges, 427,041 objects, 1,031 refs `[P]`. Four cores that other work used too, so these are poor times.

| Step | Time | Processor time | Largest memory |
|---|---|---|---|
| Fetch, from the same disk | 32 s | 43 s | |
| Check | 35 s | 55 s | 606 MB |
| Convert, SQLite, 4 workers | 109 s, 796 commits/s | 233 s | 1,026 MB |
| Convert, PostgreSQL, 4 workers | 102 s, 850 commits/s | 215 s without the database | 906 MB |
| Convert, SQLite, 1 worker | 173 s, 502 commits/s | 233 s | 992 MB |
| Refs, SQLite and PostgreSQL | 2.3 s, 7.7 s | | |

- Contents take more than half of the conversion, trees almost a third. The writer worked 51 s beside it, and the workers waited 2 s for it.
- The result has 998,943 rows, 518 MB in SQLite and 602 MB in PostgreSQL, and 1.5 GB of contents from 5.5 GB raw. The pack has 336 MB.
- The first 10,000 commits took 5 s, later ones 11 s and more. The tree of a project grows, and with it the work for each commit.

**One million commits, a calculation and not a measurement.** With the same cost for each commit as above:

| | |
|---|---|
| Time, this machine | about 35 minutes: 6 fetch, 7 check, 21 convert, 1 refs. The network comes on top. |
| Processor time | about 65 minutes |
| Rows, database, contents | 11.5 million, 6 to 7 GB, 18 GB |
| Memory | 1.3 GB in `tal serve`, 3 to 4 GB in `git index-pack` |

A project with larger directories or more files in each commit costs more. The indexes will no longer fit into memory, so the inserts get slower on a slow disk. Plan with two hours. The limit of 8 hours in [quality.md](quality.md) leaves room. The memory of `tal serve` grows because `Convert` keeps two maps: git id to changeset for the commits, and git id to content. If that is too much, look both up in the database.

## When things fail

| Event | Result |
|---|---|
| The server dies during the fetch | The job starts again after its lease ends. Git starts the transfer from the beginning: it cannot continue half a pack. If it always breaks, use `git clone --mirror` elsewhere and `tal import <directory>`. |
| It dies between the first fetch and `--refetch`, and the source moves the branch before the next run | The import can fail for good with `missing_object`. Staging is then deleted, so a new import works. |
| It dies during the conversion | The commits of finished batches are found. At most one batch is done twice. |
| It dies between the conversion and the refs (`import.before_refs`) | The rows are there as drafts, and the packs in staging. The next run loads nothing, checks the packs again and moves the refs. |
| It dies between two transactions of refs | Some refs are here, others not. The next run moves the rest. |
| The source changes during the import | The refs in staging are one consistent state. The next import brings the rest. |
| Somebody pushes here during the import | `moveRefs` compares the old value. That ref goes to `kept`. |
| The key file `credential_key` is lost | `failed` with `credential`. Start again. |
| Nobody imports again after a failure | The drafts expire after 14 days and the collector removes the rows. |
| A removal starts | The mode is `removing`. The next batch is refused and the job tries again later. Retired commits are then refused with `removed`. |

## Security

- **Requests into the internal network.** The proxy is the only way out for git: other protocols and redirects are off. Both the proxy and the LFS client check the address that they really connect to.
- **Reading a private fork.** The origin rule. The caller learns only "missing object". A hostile source can also see that git does not ask for an id. So it learns that the pool has an object whose id it knew already, and never a byte.
- **A hostile pack.** 16 KB can make git take 2 GB of memory. `RLIMIT_DATA`, the disk check, the limit on bytes and the time limit hold it. Git runs as its own process group with an empty environment and no hooks.
- **The credential** is encrypted at rest, deleted at the end, sent to one host only, and taken out of messages.
- **Protected branches.** After the first work here an import has no more power than its caller.
- **A false history.** Names and dates in commits are claims of the source. An import writes no `origins`, so the API shows no verified author for them.

## Left out

| What | Why | Comes back when |
|---|---|---|
| Notes and other refs, also by name | They need a place in refs, rights and events | a team shows that it uses notes |
| An SSH or plain `git://` source | A second way through the proxy, and host keys | an old host has only SSH. Until then: import from a directory. |
| A proxy of the company in front of ours | Then that proxy resolves names, and our check sees only its address | an operator has no direct way out. Until then: import from a directory. |
| Import of issues and reviews | A product, not a store | never here |

## Tests that prove it

1. **Same ids.** Import the repositories of `tools/repos.txt`. All refs and all commit, tree and tag ids equal the source. Delete the copy, build it from the rows, compare again.
2. **Same rows.** Import with 1 and with 4 workers, with batches of 200, 700 and 1,000, into pools with one salt key. The tables without `chain_id`, times and file names are equal.
3. **Kill.** `SIGKILL` at `import.batch`, at `import.before_refs`, and at ten random moments. The next run ends with the rows of test 2. `tal verify` is silent. Then `import_stop` after step 5, a new import, and a clone: it is complete.
4. **Again.** A second import adds no row and starts no fetch. Then one commit in the source: only its objects travel.
5. **Bad objects.** A tree with `.git`, a bad `.gitmodules`, and a tree with two equal names. Each comes over HTTP and in a bundle. All six are refused, and no ref exists. Each message of the relaxed list passes and is in the report.
6. **Origin rule.** A private fork has commit X. A bundle and a hostile server name X as a parent, its tree, one of its files, and X as the value of a branch, and send a difference against that file. All are refused with the same text as an unknown id. Then a source sends a branch that lies in the base and is not readable here: the import works, with one `--refetch`.
7. **Refs.** `refs/heads/HEAD`, `refs/heads/-x`, a name of 40 hex digits, a tag on a file, `refs/pull/1/head`, a note, a replace ref. The report names each as above.
8. **Rules.** Import twice into a new repository, with a rewind of `main` in between: it moves. Land once on `main`. Rewind `main` in the source: `kept`. Rewind another protected branch: `refused`. Delete a branch here: the next import keeps it deleted.
9. **Proxy.** Table test of addresses. Then real git against a local HTTPS server: refused without `outgoing_hosts`, works with it. `localhost`, `2130706433`, `0x7f.1`, `[::ffff:127.0.0.1]`, `169.254.169.254` and a name that resolves to a private address are refused. A wrong password gets 407. A silent server ends by the speed limit. `ps` and `/proc/*/cmdline` never show password or credential.
10. **Odd sources.** Shallow, SHA-256, empty, a redirect to `.git` with a credential and a crash after step 2, a redirect to another host, a server with plain files, a server that breaks in the middle of the pack.
11. **Two at once** into forks of one pool with the same source: both end, each commit has one row.
12. **Large.** `torvalds/linux` once at the end of step 3: time and memory go into the table of [quality.md](quality.md).

## Checked and not checked

Run on 2026-12-27 with git 2.43.0, Go 1.27.5, PostgreSQL 16 and modernc.org/sqlite 1.64.0, on Linux with 4 cores shared with other work. The probe is throwaway code with the tables of `schema.sql`.

| Claim | How |
|---|---|
| Conversion is right | Git's repository, requests, resque, grit, and a repository with odd objects. Go recomputed each commit and tag id. Separate Python code recomputed from the rows every tree and commit of all five, and the list of changes for all commits of the small ones and for 1,500 of git's. The odd repository gave exactly the 19 changesets, 11 trees and 3 tags of `format-vectors.json`. |
| Resume | `requests`: an exit after 7 batches, and a `SIGKILL` after 1.5 s, then a second run with other batch sizes. Eight tables equal those of an unbroken run. |
| Speed | The table above. The fetch was from a local path. |
| Checks of `git fetch` are not enough | Plain files over HTTP and a bundle with `fetch.fsckObjects=true`: a tree with `.git` was accepted. Over the normal protocol it was refused. `index-pack --verify --strict` refused it each time. |
| A commit of a fork's base as parent | Fetch and `index-pack --strict` accepted it. |
| Staging, links, repeated fetch | Fetch with borrowed objects, link of the packs, delete staging: the copy has all refs, and `git fsck` finds only the known faults. Rename of the directory above both, with a relative path to the copy and a base behind the copy: `git fsck` and `rev-list --objects` pass. |
| Objects that git borrows and does not load | A base with `main` and `dev`, a fork with `main` only. The fetch ended with 0 and made no pack. With `--refetch` it brought a pack with `pack_header=2,12`. For a new commit on top of such a branch, git loaded the borrowed commits too. |
| Time of the linked packs | A pack of 25 hours ago, linked, then the weekly repack of `servers.md`: the new commit was gone and `git update-ref` failed. With the time set to now it stayed. |
| Proxy | About 170 lines of Go, real git against a local HTTPS server: all cases of test 9 but the name that resolves to a private address by DNS (only `localhost`) and the look into `ps`. |
| The sent objects of a pack | A fetch with a difference against an object of the copy: `--pack_header` said 3 objects, the pack in staging had 4, and the fourth by offset was the borrowed one. For a bundle only the number in its header was read. |

**Not checked:** a real source over the internet; LFS; an import into a server with all rights, events and `syncCopy`; the origin rule as code; retired ids; streams of large contents; servers on several machines (on one machine an import went on at a second server); a repository above 100,000 commits; a disk that waits for its cache; memory limits on the whole path; IPv6 connections (the test machine has none). The Azure address is from memory.
