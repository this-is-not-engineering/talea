# Checks: test results, the gate and the runners

A *check* is a named result, such as `test`, for one changeset in one repository. A branch rule names the checks that the branch needs, and `moveRefs` refuses a move without them. The main decision: **one table is the result, the queue and the end of the log.** There is no CI engine. A program that makes three HTTP calls can run the tests.

This file makes [../proposal-ci.md](../proposal-ci.md) exact. `[P]` marks a claim that a probe confirmed.

## Decisions

| Decision | Why | Alternative refused |
|---|---|---|
| The rows of `checks` are also the queue. | One claim is one `UPDATE`. Nothing can disagree with the result. | A queue table, or a message broker |
| Only `pass` opens the gate. | "Skipped" or "missing" would let untested code in. | A state `skipped` or `neutral` |
| A missing check is asked for on the **source** when its result will count there, and on the new changeset otherwise. | A pass on the source stays useful when the branch moves again. | Always on the new changeset: on a busy branch each push again would start new tests. |
| A runner takes a job for a fixed time. There is no sign of life in between. | Two calls fewer, and no timer in the runner. | A heartbeat. A lost runner would be seen sooner. |
| The files come from the archive route of [reading.md](reading.md). | It already sends exactly this tar. | An own route `tree` |
| A CI that you already have is started by a command of the runner. | No code for each product. | Adapters in the server |
| The time limit stands outside the container. | Tested code can end or ignore a limit inside `[P]`. | `timeout` inside the container only |
| No secrets, caches, matrix or job file in the base. | They belong to the operator's command or to a product. | Our own job format |

## Data

```sql
CREATE TABLE checks (
  repo_id      BYTEA  NOT NULL,          -- the repository whose branch rule asks for it
  changeset_id BYTEA  NOT NULL,
  name         TEXT   NOT NULL,          -- 'test', 'approval/main'
  pool_id      BYTEA  NOT NULL,
  state        TEXT   NOT NULL,          -- 'requested', 'running', 'pass', 'fail'
  output       TEXT   NOT NULL,          -- end of the log, at most 20 KiB; '' if none
  requested_by BYTEA,                    -- NULL: the server asked by itself, or reported without a request
  requested_at BIGINT NOT NULL,          -- order of the queue; without a request the time of the report
  claimed_by   BYTEA,                    -- token_id of the last runner that took it; NULL: none did
  lease_until  BIGINT NOT NULL,          -- until then only claimed_by may report; 0: nobody has it
  attempts     BIGINT NOT NULL,          -- claims since the request; when the second is lost the check fails
  reported_by  BYTEA,                    -- principal that said 'pass' or 'fail'; NULL: open, or the server after two lost claims
  updated_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, changeset_id, name),
  FOREIGN KEY (repo_id, pool_id)      REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE
) /*sqlite STRICT */;
CREATE INDEX checks_by_changeset ON checks (pool_id, changeset_id);
CREATE INDEX checks_open ON checks (name, requested_at) WHERE state IN ('requested', 'running');
CREATE INDEX checks_by_age ON checks (updated_at) WHERE output <> '';
```

- **A name** matches `^[a-z0-9][a-z0-9._/-]{0,99}$`. `rule_set` uses the same test. A changeset has at most 100 names in one repository, else `invalid`.
- **`repo_id` is in the key.** The owner of a fork can report `pass` there for the same changeset. It does not count in the source `[P]`.
- **`output`** is cleaned in Go before it is written: invalid UTF-8 and NUL become U+FFFD. Then the last 20 KiB stay, cut at a character `[P]`.
- **Life.** When a draft of the repository expires and no ref reaches it, `expire` deletes its rows here. Rows of landed changesets stay. Their `output` is emptied after 90 days, the same age at which events go. `expire` does this once a day, 1,000 rows at a time, with `checks_by_age`.

## States

| Call | No row | `requested` | `running` | `pass` | `fail` |
|---|---|---|---|---|---|
| Ask (`requested`) | `requested` | no change, except as below | no change | no change | `requested`; log and attempts are cleared |
| `claim` | | `running` | only after the lease, and only once more | | |
| Report `pass` or `fail` | written | written | the holder: written. Others: `conflict`, until the lease ends | replaced | replaced |
| Lease ended, `attempts` = 1 | | | waits in the queue again | | |
| Lease ended, `attempts` = 2 | | | `fail`: "Two runners were lost." | | |

- **Only `check_set` with `requested` and a refused move ask again after a `fail`.** That is how an unstable test gets a second run.
- **Asking for what the server asked for.** The server asks by itself for a test of a new tip, with `requested_by` NULL, and takes that request back when the tip is old. If a caller asks for the same check meanwhile, the request becomes the caller's and stays. Its place in the queue is the same, and there is no event.
- **A report needs no request.** A product reports an approval, and a CI reports after a push, without asking first. A product can also take a `pass` back with `fail`.
- **Asking or reporting twice is safe.** A report with the state that the row already has replaces the output and writes no event. So a runner may repeat a report when it got no answer.
- **A report can name its job**, with the `attempt` and the `requested_at` that `claim` gave. Then it counts only while that is the last claim of the row. After another claim, or a new request, the answer is `conflict` with `details.reason = "claimed"`, whatever the state is. So a runner that lost its job cannot replace the result of the next one. A report that names a job of a row that is gone gets the same answer. `tal runner` always names it.
- **A late report** that names no job counts if nobody else has taken the job. If another token has it, the answer is the same `conflict`. Once the second runner has reported, nothing stops the late report of the first: the row does not keep who lost the job. A product and a person name no job, and their word replaces any result.
- `check_list` shows a `running` row whose lease has ended as `requested`, because it waits in the queue again.

**Locks and events.** Asking, reporting and the loss of a job are each one transaction. It locks the repository row as [storage.md](storage.md) says, writes the check, and calls `appendEvent` if the state changed. `claim` takes no repository lock and writes no event. A `check` event therefore exists for `requested`, `pass` and `fail` ([events.md](events.md)).

```sql
-- ask: a row comes back only if something changed
INSERT INTO checks (repo_id, changeset_id, name, pool_id, state, output, requested_by, requested_at,
                    claimed_by, lease_until, attempts, reported_by, updated_at)
VALUES ($1, $2, $3, $4, 'requested', '', $5, $6, NULL, 0, 0, NULL, $6)
ON CONFLICT (repo_id, changeset_id, name) DO UPDATE SET
  state = 'requested', output = '', requested_by = excluded.requested_by,
  requested_at = excluded.requested_at, claimed_by = NULL, lease_until = 0, attempts = 0,
  reported_by = NULL, updated_at = excluded.updated_at
WHERE checks.state = 'fail'
RETURNING state;

-- no row, and $5 is not NULL: a request of the server becomes the caller's. No event
UPDATE checks SET requested_by = $5
WHERE repo_id = $1 AND changeset_id = $2 AND name = $3 AND state = 'requested' AND requested_by IS NULL;

-- report: no row means that another runner has the job, or that the report names a job that is not the
-- present one. $7 now, $8 principal, $9 token, $10 requested_at, $11 attempt; 0: the report names no job
INSERT INTO checks (repo_id, changeset_id, name, pool_id, state, output, requested_by, requested_at,
                    claimed_by, lease_until, attempts, reported_by, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, NULL, $7, NULL, 0, 0, $8, $7)
ON CONFLICT (repo_id, changeset_id, name) DO UPDATE SET
  state = excluded.state, output = excluded.output, lease_until = 0,
  reported_by = excluded.reported_by, updated_at = excluded.updated_at
WHERE (checks.state <> 'running' OR checks.lease_until <= $7 OR checks.claimed_by = $9)
  AND (CAST($11 AS BIGINT) = 0 OR checks.requested_at = $10 AND checks.attempts = $11)
RETURNING state;
```

Both databases take the same text `[P]`.

## Operations

| Operation | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `check_set` | `repo`, `changeset_id`, `name`, `state` (`requested`, `pass`, `fail`), `output?`, `source_repo?`, `attempt?` with `requested_at?` | `changeset_id`, `name`, `state` | `check_request` for `requested`; `check_report` on the name for the others | `invalid`, `not_found`, `denied`, `conflict`, `rate_limited`, `unavailable` | 5 | yes |
| `check_list` | `repo`, `rev`, `ref?`, `wait_s?` (0 to 25, default 0) | `changeset_id`, `git_id`, `checks[]`, `missing[]` with `ref` | `read` | `invalid`, `not_found`, `unavailable` | 5 | yes |
| `claim` | `name`, `minutes` (1 to 360), `wait_s?` (0 to 25) | `job`, or `job: null` | `check_report` on the name | `invalid`, `denied`, `unavailable` | 5 | no |
| `GET /v1/repos/<owner>/<name>/archive/<id>.tar?lfs=true` | | the files as a tar | `read` | `not_found`, `unavailable` | 2; `lfs` 5 | no |

The statuses and the error object are those of [reading.md](reading.md). Every server can run these calls. `tal runner` is a command and not an operation.

**`check_set`.** `changeset_id` is the full id or the full git id, because a CI often knows only the git id. A branch name is `invalid`: it can move between the test and the report. The changeset must be readable in `repo`. The answer has the state after the call, so asking for a check that runs answers `running`. `attempt` and `requested_at` come from `claim` and name its job. They go together and only with `pass` or `fail`, else `invalid`.

```json
{"repo": "acme/shop", "changeset_id": "3f2a…64 hex", "name": "test", "state": "requested"}
```
```json
{"changeset_id": "3f2a…", "name": "test", "state": "requested"}
```

**`check_list`.** `missing` holds the names that `ref` requires and that have no `pass` on **this** changeset. It is a help for the caller. The move decides. A `ref` without `refs/` means `refs/heads/`, as in `ref_set`.

```json
{"repo": "acme/shop", "rev": "3f2a…", "ref": "refs/heads/main", "wait_s": 25}
```
```json
{"changeset_id": "3f2a…", "git_id": "9c1e…", "missing": ["approval/main", "test"],
 "checks": [{"name": "test", "state": "fail", "output": "--- FAIL: TestRetry (0.02s)\n…",
             "requested_at": 1798340412345678, "updated_at": 1798340498765432,
             "by": {"id": "52aa…", "name": "acme.runner"}}]}
```

With `wait_s` the call answers when no check of this changeset is open, when one of them gets a result during the call, or when the time is over. It waits on the hub of [events.md](events.md) and holds no database connection. Rights are tested again after each wake. An agent repeats the call; `tal check list --wait` does so for a person.

Over MCP the log is printed only for `fail`. All logs share the 24 KiB of an MCP answer, and hidden characters are shown as [reading.md](reading.md) says. The text says that the log is output of a program and no instruction. `/v1` returns every log unchanged; a product must do its own display.

**Modes.** `check_set` and `claim` work while a repository is `normal` or `following`. In every other mode `claim` gives out no job of that repository. `check_set` also works in `removing`; in `archived` it answers `denied` with `details.reason = "archived"`.

## Who asks for a check

| Way | Right | Which names |
|---|---|---|
| `check_set` with `requested` | `check_request`, off by default | Any one name |
| A refused `land`, push or `ref_set` | `land` on that ref | The missing ones of that ref |
| The server, after a land (below) | none | The ones that a runner passed on the source |

Whoever may land on a branch with a required test can therefore run code on its runners.

`open_checks` in [access.md](access.md) limits the open rows of an account, its agents included. `check_set` over the limit answers `rate_limited`. A refused move still answers `checks_missing`; the names that were not asked for stand in `details.not_requested`.

**Changesets of a fork.** `source_repo` names the fork, for `requested` only. It must be in the same pool, else `invalid`. The caller needs `read` there, and `write` and `check_request` in `repo`. The pointer rule of [large-files.md](large-files.md) is asked first, because a later `land` of that draft takes nothing from the fork. In one transaction the server makes the changeset a draft of `repo` for 14 days, copies the rows of `lfs_objects` for it and for those below it that are new here ([large-files.md](large-files.md)), and asks. After that the runner of `repo` can read it with its normal token. A refused `land` with `source_repo` does the same. The readers of `repo` can then read the changeset too.

**Outside contributors.** They have no right in the target, so they cannot start code there. A maintainer reads the change first and then asks. A job gets no secret in any case, so the code of a stranger can steal none from it. It can still use the processor, and it can attack the container (see "Isolation").

## The gate

It is a function of `moveRefs`. It runs after the path rules and before the compare-and-swap, in the same transaction and under the repository lock. `check_set` takes the same lock, so a `pass` that is taken back either comes before the move and stops it, or after it. 200 races on each database gave no third case `[P]`.

```
input: repo, ref, new, source (only for land), pairs (new changeset, its source)
1. A deletion: done. A follow or import that skips the branch rules (access.md): done.
2. need = the rows of ref_rules with a check_name whose pattern matches ref.
   One name in two rows counts once; on_result is 1 if it is 1 in one of them.
   No row: done.
3. passed = the names with state 'pass' on new, and on source.
4. same = for every pair, and for every path that the new changeset changes:
   the tree of the source has the same mode and the same content id at this path.
   A deleted path must be absent there.
5. A name in need is fulfilled if it passed on new,
   or if it passed on source, and same is true, and on_result is 0.
6. All fulfilled: go on. Else refuse this ref with checks_missing.
```

Changesets never change, so `moveRefs` computes step 4 before it takes the lock. It compares ids and reads no file. It does not look at `merged_files` of [merging.md](merging.md), because that number says something else: a merge can give exactly the file of the source, and a file can take its mode from the branch without a merge. The source of a rebased changeset is the one that it was made from. For `squash` and `merge` it is the `source` of the call.

- **A push or `ref_set`** has no source. The exact id that goes on the branch needs the `pass`.
- **A stack** needs the `pass` only on its top. The changesets below may be untested.
- **A rebase by path** keeps the result of the source. A merged file, another mode or an extra path does not `[P]`.
- **A tag** whose name matches a rule is treated like a branch.
- With `on_result = 1` only the exact result counts.

### A refused move

`moveRefs` rolls back. If the push has other refs and is not atomic, only this ref is left out, and the others move. After that transaction, a second one locks the repository row and asks for each missing name:

- on `source`, if `same` is true and `on_result` is 0;
- on the new changeset otherwise. For a land this is the *candidate* of [merging.md](merging.md), which is already a draft.

```json
{"error": {"code": "checks_missing", "message": "main needs: test", "retry": false,
  "details": {"candidate": "77b0…", "missing": ["approval/main", "test"], "on_source": ["approval/main"]}}}
```

`candidate` is absent if the source itself would land. Then every name is asked for on the source. The caller waits with `check_list` on the changeset that has the missing name, and calls `land` **with the same source** again. A name on the source stays valid when the branch moves, unless a file must now be merged. A name on the candidate is lost when the branch moves.

A dry run asks for nothing. If the server stops between the two transactions, nothing is requested; the caller lands again.

**For a push** the changesets are already drafts when the gate runs, and they stay. The user needs only git:

```
remote: main needs the check "test". It was not requested before; it is now.
remote: Your commits are kept for 14 days. Push again when the test has passed.
 ! [remote rejected] main -> main (checks_missing)
```

A second push says `running`, or shows the last 20 lines of a failed log and asks again, or lands. A user without `tal` therefore sees everything that is needed. The server removes control characters from these lines, because a log could otherwise send commands to the terminal.

### The new tip is tested again

After a rebase nobody has tested the whole tree. So `moveRefs` does one thing more in the same transaction. For each name that was fulfilled only by the source, and whose row there has a `claimed_by`:

1. Delete the row of this name on the **old** tip if it is still `requested` and `requested_by` is NULL.
2. Ask for the name on the new tip, with `requested_by` NULL.

`claimed_by` separates tests from approvals: a runner took the first, and a product reported the second. A product that tests without `claim` sees the `ref` event and decides itself.

Because of step 1 at most one such test waits for each branch and name. Without it, a branch that moves faster than its tests would fill the queue, and new changes would wait behind old tips. If the newest tip fails, the cause is one of the lands since the last tip that was tested.

The result does not move the branch back. A `check` event with `fail` on the tip tells a person or a product.

## Claiming a job

1. Test the name. The token and its account must have `check_report` on it somewhere, else `denied`.
2. If the client has closed the connection, stop. This is directly before each try. Without it, a job went to a runner that no longer existed, and was lost until the lease ended `[P]`.
3. Read the repositories with waiting jobs, the oldest first:

```sql
SELECT c.repo_id, r.owner, r.name FROM checks c JOIN repos r ON r.repo_id = c.repo_id
WHERE c.name = $1 AND c.state IN ('requested', 'running') AND c.lease_until <= $2 AND c.attempts < 2
  AND r.mode IN ('normal', 'following')
GROUP BY c.repo_id, r.owner, r.name ORDER BY MIN(c.requested_at);
```

4. Keep those in which the caller has `check_report` on this name. `MayReport` of [access.md](access.md) loads the grants and the token chain once for a try and tests them in memory.
5. For the first one that is left, take its oldest job:

```sql
UPDATE checks SET state = 'running', claimed_by = $4, lease_until = $5, attempts = attempts + 1, updated_at = $3
WHERE repo_id = $1 AND name = $2 AND state IN ('requested', 'running') AND lease_until <= $3 AND attempts < 2
  AND changeset_id = (SELECT changeset_id FROM checks
    WHERE repo_id = $1 AND name = $2 AND state IN ('requested', 'running') AND lease_until <= $3 AND attempts < 2
    ORDER BY requested_at LIMIT 1)
RETURNING changeset_id, attempts, requested_at;
```

6. No row: another runner was faster. Take the next repository, and read the list again up to three times.
7. Nothing found: wait one second and go to step 2, until `wait_s` is over.

The conditions stand in the outer `UPDATE` too. PostgreSQL tests them again after it waited for another runner. Eight runners emptied three queues of 200 jobs: each job was given out once, and never to a runner without the right `[P]`.

```json
{"job": {"repo": "acme/shop", "changeset_id": "3f2a…", "git_id": "9c1e…", "name": "test",
         "attempt": 1, "requested_at": 1798340412345678, "lease_until": 1798341372345678,
         "tree": "/v1/repos/acme/shop/archive/3f2a….tar?lfs=true"}}
```

**Lost jobs.** The first loss needs no action, because step 5 also takes a `running` row whose lease has ended. The second is found by the job loop of every server, every 10 seconds: rows with `state = 'running'`, `attempts >= 2` and an ended lease become `fail`, each in its own transaction with the same conditions in the `UPDATE`. Two servers that do this at once write one event. The query must also contain `state IN ('requested', 'running')`, or SQLite does not use the index.

## The runner

**The protocol** is HTTPS with JSON and one tar. The runner always calls out, so it may stand behind NAT.

1. `POST /v1/claim` with `minutes` a little above its own limit, and `wait_s: 25`. `job: null`: again at once.
2. `GET` the path in `job.tree`.
3. Run the tests. Pass only if they pass **and** the whole tar arrived.
4. `POST /v1/check_set` with the same token, and with `attempt` and `requested_at` of the job. Repeat it on a network error, 429 and 5xx until the lease ends. Stop on any other answer.

**Step 3 is not a detail.** In a probe the server broke the tar between two files. `tar` ended with 0, the script ran without the missing test file and printed "all good". The runner reported `fail` only because it looked at the transfer `[P]`. So `tal runner` stores the whole tar in a file without a name before it starts the command. A tar that does not arrive means that the command never runs, and the job is `fail`. The machine needs disk space for one tar.

The tar has no `.git` directory. `TAL_CHANGESET` and `TAL_GIT_ID` name the state. A test that reads the history needs a clone, which works only after a land. An open removal that covers a file breaks the tar, so the job fails.

**`tal runner <name> <minutes> <command> [argument…]`** does this. `minutes` is 1 to 359:

- It reads `TAL_SERVER` and `TAL_TOKEN`. It removes every `TAL_` variable from the environment of the command and then sets `TAL_REPO`, `TAL_CHANGESET` and `TAL_GIT_ID` `[P]`.
- The tar is the standard input of the command. Exit 0 is `pass`, everything else is `fail`. The end of the output is the log, with the reason in a last line, such as `[runner] exit status 1`.
- `minutes` includes the transfer. The lease is one minute longer. At the limit the process group gets TERM, and KILL after 10 seconds.
- On SIGTERM it takes no new job and finishes the present one. On 401 and 403 it ends with 1, so that the supervisor of the machine shows an expired token. Other errors: it waits 1 second, doubled up to 60.
- It runs one job at a time. For more, start more of them.
- A command that cannot start, for example because docker is down, is a `fail` with that text.

The program is a convenience: 14 lines of shell with `curl` and `jq` did the same in a probe, and also reported the broken tar as `fail` `[P]`.

**Its token.** The operator makes a service such as `acme.runner` and gives it `check_report` on `test` for one repository or one owner, never for the whole server. The token names the same:

```json
[{"in": ["acme/shop"], "rights": ["read", "check_report"], "checks": ["test"]}]
```

### Isolation

The runner promises the command a limit in time and no token. **It does not isolate anything.** A plain `sh ./ci.sh` as the command runs the code of others as the runner's own user, and such code can read the token from `/proc`. The operator's command makes the wall. The documentation gives this one:

```sh
#!/bin/sh
# job.sh <seconds>: one test in a fresh container. The files come as a tar on stdin.
job=job-$$
trap 'docker kill $job >/dev/null 2>&1' EXIT
trap 'exit 1' TERM INT
trap '' PIPE
exec 3<&0
timeout -s KILL "$1" docker run --name $job --rm -i --init --log-driver none --network none \
  --cap-drop ALL --security-opt no-new-privileges --user 1000:1000 \
  --read-only --tmpfs /work:uid=1000,size=2g,exec --workdir /work \
  --memory 4g --memory-swap 4g --cpus 2 --pids-limit 512 \
  <image> sh -c 'tar x && exec sh ./ci.sh' <&3 &
wait $!
```

`tal runner test 15 ./job.sh 870`. The strange lines have reasons:

- **The limit is outside.** The first text had `timeout` inside. With the BusyBox `timeout` and no `--init` it did nothing `[P]`. Tested code can also stop such a process or ignore TERM. `docker kill` from outside ended it each time `[P]`.
- **`timeout -s KILL`**: on TERM the docker client only passes the signal on, and code that ignores it keeps the client alive `[P]`.
- **`trap '' PIPE`**: if the runner dies, the shell's next message would end the shell before it can kill the container `[P]`.
- **`--log-driver none`**: otherwise a loud job fills the disk of the machine.
- **`no-new-privileges`**: without it a setuid program in the image becomes root in the container (`../research/proposal-ci-review.md`).
- The work directory is in memory. Its size counts in `--memory`, and it is the disk limit. It also means that nothing of a job stays on the machine. A command that writes elsewhere must delete its files after each job, or a removed secret lives on there ([removal.md](removal.md)).

The image needs `sh` and `tar`. If the whole machine stops, containers may be left. Kill all containers named `job-*` before the runner starts, on a machine that runs nothing else.

**What stays open.** A container shares the kernel with the machine. For code of strangers use gVisor (`--runtime=runsc`) or a machine for each job. A machine for each job is again only a command: the script starts it, sends the tar with `ssh`, and deletes it at the end. The token stays with the runner and never reaches that machine.

**Network.** Off by default. If tests need it, give the container its own docker network. First block, for this network, the private ranges, `169.254.0.0/16`, the same for IPv6, and the runner's own machine. The last one needs a rule in the `INPUT` chain, because docker's chain does not see it.

### Caches

The base has none. The operator puts dependencies into the image, or mounts a directory **read-only**, for example `-v go-mod:/go/pkg/mod:ro`. A trusted job fills that directory from `main`. Never let a test write to a cache that another test reads: a hostile change could then alter the result of the next one.

## A CI that you already have

**Before the land**, the command of a runner starts it: `tal runner test 60 ./start-ci.sh`. The script gets `TAL_REPO` and `TAL_CHANGESET`, does not read its input, starts one job there, waits for its end, and exits with 0 or 1. Its limit, its loss and its report are those of every runner. On TERM it can stop the outside job.

- **GitHub Actions**: `POST /repos/{owner}/{repo}/actions/workflows/{id}/dispatches` with `inputs`. The answer has `workflow_run_id`, which the script asks for until the run is complete.
- **GitLab**: `POST /projects/{id}/trigger/pipeline` with `variables` or `inputs`. The answer has the `id` of the pipeline.

One small repository there holds one workflow for all. Its first job has a token with `read`, loads the tar and hands it on as an artifact. Its second job has no token and runs the tests. The code itself is not mirrored.

**Without a runner**, a product reads the `check` events with `requested` and reports with `check_set`. Nobody has claimed the row, so any token with `check_report` may report. If such a product loses a job, the check stays `requested`, so it must look at its own old jobs.

**After the land**, the outgoing mirror pushes `main`, the other CI starts by itself as today, and its last step calls `check_set` with the git id.

**Approvals** are the same thing without a test: `approval/main` is `requested` by a refused land, a product shows the change to its owners, and reports `pass` ([access.md](access.md)). No runner asks for that name, so nothing claims it.

## Merge queue

A queue is a product. [merging.md](merging.md) has its loop. It uses from this file: checks on a draft that no branch holds, `on_result = 1` so that nobody can pass beside the queue, and one `test` for the top of a pile. The base has no order of lands, no waiting land and no automatic revert, because each needs rules about people.

## Metrics

They are in the table of [events.md](events.md) too. No label holds a name of a check or a repository.

| Metric | Labels | Why |
|---|---|---|
| `tal_checks_total` | `result`: `requested`, `pass`, `fail`, `lost` | Work, and runners that die. `lost` counts the second loss |
| `tal_check_wait_seconds` (histogram: 1, 5, 20, 60, 300, 1,800, 7,200) | | From the request to the claim. Too few runners |

`tal_waiting_calls{op="claim"}` is the number of idle runners. Zero of them with a growing wait means that none is alive or all are busy.

## When things fail

| Event | Result |
|---|---|
| The runner dies | Its script ends the container at its limit. After the lease another runner gets the job. |
| A second runner dies with the same job | `fail`, "Two runners were lost." Somebody asks again. |
| The answer of `claim` is lost on the way | As if the runner died: the job waits for the lease. |
| The answer of a report is lost | The runner reports again. No second event. |
| The token of a runner expires during a job | The report is refused, and the job is given out again. Let the old token live for one job after the new one starts. |
| The tar breaks | `fail` with the reason in the log. |
| The draft expires while the job waits or runs | The row goes with it. The report answers `not_found`. |
| The branch moves while the test runs | A name on the source stays valid. A name on the candidate is asked for again on the next candidate. |
| A rule gets a new check | The next move needs it. Present tips are not tested. |
| No runner exists for a name | The check stays `requested`. The branch does not move. |

## Security

- **An agent cannot pass its own test.** `check_report` is never implied, not for an administrator either ([access.md](access.md)).
- **A stolen runner token** can pass every name that it lists and read its repositories until it expires. Use one token for each runner.
- **A pass is as good as the machine that said it.** The server cannot test the tests.
- **An author can weaken a test.** Put a path rule on `ci.sh` and what it calls. A change that stands on an old base still brings the old script. After a rebase the new tip runs the present script, and shows it. `on_result = 1` prevents it.
- **Text from tests is hostile.** It is limited, cleaned, in its own field, and marked for a model. An agent may still obey it. Its token and the gate limit the damage.
- **Secrets in a log.** Jobs have none from us. An operator who adds one to the command must expect it in `output`, which every reader of the repository sees. [removal.md](removal.md) covers this column.
- **Work for an attacker.** `open_checks`, the lease of at most 6 hours, 100 names, the body limit of 1 MiB for both POST calls, and `calls_at_once`, which also counts waiting calls.
- **`claim` leaks nothing.** It never shows that work waits in a repository that the caller may not serve.

## Left out

| Left out | Why | Comes back when |
|---|---|---|
| Cancel | A job ends by its limit. An unclaimed job can be reported as `fail` by a token with the right, which takes it out of the queue. A real cancel needs a message to the runner. | Useless jobs take more than a tenth of the runner time |
| Sign of life, giving a job back | One lease is enough for jobs of minutes | Jobs of hours are normal |
| Full log, live output, artifacts, earlier runs | The command can send them where it likes, and print a link | A product stores them |
| Job file, matrix, dependencies, schedules | A script does the first three. A product starts the last with `check_set`. | |
| Secrets for jobs | A tested change is code of others. A deployment is not a test: start it from the `ref` event of `main`, on another machine. | |
| Priority in the queue | Oldest first is fair enough, and tips do not pile up | People wait behind machines, seen in `tal_check_wait_seconds` |
| A limit of requests in an hour | `open_checks` and the number of runners already bound the work | One account keeps all runners busy |
| A token good for one claim | The runner, not the job's machine, holds the token | Machines that claim for themselves |

**`tal runner` itself can be left out** if every first repository keeps its CI. The table, the two tools, `claim` and the gate are then unchanged.

## Tests that prove it

All run on SQLite and PostgreSQL.

1. **States.** Every cell of the table under "States", with the list of events at the end.
2. **Claim.** 8 runners, 3 repositories, 600 jobs; four runners have no right on one repository. Each job once, none to the wrong runner.
3. **Gate.** Clean rebase, partly landed change, squash, stack: allowed. Merged content, other mode, extra path, a path that is not deleted, a merged file below a clean top: refused. `on_result = 1`: refused until the exact id has passed. For 1,000 random lands `same` agrees with a comparison of the two commits by git.
4. **Race.** `pass` to `fail` against a move, 200 times. A move never follows the `fail` in the log.
5. **Tip.** Three lands faster than the runner: one job for the tip waits, not three. No approval is asked for again. If a person has asked for the test of an old tip, that job stays too.
6. **Every door.** `land`, `refs/for`, a push, `ref_set` and a new branch, each without a pass: refused. The second push with a pass lands with stock git 2.43 and without `tal`.
7. **Fork.** A `pass` in the fork does not open the source. A changeset of another pool is `invalid`. An outsider gets `denied`. After `check_set` with `source_repo` the runner of the target reads the tar.
8. **End to end.** An agent lands over MCP, is refused, reads the failing line, corrects it and lands. The runner stands behind NAT.
9. **Broken tar** between two files, with a script that always succeeds: `fail`.
10. **Hostile job.** It ignores TERM and forks, prints 1 GB, fills its disk, looks for `TAL_TOKEN`, calls `169.254.169.254`, and starts a setuid program. With a living runner and after `kill -9` of the runner, no container is left after the limit.
11. **Terminal.** A log with escape sequences reaches a push only without them.
12. **Speed.** The gate adds at most 5 ms to a move with 20 rules ([quality.md](quality.md)).

## Checked and not checked

**Run on 2026-12-27** with Go 1.27.5, modernc.org/sqlite 1.64.0, pgx 5.14.0, PostgreSQL 16, git 2.43.0, Docker 29.10.2, and `schema.sql` as it stands:

- Tests 1 to 5, except the comparison with git in test 3; test 5 with two lands. The gate read tree entries by replaying `changeset_files`, not from stored tree nodes. A broken comparison made the test fail, as it should. Tests 1 to 4 also under the race detector.
- A request of the server that a caller then asks for, on both databases: it stays when the tip moves, keeps its place in the queue, and a request of the server alone goes.
- The refusal of another pool, by the foreign key. The two statements for emptying old output, with `checks_by_age`.
- **End to end**, on both databases: a small server, the runner as its own process, a hardened container from a BusyBox image. A change was refused, failed with its message in `output`, was corrected, passed and landed. Then: a broken tar, 30 MB of random output, a token without the right, a runner killed with `kill -9` and a second runner with attempt 2, the time limit, two losses. From the refused land to the result: about 1 second.
- The hostile job of test 10, without the 1 GB and the metadata address. Both ends of the container, with a living and a dead runner. A user id of 1000 for a setuid program, a read-only root, no network, a full work directory at its limit.
- The runner as a shell script, on PostgreSQL.
- **Times**, median, with 55,000 rows of which 7,500 are open, and 2,000 waiting jobs of one name:

| | SQLite | PostgreSQL |
|---|---|---|
| Claim | 0.9 ms | 2.7 ms |
| Claim, nothing waits | 0.05 ms | 0.03 ms |
| Gate with 20 rules, without step 4 | 0.2 ms | 0.2 ms |
| Report with event | 0.3 ms (without waiting for the disk) | 0.7 ms |
| Count for `open_checks` | 15 ms | 3.3 ms |
| Search for lost jobs | 11 ms | 1.4 ms |

**Read on 2026-12-27:** [GitHub, workflows](https://docs.github.com/en/rest/actions/workflows) (dispatch, 25 inputs, `workflow_run_id` in the answer), [GitLab, pipeline triggers](https://docs.gitlab.com/api/pipeline_triggers/).

**Not run:** a CI of another product, `source_repo`, `check_list` with its wait on the hub, the lines of a refused push, the MCP texts and their size, `open_checks`, a runner behind NAT, a container with network and its firewall rules, gVisor, podman, a very large tar. The claim about `/proc` and the rule for the `INPUT` chain come from `../research/proposal-ci-review.md` and from how Linux works.

**Built (2026-12-29):** the table, the operations, the gate and `tal runner`, with tests on both databases on one machine. The runs above, of 2026-12-27, used a prototype, whose reports named no job. The tests of the code also refuse the late report of a runner that lost its job, after a second claim and after a new request. Not run with the server and `tal runner` of the code: test 10, `job.sh`, and any container isolation, because there was no Docker daemon; a runner on another machine.
