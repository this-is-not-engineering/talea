# Writing through the API

This part describes how content enters the store without git: one operation, `changeset_create`, and one upload route for bytes that do not fit in JSON. The main decision: a caller names the changeset at which it read the files (`parent_id`) and sends changes against that state. The server checks each change against exactly that state, stores one draft, and moves no branch. `land` moves the branch, in a second call.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| Creating and landing are two calls. | A draft can be tested and reviewed. A create needs no lock on the repository, so any server can run it. | A create that also moves a branch, as in most forges. Two callers would then fight for the branch while they still write files. |
| `parent_id` is a full changeset id or `null`, never a branch. The key is required. | It states which files the caller has seen. A branch can move between the read and the write. | "Default: the tip of the branch". The server would then apply old edits to new files. |
| To replace a whole file, the caller sends the content id it read (`base_content_id`). An edit proves the same with its `old` text. | An agent cannot overwrite work that it has not seen. | A warning, or a `force` field. An agent would learn to send it always. |
| Edits work on the raw bytes of the parent's file. Each `old` stands there exactly once. | The bytes outside of the edits stay as they are, also in a file that is not UTF-8. | Line numbers and patches. Models count lines badly. |
| Author and committer are the caller's account. There is no input for them. | A name in a commit is then something the server knows, not something the caller claims. | An `author` field. A migration or a proxy uses push or import. |
| One wrong path refuses the whole call, and the answer lists all wrong paths. | A draft is complete or does not exist. The agent repairs everything in one more call. | A draft from the good paths. Stop at the first fault. |
| A repeat with the same `time` gives the same changeset. No request key. | The id is a hash of the content, so the content is the key. | A table of request keys. |
| An upload is one `PUT` that starts again when it breaks. | Simple for client and server. Bytes that arrived twice are stored once. | Upload sessions with parts and offsets. |

## `changeset_create`

`POST /v1/changeset_create`, MCP tool `changeset_create`, `tal changeset create`.

| Operation | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `changeset_create` | see "Input" | see "Output" | `write` | `not_found`, `denied`, `conflict`, `invalid`, `too_large`, `rate_limited`, `unavailable` | 1; `replaces` 5 | yes |

### Input

| Field | Rule |
|---|---|
| `repo` | `owner/name` or the repository id |
| `parent_id` | Required. The full id of a changeset that is readable in this repository, or `null` for a changeset without a parent. |
| `message` | The rules of [format.md](format.md), and the first line is not blank. The server adds a line feed at the end if there is none, and changes nothing else. A co-author goes into a `Co-authored-by:` line. |
| `changes` | 1 to 2,000. Each path once. |
| `replaces` | Step 5. The full id of a draft that this changeset replaces. |
| `time` | Whole seconds since 1970. Default: now. At most 15 minutes ahead and 24 hours behind the server. |

One change:

| Field | Rule |
|---|---|
| `path` | Without `/` in front: the plain path. With it: the form for names that are not UTF-8 or hold hidden characters ([reading.md](reading.md)). A **new** path must follow the rules in `format.md`. A bad old name can still be edited, deleted or moved away. |
| One content form | Exactly one of the six in the next table |
| `base_content_id` | See "The base check" |
| `mode` | `file`, `exec` or `link`. Default: as in the parent; for a new path `file`. With `from`, the mode of the source. |

### Content forms

[large-files.md](large-files.md) defines the forms, line-end conversion and LFS. A caller needs this much:

| Form | Use | Base needed when the path exists |
|---|---|---|
| `edits: [{old, new}]` | Change parts of a text file | no: `old` is the proof |
| `text` | A new file, a whole file, or the target of a link | yes |
| `content_id` | Bytes that this account uploaded: binary, large, or not UTF-8 | yes |
| `from: {rev, path}` | Copy a file, link or submodule from any readable revision | yes |
| `submodule_id` | Set the commit of a submodule, 40 hex digits | no |
| `delete: true` | Remove one file, link or submodule | no, but checked if sent |

**The changes are one set, not a script.** All of them apply to the parent at once, and their order means nothing. `edits` read the parent's file, and `from` reads the revision it names. So two files can swap their content in one call `[P]`.

- **Move a file:** `from` the old path at `parent_id`, plus `delete` of the old path. Git and `diff` show a rename.
- **Change only the mode:** `from` the same path at `parent_id`, with the new `mode`.
- **Move and edit:** send the whole new `text` and delete the old path. Or make two drafts, one on the other.
- **A directory** cannot be named. To delete it, name each file. A file may take the place of a directory only if the same call deletes every file in it `[P]`.

**Modes.** `mode` is not allowed with `delete` and `submodule_id`. With `mode: "link"` the content is the target: 1 to 4,095 bytes, without NUL and line feed, because a line feed at the end is nearly always a mistake. Links get no line-end or LFS handling. To turn an existing link into a file or back, `mode` must be given.

A change that would store what is already there is dropped. If nothing remains, the answer is `invalid` with `no_changes`, as `git commit` does.

### Edit rules

```go
// ApplyEdits finds every old text in b, the parent's file, never in the result of another edit.
// It leaves Path of a fault empty. The caller fills it in.
func ApplyEdits(b []byte, edits []Edit) (out []byte, faults []Fault)

// Fault is one entry of details.paths. "Errors" has the reasons.
type Fault struct {
	Path   string `json:"path"` // as the caller sent it
	Reason string `json:"reason"`
	Edit   int    `json:"edit,omitempty"`  // number of the edit, from 1
	Lines  []int  `json:"lines,omitempty"` // for old_not_unique
	Other  string `json:"other,omitempty"` // for case_clash
	Text   string `json:"text,omitempty"`  // for git_check
}
```

`Edit` is under "The MCP tool". All these types are in `internal/merge`.

1. The file has at most 1 MiB, no NUL in its first 8,000 bytes, and is not a link, a submodule or an LFS file.
2. `old` is not empty and stands exactly once in `b`. Places that overlap count: `aa` stands twice in `aaa`. If it stands more often, the answer names the lines of the first five places, so the agent can send more text around it.
3. No two edits touch the same byte. They may touch each other.
4. **Line ends.** If every line of the file ends in CRLF, `file_read` shows plain line feeds. The server then reads a line feed in `old` and `new` as CRLF. The same applies to the whole `text` for such a file. In a file with mixed line ends nothing is converted, and `\r` must be sent. To change the line ends of a file, use `content_id`.
5. **Not UTF-8.** `file_read` shows a wrong byte as U+FFFD. `old` with U+FFFD is refused, and so is `new` with U+FFFD if the file is not valid UTF-8. An edit of the other lines works and keeps the wrong bytes `[P]`. `new` is always written as UTF-8. Whole `text` for such a file is refused, because the caller saw a damaged picture of it; use `content_id`.
6. After the edits, `.gitattributes` are applied, as `git add` does. If the stored bytes differ from what was sent, the path is in `normalized_paths`.

There are at most 100 edits in a file and 1,000 in a call. The worst case we could make, 1,000 long texts that nearly match everywhere in 1 MiB, took 2 to 3 seconds on a busy machine `[P]`.

### The base check

- `base_content_id` is the `content_id` that `file_read` gave for this path. It must be equal to the content at `parent_id`. For an LFS file it is the id of the pointer.
- It is needed for `text`, `content_id` and `from`, if the path holds a file or a link in the parent and the content would change.
- For `edits` and `delete` it is optional. If it is sent, it is checked.
- If the path does not exist in the parent, a base that was sent does not match.

| Case | Code | `reason` |
|---|---|---|
| The path exists, no base was sent | `invalid` | `base_needed` |
| Another base, or the path is gone | `conflict` | `base_changed` |

The answer does **not** give the present content id. Otherwise the agent would put it in and overwrite the file unseen. It gives `next`: a `file_read` of these paths at `parent_id`.

This check compares with the parent. If the *branch* moved after the read, the create still works, and `land` then merges or reports a conflict ([merging.md](merging.md)). Together the two leave no way to lose work silently.

### Output

| Field | Meaning |
|---|---|
| `changeset_id`, `git_id` | The new draft, and its commit id in git |
| `time` | The time in the commit. Send it again to repeat the call. |
| `existed` | This changeset was readable in this repository before the call. It never says that another fork has it. |
| `expires_at` | When the draft ends if no branch or tag reaches it. Microseconds, as every other time in results. |
| `lfs_paths` | Files that were stored as an LFS pointer |
| `normalized_paths` | Files whose stored bytes differ from the bytes sent |

`time` is the only time in seconds, because that is what a git commit holds. A value that looks like milliseconds or microseconds is refused with a text that says so.

Over MCP the answer is text:

```
== draft 3f2a…(64 digits), git 90ce…(40 digits)
== 2 files changed: client/http.go, client/retry.go
== line ends changed to LF by .gitattributes: client/retry.go
== it is on no branch and expires 2027-01-10. Next: land(repo, ref, source=<the draft>)
```

### Author, committer, time and signature

The author line and the committer line are the same: name and address of the caller's account ([access.md](access.md)), `time`, and `+0000`. For an agent this is the agent, not its owner. For a run under a shared identity it is the service, not who started it. The commit has the server's signature.

`acting_for` is not an input. It is the `label` of the token, for example a model and a run. The server copies it into `origins` with the account, the channel and, for a run under a shared identity, who started it. It is not part of the commit, so another label gives the same id. The first row of `origins` for a repository stays.

### Repeat a call

The id depends on parent, paths, contents, modes, message, account and time. So:

- **With `time`:** the repeat gives the same `changeset_id` and `git_id`, `existed: true`, and a later `expires_at`. Sixty equal calls at once through two stores made one row, and exactly one answer had `existed: false` `[P]`. This works for 24 hours, the window of `time`.
- **Without `time`:** a repeat in another second makes a second draft. It expires.
- **Another account:** another id, because the name is in the commit.
- **After a change of the signing key:** another id.

`tal`, the client library and `wc_commit` always send `time`. The limit `open_drafts` does not count a draft that exists already.

### Parents

- **First changeset of an empty repository.** `parent_id: null`, then `land` on the default branch, which creates it. Another branch is created with `ref_set`.
- **`null` later** is allowed. History may have several roots. Nothing is overwritten: `land` compares with an empty base, so a path that exists on both sides is a conflict.
- **A draft on a draft** makes a stack. The parent may belong to another account in the same repository. The server extends the drafts below it.
- **A draft of another fork** is `not_found`, with the same text as an id that does not exist.
- **More than one parent** is not possible here. A merge comes from `changeset_combine`.
- **Across a fork.** There is no `source_repo` here: `parent_id`, `replaces` and `from.rev` are read in this repository, so a fork builds on its own ids. A change crosses a fork with `changeset_combine` or `land` ([merging.md](merging.md)).
- **`replaces`** makes the new changeset the next version of the same change. If that change has landed, the answer is `conflict`, reason `landed`, with `landed_id`: start from the branch. If two callers replace one draft at the same time, both succeed and get two version numbers.

A repository in mode `following` accepts drafts. One in mode `archived` answers `denied`. While a removal runs, creates go on, and a commit may get a new git id afterwards. In its phase `hold` some creates answer `unavailable`: on a parent that waits for its new git id, with one of its literals, with a new version of a path that it erases, or with the header `x-duplicate`. An upload of a content with one of its literals does too. The phase is short, except after a push took a new git id ([removal.md](removal.md)).

### Errors

The error object is that of every operation ([reading.md](reading.md)). These are its `code` and `details` here:

| Code | When | `details` |
|---|---|---|
| `not_found` | No such repository, parent, `replaces` or `from.rev`, or not readable | `field`, `path?` |
| `denied` | No right `write` | `right`, `lacks`: `token` or `account` |
| `denied` | The token covers only some paths | `lacks: "token"`, `paths` |
| `denied` | Archived repository | `reason: "archived"` |
| `denied` | Content, message or name was removed from this server | `reason: "removed"`, `removal_id`, `paths` |
| `conflict` | All faults are `base_changed` | `paths`, `next` |
| `conflict` | `replaces` names a landed change | `reason: "landed"`, `landed_id` |
| `invalid` | A field of the call | `field`, `reason`: `json`, `not_full_id` (with `full_id` if one fits), `message`, `time`, `no_changes` |
| `invalid` | One or more paths | `paths` |
| `too_large` | A limit below | `limit`, `max`, `value`, `path?` |
| `rate_limited` | A limit of the account | `limit`, `max` |
| `unavailable` | Database, disk, object store or `git` failed, a removal in the phase `hold` cannot take the data yet, or a file is blocked by a removal. Repeat the call later. | |

`details.paths` holds up to 50 entries `{path, reason, edit?, lines?, other?, text?}` and `more` with the number of the rest. `edit` is the number of the edit, from 1. The reasons:

| Group | `reason` |
|---|---|
| The change | `path`, `path_twice`, `one_form`, `mode`, `link_target`, `submodule_id` |
| The tree | `no_such_path`, `no_such_file`, `is_directory`, `file_in_the_way`, `directory_in_the_way`, `case_clash` (`other` is the second name) |
| Edits | `old_empty`, `old_not_found`, `old_not_unique` (`lines`), `edits_overlap`, `replacement_character`, `binary` |
| Content | `base_needed`, `base_changed`, `base_not_utf8`, `not_uploaded`, `no_source`, `lfs_path`, `lfs_object_missing`, `attributes_slow` (a pattern in `.gitattributes`; `path` is the first one that git did not answer), `git_check` (`text` is git's line) |

If the base is wrong **and** something else is wrong, the code is `invalid`, and `paths` has both. `conflict` thus always means: read again and repeat.

A short id is refused in a write, because it may fit another changeset tomorrow. The answer gives the full id if exactly one fits.

### Limits

| Limit | Value |
|---|---|
| Request body | 4 MiB |
| Changes, edits | 2,000 changes, 1,000 edits in all, 100 in a file |
| File for `edits` | 1 MiB |
| Ordinary content | 100 MiB. Above that only as an LFS file, up to 5 GiB (step 5). |
| Message | 64 KiB |
| `.gitattributes` files above the changed paths | 1 MiB in all |
| Work for one call | 50 seconds, then `too_large` with `limit: "time"`: send fewer files |

Inline text counts for `upload_bytes_per_day` like an upload, at least 4 KiB for each new content. More than 2,000 files: a stack of drafts, or a push.

## From request to row

| # | Step | Package |
|---|---|---|
| 1 | Find account and token. Count the call. | `access` |
| 2 | Read the body up to 4 MiB. Check it with `jsontext.Value.IsValid`. Decode, and refuse unknown fields. | `api` |
| 3 | Resolve the repository. Check `write` and the mode. Check message and time. | `access`, `format` |
| 4 | Check that `parent_id`, `replaces` and each `from.rev` are readable here. Load the tree nodes on the changed paths; the lookup stops at an entry that is no directory. | `store` |
| 5 | Check each change by itself: path, form, mode, token paths. | `format`, `access`, `merge` |
| 6 | Get the bytes: apply edits, take `text`, find the upload row, or copy the entry of `from`. | `merge` |
| 7 | Compute the names in the new tree. Refuse a file under a file, and names that differ only in case. | `store`, `access` |
| 8 | Read `text`, `crlf`, `eol` and `filter` with `gitcopy.Attributes`, killed after 5 seconds (`attributes_slow`). Convert line ends with `format.ToStored`, and LFS files. Check pointers ([large-files.md](large-files.md)). | `gitcopy`, `format`, `merge` |
| 9 | Compute content ids. Do the base check. Drop changes without effect. | `merge` |
| 10 | If a changed file is named `.gitmodules` or `.gitattributes`, in any directory, let `git index-pack --strict` judge it. | `gitcopy` |
| 11 | `RefuseRemoved` for contents, names and message. | `store` |
| 12 | Write new contents to disk, `fsync`. Compute tree, commit bytes, signature and ids. | `store`, `format`, `access` |
| 13 | One transaction: contents, trees, changeset, `origins`, draft, and from step 5 the version of the change. Under the pool lock, repeat step 11 if a removal started meanwhile. | `store` |
| 14 | Answer. Then delete own files that another caller had stored first. | `api`, `store` |

[storage.md](storage.md) has the transaction, its locks and its repeats. The function is `merge.Create` in `internal/merge/create.go`. `changeset_combine` takes some of the same forms and uses the same code. All faults of steps 5 to 10 are collected. Any fault ends the call before step 12, so a refused call writes nothing.

**Why step 2 checks the bytes.** Go's `encoding/json`, and the MCP SDK, replace a wrong byte or half a surrogate pair with U+FFFD and report no error. A file would be damaged silently. Of two equal field names only the second arrived `[P]`. `IsValid` from `encoding/json/jsontext` refuses all this, and took 64 ms for 3.8 MB `[P]`. It runs as HTTP middleware in front of `/v1` and `/mcp`.

A create is never forwarded to the home. It reads no git copy and writes none.

## Uploads

`PUT /v1/repos/<owner>/<name>/blobs`, or `tal upload <repo> <file>`. Right: `write`. Step 1. Not an MCP tool: a model cannot send bytes well, and its shell can run `tal` or `curl`.

```
PUT /v1/repos/acme/shop/blobs HTTP/1.1
Authorization: Bearer tal_…
Content-Length: 2097152
Expect: 100-continue

200 OK
{"content_id":"9e5c63…","git_id":"7e8da6…","size":2097152,"expires_at":1798435294410157}
```

- **`Content-Length` is required.** A chunked body is `invalid`, reason `content_length`. The server must know the size before it accepts bytes. `Content-Type` is ignored. `Content-Encoding` is refused, because the id is that of the bytes sent.
- **Checks before the body.** Right, mode, size, `upload_bytes_per_day`, and 5% free disk. With `Expect: 100-continue` a refused client sends nothing: `curl -T` with a file of 2 MiB was refused and sent 0 bytes `[P]`. A missing or bad token is 401, a missing right 403. curl adds the header by itself for large files.
- **Size:** 100 MiB in step 1, and 5 GiB from step 5 for LFS files.
- **Silence** of 60 seconds ends the connection. There is no limit for the whole upload.
- **The answer is always the same,** whether the server had the bytes or not. So nobody can ask what other forks contain. Send the file even if you think the server has it.
- **An upload lives 24 hours.** The same `PUT` extends it. Only the same account can use it, only in this repository, and in as many creates as it likes. After a create, the draft holds the content.
- **No resume.** A cut upload leaves no row `[P]`; the client sends it again from the start. The upload can repeat without harm.
- A `PUT` does not count for `calls_per_minute`, but `calls_at_once` applies.

Errors: `invalid` (`content_length`, `content_encoding`), `denied`, `not_found`, `too_large`, `rate_limited`, `unavailable`. The disk check answers `unavailable`. An archived repository and removed content answer `denied` with the same `details` as in a create.

## The MCP tool

This is the final text. It has 1,871 bytes and 438 tokens (`o200k_base`), counted from `tools/list` of MCP Go SDK v1.9.1 `[P]`. Until step 5 the field `replaces` is not there.

> **changeset_create**: Make a changeset (commit) from edits, without a checkout. All changes apply to parent_id at once. The result is a draft until land puts it on a branch.

```json
{"type":"object","properties":{
 "repo":{"type":"string"},
 "parent_id":{"type":["null","string"],"description":"changeset at which you read the files; null for the first one of a repository"},
 "message":{"type":"string"},
 "changes":{"type":["null","array"],"description":"one for each path, with one of edits, text, content_id, from, submodule_id, delete","items":{"type":"object","properties":{
  "path":{"type":"string"},
  "edits":{"type":["null","array"],"description":"each old text must stand exactly once in the parent's file","items":{"type":"object","properties":{"old":{"type":"string"},"new":{"type":"string"}},"required":["old","new"],"additionalProperties":false}},
  "text":{"type":["null","string"],"description":"whole file, or target of a link"},
  "content_id":{"type":"string","description":"uploaded bytes"},
  "from":{"type":["null","object"],"description":"copy this entry; with delete of the old path, a move","properties":{"rev":{"type":"string"},"path":{"type":"string"}},"required":["rev","path"],"additionalProperties":false},
  "submodule_id":{"type":"string"},
  "delete":{"type":"boolean"},
  "base_content_id":{"type":"string","description":"content_id you read here; needed to replace a file without edits"},
  "mode":{"type":"string","description":"file, exec or link; default as in the parent"}},
  "required":["path"],"additionalProperties":false}},
 "replaces":{"type":"string","description":"draft that this is a new version of"},
 "time":{"type":["null","integer"],"description":"whole seconds since 1970, default now; the same call with the same time gives the same changeset"}},
 "required":["repo","parent_id","message","changes"],"additionalProperties":false}
```

The SDK makes this schema from the first of these structs, and the same schema checks `/v1`. The order of the fields is the order in the schema.

```go
type ChangesetCreate struct {
	Repo     string   `json:"repo"`
	ParentID *string  `json:"parent_id" jsonschema:"changeset at which you read the files; null for the first one of a repository"`
	Message  string   `json:"message"`
	Changes  []Change `json:"changes" jsonschema:"one for each path, with one of edits, text, content_id, from, submodule_id, delete"`
	Replaces string   `json:"replaces,omitempty" jsonschema:"draft that this is a new version of"` // from step 5
	Time     *int64   `json:"time,omitempty" jsonschema:"whole seconds since 1970, default now; the same call with the same time gives the same changeset"`
}
type Change struct {
	Path          string  `json:"path"`
	Edits         []Edit  `json:"edits,omitempty" jsonschema:"each old text must stand exactly once in the parent's file"`
	Text          *string `json:"text,omitempty" jsonschema:"whole file, or target of a link"`
	ContentID     string  `json:"content_id,omitempty" jsonschema:"uploaded bytes"`
	From          *From   `json:"from,omitempty" jsonschema:"copy this entry; with delete of the old path, a move"`
	SubmoduleID   string  `json:"submodule_id,omitempty"`
	Delete        bool    `json:"delete,omitempty"`
	BaseContentID string  `json:"base_content_id,omitempty" jsonschema:"content_id you read here; needed to replace a file without edits"`
	Mode          string  `json:"mode,omitempty" jsonschema:"file, exec or link; default as in the parent"`
}
type Edit struct {
	Old string `json:"old"`
	New string `json:"new"`
}
type From struct {
	Rev  string `json:"rev"`
	Path string `json:"path"`
}
```

Where the schema allows `null` in an optional field, it means "not sent". A call without `parent_id` is refused with a text that names the field `[P]`, so an agent cannot start a new root by accident. `edits` with `parent_id: null` are refused with "there is no parent, so there is no file to edit".

## On the command line

```
tal changeset create <repo> --parent <id|none> (-m <text> | -F <file>)
    [--put <path>[=<file>]]... [--delete <path>]... [--input <file.json|->] [--json]
```

- `--put` takes the bytes from a file on disk, uploads them, and takes the mode from the file: executable or link. `--input` takes the `changes` of the API, for edits and all other forms.
- `--parent` is an id and not a branch. The caller must say at which state the files were made. A short id works: `tal` looks up the full one first. For the existing paths `tal` looks up `base_content_id` at that parent.
- `tal` sends its own `time` and repeats up to three times when the connection breaks or the answer is `unavailable`.
- The last line of the output is the changeset id.

This command is for scripts without a clone. A person with a clone uses git.

## Example: an agent changes two files

1. The agent reads. The answer names the state.

```text
file_read {"repo":"acme/shop","files":[{"path":"client/http.go"},{"path":"client/retry.go"}]}
→ {"changeset_id":"3f2a…","ref":"refs/heads/main","files":[
    {"path":"client/http.go","content_id":"9b1c…","text":"package client\n…\n\treturn c.do(req)\n…"},
    {"path":"client/retry.go","content_id":"52d0…","text":"package client\n\n// TODO\n"}]}
```

2. It edits one file and writes the other one new.

```text
changeset_create {"repo":"acme/shop","parent_id":"3f2a…","message":"Retry requests\n\nThree tries, then give up.",
 "changes":[
  {"path":"client/http.go","edits":[{"old":"\treturn c.do(req)\n","new":"\treturn retry(3, func() error { return c.do(req) })\n"}]},
  {"path":"client/retry.go","text":"package client\n\nfunc retry(n int, f func() error) error {\n…"}]}
→ {"error":{"code":"invalid","message":"client/retry.go exists at 3f2a…. Send the content_id that you read as base_content_id.",
    "retry":false,"details":{"paths":[{"path":"client/retry.go","reason":"base_needed"}]}}}
```

3. It has read the file, so it adds `"base_content_id":"52d0…"` and sends the call again.

```text
→ {"changeset_id":"77be…","git_id":"90ce…","time":1798329600,"existed":false,"expires_at":1799539200000000}
```

4. It lands. Meanwhile somebody else landed another change, so `land` rebases and reports a new id.

```text
land {"repo":"acme/shop","ref":"refs/heads/main","source":"77be…"}
→ {"ref":"refs/heads/main","old":"b810…","new":"c4f1…","move_no":128,
    "mapping":[{"from":"77be…","to":"c4f1…"}],"merged_files":[],"already":false}
```

If the other person had changed the same lines, step 4 would answer `conflict` and name both sides. The draft `77be…` stays.

## When things fail

| Event | Result |
|---|---|
| The answer is lost | The repeat gives the same draft (with `time`) or one more. |
| The server dies | Before the commit: no row, and the files are deleted after 7 days. After it: the draft exists. |
| Two agents change one file at one parent | Two drafts. The first `land` wins. The second is merged or gets a conflict, and its draft stays. |
| Two callers make the first changeset of one repository | Two roots. One creates the branch. The other lands on it, with a conflict for each path that both have. |
| The parent draft expires during the call | `not_found`. Create the parent again first. |
| An upload expires before the create | `invalid`, `not_uploaded`. Send the bytes again. |
| `git` is missing, or `check-attr` takes more than 5 seconds | `unavailable` for the first, `invalid` with `attributes_slow` for the second. Never unconverted text. |
| Too many transaction conflicts, or the database is away | `unavailable`, after 5 tries |

## Security

- **What the caller may use.** Every id in the input is checked against this repository: parent, `replaces`, `from.rev`, content. A `content_id` works only with an upload row of the same account. Without this check a person who knows a hash could copy a private file out of another fork.
- **What the answer may say.** `existed` speaks of this repository only. An upload never says "I had that". Storage writes the file in all cases, so the time of the answer tells little.
- **Token paths** apply to every changed path, both sides of a move included. The source of `from` needs only `read`.
- **Names and content that attack a client:** `.git` in all its forms, links named `.gitmodules`, hostile submodule URLs. The rules of `format.md` and git's own strict check refuse them. The target of a link is not judged, as in git.
- **Cost.** The body, the number of edits, the time of `check-attr`, and the time of the call are limited. `git` gets no user input as an argument: paths go through standard input with `-z`.

## Left out

| What | Why | What brings it back |
|---|---|---|
| Create and land in one call | Saves one call and brings back all the problems above | A measured case where the second call costs too much |
| Resumable uploads | 100 MiB takes 10 seconds at 80 Mbit/s. LFS files of several GiB normally come through `git lfs`. | Users who upload GiB files over bad lines |
| `from` with `edits` in one change | One more rule for a rare case; whole `text` does it | Agents that fail at moving large files |
| Regular expressions and "replace all" in edits | The exact text is the proof that the agent saw the place | Agents that need more than 100 edits often |
| `author` as an input | A name in a commit would be a claim | A product that commits for people without accounts |
| Base64 content in JSON | A model would pay for it; the upload does it | A client that cannot send a `PUT` |

## Tests that prove it

1. **Repeat.** The same call 60 times at once, on two servers and both databases: one id, one row, one `existed: false`, no file left over. The same with a crash at each fault point.
2. **Edits.** The table of rules above, and 1 million random files with LF, CRLF and mixed ends and wrong bytes: outside of the edit no byte changes.
3. **Git agrees.** The same change through `git add`, `git commit -S` with the same key, name and time gives the same commit id. Files, modes, links, moves, `.gitattributes`. Then `git clone`, `git fsck --strict`, and `git status` is clean.
4. **No lost work.** Two callers read one state, change one file, create and land, 1,000 rounds. After each round both texts are on the branch, in a draft, or in a reported conflict. A `text` with an old base is always refused.
5. **All faults at once.** One call with one fault of each reason except `attributes_slow` gives all of them, and writes no row and no file.
6. **Forks.** Id of a changeset, content id and `from.rev` of a private fork: `not_found` or `not_uploaded`, with the same text as for a random id.
7. **JSON.** Latin-1 bytes, half a surrogate, a field twice, an unknown field, nesting of 20,000: refused on `/v1` and `/mcp`.
8. **Uploads.** Chunked, too large, bad token (the client sends no body), cut in the middle, silent for 60 seconds, a full disk, another account, after 24 hours.
9. **An agent** with only the MCP tools changes three files in a CRLF repository, one of them after a wrong first `old`, and lands.

## Checked and not checked

**Ran on 2026-12-27**, Go 1.27.5, `modernc.org/sqlite` v1.64.0, PostgreSQL 16 with pgx v5.14.0, git 2.43.0, MCP Go SDK v1.9.1. A probe of about 600 lines did steps 3 to 14 with the tables of `schema.sql`, on SQLite and PostgreSQL. It used an older form of the changeset id, without salts. It had no LFS, removal, `replaces`, token paths, case check or strict check.

- **Repeat.** 60 equal calls at once, half of them through a second store with its own cache; for PostgreSQL also with its own connections. One id, one new row, one `existed: false`, and as many files as content rows. Another account and a later second gave other ids.
- **Edits.** 18 cases for the rules. 33,274 random edits, 11,356 of them in CRLF files sent with plain line feeds: no byte outside of the edit changed. Then through the store: a Latin-1 file kept its byte, and whole `text` for it was refused.
- **Two callers.** 50 rounds on each database, the first one in an empty repository. One branch move won, the loser's draft stayed readable, and its repeat on the new tip with the old base was refused. The storage function moved the branch, not `land`.
- **Git agrees.** Two commits with a CRLF file under `eol=crlf`, an executable, a link, an edit and a new file: `git commit -S` with the same key and time gave the same commit ids, signature included. For this the lines of the signature had 70 characters, as `ssh-keygen` writes them. Another width is valid too and gives other ids.
- **JSON.** What `encoding/json`, `encoding/json/v2`, `jsontext` and the SDK do with bad bytes, half surrogates, double and unknown fields, and a missing `parent_id`.
- **The Go structs** above give the schema above with `jsonschema-go` v0.4.3: the same content, and the fields in the same order.
- **A slow pattern.** With a pipe, `git check-attr` had answered the two paths before the slow one, and nothing after it.
- **Uploads.** `curl -T` with `Expect`, chunked, empty, twice, and a connection that was cut after 4 of 1,000 bytes.

The rule in step 4 comes from a fault in the storage probe: for `a.go/x` it took the content id of `a.go` for the id of a tree node.

No web page was read for this part.

**Not checked:** the whole call with LFS, `replaces` and removal; the time of a call with 2,000 files; the limit of 50 seconds; how well real models follow the tool text; `tal` itself. The worst case for edits is the worst that we found, not a proof.
