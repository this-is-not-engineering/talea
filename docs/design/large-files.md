# Large files, submodules, attributes and binary content

This part covers four things that git clients do with help from outside git's own protocol: Git LFS, submodules, `.gitattributes`, and files that are not text. The main decision: **an LFS object is an ordinary content of the pool**, because its LFS id is the SHA-256 of its bytes, which is also our content id. LFS adds two small tables and four HTTP routes, and no second store.

The last section says what is built. `[P]` marks what a probe showed.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| LFS objects are rows in `contents`. | Same id, same hash check, same disk layout, same backup, same removal. | A separate LFS store. |
| `lfs_objects` says which **repository** may read an object. The pool never decides. | A fork could otherwise read a private object of another fork by committing a pointer to it. | "The pool has it, so serve it." |
| History keeps the pointer file, byte for byte. | Commit ids stay the same as in every other clone. | Storing the large file in the changeset and making the pointer on the way out, as Mononoke does. |
| Bytes always pass through `tal serve`. | A block or a removal works at once, and there is one check. | Signed links to object storage. |
| No `verify` step. | The upload is answered only after size and hash were checked and the row is written. A second call proves nothing more. The protocol makes it optional. | An extra route. |
| **No file locking.** `/locks` answers 404. | See "File locking". | The locks API. |
| A pointer to a missing object is refused, for a push and for a tool call. | Otherwise every later checkout of that commit fails. GitHub and GitLab refuse it too. | Accept and warn. |
| `changeset_create` does what a git client does at check-in: line endings and LFS. | An agent has no working copy, so no client does it. | Leaving it to the agent. It would have to know both rules. |
| `git check-attr` evaluates `.gitattributes`. | It is git's own answer. One call takes 3 to 5 ms `[P]`. | About 200 lines of pattern matching of our own, which would differ in rare cases. |
| Submodule entries are data. The server never follows them. | A URL in a repository must not make the server connect anywhere. | Fetching or resolving submodules on the server. |

## Git LFS

### What is in history

A pointer file is a small text file:

```
version https://git-lfs.github.com/spec/v1
oid sha256:4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393
size 12345
```

It is a normal content with its own content id. The changeset names the pointer, not the object. `ParsePointer` follows the LFS specification:

```go
type Pointer struct { OID [32]byte; Size int64 }

// ParsePointer accepts: fewer than 1024 bytes; first line "version" with one of the three
// known URLs (git-lfs.github.com/spec/v1, hawser.github.com/spec/v1, git-media.io/v/2);
// then optional "ext-N-name sha256:…" lines; then "oid sha256:<64 lower-case hex>"; then
// "size <decimal, 0 or more>"; nothing else. Blank lines are skipped, as git-lfs does.
func ParsePointer(b []byte) (Pointer, bool)

// FormatPointer writes the one canonical form shown above, with a newline at the end.
func FormatPointer(p Pointer) []byte
```

An empty file is its own pointer: git-lfs leaves empty files as they are, and so do we.

### Data

```sql
CREATE TABLE lfs_objects (               -- this repository was given these bytes
  repo_id      BYTEA  NOT NULL,
  oid          BYTEA  NOT NULL,          -- equals contents.content_id
  pool_id      BYTEA  NOT NULL,
  principal_id BYTEA  NOT NULL,          -- who sent the bytes, or who made the fork or the import
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, oid),
  FOREIGN KEY (repo_id, pool_id) REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, oid)     REFERENCES contents (pool_id, content_id)
) /*sqlite WITHOUT ROWID, STRICT */;
CREATE INDEX lfs_objects_by_oid ON lfs_objects (pool_id, oid);

CREATE TABLE lfs_pointers (              -- derived: which contents are LFS pointer files
  pool_id    BYTEA  NOT NULL,
  content_id BYTEA  NOT NULL,            -- the pointer file itself
  oid        BYTEA  NOT NULL,            -- what it points to; those bytes may be absent
  size       BIGINT NOT NULL,            -- as the pointer says
  PRIMARY KEY (pool_id, content_id),
  FOREIGN KEY (pool_id, content_id) REFERENCES contents (pool_id, content_id) ON DELETE CASCADE
) /*sqlite WITHOUT ROWID, STRICT */;
CREATE INDEX lfs_pointers_by_oid ON lfs_pointers (pool_id, oid);
```

The function that inserts a row in `contents` also calls `ParsePointer` on contents under 1024 bytes and fills `lfs_pointers`. The table is derived, so the migration that adds it can fill it from old rows. It is cheaper to have it from step 1.

### Who may read an object

An object is readable in repository R when both are true:

1. R has a row in `lfs_objects` for it. So these bytes came to R itself.
2. A changeset that R reaches, or has as a draft, contains a pointer to it.

```sql
SELECT c2.size FROM lfs_objects l
JOIN contents c2 ON c2.pool_id = l.pool_id AND c2.content_id = l.oid
WHERE l.repo_id = $1 AND l.oid = $2 AND EXISTS (
  SELECT 1 FROM lfs_pointers p
    JOIN changeset_files cf ON cf.pool_id = p.pool_id AND cf.content_id = p.content_id
    JOIN changesets c ON c.pool_id = cf.pool_id AND c.changeset_id = cf.changeset_id
  WHERE p.pool_id = l.pool_id AND p.oid = l.oid AND (
    EXISTS (SELECT 1 FROM reached r WHERE r.repo_id = l.repo_id
            AND r.chain_id = c.chain_id AND r.depth >= c.depth)
    OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id = l.repo_id
            AND d.changeset_id = c.changeset_id AND d.expires_at > $3)))   -- $3 now
```

This took about 0.1 ms on SQLite with 300,000 changesets `[P]`. Rule 1 alone would keep a file readable after its branch is deleted. Rule 2 alone would let a stranger write a pointer to a hash they know. An object that fails either rule is "not found", with the same text for both.

How a row gets into `lfs_objects`:

| Event | What happens |
|---|---|
| Upload | The row is written after the full bytes were received and checked. The answer never says that the pool had them. |
| `changeset_create` on an LFS path | The same, for the bytes in the call. |
| `repo_fork` | One `INSERT … SELECT` copies the source's rows for which a pointer is reached by the **fork's** own `reached` rows. Objects of the source's drafts are not copied `[P]`. |
| `changeset_combine`, `land` or `check_set` with `source_repo` | For each pointer in the changesets that this repository gets from the other one, it gets a row if the other one has one. It happens in the transaction that stores the new changesets or makes the source a draft here, and in `moveRefs`, after the path rules, for those that land with their own ids. |
| Import | See "Import". |
| Split of a pool | The rows stay with the repository. The split copies the objects they name, like other contents. |

Writing a row that is there already sets its `created_at` to now, for an upload and for every copy. So the daily job does not take what a call relies on. A repository **holds** an object if it has the row, and either rule 2 is true or the row is younger than 13 days. The batch upload and the pointer rule ask this. An object that a removal keeps out is never stored again: the LFS upload, the upload to `…/blobs`, a tool call, an import and a follow all ask the block list in the transaction that would store it.

The job `expire` of `storage.md` calls the function of this part. Once a day it reads `lfs_objects` in pages. It locks the row of the pool first, as `collect` does. Then it deletes each row that is older than 14 days, the life of a draft, and for which rule 2 is false, and calls `collect` with the content. The content goes when nothing else names it.

### The pointer rule

A new changeset may contain a pointer only if this repository has the object. `CheckPointers(repo, changesets)` runs in `changeset_create`, in the `pre-receive` hook, and when `land` or `changeset_combine` takes changesets of another repository, also in a dry run and with `how: exact`. There it checks every changeset that comes from `source_repo` and that no ref here has reached, each with its own tree. Within one repository `land` and `changeset_combine` do not run it. It runs **before** the shortcut "this changeset exists already". For each changed file that is a pointer:

1. R holds the object, and the size agrees: accept.
2. The same pointer content is in a changeset that R already reaches: accept. This covers a revert in a repository whose import found the object missing.
3. The tree has a `.lfsconfig` file whose `lfs.url` names another server: accept. The objects live there. Another server means another host name than that of `public_url`; an address that cannot be read as a URL, such as `git@host:path`, counts as another one. The server reads the key with `git config --file` on a temporary copy. Such an object stays unreadable here, because there is no row.
4. Otherwise refuse with `invalid`. For a push the text is:

```
assets/logo.psd is a Git LFS pointer, but this repository does not have the object.
Run: git lfs push --all <remote>
```

In a call with `source_repo`, rule 1 also accepts an object that that repository holds, because the row is copied.

Rule 3 is not a security hole: reading still needs a row, and a row needs the bytes.

### The HTTP routes

The base is `https://<host>/<owner>/<name>.git/info/lfs`. This is where git-lfs looks without configuration. The answer type is `application/vnd.git-lfs+json`.

| Route | Does | Right |
|---|---|---|
| `POST …/objects/batch` | Says where to get or put each object | `read` for `download`, `write` for `upload` |
| `GET …/objects/<oid>` | The bytes. `Range` works, so git-lfs resumes a broken download `[P]` | `read` |
| `PUT …/objects/<oid>` | Stores the bytes | `write` |
| `…/locks`, `…/locks/verify`, `…/locks/<id>/unlock` | 404 with a JSON message | any |

An archived repository, and one that follows another, answers 403 to every upload, as to all other writes.

**Batch.** Example:

```http
POST /acme/shop.git/info/lfs/objects/batch
{"operation":"upload","transfers":["basic"],"ref":{"name":"refs/heads/main"},
 "objects":[{"oid":"4d7a…2393","size":12345}],"hash_algo":"sha256"}

200
{"transfer":"basic","hash_algo":"sha256","objects":[
 {"oid":"4d7a…2393","size":12345,"authenticated":true,
  "actions":{"upload":{
    "href":"https://tal.example/acme/shop.git/info/lfs/objects/4d7a…2393",
    "header":{"Authorization":"<the same header the client just sent>"}}}}]}
```

1. Limit the body to 1 MiB and the list to 1,000 objects; else 413. git-lfs sends 100 at a time.
2. `hash_algo` other than `sha256`: 409. `transfers` present without `basic`: 422. Unknown fields are ignored.
3. For each object: the oid must match `^[0-9a-f]{64}$` and the size must be 0 or more, else an error 422 **in that object**.
4. `download`: removed, then error 410; readable, then the action `download`; else error 404.
5. `upload`: removed, then error 410; the repository holds the object, then **no** `actions`, which means "skip it"; over a limit, then error 413 or 507; else the action `upload`.
6. The status is 200 even when each object has an error. `ref` is ignored: the branch is checked when the branch moves.

Step 5 tells a writer that this repository has an object. It never tells that only the pool has it.

**The `header` field repeats the caller's own `Authorization`.** Over HTTPS git-lfs would find the credential again by itself. Over SSH it does not: without the field, the first `PUT` went out with no header, got 401, and git-lfs then asked for an HTTPS password that an SSH user does not have `[P]`. A request without a credential, on a public repository, gets no `header`.

**PUT.**

1. Require `Content-Length`. Refuse more than the limit, or a removed oid, before reading the body.
2. Stream the body to a temporary file in the pool's directory, and compute SHA-256 and the git blob id in one pass. The blob id is not used for LFS, but it keeps `contents` in one form.
3. If the hash or the length is wrong: delete the file, answer 422.
4. Sync the file, rename it, sync the directory. This is the storage part's `putContent`.
5. In one transaction: ask the block list again, insert into `contents` if absent, and insert the row in `lfs_objects` or set its time. Answer 200.

A client that goes away after it sent the whole body does not stop steps 4 and 5. git-lfs gives up on a server that says nothing while the object goes to a bucket, and its next batch then finds the object.

There is no total time limit on the body. Instead the connection's read deadline moves forward with each block, and a client that sends nothing for 60 seconds is cut. The bytes count for `upload_bytes_per_day`. The `PUT` does not count for `calls_per_minute`.

**GET** uses `http.ServeContent`. Headers: `Content-Type: application/octet-stream`, `X-Content-Type-Options: nosniff`, `Cache-Control: private, no-cache`, `ETag: "<oid>"`. The read rule runs before the `ETag` is compared, on every request. A removed object answers 410.

### Authentication

One credential works for git and for LFS.

- **HTTPS**: Basic with a `tal_…` token as the password, the same as git. A missing credential gives 401 with `WWW-Authenticate` and `LFS-Authenticate: Basic realm="Talea"`. Then git-lfs uses the credential helper that git uses.
- **SSH**: git-lfs runs `ssh git@host git-lfs-authenticate /acme/shop.git upload`. The SSH server accepts this third command. It checks the key and the right. Then `KeyToken` in `access.md` makes a token for this repository only, with `read`, or with `read` and `write`. It is valid for one hour and ends earlier if the key is revoked. The command prints:

```json
{"href":"https://tal.example/acme/shop.git/info/lfs",
 "header":{"Authorization":"Basic <base64 of git:tal_…>"},"expires_in":3600}
```

git-lfs first tries `git-lfs-transfer`, which would carry the bytes over SSH. The SSH server answers it with exit status 127 and a line on standard error. git-lfs then continues with `git-lfs-authenticate` `[P]`. So an SSH user also needs to reach the HTTPS port. The bytes over SSH are left out, see below.

### Reading a pointer through the tools

`file_read`, `raw` and `diff` return what history holds, which is the pointer. They also say so:

```json
{"path":"assets/logo.psd","content_id":"9b1c…","size":131,
 "text":"version https://git-lfs.github.com/spec/v1\noid sha256:4d7a…\nsize 12345\n",
 "lfs":{"oid":"4d7a…2393","size":12345,"available":true}}
```

- `file_read` with `"lfs": true` reads the object instead. All limits on the size of a result stay. A large text file in LFS can then be read by lines. A file that is not a pointer is read as usual, so a caller can always send it.
- `GET …/raw/<rev>/<path>?lfs=true` streams the object, as `application/octet-stream` and without reading it first. Without the parameter it returns the pointer. The `ETag` is the hash of what is sent.
- `lfs.size` is what the pointer says. With `lfs: true` the `size` of the file is that of the stored object.
- `dir_list` adds the same `lfs` field to an entry.
- `available` is the read rule above. If it is false, `file_read` and `raw` with `lfs` answer `not_found`: "the object of this pointer is not in this repository".
- `GET …/archive/<rev>.tar?lfs=true` puts objects in place of pointers. This is what a runner gets, because tests need the real files (`checks.md`). A pointer whose object is not available stays a pointer in the tar. An object that a removal blocks, or that cannot be read, breaks the connection.

### How an agent writes a large file

1. The bytes go to `PUT /v1/repos/<owner>/<name>/blobs` (`writing.md`). The answer has the content id and the size. `tal upload` does this.
2. `changeset_create` with the change `{"path":"assets/logo.psd","content_id":"4d7a…"}`.
3. If `.gitattributes` says `filter=lfs` for that path, the server writes the pointer, stores the pointer as the content of the file, and adds the row in `lfs_objects`. The result lists the path under `lfs_paths`.

The agent does not need to know that LFS exists. The same happens to `text` on an LFS path. Special cases: text or an upload that already is a valid pointer is kept and goes through the pointer rule; an empty file stays as it is; `from` copies an entry as it is, also an ordinary file onto an LFS path; `edits` on an LFS path are refused with `invalid`, because the parent has only the pointer. The text then says: read with `lfs: true` and send the whole file.

An ordinary content in a changeset may have at most 100 MiB. A larger one is refused with `too_large` and the advice to track the path with LFS. The `pre-receive` hook applies the same limit to a push. An import does not.

### Import

From step 5 on, `tal import <url>` brings the objects as well. Before that, its report only counts the pointers.

1. After the fetch and the conversion, and before the branches move, list the oids of new pointers that this repository has no row for, and those still missing from earlier runs.
2. Ask `<url>.git/info/lfs/objects/batch` for them, 100 at a time, with the credential of the import.
3. Download each object. The link may lead to another host, such as object storage. So: only `https`; the HTTP client dials with `Outgoing.Dial` of `import.md`, which checks the address of every connection, redirects included; at most 3 redirects; the import credential goes only to the host of the import URL; the fields in `header` go only to the host of that `href`.
4. Check size and hash, store, and add the row. Eight downloads run at once. The bytes count for the account that started the import. A redirect to another host gets no header at all. When `upload_bytes_per_day` is reached or the disk is nearly full, the run fails.
5. An object that the source does not have, or that a removal keeps out, is reported and does not stop the import. A changeset that names it is stored as it is. The report has `lfs`: `pointers`, `fetched` and `missing`, at most 1,000 oids.

A repeated import and each run of a follow try the missing ones again, also when no ref has moved. Before the download they ask the block list, so a removed object costs nothing. After a body that is wrong or cut, a follow leaves that object alone for one hour, because the bytes were counted. The server keeps this in memory. So a repository imported before LFS support existed needs only one more `tal import`.

- From a directory or a bundle: `tal import` uploads the objects it finds in `.git/lfs/objects` through the batch API, and then the history.
- With `git push --mirror`: `git lfs push --all <remote>` first. The pointer rule says this if someone forgets.
- With a `.lfsconfig` in the root of the default branch whose `lfs.url` names another host than the source: step 2 is skipped, and objects stay there.

**Mirror to a forge** (`follows.direction = 'out'`): the same small client also does `upload`. The mirror must send new objects before it pushes, because the forge refuses the push otherwise.

### Limits

| Limit | Value | Over it |
|---|---|---|
| One LFS object | 5 GiB | 413 `too_large` |
| One ordinary content in a changeset | 100 MiB | `too_large` |
| Objects in one batch | 1,000 | 413 |
| Batch body | 1 MiB | 413 |
| Bytes a day | `upload_bytes_per_day` of the access part | 429 |
| Silence during a transfer | 60 seconds | connection closed |

5 GiB is the largest object that one S3 `PUT` accepts. The server refuses an upload when the disk has less than 5% free, with 507.

### File locking

**No.** A lock says "do not edit this file, I am working on it". It helps where two versions cannot be merged, such as a Photoshop file.

- It is not needed for safety. If two people change one binary file, the second `land` is refused as a conflict, and a push to a branch that moved is refused. No work is lost silently. A lock only saves the time of the second person.
- git-lfs checks locks in the client, before a push. An agent that uses the tools never asks. A real lock needs a check in `moveRefs`, a rule for what "changed" means on another branch, a way to break the lock of someone on holiday, and list pages. That is a product feature.
- The clients work without it. With 404 git-lfs pushes, prints nothing, and writes `locksverify false` in its own configuration `[P]`. `git lfs lock` fails with our message.

Games and design work with many such files need locks more than others do. That use is not served here.

Locks change no format, so they can be added later: one table `(repo_id, path, principal_id, created_at)`, four routes, and one check in `moveRefs` next to the path rules.

## Submodules

A submodule entry is a path with mode 4 and a commit id of **another** repository. `.gitmodules` is an ordinary file that maps the path to a URL.

**Reading.** `dir_list` gives the entry `{"name":"lib","type":"submodule","submodule_id":"<40 hex>"}`. `file_read` and `raw` on it answer `invalid`: "lib is a submodule at commit …; its URL is in .gitmodules". The server does not parse `.gitmodules` for the caller. The file is short and an agent can read it. `diff` shows `{"path":"lib","submodule":{"old":"…","new":"…"}}`.

**Writing.** One form of a change in `changeset_create`: `{"path":"lib","submodule_id":"<40 hex>"}`. It adds or updates the entry. A new submodule also needs an edit of `.gitmodules` in the same call. Removal is `{"path":"lib","delete":true}` plus that edit. The server does not check that the commit exists, because the other repository may be anywhere.

**Relative URLs.** `url = ../lib.git` is resolved by the git client against the URL it cloned from. Our URLs are `/<owner>/<name>` and `/<owner>/<name>.git`, so `../lib.git` finds a repository of the same owner, over HTTPS and SSH `[P]`. In a fork under another owner it points to that owner, where the repository may not exist, and the submodule cannot be cloned `[P]`. Every forge has this problem. Use a full URL, or `../../acme/lib.git`, if forks matter.

**Checkout.**

| Tool | What it does with an entry |
|---|---|
| `git clone` | Leaves an empty directory. `--recurse-submodules` clones the others, each with its own request and its own rights. |
| `tal checkout` | Writes an empty directory. The person runs `git clone` for the submodule. |
| The archive over HTTP, also for runners | An empty directory. |

One token can cover several repositories, so a CI token needs `read` on each submodule's repository.

**The check of `.gitmodules` and `.gitattributes`.** Hostile values in `.gitmodules` once ran commands on the client. A `.gitattributes` with a line over 2,048 bytes does no harm by itself, but a client with `transfer.fsckObjects=true` cannot clone the repository, and a strict forge refuses our mirror. The bad commit would stay in the history. Git's own check is the judge, and it looks in every directory:

- For a push and an import, `git index-pack --strict` already runs it.
- When `changeset_create` or `changeset_combine` writes a file whose name is a spelling of `.gitmodules` or `.gitattributes` (`format.md`), in any directory, the server writes one pack with each such file and, for each file, a tree that holds only it. It runs `git index-pack --strict --stdin` in an empty temporary repository. A nonzero exit is `invalid`, with git's line. One bad file among good ones was found, also a long line under the name `.GITATTRIBUTES` `[P]`. The check refused a URL that starts with `-`, a name with `..`, a path that starts with `-`, an `update` command, and a symbolic link named `.gitmodules` `[P]`. It accepts `ext::` and `file://` URLs `[P]`. git clients block or limit those by default, and other servers accept them too.
- The server never connects to a URL from `.gitmodules` or `.lfsconfig`, and the import does not follow submodules.

An entry gives no rights. It does show the commit id of the other repository to everyone who can read this one.

## Attributes and names at write time

A git client changes files when they enter a commit. `changeset_create` must do the same, or git users see modified files directly after a clone. We checked: a file with CRLF line ends under the attribute `text` shows as modified in a fresh clone `[P]`.

This happens to the files of `changeset_create`, and to those that a caller sends to `changeset_combine`. A push, an import and a rebase never change contents.

**Asking for attributes.** One function in `internal/gitcopy`. `merging.md` calls it for `merge`:

```go
// Attributes returns one map for each path: attribute name to "set", "unset", "unspecified" or the value.
// files holds each .gitattributes file of the tree that lies above one of the paths, by its path.
func Attributes(ctx context.Context, files map[string][]byte, paths [][]byte, names ...string) ([]map[string]string, error)

// SlowError is the error when git was killed. Path is the first path that has no answer.
type SlowError struct{ Path []byte }
```

1. No files: every attribute is `unspecified`. No process runs.
2. Write the files into an empty temporary directory, at the same places. More than 1 MiB in all is `too_large`. Paths were validated before, so none can leave the directory.
3. Run once, with the paths on standard input and a pipe as standard output. Into a pipe, git sends the answer for each path at once; into a file, nothing had arrived when git was killed `[P]`.

```
GIT_ATTR_NOSYSTEM=1 GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null \
git --git-dir=<shared empty repository> --work-tree=. -c core.attributesFile=/dev/null \
    check-attr -z --stdin <names>
```

4. Kill the process after 5 seconds. The answer is then `invalid` with the reason `attributes_slow` and the first path that git did not answer (`writing.md`). The user writes the patterns, and git has no limit for them: a line of 160 bytes with `**/a/` 30 times ran longer than 5 seconds on one long path `[P]`.

**Storing a file**, after the new tree is known and before contents are stored:

1. Ask for `text`, `crlf`, `eol` and `filter` with the `.gitattributes` files of the new tree.
2. `filter` is `lfs`: apply the LFS rule above. Stop for this file.
3. Otherwise apply line endings. The function is in `internal/format`, because the checkout client uses it too:

```go
// ToStored returns the bytes git would store. a is from Attributes; parent is the old content, or nil.
func ToStored(a map[string]string, b, parent []byte) []byte {
	v := a["text"]
	switch v {
	case "set", "unset", "auto", "input":
	default:
		v = a["crlf"] // the older name; git still follows it
	}
	auto, on := v == "auto", v == "set" || v == "input" || a["eol"] == "lf" || a["eol"] == "crlf"
	if v == "unset" || !auto && !on {
		return b
	}
	s := gather(b) // counts NUL, lone CR, CRLF, printable and other bytes, as git's convert.c does
	if s.crlf == 0 {
		return b
	}
	if auto {
		if p := gather(parent); s.binary() || (p.crlf > 0 && !p.binary()) {
			return b
		}
	}
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}
```

`binary()` is: a NUL, or a lone CR, or more than one byte in 128 that is not printable. This function gave the same blob id as `git add` in 12,400 random cases with 31 attribute settings `[P]`.

4. The result lists changed files under `normalized_paths`, so the caller knows why the content id differs.

`working-tree-encoding` needs nothing: git stores UTF-8, and a tool sends UTF-8. `ident` and filters other than `lfs` are ignored; the server runs no filter program.

**Names that differ only in case.** `README` and `readme` in one directory break a clone on macOS and Windows. `changeset_create` and `land` compare each **new** path, part by part, with the other names in the same directory of the new tree. The comparison is `FoldPath` of `access.md`: Unicode case folding and NFC. A clash is `invalid` in `changeset_create`, and a `conflict` with kind `case` in `land`, because two harmless changes can meet there. Both answers name the two paths. Pairs that exist already do not matter. A plain `git push` is not checked: a project for Linux only may want such a pair, and it can push it.

## Files that are not text

One function decides what can be shown as text:

```go
// Omitted returns "" when b can be shown as text.
//   "binary"    a NUL in the first 8000 bytes; git uses the same rule
//   "too_large" more than 1 MiB on one side of a diff
func Omitted(b []byte) string
```

Text that is not UTF-8 is not left out. It is shown with U+FFFD and `lossy: true` (`reading.md`), and `writing.md` has the rules that keep such a file from damage: whole `text` for it is refused, an edit works on the raw bytes, and new bytes come as a `content_id`.

- **`file_read`** on such a file returns `content_id`, `size` and `"omitted":"binary"`, without `text`. The bytes come from `raw`.
- **`diff`** returns for the file `{"path","status","old":{"content_id","size"},"new":{…},"omitted":"binary"}` and no patch. If each file side that is there is a pointer, it returns `"omitted":"lfs"` with their `lfs` fields, because the change of a hash says nothing to a reader.
- **`changeset_create`** takes exactly one of these forms for each path. `writing.md` has the whole call, with `mode` and with the rule when `base_content_id` is needed:

| Form | For |
|---|---|
| `edits: [{old, new}]` | A small change of a text file |
| `text` | A new or whole text file, or the target of a link |
| `content_id` | Uploaded bytes: binary, large, or not UTF-8 |
| `from: {rev, path}` | A copy of an entry in a revision that this repository can read: file, link or submodule |
| `submodule_id` | A submodule entry |
| `delete: true` | Removal |

`from` moves no bytes. The server resolves the path itself, so no bare hash is trusted. It is the only way for an agent without a shell to restore an old version of an image, or to rename a binary file: `from` the old path plus `delete`. For an LFS pointer the pointer rule holds as always. Base64 in a tool call is left out: it would be paid for in the model's context.

## Operations

No new MCP tool. New fields on existing ones are above.

| Operation | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `lfs_missing` | `repo`, `cursor?` | `oid`, `size`, one `path` and `changeset_id` for each pointer that is reached and has no object | `read` | `not_found` | 5 | no |
| The routes under `info/lfs` | above | above | above | HTTP status, not our codes | 5 | no |
| `git-lfs-authenticate` over SSH | path, `upload` or `download` | JSON above | `read` or `write` | exit status 1 and a text | 5 | no |

Earlier than step 5: `lfs_pointers` is filled from step 1. The forms, the attributes, the check with `index-pack`, `Omitted` and the case check come with `changeset_create` in step 1; the attribute `merge` with `land` in step 2; `submodule_id` in reads comes with the import in step 3. Until step 5, a non-pointer on an LFS path is refused in `changeset_create` with a text that says why. Nothing in this part touches the hashed format, except mode 4, which is there already.

Everything a person does here works with stock git and git-lfs. `tal` is never needed.

## When things fail

| Case | Outcome |
|---|---|
| The server dies during a `PUT` | A temporary file remains. The storage part deletes temporary files at start. The client retries. |
| It dies after the rename, before the transaction | A file without a row. The storage part's sweep removes it. The client retries, sends all bytes again, and gets 200. |
| Two uploads of one object at once | Both write their own temporary file. The second finds the rows and drops its file. |
| Upload works, the push is refused | A row without a pointer. Nobody can read it. The collector removes it after 14 days. A new push in that time skips the upload. |
| The collector removes the row between batch and push | The pointer rule refuses the push and names the command. The next try uploads again. |
| The bytes on disk are damaged | git-lfs checks the hash after a download and fails. `tal verify` finds it. |
| `git` is missing or `check-attr` fails | `changeset_create` answers `unavailable` if a `.gitattributes` applies, and `invalid` after 5 seconds. It never stores unconverted text silently. |
| The LFS server of an import is down | The import finishes, the objects are listed as missing, and the next run gets them. |
| A token expires during a long clone over SSH | The next batch call gets 401, and git-lfs runs `git-lfs-authenticate` again. Not tried. |

## Security

- **A pointer as a key to foreign data.** Someone who knows a hash commits a pointer to it in their fork. The pointer rule refuses it. If `.lfsconfig` avoids that rule, the read rule still says no, because the fork has no row.
- **Asking whether a content exists.** An upload always takes all bytes. The batch answer depends only on this repository.
- **A wrong size.** The size in a pointer is a claim. Limits count received bytes. Rule 1 compares it with the real one.
- **Downloaded files as web pages.** A user can store HTML. `nosniff` and `application/octet-stream` keep a browser from running it on our host.
- **SSRF through an import.** A hostile LFS server can answer with `href: https://169.254.169.254/`. `Outgoing.Dial` checks the address of every connection.
- **Stealing the import credential.** It is never sent to a host other than the import host.
- **`.lfsconfig`** can send a client's uploads to another server. git-lfs allows it by design. A forge product can guard this file with a path rule.
- **`git` child processes** get validated paths on standard input, never as arguments, and a fixed environment. `check-attr` has a time limit, because a pattern of the caller decides how long it runs.

## Left out

| What | Why | What would bring it back |
|---|---|---|
| Locks | Above | A team with many files that cannot be merged |
| LFS bytes over SSH (`git-lfs-transfer`) | HTTPS is always there, and it is a second protocol to write | A network that allows only SSH |
| Resumable or multipart uploads | The basic transfer has none. A broken upload starts again. | Measured failures with files over 1 GiB |
| Signed links to object storage | A removed file stays reachable until the link expires, and a second access check appears | Measured load of transfers on the server |
| Splitting large files into chunks | One file, one hash is what LFS needs | Many versions of large, similar files |
| Turning LFS on for old history (`git lfs migrate`) on the server | It changes all ids. A person does it in a clone. | |
| Resolving submodule URLs in a tool | The agent can read `.gitmodules` | Agents that often fail at it |
| `-diff` and `linguist` attributes | They concern display, which products and git clients do | |

## Tests that prove it

1. With stock git-lfs over HTTPS and over SSH: track, push, clone, compare bytes. Cut the connection in the middle of a download and pull again: the log shows a `Range` request.
2. Two forks. A private file is uploaded to A. B commits a pointer to it by hand: the push is refused. With an `.lfsconfig` it is accepted, and the download in B gives 404 with the same text as for an unknown oid.
3. Delete the only branch with a pointer: the download gives 404 at once.
4. A fork made while the source has a draft with an LFS file: the fork can read the files of its branches and not the draft's.
5. Upload bytes that do not match the oid: 422, no row, no file.
6. The differential test: random contents, attributes and parents, `ToStored` against `git add`. The attributes include `crlf`, `crlf=input`, `crlf=auto`, `-crlf`, `text=input` and unknown values. It runs in CI with the oldest and the newest supported git.
7. `changeset_create` with a large binary on an LFS path, then a stock clone: `git lfs ls-files` lists it and `git status` is clean.
8. The hostile `.gitmodules` files listed above are refused by `changeset_create` and by a push. So are `sub/.gitmodules` with the URL `-u./payload` and `d/.gitattributes` with a line of 2,100 bytes, by `changeset_create`, by `resolve` in `changeset_combine`, and by a push. A `.gitattributes` with the slow pattern gives `invalid` within 6 seconds, and no git process is left.
9. Import from a git-lfs server that lacks one object and redirects another to a private address: the import finishes and lists both. A server that logs requests proves that the credential went to one host only.
10. `README` and `readme`: refused in one changeset, and by `land` when two drafts bring one each.
11. A PNG round trip with `from`, `content_id` and `delete`: the content id of the image never changes.

## Checked and not checked

Run on 2026-12-27 with git 2.43.0, git-lfs 3.8.1, Go 1.27.5, `modernc.org/sqlite` 1.64.0, on a machine under heavy load from other work:

- A Go server of about 200 lines with git's `http-backend`, the batch route, `GET`, `PUT`, rows per repository, and no `verify`. Push and clone over HTTP; over SSH with a stand-in for the `ssh` program, not a real SSH server. Range requests, error 404 and 410 for single objects, 404 and 501 for locks.
- A pointer pushed to a repository without the object: `git clone` ends with "Clone succeeded, but checkout failed".
- `ToStored` as printed above against `git add`: 12,400 cases with 31 settings, among them the forms of `crlf` and `text=input`; 4,385 converted, 0 different. `git check-attr`: 3 to 5 ms for one process, 52 ms for 12,400 paths. The slow pattern: killed after 5 s.
- `git index-pack --strict` on twelve `.gitmodules` files, and on packs with several files that each have their own tree, one of them bad.
- Relative submodule URLs over HTTP, from the same owner and from a fork.
- The read rule, then still without the test of `expires_at`, and the copy for a fork, on the tables of `schema.sql` in SQLite with 300,000 changesets, and in PostgreSQL 16.16 with 200,000 (0.35 ms, from the client). The present text of the rule and the rule `lfs_pointer_size` of `quality.md` ran on both databases with a few rows.

Read on 2026-12-27: the LFS documents `batch.md`, `basic-transfers.md`, `authentication.md`, `server-discovery.md`, `locking.md`, `spec.md` and parts of the client's source, all at version 3.8.1 (https://github.com/git-lfs/git-lfs/tree/v3.8.1/docs). GitLab's page on missing objects and `.lfsconfig` (https://docs.gitlab.com/topics/git/lfs/troubleshooting/). GitHub's refusal, error GH008, was seen only in search results and forum posts.

Not checked: real SSH, HTTPS, files over 3 MB, object storage, an import from a real forge, macOS and Windows clients, JGit's LFS client. The case check, `from`, the daily deletion and the import client are text only. Amazon's page gives the limit of one S3 `PUT` as 5 GB (`servers.md`); that this means 5 GiB is from memory.

**Built (2026-12-29):** the routes, `git-lfs-authenticate`, the read and pointer rules, the automatic pointer, reads with `lfs`, `lfs_missing`, and the objects through fork, land, expiry, import and follow, as Go code. Tests ran with stock git-lfs 3.8.1 over HTTP and SSH, and a cut download was resumed over HTTP, on one machine. Not run: the cut download over SSH, the oldest and newest git, a real forge, a git-lfs client against a server with a bucket, an object of 5 GiB. The time and memory for a push of very many paths were not measured again after the fix. So "text only" above no longer holds.

**Built (2026-12-29):** the upload for a mirror that goes out, tested against a fake LFS server of the tests, not a real one. A batch that the server refuses, a missing answer and a refused link hold back only the refs that reach such an object. Objects are uploaded one at a time (`events.md`, "Phase B: one run").
