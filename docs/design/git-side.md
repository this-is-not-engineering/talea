# The git interface

This part says how stock git clones, fetches and pushes over HTTPS and SSH: the routes and commands, which ids a client may read, and a push from its first byte to its answer. The main decision: **git's own programs speak the protocol, and the server decides before them and after them.** It checks every id in a fetch before `git upload-pack` sees it, and it moves every branch itself, in one database transaction, while `git receive-pack` waits.

People need only git: no `tal`, no client hook, no client setting.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| One way for both doors: a list of refs, then one process for each request. SSH works like HTTPS. | The server sees each request before git does. One process for a whole SSH session fixes its options before the client says what it wants `[P]`. | A second set of rules for SSH. |
| The ids that a client wants, or says it has, are checked with SQL: commits, tags, directories and files. | Forks share objects, so git itself would give out a private file of another fork. The check is exact and takes less than 20 microseconds for each id `[P]`. | Refuse directories and files: partial clone would not work. A walk with git for each request. |
| A name is refused at `proc-receive`, one by one. Matters of content are refused at `pre-receive`, for the whole push. | A person who pushes ten branches learns which one is wrong, and the others go through. | Everything in `pre-receive`: one refusal stops all. |
| `git push --atomic` works. | All moves of a push fit in one transaction. Release tools use it to push a branch and its tag together. | Refuse it: with git alone it needs locks that the store already has. |
| A refusal after the list of refs is a normal git answer with status 200. | With an HTTP error git hides the text and prints "Everything up-to-date" `[P]`. | 503 and 429 on the second request. |
| SSH in our program, with `golang.org/x/crypto/ssh`. | Accounts from the same table, no system users. | The machine's `sshd` with a forced command: a second service to keep in step. |

## Routes and commands

| Name | Input | Output | Right | Step |
|---|---|---|---|---|
| `GET /<owner>/<name>.git/info/refs?service=git-upload-pack` | header `Git-Protocol` | abilities of the server, or the list of refs | `read` | 2 |
| `POST /<owner>/<name>.git/git-upload-pack` | one request, plain or gzip | the pack | `read` | 2 |
| `GET /<owner>/<name>.git/info/refs?service=git-receive-pack` | | the list of refs | `write` or `land` | 4 |
| `POST /<owner>/<name>.git/git-receive-pack` | commands and a pack | a report for each ref | see "Push" | 4 |
| SSH `git-upload-pack '<path>'` | variable `GIT_PROTOCOL` | as above | `read` | 4 |
| SSH `git-receive-pack '<path>'` | | as above | `write` or `land` | 4 |
| SSH `git-lfs-authenticate <path> upload\|download` | | JSON, see `large-files.md` | `write` or `read` | 5 |
| SSH `git-lfs-transfer` | | one line on the error stream, exit status 127 | none | 4 |
| `/<owner>/<name>.git/info/lfs/…` | | `large-files.md` | | 5 |

None is an MCP tool. The errors are under "What a person sees".

**The path.** `.git` at the end is optional and there is no redirect: a name never ends in `.git`, so both forms are clear. The server turns the path to lower case and accepts one slash at the end. In SSH the leading slash and the quotes may be missing. Then owner and name must have the forms of `access.md` and `events.md`, else the answer is `not_found`.

A request without `service=` gets 403 and "use a git client with the smart HTTP protocol". For `git archive --remote` there is the archive over HTTP in `reading.md`. `?go-get=1` is in `servers.md`.

**A renamed repository** has no redirect. The old name answers as if it never existed (`events.md`). The person runs `git remote set-url origin <new URL>`.

**Protocol versions.** 2, 1 and 0 over both doors. Any other value of `Git-Protocol` counts as 0. For a push there is only 0 and 1. Many SSH clients cannot send `GIT_PROTOCOL`; they get version 0.

### The door

Each request, in this order:

1. Find the caller with `Resolve` (`access.md`). HTTPS: Basic, with a `tal_…` token as the password; the user name is ignored. SSH: the key.
2. Find the repository and call `May`. Without `read` the answer is `not_found`, also for a name that does not exist.
3. For a push: the caller needs `write` or `land` on some ref here. The exact refs are checked later.
4. Read `repos.mode`. `removing`: refused, with a time to try again. `following` and `archived`: no push. `deleted` and `purging`: `not_found`. While the request runs, the server asks for the mode every 2 seconds and stops git when it is `removing` (`removal.md`).
5. If this server is not the home, hand the request on (`servers.md`). The home does all these steps again. The first server reads the client's body only after the home has answered with status 200; until then it can choose another home.
6. Bring the git copy up to date, and set `HEAD`: read `event_no` as N, call `syncCopy(repo, N)` if needed, wait at most 2 seconds, go on when `event_shown >= N` (`events.md`).
7. Take a slot, and one of the caller's `git_at_once`. The list of refs needs neither.
8. Start git with the settings, environment and limits in `servers.md`.

Steps 1 to 4 run again for each HTTPS request, and over SSH again before the push begins. The client's bytes can come hours after the list of refs, because a `pre-push` hook may run tests in between. So over SSH the slot is taken only when the first command comes `[P]`.

**A client that is quiet:**

| Time | Limit |
|---|---|
| SSH: from the connection to the login | 30 s |
| SSH: from the list of refs to the first command of a push | 6 hours; the server asks every 30 s whether the client is alive, and cuts after three missing answers |
| From the commands to the first byte of the pack (the client builds it now) | 10 min |
| Within a pack, and while sending an answer | 60 s |
| All of one run | 1 hour |

While a hook works, git itself sends a sign of life to the client every 5 seconds: a push that waited 24 seconds in two hooks ended well `[P]`. So a proxy with a limit of 60 seconds does not cut it.

### HTTP details

- The handler calls `http.ResponseController.EnableFullDuplex`, because git sends and receives at once with HTTP/1.1. The limits of the table are read and write deadlines, set again for each block.
- Before a large push git sends a test request with the body `0000`. The answer is 200 and empty, without a slot. A push with `Content-Encoding` is refused; git never sends one.
- After a refusal the rest of a compressed request is dropped without unpacking it.
- A failure after the first byte of an answer cuts the connection (`http.ErrAbortHandler`).
- A reverse proxy in front must pass bodies of any size, must not store them first, and must allow 60 seconds without data in both directions.

### SSH details

Only the user name `git` works. Any other name gets the line "Use the user name git, as in git@&lt;host&gt;:&lt;owner&gt;/&lt;name&gt;.git" before the refusal. A login without a command prints "Hello ana. This server has no shell. Use it with git." (status 1). An unknown command ends with 127.

The server accepts `session` channels and the variable `GIT_PROTOCOL` with the value `version=1` or `version=2`. It refuses terminals, other variables, port forwarding, agent and X11 forwarding, and subsystems. A command is matched against one pattern and never given to a shell: `git-upload-pack 'acme/app.git'; id` is refused `[P]`. At the end the server closes its side, sends `exit-status`, then closes the channel. `ControlMaster` works: six calls used one login `[P]`.

**The host key** is `ssh_host_ed25519_key` (`servers.md`). One type is enough: every OpenSSH since 6.5 knows Ed25519. `tal serve` writes the fingerprint to the log at start. With a new key every client stops and warns.

**Limits of the library**, version 0.62.0, read in its source:

- Its default list still takes `diffie-hellman-group14-sha1` `[P]`. We set the lists from `ssh.SupportedAlgorithms()`. Then this one, `hmac-sha1-96` and `aes128-cbc` are refused; `hmac-sha1` stays `[P]`.
- The library has no time limit for a login. The deadline on the connection is ours `[P]`.
- A channel has a window of 2 MiB, and it cannot be changed. So an upload gets at most 2 MiB for each round trip: 20 MiB/s at 100 ms. HTTPS has no such limit if we set the window. This is arithmetic.
- Identity comes only from `ServerConn.Permissions`, which belongs to the key that signed. The callback also sees keys that a client only offers and cannot use.

At most 100 connections may be before their login, 10 of them from one address, and a connection has at most 10 open channels. At most 500 connections are logged in: 20 for one account, where an agent counts for its owner, and 10 of those for one agent. A connection with no command for 10 minutes is closed. Every 30 seconds the server asks about the key of an open connection. A revoked key or a disabled account closes it. An expired key closes it only while no command runs. On one machine a clone of 333 MB took 39 s over SSH and 39 to 43 s over HTTPS. The client used 37 s of each `[P]`.

## Reads

### What a client sees

`git ls-remote`, clone and fetch show `HEAD`, `refs/heads/*` and `refs/tags/*`. Nothing else is listed. A draft can be fetched by its name `refs/changes/<change_id>/<version>` with protocol 2 (`merging.md`), or by its git id. A push never sees `refs/changes/`.

Before git runs, the home makes sure that the copy has the objects of what was named or wanted. A draft from the tool API exists only in the store until then. The object writer adds them as one pack.

### One fetch

1. Read the request into memory. HTTPS: undo `Content-Encoding: gzip`. At most 32 MiB, counted after gzip.
2. Protocol 2: read up to the flush packet. The first line must be `command=ls-refs` or `command=fetch`; anything else is refused. Protocol 0 and 1: read the first section, which has all `want` and `shallow` lines. Git accepts no `want` after it `[P]`. Over HTTPS the `have` lines follow in the same request.
3. Collect the ids of all `want`, `shallow` and `have` lines and call `Reachable`.
   - A refused `want` ends the whole request with `ERR upload-pack: not our ref <id>`. These are git's own words, and the same for an id that does not exist.
   - In a refused `shallow` or `have` line, the server writes 40 zeros in place of the id. Git ignores an id that it does not have `[P]`. The line must stay: if a request with protocol 2 loses its last `have` line, git sends the pack too early, and the client stops with an error `[P]`.
4. Start `git upload-pack --stateless-rpc` and give it the request, changed in this way and in nothing else.
5. Over SSH, go back to step 1 until the client closes. Protocol 0 over SSH is the one exception: git needs one process for the session. The server starts it at once and holds back its input until step 3 is done. The `have` lines come later, in groups that end with a flush packet or `done`. The server holds back each group too, until it has checked it.

Three filters are on: `blob:none`, `blob:limit` and `tree`. `sparse:oid` is refused, because it names an object that step 3 does not see.

### `Reachable`: may this repository show this object?

This is a function of the package `store`, for up to 1,000 git ids in one query. `readable` is the condition of `storage.md`: some ref of this repository reaches the changeset, or it is a live draft here.

| Object | Allowed if |
|---|---|
| Commit | Its changeset is readable |
| Tag object | A row in `refs` of this repository has it as `tag_id`, or names a tag that leads to it |
| File | Some changeset that wrote this content is readable |
| Directory | Some changeset that wrote this directory is readable |
| The empty directory | Always |

```sql
-- files; for directories: trees, changeset_trees and tree_id. $1 pool, $2 repository, $3 now
SELECT i.id FROM ids i WHERE EXISTS (
  SELECT 1 FROM contents k CROSS JOIN changeset_files f CROSS JOIN changesets c
  WHERE k.pool_id=$1 AND k.git_id=i.id AND f.pool_id=$1 AND f.content_id=k.content_id
    AND c.pool_id=$1 AND c.changeset_id=f.changeset_id
    AND (EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$2 AND h.chain_id=c.chain_id AND h.depth>=c.depth)
      OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id=$2 AND d.changeset_id=c.changeset_id AND d.expires_at>$3)))
```

`ids` is `unnest($4::bytea[])` on PostgreSQL. On SQLite it is `SELECT unhex(value) FROM json_each($4)`, marked `MATERIALIZED`.

On PostgreSQL the query inside each `EXISTS` ends in `OFFSET 0`, so that it is a look-up for one id. Without it the planner hashed the whole pool for many ids, with a join that grows with its square (`pool_id` has no statistics, `storage.md`). For 1,003 ids in a pool of 3,000 changesets the query took 0.9 s, and 5 ms with it, on 2026-12-30.

**Why this is exact.** Every file and directory of a commit was written by that commit or by one below it on its line of first parents. If a ref reaches the commit, it reaches the writer too.

**After a force push** or the deletion of a branch, every commit that no ref reaches any more is a draft here for 14 days (`storage.md`). So a partial clone of the old branch still loads its files in that time.

**A narrow gap, accepted.** A draft can be a merge whose second side has expired as a draft of its own. The client gets the whole history with the merge. But with a partial clone it cannot load a file version that only the expired side had. The files of the merge itself are always there. `draft_keep` on the second side prevents this.

**Measured `[P]`** with 8,903 real changesets. `main` reached 44,817 objects: all were allowed. 19,993 more were only in a branch without a ref: none was.

| | SQLite | PostgreSQL 16 |
|---|---|---|
| For each file or directory | 10 to 18 µs | 10 to 18 µs |
| Slowest query for 1,000 ids | 35 ms | 24 ms |

The index `trees_by_git_id` makes this possible: 1.7 MB for 29,998 directories. Without it the check did not end in 100 seconds.

## Push

### Which refs

| Pushed name | Meaning |
|---|---|
| `refs/heads/<branch>` | Create, move or delete a branch. Nothing is rebased. |
| `refs/tags/<tag>` | Create or delete a tag |
| `refs/for/<branch>` | `land` on that branch (`merging.md`). It cannot delete and cannot create a branch, except the default one. |
| anything else | Refused, each by its name. The rest of the push goes on, so `git push --mirror` still brings all branches and tags `[P]`. |

### Step by step

`pre-receive` and `proc-receive` are links to `tal`. Each makes one call over the unix socket (`internal.proto`).

1. **List of refs.** `git receive-pack --http-backend-info-refs`. No slot.
2. **First bytes.** Take the slot. Make a run: 32 random bytes, the caller, the repository, the state `new`. Start `git receive-pack --stateless-rpc`. The server reads the commands and the 12 bytes of the pack header as they pass, and keeps **the number of objects that the client says it sends**.
3. **Git reads the pack** into a directory of its own, the quarantine, and checks each object strictly. Too large, broken or not allowed: git refuses in its own words, and no hook runs.
4. **`PreReceive`.** The run must be `new`, and the name of the quarantine must match `^tmp_objdir-incoming-[A-Za-z0-9]{6}$`. If every command is a deletion, git makes no quarantine: the name must be empty, and steps 2 to 7 and 9 of this list are left out. Then, for the push as a whole:
   1. Refuse if no command has a name that can succeed, or if there are more than 10,000 commands.
   2. List the objects of the pack with `git show-index`, sorted by offset. **The first ones, as many as the client said, were sent. The others were added by git from the copy**, to complete a pack that holds only differences. Those count as "named", not as "brought". If the copy has all commits already, the client sends an empty pack, and the quarantine holds no file `[P]`. Then nothing was brought.
   3. Ask git for type and size of the objects that were brought. Refuse more than 8 GiB in all, or a file over the limit of `large-files.md`. Count the bytes for `upload_bytes_per_day`, at least 4 KiB for each object (`access.md`).
   4. Walk the new commits. Every parent, directory and file that they name, and every object added in step 2, must be brought or be allowed by `Reachable`. Otherwise: `missing object <id>`.
   5. `RefuseRemoved` (`removal.md`): retired ids first, then blocked contents and paths, then prints.
   6. For each commit that is new here: the committer rule and the paths of the token (`access.md`). For each LFS pointer: `CheckPointers` (`large-files.md`). A refusal of a pointer names paths, so it is given only after the caller may see everything that the new commits name. A commit that changes more paths than a changeset can hold is refused: `Commit <id> changes more paths than one commit may.`
   7. Call `Convert` (`import.md`) with one worker. It stores contents first, then the rows, at most 500 changesets in one transaction. Each commit that is new here becomes a draft for 14 days. The draft belongs to this account only for the last commit of each pushed ref; for the others `principal_id` is NULL, so a long branch does not use up `open_drafts`.
   8. Set the run to `accepted`. Keep the commands, and the ids of commits and tags that `Convert` returned.
   9. If the copy already has a pack with the name of the new one, take the maintenance lock (`servers.md`) and hold it until step 8 below or the run has ended. Wait at most 10 seconds, then refuse: `the server is busy; try again in a moment`. This happens when somebody pushes again what a force push had dropped. Git then keeps the old file with its old time `[P]`, and a weekly repack that runs just now would delete it.
5. **Git moves the objects** from the quarantine into the copy.
6. **`ProcReceive`.** The state must be `accepted`, and each command must be one of the kept ones. Git leaves out those that it refused itself, such as `refs/changes/…` `[P]`. The state becomes `done`.
7. **Moves.** One transaction holds up to 1,000 refs. Deletions come first, so `a` can go and `a/b` can come in one push `[P]`. `moveRefs` gets the kept ids, because no ref shows a new tag object yet. For each ref it decides in the order of `access.md` and `events.md`; a refused one is left out with its reason. Then each `refs/for/<branch>` calls `land`, in a transaction of its own.
8. **The git copy.** Call `syncCopy` once, with the last event number. Only now can others fetch what was pushed.
9. **Answer** for each ref: `ok`, or `ng` with the reason. Lines for the person go to the error stream and appear with `remote:`.

Without a `pre-receive` file git goes on in silence. The state check in step 6 catches that, and the server checks both links at start.

**Why step 4.2.** A client can send a difference against an object that it does not have. Git then takes that object from the shared store and completes the pack. In a probe a push copied a private file in this way, and the copy could then be read. With the count from step 2 it was refused, and normal pushes with differences passed `[P]`.

**Two clients push one branch.** One wins the compare-and-swap in step 7. The other gets `fetch first` `[P]`. A ref that already stands at the pushed value is answered `ok`: a push can arrive twice.

### Atomic pushes

`receive.advertiseAtomic` is `true`. The client sends `atomic`, and `proc-receive` gets it from git in its first line. Then step 7 is one transaction, and one refusal undoes it. The refused ref shows its reason, and the others show whose fault it was `[P]`:

```
 ! [remote rejected] rew -> main (protected branch: no force push)
 ! [remote rejected] feat -> f1 (atomic push: refs/heads/main was refused)
 ! [remote rejected] v1 -> v2 (atomic push: refs/heads/main was refused)
```

- If git left out a command, `ProcReceive` refuses the whole push. Git alone would move the other refs `[P]`.
- More than 1,000 refs, or `refs/for/…` together with another ref, are refused.

### `refs/for/<branch>`

The handler calls `land` with the pushed commit as the source; `merging.md` chooses `rebase` or `merge`. Two results look different to the client:

- **The ids stay.** The server answers with the options `refname`, `old-oid` and `new-oid`. Git then prints `61acf27..9ea7db3  HEAD -> main` and moves `origin/main`. The clone is up to date without a fetch `[P]`.
- **The commits were rebased or merged.** The server gives no option. With one, git tries to set `origin/main` to a commit that it does not have, and prints an error `[P]`. The person sees this, and the advice works `[P]`:

```
remote: Landed on main as ebc186dd9209, rebased.
remote: Your local commits have other ids. Run: git pull --rebase
 * [new reference]   HEAD -> refs/for/main
```

A chain with a merge commit can land as a merge. Then the lines are these, also for a second push of work that landed merged:

```
remote: Landed on main as ebc186dd9209, merged.
remote: Run: git pull
```

**Checks missing**, here or in a push to a protected branch: the ref is refused, and the lines come from `checks.md`. They show the state from before the push asked for the checks: not requested, running, or the end of a failed log. The commits stay as drafts, and the same push later lands.

### The first push to an empty repository

A push may bring only `master` while the default branch is `main`. Then the server makes `master`, or the only branch, the default, in the transaction of step 7. The rule is in `events.md`. The person sees `remote: The default branch is now master.` If there is no clear choice, the line is `remote: The default branch main does not exist. A clone will be empty until you push it, or set another one with repo_set.`

### Large pushes

A pack has at most 2 GiB. Larger histories use `import`, or several pushes of older commits first. `PreReceive` and `ProcReceive` have 10 minutes each. For git's own history (333 MB), client, network and git's check took 51 s over HTTPS and 63 s over SSH on one machine `[P]`. The work of `PreReceive` comes on top. When the server refuses a push early, it goes on reading for up to 30 seconds and drops the bytes. Otherwise a client with HTTP/1.1 reports a broken pipe instead of the reason `[P]`.

### When a client goes away

- **Before `accepted`:** the server closes git's input, sends SIGTERM to its process group after 2 seconds, and SIGKILL after 5 more. No ref moves. Rows that were stored stay as drafts.
- **In `ProcReceive`:** the call runs on, with a context that the client cannot cancel. Each transaction happens or not, and `syncCopy` follows. In a probe the branch was right in the rows and in the copy `[P]`.
- **What git leaves behind:** a git that ends by itself removes its quarantine. One that gets SIGTERM does not: 271 MB stayed `[P]`. After each run that failed, the server deletes `objects/tmp_objdir-incoming-*` if no other push runs in this repository, else those older than one hour. No run lives longer.

## What a person sees

A refusal has one of three forms. The text is the same.

| When | HTTPS | SSH |
|---|---|---|
| With the list of refs | An HTTP status with a line of text. Git prints it with `remote:`. | The packet `ERR <text>`, exit status 1. Git prints `fatal: remote error: <text>`. On the error stream the same text comes with three lines about missing rights `[P]`. |
| Later, in a fetch | Status 200, the packet `ERR <text>` | The same packet |
| Later, in a push | Status 200, the report `unpack <text>` and `ng <ref> <text>` | The same report |

With the list of refs:

| Case | Status | Text |
|---|---|---|
| No credential, and not a read of a public repository | 401, `WWW-Authenticate: Basic realm="Talea"` | `login needed` |
| Bad credential | 401 | `the token is not valid` |
| No such repository, or no `read` | 404 | `no such repository, or you may not read it` |
| `read`, but no `write` and no `land` | 403 | `denied: you may read acme/app, but not push to it` |
| Follow, archive | 403 | `denied: acme/app follows another server; push there` or `denied: acme/app is archived` |
| Removal | 503, `Retry-After: 600` | `data is being removed from this repository; try again in 10 minutes` |
| Copy behind, no slot, no home | 503, `Retry-After: 10` | `the server is busy; try again in a moment` |
| `git_at_once`, too many calls | 429 with `Retry-After` | `too many git operations at once for this account` |

If the server stops between its first 401 and the second request of git, git says `Authentication failed`, although no server refused the token. The user tries again. `[P]`

A push without a login to a public repository gets 401, because git asks for a password only then. A key that no account has gets OpenSSH's own `Permission denied (publickey)`.

For the whole push, with `remote:` in front, and `pre-receive hook declined` behind each ref:

| Case | Text |
|---|---|
| Named object is not here | `missing object <id>`. For a clone with `--depth`: `Your clone is shallow. Run: git fetch --unshallow` |
| Committer | `Commit d97db2d has the committer other@y.org, which is not an address of ana.` Then: `Run: git config user.email <your address>` and `git rebase --force-rebase <remote>/<branch>` |
| Path of a token | `Your token may not change src/a.go. It allows: docs.` |
| Too many paths in one commit | `Commit <id> changes more paths than one commit may.` |
| Removed data, LFS pointer | As in `removal.md` and `large-files.md` |
| Too large | `This push unpacks to more than 8 GiB. Push older commits first, or use an import.` |
| A fault of the server | `The server could not take the push. Nothing was moved. Try again.` |

`git rebase --force-rebase` writes the committer again and keeps the author `[P]`.

For one ref, after `ng`. Each is one line:

| Case | Text |
|---|---|
| Name | `only branches, tags and refs/for/<branch> can be pushed`, or `this is not a valid name` |
| Somebody else was faster | `fetch first` |
| Protected branch | `protected branch: no force push`, `protected branch: it cannot be deleted` |
| A merge that puts the branch second | `protected branch: your merge hides its history; run git pull --rebase` |
| The default branch | `the default branch cannot be deleted` |
| No right on this ref, or a path rule | `denied: you have no right to land on main`, `denied: src/a.go on main needs one of: core, ana` |
| Checks | `checks_missing`, with lines from `checks.md` |
| Conflict in `refs/for/main` | `conflict: src/a.go changed on main too; run git pull --rebase` |
| Branch and tag objects | `a branch cannot point to a tag object`, `a tag must lead to a commit`, `a tag is never moved` |
| Tag deleted without `repo_admin` | `denied: only repo_admin deletes a tag` |

**SHA-256.** A repository made with `git init --object-format=sha256` cannot push here; git says "the receiving end does not support this repository's hash algorithm" `[P]`. The way out is a clone of the empty repository, or `git init --object-format=sha1`. Signed pushes and `-o` get git's own refusal `[P]`.

## When things fail

| Failure | Result |
|---|---|
| Crash between the commit and `syncCopy` | The push is in the rows. The client sees a broken connection. The copy is repaired before the next git process, and a second push says "Everything up-to-date". |
| `syncCopy` fails after the commit | The answer is `ok`, with `remote: The push is saved. Fetches show it in a moment.` The next request repairs the copy. |
| One of several transactions fails | The refs of the others are `ok`, those of this one `ng`. A second push does the rest. |
| The home changes during a push | The transaction checks the epoch (`servers.md`), so nothing moves. The client pushes again. |
| Mode becomes `removing` | Running clones stop within two seconds. A push is refused in its transaction. |

## Security

- **Another fork's objects.** The copy of a fork can see the base of its pool. The check of the ids in a fetch, the check of named objects and the count of sent objects together close this. Each alone leaves a way in.
- **A `shallow` line is a request too.** With `deepen`, git sends the parents of the commit in this line, with all their files. In a probe a client got a private commit in this way, although it wanted only a public one `[P]`. So the id must be readable.
- **So is a `have` line.** Git leaves out what the client says it has, and sends differences against it. The answer would show whether a guessed text equals a private file, and how long that file is `[P]`. With an id that is not readable here, git gets only zeros, so the client also does not learn that the commit exists.
- **Guessing.** Unknown `want` ids count in the counter of `removal.md`: 1,000 in a day, then `rate_limited`.
- **Hooks trust nothing.** The hook sends the run id and what git said. Account and rights stay in the server. A run id is random, lives as long as the run, and works once for each hook.
- **Text for the terminal.** Names of files and refs in our lines are quoted, and control characters are removed.
- **A refused ref hides nothing.** Its commits are readable here by id for 14 days. A removal hides them at once.

## Left out

| What | Why | Comes back when |
|---|---|---|
| Push options (`git push -o`) | `refs/for/<branch>` needs no input | A `land` input that a git user cannot do without |
| Signed pushes | A token or key already says who pushed, and `ref_moves` records it | An auditor asks for the pusher's own signature |
| SSH certificates, announced new host keys | One key, one service | An organisation with its own SSH authority |
| LFS over SSH (`git-lfs-transfer`) | git-lfs then uses HTTPS by itself `[P]` | A network that allows only SSH |
| Hooks written by users | Events and checks do their work | |

## Tests that prove it

The first ten run with git 2.43 and the newest git, over HTTPS and SSH.

1. **Basics.** Clone, `--depth 1`, `--unshallow`, both filters with a checkout, a fetch with 3,000 local commits, protocols 0, 1 and 2. Then `git fsck`.
2. **Wanted ids.** In a pool with a private fork, ask for its commit, tag, directory and file, also in a gzip body and with protocol 0: "not our ref". Name the private commit in a `shallow` line with `deepen 2147483647`, and in a `have` line with `thin-pack`, with protocols 0, 1 and 2, and with protocol 0 over SSH also in the second group: the answer equals that for an unknown id. Compare `Reachable` with `git rev-list --objects` for every object of three real repositories. After a force push, a partial clone of the old branch checks out each of its commits.
3. **Stolen objects.** A tree that names a private file; a private parent; a difference against a private file. Each: `missing object`, and the quarantine is gone.
4. **Atomic.** Three refs, one refused, with and without `--atomic`, and with `refs/changes/1/1` among them. Compare `refs`, `ref_moves` and the copy. Then a push that only deletes, and a push of a new branch on a commit that is here already.
5. **Texts.** Each row of "What a person sees" against the output of git.
6. **`refs/for`** on the tip and behind it. After `git pull --rebase` the clone equals `origin/main`.
7. **A client dies** at 50 random moments of a push. Rows and copy agree, a second push works, no quarantine is left.
8. **Quiet hooks.** 3 minutes in `pre-push` over SSH, and 3 minutes in `PreReceive` behind a proxy with a limit of 60 s.
9. **Race.** 20 clients push one branch at once, 100 times. Each round has one `ok`, and no commit is lost. Then: push, force the branch back, set the time of the packs 25 hours back, and push the same commits again while the weekly repack runs. `git fsck` passes.
10. **Many refs.** 5,000 tags in one push: at most six transactions and one `syncCopy`. One tag exists with another value: only this one is refused.
11. **SSH.** Every request but `exec` and `GIT_PROTOCOL` is refused. A key that is offered and does not sign gives no rights. 200 silent connections do not stop a login from another address.
12. **git-lfs** over SSH: 127, then `git-lfs-authenticate`, then the upload.
13. **Fuzz** the readers of packets, pack header and SSH command.

## Checked and not checked

**Run on 2026-12-27** on Linux with git 2.43.0, OpenSSH 9.6p1, Go 1.27.5, `golang.org/x/crypto` 0.62.0, `modernc.org/sqlite` 1.64.0, PostgreSQL 16 and git-lfs 3.8.1. The server was a Go program of about 1,000 lines with both doors, both hooks and one SQLite transaction for each push. Its rules were short copies of the real ones, and it converted nothing.

| Probe | Result |
|---|---|
| Clone, fetch, push, partial and shallow clone over SSH, protocols 0, 1, 2 | All worked. A filtered clone, a push and an atomic push also with git 2.98.0, once as the server and once as the client |
| Atomic push with one refused ref, HTTPS and SSH | No ref moved in the rows or in the copy. Without `--atomic` the good ones moved. |
| Atomic push with a hidden ref | Git moved the other ref. With our comparison: nothing. |
| Tree that names an unreached file | Refused |
| Difference against an unreached file | **Accepted and readable** at first; refused with the count of sent objects |
| A private commit in a `shallow` or a `have` line, git 2.43 and 2.98, protocols 0 and 2 | `shallow`: git sent the private commits. `have`: git left out and shortened files because of the private ones. With zeros in place of the id, the answer had only public objects, each complete. |
| Real clients with 3,000 commits of their own, and shallow clients, through a filter that writes the zeros; protocols 0, 1, 2 over SSH | All fetches ended well and loaded only the new objects. A filter that deleted the lines broke protocol 2: `expected 'acknowledgments', received 'packfile'`. |
| Push that only deletes, or that brings no new object | No quarantine, and one without a file |
| The same commits pushed again after a force push had dropped them 25 hours before | The old pack stayed with its old time. A repack that ran before the branch was set deleted the commit |
| HTTP errors on the second request, against a report | 503 and 429: no reason, and "Everything up-to-date". The report: the reason for each ref, over HTTP/1.1, HTTP/2 and SSH |
| `refs/for` with the options never, always, or only if the ids stay | Only the last is right in both cases. Also when the push creates the branch, with an `old-oid` of zeros |
| Deletion of `a` with creation of `a/b` in one push | Works. Git prints a harmless error about its own `refs/remotes` |

**Read:** the source of `golang.org/x/crypto/ssh` 0.62.0 for the window, the number of login attempts and the lists of algorithms.

**Not checked:** conversion, `land`, `RefuseRemoved` and `CheckPointers` behind these hooks, so the time of a large push is unknown. The limits for quiet clients, except the 30 s for a login. The limit of unfinished logins. Two machines; two servers were run on one (`servers.md`). A reverse proxy. SSH over a slow line. Other clients: PuTTY, JGit, libgit2, go-git. The count of sent objects over SSH (only HTTPS was run), a gzip body, and `Reachable` for tag objects, for `have` lines and after a force push. The first push of `master`. Pushes of thousands of refs. The numbers 6 hours, 10 minutes, 10,000 commands and 100 connections are guesses.

**Built (2026-12-29):** the limits of logged-in connections and the check of the key while a connection is open, with tests on both databases on one machine. The numbers 500, 20, 10 and 30 seconds are guesses too.
