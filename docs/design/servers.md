# Running it: one server, then several

This part says how `tal serve` runs: on one machine, and on several machines over one database and one object store. It covers which server may write to a repository, how git copies are saved and restored, how requests find the right server, how servers talk to each other, how git's programs are limited, and how to upgrade and recover. The main decision: **PostgreSQL decides who may write, with a number called the epoch. No correct result depends on a clock.** One server with SQLite uses the same tables and the same code.

Nothing here is built. `[P]` marks what a probe showed; see the last section.

Words: the **home** of a repository is the one server that writes to it and keeps its main git copy. A **read copy** is a further git copy on another server. A **run** is one started `git upload-pack` or `git receive-pack`.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| The lease belongs to the server, one row in `servers`. A home names a server and has an epoch. | One small write every 5 seconds for each server, whatever the number of repositories. | A lease for each repository: 100,000 repositories would mean 20,000 writes a second. |
| Every write locks the repository row **and** the home row, and compares the epoch. | A server that lost its role can change nothing late `[P]`. | Trusting the lease time. A paused process believes that its lease is still good. |
| No program chooses homes. The server that gets a request for a repository without a live home takes it. | The load balancer already spreads requests. | A placement service, or consistent hashing. |
| Each epoch has its own directory for the git copy. | A late git process of an old epoch finds no directory `[P]`. | Finding and stopping every old process first. |
| A snapshot is a list of pack files. Each file is stored once, under its hash. | Only new packs are sent. A restore is a download and needs almost no processor `[P]`. | A git bundle: its restore cost 41 seconds of processor time against about 1 `[P]`. A tar file: all bytes again each time. |
| Client for object storage: `github.com/minio/minio-go/v7`. | It handles keys that expire on cloud machines. It adds 1.6 MB to a small program `[P]`. | The AWS SDK, which has many modules. Our own signing: the signature is about 60 lines, but the changing credentials are not. |
| Nothing depends on conditional writes in the object store. | Not every store has them, and the client loses the condition on multipart uploads `[P]`. | Locks or leases in the object store. PostgreSQL has them. |
| Servers know each other by the hash of a certificate that each makes at start. | No certificate authority, no files, nothing expires. The database is trusted in any case. | A private certificate authority. |
| Many equal CI checkouts: a **pack cache** on the server first. Read copies second. `bundle-uri` third. | The cache works with every git client without a setting. | `bundle-uri` alone: a client uses it only when told to, and a shallow clone gets slower `[P]`. |
| Read copies are designed here. The same mechanism moves a home. | Both need a second, current copy on another server. | One mechanism for each. |
| Git 2.43 or newer on the server. | It is the oldest version that all probes ran on. | 2.29, see Conflicts. |

## Three shapes

| | Database | Contents | Servers | For |
|---|---|---|---|---|
| **A** | SQLite | local disk | 1 | A person, a team, tests |
| **B** | PostgreSQL | local disk | 1 | More writers; backup to a point in time |
| **C** | PostgreSQL | object storage | 1 or more | A server may fail; more load than one machine |

Database and contents are two independent settings. More than one server needs PostgreSQL and object storage, and `tal serve` checks this: with SQLite or local contents it refuses an `internal_addr`. In every shape it holds a lock on `data_dir`, so two processes never share one directory.

### Configuration

One JSON file, `tal serve --config /etc/talea/tal.json`, read with `encoding/json` and `DisallowUnknownFields`. A change needs a restart. `access.md` and `events.md` name their own fields.

```json
{
  "data_dir": "/var/lib/talea",
  "public_url": "https://tal.example",
  "http_addr": "127.0.0.1:8080",
  "tls": {"cert": "", "key": ""},
  "ssh_addr": ":22",
  "ssh_host_key": "/etc/talea/ssh_host_ed25519_key",
  "trusted_proxies": ["127.0.0.1/32"],
  "database": "sqlite",
  "contents": "disk",
  "internal_addr": ""
}
```

- `database` is `sqlite` or a `postgres://` URL. The password comes from `PGPASSFILE` or `PGPASSWORD`, never from this file. The URL must have `sslmode=verify-full`, unless the host is a unix socket or a loopback address. Without this check, someone on the network could answer in place of the database, and the certificates between servers rest on it.
- `contents` is `disk` or `{"endpoint": "https://s3.example", "region": "…", "bucket": "tal", "prefix": ""}`. Credentials come from the usual places: `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, a web identity file, or the metadata service of the machine.
- With `tls` empty, a proxy in front ends TLS. The server then accepts connections only from `trusted_proxies`, so a token never comes in clear from elsewhere. The caller's address comes from `X-Forwarded-For` only when the connection comes from `trusted_proxies`; the last address there that is not itself a trusted proxy counts.
- `internal_addr` is the `host:port` at which the other servers reach this one, for example `10.0.0.5:7443`. The gRPC service uses this port. Forwarded git traffic uses the next one.
- The files `ssh_host_key`, `signing_key` and `credential_key` must be the same on all servers.
- There is no setting for caches, leases, timers or git limits. They are fixed here or computed from the machine.

### Inside `data_dir`

```
server_name                     16 random bytes in hex, made at the first start
lock                            flock while tal serve runs
tal.db                          SQLite only
contents/<pool>/…               contents "disk" only; storage.md
git/<repo>/<epoch>/r.git        the git copy of the home; removal_no is a file beside r.git
git/<repo>/read/r.git           a read copy
git/base/<snapshot_id>/r.git    frozen bases of forks
cache/contents/<pool>/…         read cache, object storage only
cache/packs/…                   pack cache, emptied at start
hooks/                          links to the tal program
run/hook.sock                   mode 0600
tmp/                            uploads and downloads in progress, emptied at start
```

In shape C the whole directory can be lost. The database and the bucket hold everything.

### From one shape to the next

**A to B.** Create the database with `ENCODING 'UTF8' LOCALE_PROVIDER 'libc' LOCALE 'C'` (`events.md` needs that order). Then:

1. Stop `tal serve`.
2. `tal db copy --to postgres://…` creates the schema and copies every table, in the order of the foreign keys, in one transaction with `COPY`. It refuses a target that has any row, and compares the number of rows at the end.
3. Change `database` and start. The git copies stay: they are on the same disk, and `event_shown` came along.

**B to C.**

1. While the server runs: `tal contents copy --to contents.json`. It reads the rows of `contents`, and puts each file that the bucket lacks. Files never change, so a copy made while running is good. It also copies `removals/`.
2. Stop the server. Run the same command again. It sends only what is new.
3. Change `contents` and start. Then start more servers, each with its own `internal_addr`.
4. Run `tal verify`. When it passes, delete the local `contents/`.

Both commands also work in the other direction, so each step can be undone. A change of the bucket is the same command. The stop lasts as long as step 2 of each list; its length on real data is not measured.

## Object storage

```go
// Objects stores immutable files. A name is never used for other bytes.
type Objects interface {
	// Put stores the file under name. sum is the SHA-256 of the stored bytes.
	Put(ctx context.Context, name string, f *os.File, size int64, sum [32]byte) error
	// Get returns n bytes from off; n < 0 means up to the end. A missing name is ErrNotExist.
	Get(ctx context.Context, name string, off, n int64) (io.ReadCloser, error)
	// Delete removes the file. all also removes old versions that the bucket keeps.
	Delete(ctx context.Context, name string, all bool) error
	List(ctx context.Context, prefix string, each func(name string, size int64, modified time.Time) error) error
}
```

There are two implementations: a directory (write to `tmp/`, fsync, rename, fsync the directory) and a bucket. Names, after the configured prefix:

| Name | Holds |
|---|---|
| `contents/<pool_id>/<file_name>` | A file of `contents.file_name` |
| `git/<repo_id>/<removal_no>/<sha256>` | A file of a snapshot, a base or a bundle |
| `removals/<case_id>.json` | The record of a removal, for a restore (`removal.md`) |

**Put to a bucket.** The bytes are on local disk first, because the size and the hash must be known before the row is written.

1. Up to 5 GiB: one `PUT`, with `DisableMultipart: true`, `If-None-Match: *`, and our hash in `x-amz-checksum-sha256`. The store compares the hash and refuses damaged bytes `[P]`. The client needs `TrailingHeaders: true` for this.
2. Above 5 GiB, which only a pack can be: multipart with parts of 64 MiB. The client checks each part.
3. Status 412: the name exists. For a `git/` name the bytes are the same, so this is success. For a `contents/` name it cannot happen, because `file_name` is random.
4. Status 409, 500, 503 or a lost connection: try again, at most 5 times in one minute, then `unavailable`.

A store that ignores `If-None-Match` is no danger: the same name always carries the same bytes. **No other part may use a conditional write as a lock.** In the probe 12 writers sent 12 different files of 80 MB under one name. With one `PUT` each, exactly one won. With multipart all 12 "won", because minio-go 7.4.1 drops the condition when it completes the upload `[P]`.

**Order.** Put the object, then write the row. A crash between the two leaves an object without a row, never a row without an object. If the row exists already, delete the object that was just put. Once a week the job `objects_sweep` lists `contents/` and `git/` and deletes names that no row has and that are older than 7 days. It never touches `removals/`.

**Read cache.** A `Get` of a content of at most 64 MiB goes through `cache/contents/`: download to `tmp/`, check the SHA-256, rename into the cache, serve. Two requests for one file share one download. The cache holds at most a tenth of the disk, and it drops the files that were unused for the longest time (a list in memory, filled from the directory at start). A file above 64 MiB is streamed while it is hashed. The server holds back the last 64 KiB until the hash is right, and otherwise breaks the connection. A range of such a file cannot be checked and is served from the store as it is.

A wrong hash gives `unavailable`, an error in the log with the name, and the metric `tal_object_bad_total`. The file is not cached.

The cache never answers alone. Every read first asks the database whether this repository shows these contents. So after a removal the cached file cannot be served, and each server deletes it when it sees the new `removal_no`, at most one minute later.

**Bucket settings** for the operator: private; versions on, and old versions deleted after 14 days (see Disaster recovery); unfinished multipart uploads deleted after 1 day.

## Homes

### Tables

```sql
CREATE TABLE servers (                   -- one row for each running process
  server_id   BYTEA  NOT NULL PRIMARY KEY CHECK (length(server_id) = 16), -- random at each start
  name        TEXT   NOT NULL,           -- belongs to the data directory; the same after a restart
  addr        TEXT   NOT NULL,           -- host:port of the internal gRPC listener; '' with SQLite
  cert_sha256 BYTEA  NOT NULL CHECK (length(cert_sha256) = 32),
  release     BIGINT NOT NULL,           -- number of the release, 1, 2, 3, ...
  draining    BIGINT NOT NULL,           -- 1: takes no home and gives its homes away
  disk_free   BIGINT NOT NULL,           -- bytes, for the choice of a home
  started_at  BIGINT NOT NULL,
  lease_until BIGINT NOT NULL            -- by the clock of the database
) /*sqlite STRICT */;
CREATE INDEX servers_by_name ON servers (name);

CREATE TABLE homes (
  repo_id     BYTEA  NOT NULL PRIMARY KEY REFERENCES repos (repo_id) ON DELETE CASCADE,
  server_id   BYTEA,                     -- NULL: nobody; no foreign key, the server may be gone
  epoch       BIGINT NOT NULL,           -- goes up by 1 with every change of server_id
  moving_to   BYTEA,                     -- a planned move: the server that prepares a copy
  read_copies BIGINT NOT NULL            -- how many further servers shall hold a copy; usually 0
) /*sqlite STRICT */;
CREATE INDEX homes_by_server ON homes (server_id);

CREATE TABLE copies (                    -- git copies outside the home: read copies and planned moves
  repo_id    BYTEA  NOT NULL REFERENCES repos (repo_id) ON DELETE CASCADE,
  server_id  BYTEA  NOT NULL,
  ready      BIGINT NOT NULL,            -- 1: can serve reads
  created_at BIGINT NOT NULL,
  PRIMARY KEY (repo_id, server_id)
) /*sqlite STRICT */;

CREATE TABLE snapshots (                 -- sets of immutable files of a git directory
  snapshot_id BYTEA  NOT NULL PRIMARY KEY CHECK (length(snapshot_id) = 16),
  repo_id     BYTEA  NOT NULL,           -- for a base: the repository whose home built it
  pool_id     BYTEA  NOT NULL,
  kind        TEXT   NOT NULL,           -- 'copy', 'base', 'bundle'
  epoch       BIGINT NOT NULL,           -- of the home that wrote it
  event_no    BIGINT NOT NULL,           -- the copy held all events up to this one
  removal_no  BIGINT NOT NULL,           -- repos.removal_no when it was written
  files       TEXT   NOT NULL,           -- JSON, see "The file list"
  bytes       BIGINT NOT NULL,
  created_at  BIGINT NOT NULL
) /*sqlite STRICT */;
CREATE INDEX snapshots_by_repo ON snapshots (repo_id, kind, created_at);
```

The epoch and the snapshots exist from step 1, with one server. `copies` comes in step 6. On SQLite there is one row in `servers`, its lease is never read, and all times come from the process.

In the SQL below, `:now` is `(extract(epoch FROM clock_timestamp()) * 1000000)::bigint`. It is the clock of the database. It is not `now()`, which keeps the time at which the transaction began and is too old after a wait for a lock.

### The lease

- At start the server inserts its row, with a lease of 15 seconds.
- Every 5 seconds: `UPDATE servers SET lease_until = :now + 15000000, disk_free = :free WHERE server_id = :me`.
- The server notes its own monotonic time **before** it sends the update. When 12 seconds have passed since the last update that succeeded, it acts as if it had no lease: `/readyz` fails, git requests get 503, running pushes are stopped, no job starts.
- If the update finds no row, the process ends. Somebody ran `tal db restored`, or removed the server.
- When the update succeeds again, it goes on. A lease may be renewed after it ran out. The server then reads which homes still name it with the same epoch, and drops the others.

The last rule matters when the database is away for a minute. All leases run out, and nobody can take a home meanwhile. When the database is back, nobody should. So a server claims homes of others only after its own lease was good for 15 seconds without a break.

### Taking a home

A server claims a repository when a request needs its home and there is none, or when it looks for homes of dead servers. It does the second every 2 seconds, one repository at a time, those with the newest event first.

```sql
UPDATE homes SET server_id = :me, epoch = epoch + 1, moving_to = NULL
WHERE repo_id = :repo AND server_id IS DISTINCT FROM :me
  AND (server_id IS NULL OR NOT EXISTS (
        SELECT 1 FROM servers s
        WHERE s.server_id = homes.server_id AND s.name <> :my_name AND s.lease_until > :now))
RETURNING epoch;
```

One row: this server is the home with that epoch. No row: somebody else is. In a probe 20 servers tried at once, and the epoch rose by exactly 1 `[P]`.

`s.name <> :my_name` makes a restart fast. The new process holds the lock on `data_dir`, so the old process with this name is dead, and there is no need to wait for its lease.

If less than 10 % of the disk is free, the server does not take the home for itself. It runs the same statement with the id and the name of the live server that has the most free space, and forwards the request there. If no server has space, the answer is `unavailable`.

A due job for a repository without a live home counts as a request, so the job loop claims the home too. Rows of `servers` whose lease ended more than one day ago are deleted.

### Writing as the home

This is the beginning of every transaction that moves refs, shows events, or registers a snapshot. It is in `moveRefs` before all other checks.

```sql
SELECT r.mode, r.move_no, r.event_no, r.event_shown, r.removal_no, h.server_id, h.epoch
FROM repos r JOIN homes h ON h.repo_id = r.repo_id
WHERE r.repo_id = :repo FOR UPDATE;   -- on SQLite: BEGIN IMMEDIATE, and no FOR UPDATE
```

If `server_id` or `epoch` is not what this server has in memory, roll back, drop the home, and answer "not home". The calling server looks again and sends the call to the new home.

Before each git process that serves a read, the home runs the same query without the lock. The answer must name this server and this epoch, and `event_shown` must be equal to `event_no`. So a server that lost its role without noticing serves no old branch.

Both rows are locked in a write. So a claim waits for a write that has begun, and a write that begins later sees the new epoch. There is no third case.

**A paused home must not hold the lock.** A process that is stopped inside a transaction keeps its row locks. In the probe the takeover then waited as long as the pause lasted. With a limit on idle transactions it did not `[P]`. Every connection therefore sets:

```
idle_in_transaction_session_timeout = 10s     lock_timeout = 5s
statement_timeout = 60s (jobs: 10min)         tcp_keepalives_idle = 10s
```

A server never waits for anything but the database inside such a transaction: no git process, no object store.

### Clocks

| Clock | Used for | If it is wrong |
|---|---|---|
| Database | `lease_until` | A takeover comes early or late. An early one costs a restore. Nothing is lost, because the epoch decides. |
| Monotonic clock of a server | "12 seconds without a renewal" | A machine that was suspended does not notice the time. Its writes meet the epoch check. Its git reads ask the database first and find another home. |
| Wall clock of a server | Times in rows and commits | Wrong times are shown. `tal serve` refuses to start when it differs from the database by more than 60 seconds. |

### Old git processes

- A git copy is in a directory named by its epoch. When the same machine takes its own home again, it renames the directory to the new epoch. A late process still has the old path and fails with `cannot change to …` `[P]`.
- The server always gives `git update-ref` the old value. A late one on the right path then changes nothing that has moved.
- Every git process runs in its own process group. When a home is lost, its groups get SIGTERM, and SIGKILL after 5 seconds. The directory is deleted when no run uses it.
- When `tal serve` itself is killed, its git processes end when they next read or write, because the pipes are gone. Under systemd and in a container, all processes of the service end with the main one.

### Opening the git copy

After a claim, the server makes the copy ready. Requests that need it wait up to 2 seconds, then get `unavailable` (git: 429) with `Retry-After`. At most two restores run at once on a server; one that somebody waits for goes first.

1. Make `git/<repo>/<epoch>.tmp/r.git` with `git init --bare --object-format=sha1 --ref-format=files`; git 2.43 does not know the second option and gets none. For a repository with a base, fetch the base first if it is not here, and write `objects/info/alternates`.
2. Choose the source:
   - the directory `git/<repo>/<epoch - 1>/`, if its `removal_no` is right: nobody else was the home in between. This is a restart. Rename it, and go to step 6;
   - else the read copy on this server, if it has one with the right `removal_no`: rename it;
   - else the newest row in `snapshots` with `kind = 'copy'` and the present `removal_no`: download its files into `objects/pack/`, eight at once, and check every hash;
   - else nothing: everything is derived from the rows.
3. Read all rows of `refs`. For each tip whose git id is not in the copy, walk the parents in the rows until a commit that is in the copy. Derive the git objects of the commits found, oldest first, in packs of at most 10,000 commits, each written with `git index-pack --stdin --fix-thin`. The code is the one that `land` uses.
4. Set all refs with one `git update-ref --stdin`, and `HEAD` with `git symbolic-ref`.
5. Check that nothing is missing: `git rev-list --quiet --objects --all --stdin`, with `^<id>` on standard input for each of the `tips` of the snapshot and of its base. What a snapshot holds was checked before. On an error throw the directory away and start again without the snapshot.
6. Rename the directory to its final name. Run `syncCopy` of `events.md`, which sets what differs by now and shows the waiting events.

A pack is complete or absent, and a commit enters the copy only in a pack that also has all its new objects. That is why step 3 may stop at the first commit it finds. For the same reason no loose object ever enters a copy: `receive.unpackLimit` is 1 `[P]`.

### Moving a home on purpose

A release does not need it: a restart on the same disk takes seconds. A move is for a machine that goes away, or for load.

1. `repo_place` or `server_drain` sets `homes.moving_to` to the target, and inserts a row in `copies`.
2. The target builds a copy as a read copy does (below) and sets `ready = 1`. Until now the old home does all its work.
3. The old home lets no new push or land start; they wait. It waits up to 60 seconds for running pushes, then stops them. It ends its last `syncCopy`.
4. It gives the home away in one transaction:

```sql
UPDATE homes SET server_id = moving_to, epoch = epoch + 1, moving_to = NULL
WHERE repo_id = :repo AND server_id = :me AND epoch = :mine AND moving_to = :target;
DELETE FROM copies WHERE repo_id = :repo AND server_id = :target;
```

5. The old home sends the waiting calls to the target. The target sees its new role with the first call, or within a minute. It renames its directory `read` to the new epoch, runs steps 3 to 6 of "Opening", and serves. A git process that still reads in the directory is not disturbed by the rename `[P]`.
6. The old home deletes its copy when its last fetch has ended.

If the lease of the target ends before step 4, the old home clears `moving_to`, and `server_drain` chooses another target. If it dies after step 4, a takeover follows as always.

`server_drain` does this for all homes of a server, four at a time, and chooses each time the live server with the most free disk. The operator stops the machine when `server_list` shows no homes for it.

## Snapshots

### The file list

`snapshots.files` is JSON:

```json
{"files": [{"name": "pack-b6c7….pack", "sha256": "9f3c…", "size": 333469856}, …],
 "tips": ["b8df996a…", …],
 "base": "5e01…"}
```

`files` are all files of `objects/pack/` that belong to a complete pack: `.pack`, `.idx`, `.rev`, `.bitmap`, `.mtimes`, and `multi-pack-index`. `tips` are the distinct git ids of all refs at that time. `base` is present for a fork.

### Making one

The home does it, as the job `snapshot`.

1. Take the maintenance lock of the repository. Repack uses the same lock, so no pack disappears.
2. Under the mutex of `syncCopy`, note `event_shown`, `removal_no` and all refs. Release the mutex. Pushes may go on; a newer pack in the list does no harm.
3. List and hash the files. Hashes of files that an earlier row names are taken from there.
4. `Put` each file that no earlier row names.
5. In one transaction with the epoch check: refuse if `removal_no` changed; insert the row; delete all rows of this kind but the newest two.
6. List `git/<repo_id>/` and delete what no row names and what is older than one day. A slower snapshot of a lost home may still send files; one day is longer than any upload.

Names are never overwritten, because a name is a hash. If a file that a row names is missing after all, the restore uses an older snapshot or the rows. That costs time and no data.

**When.** After the first import. Then, when something has moved since the last one, and one hour has passed or 1,000 new changesets have come. After each full repack. Before a planned stop of a machine.

Snapshots run on a timer only when the contents are in object storage. With local disk a snapshot would lie on the disk that it protects against. There `tal backup` calls the same function with the backup directory as `Objects`, so that a restored server need not derive years of history.

**Measured `[P]`** with the public repository of git itself: 86,839 commits, 427,041 objects, 1,031 refs, one pack of 333 MB, 363 MB in all files. The machine had 4 cores and a load of about 50 from other work, so these are poor times:

| Step | Result |
|---|---|
| First snapshot | 5 files, 363 MB, 6.8 s |
| Again, nothing new | 0 bytes, 1.8 s, only hashing |
| After 30 pushes | 90 new files, under 0.1 MB in all |
| After a geometric repack | 16 MB: the index over all packs and its bitmap |
| Restore with all hashes checked | 3.5 s |
| Setting 1,031 refs | 0.4 s |
| Restore from a bundle instead | 41 s of processor time, and no bitmap |

### Time until a repository works again

| Part | Time | Source |
|---|---|---|
| Noticing that a server is dead | 10 to 16 s | 13 kills with the times above `[P]` |
| Download | size ÷ speed: 1 GB takes 8 s at 1 Gbit/s | computed |
| Commits since the snapshot | about 100 to 240 a second, so up to 10 s for 1,000 | an older probe that copied objects and derived no trees; the real speed is not known |
| Refs and check | 1 to 5 s | `[P]` |
| **Repository of 1 GB with a snapshot** | **about 20 to 40 s** | sum |
| Without a snapshot, one million commits | 1.2 to 2.6 hours or more | the same older probe |

Reads through the tool API do not stop during this time.

### Snapshots and removal of a secret

`removal.md` describes the removal. For this part it means:

- While it runs, `repos.mode` is `removing`. No server starts a git run for the repository. Every server that sends from it asks for the mode every 2 seconds, and stops its git processes and long downloads. No repack and no snapshot runs.
- At the end the new git copy takes the place of the old one. The same transaction raises `repos.removal_no` and deletes the rows in `snapshots`. The number is in the row of every snapshot, in the names of the files, in the file `removal_no` beside every copy, and in memory.
- The files under the old numbers are deleted with `Delete(all = true)`, which also removes old versions. A snapshot that was on its way cannot register, because step 5 of "Making one" compares the number. One day later a job deletes the old prefix a second time, for files that such a snapshot sent late.
- A read copy or a restored directory with the old number is thrown away, never served.
- Every base of the pool that holds the secret is replaced in the same way.
- If the home is lost in the middle, the new home finds no usable snapshot and derives the copy from the rows. That takes the full rebuild time.

## Which server does what

A load balancer spreads HTTPS and SSH connections over all servers, without sticky sessions. It asks `/readyz`. Every server accepts every request.

| Request | Runs on |
|---|---|
| Reads through MCP and `/v1`, file downloads, uploads of contents, LFS objects | The server that got it |
| `changeset_create`, `changeset_combine` | The server that got it. They write only rows and contents. |
| Waiting calls (`events`, `check_list`) | The server that got it. It asks PostgreSQL every 500 ms (`events.md`). |
| `check_set`, rights, tokens, settings | The server that got it. They need the repository row, not the git copy. |
| `land`, `ref_set` | The home, forwarded over gRPC |
| `git push` | The home, forwarded as bytes |
| `git clone`, `git fetch` | The server itself if it has a current copy, else a read copy, else the home. Forwarded as bytes. |
| Jobs that touch a git copy: import, follow, mirror, snapshot, repack, base of a fork, rebuild after a removal, purge | The home. Its job loop takes them, nobody forwards them. |

The job loop takes a job of the last kind only where it is the home:

```sql
SELECT j.job_key FROM jobs j JOIN homes h ON h.repo_id = j.repo_id
WHERE j.run_after <= :now AND j.lease_until <= :now AND j.kind IN ('snapshot', 'repack', …)
  AND h.server_id = :me
ORDER BY j.run_after LIMIT 1 FOR UPDATE OF j SKIP LOCKED;   -- SQLite: without the last clause
```

**A forwarded request is never forwarded again.** If the second server is not the home, it says so. The first server reads `homes` again. So two servers with old knowledge cannot send a request in a circle.

`repo_create` inserts the row in `homes` in the same transaction as the repository, with `epoch = 1` and the server that runs the call as the home.

A home that nobody used for 30 days is released when less than 20 % of the disk is free: make a snapshot, set `server_id = NULL` with `epoch + 1`, delete the copy. The next push, land or clone takes it again.

## Between servers

### The gRPC service

The complete definition is [`internal.proto`](internal.proto), package `talea.internal.v1`. In the source tree it lies at `talea/internal/v1/internal.proto`, because `buf lint` wants the directory to match the package.

| Service | Method | Called by | Runs on | Step |
|---|---|---|---|---|
| `WriteService` | `CreateChangeset` | The server itself | Any server | 1 |
| | `Land` | The server itself; another server | The home | 2; from another server 6 |
| | `MoveRef` | The same | The home | 4; from another server 6 |
| `GitHookService` | `PreReceive`, `ProcReceive` | The hook programs, unix socket | Where git runs | 4 |
| | `PackObjects` | The same | Where git runs | with the pack cache |

There are two services because a listener offers what is registered on it. The TCP port registers only `WriteService`. The socket registers only `GitHookService`. A hook therefore cannot land for another person, and another server cannot answer for a push.

With one server, `WriteService` is a Go interface and a call is a method call. The tests run the same calls over a real connection too.

**Who asked.** `Caller` carries the ids of the account and of its token or key, the interface, and the request id. It carries no rights. The home loads the token, its chain and the grants again from the database, and calls the same `May` as for a direct request. So a token that was revoked a moment ago fails there too, and a mistake in the first server gives nobody more rights.

**Deadlines and retries**

| Call | Deadline | Tried again by the first server |
|---|---|---|
| `CreateChangeset` | 60 s | Never. It is a local call. The caller may repeat it: the id is a hash. |
| `Land` | 30 s | Up to 3 times within 10 s, after reading `homes` again |
| `MoveRef` | 15 s | The same |
| `PreReceive` | 10 min | Never. The push fails and the person pushes again. |
| `ProcReceive` | 60 s | Never |
| `PackObjects` | that of the run | Never. The hook runs git itself. |

- A refusal such as `conflict` is a normal answer and is never repeated.
- "Not home" is the gRPC code `FAILED_PRECONDITION`. A connection fault is `UNAVAILABLE`. Only these two are tried again. After the last try the caller gets `unavailable` with `retry: true`.
- **A lost answer.** The connection can break after the commit. The second try must not do the work twice, and must not answer `conflict` because of the first one. So when the caller gave no `request_key`, the first server makes a random one before the first try. The home finds it in `ref_moves` and returns the first result.
- The deadline travels with the call. The home gives the rest of it to every SQL statement.
- A message has at most 16 MiB. A land of the largest stack stays far below. The server keeps at most 1,000 streams for each connection.

### Certificates

Each server makes one key pair at each start: ECDSA P-256, self-signed, valid for 10 years. The private key stays in memory. The SHA-256 of the certificate goes into `servers.cert_sha256`.

- **Outgoing:** the server presents its certificate. It accepts exactly the certificate whose hash is in the row of the server that it calls.
- **Incoming:** a client certificate is demanded. Its hash must be in a row of `servers` whose lease did not end more than 5 minutes ago. Answers are kept for 5 seconds.
- TLS 1.3 only.

In Go this is `tls.Config` with `ClientAuth: tls.RequireAnyClientCert` on one side, `InsecureSkipVerify: true` on the other, and `VerifyConnection` on both. The name of that field sounds like no check at all. It turns off the check against public authorities, and our function replaces it. A test must prove that a wrong certificate fails, because without `VerifyConnection` everything would seem to work. In the probe an unknown client, a wrong hash and a removed server were refused `[P]`.

Whoever can write to `servers` can join. That person can already change every branch in the same database, so this gives away nothing new.

### Git traffic

Git's bytes do not go through gRPC. One Go interface has a local and a remote implementation, and the HTTPS and the SSH side both use it:

```go
type GitRun struct {
	Caller    Caller
	Repo      ID
	Service   string    // "upload-pack" or "receive-pack"
	Advertise bool      // only the list of refs (info/refs)
	Stateless bool      // HTTPS: one request, one process
	Protocol  string    // "version=2" or ""
	In        io.Reader
	Out       io.Writer
}
type GitRunner interface {
	Run(ctx context.Context, r GitRun) (exit int, stderr []byte, err error)
}
```

The remote one sends `POST /git/<repo_id>/<service>` with HTTP/2 to the port after the gRPC port, with the same certificates. The caller is the header `Tal-Caller`, a `Caller` message in base64. The body is `In`, the answer is `Out`, and both flow at the same time, which SSH needs. The trailers `Tal-Exit` and `Tal-Stderr` (at most 4 KiB) end it. In a probe a conversation in both directions and 1 GiB passed through it `[P]`.

The server that runs git makes all checks: token, right, mode, wanted ids. The first server only finds out which repository is meant.

If the connection breaks before the first byte of `Out`, the first server looks for the home again and answers `unavailable` if there is none. After the first byte it can only cut the client off. The client starts again.

## A push, step by step

`git receive-pack` starts two hook programs. Both are links in `hooks/` to `tal` itself. The program looks at the name it was started with. No shell is needed `[P]`.

1. **Before git starts.** The home checks the token and the right to push, that the mode is `normal`, and that its copy is current. If not, it refuses at the list of refs, before the client has sent anything. It takes a slot (see "Limits"), makes a `run_id` of 32 random bytes, and remembers for it: the caller, the repository, the epoch, the removal number, and the state `new`.
2. It starts `git receive-pack` with these settings, and with `TAL_RUN` and `TAL_SOCK` in the environment:

```
-c core.hooksPath=<data_dir>/hooks        -c receive.procReceiveRefs=refs
-c receive.fsckObjects=true               -c receive.unpackLimit=1
-c receive.maxInputSize=2147483648        -c receive.advertiseAtomic=false
-c receive.autogc=false
```

3. Git writes the pack into a quarantine directory, `objects/tmp_objdir-incoming-XXXXXX`, and starts `pre-receive`.
4. The hook reads the lines `<old> <new> <ref>` from its input, takes the last part of `GIT_QUARANTINE_PATH`, and calls `PreReceive`.
5. The server checks the `run_id` and that the state is `new`. The name must match `^tmp_objdir-incoming-[A-Za-z0-9]{6}$` and be a directory in the copy of this run. It reads the new objects with `git cat-file --batch`, with `GIT_OBJECT_DIRECTORY` set to the quarantine and `GIT_ALTERNATE_OBJECT_DIRECTORIES` to the copy. It converts them to changesets, checks rights, path rules, authors and sizes, and stores contents and rows. This is the "conversion and admission" of `git-compat.md`.
6. **Accepted:** the state becomes `accepted`, and the list of commands is kept. **Refused:** the hook prints the messages and exits with 1. Git deletes the quarantine. No object stays `[P]`.
7. Git moves the objects into the copy and starts `proc-receive`. The hook speaks git's packet format with git (`version=1`, then the commands), and calls `ProcReceive`.
8. The server refuses unless the state is `accepted` and the commands are the same as in step 6. It sets the state to `done`. For each command it calls `moveRefs` and then `syncCopy`, which updates the ref in the copy.
9. The hook tells git `ok <ref>` or `ng <ref> <reason>` for each command. Git tells the client. Git itself changes no ref, because `receive.procReceiveRefs=refs` covers all of them.

**The rule in step 8 is a security check, not order for its own sake.** In a probe with a wrong path to the hooks, git skipped `pre-receive` without a word and took the objects. `proc-receive` was demanded, and its absence refused the push `[P]`. So a missing first hook is dangerous, and a missing second one is not. The check of the state closes the hole. The path must be absolute, because git changes its directory first.

A push that only deletes has no quarantine `[P]`. The field is then empty, and step 5 reads no objects.

The hook connects to `run/hook.sock`. If the server does not answer, the hook exits with 1 and the push fails. A push of one ref that lost the race at step 8 leaves its objects in the copy until the next prune, and no ref reaches them.

## Many reads of one repository

CI is the case that matters: many jobs fetch the same commit at the same moment, most with `--depth 1`. The measures below come in this order. Each is built when the one before is not enough. Bitmaps come first and cost nothing extra: the repack writes them.

### 1. Pack cache

Git has a setting for this, `uploadpack.packObjectsHook`: a program that runs in place of `git pack-objects`. Ours is again a link to `tal`. It sends its arguments and its input to `PackObjects`.

1. If the arguments contain neither `--shallow` nor `--filter=…` `[P]`, answer `run_yourself`. The hook then replaces itself with `git pack-objects`.
2. The key is the SHA-256 of the repository id, the removal number, the arguments, and the input. The input names every wanted id and every id that the client has. So two requests share an entry only when they are equal.
3. If the key is new, start `git pack-objects` **as a child of the server**, write its output to `cache/packs/<key>`, and give the bytes to all who wait, as they come.
4. If the key is known, read the file from the start, and follow it while it grows.
5. An entry lives for 5 minutes after it is complete. If git fails, everybody gets the error and the entry goes. The cache takes at most a tenth of the disk. When there is no room, the answer is `run_yourself`. So a full disk makes fetches slower and does not stop them.

A pack may hold a tag that was deleted less than 5 minutes ago, because git adds tags by itself (`--include-tag`). That is accepted. A removal changes the key.

The arguments are compared with the list that git 2.43 and the newest git really send. An unknown one gives `run_yourself`, and is never run by the server.

**Measured `[P]`** with git's own repository, in processor time of server and git together:

| Requests | Without cache | With cache |
|---|---|---|
| 1 clone with `--depth 1` (13.8 MB) | 2.3 s | |
| 16 at once, same request | about 37 s (16 × 2.3) | 7.1 s, one pack made |
| 6 real `git clone --depth 1` | 17.0 s | 4.5 s |
| 4 full clones (333 MB) | 6.4 s | 16.9 s: **worse** |

The last line is the reason for step 1. For a full clone git sends the existing pack almost unchanged, so the cache adds only copying. The cache must live in the server and not in the hook: when the first client leaves, its processes are killed, and the others would lose their pack. In the probe the first client left early and the second got the whole pack `[P]`.

A cached checkout still costs about 0.3 s of processor time. A figure from `proposal.md` is 290 checkouts a second at one large company. At 14 MB each this would be 4 GB a second. No single server sends that. Then read copies are needed.

### 2. Read copies

`homes.read_copies` says how many further servers keep a copy. The operator sets it with `repo_place`.

**Getting one.** Every 10 seconds a server looks for repositories with fewer live copies than wanted. It locks the row in `homes`, counts again, and inserts its row in `copies` with `ready = 0`. It opens the copy from the newest snapshot (steps 1 and 2 of "Opening"), follows the home once, and sets `ready = 1`. A row of a server whose lease ended more than 5 minutes ago is deleted.

**Following the home.** A copy knows the event number up to which it is current, `applied`, and its removal number. `applied` is in memory only, so after a restart the first fetch follows the home.

1. The reader sends `POST /git/<repo_id>/follow` to the home, with the distinct ids of its own refs.
2. The home takes the mutex of `syncCopy`, notes `event_shown`, `removal_no` and all refs, and releases it.
3. It drops from the reader's list what it does not have. It runs `git pack-objects --revs --thin --stdout --delta-base-offset` with the new tips and, with `^` before each, the rest of the list.
4. It answers with the number, the refs, and the pack.
5. The reader runs `git index-pack --stdin --fix-thin`, then `git update-ref --stdin` for the refs that differ, and sets `applied`. It does not use `--strict`: an import may have old commits that this option refuses, and the home has checked them.

With 30 pushes on git's own repository, the pack had 6 KB. Making it took 0.16 s, and taking it in took 0.03 s `[P]`. The two HTTP parts are not probed.

**Serving a read.** For each fetch, both requests of an HTTPS fetch included:

1. Read `event_shown`, `removal_no` and `mode` from the database.
2. If the removal number differs, throw the copy away and forward to the home.
3. If `applied < event_shown`, follow the home now. Requests that wait share one run.
4. If that takes longer than 2 seconds, forward to the home.
5. If the mode is `removing` or `deleted`, refuse. Run `git upload-pack` with the same checks as on the home.

So a read copy never shows an older branch than the home, and a land followed by a fetch works on every server. A move costs each read copy one follow, at the next fetch and not before.

### 3. Bundles

With `bundle-uri` a client loads one file with most of the history first, and fetches only the rest from git. It fits full clones of large repositories. It does not fit CI: with `--depth 1` git loaded the whole bundle and then the shallow pack `[P]`.

- The job `bundle` runs after each full repack, for copies above 256 MB: `git bundle create` with the default branch only. It is a row in `snapshots` with `kind = 'bundle'`.
- `upload-pack` gets `-c uploadpack.advertiseBundleURIs=true -c bundle.version=1 -c bundle.mode=all -c bundle.main.uri=<public_url>/<owner>/<repo>.git/bundle/<snapshot_id>`. Any server answers this address, with ranges, after the same check of `read` as a clone.
- A client must set `transfer.bundleURI=true`. The default is off.
- `moveRefs` deletes the row when the default branch is moved with force. `repo_set` deletes it when the default branch changes, and a removal deletes it always. Otherwise the file would show commits that no branch reaches any more.

In the probe a full clone took 322 MB from the bundle and 17 MB from the server. When the client could not log in for the bundle, it printed a warning and cloned as usual `[P]`.

## Git programs on the server

### Settings and environment

Every setting is on the command line. The file `config` in a copy holds only what `git init` writes. The environment is built from nothing:

```
PATH  LC_ALL=C  HOME=/nonexistent  GIT_CONFIG_NOSYSTEM=1  GIT_CONFIG_GLOBAL=/dev/null
GIT_PROTOCOL (only if it is version=0, 1 or 2)   TAL_RUN  TAL_SOCK (runs only)
```

All programs get `-c gc.auto=0 -c maintenance.auto=false -c pack.threads=1 -c pack.windowMemory=64m -c pack.deltaCacheSize=64m -c core.bigFileThreshold=16m -c core.fsync=pack,reference`. `upload-pack` also gets `uploadpack.allowFilter=true` and `uploadpack.allowAnySHA1InWant=true`. The second is safe only because the server checks every wanted id before git sees it. A repack may use half of the processors as threads.

### Limits

| Limit | Value | Over it |
|---|---|---|
| Runs of `upload-pack` that make a pack | 2 for each processor | Wait 10 s, then `unavailable` with `Retry-After`; over SSH a line of text |
| Runs of `receive-pack` | 1 for each processor | The same |
| Runs for one repository | Half of the slots | The same. One repository cannot stop all others. |
| Runs for one account | `git_at_once` in `access.md` | `rate_limited` |
| Repack, snapshot, restore | 2 at once, `nice 10` | Wait in the job table |
| Pack in a push | 2 GiB | Git refuses. Larger histories come through `import`. |
| No byte from or to the client | 60 s | Cut |
| One run | 1 hour | Cut |

Reading the list of refs needs no slot; it has a limit of 100 at once. These numbers are guesses and need a load test.

Memory has one limit for the whole service, in the systemd unit or the container. Each git process raises its own `oom_score_adj` to 500, which needs no privilege. So when memory is short, the kernel ends a git process and not `tal serve`. A cgroup for each git process was refused: it needs rights that a container often lacks.

```ini
[Service]
User=talea
ExecStart=/usr/local/bin/tal serve --config /etc/talea/tal.json
AmbientCapabilities=CAP_NET_BIND_SERVICE
Restart=always
KillMode=mixed
TimeoutStopSec=90
MemoryMax=80%
OOMPolicy=continue
NoNewPrivileges=yes
ProtectSystem=strict
StateDirectory=talea
PrivateTmp=yes
```

`KillMode=mixed` sends SIGTERM only to `tal serve`, which stops its own children in order. What is left after that gets SIGKILL.

### Repack and prune

The home does this as the job `repack`, under the maintenance lock of the repository. A server with a read copy follows the same rules after each follow, without a row in `jobs`.

| When | What |
|---|---|
| More than 50 packs, looked at after each move | `git repack -d -l -q --geometric=2 --write-midx --write-bitmap-index` |
| Once a week, if a tenth of the bytes or more is new, or if cruft is older than a day | `git repack -d -l -q --cruft --cruft-expiration=1.day.ago --write-midx --write-bitmap-index`, then `git commit-graph write --reachable` |
| Before each of them | `git pack-refs --all`, under the mutex of `syncCopy` |

- `-l` is needed for forks. Without it the repack copies the whole base into the fork `[P]`. With a base, git writes no bitmap and says so `[P]`. Large forks therefore clone slower than their source.
- Unreachable objects go into a cruft pack and are deleted when they are one day old `[P]`. Neither command loosens objects.
- **No expiry while the copy is behind** (`event_shown < event_no`). The job tests it under the mutex and otherwise comes back in 10 minutes.
- **An object that only waits for its expiry must not be used again.** A land may want to skip an object that the copy has. If no ref reaches the object, the repack can delete it a moment later. So a writer treats a commit as present only when a ref of the copy reaches it. Otherwise it writes the objects again, in a new pack with a new time.

### Git versions

- `tal serve` runs `git version` at start and refuses anything older than 2.43. The version is in the log and in `tal_build_info`.
- The tests run with 2.43 and with the newest release. On 2026-12-27 that is 2.98.0.
- Git reads hostile data on this machine. A security release of git is therefore an urgent update of the server. The container image is rebuilt for it, without a new release of `tal`.

## Start, stop and health

**Start.** 1. Read the configuration, the keys and their modes. 2. Take `lock`. 3. Empty `tmp/` and `cache/packs/`. 4. Connect to the database; compare clocks and collation; run migrations. 5. Open the hook socket and the internal ports. 6. Insert the row in `servers`. 7. Take the homes that belong to this `server_name`, and put the new `server_id` into its rows in `copies`. If a directory in `git/` has a higher epoch than its row, the database went back in time: refuse to start and name `tal db restored`. 8. Open the public ports. 9. Start the job loop. Copies are opened when somebody needs them, first those whose events wait.

If a live row has the same name but another `addr`, the data directory was probably copied to a second machine. The server waits 20 seconds. If that row is still renewed, it refuses to start and says that `server_name` must be deleted on the copy.

**Stop** (SIGTERM). 1. `/readyz` gives 503 for 5 seconds, and all else goes on. 2. Close the public ports. Waiting calls return at once with what they have. 3. Wait up to 60 seconds for running requests and runs. 4. SIGTERM to the git process groups, SIGKILL after 5 seconds. 5. Give running jobs back. 6. Renew the lease a last time, and exit.

Step 6 is right: the next start takes the same homes within seconds, and nobody else should restore them. If the machine does not come back in 15 seconds, others take over. For a machine that goes away for good, use `server_drain` first.

| Address | Answers 200 when |
|---|---|
| `GET /healthz` | The process runs. It does not ask the database, so a database fault does not restart all servers. |
| `GET /readyz` | The lease is good, the database answered within 5 seconds, and more than 2 % of the disk is free |

Both are on the public port, and their body is `ok` or `no`. The reason is in the log.

## Upgrade with two releases at once

Each release has a number, 1, 2, 3 and so on. **Neighbours work together.** Going from 7 to 9 means running 8 in between.

1. Change one server at a time: stop, new program, start, wait for `/readyz`. It keeps its homes. Pushes to them fail or wait for some seconds.
2. The first server with the new release runs the migrations, under `pg_advisory_lock`. `schema_migrations.version` is the release times 100 plus a counter.
3. A server refuses to start if a live server is two or more releases away, or if the schema comes from a release more than one above its own.
4. To go back by one release, do the same with the old program. The schema stays.

**Rules for a migration**

- In release N: only new tables, new columns with a default, and new indexes with `CREATE INDEX CONCURRENTLY`. The old release does not know the column and must still be able to insert `[P]`.
- Delete or rename in release N + 2 at the earliest, when no program that uses the old form can run.
- Each statement gets `lock_timeout = '1s'` and is repeated, up to 100 times with pauses. `ALTER TABLE` needs a lock on the table for a moment. While it waits behind one long read, all other requests wait behind it. In the probe the first try gave up after 1.0 s, and the next took 13 ms with 2 million rows `[P]`.
- Large updates of rows run as a job in small batches, not in the migration.
- **A new form of data is read first and written later.** A server writes it only when `SELECT min(release) FROM servers WHERE lease_until > :now` is high enough. This is also how `format.md` raises a limit.
- `buf breaking` compares `internal.proto` with the last release in CI. In the probe it accepted a new field and refused a changed type `[P]`.

With SQLite there is one server: `tal backup`, stop, start. To go back, restore the backup.

## Disaster recovery

The database holds what cannot be made again. The contents come next. Git copies, caches and snapshots can all be rebuilt.

| Lost | Lost data | Back after |
|---|---|---|
| One server of several | Nothing that was acknowledged | 20 to 40 s for a repository of 1 GB; tool reads at once |
| The disk in shape A or B | All since the last `tal backup` (B with archived logs: the database up to seconds, contents since the last copy) | Time to restore, plus the git copies |
| The PostgreSQL primary, with a synchronous replica | Nothing | The time of the failover |
| The same, with an asynchronous replica | The last moves, usually less than a second of them | The failover, then `tal db restored` |
| A damaged or deleted object | Nothing if the bucket keeps versions | Restore the version by hand |
| The bucket | All contents | From a copy in another region, if there is one |

**Recommended for shape C:** PostgreSQL with one synchronous replica and archived logs for 14 days; a bucket with versions kept for 14 days. For the loss of a region, both have a copy elsewhere.

**Order.** A row must never point to a content that is missing. So the contents must be at least as new as the database, and no content may really disappear while a restore can still ask for it. With a bucket the kept versions do this: 14 days for both. Without a bucket, `tal backup` copies the database first, and the files that it names after that. Files never change, so later ones do no harm. Meanwhile the collector of the storage part is held back.

**After any restore, and after a failover that may have lost commits**, stop all servers and run `tal db restored`. It refuses while a server has a live lease. In one transaction:

```sql
UPDATE repos SET event_no = event_no + 1000000, event_shown = event_no + 1000000;
UPDATE homes SET server_id = NULL, epoch = epoch + 1000000, moving_to = NULL;
DELETE FROM copies;
DELETE FROM servers;
```

The first line is from `events.md`: no event number is given twice. The second does the same for epochs. Without it, a server could find a directory with the right epoch and the wrong content. The check at start (step 7) finds some cases in which the operator forgot this command, but not all. After it, no old directory fits. A server deletes directories in `git/` that no epoch names.

A restore also brings back what a removal deleted after the backup. At start the server compares the files in `removals/` with the database and runs those again that are missing (`removal.md`). `tal backup` must copy these files too, and a restore must never delete them. `signing_key` and `credential_key` are in no backup. Keep them apart.

Try the restore once a month: a second machine, the newest backup, `tal db restored`, `tal verify`, one clone.

## How large a machine

| | People and agents | Repositories | Machine | Basis |
|---|---|---|---|---|
| A | up to 50 | hundreds, together 50 GB | 2 processors, 4 GB, 200 GB SSD | Guess |
| B | up to 500 | thousands, together 500 GB | 8 processors, 32 GB, 2 TB NVMe | Guess |
| C | more | more | 3 servers of 8 processors, 32 GB, 1 TB; PostgreSQL with 8 processors, 32 GB | Guess |

What the probes let us compute:

| Work | Cost |
|---|---|
| Lease and search for homes | One update in 5 s and one query in 2 s for each server |
| Checks before each clone | One database query |
| `--depth 1` of a repository like git, not cached | 2.3 s of processor, 14 MB. One processor: 0.4 a second |
| The same, cached | 0.3 s of processor. One processor: about 3 a second. A network of 10 Gbit/s: 90 a second |
| Full clone, 333 MB, with bitmap | 1.9 s of processor. A network of 10 Gbit/s: about 4 a second |
| Full repack of such a repository | 19 s of processor, once a week. A geometric one: 4 s |
| Disk for one git copy | 1.1 times its pack; the double during a full repack |
| Snapshots | About 1.1 times each copy, more while old ones are kept |

The cost of a land, of the native rows, and of PostgreSQL under load is not in the table, because no code exists. Step 2 measures it. Three servers are advised in C, because after the loss of one the other two carry its load during a release.

## Operations

| Operation | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `server_list` | none | `servers[]`: `name`, `addr`, `release`, `live`, `draining`, `disk_free`, `homes`, `copies`, `started_at` | `server_admin` | | 6 | no |
| `server_drain` | `name`, `drain` (`true`, `false`) | the server | `server_admin` | `not_found`, `conflict` if it is the last live one | 6 | no |
| `repo_place` | `repo`, `home?` (a server name), `read_copies?` (0 to 5) | `home`, `moving_to`, `epoch`, `copies[]`, `snapshot_at` | `server_admin` | `not_found`, `conflict` if a move is running, `unavailable` if the target is not live | 6 | no |

`draining` is in the row of the process, so a restart ends it. `repo_place` with only `repo` changes nothing and shows the present state. No agent needs these often, so none is an MCP tool.

Three commands work on a stopped server, directly on its files and database, and are therefore not operations: `tal db copy`, `tal contents copy` (its first run may be beside a running server), and `tal db restored`. They need no token. Whoever can read the configuration can do all this anyway.

## When things fail

| Fault | Result |
|---|---|
| Home killed before the commit of a land | The rows are unchanged. The first server tries again; the new home does it. |
| Home killed after the commit, before the answer | The change is there. The second try finds the `request_key` and returns the first result. In the probe with 13 kills this happened once in 19,998 writes `[P]`. |
| Home paused, then wakes up | Its next write meets another epoch and is refused `[P]`. |
| Home paused inside a transaction | PostgreSQL ends the session after 10 seconds. The takeover waits for that at most. |
| Network cut between home and database | After 12 seconds the home stops serving. PostgreSQL drops the old connection after its keepalive or the idle limit. Another server takes over. |
| Network cut between two servers, database reachable for both | Both live. Writes that land on the wrong server fail with `unavailable`. The home does not change, because the leases are good. An alarm on forwarded errors shows it. |
| Database away | All writes and reads fail with `unavailable`. No home changes. When it is back, all go on. |
| Object store away | Reads of cached contents and git reads go on. Uploads, `changeset_create` with new contents, and pushes fail with `unavailable`. |
| Two servers claim one repository | One row changes. The other server gets no row and forwards `[P]`. |
| Target of a planned move dies | See "Moving a home on purpose". |
| Restore finds a damaged pack | The hash is wrong. The older snapshot is used, then the rows. |
| Disk full on a home | New pushes and uploads are refused below 2 %, because `/readyz` fails there. Below 10 % the server takes no more homes. |
| Server dies during `ProcReceive` | Git ends with an error and the client sees a broken connection `[P]`. Each ref has moved or has not. The next push tells. |
| Repack killed | Git leaves a temporary file. The job deletes `tmp_*` files older than a day and starts again. |

## Security

- **Every server is trusted with everything.** It has the database password, the bucket and the signing key. Who takes over one server has all repositories. Several servers are for load and failure, not for separation.
- **Three ways in, kept apart.** Public ports, internal ports and the socket have their own listeners. The internal ports belong in a private network, although they check certificates.
- **The hook socket** has mode 0600 in a directory with mode 0700. A process of the same account could connect. It still needs a `run_id` of 32 random bytes, which is valid for one run and one use of each step.
- **Hostile git data** reaches `index-pack`, `upload-pack` and `receive-pack`. They run without a shell, without the user's or system's configuration, with limits, and with `receive.fsckObjects`. They are not in a sandbox: they run as the account of the server. The left-out list says what would change that.
- **File names** from the network never become paths on disk. Directories are built from ids of the database. The quarantine name is matched against one pattern.
- **An address in the database is an address that servers call.** The certificate check stops a false server from getting traffic.
- **The bucket is private, and no client gets a signed link to it.** So a right that is taken away works at once.
- **Read copies and caches keep no secret alive.** Each use asks the database for the removal number first.
- **`X-Forwarded-For`** counts only from `trusted_proxies`. Otherwise anyone could avoid the limits for each address.

## Left out

| Left out | Why | Comes back when |
|---|---|---|
| Kubernetes operator, Raft, etcd, Consul | PostgreSQL already gives one order of writes | Never with this database |
| Automatic balancing of load between homes | `repo_place` exists, and nobody knows the load yet | One server is at its limit while others rest, twice in a month |
| Automatic number of read copies | The same | The operator changes it by hand every week |
| Several servers with a shared disk (NFS) | File locks and renames there differ between systems | |
| Signed links to the bucket | `large-files.md` refuses them | Traffic through `tal serve` is the largest cost |
| A sandbox for git (user namespaces, gVisor) | Needs rights that many hosts do not give | A public server that takes pushes from strangers |
| Two regions that both write | Needs another database | |
| Bundles made in steps for each day (`creationToken`) | One bundle and a normal fetch are enough | Bundle clones become common |
| Compression of forwarded git bytes | Packs are compressed | |
| Reload of the configuration without a restart | A restart takes seconds | |

## Tests that prove it

1. **Two homes.** Two processes, one repository, lease 1 s. For 60 s, stop them at random with SIGSTOP beyond the lease, and kill them. Every acknowledged move is in the rows once, `move_no` has no gap, and late writes are refused. (The probe is this test without git.)
2. The same with real git pushes. At the end `git fsck --full --strict` passes on the last home, and its refs equal the rows.
3. **Claim race.** 20 servers claim one repository at once. The epoch rises by 1.
4. **Database outage.** Stop PostgreSQL for one minute. No epoch changes.
5. **Restart.** Kill a server and start it on the same directory. Its homes serve within 5 seconds, and nothing is downloaded.
6. **Snapshot.** Import a public repository, push 100 times with snapshots between, delete the directory. The restored copy has the same refs, and `git fsck` passes. Damage one byte of a stored pack: the restore uses the older snapshot.
7. **Removal.** Start a snapshot, remove a secret while it uploads. The snapshot is not registered. After the second deletion the prefix is empty, old versions included.
8. **Planned move.** Push in a loop, move the home 20 times. No push is lost. None fails except with a message to try again.
9. **Lost answer.** A proxy between two servers cuts the connection after the commit of `Land` and of `MoveRef`. The caller sees one success, and there is one move.
10. **Certificates.** Unknown client, wrong hash, removed server, TLS 1.2: all refused.
11. **Hooks.** Delete the link `pre-receive`. A push must fail. Replay a used `run_id`: refused. A quarantine name with `..`: refused.
12. **Pack cache.** 16 equal shallow clones start one `pack-objects`. Kill the first client: the others finish. Fill the disk: clones still work. A caller without `read` gets nothing from a warm cache.
13. **Read copy.** Land, then fetch from each server at once: each shows the new commit. Do it 1,000 times.
14. **Two releases.** Run the whole test suite with one server of the last release and one of the new, over one database.
15. **Restore.** Backup, more pushes, restore, `tal db restored`, start on the old directories. No old copy is served, and no event number repeats.
16. **Shapes.** Fill A, move to B, then to C, then back. `tal verify` passes each time, and all ids are the same.
17. **Object store.** The same tests of `Objects` run against the directory and against an S3 server. A wrong checksum is refused.

## Needs from other parts

- **storage:** `repos.removal_no BIGINT NOT NULL DEFAULT 0`. `repo_create` and `repo_fork` insert the row in `homes`. `contents.file_name` is random and never used again. A bucket implementation behind the same interface. The collector stops while a backup runs. `schema_migrations.version` = release × 100 + counter.
- **storage, git writer:** objects of a land enter the copy as one pack, and a commit counts as present only when a ref reaches it.
- **events:** `syncCopy` offers its mutex to snapshots, repacks and followers. `request_key` in `ref_moves` also for `land`. A metric for forwarded calls that failed, `tal_forward_failures_total`, and `tal_object_bad_total`.
- **access:** `May` must work from the ids in `Caller` alone. The layers of a token are loaded again and are not carried.
- **merging:** `combine` for a draft must not need the git copy.
- **removal:** as `removal.md` says already: raise `removal_no` and delete the `snapshots` rows in one transaction, and delete the old prefix a second time one day later. The new copy goes into the directory of the present epoch by a rename, under the maintenance lock.
- **import:** runs as a job on the home. The first snapshot follows it.
- **ci:** `check_set` runs on any server and needs no epoch.

## Conflicts

1. `repositories.md` puts server name, epoch and expiry in the row of the repository. Here the expiry is in the row of the server. The guarantee is the same, because the epoch gives it. The cost is one update for each server and not for each repository.
2. `repositories.md` says that a server whose lease expired discards its copy before it becomes home again. Here it keeps the copy if nobody else was home in between, which the unchanged epoch, or the same data directory, proves. Otherwise a database outage of one minute would rebuild every copy.
3. `proposal.md` asks for git 2.29. Geometric repack with a bitmap over several packs, cruft packs and `core.fsync` came in later versions, up to 2.41 with fixes. All probes ran on 2.43. So the floor should be 2.43.
4. `interfaces.md` says one internal service. Here one file has two, for the two listeners. It also says that a forwarded write carries the rights that the first server verified. Here it carries ids, and the home reads the rights again. `access.md` wants the layers of the token carried; they can be loaded from the same token.
5. `merging.md` runs `changeset_combine` on the home, because "the others are writes and are forwarded there anyway". It only writes drafts, like `changeset_create`, so any server can run it, and the service needs no method for it. Only `land` is forwarded.
6. `repositories.md` lists read copies as not designed. They are designed here and need no change of the format.
7. `gaps.md` guesses that a backup must copy the contents before the database. Here `tal backup` copies the database first and then the files it names, while no file can be deleted. Then no named file can be missing. The other order can miss a file that was added in between.
8. `git-compat.md` lets a restored copy compare all refs. That is done once when the copy is opened. After it, `event_shown` is enough, as `events.md` says.

## Checked and not checked

All on 2026-12-27, on Linux with 4 processors that other work loaded heavily (load 20 to 55). Wall times are therefore poor. Processor times are more reliable. Go 1.27.5, git 2.43.0, PostgreSQL 16.16, pgx 5.14.1, grpc-go 1.86.0, protobuf-go 1.36.12, minio-go 7.4.1, versitygw 1.12.0 as the S3 server, buf 1.76.0, SQLite 3.55.0.

**Ran:**

- **Homes.** Two processes, one repository, no git. Lease 1 s, 60 s of random pauses and kills: 6,975 acknowledged moves, all present, no gap, 20 changes of home, 6 late writes refused by the epoch, 11 sessions ended by PostgreSQL. Without the idle limit nothing was lost either, but a takeover waited up to 3.0 s for a paused process. With the real times (15 s, 5 s, 2 s) and 13 kills in 280 s: 19,997 acknowledged, all present, gaps of 10.6 to 16.0 s.
- **Tables.** The DDL above with `schema.sql` on PostgreSQL and on SQLite. The claim with 20 clients at once. The check with `FOR UPDATE` over both tables.
- **Snapshots, bundle, restore**, to a local S3 server on the same disk. The figures are in the text. A real network was not used.
- **Object store.** Conditional `PUT` with 12 writers, with and without multipart. A wrong checksum. All against versitygw, not against Amazon.
- **Hooks** over the socket with gRPC: create, delete, tag, stale push, refusal, missing hooks, a server that dies in each hook. The server side stored no changesets.
- **Pack cache, `bundle-uri`.** The figures are in the text. Sixteen uncached clones at once timed out on the loaded machine, so "about 37 s" is one clone times 16.
- **Follow** with `pack-objects` and `index-pack`, without the HTTP part. The refs were equal, and `rev-list --objects` found nothing missing.
- **Repack** with a base, cruft and expiry, on small repositories, and geometric on git's own.
- **Git's settings and environment** as listed, with a repack. The arguments of `pack-objects` for a full, a shallow and a filtered clone. A directory renamed under a running `git cat-file`.
- **TLS** with pinned certificates, and HTTP/2 in both directions.
- **Schema change** on 2 million rows with a reader in the way.
- **`internal.proto`:** `buf lint` (STANDARD, and comments on services and methods), `buf build`, `buf format`; Go code generated from it compiles. `buf breaking` as told above.

**Read:** Amazon S3 on [conditional writes](https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes.html) and [uploads](https://docs.aws.amazon.com/AmazonS3/latest/userguide/upload-objects.html) (one `PUT` has at most 5 GB); PostgreSQL 16 on [client settings](https://www.postgresql.org/docs/16/runtime-config-client.html); git on [hooks](https://git-scm.com/docs/githooks), and its own files on `uploadpack`, `receive`, `core.fsync` and `bundle-uri` at version 2.43.0, and the release notes for the versions named under Conflicts; GitLab on its [pack-objects cache](https://docs.gitlab.com/administration/gitaly/configure_gitaly/#pack-objects-cache), whose lifetime of 5 minutes we took, and where a full cache disk makes all fetches fail.

**From documentation, not run:** Google's S3 interface has its own header for conditional writes. Reports say that Backblaze B2 has none. Both work here, because nothing depends on it.

**Not checked:** object storage in a cloud; a planned move, `tal db copy` and `tal contents copy`, which are text only; read copies over HTTP; real servers on several machines; a failover of PostgreSQL; the systemd unit, and `oom_score_adj` in real shortage (setting it as an ordinary account worked); `core.bigFileThreshold` and the memory settings; a whole land or push with real conversion, and so every number about them; the pack cache with git 2.98; the slot limits and the machine sizes, which are guesses.
