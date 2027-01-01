# Running it: one server, then several

This part says how `tal serve` runs: on one machine, and on several machines over one database and one object store. It covers which server may write to a repository, how git copies are saved and restored, how requests find the right server, how servers talk to each other, how git's programs are set up and limited, and how to install, upgrade and recover. `git-side.md` has the way of one git request: the handlers for HTTPS and SSH, the check of the ids in a fetch, and a push with its hooks. The main decision: **PostgreSQL decides who may write, with a number called the epoch. No correct result depends on a clock, except that of a removal: there the clocks of two servers may differ by at most 120 seconds.** One server with SQLite uses the same tables and the same code.

The last section says what is built. `[P]` marks what a probe showed; see the last section.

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
| Many equal CI checkouts: a **pack cache** on the server first. Read copies second. | The cache works with every git client without a setting. | `bundle-uri`: a client uses it only when told to, and a shallow clone gets slower `[P]`. |
| A home moves in the same way in which it is taken over after a crash. | One mechanism, and it is tested by every crash. Git waits for some seconds. | A move without a pause: a second protocol with its own failures. |
| Git 2.43 or newer on the server. | It is the oldest version that all probes ran on. | Older ones: geometric repack with one bitmap, cruft packs and `core.fsync` came step by step, up to 2.41. |

## Three shapes

| | Database | Contents | Servers | For |
|---|---|---|---|---|
| **A** | SQLite | local disk | 1 | A person, a team, tests |
| **B** | PostgreSQL | local disk | 1 | More writers; backup to a point in time |
| **C** | PostgreSQL | object storage | 1 or more | A server may fail; more load than one machine |

Database and contents are two independent settings. More than one server needs PostgreSQL and object storage, and `tal serve` checks this: with SQLite or local contents it refuses an `internal_addr`. In every shape it holds a lock on `data_dir`, so two processes never share one directory.

### Configuration

One JSON file, `tal serve --config /etc/talea/tal.json`, read with `encoding/json` and `DisallowUnknownFields`. This is the complete file, with the default values. Only `data_dir` and `public_url` must be given. No flag sets what this file sets. A change needs a restart.

```json
{
  "data_dir": "/var/lib/talea",
  "public_url": "https://tal.example",
  "http_addr": "127.0.0.1:8080",
  "tls": {"cert": "", "key": ""},
  "trusted_proxies": ["127.0.0.1/32"],
  "ssh_addr": "",
  "metrics_addr": "127.0.0.1:9464",
  "database": "sqlite",
  "contents": "disk",
  "internal_addr": "",
  "outgoing_hosts": [],
  "anonymous_read": false,
  "issuers": []
}
```

- `database` is `sqlite` or a `postgres://` URL. The password comes from `PGPASSFILE` or `PGPASSWORD`, never from this file. The URL must have `sslmode=verify-full`, unless the host is a unix socket or a loopback address. Without this check, someone on the network could answer in place of the database, and the certificates between servers rest on it.
- `contents` is `disk` or `{"endpoint": "https://s3.example", "region": "…", "bucket": "tal", "prefix": ""}`. Credentials come from the usual places: `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, a web identity file, or the metadata service of the machine. `endpoint` must be `https`, without a path, a query or a password. `http` is allowed only for a loopback address. `tal serve` refuses anything else.
- With `tls` empty, a proxy in front ends TLS. The server then accepts connections only from `trusted_proxies`, so a token never comes in clear from elsewhere. The caller's address comes from `X-Forwarded-For` only when the connection comes from `trusted_proxies`; the last address there that is not itself a trusted proxy counts.
- `outgoing_hosts` lists the internal `host:port` that an import, a follow, a mirror or its LFS part may reach, for example `["git.internal:8443"]`. Public hosts on port 443 need no entry (`import.md`).
- `ssh_addr` is for example `:22`. Empty means no git over SSH. `metrics_addr` is explained in `events.md`, `anonymous_read` and `issuers` in `access.md`.
- `internal_addr` is the `host:port` at which the other servers reach this one, for example `10.0.0.5:7443`. The gRPC service uses this port. Forwarded git traffic uses the next one. It must name one machine: no wildcard, multicast or broadcast address, and no name that ends in a number.
- There is no setting for caches, leases, timers or git limits. They are fixed here or computed from the machine. A server sets no cap on database connections, because calls nest. The tests use `max_connections=300` in PostgreSQL.

**Key files** have fixed names in `data_dir/keys/`, mode 0600: `signing_key` (`access.md`), `credential_key` (`events.md`) and `ssh_host_ed25519_key`. They must be the same on all servers. `tal admin init` makes those that are missing, but no new `signing_key` when the database already knows one (`access.md`). `tal serve` never makes a key: it stops and names the missing file. So a second server cannot invent its own.

### First start

1. Install git 2.43 or newer, and copy `tal` to `/usr/local/bin`.
2. Make the account `talea`, the directory `/var/lib/talea` (owner `talea`, mode 0700), and the configuration file, readable for `talea`. For shapes B and C also create the database, see "From one shape to the next". If `ssh_addr` is `:22`, the machine's own SSH server needs another port.
3. As `talea`: `tal admin init --config /etc/talea/tal.json --name <account>`. It creates the schema and the key files, and prints the first token (`access.md`). If `data_dir` belongs to another account than the one that runs it, it stops. Otherwise a run as root would leave files that the service cannot open.
4. Start the service with the unit under "Limits". `GET /readyz` answers `ok`.
5. With that token: `repo_create`, then `principal_create` and `grant_set` for others. The clone URL is `<public_url>/<owner>/<name>.git`.

A further server gets the same configuration with its own `internal_addr`, and a copy of `keys/`. It needs no `init`.

### Inside `data_dir`

```
server_name                     16 random bytes in hex, made at the first start
lock                            flock while tal serve runs, and while its last ref writer or repack runs
keys/                           the three key files
tal.db                          SQLite only
contents/<pool>/…               "contents": "disk" only; storage.md
git/<repo>/<epoch>/r.git        the git copy of the home; removal_no is a file beside r.git
git/<repo>/<epoch>/import.git   what an import or a follow has fetched; beside it the upload import.bundle
git/<repo>/read/r.git           a read copy
git/base/<snapshot_id>/r.git    frozen bases of forks
cache/contents/<pool>/…         read cache, object storage only
cache/packs/…                   pack cache, emptied at start
hooks/                          links to the tal program
run/hook.sock                   mode 0600
tmp/                            uploads and downloads in progress, emptied at start
```

In shape C the whole directory can be lost, if you have a copy of `keys/`. The database and the bucket hold everything else.

### From one shape to the next

**A to B.** Create the database with `ENCODING 'UTF8' LOCALE_PROVIDER 'libc' LOCALE 'C'` (`events.md` needs that order). Then:

1. Stop `tal serve`.
2. `tal db copy --to <database>` takes a value of the setting `database`. It creates the schema and copies every table but `schema_migrations`, in the order of the foreign keys, in one transaction, with `COPY` into PostgreSQL and row by row into SQLite. It refuses a target that has any row, and a source of another schema version. On a PostgreSQL source it also refuses while a server of another `server_name` than that of this `data_dir` has a lease; the lock of `data_dir` proves that the own one is dead. It compares the number of rows of each table.
3. Change `database` and start. The git copies stay: they are on the same disk, and `event_shown` came along.
4. When `tal verify` passes, delete `tal.db`, `tal.db-wal` and `tal.db-shm`: no removal reaches them. After a copy in the other direction, drop the old PostgreSQL database.

**B to C.**

1. While the server runs: `tal contents copy --to contents.json`. It reads the rows of `contents`, and puts each file that the bucket lacks. Files never change, so a copy made while running is good. It also copies `removals/`, and takes out of the bucket, with all versions, what no row names and the source does not have, so that a removal between two runs leaves nothing there. It does so only below the pools and repositories of this database, also a pool that only a removal still names.
2. Stop the server. Run the same command again. It sends only what is new.
3. Change `contents` and start. Then start more servers, each with its own `internal_addr`.
4. Run `tal verify`. When it passes, delete the local `contents/`.

Without a bucket, a server deletes `cache/contents/`, which a time with a bucket may have left, at its start and then once a minute.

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
| `git/<repo_id>/<removal_no>/<sha256>` | A file of a snapshot or a base |
| `removals/<removal_id>.json` | The record of a removal, for a restore (`removal.md`) |

**Put to a bucket.** The bytes are on local disk first, because the size and the hash must be known before the row is written.

1. Up to 5 GiB: one `PUT`, with `DisableMultipart: true`, `If-None-Match: *`, and our hash in `x-amz-checksum-sha256`. The store compares the hash and refuses damaged bytes `[P]`. The client needs `TrailingHeaders: true` for this.
2. Above 5 GiB, which only a pack can be: multipart with parts of 64 MiB. The client checks each part.
3. Status 412: the name exists. This is success. A `git/` name is the hash of its bytes. A `contents/` name is random, so a 412 there means that the answer to an earlier try was lost: the file is ours.
4. Status 409, 500, 503 or a lost connection: try again, at most 5 times in one minute, then `unavailable`.

A store that ignores `If-None-Match` is no danger: the same name always carries the same bytes. **No other part may use a conditional write as a lock.** In the probe 12 writers sent 12 different files of 80 MB under one name. With one `PUT` each, exactly one won. With multipart all 12 "won", because minio-go 7.4.1 drops the condition when it completes the upload `[P]`.

**Order.** Put the object, then write the row. A crash between the two leaves an object without a row, never a row without an object. If the row exists already, delete the object that was just put. Once a week the job `objects_sweep` lists `contents/` and `git/`. It deletes a name only if it is older than 7 days, no row has it, and no waiting `unlink` job names it. It reads `contents` first and `jobs` second. The file of a collected content is old and has no row, but its `unlink` job keeps it for 14 days, and a backup relies on that. The job runs with local disks too. It never touches `removals/`.

**Read cache.** A `Get` of a content of at most 64 MiB goes through `cache/contents/`: download to `tmp/`, check the SHA-256, rename into the cache, serve. Two requests for one file share one download. The cache holds at most a tenth of the disk, and it drops the files that were unused for the longest time (a list in memory, filled from the directory at start). A file above 64 MiB is streamed while it is hashed. The server holds back the last 64 KiB until the hash is right, and otherwise breaks the connection. A range of such a file cannot be checked and is served from the store as it is.

A downloaded file is synced before the rename. A cached file with another size, or with another hash at its first use after a start, is downloaded again. Those who wait for a download that fails get its error.

A wrong hash gives `unavailable`, an error in the log with the name, and the metric `tal_object_bad_total`. The file is not cached.

A request to the bucket of whose body nothing moves for a minute is cut, in both directions. A reader that is slow itself is not cut.

The cache never answers alone. Every read first asks the database whether this repository shows these contents. So after a removal the cached file cannot be served. At its start and then once a minute each server reads `repo_id`, `pool_id` and `removal_no` of the repositories where `removal_no > 0`. For a number that is new to it, it deletes the cached files of that pool and all cached trees. It does the same for a removal in state `done` that is new to it: a reader that asked before the switch can fill a cache until the purge has deleted the files.

**Bucket settings** for the operator: private; versions on, and old versions deleted after 14 days (see Disaster recovery); unfinished multipart uploads deleted after 1 day.

**A service without versions** answers 501 to a list of versions. Then the plain list says what is there, and a removal deletes the objects themselves. If a service keeps versions and answers 501 to their list, turn versions off: a removal would leave the old ones.

**Files of old backups.** With every service, and with a local disk, the collector deletes a file only 14 days after its row, so a backup of the last 14 days finds its files. With an older backup some can be missing; object versions add 14 more days. Without versions a copy of the bucket elsewhere can stand in for them, but no removal reaches that copy.

## Homes

### Tables

```sql
CREATE TABLE servers (                   -- one row for each running process
  server_id   BYTEA  NOT NULL PRIMARY KEY CHECK (length(server_id) = 16), -- random at each start
  name        TEXT   NOT NULL,           -- belongs to the data directory; the same after a restart
  addr        TEXT   NOT NULL,           -- host:port of the internal gRPC listener; '' without internal_addr, so always with SQLite
  cert_sha256 BYTEA  NOT NULL CHECK (length(cert_sha256) = 32),
  release     BIGINT NOT NULL,           -- number of the release, 1, 2, 3, ...
  disk_free   BIGINT NOT NULL,           -- bytes, for the choice of a home
  started_at  BIGINT NOT NULL,
  lease_until BIGINT NOT NULL            -- by the clock of the database
) /*sqlite STRICT */;
CREATE INDEX servers_by_name ON servers (name);

CREATE TABLE homes (
  repo_id     BYTEA  NOT NULL PRIMARY KEY REFERENCES repos (repo_id) ON DELETE CASCADE,
  server_id   BYTEA,                     -- NULL: nobody; no foreign key, the server may be gone
  epoch       BIGINT NOT NULL,           -- goes up by 1 with every change of server_id
  read_copies BIGINT NOT NULL            -- how many further servers shall hold a copy; usually 0
) /*sqlite STRICT */;
CREATE INDEX homes_by_server ON homes (server_id);

CREATE TABLE copies (                    -- read copies: git copies outside the home
  repo_id    BYTEA  NOT NULL REFERENCES repos (repo_id) ON DELETE CASCADE,
  server_id  BYTEA  NOT NULL,
  ready      BIGINT NOT NULL,            -- 1: can serve reads; -1: a removal took from it
  created_at BIGINT NOT NULL,
  PRIMARY KEY (repo_id, server_id)
) /*sqlite STRICT */;

CREATE TABLE snapshots (                 -- sets of immutable files of a git directory
  snapshot_id BYTEA  NOT NULL PRIMARY KEY CHECK (length(snapshot_id) = 16),
  repo_id     BYTEA  NOT NULL,           -- for a base: the repository whose home built it
  pool_id     BYTEA  NOT NULL,
  kind        TEXT   NOT NULL,           -- 'copy', 'base'
  epoch       BIGINT NOT NULL,           -- of the home that wrote it
  event_no    BIGINT NOT NULL,           -- the copy held all events up to this one
  removal_no  BIGINT NOT NULL,           -- repos.removal_no when it was written
  files       TEXT   NOT NULL,           -- JSON, see "The file list"
  bytes       BIGINT NOT NULL,
  created_at  BIGINT NOT NULL
) /*sqlite STRICT */;
CREATE INDEX snapshots_by_repo ON snapshots (repo_id, kind, created_at);
CREATE UNIQUE INDEX snapshots_base ON snapshots (pool_id) WHERE kind = 'base'; -- one for each pool
```

`servers` and `homes` have rows from step 1, with one server. `copies` comes in step 6. `snapshots` gets rows with the kind `base` with the first fork (step 5), and with the kind `copy` with object storage (step 6). On SQLite there is one server, which the lock of `data_dir` proves, and all times come from the process. The row of an earlier process stays until a start finds its lease more than a day old.

In the SQL below, `:now` is `(extract(epoch FROM clock_timestamp()) * 1000000)::bigint`. It is the clock of the database. It is not `now()`, which keeps the time at which the transaction began and is too old after a wait for a lock.

### The lease

- At start the server inserts its row, with a lease of 15 seconds.
- Every 5 seconds: `UPDATE servers SET lease_until = :now + 15000000, disk_free = :free WHERE server_id = :me`.
- The server notes its own monotonic time **before** it sends the update. When 12 seconds have passed since the last update that succeeded, it acts as if it had no lease: `/readyz` fails, git requests get 503, running pushes are stopped, the fetches from its read copies end, no job starts.
- If the update finds no row, the process ends. Somebody ran `tal db restored`, or removed the server.
- When the update succeeds again, it goes on. A lease may be renewed after it ran out. If the old lease had ended, the server then reads which homes still name it with the same epoch, and drops the others.

A server that keeps its homes also keeps their copies: the epoch has not changed, so nobody else wrote. The last rule matters when the database is away for a minute. All leases run out, and nobody can take a home meanwhile. When the database is back, nobody should. So a server claims homes of others only after its own lease was good for 15 seconds without a break. A renewal that failed is a break.

### Taking a home

A server claims a repository when a request needs its home and there is none, or when it looks for homes of dead servers. It does the second every 2 seconds, one repository at a time, those with the newest event first. SQLite has one server, which neither claims nor looks: it takes its homes at start.

```sql
SELECT 1 FROM homes WHERE repo_id = :repo FOR NO KEY UPDATE;   -- then read :now

UPDATE homes SET server_id = :me, epoch = epoch + 1
WHERE repo_id = :repo AND server_id IS DISTINCT FROM :me
  AND (server_id IS NULL OR NOT EXISTS (
        SELECT 1 FROM servers s
        WHERE s.server_id = homes.server_id AND s.name <> :my_name AND s.lease_until > :now))
  AND EXISTS (SELECT 1 FROM servers me WHERE me.server_id = :me AND me.lease_until > :now)
RETURNING epoch;
```

One row: this server is the home with that epoch. No row: somebody else is, or this server has no good lease. The last condition matters after a jump of the database clock, or when a machine was suspended. The first statement matters for a claim that waits for the row: else it would check the servers as they were before the wait, and miss one that has just started. In a probe 20 servers tried at once with the `UPDATE`, and the epoch rose by exactly 1 `[P]`.

At start every server takes the homes of an earlier server with its own name. A server that is the only one, without internal ports, also takes every home that names no server, for example after `tal restore`, or a server whose row is gone or older than one day. On SQLite it takes every home.

`s.name <> :my_name` makes a restart fast. The new process holds the lock on `data_dir`, so the old process with this name is dead, and there is no need to wait for its lease.

If less than 10 % of the disk is free, the server does not take the home for itself. It runs the same statement with the id and the name of the live server with the most free bytes, at least 10 % of the asking server's disk, and forwards the request there. If no server has space, the answer is `unavailable`.

A due job for a repository without a live home counts as a request, so the job loop claims the home too. A job that a dead server holds is not due; the search finds that repository. Rows of `servers` whose lease ended more than one day ago are deleted at a start, after the homes are taken.

### Writing as the home

This is the beginning of every transaction that moves refs. It is in `moveRefs` before all other checks. A transaction that shows events, registers a snapshot or moves the home does the same without the first statement.

```sql
SELECT 1 FROM pools WHERE pool_id = :pool FOR NO KEY UPDATE;
SELECT r.pool_id, r.mode, r.default_branch, r.move_no, r.event_no, r.event_shown, r.removal_no,
       h.server_id, h.epoch
FROM repos r JOIN homes h ON h.repo_id = r.repo_id
WHERE r.repo_id = :repo FOR NO KEY UPDATE;
```

On SQLite the transaction starts with `BEGIN IMMEDIATE`; the first statement and the clause `FOR NO KEY UPDATE` are left out. `:pool` was read before. If the second statement shows another pool, a split has just ended: run again. `storage.md` says why moves in one pool wait for each other.

`FOR UPDATE` would be wrong here. Each `changeset_create` holds a `KEY SHARE` lock on the repository row through its foreign keys, and `FOR UPDATE` waits for it. With 28 creators at once, 11 moves got the lock in 12 seconds. With `FOR NO KEY UPDATE` it was 2,219 `[P]`. Two moves, or a move and a claim, still exclude each other.

If `server_id` or `epoch` is not what this server has in memory, roll back, drop the home, and answer "not home". The calling server looks again and sends the call to the new home.

Before each git process that serves a read, the home runs the same query without the lock. The answer must name this server and this epoch. So a server that lost its role without noticing serves no old branch. Then it brings the copy up to date, as `events.md` says under "Is the copy current?": it takes `event_no` from the answer as N, calls `syncCopy(repo, N)` if `event_shown < N`, waits at most 2 seconds, and goes on when `event_shown >= N`. It also sets `HEAD` if `default_branch` has changed, before a git process and once a minute. `repo_set` at the home does that at once; a call at another server takes effect within a minute or at the next use. A copy that was not opened since the start of the server is set at its next use. The start of a push uses the same rule. Asking for `event_shown = event_no` would refuse about half of all pushes at 139 moves a second, because some move is always on its way `[P]`.

A write locks both rows, that of the repository first. The order for all files is `pools`, `repos`, `homes`, then the rest. On PostgreSQL a transaction that calls `LockPool` takes its shared advisory lock before all of them (`storage.md`). So a claim waits for a write that has begun, and a write that begins later sees the new epoch. There is no third case.

**A paused home must not hold the lock.** A process that is stopped inside a transaction keeps its row locks. In the probe the takeover then waited as long as the pause lasted. With a limit on idle transactions it did not `[P]`. Every connection therefore sets:

```
idle_in_transaction_session_timeout = 10s     lock_timeout = 5s
statement_timeout = 60s (jobs: 10min)         tcp_keepalives_idle = 10s
```

Three things set some of these to 0 for themselves: the connection that holds the snapshot of a backup (`storage.md`), a migration that builds an index or waits for its lock (see "Upgrade"), and the step `switch` of a removal (`removal.md`).

A server never waits for anything but the database inside such a transaction: no git process, no object store.

### Clocks

| Clock | Used for | If it is wrong |
|---|---|---|
| Database | `lease_until` | A takeover comes early or late. An early one costs a restore. Nothing is lost, because the epoch decides. |
| Monotonic clock of a server | "12 seconds without a renewal" | A machine that was suspended does not notice the time. Its writes meet the epoch check. Its git reads ask the database first and find another home. |
| Wall clock of a server | Times in rows and commits | Wrong times are shown. A removal can miss a late write if the clocks of two servers differ by more than 120 seconds. `tal serve` refuses to start when it differs from the database by more than 60 seconds; it checks only then. |

### Old git processes

A git process can live longer than the server that started it, or than the role of that server. Three rules keep it harmless.

- **The process of a lost home, server alive.** Every git process runs in its own process group. When a home is lost, its groups get SIGTERM, and SIGKILL after 5 seconds. Runs are clones, fetches, pushes, work on the copy and jobs of the home; archives, raw files and LFS downloads go on. The directory is deleted when no run uses it. After a start and once a minute, a server also deletes from `git/` the directories of repositories that are gone or not its own, and in its own ones the numbers of epochs other than this one and the one before.
- **The process of a killed server.** Under systemd and in a container it ends with the server. After a start by hand it may live on, and `git update-ref` has its whole input already, so a closed pipe does not stop it. In a probe it wrote after the next server had repaired the copy, and a deleted branch came back `[P]`. The old value did not help, because "does not exist" was true again. So every program that writes refs (`update-ref`, `symbolic-ref`, `pack-refs`), and `repack`, because it deletes packs, inherits the open file `lock` of `data_dir`, through `cmd.ExtraFiles`. The lock ends only when the last of them has ended, and the next server waits for it `[P]`.
- **A late one after a change of home.** The directory is named by the epoch. When the same machine takes its own home again, it renames the directory to the new epoch. Git gets the path with `--git-dir=<absolute path>`, so a process that still runs opens the old path and fails `[P]`. With `git -C` it would follow the rename `[P]`.

### Opening the git copy

After a claim, the server makes the copy ready. Requests that need it wait up to 2 seconds, then get `unavailable` with `Retry-After`; `git-side.md` has the form for git. At most two restores run at once on a server; the others wait for a free place. One that somebody waits for does not go first.

1. Make `git/<repo>/<epoch>.tmp/r.git` with `git init --bare --object-format=sha1 --ref-format=files`; git 2.43 does not know the second option and gets none. For a fork whose pool has a base, fetch the base first if it is not here, and write `objects/info/alternates`. If the pool has none yet, wait for the job `base`.
2. Choose the source:
   - the directory `git/<repo>/<epoch - 1>/`, if its `removal_no` is right: nobody else was the home in between. This is a restart. Rename it, and go to step 6;
   - else the read copy on this server, if it has one with the right `removal_no` that is free within 2 seconds: rename it;
   - else the newest row in `snapshots` with `kind = 'copy'` and the present `removal_no`: download its files into `objects/pack/`, eight at once, and check every hash;
   - else nothing: everything is derived from the rows.
3. Read all rows of `refs`. For each tip whose git id is not in the copy, walk the parents in the rows until a commit that is in the copy. Derive the git objects of the commits found, oldest first, in packs of at most 10,000 commits, each written with `git index-pack --stdin --fix-thin`. `land`, `ref_set` and the repair in `events.md` use the code of this step too.
4. Set all refs with one `git update-ref --stdin`, and `HEAD` with `git symbolic-ref`.
5. Check that nothing is missing: `git rev-list --quiet --objects --all --stdin`, with `^<id>` on standard input for each of the `tips` of the snapshot and of its base. What a snapshot holds was checked before. On an error throw the directory away and start again without the snapshot.
6. Rename the directory to its final name. Run `syncCopy` of `events.md`, which sets what differs by now and shows the waiting events.

Steps 3 to 5 are one function, which gets the path of a directory. A removal calls it for its new directory before that has its final name (`removal.md`).

A pack is complete or absent, and a commit enters the copy only in a pack that also has all its new objects. That is why step 3 may stop at the first commit it finds. For the same reason no loose object ever enters a copy: `receive.unpackLimit` is 1 `[P]`.

### The base of a pool

A fork borrows the objects of its source from a **base**: a bare git directory without refs that nobody changes. The home of the source makes it at the first fork, as the job `base`:

1. Under the maintenance lock, note the git ids of all branches and tags. They are the `tips`.
2. Pack all that they reach with `git pack-objects --revs` into `git/base/<snapshot_id>/r.git`.
3. With object storage, `Put` the files. Insert the row in `snapshots` with `kind = 'base'`.

A new copy that finds no file of the base on its disk, as after a restore, borrows nothing and is built complete.

A pool has at most one base. Later forks use it too, and store what is newer in their own copy. The base stays while any repository is in the pool, also after the source was deleted, and goes with the pool (`storage.md`). Only a removal replaces it, and deletes the old row. The source itself does not borrow: with a base git writes no bitmap `[P]`, and the source is the repository that most people clone. The price is the disk for one more copy in each pool with a fork.

A fork that leaves the pool (`split_pool` in `storage.md`) must not need the base any more. When the rows have moved, its home makes the copy complete. It first waits for the git runs that began earlier, because they may read what only the base has. Then, under the maintenance lock, it runs `git repack -a -d -q` without `-l`, and `git commit-graph write --reachable`. What no ref reaches goes at once: a cruft pack would keep a young commit without a parent that only the base has `[P]`. The server derives such a commit again when it is asked for. It deletes `objects/info/alternates` and the rows of this copy in `snapshots`, and makes a new snapshot. The row of the base stays, also if this repository built it: the other forks use it. This is the job `unborrow`. A server deletes its own `git/base/<snapshot_id>` only when the row is gone and no copy on it borrows from there. So it does not matter if the old pool is deleted while the job waits. If the home changes in that time too, the new home derives the copy from the rows.

### Moving a home on purpose

A release does not need it: a restart on the same disk takes seconds. A move is for load. `repo_place` with `home` writes the id of the target into the payload of the job `snapshot` and makes the job due. The home then does this:

1. It makes a snapshot (below). Lands and pushes go on. If nothing moved since the last snapshot, none is made.
2. In one transaction that begins as every write of the home does:

```sql
UPDATE homes SET server_id = :target, epoch = epoch + 1
WHERE repo_id = :repo AND EXISTS (
  SELECT 1 FROM servers me WHERE me.server_id = :target AND me.lease_until > :now
    AND NOT EXISTS (SELECT 1 FROM servers n WHERE n.name = me.name AND n.started_at > me.started_at));
```

3. If no row changed, the target is not live. A process whose name has a newer row is not live. On SQLite only the newest row is. The home stays, and `repo_place` shows it. Otherwise it treats the repository as lost: it stops the runs and deletes its copy.

The next request for the copy goes to the target. The target opens it as after a takeover. Moves that came after the snapshot are derived from the rows. Git waits for this time, and a running push must be sent again. Reads through the tool API do not stop.

To name the present home takes back an earlier wish that still waits.

**To take a machine away, stop it.** Its snapshots are at most one hour old, so the others open its repositories as after a crash. Who wants a shorter pause for a large repository calls `repo_place` for it first.

## Snapshots

### The file list

`snapshots.files` is JSON. Each list has one entry here:

```json
{"files": [{"name": "pack-b6c7….pack", "sha256": "9f3c…", "size": 333469856}],
 "tips": ["b8df996a…"],
 "base": "5e01…"}
```

`files` are all files of `objects/pack/` that belong to a complete pack: `.pack`, `.idx`, `.rev`, `.bitmap`, `.mtimes`, and `multi-pack-index`. `tips` are the distinct git ids of all refs at that time. `base` is present for a fork: the `snapshot_id` of its base.

### Making one

The home does it, as the job `snapshot`.

1. Take the maintenance lock of the repository. Repack uses the same lock, so no pack disappears.
2. Under the mutex of `syncCopy`, note `event_shown`, `removal_no` and all refs. Release the mutex. Pushes may go on; a newer pack in the list does no harm.
3. List and hash the files. The hash of a `.pack` that an earlier row names is taken from there. The other files can change under their name and are hashed again.
4. `Put` each file, unless an earlier row names it and the bucket has it.
5. In one transaction with the epoch check: refuse if `removal_no` changed; insert the row; delete all rows of this repository with `kind = 'copy'` but the newest two.
6. List `git/<repo_id>/` and delete what no row names and what is older than one day. A slower snapshot of a lost home may still send files; one day is longer than any upload.

Names are never overwritten, because a name is a hash. If a file that a row names is missing after all, the restore uses an older snapshot or the rows. That costs time and no data.

**When.** After the first import. Then, when something has moved since the last one, and one hour has passed or 1,000 new changesets have come. After each full repack. When `repo_place` asks. The job starts when a copy is first opened and looks every five minutes. The first import ends with a full repack, which makes it due at once.

**Restore.** The newest snapshot is tried first, then the older one, then the rows. A snapshot of a fork is used only when the base that it names is there, because its packs lack what the base holds.

Snapshots of the kind `copy` exist only when the contents are in object storage. With local disks a snapshot would lie on the disk that it protects against, and the files of a base stay in `git/base/` alone. There a lost git copy is derived from the rows, also after a restore of a backup.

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

- While it runs, `repos.mode` is `removing`. No server starts a git run for the repository. Every server that sends from it asks for the mode every 2 seconds, and stops its git processes, long downloads and running mirror pushes. No repack, prune, snapshot or `base` job runs.
- At the end the new git copy takes the place of the old one. The same transaction raises `repos.removal_no` and deletes the rows in `snapshots`. The number is in the row of every snapshot, in the names of the files, in the file `removal_no` beside every copy, and in memory.
- The files of the repository that no row names are deleted with `Delete(all = true)`, which also removes old versions. Files under the present number stay, because a snapshot puts its files before its row. A snapshot that was on its way cannot register, because step 5 of "Making one" compares the number. One day later a job does this a second time, for files that such a snapshot sent late.
- A read copy or a restored directory with the old number is thrown away, never served.
- The base of the pool is replaced in the same way if it holds the secret.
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
| `git push`, the upload of a bundle (`import.md`) | The home, forwarded as bytes |
| `import_start`, `import_get`, `import_stop`, `follow_*` | The server that got it. They write rows and jobs. `follow_start` also asks the source once with `git ls-remote`, which needs no git copy. |
| `git clone`, `git fetch` | The server itself if it has a current copy, else a read copy, else the home. Forwarded as bytes. |
| `GET /<owner>/<name>[/…]?go-get=1` | The server that got it |
| Jobs that touch a git copy: import, follow, `follow_switch`, mirror, snapshot, repack, `base`, `git_copy` (the copy of a new fork), `unborrow`, the steps of a removal on one repository (`removal_repo`) | The home. Its job loop takes them, nobody forwards them. |
| The other jobs, `purge_repo`, `removal_scan` and `removal_run` among them | Any server |

The job loop takes a job that touches a git copy only where it is the home. It is the statement of `storage.md` ("Jobs") with this inner query:

```sql
SELECT j.job_key FROM jobs j JOIN homes h ON h.repo_id = j.repo_id
WHERE j.run_after <= :now AND j.lease_until <= :now AND j.kind IN ('snapshot', 'repack', …)
  AND h.server_id = :me
ORDER BY j.run_after LIMIT 1
```

**A forwarded request is never forwarded again.** If the second server is not the home, it says so. The first server reads `homes` again. So two servers with old knowledge cannot send a request in a circle.

`repo_create` and `repo_fork` insert the row in `homes` in the same transaction as the repository. Both write `epoch = 1` and the server that runs the call as the home, also with less than 10 % of free disk.

**Go modules.** The Go command asks `https://<host>/<owner>/<name>/<package>?go-get=1` before it runs git. The answer is 200 with

```html
<!DOCTYPE html><meta name="go-import" content="<host>/<owner>/<name> git <public_url>/<owner>/<name>.git">
```

`<host>` is that of `public_url`. The answer is the same for every owner and name of a valid form, whether the repository exists or not, so it tells nothing. In a probe `go get` found a module this way `[P]`. For a private repository the user also sets `GOPRIVATE`.

## Between servers

### The gRPC service

The complete definition is [`internal.proto`](internal.proto), package `talea.internal.v1`. In the source tree it lies at `talea/internal/v1/internal.proto`, because `buf lint` wants the directory to match the package.

| Service | Method | Called by | Runs on | Step |
|---|---|---|---|---|
| `WriteService` | `Land` | The server itself; another server | The home | 2; from another server 6 |
| | `MoveRef` | The same | The home | 4; from another server 6 |
| `GitHookService` | `PreReceive`, `ProcReceive` (`git-side.md`) | The hook programs, unix socket | Where git runs | 4 |
| | `PackObjects` | The same | Where git runs | with the pack cache |

There are two services because a listener offers what is registered on it. The TCP port registers only `WriteService`. The socket registers only `GitHookService`. A hook therefore cannot land for another person, and another server cannot answer for a push.

The definition and its generated code are in the source, in `internal/internalpb`. `go generate` there runs buf, and a test holds the design copy and the code to the source. With one server, `WriteService` is a Go interface and a call is a method call. The tests run the same calls over a real connection too. Calls that are never forwarded, such as `changeset_create` and `changeset_combine`, have no method.

**Who asked.** `Caller` carries the ids of the account and of its token or key, the interface, and fields for the request id and the client's address. Only forwarded git traffic fills the address, for the limits of anonymous readers; no server fills the request id yet. It carries no rights. The home loads the token, its chain and the grants again from the database, and calls the same `May` as for a direct request. So a token that was revoked a moment ago fails there too, and a mistake in the first server gives nobody more rights.

An access token of the identity provider has no row (`access.md`). For it, `Caller` carries the scopes and the client, which the first server has verified. The home makes one layer from them, which only narrows the rights of the account. A `Caller` with no token, no key, no such scopes and not marked as anonymous is refused. Without this rule a token with the scope `read` could land through another server.

**Deadlines and retries**

| Call | Deadline | Tried again by the first server |
|---|---|---|
| `Land` | 90 s: 10 s for the branch, 60 s for the merge (`merging.md`), and the rest | Up to 3 times while time is left, after reading `homes` again |
| `MoveRef` | 15 s | The same |
| `PreReceive` | 10 min | Never. The push fails and the person pushes again. |
| `ProcReceive` | 10 min | Never |
| `PackObjects` | that of the run | Never. The hook runs git itself, but not when the server says that git failed. |

- A refusal such as `conflict` is a normal answer and is never repeated.
- "Not home" is the gRPC code `FAILED_PRECONDITION`. A connection fault is `UNAVAILABLE`. Only these two are tried again. After the last try the caller gets `unavailable` with `retry: true`.
- **A lost answer.** The connection can break after the commit. The second try must not do the work twice, and must not answer `conflict` because of the first one. So when the caller gave no `request_key`, the first server makes a random one before the first try. The home finds it in `ref_moves` and returns the first result. The first server then clears `already` if the key was its own. Such an answer of `land` has no list of merged files. If the server made the key and what the first try moved was changed again before the second, the answer is `invalid` and says to call again, not to send a new key.
- Between tries the first server waits for another home or epoch, at most 20 s. After `UNAVAILABLE` it also takes the same live home again, after 2 s and then after one lease.
- The deadline travels with the call. The home gives the rest of it to every SQL statement.
- A message has at most 16 MiB and 64 KiB in each direction, and a call of a hook at most 32 MiB, because the commands of a push can have 16 MiB. A land of the largest stack stays far below. The server keeps at most 1,000 streams for each connection.
- A caller sends a keepalive ping after 10 seconds of silence and closes the connection when no answer comes in 5 seconds. The other side allows a ping every 5 seconds. Calls between servers use no proxy of the environment.
- A new connection has 5 s, and the wait between two tries to connect is at most about 2 s. A call whose connection is closed for a newer process of the same address is `UNAVAILABLE`. A panic in a call answers `INTERNAL`, which is not tried again.

### Certificates

Each server makes one key pair at each start: ECDSA P-256, self-signed, valid for 10 years. The private key stays in memory. The SHA-256 of the certificate goes into `servers.cert_sha256`.

- **Outgoing:** the server presents its certificate. It accepts exactly the certificate whose hash is in the row of the server that it calls.
- **Incoming:** a client certificate is demanded. Its hash must be in a row of `servers` whose lease did not end more than 5 minutes ago. Answers are kept for 5 seconds. The check is made when a connection opens. An open connection stays when the row of its server goes: every server is trusted, and the home checks the rights of each call again.
- TLS 1.3 only.

In Go this is `tls.Config` with `ClientAuth: tls.RequireAnyClientCert` on one side, `InsecureSkipVerify: true` on the other, and `VerifyConnection` on both. The name of that field sounds like no check at all. It turns off the check against public authorities, and our function replaces it. A test must prove that a wrong certificate fails, because without `VerifyConnection` everything would seem to work. In the probe an unknown client, a wrong hash and a removed server were refused `[P]`.

Whoever can write to `servers` can join. That person can already change every branch in the same database, so this gives away nothing new.

### Git traffic

Git's bytes do not go through gRPC. One Go interface has a local and a remote implementation, and the HTTPS and the SSH side both use it:

```go
type GitRun struct { // one git process
	Caller    Caller
	Repo      RowID
	Service   string    // "upload-pack" or "receive-pack"
	Advertise bool      // only the list of refs
	Stateless bool      // one request; false only for a fetch with protocol 0 over SSH
	Protocol  string    // "version=2" or ""
	In        io.Reader
	Out       io.Writer
	Addr      netip.Addr // of the client, for the limits of anonymous readers
	Cut       func()     // ends a waiting read and write
}
type GitRunner interface {
	Run(ctx context.Context, r GitRun) (exit int, stderr []byte, err error)
}
```

Over SSH the first server makes one run for the list of refs and then one for each request, as HTTPS does (`git-side.md`).

The remote one sends `POST /git/<repo_id>/<service>` with HTTP/2 to the port after the gRPC port, with the same certificates. The caller is the header `Tal-Caller`, a `Caller` message in base64. The body is `In`, the answer is `Out`, and both flow at the same time, which a fetch with protocol 0 over SSH needs. `Tal-Advertise`, `Tal-Session` and `Git-Protocol` say which run it is. The trailer `Tal-Exit` ends it. A broken answer resets the stream, and the home logs git's errors. In a probe a conversation in both directions and 1 GiB passed through it `[P]`.

The server that runs git makes all checks: token, right, mode, ids in the request. It takes only the caller and the repository from the first server, not its decisions. The answer comes in this order:

1. The second server checks that it is the home **before it reads the body**. Then it sends status 200, and only then the first server starts to read the client's body. In a probe 50 MB waited in this way, and after another status no byte had been read `[P]`.
2. Status 421 means "not home". The first server reads `homes` again and tries the next server, at most 3 times. If the connection breaks before a status, or none comes within 5 s, it does the same. Looking takes at most 2 s in all. Then the answer is `unavailable`.
3. A refusal with the list of refs is a status with a line of text, and the first server passes it on. Every later refusal stands inside git's own answer, so it comes after status 200 (`git-side.md`).
4. After status 200 the first server cannot try again, because the body is used up. If the connection breaks, it cuts the client off, and the client starts again.

A bundle goes the same way, with `PUT /git/<repo_id>/import`. Its status does not wait for the home's git copy. Its answer is that of the operation, as JSON.

The git port takes 64 KiB for each stream and just under 4 MiB for each connection before a body is read, so that a push that waits for a slot does not stop the others. That is room for 63 waiting streams.

The home alone says when a client is too quiet, for a fetch and for a push. A fetch request that the first server cannot read gets the home's words from the first server.

## Many reads of one repository

CI is the case that matters: many jobs fetch the same commit at the same moment, most with `--depth 1`. The measures below come in this order. Each is built when the one before is not enough. Bitmaps come first and cost nothing extra: the repack writes them.

### 1. Pack cache

Git has a setting for this, `uploadpack.packObjectsHook`: a program that runs in place of `git pack-objects`. Ours is again a link to `tal`. It sends its arguments and its input to `PackObjects`.

1. If the arguments contain neither `--shallow` nor `--filter=…` `[P]`, answer `run_yourself`. The hook then starts `git pack-objects` itself.
2. The key is the SHA-256 of the repository id, the removal number, the arguments, and the input. The input names every wanted id and every id that the client has. So two requests share an entry only when they are equal.
3. If the key is new, start `git pack-objects`, with the settings of all programs, **as a child of the server**, write its output to `cache/packs/<key>`, and give the file to all who wait, when git has ended. No byte goes out before: `git pack-objects` does not promise the same bytes twice, so who has a part could not get the rest from its own git. Until then `git upload-pack` sends its keepalives.
4. If the key is known, wait for its git as in 3, or read the complete file.
5. An entry lives for 5 minutes after it is complete. If git fails, everybody gets the error and the entry goes. The cache takes at most a tenth of the disk. When there is no room, before a pack or in the middle of one, the answer is `run_yourself`. So a full cache makes fetches slower and does not stop them.

A pack may hold a tag that was deleted less than 5 minutes ago, because git adds tags by itself (`--include-tag`). That is accepted. A removal changes the key.

The arguments are compared with the list that git 2.43 and the newest git really send. An unknown one gives `run_yourself`, and is never run by the server.

**Measured `[P]`** with git's own repository, in processor time of server and git together:

| Requests | Without cache | With cache |
|---|---|---|
| 1 clone with `--depth 1` (13.8 MB) | 2.3 s | |
| 16 at once, same request | about 37 s (16 × 2.3) | 7.1 s, one pack made |
| 6 real `git clone --depth 1` | 17.0 s | 4.5 s |
| 4 full clones (333 MB) | 6.4 s | 16.9 s: **worse** |

**Measured on the built server (2027-01-01)**, without the cache and with it. The repository: 5,000 source files of the Go tree and 301 commits, 100 files changed in each, 22 MiB packed; a shallow clone gets 14.6 MB. `tal serve` with SQLite, stock `git clone --no-checkout` over HTTPS on the same machine with one token, `git_at_once` raised. Processor time is that of the server and of all its git programs and hooks, from `/proc`. Three rounds, the two builds in turn, on 4 processors that also ran other tests (load 2 to 10), so the wall times are rough.

| Requests | Without cache | With cache |
|---|---|---|
| 1 clone with `--depth 1` | 3.8 to 4.0 s of CPU, 3.7 to 4.2 s | the first: 4.2 to 4.4 s of CPU, 3.6 to 4.8 s |
| the same again | 3.7 to 4.1 s of CPU | 0.1 to 0.2 s of CPU, 0.7 to 0.9 s |
| 16 at once, same request | 30.9 to 33.4 s of CPU, 13.9 to 18.6 s; **only 8 or 9 of 16 got a pack**, the others "the server is busy" | 7.1 to 7.7 s of CPU, 7.7 to 12.0 s, one pack made; 16, 16 and 15 of 16 |
| 4 full clones (23 MB) | 2.0 to 2.3 s of CPU, 5.6 to 7.5 s | 2.0 to 2.2 s of CPU, 4.2 to 6.8 s |

The one refusal with the cache comes from the limit of runs: a run that waits for a pack holds its slot, one repository gets 4 of the 8 here, and a run waits 10 seconds for one.

The last line of the first table is the reason for step 1. For a full clone git sends the existing pack almost unchanged, so the cache adds only copying. The cache must live in the server and not in the hook: when the first client leaves, its processes are killed, and the others would lose their pack. In the probe the first client left early and the second got the whole pack `[P]`.

A cached checkout still costs about 0.3 s of processor time. A figure from `proposal.md` is 290 checkouts a second at one large company. At 14 MB each this would be 4 GB a second. No single server sends that. Then read copies are needed.

### 2. Read copies

`homes.read_copies` says how many further servers keep a copy. The operator sets it with `repo_place`.

**Getting one.** Every 10 seconds a server looks for repositories with fewer live copies than wanted, that are not its own and whose home is live. It locks the row in `repos` with `FOR SHARE`, then the row in `homes` with `FOR NO KEY UPDATE`, counts again, and inserts its row in `copies` with `ready = 0`. The lock on `repos` is not only `KEY SHARE`: the switch of a removal changes that row, and must see the new row of `copies` or be seen. The server opens the copy from the newest snapshot (steps 1 and 2 of "Opening"), follows the home once, and sets `ready = 1`. A copy that cannot be made loses its row and files, and is tried again at a later round. A server takes no further copy while less than a tenth of its disk is free, or while it stops. A row of a server whose lease ended more than 5 minutes ago is deleted.

**Dropping one.** At the same rounds a server deletes the read copies that it may not keep: of a deleted or purged repository, beyond `read_copies` (the newest rows go first, after the fetches that run), of a repository whose home it has become, and with an old removal number. A copy that borrows from a base without a row is made anew: a removal replaced the base, and the copy of a fork that had left the pool gets no new number from it. With a copy goes the base that only it borrowed.

**Following the home.** A copy knows the event number up to which it is current, `applied`, and its removal number. `applied` is in memory only, so after a restart the first fetch follows the home.

1. The reader sends `POST /git/<repo_id>/follow` to the home, with the distinct ids of its own refs, at most 16 MiB of them. It goes to the port of git traffic, which only a server with its certificate reaches.
2. The home takes the mutex of `syncCopy`, notes `event_shown`, `removal_no`, and all branches and tags, reads its epoch again, and releases it. With another epoch it refuses: the two numbers would be those of a new home, and the refs its own.
3. It drops from the reader's list what it does not have. It runs `git pack-objects --revs --thin --stdout --delta-base-offset` with the new tips and, with `^` before each, the rest of the list.
4. It answers with the number, the refs, and the pack. The reader takes at most 64 MiB of refs and a pack of at most 16 GiB.
5. The reader runs `git index-pack --stdin --fix-thin`, then `git update-ref --stdin` for the refs that differ, and sets `applied`. `index-pack` writes into a directory of the follow. The files then move into the copy under a name that no pack had: a repack that runs deletes the packs that were there when it began, and one of them can have the same content. A pack that is not taken in whole leaves no file; one stays if the refs then fail. The reader does not use `--strict`: an import may have old commits that this option refuses, and the home has checked them.

With 30 pushes on git's own repository, the pack had 6 KB. Making it took 0.16 s, and taking it in took 0.03 s `[P]`. The two HTTP parts are not probed.

**Serving a read.** For each fetch, both requests of an HTTPS fetch included:

1. Read `event_shown`, `removal_no`, `mode` and `default_branch` from the database. Set `HEAD` if the branch has changed.
2. If the removal number differs, throw the copy away and forward to the home.
3. If `applied < event_shown`, follow the home now. Requests that wait share one run.
4. If that takes longer than 2 seconds, forward to the home.
5. If the request asks for names under `refs/changes/`, or wants an id that this copy does not have, forward it to the home. Only the home makes the objects of drafts (`merging.md`). An HTTPS fetch has the name in its first request and only the id in its second, and each can reach another server.
6. Run `git upload-pack` with the same checks as on the home. The modes `normal`, `following` and `archived` serve reads; `removing`, `deleted` and `purging` refuse.

A session of protocol 0 or 1 over SSH is one process that reads and writes for its whole time. It goes to the home. A server without a copy sends a fetch to a server that has one, and that one forwards to the home what it cannot answer.

So a read copy never shows an older branch than the home, and a land followed by a fetch works on every server. A move costs each read copy one follow, at the next fetch and not before.

**A removal.** The switch that raises `removal_no` also sets `ready = -1` in all rows of `copies` of the repository. The server of such a row ends the fetches from that copy that began with an older number, and cuts their clients. When they have ended, it deletes the directory at its next round and then sets `ready = 0`, and the copy is made again. The purge of the removal waits while a live server has a row with -1 (`removal.md`).

## Git programs on the server

### Settings and environment

Every setting is on the command line. The file `config` in a copy holds only what `git init` writes. The environment is built from nothing:

```
PATH  LC_ALL=C  HOME=/nonexistent  GIT_CONFIG_NOSYSTEM=1  GIT_CONFIG_GLOBAL=/dev/null
GIT_PROTOCOL (only if it is version=0, 1 or 2)   TAL_RUN  TAL_SOCK (runs only)
```

Every program gets the copy as `--git-dir=<absolute path>`, never by its working directory. `upload-pack` and `receive-pack` get the path as their argument. Git 3.0 will refuse a bare repository that it has to find by itself; with that rule turned on, git 2.43 refused `git -C` and accepted the other two forms `[P]`.

```
all:           -c gc.auto=0 -c maintenance.auto=false -c core.fsync=pack,reference
               -c core.bigFileThreshold=16m -c transfer.hideRefs=refs/tal
               -c pack.threads=1 -c pack.windowMemory=64m -c pack.deltaCacheSize=64m
               -c attr.tree=4b825dc642cb6eb9a060e54bf8d69288fbee4904
upload-pack:   -c uploadpack.allowFilter=true -c uploadpack.allowAnySHA1InWant=true
               -c uploadpack.hideRefs=refs/changes
               -c uploadpackfilter.allow=false -c uploadpackfilter.blob:none.allow=true
               -c uploadpackfilter.blob:limit.allow=true -c uploadpackfilter.tree.allow=true
receive-pack:  -c core.hooksPath=<data_dir>/hooks -c receive.procReceiveRefs=refs
               -c receive.fsckObjects=true -c receive.unpackLimit=1 -c receive.autogc=false
               -c receive.maxInputSize=2147483648 -c receive.advertiseAtomic=true
               -c receive.hideRefs=refs/changes
```

- **`attr.tree` is the empty tree.** In a bare repository git reads `.gitattributes` from `HEAD`, and `pack-objects` asks it about every path. A pattern of 150 bytes against one long path took so long that a repack did not end, and neither did a clone. With this setting the repack took 0.02 s `[P]`. A pack needs no attribute.
- **`allowAnySHA1InWant`** is safe only because the server checks every id in the request before git sees it (`git-side.md`).
- **The filter `sparse:oid=<id>`** names an object that this check does not see. So only the three filters that clients use are allowed. The others are refused `[P]`.
- **`refs/changes/`** is hidden for a fetch unless the client asks for it (`merging.md`), and always for a push. `refs/tal/` holds refs for the server's own use.
- A repack may use half of the processors as threads.

### Limits

| Limit | Value | Over it |
|---|---|---|
| Runs of `upload-pack` that make a pack | 2 for each processor | Wait 10 s, then git gets the text "the server is busy" **inside its own answer**, with status 200. After an HTTP error on its second request git hides the reason (`git-side.md`). |
| Runs of `receive-pack`. The slot is taken when the first command arrives. | 1 for each processor | The same |
| Runs for one repository | Half of the slots | The same. One repository cannot stop all others. |
| Runs for one account | `git_at_once` in `access.md` | `rate_limited` |
| Repack, snapshot and the other jobs of git copies | 2 at once; the git programs of `repack` and `unborrow` with `nice 10` | Wait in the job table |
| Restore of a git copy | 2 at once | A request waits up to 2 seconds, then gets `unavailable` |
| Runs of an import or a follow | 2 at once, each with half of the processors | Wait in the job table |
| Pack in a push | 2 GiB | Git refuses. Larger histories come through `import`. |
| The new objects of a push, unpacked | 8 GiB in all | Refused before anything is stored. A pack of 106 KB can hold 4 GB. |
| Memory of a git program that reads a pack from outside | `RLIMIT_DATA`: 1 GiB for a push; a quarter of the machine for an import or a follow, which need the right `import`, so half of it for the two that can run at once | Git refuses the pack |
| A client that is quiet | 60 s within a pack or an answer, longer before the pack begins; the table is in `git-side.md` | Cut |
| One run | 1 hour. One git program of an import: 6 hours (`import.md`) | Cut |

The list of refs needs no slot; it has a limit of 100 at once. These numbers are guesses and need a load test.

**Memory.** The service has one limit for all, in the systemd unit or the container. Two more things keep a hostile pack from using it up. The server starts the program, and before it gives it the first byte of input, it does both from outside. (The fetch of an import gets its bytes through the server's own proxy, so the same order holds there; `import.md`.) Neither needs a privilege `[P]`:

- `prlimit(pid, RLIMIT_DATA, …)`. Programs that git starts later inherit it, the hooks too. A pack of 16 KB made `index-pack` take 2 GB; with a limit of 1 GiB git refused it at 20 MB. A normal pack of 1.5 GB passed `[P]`. An import has a higher limit, because git keeps every object in memory while it checks: ten million objects need up to 7 GB (`import.md`), so a machine of 32 GB.
- `500` into `/proc/<pid>/oom_score_adj`. When memory is short, the kernel then ends a git process and not `tal serve`.

A cgroup for each git process was refused: it needs rights that a container often lacks. These two calls, and the one under "Security", exist only on Linux. A build for macOS leaves them out and is for tests, not for a server that others use.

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
StateDirectoryMode=0700
PrivateTmp=yes
```

`KillMode=mixed` sends SIGTERM only to `tal serve`, which stops its own children in order. What is left after that gets SIGKILL.

### Repack and prune

The home does this as the job `repack`, under the maintenance lock of the repository. That is one lock in the memory of the server for each git copy. A server with a read copy follows the same rules after each follow, without a row in `jobs`. Follows go on beside the repack; only `pack-refs` holds them back.

| When | What |
|---|---|
| More than 50 packs, looked at after each move | `git repack -d -l -q --geometric=2 --write-midx --write-bitmap-index` |
| Once a week, if a tenth of the bytes or more is new, or if cruft is older than a day | `git repack -d -l -q --cruft --cruft-expiration=1.day.ago --write-midx --write-bitmap-index`, then `git commit-graph write --reachable` |
| Before each of them | `git pack-refs --all`, under the mutex of `syncCopy` |

- `-l` is needed for forks. Without it the repack copies the whole base into the fork `[P]`. With a base, git writes no bitmap and says so `[P]`. Forks therefore clone slower than their source.
- Unreachable objects go into a cruft pack and are deleted when they are one day old `[P]`. Neither command loosens objects.
- **No expiry while the copy is behind.** The job first brings the copy up to date as a read does (`syncCopy(repo, N)`), and only then takes the maintenance lock, because a repair in `syncCopy` takes it too. If that fails, the job comes back in 10 minutes. The order is always the maintenance lock first, then the mutex of `syncCopy`. A call that holds the lock already, such as an import, does not take it again for a repair.
- **An object that only waits for its expiry must not be used again.** If no ref reaches an object of the copy, the repack can delete it at any moment. So a writer treats a commit as present only when a ref of the copy reaches it. Otherwise it writes the objects again. That is enough if the copy does not have them: a new pack has a new time and stays. It is not enough if the copy has them. When the same pack is there already, git keeps the old file with its old time `[P]`, and a repack that runs at this moment deletes it. Such a writer takes the maintenance lock before it writes, and holds it until the ref is set. These are: a `land` of a draft whose commit is in the copy already (`merging.md`), `ref_set` and the repair (`events.md`), an import or a follow (`import.md`), and a push of a pack that is here already (`git-side.md`).

### Git versions

- `tal serve` runs `git version` at start and refuses anything older than 2.43. The version is in the log and in `tal_build_info`.
- The tests run with 2.43 and with the newest release. On 2026-12-27 that is 2.98.0.
- Git reads hostile data on this machine. A security release of git is therefore an urgent update of the server. The container image is rebuilt for it, without a new release of `tal`.

## Start, stop and health

**Start.** 1. Read the configuration. Stop if a key file is missing or others can read it. 2. Take `lock`. Wait up to 30 seconds for it, because a git program of the last server may still write; then stop with a message. 3. Empty `tmp/` and `cache/packs/`. 4. Connect to the database; compare clocks and collation. Take the internal ports. 5. Under an advisory lock (none on SQLite): refuse before anything is written (below); run migrations and note the signing key; run removals again (`removal.md`); and in one transaction insert the row in `servers`, take the homes ("Taking a home"), put the new `server_id` into its rows in `copies`, and delete rows older than a day. Jobs of the homes taken that ran or failed are due at once. 6. Open the hook socket and the public ports. 7. Start the job loop, and answer on the internal ports: a server that called meanwhile has waited. Copies are opened when somebody needs them, first those whose events wait. A repository whose copy cannot be repaired answers git with `unavailable` and does not stop the start.

**What a start refuses.** If a directory in `git/` has a higher epoch than its row, the database went back in time: the server refuses at once and names `tal db restored`. On SQLite this is the only refusal of this list, because no lease is read there. On PostgreSQL the server also refuses at once while a live server of another `server_name` is two or more releases away. It waits 20 seconds, and refuses if the other row is still renewed, in three cases: a live row has its name but another `addr`, so the data directory was probably copied to a second machine, and `server_name` must be deleted on the copy; it has no `internal_addr` and a server of another name is live; it has one and a live server of another name has none. A start that waits more than 5 seconds for the start of another server logs a warning. A signal during the wait ends the start without an error.

**Stop** (SIGTERM). 1. `/readyz` gives 503 for 5 seconds, and all else goes on. 2. Close the public ports. Waiting calls return at once with what they have. 3. Wait up to 60 seconds for running requests and runs, and close the internal ports last, within that time. 4. SIGTERM to the git process groups, SIGKILL after 5 seconds. 5. Give running jobs back, due from now unless a later time was set during the run. 6. Renew the lease a last time, and exit.

Step 6 is right: the next start takes the same homes within seconds, and nobody else should restore them. If the machine does not come back in 15 seconds, others take over.

| Address | Answers 200 when |
|---|---|
| `GET /healthz` | The process runs. It does not ask the database, so a database fault does not restart all servers. |
| `GET /readyz` | The lease is good, the database answered within 5 seconds, and more than 2 % of the disk is free |

Both are on the public port, and their body is `ok` or `no`. The reason is in the log.

## Upgrade with two releases at once

Each release has a number, 1, 2, 3 and so on. It is the middle part of the tag: `v0.<release>.<patch>`, later `v1.<release>.<patch>` (`quality.md`). A patch has no migration, no new form of data and no change of `internal.proto`, so all patches of a release work together. **Neighbours work together, too.** Going from 7 to 9 means running 8 in between.

1. Change one server at a time: stop, new program, start, wait for `/readyz`. It keeps its homes. Pushes to them fail or wait for some seconds.
2. The first server with the new release runs the migrations, under `pg_advisory_lock`. `schema_migrations.version` is the release times 100 plus a counter.
3. A server refuses to start if a live server of another `server_name` is two or more releases away (PostgreSQL), or if the schema comes from a release more than one above its own.
4. To go back by one release, do the same with the old program. The schema stays.

**Rules for a migration**

- In release N: only new tables, new columns with a default, and new indexes with `CREATE INDEX CONCURRENTLY`. The old release does not know the column and must still be able to insert `[P]`.
- Delete or rename in release N + 2 at the earliest, when no program that uses the old form can run.
- Each other statement gets `lock_timeout = '1s'` and is repeated, up to 100 times with pauses. `ALTER TABLE` needs a lock on the table for a moment. While it waits behind one long read, all other requests wait behind it. In the probe the first try gave up after 1.0 s, and the next took 13 ms with 2 million rows `[P]`.
- `CREATE INDEX CONCURRENTLY` and the wait for `pg_advisory_lock` run with `lock_timeout = 0` and `statement_timeout = 0`. The build of the index waits for every older transaction. With `lock_timeout = '1s'` it stopped at the first open one and left an invalid index; without a limit it waited and finished `[P]`. It blocks no writer.
- Large updates of rows run as a job in small batches, not in the migration.
- **A new form of data is read first and written later.** A server writes it only when `SELECT min(release) FROM servers WHERE lease_until > :now` is high enough. This is also how `format.md` raises a limit.
- `buf breaking` shall compare `internal.proto` with the last release in CI. This is not built yet (`quality.md`). In the probe it accepted a new field and refused a changed type `[P]`.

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

**Order.** A row must never point to a content that is missing. So the contents must be at least as new as the database, and no content may really disappear while a restore can still ask for it. With a bucket the kept versions do this: 14 days for both. Without a bucket, `tal backup` copies the database first, and the files that it names after that (`storage.md`). The collector goes on meanwhile: it deletes a file only 14 days after its row.

**After any restore, and after a failover that may have lost commits**, stop all servers and run `tal db restored`. It refuses while a server has a live lease. In one transaction:

```sql
UPDATE repos SET event_no = event_no + 1000000, event_shown = event_no + 1000000;
UPDATE homes SET server_id = NULL, epoch = epoch + 1000000;
DELETE FROM copies;
DELETE FROM servers;
```

The first line is from `events.md`: no event number is given twice. The second does the same for epochs. Without it, a server could find a directory with the right epoch and the wrong content. The check at start ("Start, stop and health") finds some cases in which the operator forgot this command, but not all. After it, no old directory fits. A server deletes directories in `git/` that no epoch names.

A restore also brings back what a removal deleted after the backup. At start the server reads the files in `removals/` and runs removals again by the rule in `removal.md`, "Snapshots, backups and restore". `tal backup` must copy these files too, and a restore must never delete them. The files in `keys/` are in no backup. Keep a copy apart.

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

The cost of a land, of the native rows, and of PostgreSQL under load is not in the table, because nobody has measured it yet. Three servers are advised in C, because after the loss of one the other two carry its load during a release.

## Operations

| Operation | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `server_list` | none | `servers[]`: `name`, `addr`, `release`, `live`, `disk_free`, `homes`, `copies`, `started_at` | `server_admin` | | 6 | no |
| `repo_place` | `repo`, `home?` (a server name), `read_copies?` (0 to 5) | `home`, `epoch`, `copies[]`, `snapshot_at` | `server_admin` | `not_found`, `unavailable` if the target is not live | 6 | no |

`repo_place` with a new `home` answers before the move is done, and with only `repo` it changes nothing and shows the present state. No agent needs these often, so none is an MCP tool.

Four commands work directly on the files and the database, and are therefore not operations: `tal admin init`, `tal db copy`, `tal contents copy` and `tal db restored`. The last three want a stopped server, except for the first run of `tal contents copy`. They need no token. Whoever can read the configuration can do all this anyway.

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
| Target of a move dies before the move | The home stays where it is. If it dies after it, a takeover follows as always. |
| Server killed while git sets refs | The next server waits for `lock` until git has ended. Then it repairs the copy. |
| Restore finds a damaged pack | The hash is wrong. The older snapshot is used, then the rows. |
| Disk full on a home | Below 10 % the server takes over no more homes, and imports stop (`import.md`). Below 5 % it refuses uploads (`writing.md`). Below 2 % `/readyz` fails, so new pushes are refused too. |
| Server dies during `ProcReceive` | Git ends with an error and the client sees a broken connection `[P]`. Each ref has moved or has not. The next push tells. |
| Repack killed | Git leaves a temporary file. The job deletes `tmp_*` files older than a day and starts again. |

## Security

- **Every server is trusted with everything.** It has the database password, the bucket and the keys. Who takes over one server has all repositories. Several servers are for load and failure, not for separation.
- **Three ways in, kept apart.** Public ports, internal ports and the socket have their own listeners. The internal ports belong in a private network, although they check certificates.
- **The hook socket** has mode 0600 in a directory with mode 0700. A process of the same account could connect. It still needs a `run_id` of 32 random bytes, which is valid for one run and one use of each step.
- **Hostile git data** reaches `index-pack`, `upload-pack` and `receive-pack`. They run without a shell, without the user's or system's configuration, with limits, and with `receive.fsckObjects`. They are not in a sandbox: they run as the account of the server. `tal serve` calls `prctl(PR_SET_DUMPABLE, 0)` at start, so a git program cannot read its environment and memory, where the passwords are `[P]`. It could still read the files of that account, `keys/` among them. **So a public server that lets strangers sign up and push needs a sandbox first**, see "Left out".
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
| A sandbox for git (user namespaces, gVisor) | Needs rights that many hosts do not give | Before `sign_up` (`access.md`) is turned on for a public issuer |
| Two regions that both write | Needs another database | |
| Bundles and `bundle-uri` | Off by default in git, no help for CI (with `--depth 1` git loaded the whole bundle as well `[P]`), and one more copy that a removal must delete | Full clones fill the network of the server |
| A move of a home without a pause, and an operation that empties a server | A takeover does the same with a pause of some seconds to minutes | A pause of 40 s for git hurts somebody |
| Removing the copies of unused repositories | `tal_store_bytes` shows how large the copies are | They fill the disk of a real installation |
| Git copies in `tal backup` | They can be derived from the rows | A restore on local disks takes too long for a very large repository |
| Compression of forwarded git bytes | Packs are compressed | |
| Reload of the configuration without a restart | A restart takes seconds | |

## Tests that prove it

1. **Two homes.** Two processes, one repository, lease 1 s. For 60 s, stop them at random with SIGSTOP beyond the lease, and kill them. Every acknowledged move is in the rows once, `move_no` has no gap, and late writes are refused. (The probe is this test without git.)
2. The same with real git pushes. At the end `git fsck --full --strict` passes on the last home, and its refs equal the rows.
3. **Claim race.** 20 servers claim one repository at once. The epoch rises by 1.
4. **Database outage.** Stop PostgreSQL for one minute. No epoch changes.
5. **Restart.** Kill a server and start it on the same directory. Its homes serve within 5 seconds, and nothing is downloaded. Hold back `git update-ref` with a wrapper before the kill: the new server waits, and all refs are those of the rows.
6. **Snapshot.** Import a public repository, push 100 times with snapshots between, delete the directory. The restored copy has the same refs, and `git fsck` passes. Damage one byte of a stored pack: the restore uses the older snapshot.
7. **Removal.** Start a snapshot, remove a secret while it uploads. The snapshot is not registered. After the second deletion the prefix is empty, old versions included.
8. **Move.** Push in a loop, move the home 20 times with `repo_place`. No push that was acknowledged is lost. The others fail with a message to try again, or with a cut connection. A move to a server that is not live changes nothing.
9. **Lost answer.** A proxy between two servers cuts the connection after the commit of `Land` and of `MoveRef`. The caller sees one success, and there is one move.
10. **Certificates.** Unknown client, wrong hash, removed server, TLS 1.2: all refused.
11. **Forwarded rights.** An OAuth token with only the scope `read` calls `land` at a server that is not the home: `denied`. A `Caller` with no credential: refused. A token revoked between the two servers: `denied`.
12. **Pack cache.** 16 equal shallow clones start one `pack-objects`. Kill the first client: the others finish. Fill the disk: clones still work. A caller without `read` gets nothing from a warm cache.
13. **Read copy.** Land, then fetch from each server at once: each shows the new commit. Do it 1,000 times. Fetch `refs/changes/<id>/1` over HTTPS with each request to another server: it works.
14. **Two releases.** Run the whole test suite with one server of the last release and one of the new, over one database. It waits for release 2. Until then rows of other releases test the rules.
15. **Restore.** Backup, more pushes, restore, `tal db restored`, start on the old directories. No old copy is served, and no event number repeats.
16. **Busy repository.** 28 callers create drafts without a pause, and others land and push on many branches. No land waits longer than 1 second for the lock, and no push is refused because the copy is behind. The 1 s is checked without `-race`. With it, on a machine short of processors, waits up to 2.5 s were seen, because a move makes many short round trips while it holds the lock.
17. **Hostile packs.** The repository with the slow attribute pattern clones and repacks in under a second. The pack of 16 KB is refused, and no git process passes 1.1 GB. A pack of 106 KB with 4 GB in it passes, and one with more than 8 GB is refused before a row is written.
18. **First start.** On an empty machine, the five steps of "First start" end with a clone. Without one of the key files `tal serve` stops and names it.
19. **Shapes.** Fill A, move to B, then to C, then back. `tal verify` passes each time, and all ids are the same.
20. **Object store.** The same tests of `Objects` run against the directory and against an S3 server. A wrong checksum is refused. `objects_sweep` with a waiting `unlink` job for an old file keeps the file.

## Checked and not checked

All on 2026-12-27, on Linux with 4 processors that other work loaded heavily (load 20 to 55). Wall times are therefore poor. Processor times are more reliable. Go 1.27.5, git 2.43.0, PostgreSQL 16.16, pgx 5.14.1, grpc-go 1.86.0, protobuf-go 1.36.12, minio-go 7.4.1, versitygw 1.12.0 as the S3 server, buf 1.76.0, SQLite 3.55.0.

**Ran:**

- **Homes.** Two processes, one repository, no git. Lease 1 s, 60 s of random pauses and kills: 6,975 acknowledged moves, all present, no gap, 20 changes of home, 6 late writes refused by the epoch, 11 sessions ended by PostgreSQL. Without the idle limit nothing was lost either, but a takeover waited up to 3.0 s for a paused process. With the real times (15 s, 5 s, 2 s) and 13 kills in 280 s: 19,997 acknowledged, all present, gaps of 10.6 to 16.0 s.
- **Tables.** The DDL above with `schema.sql` on PostgreSQL and on SQLite. The claim with 20 clients at once. The check over both tables: a claim that is open makes the write wait, and the write then sees the new epoch; the same in the other order. `FOR NO KEY UPDATE` passes an open create, `FOR UPDATE` does not. Ten writes and ten insertions into `copies` in the given order, at once, without a deadlock. The statements for a move of a home, for jobs and for `tal db restored`. An index built with and without `lock_timeout` beside an open writer.
- **Snapshots, bundle, restore**, to a local S3 server on the same disk. The figures are in the text. A real network was not used.
- **Object store.** Conditional `PUT` with 12 writers, with and without multipart. A wrong checksum. All against versitygw, not against Amazon.
- **From the tests of other parts** (`quality.md`, and probes for this file by others): the late `git update-ref` that brings a branch back, with a killed server on both databases; 28 creators beside moves; how often the two event numbers are equal under load; the clone that did not end; the normal pack of 1.5 GB; the pack of 106 KB with 4 GB.
- **Hooks** over the socket with gRPC: create, delete, tag, stale push, refusal, missing hooks, a server that dies in each hook. The server side stored no changesets.
- **Pack cache, `bundle-uri`.** The figures are in the text. Sixteen uncached clones at once timed out on the loaded machine, so "about 37 s" is one clone times 16.
- **Follow** with `pack-objects` and `index-pack`, without the HTTP part. The refs were equal, and `rev-list --objects` found nothing missing.
- **A base and a fork** made with the commands above, on a small repository: the fork had 16 KB, passed `git fsck`, and was complete after `unborrow` and without the base.
- **Repack** with a base, cruft and expiry, on small repositories, and geometric on git's own.
- **Git's settings and environment** as listed, with a repack, a clone, the list of refs for a push, and the filters `blob:none`, `blob:limit`, `tree:0`, `sparse:oid` and `combine`. The slow attribute pattern: a repack without `attr.tree` was stopped after 8 s. `git -C` and `--git-dir` with `safe.bareRepository=explicit`. The arguments of `pack-objects` for a full, a shallow and a filtered clone. A directory renamed under a running `git cat-file`, and under a running `git update-ref`: with an absolute `--git-dir` it failed, with the working directory it wrote into the renamed copy.
- **Limits**, as an account without privileges: `prlimit` and `oom_score_adj` set by a Go program on a running `git receive-pack`, before it sent the pack of 16 KB; a child of a program with `PR_SET_DUMPABLE` 0 could not read its environment. An `flock` that a child inherited stayed until the child ended.
- **`go get`** of a package in a sub-directory, with the answer above, over a test proxy without TLS.
- **TLS** with pinned certificates, and HTTP/2 in both directions. HTTP/2 with a body of 50 MB that waits for status 200: complete after a 200, no byte read after 421 and 503.
- **Schema change** on 2 million rows with a reader in the way.
- **`internal.proto`:** `buf lint` (STANDARD, and comments on services and methods), `buf build`, `buf format`; Go code generated from it compiles. `buf breaking` as told above.

**Read:** Amazon S3 on [conditional writes](https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes.html) and [uploads](https://docs.aws.amazon.com/AmazonS3/latest/userguide/upload-objects.html) (one `PUT` has at most 5 GB); PostgreSQL 16 on [client settings](https://www.postgresql.org/docs/16/runtime-config-client.html); git on [hooks](https://git-scm.com/docs/githooks), and its own files on `uploadpack`, `receive`, `core.fsync` and `bundle-uri` at version 2.43.0, and the release notes up to version 2.41; GitLab on its [pack-objects cache](https://docs.gitlab.com/administration/gitaly/configure_gitaly/#pack-objects-cache), whose lifetime of 5 minutes we took, and where a full cache disk makes all fetches fail.

**From documentation, not run:** Google's S3 interface has its own header for conditional writes. Reports say that Backblaze B2 has none. Both work here, because nothing depends on it.

**Not checked:** object storage in a cloud other than the one run below; real servers on several machines; a failover of PostgreSQL; the systemd unit and the first start; `oom_score_adj` in real shortage; the memory limit with an import of ten million objects; `core.bigFileThreshold` and the memory settings; a whole land or push with real conversion, and so every number about them; the pack cache with git 2.98; the slot limits and the machine sizes, which are guesses.

**Built (2026-12-29):** the base of a pool and `unborrow` with git on one machine.

**Built (2026-12-30):** shape C with one server, on SQLite and on PostgreSQL: `Objects` for a directory and a bucket, the read cache, the sweep, backup and restore, `tal verify`, removal, `tal contents copy`, and snapshots with their restore. The tests run against a MinIO server that each test program starts (`internal/taltest`), behind a small proxy that counts the requests and can fail on demand; MinIO checks the signatures and checksums. A file above the real limit of 5 GiB went up in parts; that test runs only with `TAL_TEST_FULL=1`. Not built then: homes, leases, moves of a home, gRPC between servers, the pack cache, read copies, `tal db copy` and the snapshot that `repo_place` asks for. Of the tests above, parts of 6, 7, 19 and 20 ran. The proxy also held a body in the middle, and the request was cut.

**Also run once (2026-12-30), by hand, against an S3 service in a cloud that keeps no versions:** upload with the condition, upload in parts with a lowered limit, partial read, a list of 1,010 names, copy, delete and a wrong secret; the removal, backup and restore tests of the store, a base that was lost, and the restore of removals through the commands, all on both databases; a server killed while it sent a snapshot. They passed after the repair for a service without versions. Tests that need faults, counts of requests or older dates did not run there. Against a second service without versions only the single calls ran, before that repair.

**Built (2026-12-31):** homes and leases, the gRPC service and the certificates between servers, `land` and `ref_set` forwarded to the home, git traffic and bundles passed on to it, git copies that follow their home, the steps of a removal on the home of each repository, and `tal db copy`. `tal serve` takes `internal_addr`, and `repo_place` and `server_list` are built. Several servers ran only on one machine, over one PostgreSQL. `tal verify` sees the disk of one server: run it on each. Not built then: the pack cache and read copies, which came after it, see below.

What ran for it, on both databases where SQL is involved: kills and pauses of the home around the commits of `land` and `ref_set`, with each move once and no gap; an answer lost after the commit; clones, fetches and pushes over HTTPS and SSH through a server that is not the home, also with the home stopped or killed inside them; six pushes at once through such a server; a proxy of the database that was cut and stalled, with no change of epoch; refusals of a certificate and of a forwarded caller without the right. Three real servers ran for one hour over three repositories, with random kills, pauses and moves: 97 kills, 23 moves, 200 takeovers, the longest 16.3 seconds. No acknowledged `ref_set` or push was lost, and `tal verify` and `git fsck` found nothing. A review ran three servers with the real lease for 7 minutes, with `land` too: nothing was lost or landed twice. Test 19 ran (`tal db copy` for all four pairs of databases, and A, B, C and back), and parts of 6, 7 and 20.

Not checked: two machines, a real partition of the network and clocks that really differ; a suspended machine and a really full disk; more than 1,000 streams on one connection; the speed of a forwarded push over a real network with 64 KiB for each stream; more than 63 unread streams from one server to a home, which stall each other; `tal db copy` over TLS or with a password, and a server that starts during a copy. A copied `data_dir` with the same `server_name` can run `tal db copy` while the original runs.

**Built (2027-01-01):** the pack cache (`internal/gitcopy/packcache.go`): the hook `pack-objects`, `PackObjects` on the socket of the hooks, and `cache/packs`. Fetches over HTTPS and over SSH use it. Beyond the text above: the hook also starts `git pack-objects` itself when the server does not answer the call, but not when the server says that git failed; and a pack from the server comes without git's progress lines, which the call does not carry.

What ran for it, on both databases: test 12, with 16 clones, one `pack-objects`, the first client killed, and a caller without `read`; an unknown argument, a wrong or used run name; a git that fails, for two who wait; the last who waits leaves, and git is stopped; a reader that does not read beside one that does; no room, before a pack and inside one, where nothing is sent and the caller runs git itself; expiry, with 100 ms for the 5 minutes; a removal while one entry is made and another is complete. The argument lists of the installed git 2.43.0 for shallow, `blob:none`, `blob:limit`, `tree:0` and full clones are read in a test. A script in place of git stands for a slow and a failing one. The measure is the three rounds told above, taken when the server still sent a pack while git wrote it. A review repeated it with the code as it is now, on an idle machine and a similar repository: a first clone took 2.0 to 2.1 s with the cache and 1.5 to 1.6 s without it, and 16 at once took 3.9 to 4.2 s of CPU with it and 22 s without it, all 16 served both times. Another measured, on a repository of 5,000 files, 301 commits and 20 MiB whose changes only append lines: one shallow clone 0.2 to 0.3 s without the cache, and 16 clones 2.1 s without it and 2.4 to 2.7 s with it, so no gain there. Not checked: any newer git; a file system that is really full, with a test that stays, since the tests lower the limit of the cache instead (the step "fill the disk" of test 12 ran in this way; a 4 MB `tmpfs` that filled in the middle of a pack was tried once, and the clone worked); a clone through another server with the cache. Tried by hand in a review, with no test that stays: SSH, a lost home while a pack is made, and a repack or a push beside an entry.

**Built (2027-01-01):** read copies (`internal/gitcopy/readcopy.go`, `internal/server/readcopies.go`): the job every 10 seconds, the follow between two servers, the six steps of "Serving a read" over HTTPS and SSH, a fetch passed to a read copy by a server that has none, the drop after a removal, a move, a deletion or a surplus, the repack after a follow, and `copies[]` of `repo_place`. No new setting, table or column. Beyond the text above as first written: the value -1 of `copies.ready`, without which the purge did not wait for a read copy; the lock `FOR SHARE` on `repos`; and a session of protocol 0 or 1 over SSH goes to the home.

What ran for it: in one test program on both databases, two servers with the follow through a pipe: the rows of dead servers and the surplus; shared and slow follows; the default branch; drafts by name and by id; the removal number, and a removal that waits; a move of the home with the rename of the copy; a restart; a fork with a base; a copy made from a snapshot in MinIO; the repack, and a follow beside it; the three limits of a follow. Most of these were also run with their code taken out, and failed. `internal/gitcopy`, `internal/store` and `internal/server` pass with `-race`, in 12, 30 and 34 minutes on 4 processors; test 13 alone is 23 of the last, and 4 without the detector. Over PostgreSQL, with two or three server processes on one machine: test 13, with 1,000 lands, each fetched from 3 servers at once, in 4 minutes without `-race`, and the draft with each request at another server; clones and pushes through a server with a read copy over HTTPS (without TLS in front) and SSH; a restart of a reader; a move and a killed home; a removal of which no byte stayed on either server; a fetch at a third server, and with the reader killed.

Measured once, on 4 processors that other tests used too (load 1 to 5), with two servers on one machine and a repository of 5,000 files, 301 commits and a pack of 22 MiB, with the pack cache on and a new commit pushed before each round. Times are of 16 clones at once without checkout, and processor time is that of each server with its git programs, without PostgreSQL and MinIO:

| | Wall | Home | Second server |
|---|---|---|---|
| 16 full clones, home alone | 4.5 s | 4.20 s | 0.04 s |
| 16 full clones, 8 at a read copy | 3.7 s | 1.86 s | 1.92 s |
| 16 shallow clones, home alone | 0.4 s | 0.59 s | 0.02 s |
| 16 shallow clones, 8 at a read copy | 0.4 s | 0.31 s | 0.33 s |

A read copy took about half of the work from the home. With the pack cache the total stayed about the same. The clients ran on the same machine, and no network lay between.

Not checked: two machines and a real network, so also the cost of a follow over one; more than one read copy under load; a read copy of a large repository, and how long it takes to make; `tal verify` after faults on a server with a read copy. No week of real use asked for read copies, as step 6 in `quality.md` wants: the project owner asked for the whole plan. They stay off until `read_copies` is set for a repository. A server takes each copy that is wanted while it has the disk: nothing spreads them. A copy that cannot be made is made again from its start at the next round. While a full repack of a read copy runs, its removal waits.

After a review, the same day, each with a test in one program that failed before: a fetch from a read copy went on after a removal was done, if its client or the server had stood still; a home that lost its role while a follow waited answered with old refs; a follow that broke off left its temporary pack; a follow beside a full repack could lose objects of the copy; and a base with removed text stayed on a read server. A later review ran them with four real servers on one machine, with moves and kills: in 330 s, 866 writes, 3,250 reads of refs and 2,237 clones, and none was wrong. Reads were not checked while a move waited, hidden, for its dead home. The same review filled a disk and removed contents while a client stood still: no removed text was sent afterwards. By reading only: a read copy that lost a pack answers "busy" and is not made again. The copy of a fork that had left the pool loses the old base only at the next round after the removal is done. A home that is only cut off from the database still finishes a running clone after a removal. A new home waits up to 2 seconds for a round or a follow that holds its read copy, and then renames it. Before, it built its copy at once when a round held the read copy, and `TestReadCopyAndHomes` failed then, in 6 of 160 runs with `-race`. A repack, or a follow that waits for a lost home, can hold it longer; the home then builds its copy.
