# Quality: how we know that it works

This part gives the order in which the packages are built, the one test set-up for all of them, the crash and load tests, the gates of each step, and how a release is made or refused. The main decision: **there is one list of rules about stored data. The crash tests run it after every kill, and `tal verify` runs the same list in production.**

The tests of each part stay in the file of that part. This file does not repeat them. `[P]` marks a claim that was probed; the last section says how.

## Decisions

| Decision | Why | Alternative refused |
|---|---|---|
| Plain `go test ./...` with the standard library | One command for people, agents and CI. The tests need `git`, the PostgreSQL programs and MinIO, and no service that somebody must start first. | *A test framework:* nothing here needs one. *A container for each database:* it needs a container engine in every sandbox. |
| The test starts a PostgreSQL of its own from the installed programs | 0.8 s at the start, then 0.05 s for each fresh database, also as root `[P]` | The module `embedded-postgres`. It downloads the same programs from a third place, and is one more dependency. |
| A missing PostgreSQL or a too old git is a **failure**, not a skip | A skipped half of the suite looks green. | `t.Skip` |
| The test program is also `tal`: it starts itself as the server, and git starts it as the hook | The tests kill a real process and use the real `main`. No second build is needed `[P]`. | A server inside the test process. It cannot be killed. |
| A named point in the code calls a hook that is `nil` outside tests | `kill -9` at an exact place, not at a random time. The released program has no way to turn it on. | *Build tags:* then we test another program. *Random kills only:* they hit a window of a millisecond by luck. Random kills stay as an addition. |
| Each rule about rows is **one** SQL statement that must return no row | One statement sees one state of the database. So it runs beside a working server, with no lock, on both databases: over 3,400 passes beside a working probe server, no false alarm `[P]`. | Go code that reads table after table. It sees changes in the middle. |
| Every rule has a test that damages the data and expects this rule to report | A rule that never fired proves nothing. | |
| The load is a fixed number of new sessions for each second, whether or not the server keeps up | A client that waits for an answer before it sends the next request hides a stop. The same stop of one second gave a 99th percentile of 4 ms with waiting clients and 847 ms without `[P]`. | A fixed number of busy clients |
| The speed limits of the steps are the limits of `fallback.md`, which come from measurements of plain git | One set of numbers. A step cannot pass its gate and then fail the decision. | A second list of limits here |
| Builds are reproducible. CI builds, and a maintainer builds again, compares and signs | Two machines must agree. No signing key lies in CI. | A key in CI, or an attestation service that only one forge offers |

## Packages and the order of work

The module has ten packages of its own and one generated package. A package may import only those above it. A test runs `go list -deps` and checks this. A second test searches all string literals outside `store` for `FROM`, `JOIN`, `INTO` or `UPDATE`, followed by the name of a native table (`storage.md`), and allows none.

The module path is `github.com/this-is-not-engineering/talea`. `go.mod` and `go_package` in `internal.proto` use it, and `go get` loads the public package from `github.com/this-is-not-engineering/talea/client`. Names such as `internal/store` in these files are relative to it.

| Package | Holds | Main text |
|---|---|---|
| `internal/internalpb` | Generated from `internal.proto` | |
| `internal/format` | `ID` and `RowID`, encoder, decoder, tree application, git bytes, checks of paths, refs and idents, erasure, `ToStored`, `ParsePointer`. No files, no SQL. The client uses it too. | `format.md`, `large-files.md` |
| `internal/fault` | `Point(name)` and `Hook`. Ten lines. | here |
| `internal/db` | Open either database, the transaction helper, migrations, `schema.sql` | `storage.md` |
| `internal/access` | Accounts, tokens, grants, limits, and the checks of ref and path rules. The checks take the open transaction. | `access.md` |
| `internal/store` | Contents, changesets, trees, `reached`, `moveRefs`, events, jobs, collector, backup, the rules for `tal verify`. The repository and rule operations, such as `repo_create` and `rule_set`, because they write an event in the same transaction. The only package whose code names the tables of the native store (`fallback.md`). | `storage.md`, `events.md` |
| `internal/read` | Diff, blame, search, archive, and the calls for history and ancestry. Its queries are functions of `store`. | `reading.md` |
| `internal/gitcopy` | Runs git programs. Writes objects, `syncCopy`, repack, snapshots, `Convert` for push and import, follow, the git protocols and hooks, `Attributes`, the strict check. The only package that knows the layout of the git copy. | `servers.md`, `git-side.md`, `import.md`, `events.md` |
| `internal/merge` | `Create`, `ApplyEdits`, `combine`, `land`, versions of a change | `writing.md`, `merging.md` |
| `internal/api` | The table of operations, HTTP, MCP, the OpenAPI text | the operation tables |
| `internal/server` | Configuration, start and stop, homes, gRPC, the listeners for HTTPS and SSH, the job loop | `servers.md` |

Beside them: `cmd/tal` (the program), `client` (the public Go package, generated from the operation table), `internal/taltest` (test helpers), and `tools/` (load, build, comparison scripts, and `clientgen`). Large files, removal and required checks are files inside `store`, `gitcopy` and `api`. They become packages only if they get too large to read.

`go generate ./client` runs `tools/clientgen`, which writes a method for each operation and its types. A test fails if the file is not what the table gives. `client` needs only the standard library, so no type of `internal/` shows in it. `cmd/tal` calls the server through it.

| Step | Built, in this order | Depends on | Ready when somebody can |
|---|---|---|---|
| 0 | `format` with the vectors. `db` with `schema.sql`. In `store` only `Readable`, `advance`, `release` and the row writers. `taltest`. | | run the vectors, and ask two forks "who can read what" on both databases |
| 1 | `fault`. The rest of the `store` write path, but no moves. Uploads, jobs, expiry. `repo_create`, `repo_get`, `repo_list`. `access` with tokens. `read` for one revision. `gitcopy` with `Attributes` and the strict check. `merge` with `Create` and `ApplyEdits`. `api`, `server`, `cmd/tal`. Backup, restore, verify. | 0 | let an agent create and read a changeset over MCP |
| 2 | `moveRefs`, `landed`, events. `gitcopy`: object writer, `syncCopy`, clone and fetch. `merge` with `combine` and `land`. The rest of `read`. Path rules. Metrics. `tools/load`. | 1 | land a change and `git clone` it |
| 3 | `Convert`, import, repeated import, follow. Then the freeze and the decision. | 2 | import a real repository |
| 4 | Hooks, push over HTTPS, then SSH. `ref_set`. Repack and prune. | 3 | push from an editor |
| 5 | Checks. The outgoing mirror. Forks and the other repository operations. `merge`, `squash`, `pick`, `revert`, names of changes. Large files. Sign-in. Removal. Then `v1` and `client`. | 4 | use the protocol from a program outside this project |
| 6 | Bucket, homes, several servers. Then the pack cache, read copies and the checkout client, each only when its own gate says so. | 5 | lose a server and go on |

**These are needed before their feature,** because later is too late or much dearer: `pools.salt_key` and `repo_id` in step 0; `fault` points and the rules in step 1, with the first transaction; `rewrites` and `landed` in step 2; the table `erased` before the freeze.

The first release is made at the end of step 1, although nobody uses it. The upgrade test then has an old release from step 2 on.

## The test set-up

### One program in three roles

```go
// cmd/tal/main_test.go
func TestMain(m *testing.M) {
	if isHook(os.Args[0]) || os.Getenv("TAL_TEST_AS") == "tal" {
		taltest.SetHook() // reads TAL_TEST_KILL, see "Crash tests"
		if !isHook(os.Args[0]) { // a hook needs its input; for the server, end of input means that the test died
			go func() { io.Copy(io.Discard, os.Stdin); os.Exit(3) }()
		}
		main()
		os.Exit(0)
	}
	code := m.Run()
	taltest.StopPostgres()
	os.Exit(code)
}
```

`tal` finds out by its own name that it is a hook (`servers.md`), and the links in `hooks/` point to `os.Executable()`. So under test they point to the test program. A stock `git push` over HTTP ran through both hooks this way `[P]`.

### Both databases

```go
// EachDB runs f on an empty database of each kind, with the complete schema.
func EachDB(t *testing.T, f func(t *testing.T, dsn string))
```

- **SQLite:** a new file in `t.TempDir()`.
- **PostgreSQL:** one server for each test program, started when the first test asks. `initdb --locale=C -E UTF8`, a unix socket in a temporary directory, no TCP port. The schema is loaded once into a database `tpl`. Each test gets `CREATE DATABASE t<n> TEMPLATE tpl`.
- The programs come from `PATH`, or else from the newest `/usr/lib/postgresql/*/bin`.
- PostgreSQL refuses root, and sandboxes of agents often run as root. Then the child gets the uid of the account `postgres`, with `SysProcAttr.Credential`.
- `fsync` stays on. The server refuses to start without it, and the tests get no way to switch this check off.

**No process may stay behind.** A small shell starts PostgreSQL and then reads a pipe that the test holds. When the test ends in any way, the pipe closes:

```sh
initdb … ; postgres -D … & p=$!
cat >/dev/null; kill -INT $p; wait $p; rm -rf "$dir"
```

After `kill -9` of the test program, PostgreSQL and its directory were gone within two seconds `[P]`.

Writing each test for both is worth its small cost. In the probe one query used `min()` on a `BYTEA` column. SQLite ran it and PostgreSQL 16 has no such function `[P]`. A test of query plans makes its pool **after** `ANALYZE`, because a new pool is where PostgreSQL chose badly (`storage.md`).

### Git

`taltest.Git(t, dir, args…)` runs the installed git with an empty `HOME`, `GIT_CONFIG_NOSYSTEM=1`, a fixed name, email and time. So equal steps give equal ids. The suite must pass with git 2.43 and with a newer one; CI runs both.

### Fixtures

| Fixture | Where | Use |
|---|---|---|
| `format-vectors.json` | copied to `internal/format/testdata/` | Golden vectors |
| Small repositories, made by Go code with fixed times | in memory, then `git` | Most tests. No binary file in our history. |
| `testdata/db/<release>.sqlite.gz` and `.sql.gz` | one pair for each release, under 200 KB, made by the release script | Upgrade |
| Public repositories, fixed at a commit id in `tools/repos.txt` | `$TAL_TEST_REPOS` | Differential tests, import, load |

Without `TAL_TEST_REPOS` the tests on public repositories skip, so that `go test ./...` works on a laptop without a network. With `TAL_TEST_FULL=1`, `taltest.Need` turns every skip into a failure. The nightly run sets it. Tests 2 and 16 of `removal.md` run on their own repository, or on the one that `TAL_TEST_REPO` names, with a text of its first commits in `TAL_TEST_LITERAL`.

### Golden vectors

1. `internal/format` reads the file and checks every list in both directions. It gives the `git_*` values also to the installed git.
2. The test prints the bytes that differ. It never writes the file. A flag that updates vectors would make a wrong id right.
3. Until the freeze, a change of the file is a normal change with a review. The freeze is one commit that sets `"frozen": true` and stores the SHA-256 of each line in `frozen.txt`. From then on a test refuses a missing or changed line. New lines are allowed.
4. The answers of the operations have golden files too, in `internal/api/testdata/`: one request and one answer for each operation and each error, on `/v1` and over MCP. The size limit of the tool list (`reading.md`) is tested there.

### Fuzz targets

Each target has its seeds in `testdata/fuzz/`. A plain `go test` runs the seeds, `tools/fuzz.sh 5m` fuzzes each target for five minutes.

| Target | Package | Must hold |
|---|---|---|
| `FuzzRecord`, `FuzzChanges`, `FuzzTreeNode`, `FuzzTag` | `format` | No panic. What decodes, encodes to the same bytes. |
| `FuzzSplitCommit` | `format` | Head and tail together are the input |
| `FuzzPath`, `FuzzRefName`, `FuzzIdent` | `format` | Same verdict as the fixed list of rules. The nightly run also asks git. |
| `FuzzApplyDiff` | `format` | `apply(base, diff(base, x)) == x` |
| `FuzzTreeDelta` | `store` | Same, for `trees.data` with a base |
| `FuzzPktLine`, `FuzzWants`, `FuzzProcReceive` | `gitcopy` | No panic, bounded memory. No unknown line is let through. |
| `FuzzHunks` | `merge` | All hunks as `branch` give one side, as `change` the other |
| `FuzzPathInOut`, `FuzzCursor`, `FuzzGlob` | `api` | Round trip. A changed cursor is `invalid`. |
| `FuzzRequest` | `api` | Any JSON to any operation: an error code of the fixed list, never a panic |
| `FuzzPointer` | `format` | LFS pointer: same verdict as git-lfs on the seeds |

A found input goes into the seeds in the same commit as the repair.

## Crash tests

### How to kill the server at a point

```go
package fault

// Hook is nil outside the tests. A test may kill the process or wait in it.
var Hook func(name string)

func Point(name string) {
	if Hook != nil {
		Hook(name)
	}
}
```

The program under test gets `TAL_TEST_KILL=move.committed:4`. `taltest.SetHook` counts the calls, and at the fourth one it sends `SIGKILL` to its own process. Only test code reads the variable. No package outside `_test.go` files and `taltest` may set `Hook`; a test greps for it.

**The list of points is not kept by hand.** The test reads all `fault.Point("…")` from the source. For each point, twice:

1. Start the server with the point and a count.
2. Run the load below until the process dies. If it lives for 15 seconds, the test fails with "the load never reached …". So a new point without a test cannot exist.
3. Start the server again on the same data, with no point.
4. Run all rules, then the ledger checks, then `git fsck --full --strict`.

The probe did this with 12 points, a real git copy and real pushes. In three complete runs it was killed 72 times on each database, and all rules were silent each time `[P]`.

**The load.** Three callers land on `main`, each call with a new `request_key`. One lands on a second branch, and creates and deletes `feat` and `feat/x` in turn. One stock git client fetches and pushes two branches in one push. Points of rarer work (import, removal, migration, backup) have their own short load in the test of that part.

**Example: `move.committed:4`.**

1. Client A sends its land with `request_key` `a-17` and writes "sent a-17" in the ledger. The server commits: `move_no` 52, `event_no` 52. This is the fourth commit of a move, so the process kills itself. A gets no answer.
2. On disk: `refs` and `ref_moves` have move 52. The git copy still has 51. `event_shown` is 51.
3. The new server takes the lock, sees 51 < 52, runs `syncCopy`, and sets `event_shown` to 52.
4. The rules: `event_shown` and `ref_is_last_move` are silent. `copy_refs` finds the same commit in both.
5. The ledger: A sends `a-17` again and gets the id of move 52. There is still one row with this key.

### The points

| Point | What is on disk at this moment | Step |
|---|---|---|
| `content.temp_written`, `content.renamed` | A file without a row | 1 |
| `changeset.in_tx`, `changeset.committed` | Nothing; a draft that nobody heard about | 1 |
| `job.done` | The work is done, the row in `jobs` still there | 1 |
| `collect.committed`, `unlink.half` | Rows gone, files not | 1 |
| `backup.db_copied`, `backup.before_rename`, `restore.contents_copied` | A backup or target that is not finished | 1 |
| `migrate.between` | One file of two has run | 1 |
| `land.objects_in_copy` | Git objects that no ref reaches | 2 |
| `move.in_tx`, `move.committed` | Nothing; a move that the git copy lacks | 2 |
| `copy.deletes_done`, `copy.refs_set`, `move.shown` | Half of the refs; all refs, event hidden; all done, no answer sent | 2 |
| `import.batch`, `import.before_refs` | Changesets that only drafts hold | 3 |
| `rebuild.temp_ready`, `rebuild.renamed` | A new copy under a temporary name; the renamed copy | 3 |
| `follow.moves_done`, `follow.mode_set`, `follow.compared` | Refs moved, state not; `following` together with `out`; a switch that has compared and not switched | 3, 5 |
| `push.accepted`, `push.between_refs` | Changesets as drafts, no ref; one of two refs moved | 4 |
| `fork.committed` | A repository without a git copy | 5 |
| `split.batch`, `split.before_switch` | Half a pool | 5 |
| `removal.scan`, `removal.rewrite`, `removal.searched`, `removal.copies`, `removal.switch_round`, `removal.switch_searched`, `removal.in_switch`, `removal.open_repaired`, `removal.open_renamed`, `removal.purge_files`, `removal.step` | As in `removal.md` | 5 |
| `dbcopy.table` | A target database without a row | 6 |
| `snapshot.put`, `home.claimed`, `home.given` | Files without a row; a home without a copy; a home that moved | 6 |

`Attributes` and the strict check have no point, because they write nothing that stays.

Git's own programs are killed too: the test kills the process group of a running `receive-pack`, `index-pack` or `repack`, and the server must go on.

**A late git process.** When the server is killed, a `git update-ref` that it started may live on. In the probe it wrote after the next server had repaired the copy, and a deleted branch came back. `event_shown` was equal to `event_no`, so no later repair would look for it `[P]`. `servers.md` has the answer: every program that writes refs inherits the lock file of `data_dir`, and the next server waits for that lock. With this the fault was gone `[P]`. The test holds back `git update-ref` with a wrapper in `PATH`, kills the server, and checks the refs.

**Power loss.** `kill -9` does not lose what the kernel has in memory, so it cannot find a missing `fsync`. Before the end of step 3, and after each change in how files are written: run the load in a virtual machine that can be thrown away, and write `b` to `/proc/sysrq-trigger`. The kernel then restarts at once and writes nothing. The client runs on another machine and keeps the ledger. Do it 20 times on each database.

### Races in a fixed order

`Hook` may also wait on a channel. Then a test stops one transaction at a point and lets the other pass. Random load finds these by luck; the fixed order finds them each time.

| First, held | Second | Must hold |
|---|---|---|
| `syncCopy` before its lock | A move commits | The new event stays hidden (`events.md`) |
| Collector after it chose a parent | A second collector on the other child | The parent goes in the end |
| Collector before commit | A create on the same parent, or with the same content | One of them runs again |
| `land` after the plan | A push to the branch | The land plans again |
| A change of `ref_rules` before commit | A land | The land sees the new rule |
| `removal.in_switch` | A create on a rewritten parent | The create runs again with the new git id |
| Home stopped inside `moveRefs` | Another server claims the home | The old write is refused |
| `move.in_tx` of a `land`, a `ref_set`, an import and a push, one after the other. Each brings a commit that is in the copy for two days and that no ref reaches | The weekly repack | The repack waits for the maintenance lock (`servers.md`). Afterwards `git fsck --connectivity-only` finds nothing missing |
| The weekly repack, held by a wrapper for `git` in `PATH` | A `land` of such a commit, and a `land` with new objects only | The first one is `unavailable` after 10 seconds. The second one lands, and its objects stay |

## The rules

Three lists. `tal verify` runs the first two. The third needs to know what clients were told, so only tests can run it.

### Rows

They are one Go slice, `store.Rules`, of a name, a damage and a statement. Each statement must return no row; the first two columns of a returned row name the object. After the name stands the damage: the statement with which the test breaks good data, so that the rule must report it. All of this text ran on both databases `[P]`.

```sql
-- move_numbers        UPDATE repos SET move_no=move_no+1
SELECT r.repo_id, r.move_no FROM repos r WHERE r.mode<>'purging' AND
  (r.move_no <> (SELECT count(*) FROM ref_moves m WHERE m.repo_id=r.repo_id)
   OR r.move_no <> (SELECT COALESCE(max(m.move_no),0) FROM ref_moves m WHERE m.repo_id=r.repo_id));
-- event_numbers       DELETE FROM events WHERE event_no=3
SELECT repo_id, event_no FROM (
  SELECT repo_id, event_no, lead(event_no) OVER (PARTITION BY repo_id ORDER BY event_no) AS nxt FROM events) e
  WHERE nxt <> event_no+1 AND nxt <= event_no+1000000;
-- event_last          UPDATE repos SET event_no=event_no+1
SELECT r.repo_id, r.event_no FROM repos r WHERE r.mode<>'purging' AND
  r.event_no <> (SELECT COALESCE(max(e.event_no),0) FROM events e WHERE e.repo_id=r.repo_id)
  AND r.event_no < 1000000 + (SELECT COALESCE(max(e.event_no),0) FROM events e WHERE e.repo_id=r.repo_id);
-- event_shown         UPDATE repos SET event_shown=event_no+1
SELECT r.repo_id, r.event_shown FROM repos r WHERE r.mode<>'purging' AND (r.event_shown < 0 OR r.event_shown > r.event_no
  OR (r.event_shown < r.event_no AND NOT EXISTS (SELECT 1 FROM events e WHERE e.repo_id=r.repo_id AND e.event_no=r.event_shown+1 AND e.move_no IS NOT NULL)));
-- event_of_move       UPDATE events SET move_no=NULL WHERE move_no=2
SELECT m.repo_id, m.move_no FROM ref_moves m
  JOIN (SELECT repo_id, min(move_no) AS first FROM events GROUP BY repo_id) f ON f.repo_id=m.repo_id AND m.move_no>=f.first
  LEFT JOIN (SELECT repo_id, move_no, count(*) AS n FROM events WHERE move_no IS NOT NULL GROUP BY repo_id, move_no) e
    ON e.repo_id=m.repo_id AND e.move_no=m.move_no WHERE e.n IS DISTINCT FROM 1;
-- event_order         UPDATE events SET move_no=CASE move_no WHEN 1 THEN 2 ELSE 1 END WHERE move_no IN (1,2)
SELECT repo_id, event_no FROM (
  SELECT repo_id, event_no, move_no, lag(move_no) OVER (PARTITION BY repo_id ORDER BY event_no) AS prv FROM events WHERE move_no IS NOT NULL) e
  WHERE prv >= move_no;
-- move_chain          UPDATE ref_moves SET old_id=new_id WHERE move_no=2
SELECT repo_id, move_no FROM (
  SELECT repo_id, move_no, old_id, lag(new_id) OVER (PARTITION BY repo_id, ref ORDER BY move_no) AS prv FROM ref_moves) m
  WHERE old_id IS DISTINCT FROM prv AND NOT EXISTS (SELECT 1 FROM repos r WHERE r.repo_id=m.repo_id AND r.mode='purging');
-- ref_is_last_move    DELETE FROM refs
SELECT l.repo_id, l.ref FROM (
  SELECT m.repo_id, m.ref, m.move_no, m.new_id, m.new_tag_id, row_number() OVER (PARTITION BY m.repo_id, m.ref ORDER BY m.move_no DESC) AS n FROM ref_moves m) l
  LEFT JOIN refs r ON r.repo_id=l.repo_id AND r.name=l.ref
  WHERE l.n=1 AND ((l.new_id IS NULL AND r.name IS NOT NULL) OR (l.new_id IS NOT NULL AND
    (r.name IS NULL OR r.changeset_id<>l.new_id OR r.move_no<>l.move_no OR r.tag_id IS DISTINCT FROM l.new_tag_id)))
  UNION ALL SELECT r.repo_id, r.name FROM refs r JOIN repos o ON o.repo_id=r.repo_id
  WHERE o.mode<>'purging' AND NOT EXISTS (SELECT 1 FROM ref_moves m WHERE m.repo_id=r.repo_id AND m.ref=r.name);
-- ref_inside_ref      INSERT INTO refs SELECT repo_id, name || '/x', pool_id, changeset_id, NULL, move_no FROM refs
SELECT a.repo_id, a.name FROM refs a JOIN refs b ON b.repo_id=a.repo_id AND b.name > a.name || '/' AND b.name < a.name || '0';
-- landed_ref          UPDATE landed SET ref='refs/heads/other'
SELECT l.repo_id, l.move_no FROM landed l JOIN ref_moves m ON m.repo_id=l.repo_id AND m.move_no=l.move_no WHERE m.ref<>l.ref OR m.new_id IS NULL;
-- parent_positions    UPDATE changeset_parents SET position=1
SELECT p.changeset_id, count(*) FROM changeset_parents p GROUP BY p.pool_id, p.changeset_id HAVING max(p.position)<>count(*)-1 OR min(p.position)<>0;
-- generation          UPDATE changesets SET generation=generation+1 WHERE depth=2
SELECT c.changeset_id, c.generation FROM changesets c WHERE c.generation <> 1 + COALESCE(
  (SELECT max(q.generation) FROM changeset_parents p JOIN changesets q ON q.pool_id=p.pool_id AND q.changeset_id=p.parent_id WHERE p.pool_id=c.pool_id AND p.changeset_id=c.changeset_id),0);
-- depth_and_chain     UPDATE changesets SET depth=depth+100 WHERE depth=3
SELECT c.changeset_id, c.depth FROM changesets c
  LEFT JOIN changeset_parents p ON p.pool_id=c.pool_id AND p.changeset_id=c.changeset_id AND p.position=0
  LEFT JOIN changesets q ON q.pool_id=p.pool_id AND q.changeset_id=p.parent_id
  LEFT JOIN changesets b ON b.pool_id=c.pool_id AND b.chain_id=c.chain_id AND b.depth=c.depth-1
  WHERE c.depth <> 1+COALESCE(q.depth,0) OR (b.changeset_id IS NOT NULL AND b.changeset_id IS DISTINCT FROM q.changeset_id)
    OR (q.chain_id = c.chain_id AND b.changeset_id IS NULL);
-- root_tree           UPDATE changesets SET tree_id=changeset_id WHERE depth=2
SELECT c.changeset_id, c.depth FROM changesets c WHERE NOT EXISTS (SELECT 1 FROM trees t WHERE t.pool_id=c.pool_id AND t.tree_id=c.tree_id);
-- tree_base           UPDATE trees SET base_depth=4
SELECT t.tree_id, t.base_depth FROM trees t LEFT JOIN trees b ON b.pool_id=t.pool_id AND b.tree_id=t.base_id
  WHERE t.base_depth <> CASE WHEN t.base_id IS NULL THEN 0 ELSE b.base_depth+1 END OR t.base_depth>31;
-- reached             UPDATE reached SET depth=depth-1
WITH RECURSIVE a(repo_id, pool_id, id) AS (
    SELECT repo_id, pool_id, changeset_id FROM refs
    UNION SELECT a.repo_id, a.pool_id, p.parent_id FROM a CROSS JOIN changeset_parents p WHERE p.pool_id=a.pool_id AND p.changeset_id=a.id),
  w AS (SELECT a.repo_id, c.chain_id, max(c.depth) AS depth FROM a CROSS JOIN changesets c WHERE c.pool_id=a.pool_id AND c.changeset_id=a.id GROUP BY a.repo_id, c.chain_id)
  SELECT w.repo_id, w.chain_id FROM w LEFT JOIN reached h ON h.repo_id=w.repo_id AND h.chain_id=w.chain_id WHERE h.depth IS DISTINCT FROM w.depth
  UNION ALL SELECT h.repo_id, h.chain_id FROM reached h LEFT JOIN w ON h.repo_id=w.repo_id AND h.chain_id=w.chain_id WHERE w.depth IS NULL;
-- unowned_changeset   DELETE FROM drafts
SELECT c.changeset_id, c.depth FROM changesets c WHERE
  NOT EXISTS (SELECT 1 FROM changeset_parents p WHERE p.pool_id=c.pool_id AND p.parent_id=c.changeset_id)
  AND NOT EXISTS (SELECT 1 FROM refs r WHERE r.pool_id=c.pool_id AND r.changeset_id=c.changeset_id)
  AND NOT EXISTS (SELECT 1 FROM drafts d WHERE d.pool_id=c.pool_id AND d.changeset_id=c.changeset_id)
  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.kind IN ('collect','split_pool'));
-- unowned_tree        DELETE FROM changeset_trees
SELECT t.tree_id, t.base_depth FROM trees t WHERE
  NOT EXISTS (SELECT 1 FROM changeset_trees c WHERE c.pool_id=t.pool_id AND c.tree_id=t.tree_id)
  AND NOT EXISTS (SELECT 1 FROM trees b WHERE b.pool_id=t.pool_id AND b.base_id=t.tree_id)
  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.kind IN ('collect','split_pool'))
  AND NOT EXISTS (SELECT 1 FROM removals r WHERE r.pool_id=t.pool_id AND r.state='running');
-- unowned_content     DELETE FROM changeset_files
SELECT t.content_id, t.size FROM contents t WHERE
  NOT EXISTS (SELECT 1 FROM changeset_files f WHERE f.pool_id=t.pool_id AND f.content_id=t.content_id)
  AND NOT EXISTS (SELECT 1 FROM uploads u WHERE u.pool_id=t.pool_id AND u.content_id=t.content_id)
  AND NOT EXISTS (SELECT 1 FROM lfs_objects l WHERE l.pool_id=t.pool_id AND l.oid=t.content_id)
  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.kind IN ('collect','split_pool'))
  AND NOT EXISTS (SELECT 1 FROM removals r WHERE r.pool_id=t.pool_id AND r.state='running');
-- home_row            UPDATE homes SET epoch=0
SELECT r.repo_id, 0 FROM repos r LEFT JOIN homes h ON h.repo_id=r.repo_id WHERE h.repo_id IS NULL OR h.epoch<1;
-- removing_mode       UPDATE repos SET mode='removing'
SELECT r.repo_id, 0 FROM repos r WHERE (r.mode='removing') <> EXISTS (
  SELECT 1 FROM removal_repos x JOIN removals m ON m.removal_id=x.removal_id
  WHERE x.repo_id=r.repo_id AND x.state<>'open' AND x.old_mode<>'deleted' AND m.state IN ('blocked','running'));
-- removal_ended       UPDATE removals SET request=removal_id WHERE state='done'
SELECT removal_id, 0 FROM removals WHERE state IN ('done','cancelled') AND request IS NOT NULL
  UNION ALL SELECT w.removal_id, count(*) FROM removal_rewrites w JOIN removals m ON m.removal_id=w.removal_id WHERE m.state IN ('done','cancelled') GROUP BY w.removal_id;
-- removed_content     INSERT INTO removal_targets SELECT m.removal_id, 'content', c.content_id, c.pool_id, NULL FROM removals m JOIN contents c ON c.pool_id=m.pool_id WHERE m.state='done'
SELECT c.content_id, c.size FROM contents c JOIN removal_targets t ON t.pool_id=c.pool_id AND t.target_id=c.content_id AND t.kind IN ('content','lfs')
  JOIN removals m ON m.removal_id=t.removal_id WHERE m.state='done' AND c.created_at<=m.finished_at;
-- retired_id_in_use   INSERT INTO retired_git_ids SELECT m.pool_id, t.git_id, 'tag', t.tag_id, m.removal_id FROM removals m JOIN tags t ON t.pool_id=m.pool_id
SELECT c.changeset_id, 0 FROM changesets c JOIN retired_git_ids g ON g.pool_id=c.pool_id AND g.git_id=c.git_id
  UNION ALL SELECT t.tag_id, 0 FROM tags t JOIN retired_git_ids g ON g.pool_id=t.pool_id AND g.git_id=t.git_id;
-- erased_known        UPDATE removals SET state='blocked'
SELECT e.object_id, 0 FROM erased e LEFT JOIN removals m ON m.removal_id=e.removal_id WHERE m.state IS NULL OR m.state NOT IN ('running','done');
-- account_name        UPDATE principals SET name = 'anna' WHERE name = 'ana'
SELECT p.principal_id, p.name FROM principals p LEFT JOIN principals o ON o.principal_id = p.owner_id
  WHERE p.kind <> 'retired' AND ((p.owner_id IS NOT NULL) <> (p.name LIKE '%.%')
    OR (p.owner_id IS NOT NULL AND p.name NOT LIKE o.name || '.%') OR (p.kind = 'agent' AND p.owner_id IS NULL));
-- repo_owner          UPDATE repos SET owner='nobody' WHERE owner='ana'
SELECT r.repo_id, r.owner FROM repos r WHERE NOT EXISTS (SELECT 1 FROM principals p
  WHERE p.name = r.owner AND p.kind IN ('person', 'group') AND p.owner_id IS NULL);
-- grant_holder        UPDATE grants SET right_name = 'server_admin' WHERE right_name = 'repo_admin'
SELECT g.principal_id, g.right_name FROM grants g JOIN principals p ON p.principal_id = g.principal_id
  WHERE p.kind NOT IN ('person', 'service', 'group') OR (g.scope = 'server' AND p.owner_id IS NOT NULL)
    OR (g.scope <> 'server' AND g.right_name IN ('server_admin', 'principal_admin'))
    OR (g.right_name = 'assume') <> (g.scope LIKE 'service:%');
-- member_kind         UPDATE principals SET kind = 'agent' WHERE name = 'bob'
SELECT m.group_id, m.principal_id FROM group_members m JOIN principals g ON g.principal_id = m.group_id
  JOIN principals p ON p.principal_id = m.principal_id WHERE g.kind <> 'group' OR p.kind NOT IN ('person', 'service');
-- token_chain         UPDATE tokens SET principal_id=(SELECT principal_id FROM principals WHERE name='bob') WHERE parent_id IS NOT NULL
SELECT t.token_id, p.token_id FROM tokens t JOIN tokens p ON p.token_id = t.parent_id
  JOIN principals a ON a.principal_id = t.principal_id
  WHERE (t.principal_id <> p.principal_id AND a.kind <> 'service' AND a.owner_id IS DISTINCT FROM p.principal_id) OR t.ssh_key_id IS NOT NULL;
-- one_primary         UPDATE emails SET is_primary = 1
SELECT principal_id, count(*) FROM emails WHERE is_primary = 1 GROUP BY principal_id HAVING count(*) > 1;
-- rule_value          UPDATE ref_rules SET on_result = 1 WHERE check_name = ''
SELECT repo_id, pattern FROM ref_rules WHERE on_result NOT IN (0, 1) OR (on_result = 1 AND check_name = '');
-- one_signing_key     UPDATE signing_keys SET valid_until = NULL
SELECT max(public_key), count(*) FROM signing_keys WHERE valid_until IS NULL HAVING count(*) > 1;
-- rewrite_row         UPDATE rewrites SET how='land'
SELECT changeset_id, merged_files FROM rewrites WHERE from_id=changeset_id
  OR how NOT IN ('rebase','merge','squash','pick','revert') OR merged_files<0 OR resolved_files<0;
-- change_version      UPDATE changes SET versions=0
SELECT v.change_id, v.version FROM change_versions v JOIN changes c ON c.repo_id=v.repo_id AND c.change_id=v.change_id
  WHERE v.version<1 OR v.version>c.versions;
-- lfs_pointer_size    UPDATE contents SET size=1024
SELECT p.content_id, c.size FROM lfs_pointers p JOIN contents c ON c.pool_id=p.pool_id AND c.content_id=p.content_id WHERE c.size>=1024;
-- check_row           UPDATE checks SET reported_by=NULL
SELECT changeset_id, name FROM checks WHERE state NOT IN ('requested','running','pass','fail') OR attempts NOT IN (0,1,2)
  OR (state='requested' AND (claimed_by IS NOT NULL OR attempts<>0)) OR (state='running' AND (claimed_by IS NULL OR attempts=0 OR lease_until=0))
  OR (state='pass' AND reported_by IS NULL);
-- import_row          UPDATE imports SET credential=principal_id WHERE state='done'
SELECT i.repo_id, i.started_at FROM imports i WHERE i.state NOT IN ('waiting','running','done','failed','stopped')
  OR (i.state IN ('waiting','running')) <> (i.finished_at IS NULL) OR (i.finished_at IS NOT NULL AND i.credential IS NOT NULL);
```

- After a restore the numbers of events jump by 1,000,000 (`servers.md`). `event_numbers` and `event_last` allow a jump of this size or more, and report every smaller gap.
- In a repository that is being purged, the moves and events go in batches, the lowest numbers first. The rules about totals leave the mode `purging` out. The rules about gaps hold between two batches `[P]`.
- The "unowned" rules hold because a new changeset always comes with a draft, a new content with a changeset or an upload, and a new tree with `changeset_trees`, each in one transaction. The exceptions are a waiting job `collect`, a running removal, and a `split_pool` job, whose new pool has no refs and drafts until its last transaction.
- A new table that names a changeset, content or tree adds its line to the "unowned" rules, and its own rules here. The damage test fails for a rule without a damage. For the test, foreign keys are off (`PRAGMA foreign_keys=OFF`, `SET session_replication_role=replica`), and each damage is rolled back.
- `removed_content` looks only at contents that are older than the end of the removal. The same bytes may come back later if `keep_out` was `false`, and that is no fault.
- The unique indexes and foreign keys are not repeated here. `PRAGMA integrity_check` and `foreign_key_check` on SQLite, and `pg_amcheck` on PostgreSQL, test them. One land for each `request_key` is such an index: `ref_moves_by_key`.

All together took 1.3 s on SQLite and 0.7 s on PostgreSQL for 20,000 changesets of small test data in 200 repositories, one of them with 30,000 moves. The rules about history alone took 1.6 and 0.7 s for a real repository of 19,689 changesets and 61,742 contents, and 5.6 s on SQLite for git's own 86,839 changesets and 168,175 contents `[P]`. No rule may read the whole log of a repository again for each of its moves.

They found a real fault in the probe of another part: 2,280 trees had a wrong `base_depth`, and one chain of bases was 1,228 long, not 31 `[P]`.

### Bytes and the git copy

These read files and start git, so they are not one statement. A row that disappears meanwhile is not a fault. An object with a row in `erased` follows "Verification" in `format.md`.

| Rule | Exact test |
|---|---|
| `content_bytes` | The file exists and decodes to `size` bytes, which give `content_id` and `git_id`. If they are fewer than 1,024, `ParsePointer` gives exactly the row in `lfs_pointers`, or there is none. |
| `tree_bytes` | Each node, rebuilt from its bases, gives `tree_id` and `git_id`. Each child in it exists. |
| `changeset_bytes` | In order of `generation`: the changes, applied to the tree of the first parent, give `tree_id`. The native id, the git id, `generation`, `depth` and `committed_at` are computed again and equal. The chain is that of the first parent, or a new one. |
| `tag_bytes` | The ids of `tags` and of `git_trees` are computed again and equal |
| `copy_refs` | Read `event_no` and `event_shown`, all refs with their git ids, then `git for-each-ref`, then `event_no` again. If the two numbers were equal and the third is the same, both lists must be equal. If not, wait 50 ms and start again. After 20 tries report `busy`, which is not a fault. `HEAD` names `default_branch`. `refs/changes/` is left out, because those refs are made when a client asks for them. |
| `copy_objects` | `git fsck --connectivity-only`. With `--rebuild`: a complete `git fsck --full --strict`, where the messages that an import accepts are no fault. A failed run is repeated up to three times: a repack beside it makes false alarms. |
| `no_retired` | `git cat-file --batch-check` for every id in `retired_git_ids`: each is `missing`, in every copy and base |
| `no_erased_text` | For each finished removal with `keep_out`: its prints find nothing in the contents, tails, tags, and text columns of the pool. The bytes of contents are read once for this rule and `content_bytes`. A literal without `keep_out` has a print only in the file for a restore, not in `removal_prints`; so only the rehearsal of `removal.md` looks for it. |
| `erased_place` | For each finished removal: the file in `removals/` names, for each content that the removal took whole, the changeset and a print of the path. Each such place of the pool of the removal that the database has holds a token. It asks nothing about which contents a restore treats as erased. |
| `files_without_row` | A count, not a fault, for files younger than 7 days. Older ones are a fault: the sweep does not work. |

A server checks the copies on its own disk, in the directory of the present epoch and with the present `removal_no`. Another copy is built anew before its next use. A repository in mode `removing` skips `copy_refs`. The answer of `tal verify` has the number of checked copies in `copies`, and the ids of the busy ones in `busy_copies`.

**When they run.** A job `verify_rows` runs the row rules once a day. A fault goes to the log with rule and object, and raises the metric `tal_verify_faults{rule}`, for which the operator sets an alarm. It never repairs and never stops the server. The byte rules cost reading time and run by hand: `tal verify` after a restore, before and after an upgrade, and once a month on the restored backup (`servers.md`). That way they also test the backup.

### The ledger

The test client writes down each request before it sends it, and each answer. After a crash and a restart:

| Rule | Exact test |
|---|---|
| `acked_is_kept` | Every acknowledged land, ref change and push is in `ref_moves`, exactly once. Its commit is an ancestor of the branch in the git copy, unless a later acknowledged move forced it away. |
| `one_land_per_key` | For each `request_key`, acknowledged or not: at most one row in `ref_moves` for each ref. Sending it again gives the first id if there was one, and the change is on the branch once: its line is in the file once. If a later move dropped it, the answer is `invalid`. |
| `refused_is_nothing` | A refused land, push or ref change left no row in `ref_moves` |
| `draft_readable` | Every acknowledged `changeset_create` is readable with the same id |
| `events_complete` | A reader that ran all the time and followed its `cursor` has every number once, without a gap. At the moment it read a `ref` event, the copy had that commit. |
| `clone_equals_store` | A fresh `git clone --mirror` has the refs of `ref_list`, and each file of three random commits equals `raw` |
| `other_repo_sees_nothing` | A token for a second fork gets `not_found` for each private id in the ledger, through every operation that takes an id, and through `git fetch <id>` |

## Tests against stock git

Git is the judge. Each test does the same work with both and compares the complete result, not a sample of its form. Expected differences are in a list in the test, each with the id and the reason. An unexpected one fails, and so does an expected one that no longer appears.

| Subject | Ours | Git | Compared |
|---|---|---|---|
| Import and rebuild | import, delete the copy, build it from the rows | the source | all refs, all commit, tree and tag ids; `fsck` |
| History | `history` with path, `base`, `first_parent` | `git log --format=%H` | the set of ids; the order must be a valid one, parents after children |
| Ancestry | `ancestry`, `contains` | `git merge-base --all`, `for-each-ref --contains` | equal |
| Diff | `diff` | `git apply --cached` of our patch; `git diff-tree -r --raw` | resulting tree; list of paths and modes |
| Blame | `blame` | `git blame --porcelain` | share of equal lines; every named line really is there |
| Merge | `combine` for merge, rebase, pick, revert | `git merge-tree --write-tree` | tree, or both report a conflict |
| Search | `search` | `git grep -n -I -P` | lines |
| Push | hooks and `moveRefs` | a bare repository with `receive.fsckObjects=true`, the same `receive.fsck.*` exceptions as ours, and no rule of ours | see below |
| Names | the checks in `format` | `git fsck --strict`, `git check-ref-format` | verdict |
| Archive | `GET …/archive` | `git archive --format=tar` | names, modes, bytes |

The numbers of cases are in the files of the parts.

**Push, accept or refuse.** 2,000 random pushes to both servers: new branch, fast-forward, forced, deletion, `a` against `a/b`, two refs at once, tags, a merge, odd idents, broken objects, large packs. If git refuses, we must refuse. If only we refuse, the message must be one of our own rules (protected branch, first parent, committer, path rule, pointer, removal, moved tag). After each push both have the same refs, except for these. Then the same with 2.43 and the newest git as the client.

**The public repositories.** All are cloned once and fixed at a commit id. Nothing is ever pushed to them.

| Repository | Commits | Why |
|---|---|---|
| `caddyserver/caddy` | 5,687 | Small. Also used in short runs. |
| `prometheus/prometheus` | 19,689 | Merges, release branches, 492 refs. It has an empty tree, which broke a probe `[P]`. |
| `hashicorp/consul` | 30,709 | 11,581 files, many refs |
| `git/git` | 86,839 | 22,022 merges, 9 roots, criss-cross merges, a wide directory, trees in odd form |
| `psf/requests`, `resque/resque`, `mojombo/grit` | small | Commits that git's strict check refuses |
| `torvalds/linux` | over a million | Only at the end of step 3 and before a change of the store. It shows time and memory at that size. |

The first six run every night. Counts are those of 2026-12-27.

## The load test

`tools/load` is one Go program. It takes a file with numbers and an empty server, imports the repositories, runs, and prints one JSON report. It must never run against the present forge.

### The model

Nobody has given numbers yet. So the numbers are inputs:

```json
{
  "minutes": 20, "busy_hour_share": 0.15, "times": 1,
  "repos": [{"path": "git.git", "weight": 5}, {"path": "caddy.git", "weight": 1}],
  "people": {"count": 0, "fetches_day": 0, "pushes_day": 0, "clones_day": 0},
  "agents": {"sessions_day": 0, "clone_share": 0.0, "think_s": 5,
             "reads": 0, "searches": 0, "history": 0, "creates": 0, "lands": 0, "same_file_share": 0.0},
  "ci": {"jobs_per_change": 0, "how": "shallow", "same_commit_within_s": 60, "changes_day": 0}
}
```

- Rate of a kind at the busy hour = `number a day × busy_hour_share / 3600 × times`. Starts are random with this mean (Poisson).
- **An agent session** starts at its planned time. Inside it the calls follow each other with the thinking time between: search, reads, create, land. With `clone_share` it clones first.
- **A person** fetches, most times with nothing new, and pushes one small commit.
- **CI** starts when a change lands: `jobs_per_change` jobs fetch the same commit within `same_commit_within_s`. This is the case that the pack cache is for. `how` is `shallow`, `full` or `tar`.
- `same_file_share` of the lands touch one common file, such as a lock file.
- The time of a call counts from its **planned** start. A late start counts as waiting.

**Without the owner's numbers** the test still gives an answer: the largest rate that the server holds. It raises `times` by half in each round of five minutes until a gate below breaks. The report then names the lands and reads a second that this machine held, and the owner's numbers only say how much of that is needed. For this a file `tools/load/invented.json` has made-up values, and its name says so.

### What is measured

| Measure | From |
|---|---|
| For each operation: number, errors by code, 50th, 95th, 99th percentile, longest | the load program |
| Phases of a land: `objects`, `commit`, `copy`, `show` | `tal_move_seconds` |
| Processor time of `tal`, of git, of PostgreSQL. Largest memory. | metrics, `/proc` |
| Bytes sent, for git and for the tools | metrics |
| Growth of database, contents and copies for each 1,000 changesets | `tal_store_bytes` |
| Repeated transactions, waiting for a connection or the SQLite lock | metrics |
| Faults | `tal verify` after the run. A run with a fault has no valid times. |

`tools/load -fixed` makes a fixed list of calls, one after the other and then 16 at once, and prints the same report. `fallback.md` uses it for its limits and has the times of plain git to compare with. The program speaks only `/v1`, so it can judge the fallback as well.

## The gates

A step ends when its row holds. All times are 95th percentiles on one machine with 4 processors, 16 GB and an SSD, for `git/git`, with nothing else running. The limits marked `=` are fixed. The times are proposals. Where `fallback.md` has a limit for the same call, it is the same limit. "All rules" means the three lists above.

| Step | Correct | Fast enough | Works in practice |
|---|---|---|---|
| 0 | `=` Vectors in Go and in the second program. `=` All ids of four histories. The isolation test on both databases. | Ids of a changeset with 10 files under 1 ms | |
| 1 | All points of step 1, 20 kills each, all rules | `file_read` 10 ms. `changeset_create` 100 ms at 10 a second. | Backup during load, restore on another machine, `tal verify` silent. An agent works over MCP. |
| 2 | All points of step 2. `=` No difference to git that is not in a list. | `land` with everything 150 ms at 2 a second, and 1 s at 10 a second on one branch. `history` of a path 160 ms. | `=` Each acknowledged land is in the next `git fetch`: 10,000 of 10,000 |
| 3 | The table below | The table below | The table below |
| 4 | All points of step 4. 2,000 random pushes. Git 2.43 and the newest. | A push of one commit takes at most 0.5 s longer than to a bare repository | This project's own repository lives on it for two weeks |
| 5 | All points of step 5. The removal rehearsal. The suite with two neighbouring releases. | Required checks add at most 5 ms to a move | A program outside this project uses only `/v1` and finds nothing missing |
| 6 | One hour of random kills and pauses with three servers. All rules. | Takeover 40 s. The owner's load times 2. | A server is lost in working hours, and no user reports a problem |

A night with a fault in the rules, or with an unexpected difference to git, blocks the next step until it is explained. A test that fails sometimes is a fault, not a "flaky test": the seed is in its output and it is repaired or removed with a reason.

### The numbers for the decision after step 3

`fallback.md` says when to switch to plain git ("When to switch", rows 1 to 9). This file says how each number is made. The table is filled in with nothing left empty. R1 is the owner's own repository, R2 is `git/git`, R3 is `torvalds/linux`.

| # | Number | How | Row in `fallback.md`, limit |
|---|---|---|---|
| 1 | Refs and commit ids that differ after import and after a rebuild of the copy | R1, R2, R3 | 1: none |
| 2 | `git clone`, complete and `--depth 1`: ours, and from the present forge | R1, R2. Median of 5 in turn, same client and network, same hour | 2: at most twice as long |
| 3 | Work of one agent: find an error text, change it, land. Calls, tokens, minutes. The same with a clone. | R2, ten times | 3: it ends every time and never clones |
| 4 | Weeks used, and lines of Go without tests for each package | the calendar, `wc -l` | 4: ten weeks |
| 5 | Time to import, commits a second, time to build the copy from the rows, largest memory | R1, R2, R3 | 5: copy in 8 hours |
| 6 | Bytes: rows, contents, git copy, against a fresh bare clone | R1, R2, R3 | 6: at most 10 times |
| 7 | Each reading operation: 50th and 95th percentile, one caller and 16 | R1, R2, `-fixed` | 7: `file_read` 10 ms, `history` 160 ms |
| 8 | `changeset_create` and `land`: the same, with each phase, at 1, 2, 5 and 10 a second | R1, R2 | 8: 100 ms and 150 ms |
| 9 | Largest `times` that holds, and what ended it | the owner's numbers, or else the invented ones | none; should be 2 with the owner's numbers |
| 10 | Faults of the rules in the last 14 nights | CI | none; must be 0 |
| 11 | The first real repository in phase A of `follow` for one week: refs that differ, longest delay | `follow_get` | none; 0, and under 5 minutes |
| 12 | Share of the lines of row 4 that a switch would throw away | `store`, `format`, import | none; the owner decides |

A fault in row 1 or 10 comes first: the other numbers mean nothing until it is repaired. Rows 7 and 8 compare with single calls of plain git. They do not prove that the native store is faster under load.

The format is frozen only after "go on", with: rows 1 and 10 at zero, vectors for every odd thing that R1 to R3 had, the vectors of erased objects verified by both programs, and the power test done. After the freeze, no id can change.

## What the owner should measure now

Everything here only reads. Start now: the forge keeps some of these numbers for days only. Set `R=owner/name`. Take a normal week.

**For any forge, in a mirror clone** (`git clone --mirror <url> r.git && cd r.git`):

```sh
git count-objects -vH                                   # size of the pack
git rev-list --count --all; git for-each-ref | wc -l    # commits, refs
git ls-tree -r HEAD | wc -l                             # files
git rev-list --objects --all | git cat-file --batch-check='%(objectsize) %(objecttype) %(rest)' \
  | grep ' blob ' | sort -rn | head -20                 # largest files
git log --first-parent --since=90.days --date=format:%Y-%m-%dT%H --format=%cd HEAD \
  | sort | uniq -c | sort -rn | head -5                 # busiest hours: lands
for i in 1 2 3 4 5; do time git clone -q --bare <url> x.git; rm -rf x.git; done
```

The last line also gives row 2 of the decision. Do not run it during the busiest hour.

**GitHub**, with `gh`:

| Number | Command | Note |
|---|---|---|
| Clones a day | `gh api "repos/$R/traffic/clones?per=day"` | Last 14 days only. Needs rights on the repository. Save it every week. |
| CI runs in a week | `gh api "repos/$R/actions/runs?created=2026-12-01..2026-12-07&per_page=1" --jq .total_count` | |
| Checkout time in CI | `gh api "repos/$R/actions/runs/<id>/jobs" --jq '.jobs[].steps[] \| select(.name\|test("checkout";"i")) \| ((.completed_at\|fromdate)-(.started_at\|fromdate))'` | For 50 runs of the most used workflow. Whole seconds. |
| Merged changes in a week | `gh api -X GET search/issues -f q="repo:$R is:pr is:merged merged:2026-12-01..2026-12-07" --jq .total_count` | |
| API limit used | `gh api rate_limit` with the token of an agent, every 10 minutes for a day | Does not count against the limit |
| Fetches and pushes by account | `gh api "enterprises/<name>/audit-log?include=git&phrase=created:2026-12-26&per_page=100" --paginate` | GitHub Enterprise Cloud only. Git events are kept for 7 days. |

**GitLab:** `GET /projects/:id/statistics` gives fetches for each of the last 30 days, HTTP only and not SSH. `GET /projects/:id/pipelines?updated_after=…` and `/projects/:id/merge_requests?state=merged&updated_after=…` give the rest; read the header `x-total`.

**A forge of your own** (GitLab, Gitea, Forgejo) behind a web server with the usual access log:

```sh
awk '$6=="\"POST" && $7~/git-(upload|receive)-pack$/ {h=substr($4,2,14); k=$7; sub(/.*git-/,"",k)
  n[h" "k]++; b[h" "k]+=$10} END{for(i in n) print n[i], int(b[i]/1e6)" MB", i}' access.log | sort -rn | head
```

It prints calls and bytes for each hour, fetch and push apart. SSH is not in it.

**From people and the agents' platform**, because no forge knows it: agent sessions a day and at the busiest moment; how many of them clone; calls in one session by kind; the fields of the load file that are still 0; the largest repository expected in two years; which repository comes first.

## Releases

### Version

The release number of `servers.md` (1, 2, 3, …) is a constant in the source, `const Release = 9`. The git tag is `v0.<release>.<patch>` until `/v1` is stable, and `v1.<release>.<patch>` after it. The number goes on: `v0.9.2` can be followed by `v1.10.0`. There is never a `v2`.

A **patch** has no migration, no new form of data and no change in `internal.proto`. So every patch of a release works beside every other one, and going back is always possible.

### Building

```sh
# tools/build.sh <directory>
set -eu; mkdir -p "$1"
for p in linux/amd64 linux/arm64 darwin/arm64 darwin/amd64; do
  CGO_ENABLED=0 GOOS=${p%/*} GOARCH=${p#*/} go build -trimpath -ldflags='-s -w -buildid=' \
    -o "$1/tal-${p%/*}-${p#*/}" ./cmd/tal
done
(cd "$1" && sha256sum tal-* > SHA256SUMS)
```

`go.mod` names the exact Go version in its `toolchain` line. Two clones of one commit in different directories gave the same bytes, with the commit and the version inside the file `[P]`. `syncfs` exists only on Linux: code that calls it needs a second file for other systems, or the build for macOS fails `[P]`. Windows follows with the checkout client in step 6. There is no package for a distribution and no installer. The operator who wants a container copies the file into an image that has git; an example with five lines stands in the documentation.

### Making one

1. The tag is pushed. CI runs `full` on it and prints `SHA256SUMS`.
2. A maintainer runs `tools/build.sh` in a clean clone on another machine and compares the two files. If one byte differs, there is no release.
3. The maintainer signs: `ssh-keygen -Y sign -f <key> -n tal-release SHA256SUMS`. The key belongs to a person, on a hardware token if possible. The public keys are in the file `RELEASE_KEYS` of the repository, in the form of `allowed_signers`. A new key is added by a commit that a holder of an old key signs.
4. The files, `SHA256SUMS`, `SHA256SUMS.sig` and the notes go up together. The notes say: new tables, new fields, the lowest git version, what changes for an operator.
5. `testdata/db/<release>` is made with this program and committed.

A user checks with two commands, and a changed list was refused `[P]`:

```sh
ssh-keygen -Y verify -f RELEASE_KEYS -I release@<domain> -n tal-release -s SHA256SUMS.sig < SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
```

### What is promised

| Of | Promise | Test that holds it |
|---|---|---|
| Format | After the freeze every id stays valid for ever, and every later release reads every older record | The vectors. The nightly import. |
| Database and contents | Release N takes over the data of N-1. Go one release at a time. Within a release forward and back; to N-1 only as `servers.md` says. A backup is restored with the release that made it. | Each `testdata/db/<release>`, upgraded through all releases, then all rules; and the suite with two releases at once |
| `/v1` and MCP tools | Within `v1` only new operations and new optional fields. A field keeps its meaning. Error codes stay. Text for people may change. `v1beta` promises nothing. | `tools/compat.sh`: every golden request of the last release still gives an answer with at least the same fields and types |
| Go package `client` | Go's rules for `v1`: what compiles today compiles tomorrow | `apidiff` against the last tag |
| Git side | A commit id never changes, except by a removal. URLs, `refs/for/` and `refs/changes/` stay. A higher lowest git version is announced one release before. | Clone made with the last release, `git fetch` from the new one: no forced update |
| `internal.proto` | Neighbouring releases only | `buf breaking` in `tools/compat.sh` |
| Configuration | A removed field gives an error that names its successor. It is never ignored. | A test with the file of each release |
| Layout of `data_dir`, tables, git copy, log lines | Nothing. Use the API. | |

`tools/compat.sh` is not built. Until then no test holds the promises for `/v1`, `client` and `internal.proto`.

### When a release is refused

It is refused, not discussed, if one of these is true:

- a test failed or was skipped in `full` on exactly this commit;
- the builds of the two machines differ;
- `tools/compat.sh` reports a removed or changed field, and the release is not still `v0`;
- a line of the frozen vectors changed;
- the upgrade from release N-1, or the suite with N-1 beside N, was not run;
- a patch contains a migration;
- the load test holds less than 80 % of the last release on the same machine, and the notes do not explain it;
- `govulncheck` names a fault that our code reaches.

**A bad release that is already out** is never replaced under the same number, because the checksum database of Go and all users have seen it. The next patch gets out, the notes of the bad one say "do not use" in the first line, and `go.mod` gets a `retract` line. If it damages data, the text says which rule finds the damage. The server has no contact with us and does not look for updates; operators follow the releases of the repository. Users report a security fault by the private channel that `SECURITY.md` names.

## CI of this repository

One file, `.github/workflows/test.yml`. It is minimal: no matrix, no service container, no secret. One job runs in a container, for one reason: Ubuntu 24.04 has git 2.43.0, our lowest version, while the runner's image has 2.56.1.

```yaml
name: test
on:
  pull_request:
  push:
    branches: [main]
    tags: ["v*"]
  schedule:
    - cron: "23 2 * * *"
permissions:
  contents: read
concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}

jobs:
  # The runner image: PostgreSQL 16 and a recent git.
  test:
    runs-on: ubuntu-24.04
    timeout-minutes: 30
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          fetch-depth: 0
          persist-credentials: false
      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7.1.0
        with:
          go-version-file: go.mod
      - run: go install github.com/minio/minio@RELEASE.2025-10-15T17-29-55Z
      - run: test -z "$(gofmt -l .)"
      - run: go mod tidy -diff
      - run: go generate ./... && git diff --exit-code
      - run: go vet ./...
      - run: go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
      - run: go test -count=1 -race ./...
      # The 1 s of servers.md, test 16, holds only without -race.
      - run: go test -count=1 -run '^TestBusyRepository$' ./internal/server
      - run: ./tools/compat.sh
      - run: ./tools/build.sh dist && cat dist/SHA256SUMS

  # Ubuntu's own packages: git 2.43.0, the oldest that we support. Runs as root.
  oldest-git:
    runs-on: ubuntu-24.04
    container: ubuntu:24.04
    timeout-minutes: 30
    steps:
      - run: apt-get update && apt-get install -y --no-install-recommends ca-certificates git git-lfs postgresql
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          persist-credentials: false
      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7.1.0
        with:
          go-version-file: go.mod
      - run: go install github.com/minio/minio@RELEASE.2025-10-15T17-29-55Z
      - run: CGO_ENABLED=0 go test -count=1 ./...

  # Every night and for every release: the public repositories, long fuzzing, the newest git.
  full:
    if: github.event_name == 'schedule' || github.ref_type == 'tag'
    runs-on: ubuntu-24.04
    timeout-minutes: 300
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          persist-credentials: false
      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7.1.0
        with:
          go-version-file: go.mod
      - run: go install github.com/minio/minio@RELEASE.2025-10-15T17-29-55Z
      - uses: actions/cache@55cc8345863c7cc4c66a329aec7e433d2d1c52a9 # v6.1.0
        with:
          path: ~/repos
          key: repos-${{ hashFiles('tools/repos.txt') }}
      - run: ./tools/repos.sh ~/repos
      - run: ./tools/newest-git.sh ~/git && echo ~/git/bin >> "$GITHUB_PATH"
      - run: TAL_TEST_FULL=1 TAL_TEST_REPOS=~/repos go test -count=1 -timeout 180m ./...
      - run: ./tools/fuzz.sh 5m
```

- `-count=1` is needed. Go stores the results of tests, and does not see that the installed git changed.
- `tools/compat.sh` compares golden answers, `client` and `internal.proto` with the last tag. `buf` and `apidiff` run with `go run <path>@<version>`, so they stay out of `go.mod`.
- `tools/fuzz.sh` finds the targets by itself `[P]`:

```sh
for p in $(go list ./...); do
  for f in $(go test -list '^Fuzz' "$p" | grep '^Fuzz'); do
    go test -run '^$' -fuzz "^$f\$" -fuzztime "$1" "$p" || exit 1
  done
done
```

- `tools/newest-git.sh` builds the newest tag of git from source, 2.98.0 on 2026-12-27. The runner's image is behind it.
- Actions are named by commit id. Text from a pull request is never put into a shell line. The token can only read.
- The load test and the power test do not run here. A shared machine gives useless times. They run on a machine of the project before each release.
- After step 5 this repository uses its own server and required checks. This file stays, because the project is public on GitHub.

## When things fail

| Case | Outcome |
|---|---|
| No PostgreSQL or an old git on a developer's machine | The test fails and names the package to install |
| The test program is killed | Its PostgreSQL and its servers see the closed pipe and stop `[P]` |
| A point is never reached | The test fails and names it |
| `tal verify` reports a row fault in production | The server goes on. The operator keeps a copy of the data first (`tal backup`), then reports the rule and the object. Only `reached` can be repaired by a command. |
| `copy_refs` is `busy` 20 times | Reported as `busy`, exit code 0. A repository with a move in every 50 ms is checked at another hour. |
| A row rule runs too long on a large pool | It is a read. On PostgreSQL it holds back the cleaning of old rows meanwhile. The job has `statement_timeout = 10min`; a rule that hits it is reported as "not finished", never as good. |
| CI is down | No release. Nobody builds around it. |
| The signing key is lost or stolen | A new key by a commit of another holder. With only one holder there is no way back, so at least two people hold one. |

## Security

- The hook variable exists in the released program, but nothing sets it. A test builds `cmd/tal` and checks that the text `TAL_TEST_KILL` is not in the file.
- `/metrics` and the log of `verify_rows` name rules and ids, never contents. `no_erased_text` reports the object and the removal, never the text.
- Public repositories and fuzz inputs are hostile data. They go only to git and to our parsers, in a job without a secret.
- Damage tests and the load program refuse a server whose database is not empty.
- A pull request from outside runs our CI with a token that can only read. The release key is on no server.
- The forge numbers of the owner stay out of this public repository. The load file with the real numbers is kept with the operator.

## Left out

| What | Why | What brings it back |
|---|---|---|
| A simulator that controls time, network and disk | The database and git are separate programs; it could not control them | A fault that kills at points and random kills did not find |
| A formal model | The races are few and each has a fixed-order test | A new protocol between servers |
| macOS and Windows in CI | Servers run on Linux. A cross build catches what does not compile. | Step 6, the checkout client |
| Attestations of the CI service | They need that service to check. Two equal builds and a signature do not. | Users who must have them |
| Packages for distributions, a container image | One file is enough | An operator asks and maintains it |
| Repair by `tal verify` | A wrong row is a bug, and it must be seen | A real case |
| Benchmarks in every pull request | Times on shared machines jump | A machine of our own for it |

## Tests that prove it

1. **The set-up proves itself.** `go test ./...` passes as root and as another user, twice at the same time on one machine, without a network, and leaves no process and no directory in `/tmp`.
2. **Both databases.** A test that counts: `EachDB` ran both parts in every package that imports `db`.
3. **Every rule fires.** For each rule one damage; the rule of that name reports it. For the untouched data none reports.
4. **Beside a working server.** All row rules in a loop for one minute under the load of the crash test: no report.
5. **Every point.** As above, 20 kills each at night and 2 in a pull request.
6. **A repair removed on purpose.** In a copy of the source, take out one safety at a time: the `fsync` of the directory, the lock in `syncCopy`, the pool lock of the collector, the check of `request_key`, the inherited lock file. For each, name the test that fails. The first needs the power test. Done by hand before the freeze.
7. **The late git process**, with the wrapper in `PATH`.
8. **Load.** A server that is stopped for one second in the middle of a run shows it in the 99th percentile.
9. **Same bytes.** Two builds in two directories are equal. A changed `SHA256SUMS` fails the check.
10. **Upgrade.** The data of every old release passes all rules after the last upgrade.

## Checked and not checked

All on 2026-12-27, with Go 1.27.5, git 2.43.0, PostgreSQL 16.16, `modernc.org/sqlite` 1.64.0 and `pgx` 5.14.0, as root on Ubuntu 24.04 with 4 cores. Other work ran on the machine, so times are rough.

**Ran.** A probe of about 1,700 lines of Go: one repository on the schema of all parts, a real git copy, `land`, branches, stock `git push` over HTTP through both hooks, `syncCopy`, repair, the points, the rules, the ledger. The rules with their damages, exactly as printed above, ran again on `schema.sql` with its 52 tables, filled with at least one row in each table.

| What | Result |
|---|---|
| PostgreSQL from the test, as root | First database after 0.8 s, each further one about 0.05 s. After `kill -9` of the test: no process, no directory |
| Kill at 12 points, twice each, both databases | Three complete runs: 144 kills, 9,914 moves. Every answered land and push was there, no key landed twice, all rules silent |
| Earlier runs failed | The probe lacked the rule "no name inside a name", so its rows had `feat` and `feat/x` and git refused. The list lacked a rule for it, too: `ref_inside_ref` was added |
| All rules in a loop beside the working server | First run 863 passes on SQLite and 1,061 on PostgreSQL; a later one 611 and 935. No report |
| One damage for each of the 38 rules, both databases | Each found; before the damage no rule reported. `content_bytes` and `copy_refs` too |
| Git process held back for one second, server killed | Without the inherited lock a deleted branch came back in the copy, on both databases. With it, no |
| The rules after each batch of a purge, one row in each batch, both databases | None reported |
| The rules about history on `prometheus` | 1.6 s SQLite, 0.7 s PostgreSQL. They found the wrong `base_depth` of an older probe |
| The same on `git/git` | 5.6 s SQLite, the slowest is `reached` with 1.5 s. Not tried on PostgreSQL |
| Open and closed load | 99th percentile 847 ms against 4 ms for the same stop |
| Two builds in two directories, linux/amd64 and linux/arm64 | Equal. The same source did not build for darwin/arm64, because of `syncfs` |
| Signature with `ssh-keygen` 9.6p1 | Accepted; refused after a change |
| `actionlint` 1.7.12 on the workflow, the loop of `fuzz.sh`, `-race` with both databases, the `awk`, `jq` and local `git` commands | Work |

**Read:** [GitHub, clones](https://docs.github.com/en/rest/metrics/traffic) (14 days), [jobs of a run](https://docs.github.com/en/rest/actions/workflow-jobs), [audit log](https://docs.github.com/en/enterprise-cloud@latest/admin/monitoring-activity-in-your-enterprise/reviewing-audit-logs-for-your-enterprise/using-the-audit-log-api-for-your-enterprise) (`include=git`, 7 days), [artifact attestations](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations); [GitLab, project statistics](https://docs.gitlab.com/api/project_statistics/); [the software of the runner image](https://github.com/actions/runner-images/blob/main/images/ubuntu/Ubuntu2404-Readme.md) of 2026-11-29 (git 2.56.1, PostgreSQL 16.16); [the go command](https://pkg.go.dev/cmd/go). Commit ids of the actions come from `git ls-remote`.

**Not checked:**

- The commands against GitHub and GitLab. The addresses in the GitLab line for pipelines and merge requests, `retract` and `apidiff` are from memory.
- The workflow on GitHub, the container job, and the build of the newest git.
- The power test. `tools/` holds only `clientgen` so far. The scripts `build.sh`, `compat.sh`, `fuzz.sh`, `repos.sh` and `newest-git.sh`, the program `tools/load`, the file `tools/repos.txt` and the workflow `.github/workflows/test.yml` do not exist.
- The load program. Only the way of measuring was tried.
- The rules for removal, erasure and homes on the data of a real team: only their damages and made repositories were tried. The points of steps 3, 5 and 6 are now used in tests, but not 20 times each at night.
- The two races with the weekly repack. Only the damage without the maintenance lock was seen, in the probes of `merging.md`, `git-side.md` and `events.md`.
- The rules after `erased_known`, and the present text of `event_of_move`, beside a working server.
- `other_repo_sees_nothing` as code. `no_erased_text` and `no_retired` are in the code since 2026-12-29 (`removal.md`). `copy_refs` and `copy_objects` are there since the same day, tested on both databases on one machine, not beside heavy traffic. `erased_place` is in the code since 2026-12-31, tested on both databases.
- In the probe `advance` and `release` were replaced by a complete computation, a changeset had one parent, and all files were in one directory.
- All limits in the gates without `=` are proposals, and nothing of ours was measured against them.
- Each rule was tried with one damage only. A rule with several conditions can still have one that never fires.

Since 2026-12-31 the test of the shapes kills `tal db copy` at `dbcopy.table` and finds the target without a row.
