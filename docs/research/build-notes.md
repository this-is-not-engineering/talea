# Notes from building

Found while the code was written, from 2026-12-29 on. Each line is a place where the design is unclear, wrong or incomplete, and what the code does for now. Settle a line in `../design/` with the skill `change-design`, then remove it here.

## To decide

| Where | Problem | The code now |
|---|---|---|
| `access.md`, "Child tokens" | A token that `for` makes for a service has no parent, so it also loses the scope of its maker. An agent with `repo_admin` can make one with `check_report`. | As the design says. If the maker has no `credentials`, the new token needs a list that does not name them. |
| `access.md`, "Tokens" | A narrow token learns from `token_create` which private repositories its account can read. | Open |
| `access.md`, "Erase a person" | An erased account that is enabled again gets its old tokens back. | Open |
| `access.md`, "Operations" | `principal_admin` can add an address to an account with `server_admin`. | Open |
| `format.md`, "Rewriting" | The name `erased-<token>` can make a path longer than 2,048 bytes. | Open |
| `format.md`, "When `GitTree` is set" | A new changeset cannot carry a tree that differs from its parent only in form, so such an imported commit gets a wrong git id. | The received tree is stored and `git_tree_fix` written; git ids stay equal |
| `format.md` with `storage.md` | An import may keep a committer time that is negative or unreadable. No rule says what `committed_at` is then. | Unreadable is 0, negative is kept, too large is cut to the limit |
| `format.md`, "Creating a changeset", step 6 | After an erasure, a row is found only by its git id. New trees and contents may then have no owner. | Open |
| `format-vectors.json`, `erased` | It renames one path, while `removal.md` names a component. The bytes of the new content are missing, so four tree ids cannot be checked. | Open, before the freeze |
| `large-files.md` with `quality.md` | The rules for pointers refuse three forms that git-lfs accepts. The fuzz target wants the same verdict. | The rules of `large-files.md` |
| `quality.md`, freeze | A new entry in a JSON list also changes the line before it. | Open, before the freeze |
| `quality.md`, "Rows" | The damage for `parent_positions` hits the primary key when a changeset has two parents. | The test uses other rows |
| `servers.md`, "Configuration" and "Start" | A second server with its contents on disk starts on the same PostgreSQL. A copied `data_dir` is not noticed while `addr` is empty. | Open |
| `writing.md`, "Limits" | No limit for the depth of a path: 2,000 deep paths build millions of trees before a limit applies. `edits` can hold about 1 GiB in one call. | Open |
| `storage.md`, "The storage part of a new changeset", step 9 | A parent draft can expire 24 hours before its child. | Open |
| `storage.md`, "Backup and restore" | On PostgreSQL steps 3 and 4 are two transactions. After a crash between them, drop the database and restore again. | As the design says |
| `storage.md`, "Backup and restore", step 5 | A restore over old `contents/` reports harmless files as faults. | Open |
| `access.md`, `reading.md` | Nothing about `Origin`, JSON-RPC batches or a client that reads nothing. | Foreign origins without a token and all batches are refused. An answer without progress ends after 60 s. |
| `events.md`, `reading.md` | No default `limit` for `repo_list` and `dir_list`, no text form for `changeset_get` and `dir_list`. | 100, at most 1,000. A short text form. |
| `access.md`, "Records" | Unclear whether `repo_create` writes to `access_changes`. | It does not |
| `reading.md`, "History of a path" with `base` | git leaves out the merge sides that use excluded commits, so exact equality with git is not possible. | Our own rule; differs once in 400 cases |
| `reading.md`, test 12 | A query with `OR` over two paths does not use `changeset_files_by_path`. | `UNION ALL` |
| `merging.md`, "Tests that prove it", and `quality.md` | `git merge-tree` follows renames and we do not, so the results differ for renames. | Compared without renames |
| `merging.md`, "Conflicts" | `done` and the paths have no limit, so the 24 KiB of MCP can cut off `next`. | Open |
| `merging.md`, "How `land` works", step 2 | The `merged_files` of an earlier result cannot be built again. | Answered empty |
| `storage.md`, `moveRefs` steps 3 and 4 | Path rules before the check of readability would tell paths of an unreadable changeset. | Readability first |
| `events.md`, expiry, with `quality.md`, `event_last` | To delete all old events breaks the rule. | The last event stays |
| `servers.md`, "Opening the git copy" | The rename of the copy at the claim of a home is missing from "Start". | `KeepCurrent` does it |
| `git-side.md`, "What a person sees" | No text for the limit of unknown ids and for a malformed request. | Own texts |
| `import.md`, "Operations" | "Same address" has no meaning for a bundle. | A second bundle gets `conflict` |
| `import.md`, "On the command line" | `--branches --tags` brings no default branch. | `tal` adds `HEAD` |
| `import.md`, stop | A stop just before the refs move can still let them move: `MoveRefs` does not ask for the state of the import in its own transaction. | Open |
| `import.md`, staging | A new import uses the staging of a stopped one again, so objects of another source count as sent to this repository. | Open |
| `import.md`, "Large repositories" | `cat-file` and `ls-remote` of the converter have no memory limit. | Open |
| `access.md`, path rules | A protected tag counts as reached, so a new protected branch from its history skips the path check. | Open |
| `events.md` | A change of a grant writes no event. | Open |
| `access.md`, "SSH keys" | A revoked or expired key cannot be registered again for 400 days. A git-lfs token can live one hour longer than its key. | Open |
| `git-side.md` and `servers.md`, memory | The limit of memory for requests is for each account. Many accounts or addresses together have none. A pack of millions of objects is listed in memory before a limit counts it. | Open, medium |
| `checks.md`, "States" | A runner of its own that does not send `attempt` and `requested_at` can still replace the result of the runner after it. The row keeps no earlier claimer. | As the design says now. Open, low |
| `checks.md`, test 10 | Not run with `tal runner` of the code: no Docker daemon. `job.sh` and the isolation were tried only with the prototype of 2026-12-27. | Open, before first use |
| `servers.md`, "Repack and prune", with `events.md` | A push that renames a branch beside a full repack can leave the git copy without its objects. The rows keep them, so the copy can be built again. | Open, medium |
| `servers.md`, "Repack and prune" | Nothing protected a running clone, push or import from a prune. | A full repack waits for the runs before it |
| `git-side.md`, "Security" | Who may push can learn whether the shared store has an object: git answers for unknown ids before the hook. | Open, low |
| `events.md`, "The incoming hook" | `/hooks/follow/<token>` has the form of a git path of a repository `hooks/follow`. | Routed first |
| `events.md`, follow, step 3 | A source whose refs are all skipped is not covered. It would delete every branch here. | Treated as empty, the follow stops |
| `internal.proto` | The hooks are defined as gRPC. | JSON over the unix socket, without a generated client |
| `checks.md` | `land` as a dry run says to wait for checks that it did not request. | Open, low |
| `git-side.md`, "SSH details" | An account has 20 logged-in connections and each of its agents 10, so two agents can leave their owner none. | As the design says now. Open, low |
| `git-side.md`, "The door", over SSH | With protocol 0 or 1 a slow reader keeps a slot for up to 10 minutes between rounds. | Open |
| `git-side.md`, "The door", over SSH | "Within a pack 60 s" cannot be applied as written: the server does not see where the pack ends. No limit is given for the first request of a fetch. | A cut only before `pre-receive`; 10 minutes |
| `git-side.md`, "SSH details" | "At most 10 open channels" does not say when a channel ends. | When both sides have closed it |
| `merging.md`, "Security" | A pushed merge that dropped work, as `git merge -s ours` makes it, cannot be seen: a later `land` of the dropped source answers `already: true`. A rebase of a descendant leaves dropped work out, as git does. | As the design says. Open, medium |
| `merging.md`, "The stable name of a change" | The change of a source that a merge with a resolution dropped stays open until a new version of it lands. A `pick` of the source does not close it (read in the code, not run). | Open, low |
| `merging.md`, "The stable name of a change" | One push names at most 1,000 commits over all of its refs. The rest get no name. | Open, low |
| `merging.md`, "The stable name of a change" | A move that brings a merge reads the whole old history under the lock of the pool while a change is open: 30 to 96 ms with 600 merges. | Open. Measure before large monorepos |
| `access.md`, "The source can disappear", with `events.md`, visibility | When a public source turns private, the owner of a public fork loses `repo_admin` on it and can no longer archive or delete it. | As the design says. To decide |
| `checks.md`, "Changesets of a fork" | A refused `land` with `source_repo` and `how=merge` leaves the changeset of a private fork as a draft that readers of the target can read. | As the design says, on purpose. To decide |
| `access.md`, "First token" | On a server without sign-in, the first operator has no token for the own account that can use `as`. | As the design says |
| `access.md`, "People: `tal login`" | Without a keychain `tal login` refuses, also with `--device`, so a machine without a desktop session gets no sign-in. | As the design says now. To decide |
| `access.md`, "Sign-in" | No operation lists identities, and removing one does not end the tokens issued with it. | Open |
| `access.md`, "`token_exchange`" | A provider that fails is asked again by each request. Only the limits per address bound this. An answer 200 with JSON that holds no keys is remembered for a minute. | Open, low |
| `access.md`, "Sign-in" | `identity_set` accepts a disabled person. | Open, low |
| `removal.md`, "Building one directory" | A damaged base of a pool is not replaced: the new base is built from the old one, so the removal stays in `copies` with `last_error`. Read in the code, not run. | Open |
| `removal.md`, "`switch`", step 2 | When writers bring contents faster than 8 readers can search them, the search under the lock runs out of its 2 seconds and the job tries again. | Marked `shortcut:` in the code. Open, low |
| `removal.md`, "`switch`", step 2 | An upload with a `keep_out: false` or short literal that comes between the last search and the lock is not seen: the content stays until the upload and the collector drop it. | Read in the code, not run. Open, low |
| `removal.md`, "`switch`", step 2 | A commit or tag with no affected parent or target can be taken once with its plain new form. Someone with many of them costs one rewrite each, with git closed and `hold` set. Read in the code, not run. | As the design says now. Open, low |
| `removal.md`, "`switch`", with `git-side.md` | With a loop of such pushes on PostgreSQL, a review saw pushes fail because the query of `Reachable` ran for 60 s. A join there grew with the square of the pool and is repaired. Whether that was the cause is not proven. | Open, low |
| `removal.md`, "Snapshots, backups and restore", with bulk imports | The text of a tag that an import brings is searched inside the write transaction, not before it. | Open, low |
| `removal.md`, "Operations" | `removal_list` checks the rights of each removal one by one. | Marked `shortcut:` in the code |
| `removal.md`, "Snapshots, backups and restore" | A restore closes only the repositories that its file names. | As the design says now. A review found no leak |
| `removal.md`, "Step 3: the block" | A merge during a block answers 503 without the id of the removal. | Open, low |
| `removal.md`, "Step 4: the scan" | The name of an empty directory is not found. | As the design says now. Open, low |
| `removal.md`, "Operations", `files` without `rev` | A version that comes after the plan stays if another path has the same bytes, also when it holds a new secret. A literal removes such a text. | As the design says now. Open, low |
| `removal.md`, "Tests that prove it" | Parts of tests 4, 5, 8, 11, 12 and 14 are not written, and tests 2 and 16 did not run as written; see the end of that file. | Open, before first use |
| `events.md`, "Phase B: one run" | `problem` is cut to 4 KiB, so after a removal `follow_get` cannot list every ref that needs `overwrite`. | As the design says now. Open, medium |
| `events.md`, "Phase B: one run" | LFS objects are uploaded one at a time. A ref that is held back still uses up its `overwrite`. For each such ref the history is read again. | As the design says now. Open, low |
| `events.md`, "Phase B: one run" | After a removal the mirror cannot name a deleted branch whose name held the text. It stays on the forge until a person deletes it there. | As the design says now. Open, low |
| `events.md`, "Living beside another forge" | Nothing ran against a real forge or LFS server, and `tal follow start` and `switch` did not run to their end against a forge. | Open, before first use |
| `quality.md`, `client` | `Event.Data`, `Import.Report` and `Progress`, and `Follow.Problem` and `Skipped` are raw JSON. Most methods have no description but the name of their operation. | As built. Decide before `v1` |
| `quality.md`, the workflow | With `-race`, `internal/store` took 630 s and `cmd/tal` 1,486 s on a shared machine, above Go's default limit of 10 minutes for a package. | The step has no `-timeout`; `CONTRIBUTING.md` says `-timeout 30m` |
| `large-files.md`, "The pointer rule" | `land` and `changeset_combine` inside one repository do not check pointers. | As the design says. Open, low |
| `large-files.md`, "How an agent writes a large file" | No rule for `from` that copies an ordinary file onto an LFS path. | It is copied as it is, so history gets the file and no pointer |
| `large-files.md`, "Limits", with `access.md` | Each LFS batch and download counts for `calls_per_minute`, so a large clone may meet the limit. Not tried. | As the design says |
| `large-files.md`, "Import" | The first run downloads the objects under the maintenance lock of the repository, so maintenance waits that long. | As built. Fix before heavy use |
| `removal.md`, "`purge`" | A repository that the scan opened loses its git copy at the purge and answers "try again" until the copy is built from the rows. Measured with 5,000 small commits: 7 s on SQLite, 12 s on PostgreSQL. | As built. Open |
| `removal.md`, "`purge`" | A push that runs during the purge can fail with a git message such as "unable to migrate objects" and not with "try again". Nothing moves, and a new push works. | Open, low |
| `removal.md`, "Step 3: the block" | Nothing expires in a pool while a removal is blocked or running, and no job `collect` runs for it. One that nobody starts or cancels keeps drafts, uploads and LFS objects for ever, and the drafts count against `open_drafts`. | As built. Open |
| `removal.md` with `import.md` | An uploaded bundle that waits for import is lost at a removal. | It must be sent again |
| `removal.md` with `servers.md` | A removal needs the base of the pool. A base file that is damaged in the bucket stops the removal until the operator puts it back from an older version. Reads stay blocked meanwhile. | Open |
| `removal.md`, "`purge`" | With `files` without `rev` every dropped file of the pool, and of every pool of the server that is gone, also of unrelated repositories, goes with all its versions. So a backup from before their collection, or from before such a repository ended, can lose harmless contents too. A restore keeps those that a pool of a file in `removals/` still has. Run in a review. | As the design says now. Open, low |
| `removal.md`, "`purge`", in a bucket | The removal reads every deleted version and every dropped file of the pool twice, for the record and at the purge. Not measured. | Open, low |
| `removal.md`, "Snapshots, backups and restore", in a bucket | A removal that runs again after a restore gives a token to each content whose file is gone, also when the file was lost by accident or is older than the 14 days of `unlink`. Nobody hears of it. A removal that goes on by itself stops at such a content until the operator puts the old version of the bucket back. It does not stop at one that came after it started, that it replaces whole, or that no path of the pool keeps: those get a token too. On a local disk it stops only where its scan reads the file: not at one that came after it started or is a target already, and not for `files` alone, which searches no content. | Open |
| `removal.md`, "Snapshots, backups and restore", in a bucket | A backup made in `copies` has bytes only as an LFS object. A file with the same bytes then comes at an erased path, and the first run wipes it. After the restore the removal goes on by itself, stops at that content at each try, and its repositories stay closed. Run with a test. | Open, low |
| `removal.md`, "Snapshots, backups and restore" | A backup made while a removal was in `switch` or later, restored after a later removal: the first goes on by itself and ends, also when the later one wiped a file that the first one made. It does not end if a content made before its start, and later than 60 s before its last search, was wiped by the later removal and, in a bucket, a path keeps it: its search reads that content and finds no file. Read in the code, not run. | Open |
| `removal.md`, "Snapshots, backups and restore" | When the server starts twice before a restored removal ends, a content with the text `erased <token>` can stay without an owner. It holds no removed text, but `tal verify` reports `unowned_content`, also after a collection. Seen with random tests in reviews, often in a bucket and several times on a local disk, also after one start. When its pool is empty, the job `collect` that should delete the pool then fails on a foreign key each time. A new content that a purge kept for another removal stays without an owner too if that one is then cancelled (read in the code, not run). | Open, low |
| `removal.md`, "Snapshots, backups and restore" | A backup that holds a blocked row of a half-made pool that is gone keeps the literal in `removals.request` after the restore, until an admin cancels that removal. The cancel clears it. Run in a review on both databases. | Open |
| `removal.md`, "Snapshots, backups and restore" | A backup from before a split and `files` without `rev`: if only the other repository later put the same bytes at the erased path, the restore erases them in both repositories, though the first run kept them in one. Seen with random tests in a review. | Open, low |
| `removal.md`, "Snapshots, backups and restore", in a bucket | A file that one removal masked, that was then collected and that a second removal wiped, comes back from a restore as `erased <token>`, not masked. Seen with random tests in a review. | As the design says now. Low |
| `removal.md`, "`purge`", with a restore | A removal with `files` without `rev` also deletes dropped files that hold nothing to remove. A restore then gives a token for such a file, unless a pool of a file in `removals/` still has its bytes. Seen with random tests in a review. | As the design says now. Low |
| `removal.md`, "Snapshots, backups and restore" | A server that starts while another one runs a removal in `copies` or `hold` could send it back to the scan, if a file in `removals/` has no row or its removal would run again. Read in the code, not run. | Open, low |
| `removal.md`, "Snapshots, backups and restore", in a bucket | A backup that was made in copies and restored later: `tal restore` counts one `content_bytes` fault for the new form of an upload, though `removal.md` says it counts none. The removal then ends and `tal verify` passes. Run in a review. | Open, low |
| `removal.md`, "Snapshots, backups and restore", in a bucket | `tal restore` counts `content_bytes` faults for a half-made pool that a removal dropped after the backup. Run in a review. | Open, low |
| `removal.md`, "Snapshots, backups and restore" | A record whose pool and repositories the backup does not know logs "it runs again" at each start, though nothing runs. It also makes each start run a removal in `copies` or `hold` again from the scan. Read in the code, not run. | Open, low |
| `removal.md`, "Snapshots, backups and restore" | A backup from before a fork with its own pool was deleted brings the fork back. The record of a removal that ran later does not name the fork: on a local disk its files return with their text, and in a bucket its rows can name files that the removal deleted. Run in a review, on a local disk and in a bucket. | Open |
| `removal.md`, "Snapshots, backups and restore", in a bucket | A file came during `copies` and the backup had the same bytes as an upload. After the restore the removal is done, but `tal verify` reports `content_bytes`: the file in `removals/` does not name the late target. Seen with random tests in a review. | Open, low |
| `removal.md`, "Snapshots, backups and restore", in a bucket | A later request names the bytes of a file that was masked before. After the restore the other pool shows a token in place of the masked file. Seen with random tests in a review. | Open, low |
| `removal.md`, "Snapshots, backups and restore" | Two splits that overlap can empty a pool. If the restored removals end before the job `collect` runs, removed text stays in the rows and files of that pool until `collect` and `unlink` have run. `collect` runs at the start of the server. Seen once with random tests in a review. | Open, low |
| `removal.md`, "Snapshots, backups and restore" | Two removals after a split, or one request with a literal and a path: a mask makes of one file the bytes that the path erases in the other pool. After a restore such a file can stay masked while `tal verify` reports `removed_content`: with a backup from after the split on a local disk and in a bucket, and with one from before it in a bucket when the path ran first. No removed text returns, and the removals end. Run with tests on both databases. | Open, low |
| `removal.md`, "Snapshots, backups and restore" | An old version of an erased path was collected before a removal with a literal and `files` without `rev`, and the same bytes stood at another path, where they were only masked. A restore brings the old version back masked, not erased. Seen with random tests in a review, on a local disk and in a bucket. | Open, low to medium |
| `removal.md`, "Snapshots, backups and restore" | The row of one pool was cancelled. After a restore of a backup from before the split, the row of the other pool covers both repositories. Seen with random tests in a review. | As the design says now. Low |
| `removal.md`, "Snapshots, backups and restore" | A removal masks a file in a fork, and another one takes the same file whole in the other pool. After a restore of a backup from before the split the masked file of the fork is erased too, and the commits that hold it get other git ids. The same happens to another file of the fork whose masked form has the bytes of a file that goes whole later. | As the design says now. Low |
| `removal.md`, "Snapshots, backups and restore", in a bucket | No split. A removal takes a file whole, and the mask of a second one makes the same bytes of another file. After the restore both end and the text is as the first run made it, but `tal verify` keeps a `removed_content` fault: the first one also takes along the file that the second wiped, and so keeps the bytes that it erases. Run with a test on both databases. | Open, low |
| `removal.md`, "`copies`" | A mask makes the bytes of a file that the same request names, and the file stays masked, without a restore. Seen in some runs of one random test in a review, not examined. | Open |
| `removal.md`, "Snapshots, backups and restore" | After a restore of a backup from before a split, over a data directory that still has `git/`, the git copy of one repository can keep ids that the other removal replaced. `tal verify` then reports `no_retired`. No removed text was in it in the fixed test, on both databases. If the row of the other pool was cancelled, random runs in a review show that this copy can still hold the text, which the first run had kept there on purpose. | Open, low |
| `removal.md`, "Snapshots, backups and restore", in a bucket | The rows of two pools were cancelled, and the backup is from after a split whose job `collect` had not run. A file then gets the mask of the other pool. No removed text returns. Seen with one random timeline in a review, on SQLite. | Open, low |
| `removal.md`, "Snapshots, backups and restore", in a bucket | For each lost dropped content that no file in `removals/` names, the restore lists the files of every pool once. Read in the code, cost not measured. | Open, low |
| `removal.md`, "`purge`", in a bucket | To find the files of pools that are gone, the purge and the record list the versions of the contents of all pools at once, and keep the list in memory. Not measured. | Marked `shortcut:` in the code |
| `removal.md`, "Snapshots, backups and restore" | Each removal that runs again checks the files of all later ones before the server answers: about 2,900 requests for 8 removals of 20 files. Estimated, not measured. | Open, low |
| `removal.md`, "Snapshots, backups and restore" | `tal verify` before the first start after `tal restore` reports the files that a removal wiped as `content_bytes`. `tal restore` itself does not. Read in the code, not run. | Open, low |
| `removal.md`, "`copies`" | Where a mask and the bytes beside it make a removed text again, or a literal spans the end of the header of a tail, the edit in `removals/` can hold a whole changed line, with text that a later removal takes out. If a literal of several lines is in the same message, it can hold all from the first to the last change, also lines that did not change. Read in the code, not run. | Open, low |
| `removal.md`, "`copies`" | A mask is in `removals/` as it was given. One that holds a text of a later removal keeps it there. | Open, low |
| `removal.md`, "`copies`" | A file in `removals/` of a build before 2026-12-30 can hold new tails and the reason, and its offsets count the signature of a tail. Nothing was released with it. | No change |
| `removal.md`, "When things fail", in a bucket | Refused bytes are deleted after the answer is known. A server that stops in between, or a put that arrives after its caller gave up, leaves a file without a row. The sweep deletes its name and the bucket keeps the version. Read in the code, not run. | Open, low |
| `removal.md`, "Building one directory", on a local disk | A review saw a removal fail at `fsck` with a missing alternate after the files of a base were lost. The tests of the repair could not make it happen on a disk. | Not reproduced |
| `servers.md`, "Snapshots" | A copy with nothing new is looked at again after an hour, so 1,000 new changesets hardly ever make a snapshot earlier. Read in the code, not run. | Open, low |
| `servers.md`, "Start" | A server with a bucket does not start while the bucket is away. Read in the code, not run. | Open, low |
| `quality.md`, databases | The design names PostgreSQL 16. The tests ran on PostgreSQL 19.0 too: all packages, without the race detector, at commit 4f4abea. | No change |

## Settled in the code

| Where | Problem | The code now |
|---|---|---|
| `storage.md`, "Database settings" | Without statistics PostgreSQL still reorders joins: 145 ms for each chain. | `join_collapse_limit = 1` in `advance` and `release` |
| `storage.md`, "Schema upgrades" | Waiting in `pg_advisory_lock` can block `CREATE INDEX CONCURRENTLY`. Reasoned, not reproduced. | Asks again with `pg_try_advisory_lock` |
| `storage.md`, "When things fail" | A busy SQLite is retried, so `unavailable` comes after about 60 s, not 10. | As built |
| `servers.md`, "Settings" | `attr.tree` for all git programs hides attributes from `check-attr`. | The attribute check runs without these settings |
| `large-files.md`, "Attributes" | One shared empty repository needs a directory that the function does not get. | One for each call |
| `large-files.md`, "Attributes" | A failure of git counts as `invalid`, also when the disk is full. | As the design says |
| `access.md`, signatures | `x/crypto/ssh` is said to be there already, but it is not in `go.mod`. | The standard library |
| `quality.md`, `client` | The design does not say what the package has besides the operations. | Uploads, `raw` (a `rev` is needed), `archive`, the upload of a bundle and `Do` for other routes. No method repeats a call. Events are the calls of `events` with `wait_s`. |
| `quality.md`, `client` | Go gives `null` for a forgotten field. For `scope` of `token_create` that is a token without limits, for `to` of `ref_set` it deletes the branch, and for `parent_id` of `changeset_create` it begins a new root, which `writing.md` wants no caller to do by accident. | The package refuses a nil `Scope` without `FullScope`, a nil `To` without `Delete` and a nil `ParentID` without `Root`. A nil `Scope` of `ssh_key_add` adds no limit to the key, as on the wire; the field says so |
| `quality.md`, `client` | `encoding/json` sends U+FFFD for a byte that is no UTF-8, before the server can refuse it (`writing.md`). | The package sends nothing then. `tal` checks its JSON files too |
| `writing.md`, "Uploads" | A client that stops at `Content-Length` cuts a longer content and reports success. | The package fails the call. Content must end after its size; a `Read` that blocks holds the call. A failure of the content is returned in place of the closed connection of HTTP/1 |
| `quality.md`, "What is promised" | `tools/compat.sh` compares answers, `client` and `internal.proto` with the last release. | Not built |
| `servers.md`, "Put to a bucket" | A 412 for a `contents/` name was said to be impossible. It happens when the answer of the first try is lost. | Success, as for `git/` |
| `servers.md`, "Making one" | The files of a pack other than `.pack` can change under their name, so a hash of an earlier row may be old. | Only the hash of a `.pack` is reused |
| `servers.md`, "Snapshots" | The packs of a fork lack what its base holds. With no base they would pass for complete. | The snapshot is skipped, and the rows stand in |
| `storage.md`, "Split" | "In a bucket, copy" inside the batch would keep a transaction and its locks open for the time of the copies. | The batch rolls back, copies, and runs again |
| `removal.md`, "`purge`" | A base row can keep an older `removal_no`, so the old number is not a prefix that can be deleted as a whole. | All versions of the files that no row names, except under the present number |
