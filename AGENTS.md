# Talea

A source-control server in Go for teams where people and AI agents work in the same repositories. The command is `tal`. The code is being written in the order of the steps in `docs/design/quality.md`; a part that has no code yet is design only.

## Where things are

- `docs/proposal.md`: the short version for discussion, with plan, risks and decisions. `docs/proposal-ci.md`: tests before a land.
- `docs/design/README.md`: index of the detailed design, one file per part. **`docs/design/` wins** where documents differ.
- `docs/design/schema.sql`: the one complete schema. The `sql` blocks in the design files are copies of it.
- `docs/research/`: sources, comparisons and reviews. It records what was thought at the time. Do not rewrite it when the design changes.

The design is about 140,000 words. Read the index, then only the file of the part you need.

## Fixed requirements

Set by the project owner. Do not reopen them without being asked.

- Go. Metadata in SQL, never a key-value store: SQLite through `modernc.org/sqlite`, and PostgreSQL, from step 1.
- MCP first. The HTTP API and the `tal` commands come from the same table of operations.
- gRPC only between our own processes, never as a public interface.
- A native store with a git compatibility layer. Git stays the default for people; `tal` is an extra.
- The full product is in scope. The steps are the order of work, not a first version. Do not write "MVP" or "version 1".
- The subject is the server and its protocol. Reviews, issues, a CI engine and web pages are outside it. Do not write what Talea is meant to become or what others should build with it.

## Current decisions

Change them only when asked. The list is at the end of `docs/proposal.md`.

- Git's own programs serve the git side, from a copy that can be rebuilt.
- The native store has a decision point after step 3. `docs/design/fallback.md` is the way back to plain git.

## Working here

- Code: `internal/` and `cmd/tal`, packages as in the table "Packages and the order of work" of `docs/design/quality.md`. A package imports only those above it in that table. Test with `go test ./...`; it needs `git`, the PostgreSQL programs and MinIO, and starts its own PostgreSQL and MinIO.
- To change the design, use the skill `change-design`. One decision usually stands in several files.
- After a change to `schema.sql` or to the rules for `tal verify`: `docs/design/schema-test/run.sh`. It starts its own PostgreSQL and takes about 70 seconds.
- Save research as a file in `docs/research/` and add it to the table in its `README.md`.
- Never write that something works unless it ran. Each design file ends with what was checked and what was not.
- Write short, plain English sentences. No em or en dashes in `docs/design/`.
- Change `main` only through a pull request. Merge only when a person asks for it.
