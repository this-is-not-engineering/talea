# Security

Talea is under construction and has no release. Do not run it on the internet or with data that you cannot lose. Known open faults are in the [build notes](docs/research/build-notes.md).

## Report a fault

**Do not open a public issue for it.** Use the [private report form](https://github.com/this-is-not-engineering/talea/security/advisories/new). If the form is not available, open an issue that only asks for a private channel, without any detail.

Please say:

- the commit you ran, the database (SQLite or PostgreSQL) and the version of git;
- what somebody can do with the fault, and which rights they need for it;
- the steps or a small test that shows it.

Use your own server and test data. Never put real tokens, keys or private code in a report.

We confirm the fault with you, fix it on `main` with a test, and then publish it with credit to you if you want that. There is no fixed time for an answer and no reward.

## What counts

Most of all: reading a repository, or learning that it exists, without the right to; moving a branch around its rules or checks; more rights than a token or an agent has; running a command or reading a file on the server; a push or an import that stops the server for others.

Only the newest commit of `main` gets fixes.
