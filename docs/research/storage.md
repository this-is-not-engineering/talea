# Storage

Decided by the project owner on 2026-12-26: metadata lives in SQL tables, not in a key-value store. SQLite, through the port to Go, is the embedded database. PostgreSQL is the database for production.

This replaces items 2 and 3 of `go-ecosystem.md` and section 3 of `design.md`, which chose bbolt first and PostgreSQL much later as one `kv(key, value)` table. Nothing here is built.

## The decision

- **SQL with real tables**: changesets, branch rows and their log, landed rows, origin rows, the maps between native ids and git ids, rules. Not a key-value table inside a SQL database.
- **Embedded: SQLite through `modernc.org/sqlite`** v1.64.0 (2026-12-01). Its package page says "Pure-Go SQLite, no cgo" and lists SQLite 3.54.1 for every supported platform (read on 2026-12-26). The same page reports queries bound by the processor running 1.3 to 2.0 times slower than SQLite compiled from C. The server stays one static binary and builds with `CGO_ENABLED=0`.
- **Production: PostgreSQL through `github.com/jackc/pgx/v5`** v5.14.0 (2026-12-25). It is built in step 1, not in the last step. One test suite runs against both databases.
- **File contents stay outside the database**: local disk by hash first, object storage later.

## Why

- The owner's words: "why not postgres from the start?" and "i'm not that much of a fan of no sql tho", then "use the go port for sqlite".
- Scion keeps changesets as database rows, and its author says "any database would work" (`status.md`).
- SQL gives transactions over several rows. A land can write the rebased changesets, the branch row and the landed row in one transaction. The earlier design avoided transactions over several rows so that a plain key-value store could hold the data; that constraint is gone.
- bbolt allows one server process. SQLite allows one machine. PostgreSQL is what a second server, replication and restore to a point in time need.
- SQLite keeps what bbolt gave: `tal serve` needs no database server, and neither do the tests. The git interface still needs git 2.29 or newer installed on the server.

## What it changes in the design

- The three store methods (`Get`, `InsertIfAbsent`, `Scan`) become SQL statements, kept to what both databases accept.
- Moving a branch is still one insert of `(name, sequence + 1)`. The compare-and-swap is now a primary-key conflict.
- Ids, encodings, the tool list and the git layer do not change.
- The schema is not written yet.

## Options looked at

| Option | Result |
|---|---|
| bbolt, a key-value file in pure Go | Dropped by the owner: not SQL. |
| SQLite through `modernc.org/sqlite` | Chosen for the embedded database. |
| SQLite through `github.com/mattn/go-sqlite3` v1.14.55 | Not chosen: it needs cgo, which ends the static binary. |
| PostgreSQL only | Not chosen: `tal serve` and every test would need a database server. |
| PGlite through `github.com/moriyoshi/pglite-go` | Not chosen. README read on 2026-12-26: PostgreSQL 18 compiled to WebAssembly and run in the process. The data sits in a filesystem in memory and is saved on close or on `Sync`, so a crash loses commits. One connection. No `COPY`, `LISTEN` or `NOTIFY`. The default build needs cgo, and the pure-Go build has a cold compile of about 5 minutes. |
| A real PostgreSQL started as a child process (the `embedded-postgres` kind) | Not a primary store: the server would ship and manage a database binary for each platform. `github.com/fergusstrange/embedded-postgres` v2, README read on 2026-12-27: "Run real PostgreSQL in your tests". The first start downloads PostgreSQL and a supervisor program; it refuses to run as root without a second account; a data directory of another major version is rejected, so an upgrade needs a migration. **Chosen for our tests** of the PostgreSQL backend: each test gets its own database and no container is needed. |
| `libpglite`, a native library built from the PostgreSQL source | Announced as "coming next" with PGlite v0.4 in March 2026. Seen in a search excerpt only; its present state was not checked. |

## Not checked

- No benchmark of any option, and no measurement of SQLite under concurrent writes.
- Whether the same statements run unchanged on both databases. Placeholders and column types differ.
