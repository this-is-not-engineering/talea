# Checkout client and the local MCP process

`tal checkout` puts the files of one changeset into a directory, and `tal commit` makes a draft from the changes there. `tal mcp` is a small local process that gives an agent the server's tools and three tools for such a directory. **Main decision: do not start with this client.** Stock git with a shallow, partial, sparse clone is almost as good for most repositories. This file says which measurement would start the work, and then designs the whole client, so that nobody has to design it under pressure.

`[P]` marks a claim that was probed. The last section says how.

## Decisions

| Decision | Why | Alternative refused |
|---|---|---|
| The advice for a large repository is stock git: `git clone --depth 1 --filter=blob:none --sparse`. The client is built only after the gate below. | Measured: git needs 0.8 to 2.0 s where our client needs 0.4 to 0.9 s, and git is already installed `[P]`. | Build it because the plan has a step for it. |
| A working copy also has a small `.git` that `tal` writes and stock git reads. No git command can commit there. | Go stamps versions, `rg` reads ignore rules, editors show changes, agents run `git diff`. All of this works `[P]`. | No `.git`: these tools fail or see nothing. A full git repository beside ours: two owners of one state. |
| Our own state is one SQLite file, `.git/tal/wc.db`. It is also the lock. | SQLite is in the binary. Every tool already ignores `.git`, and no repository path can have that name. | A new directory `.tal`: a new reserved name, and every tool would show it. |
| Fetch has two calls: one list of files, then batches of up to 2,000 files as a tar. Each names a revision and paths. | 4,882 files in 8 requests `[P]`. The server checks one revision, not 4,882 hashes. | A request for each file. Fetch by hash: `repositories.md` forbids it. |
| All contents are on the local disk before the first file changes. | A broken connection never leaves half a directory. | Write while the bytes arrive. |
| Many working copies share a cache of git objects. Files are always copies. | An edit in place through a hard link changed the cache and all other copies `[P]`. | Hard links, also with mode 0444. |
| A move to another changeset never skips an edited file. It merges on the server, or changes nothing. | A skipped file with a new base silently takes back the work of others at the next commit. | Skip and warn. |
| No conflict markers in files. A conflict is solved on the server, on a draft. | The working copy has no "half merged" state, and people and agents use one way. | Markers, and a state machine for them. |
| A plain scan of times and sizes finds changes. | 15 ms for 4,882 files, 145 ms for 100,000 `[P]`. | A background process that watches. |
| No FUSE, no NFS. | Containers of agents often lack the device and the rights. `rg` reads every file anyway. | A virtual file system. |
| `tal mcp` forwards all server tools unchanged and adds `wc_checkout`, `wc_status`, `wc_commit`. | A newer server shows its new tools at once `[P]`. | A second implementation of each tool. |

## When to build it

### What was measured

Round trip 40 ms. Median of three runs. "Cold" is an empty cache, "warm" a cache that another working copy filled. `[P]` for all numbers.

| Repository | Way | Time | Client CPU | Requests | Bytes received | Server CPU |
|---|---|---|---|---|---|---|
| git, all 4,882 files, 52 MB | `git clone --depth 1` | 2.2 s | 0.9 s | 3 | 13.8 MB | 2.3 s |
| | client, cold | 1.5 s | 2.0 s | 8 | 16.4 MB | 0.65 s |
| | client, warm | 0.5 s | 0.7 s | 1 | 0.33 MB | 0.02 s |
| git, 3 directories, 2,262 files | git, shallow + partial + sparse | 1.9 s | 0.45 s | 5 | 6.6 MB | 2.5 s |
| | client, cold | 0.7 s | 0.85 s | 4 | 7.3 MB | 0.28 s |
| consul, all 11,581 files, 80 MB | `git clone --depth 1` | 1.9 s | 1.4 s | 3 | 25.5 MB | 0.7 s |
| | client, cold | 2.3 s | 3.0 s | 10 | 27.9 MB | 0.75 s |
| consul, 3 directories | git, shallow + partial + sparse | 1.2 s | 0.5 s | 5 | 6.6 MB | 0.85 s |
| | client, cold | 0.85 s | 1.1 s | 5 | 7.0 MB | 0.35 s |
| made up, 100,000 files | `git clone --depth 1` | 5.5 s | 5.0 s | 3 | 56.6 MB | 0.8 s |
| | client, cold | 10.9 s | 18.9 s | 51 | 60.0 MB | 4.5 s |
| made up, 1,100 of 100,000 files | git, shallow + partial + sparse | 0.8 s | 0.4 s | 5 | 3.5 MB | 0.19 s |
| | client, cold | 0.35 s | 0.24 s | 2 | 0.7 MB | 0.12 s |

The client's rows use gzip. Its server CPU does not include the database and the access check, so it is too low. The git server had bitmaps and no pack cache. With the pack cache of `servers.md`, a repeated git checkout costs about 0.3 s of CPU.

**Update by 20 commits:**

| Way | git: time, bytes | consul: time, bytes |
|---|---|---|
| shallow clone, `git fetch --depth 1` | 2.2 s, 14.0 MB | 2.3 s, 25.6 MB |
| clone with all history, `--filter=blob:none` | 0.8 s, 0.8 MB | 0.7 s, 0.8 MB |
| client | 0.3 s, 0.7 MB | 0.4 s, 0.6 MB |

The second way pays once: 128 MB for git and 55 MB for consul. A second directory with `git worktree add` took 0.4 s and no network.

### What this means

**Git is enough** for a person who keeps a clone for weeks: use `--filter=blob:none`, with `--sparse` or Scalar if there are many files. It is also enough for many directories on one machine (`git worktree add`), for drafts (`git fetch origin refs/changes/…` from step 5, see `merging.md`), and for CI, which uses the tar stream of `proposal-ci.md`.

**The client is better** in these cases only:

- Many fresh machines take a few directories of a repository with a very large number of files. Git downloads every directory listing of the commit, also with `--filter=tree:0` `[P]`, and keeps an index of all files. That was 3.5 MB for 100,000 files, so about 35 MB for a million (calculated).
- The server is limited by the processor time of `git upload-pack`. Any server can answer the client from the store. Git needs the home or a read copy.
- Fresh containers share a warm cache directory.
- The machine has no git.

The client needs about twice the processor time of git on the user's side. It is not faster for a complete checkout of a very large tree.

### The gate

At the start of step 6, build the client if one of these is true for one week. CI jobs do not count.

1. `git upload-pack` for shallow clones and fetches uses more than half of a home's processor time, with the pack cache on.
2. For our largest repository and the directories that one team uses, the git command above takes more than 30 s, and a prototype of this file takes less than half of that.
3. The median agent session waits more than 5 s for `git clone`, and a prototype with a warm cache takes less than half of that.

If none is true, build only `tal mcp` without the `wc_` tools, and look again after a year. Expected size of the client: about 2,500 lines with tests. The client half of the probe has about 1,000.

Nothing here is the only way to do something. A person or an agent can always use a git clone, `git push` and the server's tools.

## Data

### On disk

```
app/                              the files, in the chosen directories
app/.git/                         written by tal, read by stock git
    HEAD                          the real git commit id, detached
    index  shallow  config  objects/  hooks/reference-transaction
    refs/replace/<root tree id>   only when directories were chosen
    objects/info/alternates       path of the shared cache
    tal/wc.db                     our state and our lock
    tal/tmp/                      new files before their rename
    tal/now                       tells the time of this file system
<user cache directory>/tal/       mode 0700, one for each system account
    objects/ab/cdef…              file contents as loose git objects
    lfs/ab/cdef…                  LFS objects, plain bytes, named by SHA-256
    tmp/
```

The user cache directory is `os.UserCacheDir()`. Everything in `wc.db` is relative to the working copy, and no inode number is stored. So `cp -a --reflink=auto app app2` makes a second working copy `[P]`. On XFS this took 0.15 s and 3 MB for 52 MB of files.

### `wc.db`

SQLite through `modernc.org/sqlite`, with `journal_mode=DELETE`, `synchronous=FULL`, `locking_mode=EXCLUSIVE`, `busy_timeout=5000`, `trusted_schema=OFF`. Not WAL: one file is easier to copy. Each command, also `tal status`, starts with `BEGIN EXCLUSIVE; COMMIT` and keeps its connection to the end. A second process then gets `SQLITE_BUSY`, and after `kill -9` the lock is free `[P]`.

```sql
CREATE TABLE wc (
  one       INTEGER PRIMARY KEY CHECK (one = 1),
  format    INTEGER NOT NULL,             -- 1; another number is refused
  server    TEXT    NOT NULL,             -- https://talea.example
  repo      TEXT    NOT NULL,             -- acme/app
  rev       TEXT    NOT NULL,             -- the branch or tag that the user named last; an id only if nothing else was ever named
  base      BLOB    CHECK (length(base) = 32),       -- the files stand on this changeset
  moving_to BLOB    CHECK (length(moving_to) = 32),  -- a move is not finished
  moving_rev TEXT,
  git_id    BLOB    CHECK (length(git_id) = 20),     -- what tal last wrote to HEAD
  git_old   INTEGER NOT NULL DEFAULT 0    -- 1: .git must be written again
) STRICT;                                 -- base NULL: the first checkout did not finish

CREATE TABLE dirs (path BLOB PRIMARY KEY) STRICT, WITHOUT ROWID;   -- no row: all files

CREATE TABLE files (
  path       BLOB PRIMARY KEY,
  mode       INTEGER NOT NULL,            -- 1 file, 2 executable, 3 link, 4 submodule
  content_id BLOB,                        -- in the base; NULL for a submodule
  git_id     BLOB    NOT NULL,
  size       INTEGER NOT NULL,
  conv       INTEGER NOT NULL DEFAULT 0,  -- 1 text, 2 text=auto; plus 4: write CRLF
  lfs_oid    BLOB,                        -- the object that is on disk in place of the pointer
  lfs_size   INTEGER,
  absent     INTEGER NOT NULL DEFAULT 0,  -- not written by tal: 1 name impossible here, 2 blocked, 3 no LFS object
  disk_id    BLOB,                        -- SHA-256 of what was last read from disk, in store form
  dsize INTEGER, mtime INTEGER, ctime INTEGER, checked INTEGER   -- nanoseconds
) STRICT, WITHOUT ROWID;

CREATE TABLE pending (                    -- what the present move still writes
  path BLOB PRIMARY KEY,
  mode INTEGER NOT NULL,                  -- 0: delete
  content_id BLOB, git_id BLOB, size INTEGER, conv INTEGER, lfs_oid BLOB, lfs_size INTEGER, absent INTEGER,
  was      BLOB,                          -- disk_id when the move was planned; NULL: nothing was there
  merged   BLOB                           -- git id of a merged content in .git/objects; NULL: write the new content
) STRICT, WITHOUT ROWID;
```

A file is **clean** if `disk_id` equals `lfs_oid`, or `content_id` when there is no `lfs_oid`, and the executable bit agrees with `mode`. "Store form" means after `toStored` of `large-files.md`; it matters only when `conv` is not 0. With 100,000 files the database had 19.5 MB `[P]`.

### Go types

```go
type Entry struct {
	Path    []byte
	Mode    uint8
	Content [32]byte
	Git     [20]byte
	Size    int64
	Conv    uint8
	LFS     *struct{ OID [32]byte; Size int64; Available bool }
}

type Conflict struct{ Path, Kind string } // plus the hunks of merging.md, passed on unread

// move brings the working copy to one changeset. Checkout, update, switch, commit and land all end here.
func (w *WC) move(ctx context.Context, rev string, dirs [][]byte) (Moved, error)

type Moved struct {
	Base, Rev                 string
	Written, Deleted, Merged  int
	Kept    []string // files that got the name <path>.mine
	Absent  []string
}
```

## Operations

### New on the server

| Name | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `tree_list` | `GET /v1/repos/<o>/<n>/tree/<rev>?dir=…&base=<changeset>` | stream of lines, below | `read` | `not_found`, `invalid` | 6 | no: for programs |
| `file_batch` | `POST /v1/repos/<o>/<n>/files/<rev>`, body `{"paths":[…],"lfs":false}`, 1 to 2,000 paths, body at most 4 MiB | tar, below | `read` | the same, `too_large` | 6 | no |
| `blob_batch` | `POST /v1/repos/<o>/<n>/blobs`, a tar of 1 to 2,000 files, at most 16 MiB | `items[]`: `{content_id, git_id, size}` in the same order | `write` | `invalid`, `too_large`, `rate_limited` | 6 | no |

`blob_batch` exists because an agent has 300 calls a minute, and one `PUT` for each file would use them up. Like the single `PUT`, it never says that the server had a content already.

### On the client

None of these are server operations, so they have no `/v1` call.

| Command | Tool of `tal mcp` | Does |
|---|---|---|
| `tal checkout <owner/name> [<rev>] [--dir D]… <target>` | `wc_checkout(dir, repo, rev?, dirs?)` | A new working copy. `target` must not exist or must be empty. |
| `tal checkout [<rev>] [--dir D]…` inside one | `wc_checkout(dir, rev?, dirs?)` | Moves it. Without `rev`: to the newest state of the branch. `--dir` replaces the list of directories, `--dir .` means all. |
| `tal status` | `wc_status(dir, cursor?)` | Base, branch, directories, changed files. No network. |
| `tal commit -m <text> [--allow-secret P]… [<path>…]` | `wc_commit(dir, message, paths?)` | A draft on the base. The working copy then stands on it. |
| `tal restore <path>…` | no: rare, and it deletes work | The base version again. |
| `tal diff` inside one, without revisions | no: `git diff` works | Text difference to the base. |

- The rights are those of the server calls behind each command: `read`, and `write` for a commit or a merge.
- Inside a working copy, `repo` of every other `tal` command defaults to its repository.
- There are no local branches, no staging, no stash and no local history. A draft on the server takes their place.

Errors of the client use the fixed codes: `conflict`; `denied`; `invalid` for a bad path, a secret or a foreign directory; `unavailable` for the lock, the network and a full disk.

## The wire

### `tree_list`

`application/x-ndjson`, gzip if the client accepts it. Paths are written with `pathOut` of `reading.md`, in byte order.

```
{"changeset_id":"91bc…","git_id":"cb26…","git_tree_id":"4b82…","git_commit":"dHJlZSA0Yjgy…","delta":true,"contains_base":true}
{"p":"cmd/app/main.go","m":1,"c":"3f2a…","g":"1f7a…","s":4120}
{"p":"build.bat","m":1,"c":"77aa…","g":"99e1…","s":311,"v":5}
{"p":"logo.psd","m":1,"c":"c0d1…","g":"8a0b…","s":131,"lfs":{"oid":"5d9e…","size":73400320,"available":true}}
{"p":"old.go","m":0}
{"end":true,"count":4}
```

1. `dir` may stand up to 100 times. The answer has all files below each `dir`, and the files directly in the root and in each parent of a `dir`. These are the rules of git's cone mode. Without `dir` it has all files. A `dir` that does not exist is `not_found`.
2. With a `base` that the caller can read, `delta` is true and the answer has only the differences, with `m: 0` for a deleted path. If a `.gitattributes` differs, files whose `v` changed are in it too. If `base` is unreadable or gone, `delta` is false and the answer is complete. This is not an error.
3. `v` is `conv` of the table, from `git check-attr` on the server, because the client may have no git. `git_commit` is the commit object in base64.
4. A stream without the last line, or with a wrong `count`, is broken. The client uses nothing of it and asks again.

A complete list of 4,882 files had 0.33 MB with zstd `[P]`.

### `file_batch`

A tar as in Go's `archive/tar`. The entry name is the index in `paths`, as decimal digits, so no path from the server is used as a file name. The order is that of `paths`. A path that cannot be read gives an empty entry with the PAX record `TALEA.error` = `blocked`, `no_object` or `unavailable`. A link gives its target as a file. If the server fails in the middle, it breaks the connection and never ends the tar normally.

**Client rules**

1. Needed contents: those of the list that are neither in the cache nor already on the disk. Each content id once, with one path that has it.
2. Above 8 MiB, and every LFS object: `raw/<rev>/<path>`, with `?lfs=true` for the object. Write to `tmp/<id>.part` in the cache. After a break continue with `Range: bytes=<n>-` and `If-Range: <ETag>`; on 200 start again.
3. The others: batches of at most 2,000 paths and 8 MiB, in list order, 4 at a time. 100,000 files took 9.6 s in batches of 200, 6.5 s in batches of 2,000 and 6.0 s in batches of 5,000 `[P]`.
4. For each entry: at most `s` bytes are read, then size and SHA-256 must be equal to the list. Then store it. Anything else is an error, and the client throws the bytes away.
5. `<rev>` is always the `changeset_id` of the list. A batch is never asked with a branch name.
6. Resume means: ask again for what the cache still lacks.
7. 429 and 503: wait as `Retry-After` says. Other network errors: 5 tries with growing pauses.

Compression is gzip, which is in the standard library. zstd saved 8 to 14 % of the bytes `[P]`. The server can add it later through `Accept-Encoding` without a change here.

## The shared cache

It is a git object directory. The name of a content is its git blob id, and `alternates` lets stock git read it.

- **Write**: compress with zlib level 1 into `tmp/`, then rename. The zlib writers and readers must come from a `sync.Pool`; without it 4,878 files took 4 to 7 s and with it 0.9 s `[P]`.
- **Read**: inflate and check size and SHA-256, **every time**. On a mismatch delete the object and fetch it again. So a damaged cache costs time and never gives wrong files, and the SHA-1 name is not trusted.
- **LFS objects** are plain files. `io.Copy` shares the disk blocks by itself on XFS and btrfs `[P]`.
- **Not writable** (a read-only container): use the `.git/objects` of the working copy.
- **Cleaning**: once a day at the end of a checkout, delete objects that were not used for 30 days. A checkout sets the time of each object it uses, if that time is older than a day. No size limit: a full disk is an error with a clear text. If git later misses an object, `tal checkout` without a change of revision fetches it again.

**Why files are copies.** Measured with 4,878 files, 52 MB:

| Way | CPU | An edit in place (`>>`, Python's `open("w")`, `truncate`) |
|---|---|---|
| hard link to a plain cache | 0.03 to 0.07 s | changes the cache and every other copy `[P]` |
| plain cache, `io.Copy` | 0.11 to 0.15 s | safe |
| compressed cache, checked | 0.8 to 1.1 s | safe |

`sed -i` and `perl -pi` replace the file and are harmless `[P]`. Mode 0444 stops another user but not root, and agents often run as root `[P]`. The compressed cache takes half of the space, and git can read it.

Do not give one writable cache to agents that must not see each other's code. The cache does not know rights: every process of that system account can read it.

## Algorithms

### Open a directory

`os.Root` keeps every operation inside the working copy, but it **follows links that stay inside**. With a link `in -> .git`, a write to `in/hooks/post-checkout` created a git hook, also with `O_NOFOLLOW` `[P]`. So:

1. Check the path with the validator of `format.md`. The client does this itself for every path from the server.
2. `openDir(root, dir)`: for each part, `Lstat` must say directory. Then `OpenRoot(part)`, then `os.SameFile` of both must be true. A link or a change in between is an error.
3. All file operations use a name without `/` in that sub-root. New files: `O_CREATE|O_EXCL`. Replacements: a new file in `.git/tal/tmp`, then rename. A rename over a link replaces the link and not its target `[P]`.
4. Reading for a commit: `Lstat`, open, `Stat` of the open file, `os.SameFile`. Links are read with `Readlink`. In 973,000 attempts to read a file that another process kept replacing by a link to `.env`, the content of `.env` never came back `[P]`.

### Find changes (`scan`)

1. Write one byte to `.git/tal/now`. Its `mtime` is `now`: the clock and the precision of this file system.
2. Walk the chosen directories. Do not enter `.git`. In a directory that holds another `.git`, look only at paths that have a row. A directory that cannot be read is an error (`unavailable`), never a deletion.
3. For each path with a row: if size, `mtime` and `ctime` equal the row, **and** `mtime` and `ctime` are smaller than `checked`, then `disk_id` is still right. Otherwise read the file, compute `disk_id`, and write the row with the new times and `checked = now`.
4. A path without a row is untracked, or ignored if a rule says so. A row without a file is deleted, unless `absent` is not 0. A file at a row with `absent` 2 or 3 is a change by the user. At a row with `absent` 1 the disk is not looked at.
5. If a directory was replaced by a link, its files count as deleted and the link as untracked. The scan does not go through it.
6. A row with mode 4 is clean if a directory is there. Its inside is not looked at.

Rule 3 is git's rule for files changed in the same tick, without a fixed number of seconds. A rule with 2 s read all files again after each checkout. This one reads only the files of the last tick, 0 to 39 in the probe `[P]`. An edit with equal size and a restored `mtime` is found through `ctime` `[P]`. Windows has no `ctime`: 0 is stored, and such an edit is missed there, as with git.

**Ignore rules**: the `.gitignore` files of the working copy and `.git/info/exclude`. The user's global file is not read, so that an agent and a person see the same. The matcher has 137 lines and agreed with `git check-ignore` on 12,021 random paths `[P]`. Two traps: `?` and `[…]` match one byte and not one character, and `***/` means the same as `**/`. A tracked file is never ignored.

**Executable bit**: only the owner's bit counts. On Windows the mode of the row stays. A new file there gets mode 1.

### Move to a changeset (`move`)

1. Take the lock. If `base` is NULL, stop: "This checkout did not finish. Delete the directory and start again; the downloaded contents are in the cache." If `moving_to` is set, first do steps 8 to 11 for it.
2. `scan`. Save the refreshed rows.
3. **Target.** With a `rev`, ask `tree_list` for it. Without one, ask for the stored `rev`. If that is a branch and `contains_base` is false, the base is a draft that has not landed: call `changeset_combine(how=rebase, source=base, onto=<branch>)` and take its `head`. A conflict there is the answer, and nothing changes. With an explicit `rev`, a draft that has not landed is left behind; it stays on the server, and the answer names it.
4. List with `base`, or complete if the directories change. In a complete list, a row that is missing in it means deletion.
5. **Compare** for each listed path. R is the row, D the disk, N the new entry. D comes from the names that the scan read, compared byte by byte, not from `Lstat`: where case is ignored, `Lstat("readme")` finds `README`.

| Case | Action |
|---|---|
| R has `absent = 1` | the disk is not looked at; a deletion changes only the row; a new N is tried like a new path |
| D is N | row only |
| D is R, clean | write N or delete |
| no row, and D does not exist | write N |
| no row, D is an untracked file or directory, also an ignored one | blocked, kind `untracked` |
| D differs from R, and N is R apart from `conv` | keep D, row only |
| D differs from R, and N differs from R | both changed |
| row outside of the new directories, D clean / not clean | delete / blocked, kind `outside` |

   A parent of N that is now a file or a link on the disk is `untracked` too. If anything is blocked, stop with `conflict` and the paths. Nothing was written.
6. **Both changed.** Check these files for secrets as in a commit. Upload them and call `changeset_create(parent=base, files=<only these>)`, then `changeset_combine(how=rebase, source=<that draft>, since=base, onto=<target>)`. On success read these paths at `head`: that text and mode go to the disk, and the row gets N. The file stays "changed", with only the user's edit in it. On a conflict stop: nothing was written, and the answer has the hunks and the way out below. The helper draft expires like every draft. Without the right `write` the answer is `denied`: "Commit needs write. Copy your changes away, or restore the files."
7. Fetch all contents. Write merged texts into `.git/objects`. On Linux call `syncfs` for the working copy; elsewhere `fsync` these files. Then one transaction: rows of `pending`, `moving_to`, `moving_rev`, `dirs`. The cache needs no `fsync`: what is lost or damaged there is fetched again.
8. **Apply** `pending`, deletions first, links last. For each path open the directory and read what is there now:
   - It is the wanted state: nothing to do.
   - It equals `was`: delete it, or rename the new file over it.
   - It is something else, so somebody edited it after step 5: copy it to `<path>.mine` (`O_EXCL`; then `.mine-2` and so on), `fsync`, then write. Report it. No work is lost, and no old text stays under the new base.
   - A name that cannot exist here, or `O_EXCL` fails because another path has the same name in this file system: `absent = 1`, report.
   After a deletion remove empty parents, but never a chosen directory.
9. `syncfs`, or `fsync` for each file and directory. It took 50 to 460 ms `[P]`. Without it, a power failure could leave empty files that look like edits.
10. One transaction: the rows with new times, `base = moving_to`, `rev`, delete `pending`, `git_old = 1`.
11. Write `.git` again, then `git_old = 0`.

**First checkout**: the same without steps 2, 5 and 6 and without `pending`, one worker for each processor and directory, links last. `base` stays NULL until step 10.

**What is written**: a regular file with mode 0666 or 0777 minus the umask, never setuid. With `conv` + 4, `\n` becomes `\r\n` in a text without `\r`. Other filters never run, and there is no `core.autocrlf`. In the probe this was the only difference to a git checkout: three `.bat` files with `eol=crlf`. A submodule is an empty directory. An LFS file is the object. If the object is missing, no file is written, and the row gets `absent = 3`.

### Commit

1. Lock, finish a move, `scan`.
2. **Choose.** Without paths: all changed and deleted files with a row. Untracked files are **not** taken, and the answer lists them. With paths: exactly these; a directory means everything below it. An untracked file is committed only if it is named or lies below a named directory. An ignored file only if it is named itself.
3. Never a deletion of a row with `absent` 1, 2 or 3.
4. **Secrets**, below. Any hit stops the commit.
5. Nothing chosen: answer the base id and `"nothing": true`.
6. Read each file as described above. If size or `mtime` changed while reading, read again, at most 3 times, then `unavailable`: "the file changes all the time". The bytes that were checked for secrets are the bytes that are sent.
7. Upload: `blob_batch` up to 8 MiB for each file, the single `PUT` above.
8. `changeset_create(parent=base, message, files[])` with `content_id`, `mode`, and `base_content_id` for paths that have a row. The server changes line ends and makes LFS pointers.
9. `move` to the new id. Every committed file is "D is N", so only rows change. An edit made during the commit stays as an edit.

If step 9 fails, the commit still succeeded. The answer has `changeset_id` and `"moved": false`, and `tal checkout <id>` repeats the move. If the answer of step 8 was lost, the next `tal commit` makes a second draft with the same content, and the first expires. Nothing lands twice, because nothing lands here.

`tal commit` runs no git hooks.

### Solve a conflict

`move` changed nothing. The files still hold the user's text.

1. `tal commit`: the edits are a draft D now.
2. `changeset_combine(how=rebase, source=D, onto=main)` answers the hunks of `merging.md`.
3. An agent sends `resolve` with text for each hunk. A person runs `tal changeset combine --how rebase --source D --onto main --edit`. It opens `$EDITOR` with each hunk: the lines before, the branch side, the own side, the lines after. The saved text goes out as `hunks[]`. A hunk that is marked `cut` cannot be edited there; the command names the file and stops.
4. `tal checkout <head>`. The files are clean, so they are written.

The person must **not** send the own whole file as the resolution. It lacks the other changes that `main` made in this file, and the result would take them back without a word. Only hunks are safe.

### Land

`tal land` and the tool `land` of `tal mcp` do one more thing. If the working copy stands on the `source` of the land, they `move` it to the changeset that `mapping[]` gives for it. The same happens after `changeset_combine`. A failure of this move is one more line in the answer. The land itself stays a success.

## The small `.git`

It is output. `tal` never reads it to find out what the user wants, except to see if somebody moved `HEAD`. `tal` never runs git here. The probe needed 200 lines for all of it, with the writer for index version 2.

1. The commit object is `git_commit`, and its SHA-1 must be `git_id`. Tree objects are computed from the rows. In a complete checkout the root is normally `git_tree_id`. It is not if an old import has an unusual tree (`storage.md`).
2. If the two ids differ, always so with chosen directories, `refs/replace/<git_tree_id>` points to the computed root tree. Git then sees no deleted files, and needs neither the network nor a token.
3. `shallow` names the commit, so git does not ask for parents. `config` has the URL without a secret, `gc.auto=0`, `maintenance.auto=false` and `core.hooksPath=.git/hooks`. It is written once, at the first checkout. The last setting is needed: with a `core.hooksPath` in the user's global file, `git commit` worked without our hook `[P]`.
4. The hook `reference-transaction` ends with 1 in the state `prepared`:

```
tal: git may not move branches here. Use 'tal commit' and 'tal land'. For full git, clone the repository.
```

5. Order of writing: objects, `refs/replace`, `shallow`, `index`, `HEAD`. The index is written as git does it: create `index.lock` with `O_EXCL`, write, rename. If the lock exists, wait up to 2 s, then leave `git_old = 1`, say it, and try again in the next command.
6. If `HEAD` is not `git_id`, a tool disabled the hook and committed. `tal` keeps that commit as `refs/kept/<commit id>`, says so, and writes its own `HEAD`. The files on disk are not touched.

| Works, without any request `[P]` | Refused by the hook `[P]` | Known limits |
|---|---|---|
| `status`, `diff`, `ls-files`, `grep`, `show`, `log` and `blame` (one commit), `describe --always --dirty`, `add`, `restore --staged`, `checkout -- <file>` | `commit`, `stash`, `switch -c`, `branch`, `tag`, `worktree add`, `pull` | `git fsck` reports the replaced tree. `reset --hard` drops edits and then fails. A path outside of the chosen directories "does not exist". The next `tal` command drops what `git add` staged, but not the file. |

`go build` in this directory stamped the right commit id, time and `modified` flag, and `rg` used the ignore rules `[P]`. A tool that needs history or tags, such as `git describe --tags`, needs a real clone.

**Refused: a sparse index with fetch on demand.** It is how git itself would do it. In the probe the first `git status` made 210 requests, and a token had to be in reach of every tool.

## `tal mcp`

`tal mcp [<root>]` speaks MCP over stdio. `root` is the directory that may hold working copies; without it, the current directory. An agent's client starts one process for each session.

**Configuration**: `TAL_SERVER` and `TAL_TOKEN` in the environment. Both are required. It does not read the keychain: an agent must not get the full rights of the person by accident.

1. Refuse to start if `TAL_SERVER` is not `https`, except for a loopback address.
2. Connect to `<server>/mcp` with the token in the header. **Never follow a redirect.** Go drops the header on a redirect to another host, but a `RoundTripper` that adds the token adds it again there. In the probe the other host received it `[P]`. `CheckRedirect` returns `http.ErrUseLastResponse`.
3. `tools/list`: the server's list, plus the three `wc_` tools. Server instructions: those of the server, plus: "In a working copy edit files directly, then call wc_commit. Use changeset_create only without a working copy."
4. `tools/call`: a name that starts with `wc_` is local. Everything else goes to the server unchanged, and the result comes back unchanged. The server never names a tool `wc_…`; if one arrives, it is left out.
5. After `land` and `changeset_combine`, read `_meta["talea/mapping"]` of the result. For each working copy that this session used, do what "Land" says and add one line of text. `_meta` passes through the proxy and is not shown to the model by the protocol's own text part `[P]`.

A test version of steps 2 to 4 has about 60 lines with the MCP Go SDK v1.9.1 `[P]`.

**Several working copies.** Each `wc_` tool has `dir`, relative to `root` or absolute below it. It is opened part by part like every directory, so a link cannot lead out of `root`. There is no "present directory" to forget. The feature "roots" of MCP is deprecated since revision 2026-07-28, and its text advises tool parameters. Calls for different directories run in parallel. Calls for one directory wait for the lock.

**Answers** are text, short, and have a cursor:

```
== acme/app main, base 91bc4e07a1c2, dirs cmd docs
modified  cmd/app/main.go
untracked cmd/app/retry.go
== 2 files. wc_commit takes untracked files only when you name them in paths.
```

`wc_status` gives up to 200 paths. `wc_checkout` gives counts, and up to 20 names each of `kept` and `absent`. `wc_checkout` and `wc_commit` are marked `readOnlyHint: false`, and `wc_checkout` also `destructiveHint: true`, because it deletes files that a newer revision does not have.

**The token** is not written to disk or to a log. It is in the environment of this process. An agent that can read `/proc` of its own account can read it. This is why it should be a small token: one repository, `write`, hours.

### Worked example

1. `wc_checkout(dir="app", repo="acme/app", dirs=["client"])`. One list, one batch: 212 files on `91bc…`.
2. The agent edits `client/http.go`, creates `client/retry.go`, and runs the tests in its shell.
3. `wc_commit(dir="app", message="Retry requests", paths=["client"])`. One `blob_batch`, one `changeset_create`, one `tree_list`. Answer: draft `3f2a…`, 2 files. Without `paths` the answer would name `client/retry.go` as left out.
4. `land(repo="acme/app", ref="main", source="3f2a…")`. `main` moved meanwhile in another file. The draft lands as `c0d1…`, and `_meta` has the pair. `tal mcp` moves `app` to `c0d1…`: one list, one content, one file written. The text ends with `== app is now at c0d1…`.
5. If the agent had edited `client/http.go` again between 3 and 4, this edit would still be there, on the new base.

## Other systems

| Topic | Rule |
|---|---|
| macOS and Windows, names that differ only in case or Unicode form | The first path in byte order is written. The other gets `absent = 1`, is reported, and is never committed as a deletion. |
| Windows names (`CON`, `a:b`, `x.`) | `absent = 1`. `os.Root` refuses reserved device names. |
| Windows links | Create a link. Without the right to do so, write a small file with the target. The row keeps mode 3, and such a file counts as the link when compared and committed. |
| Windows, a program has the file open | The rename fails. `pending` stays, the answer is `unavailable` with the name, and the next command goes on. |
| A network file system | Works if locks work. The lock test at the first checkout opens `wc.db` twice and refuses if both succeed. |

## When things fail

| Event | Result |
|---|---|
| The network breaks during a fetch | The working copy is unchanged. The next try fetches only the rest. |
| `kill -9` or power failure before `pending` is committed | Unchanged. Files in `tmp/` are deleted by the next command. |
| The same while files are written | The next command finishes the move. In the probe the process ended after 50 of 589 files, and the next run gave the same tree as a fresh checkout `[P]`. |
| The user edits a file between crash and next command | Step 8: the edit is in `<path>.mine`. |
| An editor saves in the moment between "read what is there" and the rename | The edit can be lost. Git has the same window. It is the time of one rename. |
| Two `tal` commands in one directory | The second waits 5 s, then `unavailable`. |
| A crash after `wc.db` and before `.git` | `git_old = 1`: the next command writes `.git`. |
| The disk is full | During a fetch: nothing changed. While writing: `pending` stays, and the next command goes on after space is free. |
| `wc.db` is damaged | `invalid`: "Make a new checkout and copy your changed files into it." Nothing is deleted. |
| The base was a draft and expired | Reads work. A list with this base becomes complete. A commit answers `not_found`; `tal checkout main` keeps the edits, but cannot merge a file that changed on both sides. |
| A content was removed from the server (`removal.md`) | It is `absent = 2` in a new checkout. Old copies in caches and directories stay. Delete the cache directory by hand on machines that matter. |
| The branch was forced to an older state | `tal checkout` treats the base like a draft that has not landed, and rebases it. The answer names how many changesets it moved. |

## Security

**Hostile repository.** Paths, links, names and sizes come from others.

- The path validator runs on the client: no `..`, no absolute path, no spelling of `.git`, also with trailing dots, `:`, `\`, `git~1` and ignorable Unicode characters. The validator of the probe missed the last kind. This shows why the function must be shared with `format.md` and not written again.
- Links are written last and never followed. A link may point anywhere, as with git. Reading it is a matter of the other tools.
- On a file system without case, `a -> .git` plus `A/hooks/x` is the known attack. `openDir` refuses it, because `A` is a link there. Probed only with equal case, since no such file system was available.
- Nothing from the repository is executed: no hooks, filters, or `core.fsmonitor`. `tal` never runs git in a working copy, so a `.git/config` that somebody changed has no effect on it.
- Sizes are limited by the list, and the list by `count` and by 2 million entries. A small compressed answer cannot fill the memory.

**Hostile directory.** Somebody can send an archive with a ready `.git/tal/wc.db` in it. The token goes only to the server that it belongs to: the keychain entry is found by the host name, and `tal mcp` refuses a working copy whose `server` is not `TAL_SERVER`. `trusted_schema=OFF`, and a format or table that is not ours is `invalid`.

**Secrets of the user.** A commit and a merge send files to a server. Both stop with `invalid` and the path (never the text) in these cases:

- New files by name: `.env`, `.env.*` (not `.example`, `.sample`, `.template`), `*.pem`, `*.key`, `*.p12`, `*.pfx`, `*.jks`, `*.keystore`, `id_rsa`, `id_dsa`, `id_ecdsa`, `id_ed25519`, `.netrc`, `_netrc`, `.npmrc`, `.pypirc`, `.git-credentials`, `.pgpass`, `.docker/config.json`, and all below `.ssh`, `.aws`, `.gnupg`, `.kube`. Names are compared without case.
- Any changed file, if its text has `-----BEGIN` … `PRIVATE KEY-----` or matches `\btal_[a-z2-7]{58}\b`, and the base version has no such text.

The repository cannot change this list, because its files come from others. A person can allow one path with `--allow-secret <path>`. `tal mcp` does not offer it and says that a person must do it. This list stops accidents, not an agent that wants to send a secret: such an agent has the server's tools too.

**Trust in the server.** The client believes the list, which comes over TLS from the server itself. Contents are checked against it. A cache or proxy between them can therefore not change a file, but it could if it served the list. Whoever does not trust the server uses `changeset_proof` of `format.md`.

## Left out

| What | Why | What brings it back |
|---|---|---|
| FUSE and NFS | FUSE needs `/dev/fuse` and a mount helper, macFUSE or FSKit on macOS and WinFsp on Windows. It is another large program to keep correct. Search tools read all files anyway. | Sessions read less than 5 % of the files of their directories, and the first checkout still takes over 30 s |
| Watching files | A scan is fast enough | `tal status` above 1 s in a real working copy |
| Conflict markers, or stages in the index | One more state. It is possible: git showed `UU` and `checkout --theirs` worked with an index that we wrote `[P]` | People who use the client ask for it |
| `tal commit --amend` | A new draft on top, then `changeset_combine(how=squash)` | Often used |
| `wc_` tools for a stock git clone | `git push` is the way there | Many agents have clones and no right to push |
| Submodule contents | `git clone` in the empty directory works | |
| A setting for cache size or place | `XDG_CACHE_HOME` moves it on Linux | Disks that fill up |
| Bundles made in advance | A warm cache does it better | The gate opens because of CPU for lists and batches |
| Verifying with `changeset_proof` in each checkout | See "Trust in the server" | A server run by somebody the user does not trust |

## Tests that prove it

1. **Equal trees.** For 50 revisions of two public repositories: `tal checkout` and `git clone` give the same files, modes and links (`diff -r --no-dereference`), also with three `--dir` and `git sparse-checkout`. `git status` is empty in both, and a proxy counts 0 requests from git.
2. **Moves.** 300 random moves between revisions with random local edits, deletions and untracked files. After each: every edit is on the disk, in `<path>.mine`, or the command refused and nothing changed. A tree without edits equals a fresh checkout.
3. **Nobody's work is taken back.** Edit a file, let another person change the same file on `main`, `tal checkout`, `tal commit`. The difference of the draft to its parent holds only the own edit. The same with a conflict in one hunk and a clean change of `main` in another, solved with `--edit`.
4. **Crash.** Stop the process at each write and rename in turn, change one random file, run the next command. The rules of test 2 hold.
5. **Lock.** Ten commits at once in one directory: each gives a draft or `unavailable`. `wc.db` stays whole.
6. **Names.** `README` and `readme` in one revision, on a file system without case: one is written, a commit deletes neither, and a move that deletes `readme` keeps `README`.
7. **Hostile.** A test server sends each bad path of `format-vectors.json`, a link followed by a path below it, a list without an end, a tar with 1 byte too many, wrong bytes, and a gzip of 10 GB of zeros. Nothing is written outside, `.git` is unchanged, and memory stays below 200 MB. Run it on ext4, on APFS and on NTFS.
8. **Race.** A program swaps files and directories for links during a checkout and a commit. No byte from outside is sent, and no byte is written outside.
9. **Cache.** Damage 100 objects, delete 100 more, edit files in place in two working copies: every new checkout is right.
10. **Ignore rules.** 100,000 random paths against `git check-ignore`, with the oldest and the newest supported git.
11. **Secrets.** Each name and each text of the list is refused in a commit and in a merge, and the request log shows no upload.
12. **`tal mcp`.** A server with an unknown new tool: it is listed and works. A redirect: the other host gets no request. `dir` = `../x`, an absolute path outside, and a link to outside: refused. After a `land`, the working copy stands on the landed id.
13. **Line ends and LFS.** On Windows and Linux: `eol=crlf`, `text`, `text=auto` and an LFS file. A commit without an edit says "nothing".
14. **The gate.** One script runs the table of this file against any repository. It is written first, before the client.

## Needs from other parts

| Part | What |
|---|---|
| reading | `tree_list` and `file_batch` (step 6), built from the functions of `dir_list`, `diff` and `archive`; `resolve` as the only door. `raw` answers `If-Range`. `ancestry` for `contains_base`. |
| storage | `contents.git_id`, `contents.size`, `trees.git_id`, `changesets.git_id` for the list, without reading contents. |
| large files | `blob_batch`, with the same limits and counters as the single `PUT`. `check-attr` for all files of a list: `text`, `eol`, `filter`. 6,000 paths took 35 ms there. No process if the revision has no `.gitattributes`. `toStored` in a package that the client can import. |
| changesets | `changeset_create` accepts 2,000 files with `content_id` in one call, and `base_content_id`. |
| merging | `mapping[]` also in `_meta["talea/mapping"]` of the MCP results of `land` and `changeset_combine`. `--edit` in the command line of `changeset_combine`. |
| format | One Go package for the path validator, used by server and client. |
| access | `TAL_SERVER` and `TAL_TOKEN` as names. The keychain entry is bound to a host. |
| events | In the request log: the operation, bytes, processor time of git programs, and whether a fetch was shallow. The gate needs them. |

## Conflicts

1. **`events.md` starts the checkout client when full clones by CI cause most of the traffic.** This client would not help there: CI uses the tar stream or a cached pack, and a complete checkout costs us the same bytes. Use the gate of this file.
2. **`proposal.md`, `README.md` and `interfaces.md` say that `tal checkout` is for repositories too large to clone.** With `--depth 1 --filter=blob:none --sparse` git handles 100,000 files in 0.8 s `[P]`. The sentence should say "later, if measurements ask for it".
3. **`interfaces.md` does not plan "branch switching".** `tal checkout <rev>` moves a working copy to another revision. There are no local branches, so this file reads it as allowed.
4. **`research/design.md` has the client in step 3 and fetches `/o/<id>` by hash.** `repositories.md` and the plan are newer and win. `research/mcp-surface.md` returns `skipped_dirty` from `wc_checkout`. That skips edited files and is refused here.
5. **`access.md` limits an agent to 300 calls a minute.** With batches this is enough for 600,000 files a minute. With one `PUT` for each file it is not. Hence `blob_batch`.

## Checked and not checked

**Run on 2026-12-27**, Linux 6.18, 4 processors, git 2.43.0, Go 1.27.5, `modernc.org/sqlite` v1.64.0, `klauspost/compress` v1.21.0, MCP Go SDK v1.9.1:

- A prototype client and server in Go against copies of the public repositories git and consul and a made-up one with 100,000 files, behind a proxy that adds 40 ms. The git side was stock `git http-backend`. The server of the prototype kept its lists in memory and had no database and no access check.
- The table and the updates: medians of three runs on a machine with other work on it. The clone with all history and its update: one run. Differences below 20 % mean nothing.
- Batch sizes: one run each. With 1, 2, 4 and 8 batches at once consul took 2.7, 1.5, 1.4 and 0.9 s. We keep 4, because an agent may have 10 calls at once.
- Scan times, the same-tick rule, an edit with a restored time, crash and continue, the lock, `syncfs`.
- Cache variants, hard links and edits in place, automatic reflinks, a copy of a whole working copy: ext4, XFS, btrfs.
- `os.Root` with links, `openDir` against a link to `.git`, reads during a race, a named pipe (refused).
- The small `.git` with the commands of the table, `go build`, `rg`, hook paths, and conflict stages.
- The ignore matcher; the proxy with one local tool; the token on a redirect.

**Read on 2026-12-27:**

- Git: [partial clone](https://github.com/git/git/blob/master/Documentation/technical/partial-clone.adoc), [sparse index](https://github.com/git/git/blob/master/Documentation/technical/sparse-index.adoc), [racy git](https://github.com/git/git/blob/master/Documentation/technical/racy-git.adoc), [index format](https://github.com/git/git/blob/master/Documentation/gitformat-index.adoc), [replace](https://github.com/git/git/blob/master/Documentation/git-replace.adoc), [hooks](https://github.com/git/git/blob/master/Documentation/githooks.adoc), [Scalar](https://github.com/git/git/blob/master/Documentation/scalar.adoc). `git backfill`, which loads missing contents in batches, is [marked experimental](https://github.com/git/git/blob/master/Documentation/git-backfill.adoc).
- [`os.Root`](https://pkg.go.dev/os#Root): it follows links inside the root.
- MCP 2026-07-28: [roots are deprecated](https://modelcontextprotocol.io/specification/2026-07-28/client/roots).
- [`copy_file_range`](https://man7.org/linux/man-pages/man2/copy_file_range.2.html), [`syncfs`](https://man7.org/linux/man-pages/man2/syncfs.2.html), [FUSE in the kernel](https://docs.kernel.org/filesystems/fuse/fuse.html), [go-fuse](https://github.com/hanwen/go-fuse), [macFUSE](https://github.com/macfuse/macfuse).

**Not checked:**

- Windows and macOS: nothing was run there. A file system without case was not available either.
- Merging through the server, `<path>.mine`, `blob_batch`, `conv`, LFS files and `refs/kept`: designed, not written.
- The small `.git` with JGit, libgit2 or go-git. Editors and tools built on them may ignore `refs/replace`, and would then show files outside of the chosen directories as deleted.
- Scalar itself was read about and not run. Newer git versions than 2.43 were not run.
- A repository with millions of files. The number for it is calculated from 100,000.
- How many tokens the three `wc_` tools cost. The three limits of the gate are proposals.
