# The permanent format

This part fixes the bytes that our ids are made of: changesets, annotated tags, file contents and directory trees. It also says how git ids follow from them, which input is valid, and what remains after an erasure. The main decision: **a changeset id covers salted hashes of its parts, not the parts themselves.** A message, an author line, a path or a file can then be erased, and the id of this and of every later changeset stays the same and still verifies.

The format is a draft until step 3 of the plan ends. After that no id ever changes.

## Decisions

| Decision | Why | Alternative refused |
|---|---|---|
| An id is 32 bytes, a SHA-256. The first hashed byte names the kind. File contents have no such byte. | One column type. The id of a file is its plain SHA-256, which is also the LFS id. | A kind byte in front of the id: 33 bytes everywhere. The column already says what an id is. |
| The id covers a short *record*: the parents, and one salted hash for each part. | A part can be erased without touching the id. | Hashing the bytes themselves. An erased message would then change all later ids. |
| The salt comes from a secret key of the pool and from the whole changeset. | The same input gives the same id: for a retry, a second import, and after a restore. Readers cannot test guesses. | *No salt:* anyone can test names and passwords against the hash, 1.5 million a second on one busy core. *A random salt:* a retry gets a new id unless each caller first looks up the git id, and after a restore from an older backup the commits imported again get new ids. |
| Signatures are a part of their own. | When an earlier commit is erased, git ids change and later signatures die. An old signature would also let readers test guesses about what was erased. | One part for the whole commit header. The message of each later signed commit could then no longer be verified. |
| All file changes of one changeset are one part. | A record has the same small size for one file and for 50,000. | One hash for each file. It needs a salt for each file, to save the proof of the other files in a changeset with an erasure. |
| The id does **not** cover the root tree. | See "Why not the root tree". | A hashed root tree id. |
| The list of changes is the exact difference to the first parent. A directory that becomes a file lists every deleted path. | One valid list for each change. History by path is one index lookup. | Implicit deletes, as in Mononoke. The history of a deleted file would miss its deletion. |
| Fixed-size integers, written by hand. | There is one encoding for each value, so a decoder needs no rule about shortest forms. | Protobuf, CBOR, or varints. Protobuf does not promise the same bytes from two releases. |
| File size is not hashed in a changeset. | The content id fixes it. A second copy could be wrong for ever. | `Size` in the hashed change, as in `design.md`. |
| No new dependency. | Standard library: `crypto/sha256`, `crypto/sha1`, `crypto/hmac`, `encoding/binary`. | A collision-detecting SHA-1 package. See Security. |

## Notation

- `u8`, `u32`, `u64`: unsigned integers, big-endian, fixed size.
- `bytes`: a `u32` length, then that many bytes. `[n]` is exactly n bytes with no length.
- `‖` joins bytes. Nothing is padded or aligned.
- "Plain order" compares byte by byte as unsigned values. If one string starts with the other, the shorter comes first. This is Go's `bytes.Compare`.
- Ids are written as lower-case hex: 64 digits for ours, 40 for git's. Upper case is refused.

The first byte of everything we hash, except file contents:

| Byte | Used for | Byte | Used for |
|---|---|---|---|
| `01` | changeset record | `06` | part `git_tree` |
| `02` | tag record | `07` | part `signed_tail` |
| `03` | directory tree | `08` | part `tail` of a tag |
| `04` | part `tail` | `09` | salt input of a changeset |
| `05` | part `changes` | `0a` | salt input of a tag |

An id never says its own kind. The database column and the API field do. Where two kinds are possible, a second field names the kind. No field accepts both a file id and a changeset id, so a file whose bytes look like a record does no harm.

## File contents

`id = SHA-256(content)`. `git id = SHA-1("blob " ‖ decimal length ‖ 00 ‖ content)`.

The git id needs the length **before** the first byte. An upload must therefore send `Content-Length`; without it the answer is `invalid`. The server compares the length and hashes both ids in one pass.

A symbolic link is a content that holds the target. A submodule entry has no content.

## Changeset

```go
type ID [32]byte    // of a changeset, tree node, content or tag
type GitID [20]byte // git's id of the same thing

type Changeset struct {
	Parents []ID     // as written, first parent first; repeats are allowed
	Tail    []byte   // the git commit from "author " to the last byte
	GitTree *GitID   // only if the standard git tree is not the received one; column git_tree_fix
	Changes []Change // ascending by Path, plain order
}
type Change struct {
	Path []byte
	Mode Mode
	Blob ID    // modes 1 to 3
	Link GitID // mode 4
}
```

`ID`, `GitID` and `RowID` (`storage.md`) have `MarshalText` and `UnmarshalText`. In JSON, each is a string of lower-case hex digits: 64, 40 or 32. `UnmarshalText` refuses upper case and every other length. `jsonschema-go` does not look at these methods and describes an `ID` as a list of 32 numbers `[P]`. So `internal/api` gives it `{"type": "string"}` for the three types, in `ForOptions.TypeSchemas`.

| Mode | Meaning | Git mode | Followed by |
|---|---|---|---|
| 0 | deleted | | nothing |
| 1 | regular file | `100644` | content id `[32]` |
| 2 | executable file | `100755` | content id `[32]` |
| 3 | symbolic link | `120000` | content id `[32]` |
| 4 | submodule | `160000` | commit id of the other repository `[20]` |

### Parts

| Part | Kind | Bytes | Present |
|---|---|---|---|
| `tail` | `04` | `Unsigned(Tail)` | always |
| `changes` | `05` | `u32` count, then for each change: `u8` mode ‖ `bytes` path ‖ id as above | always |
| `git_tree` | `06` | the git tree id `[20]` | if `GitTree` is set |
| `signed_tail` | `07` | `Tail` | if `Unsigned(Tail)` differs from `Tail` |

**`Unsigned(tail)`** is part of the format, so it is exact. The header part ends at the first empty line, or at the end if there is none. A header is a line plus the lines after it that begin with a space. Remove every header that begins with `gpgsig `, `gpgsig-sha256 ` or `mergetag `, each with its space. Change nothing else. The message stays as it is, also if it contains such words.

### Salts, record and id

```
whole     = SHA-256( 09 ‖ u32 parent count ‖ parents ‖ bytes(Tail) ‖ changes part ‖ GitTree or nothing )
salt(k)   = first 16 bytes of HMAC-SHA256( key = pool salt key, message = k ‖ whole )
leaf(k)   = SHA-256( k ‖ salt(k) ‖ part bytes )

record    = 01 ‖ u32 parent count ‖ parents ‖ leaf(04) ‖ leaf(05)
            [ ‖ 06 ‖ leaf(06) ]          if git_tree is present
            [ ‖ 07 ‖ leaf(07) ]          if signed_tail is present
id        = SHA-256( record )
```

`k` is the kind byte. An optional part that is absent adds no bytes. Optional parts stand in ascending order, each at most once.

Example, the second changeset of the vectors: an empty commit with one parent.

```
01 00000001 c980102989d35ccb…493f1     kind, one parent, its id
b7d81da656a6045c…f3854                 leaf of the tail
66c4d3c19aacce4e…37a4d                 leaf of the changes; the part is 00000000
SHA-256 of these 101 bytes = f846a0ba42bb0fb8667bc3ba956d55113dc058b8e162ee810c130cdc6854bd47
```

The **pool salt key** is 32 random bytes, made with the pool and never changed. A pool split off another one copies the key, so a new import still gives the same ids. The key never leaves the server.

### What a decoder refuses

It never skips what it does not know. It refuses: an unknown kind, mode or optional part; optional parts out of order; bytes left over; a count that the remaining bytes cannot hold (checked before memory is reserved); paths out of order or twice; a bad path; the null id for a submodule. It also refuses `p` and `p/x` in one list, unless exactly one of them is a deletion: that is a file that became a directory, or the reverse. In a tree node it refuses a received git tree id that is equal to the id of the standard tree, because then two node ids would name one directory.

Decoding and encoding again must give the same bytes.

### Shapes that are valid

- No changes: an empty commit.
- No parents: a root. A repository can have several. The changes are then against the empty tree.
- Several parents: a merge. The changes are the difference between the result and the **first** parent, so all that came from the other parents is in the list. The other parents are only named.
- Several parents and no changes: a merge that kept the first side.

### Reading a received git tree

A mode is octal text. `100xxx` is a regular file, or an executable if the owner's `x` bit (`0100`) is set. `120xxx`, `160xxx` and `40xxx` are link, submodule and directory. Every other mode is `invalid`. Leading zeros are allowed here; the validator decides about them. An entry for a directory that holds no file at any depth gives no entry. Compare the received bytes with the standard form below to know whether the node needs a received id.

The difference between two roots skips equal nodes. It stops with `too_large` as soon as a limit under Validation is passed. Without that, 9 small tree objects can describe 25 billion paths.

## Annotated tag

A light tag is only a ref row. An annotated tag is an object:

```
target    = u8 target kind ‖ target id [32]     target kind: 1 changeset, 2 tag
Tail      = the git tag bytes after the "object" and "type" lines; begins with "tag "
whole     = SHA-256( 0a ‖ target ‖ Tail )
leaf(08)  = SHA-256( 08 ‖ salt(08) ‖ Tail )
record    = 02 ‖ target ‖ leaf(08)              66 bytes
id        = SHA-256( record )
```

`salt(08)` is the function above with this `whole`.

The signature of a tag is the end of its message, inside `Tail`.

A tag, light or annotated, that names a file or a tree is not kept. A push of one is refused, and the report of an import names it (`import.md`). This is rare: git's own repository has one among 1,021 annotated tags. A later target kind changes no existing id.

## Directory tree

A tree is **derived** from changesets. No permanent id covers it. Its encoding can change in a later release under a new kind byte.

```
node = 03 ‖ u32 entry count ‖ entries ‖ [ received git tree id [20] ]
entry = u8 mode ‖ bytes name ‖ git id [20]
        ‖ content id or child node id [32]      not for mode 4
        ‖ u64 size                              only for modes 1 to 3
id   = SHA-256( node )
```

- Entries are ascending by name in plain order. A name has no `/`.
- Modes 1 to 4 are as above. **5** is a directory. **6** is a directory in which, or somewhere below which, the received git tree was not in standard form.
- An empty directory has no entry. The root of an empty repository is the node `0300000000`, id `a665e6b1…c68f`.
- The last 20 bytes exist only if the git tree of this directory came in another form than the standard one. The bytes received are then kept in `git_trees` under this id.

```go
type Mode uint8

type Entry struct {
	Name []byte
	Mode Mode   // 1 to 6
	ID   ID     // content or child node; zero for mode 4
	Git  GitID  // git id of the child; for mode 4 the commit of the other repository
	Size uint64 // modes 1 to 3, else 0
}
type Node struct {
	Entries  []Entry // ascending by Name, plain order
	Received *GitID  // only if the received git tree was not in standard form
}

func EncodeNode(n *Node) []byte
func DecodeNode(b []byte) (*Node, error)
func (n *Node) ID() ID       // SHA-256 of EncodeNode
func (n *Node) GitID() GitID // the git tree id, see below
```

These types stand in `internal/format`. The client has an `Entry` of its own (`checkout.md`).

Each entry carries the git id of its child. So the git tree of a directory follows from its node alone, for drafts as well, and no second set of trees is needed.

**Standard git tree of a node.** For each entry: git mode (`40000` for modes 5 and 6), a space, the name, `00`, the git id. Git sorts as if a directory name ended in `/`. So `a-b`, `a.c`, directory `a`, `a0` is git's order, and `a`, `a-b`, `a.c`, `a0` is ours.

**Git tree id of a node:** the received id if it has one, else `SHA-1("tree " ‖ decimal length ‖ 00 ‖ standard tree)`.

### Applying changes

```go
type Blob struct { // what an entry needs and a Change does not have
	Git  GitID
	Size uint64
}

// Apply gives the new root. written holds each new node, children before parents, the root last.
// With no changes it returns root and writes nothing. load returns a stored node, blob the facts of a content.
func Apply(root *Node, changes []Change, load func(ID) (*Node, error), blob func(ID) (Blob, error)) (newRoot *Node, written []*Node, err error)

// Diff is the reverse: the exact list of changes from old to new, ascending by path.
func Diff(old, new *Node, load func(ID) (*Node, error)) ([]Change, error)
```

The empty tree is `&Node{}`, not nil. `Apply` is also the check that `Changes` is an exact difference. For each name in the directory, take the change at that name and the changes below it:

1. A deletion needs a file, link or submodule there. A directory, or nothing, is `invalid`.
2. Changes below a name need a directory there, or nothing, after step 1. Apply them to the child. If the child has no entries left, remove its entry.
3. A new entry needs that no directory is left there. If the same mode and id are already there, nothing changes, and that is `invalid`.
4. The rewritten directory has the standard form: it loses its received git id. Untouched directories keep theirs.

The cost is the width of the directories on the changed paths.

`Diff` walks both directories by name and skips entries that are equal. It sorts its list at the end, because a walk comes to `a/b` before `a-b`, and plain order wants `a-b` first.

### When `GitTree` is set

`GitTree` is set if and only if the root has a received id or an entry of mode 6. It is then the root's git tree id. This rule holds for every changeset, also for one that the tool API makes on top of an old import. Reasons for a received id: modes like `100664`, zero-padded modes like `040000`, and entries for empty directories. Two commits that differ only in such bytes are two changesets.

## Git ids

| Object | Bytes |
|---|---|
| Commit | `tree <hex>` LF, then `parent <hex>` LF for each parent, then the stored `Tail` |
| Annotated tag | `object <hex>` LF `type commit` or `type tag` LF, then the stored `Tail` |

The git id is SHA-1 over `<type> <length>` ‖ `00` ‖ these bytes. The tree id comes from the root node, and parent ids from the parents' rows. No code formats a commit again, so no formatting rule has to be kept for old commits.

As long as nothing was erased, a changeset has one git id and a git commit has one changeset. After an erasure this still holds, because of rule 6 of Rewriting.

### Creating a changeset

One function does this for the tool API, a land, a push and an import. The inserts are one transaction (`storage.md`). Contents are hashed and stored before it.

1. A push or an import first looks up the git id in the pool. Found: done, that is the changeset. An id that an erasure replaced is refused.
   **This lookup is no proof of access.** The pool also holds private forks, deleted branches and expired drafts. So every parent, tree and content that a new commit or tag names must be **sent** in this push or fetch, or be readable in **this** repository: `reached`, or one of its drafts. Otherwise the answer is `missing object <id>`, the same text as for an id that does not exist. "Sent" is less than "in the pack": git completes a pack that holds only differences with objects from its own store. Only the first objects of the pack count, as many as the sender announced in its header. Git checks nothing of this: it accepted a hand-made commit that named a file which no ref reached, and then showed the file. `import.md` ("The check") and `git-side.md` ("Push") say where the check runs.
2. Check the input for its door (see Validation).
3. A git commit: read its trees into nodes, and take `Diff(first parent root, root)` as `Changes`. The tool API: `Apply` gives the root.
4. Set `GitTree` by its rule.
5. For a commit that we write: build the tail without a signature, sign the git commit bytes, and insert the `gpgsig` header (`access.md`).
6. Compute salts, record and id with `pools.salt_key`. The transaction of step 8 locks the row of the pool with `LockPool` (`storage.md`) and reads the key again, so that a removal cannot exchange the parents meanwhile. If the key or a parent has changed, begin again (`storage.md`). If the row exists, use it as it is, even if parts of it are erased, and never fill an erased part again. The answer says that the row was there only if this repository could read it before (`existed` in `writing.md`): it may be a draft of another fork.
7. Compute the git commit id. For a git commit it must equal the received one, else `invalid`. If another changeset has this git id and its git commit bytes are equal, return that changeset. If the bytes differ, answer `invalid`.
8. Insert the changeset, its files and its tree nodes, and the rows that show it in this repository (`storage.md`).

### Header text that we write

- `author <name> <<email>> <seconds> <zone>` and `committer …` likewise, an empty line, the message. If the message does not end in a line feed, add one.
- The time is whole seconds since 1970. The zone is always `+0000`.
- A `land` that rebases takes `Unsigned(Tail)`, removes the `committer` header, and inserts the new committer line after the author header and its continuation lines. Then it signs. All other headers and the message stay.

## Erasure

Erasure removes bytes and leaves the record. Any part can be erased.

### What an erased object looks like

- The row in `changesets` or `tags` holds a **replacement**: a tail, a list of changes or a git tree id. All code reads it like any other value. Git ids and trees are derived from it.
- One row in the table `erased` (`schema.sql`) holds `record`, the original bytes that hash to the id; `removal_id`, the last removal that changed the object; and one salt for each part. A salt that is NULL means that this part is erased, or that the record has no such part. A tag uses only the salt of its tail. Only the job of `removal.md` writes this table.

A changeset with nothing erased has no row here. Its salts and record are computed when needed, so the normal case stores nothing extra. The salts of the remaining parts must be saved **before** the old bytes go, because they depend on the whole changeset. Whoever deletes a changeset or tag deletes this row too.

Branches, checks, landed rows and events name changesets by native id, so an erasure moves none of them.

### What each erasure does

| Erased | Replacement | Parts that lose their proof |
|---|---|---|
| Message or ident | A new `Tail`. Default: `erased <erased>` for the idents that must go, the old times, and the message `erased <token>` | `tail` of that changeset |
| File content | The same file with the secret masked, or `erased <token>` for the whole content | `changes` of each changeset that lists the content |
| Path | One component gets a new name, `erased-<token>`. For a directory, this covers all below it. | `changes` of each changeset that lists a path there |
| Text of a tag | A new tag `Tail` | `tail` of the tag |

The old content id is erased with the list. It would be an unsalted hash of a possibly short secret. The server keeps it in the block list of `removal.md`, and never shows it.

`<token>` is random and different for each replaced item, so two erased things do not become equal. A mask is the same everywhere. Two changesets that differed only in the masked text can then get the same git id; rule 6 below keeps them apart.

`removal.md` chooses the masks, says who may do this, and when.

### Rewriting

The removal part runs this for every affected changeset of the pool, parents first. The order is `generation`, then `changeset_id`; but before a changeset come also the affected ones whose old git id its message names, because the new message holds their new ids (`removal.md`). The new values are prepared beside the old ones and exchanged in one transaction (`removal.md`).

1. Rewrite the root tree: rename the erased components and exchange the erased contents. Remember the result for each node and path, so that shared directories are done once. A directory that changes gets the standard form.
2. `Changes` becomes the difference between the new root of the first parent and the new root. If it differs from the old list, the part `changes` is erased.
3. If the root git tree id changed and the record has `git_tree`, that part is erased. Its new value follows from the rule above and can be NULL.
4. If the tail is to be replaced, or its message names an old git id, the part `tail` is erased.
5. If the tree, a parent's git id or the tail changed, the tail becomes `Unsigned(Tail)`, and `signed_tail` is erased if the record has it. The old signature covered bytes that no longer exist.
6. Compute the new git id. If another changeset of the pool has it, or it is an old id that was replaced, add the header `x-duplicate 1` as the last header of the tail, or the next free number, and erase `tail`. This happens when two changesets differed only in their signature or in masked text.
7. A tag gets the replacement for its text, if there is one, and new ids for the old ones in its message; both erase its part `tail`. A tag whose target got a new git id also loses its signature: cut the tail at the last line that begins with `-----BEGIN PGP SIGNATURE-----`, `-----BEGIN PGP MESSAGE-----`, `-----BEGIN SSH SIGNATURE-----` or `-----BEGIN SIGNED MESSAGE-----`. If this cuts something, its part `tail` is erased.
8. Delete the old tree nodes, received git trees and contents that nothing uses.

In a probe, one tail, one path and one content were erased in a history of 193 changesets. All 193 native ids still verified. The `changes` part was erased in 36, `tail` in 1 and `signed_tail` in 101. 129 git ids were new. `git fsck --strict` passed on the rebuilt repository. The probe did not exchange ids in messages; that of `removal.md` did.

### Verification

For one object:

1. Is there a row in `erased`? Then take record and salts from it. Else compute them.
2. `SHA-256(record)` must be the id. Decode the record. Its parents must be the parents in the rows.
3. For each part in the record: with a salt, the leaf must match. Without one, the part is *erased*: report it, do not fail.
4. If `signed_tail` is absent or erased, the stored tail must equal its own `Unsigned`.

`changeset_get` shows the erased parts, as `erased: ["tail"]`. `tal verify` runs these steps for every object; `quality.md` has all its rules.

The result is `ok`, `ok, erased: [parts]` or `damaged`. The server also requires that `removal_id` names a removal in `removals` that has finished or is running; otherwise the object is `damaged`. A client cannot check that. It must show an erased part as "replaced by the server, not proven" and must never report it as verified. So a server can hide or replace a part only with a visible mark. It can never change a parent.

### What erasure cannot do

- Old clones, forks elsewhere, logs and caches keep the data. **A leaked secret must still be changed.**
- An old git id is itself a hash of the erased bytes. Who has one, and has all the rest, can test guesses. So the server must not publish old ids. It answers "replaced by …" only to a caller who sends an old id. A message such as `This reverts commit <old id>` holds one too. The removal exchanges such ids in every rewritten commit and tag, which erases their `tail`.
- A caller with `write` can create the original again. The answer is then the existing id, which confirms the guess. This is one logged and limited call for each guess, with all the rest of the changeset right. A refused upload tells more. The server looks for the removed text inside each new file, so one file with millions of candidates tests them all at once. This cannot be avoided: a server that keeps a secret out must recognise it. So only a long random text stays unknown after a removal. A word or a short password can be found (`removal.md`).

## Why not the root tree

The id does not cover the resulting root tree, so a client trusts the server for it. We keep it so, for four reasons:

1. **Erasure.** A root covers every file and name in the snapshot. A secret that lived for 10,000 commits would be in 10,000 roots, and all of them would lose their proof. Today only the changesets that touched it do.
2. It would freeze the tree encoding for ever.
3. A client that wants a check has two. It can replay the changes. Or it can compute the git commit id from the nodes it fetched, the parents' git ids and the tail, and compare it with a git id from another source, such as a pinned commit. Nodes carry git ids for this. That check is SHA-1.
4. It can be added later as an optional part of new changesets. No old id would change.

The trust rule: a client takes "changeset X has root R" only from the server itself, over TLS, never from a shared cache. All below R it checks by hash. `tal verify` replays the changes and compares the stored roots.

## Validation

Two layers. The **format** rules hold for every door and are in the encoder and decoder. The **door** rules depend on who brings the data.

| | Format, all doors | Tool API adds | Push and import add |
|---|---|---|---|
| Path | 1 to 2,048 bytes. No empty component, `.`, `..` or NUL. No leading or trailing `/` | Valid UTF-8. No byte below `20` and no `7f`. Each component at most 255 bytes | |
| Git names, below | refused | refused | refused |
| Tail | At most 16 MiB. Begins with `author `. No NUL in the header part. The header part ends with an empty line, or the tail ends with a line feed | Written by us | git's own check |
| Tag tail | The same, but begins with `tag ` | `refs/tags/<name>` is a valid ref name | git's own check |
| Message | | 1 byte to 64 KiB, UTF-8, no NUL | |
| Name, email | | 1 to 255 bytes, UTF-8, no control character, no `<` or `>`, no space at either end | |
| Time | | Whole seconds. At most 15 minutes ahead of the server and 24 hours behind it | |
| Parents | at most 1,024 | | |
| Changes | At most 2,000,000 entries, and 256 MiB for the part | Request limits | |

The limit on changes bounds memory and stops hostile trees. A limit can be raised later: first all servers read the larger value, then they write it.

The path limit is 2,048 bytes because PostgreSQL cannot index a longer key: an insert with a path of 2,700 bytes failed.

**Git names.** A component is refused if a git client would refuse it or be harmed. Ported from git 2.43, `path.c` and `utf8.c`:

- `.git` in any letter case, also with ignorable Unicode characters in it (macOS), with dots or spaces after it, with `:` or `\` after it, or as `git~1` (Windows). Also after a `\` inside a component.
- Any spelling of `.gitmodules`, if the entry is not a regular or executable file. Any spelling of `.gitattributes`, if it is a directory or a submodule.
- Tool API only: a spelling of `.gitmodules` other than exactly that. The content of a changed `.gitmodules` is checked by git (`large-files.md`).

**Ref names.** `git check-ref-format`, and: begins with `refs/heads/` or `refs/tags/`; at most 512 bytes; components at most 250 bytes, so that `<name>.lock` is a legal file name; valid UTF-8, because the column is `TEXT`; the part after the prefix does not begin with `-`, is not `HEAD`, and is not 40 or 64 hex digits, which would look like an id. An import skips refs that fail and lists them.

### What an import may relax

A push runs git's strict check as it is. An import and a follow run the same check with exactly these messages lowered to warnings, and report each one. The list goes to `git index-pack --verify --strict=<id>=warn,…` (`import.md`):

| Fault in | Message ids |
|---|---|
| Dates | `badDate`, `badDateOverflow`, `badTimezone`, `zeroPaddedDate`, `missingSpaceBeforeDate` |
| Names | `badName`, `badEmail`, `missingEmail`, `missingNameBeforeEmail`, `missingSpaceBeforeEmail` |
| Message and signature | `nulInCommit`, `badGpgsig`, `badHeaderContinuation` |
| Tree form | `zeroPaddedFilemode`, `badFilemode` |

Everything else stays an error, above all: git names, `.gitmodules` contents, duplicate or unsorted entries, a missing author or committer, null ids. We keep the faulty bytes as they are, because they are in `Tail`, `GitTree` and `git_trees`.

`badFilemode` is only a notice in git. Stock `git push` with `receive.fsckObjects=true` accepted a tree with mode `100664` in a probe. So `GitTree` can also come from a push. For this option an unknown message id is fatal. Git 2.43 does not know `badGpgsig` and `badHeaderContinuation`, and does not complain about these faults either. So the server asks git at its start which ids it knows, and leaves out the others.

## Versions of the format

1. The kind byte is the version. There is no other version field.
2. An id is never computed again under new rules. Old records stay valid for ever.
3. A new optional part gets the next free number and is added at the end of the record. Changesets without it keep their ids.
4. A new mode, target kind or part is first *read* by one release and *written* by the next. Then two releases can run side by side.
5. A change that rules 3 and 4 cannot express gets a new kind byte. New changesets use it, and old ones stay.
6. SHA-256 repositories of git would need a new mode for 32-byte submodule ids and a second git id column. Nothing is reserved. **New users will meet this limit:** Git 3.0 plans SHA-256 as the default of `git init`, and git then refuses the push with "the receiving end does not support this repository's hash algorithm". So the answer of `repo_create` and the documentation must say `git clone` of the empty repository, which takes the format of the server, or `git init --object-format=sha1`.
7. Before the freeze a change of the format may come with a migration that refuses to run on a database with changesets. After it, never.

The freeze is one commit: `"frozen": true` in the vector file. From then on a test refuses any change to an existing line; new lines may be added.

## The vector file

`format-vectors.json` has one object on each line, so a diff is readable. All bytes are hex. `pool_key` is the salt key for all of it.

| List | What to check |
|---|---|
| `contents` | `bytes` gives `id` and `git_id` |
| `trees` | `entries` give `bytes`, `id` and `git_id`. With `raw_git_tree`, that is the received tree and `git_id` is its id. Children come before parents. |
| `changesets` | Parents, `tail`, `git_tree` and `changes` give the salts, `record` and `id`. `root_git_tree_id`, `git_parents` and `tail` give `git_commit_id`. `note` names the odd thing. A change of mode 4 has `git_commit` in place of `id`. |
| `tags` | The same. `unsigned_tail` is the tail after rule 7 of Rewriting. |
| `erased` | Seven of the changesets after one tail, one path and one content were erased. A salt that is `null` is an erased part. `erased` lists the expected result of the verification. |
| `header_rules` | `Unsigned` and the committer rule of `land` |
| `refused` | Bytes that the decoder for `kind` must refuse, and why |
| `paths` | `native` is the verdict for the tool API, `git` that for a push and an import. `mode` is the mode of the entry. |
| `refs` | `valid` is the verdict of the rule under "Ref names", for every door |

The changesets are 19 commits of a repository made for this: two roots, an empty tree, a file that becomes a directory and the reverse, an octopus with a repeated parent, a bad time zone, a negative date, Latin-1 with an `encoding` header, `gpgsig` with `mergetag`, `change-id` and unknown headers, no empty line, NUL in the message, a submodule, old modes, an entry for an empty directory, and a path that is not UTF-8.

## When things fail

| Case | Outcome |
|---|---|
| A call is repeated with the same time | Same tail, same salts, same id. The existing row is returned. |
| A call is repeated without a time | The clock moved, so there is a second draft. It expires. |
| Two servers create the same changeset | The primary key lets one win. The other reads the row and returns it. |
| Import, restore of an old backup, import again | The same native ids, because the key is in the backup. |
| The salt key is lost while the rows remain | Nothing can be verified. The key is in the row of the pool, so both are lost or kept together. A pool without a 32-byte key does not open. |
| Two files with one SHA-1 | The unique index refuses the second in the pool: `invalid`. |
| A server reads a part or mode it does not know | `unavailable`, and an entry in the log. It never guesses. |
| Crash during a rewriting | The removal part repeats it. The input is the old rows plus the list of replacements, and tokens are chosen before the start, so the result is the same. |

## Security

- **Guessing.** After an erasure, the record and the remaining salts are all that readers get. A leaf with a 128-bit unknown salt says nothing about its content. This needs the rules under "What erasure cannot do".
- **The salt key.** A thief of the database has the contents anyway. For erased parts the key allows guessing, so an old backup must be handled as if it still held them. It does hold them.
- **Hostile bytes.** The decoder bounds every count by the bytes left. Recursion depends on input only through directory depth, which the path limit bounds at 1,024; the limit is checked on the way down.
- **A second header.** `Tail` begins with `author ` and is never split at input that a caller controls: names, emails and times are checked before the text is built. So no caller can add a second parent or committer line.
- **SHA-1 collisions.** Go's `crypto/sha1` does not detect them. Three things limit the harm: the unique git id in a pool, our own SHA-256 ids, and git's programs, which stop on a known collision pattern when the objects enter the git copy. Then the land fails, before the branch moves.
- **Trust.** A valid id proves what was recorded. It does not prove who wrote it. The author and committer lines are claims; `origins` has the verified account.

## Left out

| Left out | Reason | What would bring it back |
|---|---|---|
| A salt or a proof for each changed file | One erased file takes the proof from the whole list of that changeset. The client trusts the server for the root anyway | Clients that verify single files of very large changesets |
| Hashed root tree | See above | A client that must check SHA-256 only. It is an optional part |
| Copy and rename marks | They are guesses; `diff` can compute them | Nothing in the format; it could be an optional part |
| Tags on files and trees | Rare | A target kind |
| Unicode normalisation, reserved Windows names, names that differ only in case | Git accepts them. They are rules for new writes, not for the format | A rule in the write path |
| Empty directories | Git has none. A received one survives in the git bytes | Nothing |
| `changeset_proof`: an operation that returns record, salts and raw parts | Nothing uses it. The checkout client trusts the server, `tal verify` checks on the server, and a client can compare a git commit id. It would be one more answer that an erasure must get right | A client that must not trust the server. The format allows it already |
| A text form with a prefix such as `cs_` | The field already says the kind | A field with mixed kinds |

## Tests that prove it

1. **Vectors.** Go reads the file and gets the same bytes, both ways. A second small program in another language, written from this text, does too.
2. **Git agrees.** Each `git_commit_id`, `git_tag_id` and `git_id` equals `git hash-object`. The standard trees equal `git mktree`, and a written commit equals `git commit-tree` with the same values.
3. **Whole repositories.** For every commit of git's own repository and of the first real one: import, drop the source, derive tree and commit from the rows. Every id is equal. This is the freeze test at the end of step 3.
4. **Import twice** into one pool: no new row. Into two pools: other native ids, the same git ids.
5. **Erase** a tail, a path and a content in the middle of a history. Every native id verifies. The old bytes, the old content id and the old git ids are in no table except the block list. The rebuilt git copy passes `git fsck --strict` and can be cloned.
   Three commits that differ only in the masked text keep three git ids.
6. **Create the erased changeset again:** the same id comes back and the row is unchanged.
7. **Names like git.** Random names from the dangerous pieces, compared with `git fsck --strict`; ref names with `git check-ref-format`; ident lines with `git fsck`. No difference.
8. **Fuzz** the decoders and the commit splitter: no panic, and what decodes encodes to the same bytes. A tree of 20 times the same subtree, 8 levels deep, is refused in seconds.
9. **Foreign objects.** Push a hand-made pack with only a commit and a tree that names a content of a private fork, then one that names a tree, then a parent. Each is refused with `missing object`, and nothing is stored.
10. **Damage.** Flip one byte in each stored column. `tal verify` reports `damaged`. Add a row to `erased` with a NULL salt and an unknown `removal_id`: `damaged`.

## Checked and not checked

**Run** on 2026-12-27 with Go 1.27.5, git 2.43.0 and PostgreSQL 16.16, by a probe of about 2,400 lines of Go, tests included. It has the encoder, decoder, `Apply`, `Diff`, the git derivation, the rewriting and the names check. It keeps its data in memory and in a file, not in SQL.

| Probe | Result |
|---|---|
| Whole histories. For each commit: derive the changes, apply them to the parent's tree, derive the git tree and commit from the result | All ids equal. git's repository: 86,839 commits, 22,022 merges, 9 roots, 100 commits without changes, 98 with `git_tree`. Also requests (6,741 commits, one bad time zone), resque (2,777, six with `git_tree`), grit (521) and strftime (193) |
| Sizes in git's repository | 284,833 changed paths, half of them in merges. Largest list 2,374, largest tail 17,545 bytes, longest path 85 bytes. All tree nodes, uncompressed: 4.6 GB, because its root directory is wide. Storage must not keep them whole |
| Odd commits | The 19 of the vector file, made with `git hash-object --literally`. One tree was also made with `git mktree` and one commit with `git commit-tree`: same ids |
| Second implementation | 83 lines of Python give the same bytes for all contents, trees, changesets, tags and erased objects. The same author wrote both. A third program, written by another reader from this text alone, gives the same values and refuses every line of `refused` |
| `Apply` and `Diff` with the signatures above, in a separate small program | The changes of all changesets in the vector file, and 100,000 random pairs of trees with files that become directories and the reverse: `Diff` gives a list that the decoder accepts, and `Apply` gives the other root |
| An `ID` with the two text methods, in a struct | `encoding/json` writes hex digits, reads them back and refuses capitals. `jsonschema-go` v0.4.3 described it as 32 numbers, and as a string with `TypeSchemas`, also behind a pointer |
| Erasure | strftime as told above. In resque: all 2,777 ids verify; `changes` erased in 557, `git_tree` in 6, `signed_tail` in 129, `tail` in 1; all git ids new. Rebuilt, `git fsck --strict` is silent and a clone works |
| Three commits that differ only in a secret, one mask for all | Three different git ids by rule 6, all native ids verify, `tail` erased in two |
| Names against `git fsck --strict` | 17,994 random entries, 961 refused by both, no difference |
| Ref names against `git check-ref-format` | 3,000 random names, no difference |
| Ident lines against `git fsck` | 6,000 random lines, no difference |
| Fuzzing, 40 seconds each | Record 210,000 runs, changes 243,000, tree 275,000, commit splitter 315,000: no fault at the end. An earlier run found one: the new committer line was put between an author line and its continuation. The rule for `land` above has the fix |
| Hostile tree, 25 billion paths | Stopped at the limit |
| Relaxed import | A strict `git fetch` refused requests and resque. With the list above, given as `fetch.fsck.<id>`, it took both, and the odd repository. `index-pack --strict=<id>=warn` knows 13 of the 15 ids and stops at the other two with `Unhandled message id` |
| `git init` with SHA-256 as the default (`GIT_DEFAULT_HASH=sha256`), git 2.43 on both sides | The push to a SHA-1 repository failed with the text above. A clone of an empty SHA-1 repository was SHA-1, with protocol 2 and 0 |
| Hand-made pack with a commit and a tree, `receive.fsckObjects=true` | `git receive-pack` took it, although no ref reached the file it named. `git show` then printed the file |
| Path as an index key | 2,048 and 2,600 bytes fit, 2,700 failed: `index row size 2768 exceeds btree version 4 maximum 2704` |

The run on git's repository used an earlier build of the probe, before `x-duplicate` and the last change of the names check. Both builds give the same native ids for resque.

**Not run:** the rewriting of tags (only the cut of the signature is in the vectors), the block list, the shared lock, the tables, two servers at once, and a history larger than git's.

**Read** on 2026-12-27: the sources of git 2.43.0 (`fsck.c`, `fsck.h`, `path.c`, `utf8.c`, `refs.c`), [git-fsck](https://git-scm.com/docs/git-fsck) and [fsck-msgids](https://raw.githubusercontent.com/git/git/master/Documentation/fsck-msgids.adoc) on git's main branch, and [BreakingChanges](https://github.com/git/git/blob/master/Documentation/BreakingChanges.adoc) for the plans of Git 3.0.

**Inference, not run:** that git's programs stop on a SHA-1 collision when an object enters the copy; the cost of a rewriting for a large pool; clients other than git 2.43 with the header `x-duplicate`; other releases of git. No legal reading was made of whether a salted hash is enough for an erasure under data protection law.
