# Proposal: tests before a land, and a small CI engine

Draft for discussion, 2026-12-27. It belongs to `proposal.md` and starts after step 4 of that plan. Nothing is built, and every size below is a guess.

## Summary

Two parts, and the second is optional.

1. **A check contract in the server.** CI writes a result for a changeset. A branch rule names the results it needs. `land` refuses, or waits, until they are there. With this part alone, a team that has a CI able to clone any git URL can keep it.
2. **A small CI engine, as a removable product.** One queue in the same database, one runner command, one job file. It is for a team with no CI that fits, and for agents that must start a test and read its log over MCP.

The recommendation is to build the first part inside step 5 of the main plan and the second only if the first repositories need it. Existing runners were looked at first; none can be used unchanged at a small cost (see Alternatives).

Terms: a *check* is a named result (`test`: pass) for one changeset. A *run* is one execution of a job by the engine. A *gated branch* has a rule that requires checks.

## Why not only an existing CI

- The main proposal says the server "is not a forge" and that CI is a product on top. That stays true: only the gate has to be in the server, because only the server can refuse a land in the same transaction that moves the branch.
- Existing CI fits only in part. GitHub's runner, Gitea and Forgejo Actions and Woodpecker start from a forge's webhooks or from the forge itself. A team on those keeps its CI only by keeping that forge as a mirror. A CI that takes any git URL and an outside trigger works with part 1 alone.
- An outside CI cannot test a change before it is on a branch or tag, because the git interface refuses other ids. The engine can, because it reads the native store.

## Part 1: the check contract

**Checks.** `check_set(changeset, name, state, description)` records a result; `check_list(changeset, branch)` shows the results and says whether the branch would accept the change, and if not, why. The changeset is given as a native id or a git commit id, never as a branch name, because a branch can move between the test and the report. Both are ordinary tools, so agents, products and CI use the same call. States: pending, pass, fail, error, skipped.

**Who may report.** A token needs the scope `check` and a list of the check names it may set. A branch rule names the check and the reporter it trusts, so an agent cannot pass its own test. The program that reports runs outside the job: if the tested code held the token, it could report a pass.

**The gate.** A rule on a branch has two fields: `required` (check and reporter) and `max_behind` (how many landed changesets old the tested base may be). The gate reads them inside the land transaction. A result is bound to a changeset id, which fixes content and parents, so it never applies to other code. It can only be old, and `max_behind` limits how old.

A stack is tested at its top. Changes below the top that fail alone are not detected.

**Waiting.** `land` on a gated branch stores a request (change, branch, who asked) and answers `waiting` with the missing checks. When the last required check arrives, the server runs the land with the rights the requester has at that moment, and records the requester. No CI program ever needs the right to move a branch. `git push origin HEAD:refs/for/<branch>` does the same, and its message says that the land is waiting. A plain push to a gated branch is accepted only if the new tip already has its checks.

**Events.** One table, one row per branch move, written after the git copy holds the commit. A consumer calls `events(after, limit)` and polls. Ids come from a counter row updated in the same transaction, so that they commit in order; a PostgreSQL sequence does not guarantee that, and a probe lost an event with one. A consumer that was down continues from its last id.

Size: 600 to 700 lines of Go. The main proposal gets one correction from this: required checks are rows that CI writes before the land, not a callback the server makes during it. That needs no outbound call inside a transaction, and works when CI sits behind a firewall.

## Part 2: the engine

```
 agent ── run_start, run_get, run_log ──►┌─────────────┐
                                         │ tal serve   │
 land on a gated branch ────────────────►│ runs table  │── check_set ──► gate
                                         └──────┬──────┘
                                   claim, log, finish (runner calls out)
                                                │
                                         ┌──────▼──────┐
                                         │ tal runner  │── docker or podman
                                         └─────────────┘
```

**Job file.** `.talea/ci.json` in the repository, read from the changeset under test:

```json
{
  "version": 1,
  "jobs": {
    "test": {
      "image": "docker.io/library/golang@sha256:<digest>",
      "run": "go vet ./...\ngo test ./...",
      "branches": ["main"],
      "timeout_minutes": 15
    }
  }
}
```

Jobs are independent and run in parallel. Exit code 0 is a pass; a timeout is a fail. JSON, because Go's standard library reads it. A job runs when a waiting land needs it, after a move of a listed branch, or when someone calls `run_start`. Never on its own for a draft changeset. A job that is required and missing from the file leaves its check missing, so the land stays blocked.

**Runner.** `tal runner` is the same binary. It calls out to the server, so it works behind NAT, and it makes three HTTP calls:

| Call | What it does |
|---|---|
| `claim` | Waits up to 30 seconds for a run and takes it with a lease of 60 seconds |
| `log` | Appends output, renews the lease, and learns whether to stop |
| `finish` | Reports the exit code; the engine writes the check |

A runner that disappears loses its lease and the run is given out once more. A failed job is never repeated by itself.

The source arrives as a tar stream from the native store, unpacked inside the container. The runner host therefore needs no git, handles no file of the tested change, and does not wait for the git copy. The cost: the job has no `.git` directory.

**For agents.** Three tools: `run_start(changeset, job)`, `run_get(run, wait)` and `run_log(run, cursor, match)`. An agent starts a test on a draft, waits, and reads the failing lines in one page, without a clone and without landing.

Size: about 1,300 lines of Go, two tables (`runs`, `run_log`), no new dependency; the runner host needs docker or podman.

## Security

Every run is hostile code, whoever asked for it.

- **One kind of runner, with no credentials.** The server stores no secrets and the job gets no token. Deploy jobs are therefore outside this design.
- **One token per runner**, limited to named repositories, with an expiry and a number of claims that the server enforces. A shared token would turn one escaped container into a permanent false runner that can read every repository it serves.
- **Containers** drop all capabilities, run as a non-root user with limits on memory, processor and processes, and get a network of their own that is removed after the run. The runner executes one job at a time by default. The operator blocks private address ranges with a firewall rule and lists the allowed image registries.
- **Limits per principal**: waiting lands, runs per hour, log size (1 MiB, kept seven days).
- **The job file is protected** by a path rule on gated branches, so a token without that right cannot land a change to it.
- Log text is output of untrusted code. It is returned in a field of its own, marked as data, and never read for the result.

Three limits stay, and should be said aloud. A container shares the kernel, so it is not a boundary against a determined attacker; a sandbox runtime such as gVisor or one-job machines are. A check from the engine is as trustworthy as the runner that ran it. And no gate stops an author who weakens the tests; path rules and review do.

## What people will miss

Accepted for a first version, to be said before anyone is invited: no cache, no artifacts, no service containers (a database beside the tests must start inside the job), no matrix, no dependencies between jobs, no web page, no schedule, no Windows or macOS runner. After a push to `refs/for/<branch>`, git reports success while the land still waits; the result comes from `check_list` or from a second push of the same commit.

Each of these has one condition for adding it, listed in `research/ci.md`. Two parts of the first design were removed on purpose after review:

- **A merge queue.** `max_behind` covers the need at first. Build a queue when a real branch keeps answering that the tested base is too old.
- **Automatic revert of a change that breaks a branch after landing.** The rule in the first design found no culprit when two bad changes landed together, and let a false runner remove any change. Until then a failed run after a land is a check that people and agents can see.

## Alternatives

| Alternative | For | Against |
|---|---|---|
| Part 1 only | Smallest. Every other option needs it. | No runners. Agents cannot start or read a run. |
| Serve the protocol of an existing runner | Maintained runners, Kubernetes, and with Gitea's the GitHub Actions ecosystem. | No runner protocol is a published standard. Gitea's six calls carry a GitHub Actions workflow, so the server would have to implement that model. Woodpecker's agent refuses a server with another protocol version, now 16. |
| Woodpecker unchanged, with an adapter that makes Talea look like a forge | No engine to write. A pipeline syntax that exists. | The adapter's interface has 19 methods, among them login, teams and pull requests, which the server does not have before step 5. It stays possible later, outside the server. |
| Both parts, the engine as a removable product (**proposed**) | Works with an existing CI, and without one. The engine reports like any outside CI, so it can be replaced. | A job format of our own. One more thing to maintain, with a known pull towards caches, a matrix and a web page. |

## Plan

| Step | Built | Shown working |
|---|---|---|
| C1, inside step 5 | Checks, gate, waiting lands, events | An outside script of about 30 lines reads the events, clones, tests and reports. A land without the check waits, and completes when the check arrives. |
| C2, after step 5, if needed | Engine and runner | An agent starts a run on a draft over MCP and reads the failing lines. The runner sits behind NAT. Killing it during a job gives one retry on another runner. |
| C3, as measurements require | A cache first; then what the list above asks for | |

## Decisions

1. **Do the first repositories have a CI that takes a plain git URL and an outside trigger?** If yes, stop after C1 and build no engine.
2. **Checks as rows written by CI**, instead of the callback in the main proposal.
3. **Network for jobs.** With none, a job cannot download its dependencies, and there is no cache. Proposed: outbound access on, private ranges blocked by the operator.
4. **JSON only for the job file**, or YAML as well at the cost of one dependency.

## Not checked

No part was run as a whole. Probed: the lost event on PostgreSQL, and the claim statement on SQLite and PostgreSQL. Not tested: containers, networks, the tar stream, runner tokens with a claim count, and the waiting lands. The survey, the first design and its review are in `research/ci.md`.
