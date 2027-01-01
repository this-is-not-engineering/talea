# Combining changes

This part covers every operation that makes a new changeset out of existing ones: rebase, merge, squash, cherry-pick and revert, and the landing that uses them. It also covers conflicts, the stable name of a change, and what a review product and a merge queue need. The main decision: **one function does all of them, and the installed `git merge-file` merges the text of one file.** A replay of real merges showed that our own merge code puts lines in the wrong place more often than git does.

The last section says what is built. `[P]` marks a claim that a probe confirmed.

## Words

- **Branch side**: the version on the place where the change goes. **Change side**: the version of the change. We do not say "ours" and "theirs", because git swaps them in a rebase.
- **Base**: the version that both sides started from.
- **Entry**: what a tree holds at a path: mode and content id, or nothing.
- **Tip**: the changeset that a branch points to now.
- **Chain**: a changeset and its first parents, down to the first one that the target already has.
- **Candidate**: the draft that would become the new tip.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| Text of one file is merged by the installed `git merge-file`. | In 17,526 files of real merges it never gave a clean result that differs from `git merge-tree` `[P]`. Our own merge did so in 28. It is a separate process, so a time limit can stop it. Git is on every server already. | Our own three-way merge over a Go diff library. Two ready Go libraries. |
| The server compares entries by path itself. Git sees only the files that both sides changed. | It needs no git objects, works on native rows, and works while the git copy is absent. | `git merge-tree`: it needs all git objects of both sides in the git copy, and its rename guess moves edits to files that nobody named. |
| No rename detection. A conflict names the new path if the file moved unchanged. | It would have saved at most 68 of 15,893 real merges `[P]`. | Similarity search. |
| One operation, `changeset_combine`, makes drafts. `land` does the same and moves the branch. | One tool costs an agent less context than five. | A tool for each verb. |
| `land` never takes a resolution. | What a person or a model wrote must be a draft first, so that it can be read and tested. | `land` with resolutions. |
| A merged file is a new content that nobody tested. The checks of the source do not count for it. | See "Checks and merged results". | Landing it on the old checks. |
| The merge queue is a product. | It waits, chooses an order and acts for other people. The base gives it exact ids and one atomic move. | A queue in the server. |
| A change has a name in a row, not in the hash. | The names of Gerrit and Jujutsu already travel inside `Tail`. | A hashed field, or a trailer that the server writes. |

**Nothing in this part needs a new hashed field.** The format may freeze without it.

## One function: `combine`

```go
type How string // "rebase", "merge", "squash", "pick", "revert"

// combine computes new changesets. It reads rows and contents and writes nothing.
// repo is the repository of the call. A zero since means the default below.
// On a conflict it returns both: the plan then holds the finished changesets below the conflict.
func combine(ctx context.Context, s *store.Store, repo, pool RowID, how How, source, since, onto ID,
	o Options) (*Plan, *Conflict, error)

type Options struct {
	Caller      *access.Caller // for the paths that its token allows
	Name, Email string         // of the caller's account, for the committer line
	Time        int64          // of the call, in whole seconds
	Message     string         // "": the text of the table "The commit bytes of a new changeset"
	Into        string         // the branch in the text of a merge; if onto is an id, 12 digits of its git id
	Resolve     []Resolve      // for the lowest changeset of the range (reading.md)
}

type Plan struct {
	New     []NewChangeset // in order; the last one is the head
	Mapping []Pair         // from, to (storage.md); several from-ids may share one to-id
	Merged  []MergedFile   // contents were merged there
}

type NewChangeset struct {
	ID       ID
	Body     Changeset // format.md: parents, signed commit bytes, changes
	From     []ID      // its sources; each one becomes a row in `rewrites`
	Resolved int       // for rewrites.resolved_files
	Contents [][]byte  // new contents that the store must write
}

type MergedFile struct {
	Changeset ID // the new one
	Path      []byte
}
```

`Conflict` is under "Conflicts".

Each kind is the same three-way step with other inputs:

| `how` | Range | Base tree | Change tree | Result |
|---|---|---|---|---|
| `rebase` | the chain above `since` | first parent of each changeset; for a root the empty tree | that changeset | the same number of changesets, one parent each |
| `pick` | as `rebase`; default: only `source` | the same | the same | the same, as a new change |
| `squash` | everything above the merge base | merge base of `source` and `onto` | `source` | one changeset, parent `onto` |
| `merge` | the same | the same | `source` | one changeset, parents `onto`, then `source` |
| `revert` | `since` (exclusive) to `source`; default: only `source` | `source` | `since`; default: first parent of `source`, or the empty tree | one changeset, parent `onto` |

- `since` must be on the first-parent chain of `source`. Default for `rebase`: walk first parents from `source` and stop at the first changeset that `onto` contains, or that has a row in `landed` for the target branch whose result `onto` contains.
- **Nothing to rewrite.** If the lowest changeset of the range already has `onto` as its first parent, `rebase` returns the same ids, also if there is a merge in the range.
- **A merge inside a chain.** Otherwise `rebase` answers `invalid` with the reason `chain_has_merge` and names `merge` and `squash`. Replaying a merge as if it were an edit would bring old versions of the target's own files back. `pick` and `revert` accept a merge and use its difference to its first parent.
- **Already there.** `source` is contained in `onto`: `rebase`, `merge` and `squash` return an empty plan.
- **No common ancestor**: `merge` and `squash` answer `invalid`, reason `unrelated`.

### The step for one changeset

Input: the trees `base` and `change`, and the tree `branch` as it stands now.

1. List the changed paths. For `rebase` and `pick` they are the rows of `changeset_files`. For a `revert` of one changeset they are the same rows, read the other way. In the other cases compare the two trees by id and go down only where ids differ.
2. For each path take the three entries and use the first row that matches:

| Case | Result |
|---|---|
| branch = base | Take the change side. |
| branch = change | Nothing to do. Both made the same edit. |
| all three are regular files | Mode: take the side that changed it. There are only two modes, so this never conflicts. Content: if one side kept the base content, take the other; else merge the text. |
| both added a regular file | Conflict `add_add`. Hunks come from a merge with an empty base. With `merge=union` it is clean if the modes are equal. |
| one side deleted, the other changed | Conflict `delete_edit`. |
| anything else: a symbolic link or a submodule is involved | Conflict `link` or `submodule`. |

3. Apply the clean results to `branch`. If a path is now both a file and a directory, the conflict is `file_dir`. If a **new** path equals another name in its directory after case folding and NFC, the conflict is `case` (`large-files.md` has the comparison).
4. If there is any conflict, stop. In a rebase, the finished changesets below stay. Without a conflict, build the new changeset: its files are the entries that differ from `branch`, which is its new first parent.
5. If the source had changed files and none is left, drop the changeset and map it to its new parent, as `git rebase` does. A changeset that was empty from the start stays. If the new parent was made in this call, a row in `rewrites` says that it also came from the dropped one. Otherwise there is no row. Without that row, a `land` whose top changeset is dropped would not find its candidate again.

Step 2 of the plan builds all of this for `rebase`, with the text merge. The other kinds, and several merge bases, come in step 5.

### Several merge bases

Two branches that merged each other can have more than one merge base. We do what git does: merge the bases first and use the result as the base. It exists only in memory.

1. Sort the bases by `generation`, the lowest first, then by id. `v` is the first one.
2. For each other base `x`: find the base of `v` and `x` in the same way, and merge them with the step above. `v` is the result. Its parents for the next search are `v` and `x`. No common ancestor: use the empty tree.
3. If a path conflicts in such an inner merge, it has no usable base. In the outer merge it is then clean only if both sides are equal, else it is a conflict of kind `bases`. It has no base text and no hunks: the caller sends the whole file.
4. More than 100 inner merges: `invalid`, reason `too_many_bases`.

Of 329 such merges in the three repositories, 198 were clean with the same tree as in git, 112 were conflicts in both, and 19 only here. No clean result differed `[P]`. One needed 74 inner merges. Two simpler rules were much worse on 899 such merges. Git merged 489 of them cleanly. "The result must be the same with every base" left 23. "Take only the first base" left 147, and 11 of those were not what people committed.

### Merging the text of one file

```go
// Seg is merged text, or a hunk that needs a decision.
type Seg struct {
	Text                 []byte
	Conflict             bool
	Base, Branch, Change []byte
}

func mergeText(ctx context.Context, dir string, base, branch, change []byte) ([]Seg, error)
```

1. **Not text** if any version holds a NUL byte, or starts with `version https://git-lfs.github.com/spec/`: conflict `binary`. Two LFS pointers must never be mixed.
2. **Too large** if a version is over 8 MiB: conflict `too_large`.
3. **Ask the attributes** of the branch side's tree, with `gitcopy.Attributes` of `large-files.md`. It stops after 5 seconds, because a pattern can be made to run for ever; the answer is then `invalid`, reason `attributes_slow` (`writing.md`). The answer for `merge`: `unset` or `binary` gives the conflict `no_merge`. `union` adds `--union` to the command in point 6. Every other value means the normal merge, as git does for a driver it does not know. All paths of one call go into one process.
4. **Final newline.** If a version is not empty and lacks it, add it and remember. After the merge, take it from the side that changed it. Without this, "x" and "x\n" look equal in git's output.
5. **Marker size**: one more than the longest run of `<`, `|`, `=` or `>` at a line start in the three versions, at least 7. A file that contains conflict markers, such as documentation, is then still read correctly `[P]`.
6. Write three files into an empty directory of the call and run, with a limit of 10 seconds:

```
git merge-file -p -q --diff3 --marker-size=<n> -L branch -L base -L change branch base change
```

   Environment: `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_DIR=/nonexistent`, `LC_ALL=C`, nothing else but `PATH`. The file names are fixed, so no path from a repository reaches the command line.
7. **Exit code.** 0: clean. 1 to 127: that many conflicts, 127 also for more. Everything else is a failure: `unavailable`. A timeout is the conflict `too_large`.
8. **Read the output line by line.** The four markers come in a fixed order. In a file with CRLF, git also writes CRLF after a marker, so cut a CR before comparing `[P]`. A hunk whose two sides are equal is clean: `--diff3` reports a few of those, the plain call does not.
9. No hunk left: the text is the merged content. Compute its SHA-256 and its git blob id. The conflict markers themselves are never stored. A merged file named `.gitmodules` or `.gitattributes`, in any directory, must pass the strict check of `large-files.md`, else `invalid`.

The parser is about 60 lines. A test version ran on every file of the replay and on 3,000 random cases. The merged bytes were those of the plain `git merge-file`, and putting one side in every hunk gave the bytes of its `--ours` and `--theirs` `[P]`. One file more was clean, because of rule 8. At least half of the files with a conflict have one hunk.

At most 4 of these processes run at once per call, and at most one per processor in the whole server. One call merges at most 2,000 files, keeps at most 64 MiB of merged text and hunks together, and runs at most 60 seconds, else `too_large`. The 64 MiB are there because `combine` writes nothing and holds all results in memory. For a `land` the 60 seconds cover all its plans together.

**Where it runs.** `changeset_combine` only writes drafts, so any server runs it, like `changeset_create`. It reads rows and contents and never the git copy. `land` runs on the home, dry runs included. Any server can become a home, so every server has git. `tal checkout` does not merge on the client: it sends its base and its version to the server, so a person who uses it needs no git for that.

### The commit bytes of a new changeset

| `how` | Author line | Other headers | Message | Server signature |
|---|---|---|---|---|
| `rebase` | kept | kept, except `gpgsig`, `gpgsig-sha256` and `mergetag` | kept | new |
| `pick` | kept | as `rebase`, and `change-id` is dropped | kept, plus git's line `(cherry picked from commit <git id>)` | new |
| `squash` | author of `source` | none | `message`, required | new |
| `merge` | the caller | none | `message`, or `Merge <12 hex digits of the git id> into <branch>` and the first line of the source | new |
| `revert` | the caller | none | `message`, or git's text: `Revert "<first line>"`, an empty line, `This reverts commit <git id>.` | new |

The first line of a source stands in the message as it is, cut at 200 bytes and not escaped. A revert of a revert is `Reapply "<first line of the first change>"`, as git writes it.

The committer line is always the caller, with name and address as in `access.md`, and the time of the call. `Sign` runs when the git tree id and the git ids of the parents are known; the native id comes after it. `encoding` is an "other header" and stays, because the message bytes stay. For a revert of a range the text is `This reverts commits <since>..<source>.`; for a merge it adds git's `, reversing changes made to <first parent>.` Git ids are used in messages because every git tool can follow them.

## Data

These tables belong to this part. The text is that of `schema.sql` and runs on both databases `[P]`.

```sql
CREATE TABLE rewrites (                  -- the server made this changeset from another one
  repo_id      BYTEA  NOT NULL,
  changeset_id BYTEA  NOT NULL,          -- the new changeset
  from_id      BYTEA  NOT NULL,          -- its source; a squash has one row for each changeset of the chain
  pool_id      BYTEA  NOT NULL,
  how          TEXT   NOT NULL,          -- 'rebase', 'merge', 'squash', 'pick', 'revert'
  onto_id      BYTEA  NOT NULL,          -- the changeset that the call named as the target
  principal_id BYTEA  NOT NULL,
  merged_files BIGINT NOT NULL,          -- files in it whose contents the server merged
  resolved_files BIGINT NOT NULL,        -- files that the caller sent in `resolve`; at least 1 if work of from_id is left out
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (pool_id, changeset_id, repo_id, from_id),
  FOREIGN KEY (repo_id, pool_id)      REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE
) /*sqlite STRICT */;
CREATE INDEX rewrites_by_from ON rewrites (repo_id, from_id, onto_id);

CREATE TABLE changes (                   -- one piece of work, whatever its changeset ids are
  repo_id    BYTEA  NOT NULL REFERENCES repos (repo_id),
  change_id  BYTEA  NOT NULL CHECK (length(change_id) = 16),
  label      TEXT   NOT NULL,            -- name found in the commit; '' if none
  target     TEXT   NOT NULL,            -- branch of a push to refs/for; '' if unknown
  versions   BIGINT NOT NULL,            -- last version number used
  landed_id  BYTEA,                      -- NULL: open
  created_at BIGINT NOT NULL,
  PRIMARY KEY (repo_id, change_id)
) /*sqlite STRICT */;
CREATE UNIQUE INDEX changes_by_label ON changes (repo_id, label, target)
  WHERE landed_id IS NULL AND label <> '';
CREATE INDEX changes_open ON changes (repo_id, target, change_id)
  WHERE landed_id IS NULL;

CREATE TABLE change_versions (
  repo_id      BYTEA  NOT NULL,
  change_id    BYTEA  NOT NULL,
  version      BIGINT NOT NULL,          -- 1, 2, 3
  changeset_id BYTEA  NOT NULL,
  pool_id      BYTEA  NOT NULL,
  PRIMARY KEY (repo_id, change_id, version),
  UNIQUE (pool_id, changeset_id, repo_id),
  FOREIGN KEY (repo_id, change_id)    REFERENCES changes (repo_id, change_id),
  FOREIGN KEY (repo_id, pool_id)      REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE
) /*sqlite STRICT */;
```

`rewrites` is written from step 2, because `land` rebases then. The other two come in step 5. Older drafts then have no change, which is allowed.

## Operations

| Operation | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `changeset_combine` | `repo`, `how`, `source`, `source_repo?`, `since?`, `onto`, `message?`, `resolve[]?`, `cursor?` | `head`, `mapping[]`, `merged_files[]`, `note?` | `write`; `read` on `source_repo` | `conflict`, `denied`, `invalid`, `not_found`, `too_large`, `rate_limited` (`open_drafts`), `unavailable` | `rebase` 2, the others 5 | yes |
| `land` | `repo`, `ref`, `source`, `source_repo?`, `how?`, `message?`, `dry_run?`, `request_key?` | `ref`, `old`, `new`, `new_git_id`, `move_no`, `event_no`, `mapping[]`, `merged_files[]`, `already`, `copy_behind?` | `land` on the ref; `read` for a dry run | the same, `checks_missing`, `behind` | 2; `merge` and `squash` in 5 | yes |
| `change_get` | `repo`, `change_id` or `changeset_id` | `change_id`, `label?`, `target?`, `landed_id?`, `on[]?`, `versions[]` | `read` | `not_found`, `invalid` | 5 | no |
| `change_list` | `repo`, `state?` (`open`, the default, or `landed`), `cursor?` | `changes[]` without `versions`, newest first, 100 in a page, `cursor?` | `read` | `not_found`, `invalid` | 5 | no |

- `ref` is a branch and must exist, except the default branch: see "The first land". `ref_set` creates all others. In `ref` and `onto`, a branch name without `refs/` means `refs/heads/`, as in `ref_set`. `source` and `since` are changeset ids. `onto` is a branch or a changeset id. A branch is resolved once, and the answer names the id.
- `changeset_combine` stores its results as drafts of `repo`. `source_repo` is a fork or the source of a fork, in the same pool. Each repository has its own list of LFS objects. So when changesets from `source_repo`, or made from them, are stored or land here, `repo` gets a row in `lfs_objects` for each pointer in them, if `source_repo` has one. The later `land` names only `repo`.
- `mapping[]` has a pair `from`, `to` for each changeset of the chain, also when the id stays. A `merge` has one pair, for `source`. For the checkout client both operations also put it into `_meta["talea/mapping"]` of the MCP result (`checkout.md`).
- `request_key` has at most 255 bytes; a longer one is `invalid`. `copy_behind` and `event_no` are explained in `events.md`.
- **Modes.** In an archived repository both answer `denied` with `details.reason = "archived"`. While a repository follows another forge, `changeset_combine` works and `land` answers `denied` with `"following"`. In the mode `removing` both work, but `land` is refused if the repository was archived or following before (`removal.md`).
- **Paths of a token** (`access.md`). For a token with path limits, `combine` checks each path in `resolve`, and each path of a result whose entry differs both from `onto` and from every changeset that it was made from. For `revert` it compares with `onto` only: else a revert of a range could bring back what the token may not change. One outside the limits gives `denied`. `land` checks the paths again in `moveRefs`.
- `how` in `land`: `rebase` (default), `merge`, `squash`, or `exact`. `pick` and `revert` need a draft first, because the caller should see what comes out.

**Four ways to land**

| `how` | What lands | Ids and signatures of the source |
|---|---|---|
| `rebase` | The chain, on the tip. If its lowest changeset already stands on the tip, nothing is rewritten and the ids stay. | New, except in that case |
| `squash` | One changeset | New |
| `merge` | One new changeset with two parents, the tip first. Always, also when a fast-forward is possible. | Kept |
| `exact` | `source` itself, or nothing. Its first-parent chain must contain the tip, else `behind`. | Kept |

Because the tip is always the first parent, all four keep the rule for protected branches. With `merge`, the difference to the first parent holds only what the change brings, so a writer limited to `docs` who merged `main` into their branch can land it `[P]`. A hand-made merge that restores an old file shows that file in the difference and is refused `[P]`.

Nothing here has a setting: the limits are constants in the code. There is also no setting that forbids one of the four on a branch. A product that offers only one of them calls only that one.

## Conflicts

The error code is `conflict`. Over MCP it is a normal result, printed as text as `reading.md` says, because the agent has a next step. These are the fields of `details`:

```json
{
  "how": "rebase", "at": "3f2a…", "at_subject": "Add retry to the client", "onto": "91bc…",
  "done": [{"from": "77aa…", "to": "c0d1…"}],
  "conflicts": [
    {"path": "client/http.go", "kind": "content", "hunks": [
      {"n": 1, "line": 41,
       "before": "func (c *Client) Do(r *Request) error {\n",
       "base":   "\treturn c.send(r)\n",
       "branch": "\treturn c.send(r.WithTrace())\n",
       "change": "\treturn retry(3, func() error { return c.send(r) })\n",
       "after":  "}\n"}]},
    {"path": "old/util.go", "kind": "delete_edit", "deleted_on": "branch", "moved_to": "internal/util.go"}
  ],
  "next": {"operation": "changeset_combine",
           "arguments": {"repo": "acme/app", "how": "rebase", "source": "3f2a…", "since": "77aa…", "onto": "c0d1…"},
           "text": "Send this call with resolve[] for each path. Then land the new head."}
}
```

```go
type Conflict struct {
	How       How            `json:"how"`
	At        ID             `json:"at"`
	AtSubject string         `json:"at_subject"`
	Onto      ID             `json:"onto"`
	Done      []Pair         `json:"done"` // the operation fills in Done, Cursor and Next
	Conflicts []PathConflict `json:"conflicts"`
	Cursor    string         `json:"cursor,omitempty"`
	Next      Next           `json:"next"`
}
type PathConflict struct {
	Path      string `json:"path"`
	Kind      string `json:"kind"`
	Hunks     []Hunk `json:"hunks,omitempty"`
	DeletedOn string `json:"deleted_on,omitempty"` // "branch" or "change"
	MovedTo   string `json:"moved_to,omitempty"`
	OtherPath string `json:"other_path,omitempty"`
	Lossy     bool   `json:"lossy,omitempty"`
}
type Hunk struct {
	N      int    `json:"n"`
	Line   int    `json:"line"`
	Before string `json:"before"`
	Base   string `json:"base"`
	Branch string `json:"branch"`
	Change string `json:"change"`
	After  string `json:"after"`
	Cut    bool   `json:"cut,omitempty"`
}
type Next struct {
	Operation string  `json:"operation"`
	Arguments Combine `json:"arguments"` // reading.md
	Text      string  `json:"text"`
}
```

In JSON an `ID` is its hex digits (`format.md`), and a `Pair` is `{"from", "to"}`.

- `at` is the changeset of the chain that conflicts. Those below it are done and stored as drafts, except in a dry run. `next` starts exactly there, so the caller never sends the same resolution twice. It has `source_repo` too if the call had one.
- In a dry run nothing is stored, so `done` is empty and `next` is the whole range.
- `next.onto` is an id, not a branch. The same call therefore gives the same hunks with the same numbers, although the branch moves meanwhile.
- `line` is the line in the merged file, with earlier hunks counted with their branch side. `before` and `after` are up to 3 lines each.
- Kinds: `content`, `add_add`, `delete_edit`, `binary`, `link`, `submodule`, `file_dir`, `no_merge`, `bases`, `too_large`, `case`. For `case`, `other_path` names the path that it clashes with.
- `moved_to` appears when the deleting side added a file with exactly the base content. The search stops after 10,000 changed paths.
- Each side of a hunk is cut at 4 KiB and marked `"cut": true`. All paths and kinds come first, then hunks until the size limit of the answer. If more follow, the answer has a `cursor`; it goes into `cursor` of the call in `next`. To see a whole file, call `file_read` with the revision `onto` (branch side), `at` (change side) or the first parent of `at` (base).
- If a side is not valid UTF-8, each bad byte is shown as U+FFFD and the file has `"lossy": true`. `take` uses the real bytes. A `text` with U+FFFD for a hunk of such a file is `invalid`.

**Resolving.** `resolve` is a list of `Resolve` (`reading.md`). It is applied to the lowest changeset of the range. Each entry names a path and one of these:

- `take`: `branch` or `change`, that side for the whole path.
- `hunks`: each hunk of the file exactly once, by its number `n`, with `take` or with a `text` that replaces it.
- One content form of `changeset_create` (`writing.md`), with `mode` as there. `edits` work on the branch side. There is no `base_content_id`, because `at` and `onto` are fixed ids.

A hunk that is missing or named twice is `invalid`. A path that is not in conflict is allowed only with a `changeset_create` form; that is how a caller moves an edit to `moved_to`. Paths left out come back as a new `conflict`. Without `mode`, the path gets the merged mode, else that of the branch side, else that of the change side. What the caller sends goes through the same code as in `changeset_create`, with the same checks and the same reasons for a wrong path (`writing.md`). The result is a draft like any other, and a later version of the same change.

A person with a clone needs none of this: `git pull --rebase`, an editor and a push do the same. `tal changeset combine --edit` opens the hunks in an editor for work without a clone (`checkout.md`).

**Worked example.** An agent has the chain A, B on an old `main`. B and `main` changed line 41 of `client/http.go`.

1. `land(source=B, ref=main)` answers the `conflict` above: A is done as A', B conflicts.
2. The agent sends `next` with `resolve: [{"path":"client/http.go","hunks":[{"n":1,"text":"\treturn retry(3, func() error { return c.send(r.WithTrace()) })\n"}]}]`. The answer has `head`: B'.
3. `land(source=B', ref=main)`. A' and B' stand on the tip, so both land with these ids. If `main` moved again in another file, they are rebased once more, without a new conflict.

## How `land` works

1. Resolve `source` in its repository. Check the right `land` on the ref.
2. **Landed before?** Answer the old result with `already: true` in three cases: `request_key` has a move with the same `launched_by` and the tip still contains its result; `landed` has a row for this ref and `source` and the tip still contains its `landed_id`; the tip contains `source` itself. If a forced push dropped the result, the work is gone, so go on. A `request_key` whose result was dropped is `invalid`: the caller sends a new key. A key that another starter used under the same shared identity is `invalid` too (`access.md`). A caller that sent no key calls again (`servers.md`, "A lost answer"). A `request_key` belongs to one move: with a source that this move did not land and that its result does not contain, the answer is `invalid`, reason `request_key`.
   - The third case does not hold if a merge with a resolution brought `source` in, so that its work may be missing: `invalid`, reason `resolved_in_merge`. The way out is a `pick` of `source`.
   - The `mapping` of a repeated answer comes from `landed`, so it can be shorter than the first one.
3. Take a lock in memory for this ref. Wait at most 10 seconds, then `unavailable`. This only avoids useless work; the compare-and-swap in step 8 gives the correctness.
4. Read the tip. **Look for a candidate**: a living draft of this repository with a row in `origins` for the same account and the same `launched_by` (both NULL counts as the same) with `via = 'land'`, and a row in `rewrites` where `from_id` is `source`, `onto_id` is the tip and `how` is equal. The account is read from `origins`, because `drafts.principal_id` can be NULL. If the call has a `message`, the candidate must have it too. If there is one, use the newest. Without this, every repeated `land` would make a new id, and tests would never belong to the right one. Drafts from `changeset_combine` do not count here, because they can hold a resolution that this call did not ask for.
5. Else call `combine`. On a conflict store the finished lower part as drafts and answer.
6. For a dry run: evaluate rights, path rules and checks by reading, and write nothing. The answer is the result or the error that the real call would give now. In a result `move_no` and `event_no` are 0, and an id that does not exist yet is left out. It is advice, because the tip may move.
7. Write the merged contents, then the rows of the new changesets, their `origins`, `rewrites` and drafts. Then write git objects into the git copy, as one pack: those of the value that will land and of all its ancestors, down to the commits that a ref of the copy reaches. This includes drafts that land with their own id. Their objects may exist only in the store, and git refuses a branch whose commit is not there `[P]`. The code is step 3 of "Opening the git copy" in `servers.md`.
   - If the copy already has one of these commits although no ref reaches it, first take the maintenance lock of the repository and keep it until the call ends, also when step 8 begins again at step 4. Wait at most 10 seconds, then `unavailable`. Without the lock, a repack that runs at this moment deletes the old objects, although they were written again. New ones are safe `[P]`.
   - A push to `refs/for` has just written the commits that it brought, and it holds the lock already if it needs it (`git-side.md`). Do not write these commits again, and do not take the lock twice.
   - If the copy is absent, or closed by a removal, write nothing here. Whoever opens it derives the objects from the rows.

   The point `land.objects_in_copy` of `quality.md` stands after this write.
8. Call `moveRefs` with the tip of step 4 as the old value. It also gets `source`, `source_repo` and the pairs (new changeset, its source) for the gate, and `how`, `source` and the number of merged files for the event. Rights, path rules and checks are evaluated there. If the tip is another one now, go to step 4, at most three times, then `unavailable`.
9. In the same transaction write `landed` rows: for each pair of `mapping`, for each changeset in `rewrites` that its source came from, and further back. So a caller can ask "where did my change land" for any earlier version, also after a merge queue rebuilt it. `pick` and `revert` rows are not followed, and rows with `resolved_files` above 0 neither (see "Security"). `resolved_files` is at least 1 for every result that may lack work of its sources: after a `resolve`, after a `since` that leaves out what `onto` does not have, and in each result above such a one. A `squash` sets it for a lower changeset of which a changed path has another entry in the tree of `source`, and writes no `landed` row for that changeset. An existing row stays if the tip still contained its `landed_id`; otherwise it is replaced. Close the changes of these sources ("The stable name of a change").
10. The git copy, the event and the answer follow (`syncCopy` in `events.md`).

**The first land.** If the default branch does not exist, there is nothing to combine with. `land` checks the path rules and checks as always and creates the branch at `source`, with unchanged ids and merges included. The old value in step 8 is "absent", and `old` is `null`. `squash` and `merge` are `invalid` here. If two callers do this at once, the second one meets the new branch: its own root changeset is then rebased like any other.

If `combine` returned an empty plan because every change is already on the branch, nothing moves. `landed` gets rows with the tip and its `move_no`, by the rule of step 9, and the answer has `already: true`.

**Landing again after a revert.** A `land` of the same source answers `already: true` with the old landed id, although a later revert took the change out: the branch still contains it. That is on purpose: a retry must not land twice. To bring it back, revert the revert, or `pick` the landed changeset onto the branch and land the new draft.

**A reverted merge.** After the revert of a merge, a second merge of the same branch brings only the new commits. The first ones count as merged. Git behaves the same `[P]`. The field `note` in the answer of `revert` for a merge says so and names the way back: revert the revert first.

## Checks and merged results

A check belongs to one changeset id. The gate is in `checks.md`; this is what it means for a land. For each required check of the branch, it accepts a `pass` on the new tip. It also accepts a `pass` on `source`, if both are true:

1. The rule does not demand the exact result (`ref_rules.on_result = 0`).
2. For each new changeset, each changed path has the same entry there as in its source. A merged file is nearly always different, and so is a file that took its mode from the branch side. The gate compares entries and does not look at `merged_files`.

If the gate refuses, the candidate stays as a draft, and each missing check is marked requested:

- **on `source`**, if both conditions hold. A `pass` there stays good when the branch moves again.
- **on the candidate** in every other case.

`details` is `{"candidate": "…", "missing": ["test"], "on_source": []}`; `on_source` lists the names that were asked for on the source. `candidate` is absent if `source` itself would land. The caller waits with `check_list` on the changeset that has the missing name, and calls `land` again **with the same source**. If the tip did not move, step 4 finds the candidate and exactly the tested id lands. If it moved, there is a new candidate, and only the names on the source still count. With `source_repo`, a refused land also makes `source` a draft of `repo` and copies its rows of `lfs_objects`, so that a runner of `repo` can read it.

So: on a branch without required checks a merged file lands untested, as with `git rebase`. The answer, the event and the row in `rewrites` show it. On a branch with required checks it never does.

**Two changes that pass alone and break together.** A renames a function. B adds a call to the old name in another file. Both pass, no path is shared, git merges them cleanly, and the build fails `[P]`. Condition 2 does not catch this, because no content was merged. `on_result = 1` does: only a check on the new tip counts. The price is a race. If tests take time T and other lands come at a rate r, a candidate is still current after its test with a probability of about e^(-r·T): 37 % for a test of 10 minutes and 6 lands an hour. Above that, use a queue. Without `on_result`, the server asks for the test of the new tip after the move (`checks.md`), and a person or a product reverts.

`on_result` belongs to one required check. `test` may demand the exact result while `approval/main` accepts the source.

## A merge queue, as a product

The base has what a queue needs: candidates stacked on each other, checks on drafts, and `exact`. A queue of about 200 lines does this in a loop:

1. Read the tip of `main`. `pile` = tip.
2. For each of the next N requests: `changeset_combine(how, source, onto=pile)`. On a conflict tell the author and skip it. Else `pile` = `head`.
3. `check_set(pile, "test", "requested")` and wait with `check_list`. One test covers the whole pile.
4. `pass`: `land(source=pile, ref=main, how=exact)`. All of the pile lands in one move, with the tested id at the top. `behind`: somebody else moved the branch, go to 1.
5. `fail`: with one request in the pile, tell its author. Else build the first half again on the tip and test it, then the second half on the result. One bad change among 8 costs up to 6 more runs. If both halves pass, the changes were unlucky or the test is unstable; land what passed.

Set `on_result = 1` for `test`, so that nothing can avoid the queue. Then:

- **One request at a time**: the queue only reports a check `queue`, and the author's own token lands. No rights are lent.
- **A pile**: the queue's service lands, so path rules see the service and not the authors. The product must check before it accepts a request: a `land` with `dry_run` and the author's own token returns `denied` if the author may not. Give `land` on `main` to the authors as well for this check; `on_result` still makes them wait for the queue's test.

What we did not copy: GitHub and GitLab test several positions of the queue at the same time and start again behind a failure. A product can do that with the same calls.

## The stable name of a change

Changeset ids never change, so an edit or a rebase gives a new id. `changes` keeps the name. It is 16 random bytes, written as 32 letters from `z` (0) to `k` (15). That is Jujutsu's form, and nobody can confuse it with a changeset id or a git id.

One function runs for every new draft of the tool API, in its transaction. It also runs for a push to `refs/for/<branch>`: for the first-parent chain above what the branch contains, the oldest first, also for commits that the repository had before, and for at most the newest 1,000. A commit that is pushed only to a branch gets no change.

1. The changeset is already a version of a change: nothing to do.
2. **We know the predecessor.** `changeset_create` with `replaces` (refused if that change has landed), or a `rebase` by `changeset_combine` or `land`: next version of the predecessor's change. `squash`: next version of the change of `source`. A dropped changeset gives no version.
3. **The commit names itself.** The label is the value of `Change-Id:` in the last paragraph of the message, else of a `change-id` header; at most 100 visible ASCII characters. If an open change has this label and the same target branch, add a version. Not for `pick`, `revert` and `merge`.
4. Else insert a new change with version 1, with the label if there is one.

Every move of a branch that puts a version of an open change on it closes the change: a `land`, a `ref_set` or a push. It does so only if `changes.target` is that branch, or if `target` is empty and the branch is the default one. A `land` also closes the changes of the earlier versions that step 9 follows. A version counts if the new value of the branch reaches it, over any parent, and the old value did not, also if another branch had it already. What a merge with a resolution brought in stays open, because its work may be missing ("Security"), unless it is on the first-parent chain of the branch. Such a change closes when a new version of it lands.

A forced push that drops the landed result does not open the change again.

A version goes away with its changeset, when the draft expires. So the job `events_expire`, which runs once a day, deletes each change that has no version left, 1,000 at a time.

If one push brings two commits with the same label, the second gets a change without a label. A landed change is closed: the same label then starts a new change. Git keeps the trailer in a cherry-pick, so the target branch is part of the key, as in Gerrit.

| What survives | `git push`, `git clone` | `git commit --amend` | `git rebase`, `git cherry-pick` | Server rebase |
|---|---|---|---|---|
| Trailer `Change-Id:` `[P]` | yes | yes | yes | yes |
| Header `change-id` `[P]` | yes | yes | **no** | yes |

So a git user who edits a change and pushes it again needs the trailer, from Gerrit's `commit-msg` hook. Without it, each push is a new change. The server adds nothing to messages.

**Why a server rebase keeps the header.** Jujutsu 0.48.0 pushed a change, a server rebase wrote it again, and Jujutsu fetched the result. With the header kept, it saw the same change, moved its bookmark and rebased the work on top, with no "divergent" mark. With the header dropped, the landed commit was a stranger with a new id `[P]`.

`change_get` also returns `on`: for each parent that belongs to a change, `{change_id, version, latest}`. If `version` is lower than `latest`, the chain stands on an old version and needs a restack.

**Restack.** M was edited to M', and T is the top of what stood on M: `changeset_combine(how=rebase, source=T, since=M, onto=M')`. The whole upper part moves, and each changeset becomes the next version of its change.

## What a review product needs

- **Versions of a stack**: `change_get`, and the parents in `changeset_get`.
- **Drafts for a git user**: `git fetch origin refs/changes/<change_id>/<version>`, or `refs/changes/<change_id>/*` for all versions.
  1. These names are never advertised. `git upload-pack` gets `-c uploadpack.hideRefs=refs/changes`, and `git receive-pack` always gets `-c receive.hideRefs=refs/changes`. Without the second one, `git push --mirror` from a clone asks to delete them `[P]`.
  2. In protocol version 2 the client sends `ref-prefix` lines. If one starts with `refs/changes/<32 letters>/`, the server first writes the git objects of those versions into the copy, creates the refs there, and adds `-c uploadpack.hideRefs=!refs/changes/<change_id>` for this request, for at most 100 changes. A wildcard over all changes gets nothing. Over SSH one `git upload-pack` for the whole session cannot do this, because its options are fixed before the client sends a name `[P]`. So there too the server starts one `git upload-pack --stateless-rpc` for each request (`git-side.md`).
  3. So a draft costs nothing on the git side until somebody asks for it. A clone and a plain `git fetch` never see one `[P]`. The refs are derived: the ref of an expired draft goes at the next list request for its change, and all of them go before a repack.
  4. A push to `refs/changes/` is refused. A client with protocol version 0 cannot fetch by this name.
  5. The home does this. A server with a read copy sends a request to the home if it has a `ref-prefix` under `refs/changes/`, or if it wants an id that the read copy does not have. The second half is needed because a fetch is two requests, and only the first has the name `[P]`.
  6. These refs count as refs of the repository in the check of wanted ids, because every reader may read its drafts anyway.
- **Compare two versions.** `diff(base=v1, rev=v2)` also shows what came from `main` if the base moved. To remove that: `changeset_combine(how=rebase, source=v1, onto=<parent of v2>)`, then `diff` from that draft to v2. With git: `git range-diff`. No operation of its own.
- **Comments that follow lines** belong to the product. It stores changeset, path, side and line. For a new version it asks `diff` for that path without context lines and goes through the hunks in order. A hunk that ends before the line adds `new_lines - old_lines`. A hunk that covers the line makes the comment outdated. Else the comment moves by the sum. If the path is gone, the comment is outdated.
- **Review before a land from git.** Require a check that only the product can report. `git push origin HEAD:refs/for/main` is then refused and kept as a version, the product sees the requested check, and after its `pass` the same push lands.

### `refs/for/<branch>` with a merge commit

The handler calls `land` like this:

1. The lowest pushed changeset stands on the tip, or the default branch does not exist yet: `how = rebase`. Nothing is rewritten, so all ids stay, merges included.
2. Else, if the chain has a merge: `how = merge`. Nobody's ids change, and `git pull` followed by this push works.
3. Else `how = rebase`.

## Lock files and generated files

Two changes that each add a dependency touch the same lines of a lock file. A clean text merge of such a file is worse than a conflict: it can be a file that no tool would write. The answer is git's own attribute, in the repository:

```
package-lock.json -merge
*.pb.go           -merge
CHANGELOG.md      merge=union
```

With `-merge`, the path is a conflict `no_merge` as soon as both sides changed it. The next step for the agent: take the branch side, run the tool that writes the file, and send the result as `text` or `content_id`. The server never runs such a tool, because that is code from the repository. `union` keeps the lines of both sides and suits lists where the order does not matter.

## When things fail

| Event | Outcome |
|---|---|
| The server stops during a merge | Nothing is written. Temporary directories are deleted at start. |
| The server stops after writing contents or drafts, before `moveRefs` | Unused rows. The candidate expires as a draft, or the next `land` finds it. |
| The server stops after the branch moved | The repair in `events.md` brings the copy up to date. A repeated `land` answers from `landed`. |
| The answer of `changeset_combine` is lost | The caller sends it again and gets a second draft with another time and id. The first one expires. |
| Two callers land on one branch | One waits for the lock in memory, then plans on the new tip. |
| A forced push drops a landed change | The same `land` lands it again and replaces the row in `landed`. |
| One land merges for a long time, 60 seconds at most | Other lands on this branch get `unavailable` after 10 seconds. Only an account that may land there can cause it. Pushes do not wait. |
| A repack runs, and the copy has old objects of the draft that will land | The land waits up to 10 seconds, then `unavailable`. |
| A push moves the branch between plan and move | The compare-and-swap fails, and the land plans again, at most three times. |
| The home changes during a land | The epoch check in `moveRefs` refuses. The server that got the call tries again at the new home, up to 3 tries within 90 seconds (`servers.md`). Only if that fails, the caller gets `unavailable` and tries again. |
| `git merge-file` is missing or fails | `unavailable`, never a guess. Lands without a merged file go on. |
| A content of the merge is a leaked secret | During the block: `unavailable`. Afterwards the masked content merges like any other. In the phase `hold` of a removal, a land is `unavailable` too if it is on a changeset that still waits for its new git id, has a literal of the removal, or brings a new version of a path that it erases. The phase is short, except after a push took a new git id (`removal.md`). |
| A test passes on the source, and the tip has moved | The change lands, unless a file must be merged now or the rule wants the exact result. |
| A test passes on a candidate, and the tip has moved | A new candidate, `checks_missing` again. |

## Security

- **Reading through a merge.** `source`, `since` and `onto` must each be readable in the repository that the caller names. Else a conflict would show a private file of another fork. The answer for an unreadable id is `not_found`.
- **A forged history.** A pushed merge can claim any parents. The server never trusts that claim for rules: path rules look at the difference between the old tip and the result, which the server computed.
- **Revert and pick bring back old contents** that the caller never uploaded. That is allowed, because the server takes them from a changeset that the caller may read.
- **A false "already landed".** Somebody combines another person's draft, throws its content away in `resolve`, and lands the result. If `landed` then had a row for the original, its author's own `land` would answer `already: true`, and the work would be missing, and nobody would get an error. So a result with a resolution counts for its own id only. The same holds for a result that left work out with `since` or in a `squash` (step 9 of "How `land` works"), and `land` refuses to answer `already` for a source that a resolved merge brought in (step 2). Two limits stay. The server cannot see that a pushed merge, as `git merge -s ours` makes it, dropped work. And a rebase of a descendant of dropped work leaves that work out, as in git.
- **Labels are claims.** Anybody with `write` can push a commit with somebody else's `Change-Id`, or name another draft in `replaces`, and so add a version. Each version keeps its real creator in `origins`. Checks and approvals belong to changeset ids, so no approval moves to the new version. A product must show who made each version.
- **Work for the server.** A hostile pair of files can keep a diff busy: two versions of 8 MiB with only two different lines ran for more than 25 seconds before we stopped them `[P]`. The size limits, the time limit and the number of processes hold it. `calls_at_once` limits one caller.
- **Conflict text is data** written by other people. It stays in its own fields, and the tool description says so.
- **Hostile input to git.** `git merge-file` reads hostile text in C. It runs without a repository and without configuration, as the account that also runs `git upload-pack`.

## Left out

| Left out | Why | What would bring it back |
|---|---|---|
| Rename detection | Measured gain close to zero; a wrong guess puts an edit into the wrong file | Many `delete_edit` conflicts with `moved_to` in the request log |
| Merge drivers of the user | They are programs from outside | Nothing |
| Structural merge of code | No complete tool, and it can be a product: a `resolve` list from a program looks the same as from an agent | |
| Stored conflicts, as in Jujutsu | A git client cannot read them | |
| `ours` and `theirs` as a strategy for all paths | It drops work silently. `take` for each path does it openly. | |
| A merge with more than two parents, or a revert against the second parent | Rare. Git can make both in a clone. | A real request |
| A setting for the allowed ways to land | Nobody asked | A team that lets agents land directly and wants a linear history |
| Automatic retry when the tip moved during a test | It would act later with somebody's rights | See the queue |
| An operation that compares versions, `refs/for` that only stores | Two calls, or a required check, do it | |

## Tests that prove it

1. **Replay.** For the last 2,000 merges of three public repositories, `combine(merge)` on imported changesets gives the tree of `git merge-tree`, or both report a conflict. Where only one is clean, the test lists the merge by id with the reason: a rename, or several bases.
2. **Replay of picks and reverts**: 700 random commits of each repository, picked and reverted onto other tips, against `git merge-tree --merge-base`.
3. **The parser.** 3,000 random triples whose lines include conflict markers and CRLF: all hunks as `branch` give the bytes of `git merge-file --ours`, as `change` those of `--theirs`.
4. **Chain.** A chain of 5 where 2 and 4 conflict: two rounds of `next` end with 5 new changesets, and no resolution is sent twice.
5. **Determinism.** Move the branch 100 times while the caller answers a conflict. The hunk numbers stay.
6. **Race.** 50 callers land on one branch, each in its own line of one file. All land, every line is there, `move_no` has no gap. On both databases.
7. **Untested result.** Two changes to one file, both with `pass`. The first lands. The second is refused with a candidate and an empty `on_source`, and after a `pass` there exactly that id is on the branch. Two changes to two files without a `pass`: the second is asked for on its source, and its `pass` lands after the first one moved the branch.
8. **`on_result`.** The example with the renamed function: with 0 it lands and the build is broken; with 1 it is refused.
9. **Queue.** The loop above as a test program, with 16 requests of which one is bad: 15 land, and `landed` answers for every original id.
10. **False landing.** Combine a stranger's draft with `take: branch` for its only file and land it. The stranger's `land` does not answer `already`. With a token limited to `docs`, a `resolve` for a path in `src` is `denied`.
11. **Fork leak.** A private changeset of the source as `source`, `since` and `onto` from a fork: `not_found` each time, and never a hunk.
12. **Drafts over git**, each over HTTPS and over SSH. `git ls-remote` and `git clone` show no `refs/changes`. `git fetch origin refs/changes/<id>/2` works with git 2.43 and the newest git. Afterwards `git clone --bare` and `git push --mirror` say "Everything up-to-date". Another user's read token works, no token does not.
13. **Names.** Amend and push with the trailer: version 2. The same with the header only: version 2 after `--amend`, a new change after `git rebase`. 20 pushes at once with one label: one change, versions 1 to 20.
14. **Dropped by force.** Land, force the branch back, land again: it lands again, and a third call answers `already: true` with the second result.
15. **A top that changes nothing.** The top changeset of a chain is already on the branch, and a check is required. Two calls of `land` name the same candidate.
16. **First land.** Two callers land on a new repository at once. One creates `main` with its own id, the other is rebased onto it.
17. **A draft lands with its own id.** With drafts of `changeset_create`: the first land; `rebase` and `exact` on the tip; `merge`; the same from a fork. After each, the event is shown, `git clone` works, and `git fsck` is clean. Again with a draft whose objects have been in the copy for two days, while a repack runs.
18. **Memory.** 40 clean merges of files with 2 MiB each in one call: `too_large`, and no row and no file is written.
19. **`tal verify`** passes after all of the above: each new id is recomputed.

## Checked and not checked

All on 2026-12-27, with git 2.43.0, Go 1.27.5, PostgreSQL 16 and SQLite (modernc). The machine was busy with other work all the time, so the times are too high.

**Run: real merges.** Every merge with two parents of two public repositories, and the last 8,000 of git's own: 16,235 merges. 15,893 have one merge base. In 6,332 of them both sides changed a file in common, and merging text made 5,289 of those clean. The other ones conflict. This compares each such file:

| Method, against `git merge-tree` | Same clean result | Both conflict | Only this one conflicts | Only git conflicts | **Both clean, but different** |
|---|---|---|---|---|---|
| `git merge-file` | 15,691 | 1,828 | 5 | 2 | **0** |
| Own three-way merge over a Go diff library | 15,591 | 1,729 | 77 | 101 | **28** |

The file that people committed differs from the clean result in 92 files with `git merge-file` and in 157 with the own merge. We read one of the 28: three added lines went into the neighbouring test function. The likely reason is that git moves an edit to a standard place when it can slide, and the library does not. Two other diff methods had the same fault. One ready merge library crashed on real files. Another gave a different clean result for most files; we did not look for the reason.

**Run: whole trees.** The step by path, against `git merge-tree`: 14,790 merges clean in both, 1,032 conflicts in both, 70 clean only in git (68 of them because of the entry rules: renames), 1 clean only here. In the 29 clean cases that a first, rough comparison marked as different, a comparison path by path found no difference.

**Run: picks and reverts.** 4,100 cases on old and new tips, with `git merge-tree --merge-base` as the reference: 4,277 files clean and equal, 3,988 conflicts in both, 8 where only one conflicts, none different. That reference itself was compared with the real `git revert` and `git cherry-pick -x` in 120 cases of one repository: 55 equal trees, 63 conflicts in both, and 2 where git refuses because nothing would change.

**Run: the rest.**

- Time for one file of 778 lines: 9 ms with the start of the process, of which 7 ms are the start alone. Median in the replay: 14 to 39 ms, on the busy machine.
- Several merge bases: the numbers above. A script did the steps with `git merge-tree` for each inner merge, not with our own function.
- The parser, on all files and on random ones. It skipped 729 random cases without a final newline, because the plain call treats them differently; hand-written cases cover that rule.
- The tables, on both databases inside the complete `schema.sql`: 20 writers at once gave versions 1 to 20 of one change. Landing frees the label. Deleting a changeset deletes its version. The query for a candidate finds it for a dropped top changeset, and not for another tip. A `landed` row is kept or replaced as told. The way back through `rewrites` stops at a resolution. The two rules for `tal verify` are silent on good rows and report their damage.
- `change-id` header and trailer through push, clone, amend, rebase and cherry-pick, with `receive.fsckObjects=true`. The round trip with Jujutsu 0.48.0.
- `ref-prefix` lines of the client for each form of fetch, and `uploadpack.hideRefs`, with protocol versions 0 and 2.
- `refs/changes` over SSH, with a stand-in for the `ssh` program: with one process for the session the fetch of a draft fails; with one process for each request it works, and so does a clone with `--depth 1 --filter=blob:none`. The second request has the wanted id and no name. `git push --mirror` asks to delete the draft's ref, and does not with `receive.hideRefs`.
- The renamed function that breaks the build, the merge by a writer limited to `docs`, the attack with an old file, and the reverted merge: with git commands, not with the server.
- `git check-attr merge` in a directory with only `.gitattributes`.
- `git update-ref --stdin` with one good ref and one whose commit is absent: exit 128, and neither ref was set. A `git repack --cruft` that we held for two seconds: a pack that came meanwhile stayed, and an old pack that was written again meanwhile was gone.
- The Go types above compile together with those of `reading.md` and `writing.md`, and the example of a conflict goes through `Conflict` without a change.

**Read, on 2026-12-27:** Jujutsu and git (`docs.jj-vcs.dev/latest/git-compatibility/`), Gerrit on `Change-Id` and uploads (`gerrit-review.googlesource.com/Documentation/user-changeid.html`, `user-upload.html`), GitHub's merge queue (`docs.github.com`, "Managing a merge queue"), GitLab's merge trains (`docs.gitlab.com/ci/pipelines/merge_trains/`), git's `gitattributes` and `merge-file` texts and source. A web search showed a patch on the git list in April 2026 that keeps `change-id` in `git rebase`; we could not open it, and git's source of 2026-12-24 does not have it.

**Not checked:** `combine`, `land` and the gate as Go code of the server. The maintenance lock in `land`. The limits (8 MiB, 64 MiB, 10 s, 4 processes, 60 s, 100 inner merges) are guesses. The materialised `refs/changes` inside the real handler, and a real SSH server. The kind `case`, the checks of `resolve`, the path limits of a token, the rows in `lfs_objects` after a combine from a fork, and the first land are text only. The queue loop. `git range-diff` with these refs. The formula for the race assumes that lands arrive at random.

**Built (2026-12-29):** `changeset_combine` with all five kinds and several merge bases, `land` with all four ways and from a fork, the names of changes, `change_get`, `change_list` and `refs/changes` over HTTPS and SSH, as Go code with tests on one machine. The merge tests compare with `git merge-tree`, without rename detection, on made histories. So the sentence above that `combine`, `land` and the gate were not checked as code holds for 2026-12-27 only, and so does its list of what is text only. The rows in `lfs_objects` are tested after a `land` from a fork, not after a `changeset_combine`. Not run: tests 1 and 2 on public repositories, git newer than 2.43, a fetch by name without a token, the header-only name of test 13 through git. Not built: `tal changeset combine --edit`, which comes with the client.
