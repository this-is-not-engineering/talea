# Repositories, forks and placement

Designed on 2026-12-27, after the project owner asked that the repository model be part of the design from day one. The first draft was reviewed the same day by an agent told to break it: it found three blockers and nine major faults in this file and in `interfaces.md`. This text has the fixes; the fixes were not reviewed again. Nothing is built. `[P]` marks a probe on git 2.43.0.

## Model

- A **repository** is a row: a permanent random id, an owner name, a name, a visibility, a default branch, and the repository it was forked from. Tools and URLs use `owner/name`; everything inside uses the id, so a rename changes one row.
- Branches, tags, rules, rights, drafts, checks and events carry a repository id, and so does every query.
- A repository and its forks form a **pool**. Changesets, trees, file contents and the map to git ids are stored once per pool. Pools share nothing, not even equal file contents.
- A **draft** is a row of its own: repository, changeset, creator, expiry. Two forks may hold the same changeset as a draft, and one expiring does not touch the other. A changeset is deleted from the pool when no repository reaches it and no draft names it.

## Who may read what

**A repository shows only what its own branches and tags reach, and its own drafts.** This holds for the tool API and for git.

- A changeset id is accepted when it is a draft of this repository or an ancestor of one of its tips.
- Every parent of a new or pushed changeset must itself be readable in this repository, or arrive in the same request. Otherwise a caller could name a private commit of another fork as the parent and read it through their own draft.
- File contents are read by revision and path: `/v1/repos/<owner>/<name>/raw/<rev>/<path>`. The bare hash of a file is never enough. The hash is the `ETag`, so caches work.
- A changeset may refer to file contents only if the caller uploaded those bytes to this repository or a readable parent holds them. An upload always takes the full bytes and never answers that they are there already.
- An unreadable repository or id gives `not_found`, like an unknown one. `denied` is only for something the caller can read.
- A git client may also ask for a tree or a file, as a partial clone does. Such an id is accepted only when a branch or tag of this repository reaches it. Git serves a deleted branch's file by its id otherwise `[P]`. The test would use git's reachability bitmaps and its cost is measured in step 2. If it is too high, partial clone is turned off and the check stays.

## Forks

- `repo_fork` adds one repository row and one row per branch and tag. No changeset is copied.
- A change moves from a fork to its source by `land`: the caller names a changeset of the fork and a branch of the source, and needs read on the one and write on the other. It works only inside a pool.
- A fork is never more visible than its source. A change of visibility first moves the repository to a pool of its own, and copies only what its branches, tags and drafts reach. Forks left behind keep their data and visibility and are no longer its forks; the caller sees the list before confirming. Making a source private does not take back what public forks show.

**The git side.** The git copies of a pool never borrow objects from each other. At the first fork the server writes a **base**: a git directory without refs that holds what the source's branches and tags reached at that moment. The source and every fork borrow from it through git's alternates. A base is never added to and never pruned, and is rebuilt only to remove a secret. Later commits stay in the copy of the repository that received them.

Why not simply borrow from the source, which is the obvious design:

| Tried `[P]` | Fork borrows from the source's live copy | Both borrow from a frozen base |
|---|---|---|
| A push to the fork shows the source's later private commit ids (`.have`) | Yes | No |
| A hand-made commit with a private commit as its parent is accepted, and a normal fetch then returns the private file | Yes, even with strict checks | No: the push is refused |
| The source drops commits and prunes | The fork breaks: `broken link` | Not possible: nobody prunes the base |

A fork that borrowed everything took 128 KiB beside a source of 8 MiB `[P]`. A fork made long after the base stores the difference.

- Deleting a repository deletes its rows, drafts and own git copy. The base stays while a fork uses it.
- Removing a secret from a pool is an operator's right, because it changes git ids in every repository that holds the secret. All their git endpoints answer 503 meanwhile, and each gets its own list of old and new ids. A pool records the pool it was split from, so that the removal covers both.

## Many repositories, and several servers

- Each repository has a **home**: the server that holds its git copy. The row holds the server's name, an epoch and an expiry. A server that is home to any repository of a pool also holds a copy of the pool's base, which never changes and comes from object storage.
- Every write, a land or a push, runs on the home. Another server forwards it. So the server that moves the branch is always the one that updates the git copy, in the order given in `git-compat.md`.
- Every transaction of a home locks the repository row and checks the epoch: branch moves, event numbers, registering a snapshot, removing a secret. A takeover raises the epoch under the same lock. A server that lost its role can therefore change nothing late.
- Snapshots of the git copy are never overwritten. Each has its own name and a row with repository, epoch, position and secret-removal number. A restore uses only a registered one whose secret-removal number is current; otherwise a snapshot could bring a removed secret back.
- A server whose lease has expired stops its git processes, updates no copy, and discards its copy before it becomes home again.
- Reads through the tool API are served by any server, from PostgreSQL and object storage. Git reads go to the home.
- When a home is lost, its lease expires, another server takes the repository, restores the latest snapshot and adds what the rows have since. Git clients and writers get a request to retry meanwhile; tool reads go on.
- One server with SQLite is the same design with one home. The columns exist from step 1, and several servers come in step 6.
- Read copies of a repository on further servers, for more git reads than one server can serve, are not designed.

## Large repositories

The cost of a commit follows the change and not the repository. What grows with a repository is the import, the git copy and its repack, and the checkout. Partial and sparse clones come from git's own programs; the `tal` checkout client avoids the clone. Nothing above 12 MiB was measured, so step 3 imports a large public repository as well as one of ours.

## Not checked

- The cost of asking whether an id is reachable, on a long history with many branches. The usual answers are generation numbers and bitmaps.
- The home and epoch design in running code, response times as a leak, and deltas in a push that name private objects.
- Git versions other than 2.43.
