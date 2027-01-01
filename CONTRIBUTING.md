# Contributing

Thank you for your help. Talea is built in the order of the [plan](docs/proposal.md#plan), so please open an issue before you write anything larger than a small fix. By taking part you accept the [code of conduct](CODE_OF_CONDUCT.md). Report security faults [in private](SECURITY.md).

## Set up

You need Linux, Go 1.27, git 2.43 or newer, git-lfs, the server programs of PostgreSQL 16 or newer and MinIO. The tests start their own PostgreSQL and MinIO. "Try it" in the [README](README.md#try-it) runs a server.

```sh
go install github.com/minio/minio@RELEASE.2025-10-15T17-29-55Z   # once, about 2 minutes: the S3 tests start it
go build ./...
go vet ./...
gofmt -l client cmd internal tools   # must print nothing
go test -timeout 30m ./...
```

The whole suite takes several minutes. While you work, name the package: `go test ./internal/store`. Run `go test -race` on the packages that you changed. The 1 second lock limit of `TestBusyRepository` is only checked without `-race`. After a change to the table of operations, run `go generate ./client`.

## Code

- `docs/design/` is the specification. Read the file of the part that you change; its [index](docs/design/README.md) says which one. If the code must differ from it, change the design in the same pull request.
- A package imports only those above it in the table "Packages and the order of work" of [quality.md](docs/design/quality.md). A test checks this.
- Each fix or feature has a test that fails without it. What touches SQL is tested on SQLite and on PostgreSQL. Do not skip or weaken a test.
- Prefer the smallest change. Ask in an issue before you add a dependency.

## Documents

Write short, plain English sentences. Never write that something works unless you ran it. After a change to `docs/design/schema.sql`, run `docs/design/schema-test/run.sh`.

Files in `docs/research/` record what was thought at the time. Add new ones, but do not rewrite old ones.

## Pull requests

- One subject for each pull request. Say what changes, why, and what you did not test.
- No CI runs here yet, so say which checks you ran.
- You may use AI tools. You answer for the result: read it and test it before you send it.
- Never commit tokens, keys, private addresses or data of real people, also not in tests. Use `example.com`.

Your contribution is under the [Apache License 2.0](LICENSE), as section 5 of the license says.
