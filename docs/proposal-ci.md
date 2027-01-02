# Proposal: tests before a land, with a very small runner

Draft for discussion, 2026-12-27, rewritten the same day after a review by five agents and corrected after two more read it (`research/proposal-ci-review.md`). It belongs to `proposal.md`, which defines changeset, land, path rule and the native store. `design/checks.md` has the exact design. A *draft* here is a changeset on no branch.

## Summary

The server keeps one table of *checks*: named results, such as `test`, for a changeset. A branch rule names the checks it requires, and a land without them is refused. The same table is the work queue and holds the end of each log, so there is no separate CI engine.

Anything that can make three HTTP calls can run the tests: a CI you already have, a shell script, or `tal runner`, a small command in the same binary.

A throwaway prototype of this shape works: about 340 lines of Go, with the MCP tools and the runner (`research/ci-prototype/`). In it an agent asked for a test of a commit that was on no branch, read the failing line over MCP, was refused, and landed the corrected commit. It is not the product: one repository, SQLite, a stand-in for `land`, no limits.

## How it works

```
 agent, git push ── land ──► refused: "test" missing ──► marks it requested
                                                             │
        ┌────────────────────────────────────────────────────┘
        ▼
 ┌──────────────┐   claim   ┌──────────────────────────────────┐
 │ checks table │◄──────────│ tal runner, a script, or your CI │
 │              │    tar    │ behind NAT is fine: it calls out │
 │              │──────────►│                                  │
 │              │◄──────────│                                  │
 └──────┬───────┘ check_set └──────────────────────────────────┘
        ▼
 land again ──► the gate sees `pass` ──► the branch moves
```

**Two tools**, for agents, other programs and CI alike:

- `check_set(repo, changeset_id, name, state, output)`. `requested` asks for a check, and changes nothing if it is queued, running or passed; a failed one runs again. `pass` and `fail` report it, with the last 20 KiB of the log.
- `check_list(repo, rev, ref, wait_s)` returns the results, the log ends, and what the branch still needs.

**Two calls for a runner**, over plain HTTP: `claim` hands out the oldest requested check, and the server's ordinary archive route streams the files of a changeset as a tar, drafts included. The runner needs no git and no access to the git copy.

**The gate.** Only `pass` opens it. It is read in the transaction that moves the branch, whichever way the branch is moved: `land`, a push, or the branch tool. A branch with required checks is always a protected one.

**Nothing waits inside the server.** A refused `land` names the missing checks and marks them requested. The caller waits with `check_list` and lands again. A push, to the branch or to `refs/for/<branch>`, behaves the same: the first is refused, but the server keeps its changesets as drafts and starts the tests; a second push of the same commits lands.

**What a pass means.** It belongs to one changeset. In a stack or a push of several commits only the top one needs it, so those below may be untested. When the branch has moved, a land rebases the change, and there are two cases:

- **Every changed file is the same after the rebase.** The pass of the original counts. But the other files have moved on, so the code that lands may never have been tested as a whole, and two changes that each pass can break the branch together. Proposed answer: after such a land the server requests the check for the new tip, if a runner did it before, so a break shows. It does not repair it. A branch rule can also demand a pass on the exact result.
- **The server had to merge the contents of a file.** The pass of the original does not count. The land is refused, the merged result is kept as a draft, and the check is requested for it. So a merged file never reaches such a branch untested.

**The runner.** The operator starts one per check:

```
tal runner test 15 docker run --rm -i … sh -c 'tar x && sh ./ci.sh'
```

It claims `test`, pipes the tar into the command, and reports the exit code and the end of the output; 15 is the time limit in minutes. The repository supplies the script. Docker, podman, a sandbox, or `ssh` to another machine are all just a different command. If a runner dies, the check is handed out once more after its time limit; a second loss is a fail.

## Using a CI you already have

GitHub, GitLab and Gitea can start a workflow through their API with text inputs. A small repository holding one workflow is enough: it receives a changeset id, fetches the tar in a job that holds a token for reading, and runs the tests in another job without a token. The code itself is not mirrored. What is lost is their automatic start on a push. `tal runner` replaces it: its command is a small script that starts the workflow, waits for its end, and exits with 0 or 1. The runner then reports the result. This was read in their documentation and not tried.

## Security

Every tested change is hostile code, whoever wrote it.

- **Who may report.** A token lists the check names it may set, and a claimed check can be reported only by the token that claimed it. No agent token lists any, so an agent cannot pass its own test. The tested code never sees the token.
- **Who may ask.** Asking for a check runs code on your machines, so `check_set` with `requested` needs a right of its own, off by default. A refused `land` or push needs only the right to land on that branch, and asks only for its checks; so whoever may land can run code there.
- **One token per runner**, for named repositories and checks, with an expiry. A stolen one can still pass every check it names and read those repositories until it expires. The token stays with the runner. A machine that is used for one job never gets it.
- **The container is the operator's.** The documentation must give one safe command: no capabilities, no new privileges, not root, a read-only root, limits on memory, processor, processes and disk. A script outside the container must hold the time limit and end the container, because a container outlives a runner that dies, and tested code can ignore a limit inside it.
- **Network off by default.** Turn it on only after blocking private and link-local addresses, which include the cloud metadata service, and the runner's own host.
- **A limit per caller** on open requests.
- **Log text is untrusted data** in its own field. An agent may still obey what it reads there; the gate and its token's rights limit the damage.

Three limits remain. A container shares the kernel, so it does not stop a determined attacker; a sandbox such as gVisor or one-job machines do. A pass is as trustworthy as the machine that reported it. And an author can weaken the tests: by editing the script, which a path rule and review answer, or by building on an old base with a weaker one, which the re-test of the new tip shows, and which a rule that demands the exact result prevents.

## What you do not get

Full logs and history of earlier runs, live output, cancelling, caches, artifacts, secrets for jobs, a matrix, dependencies between jobs, schedules and a web page. The image and the time limit live with the runner and not in the repository, so a new check needs the operator. Tests that need the internet need the network switched on.

Not included: a merge queue, and automatic revert. `design/merging.md` shows how a queue uses these calls.

## Alternatives

| Alternative | For | Against |
|---|---|---|
| A general job runner beside the server, such as Dagu (Go, GPL-3.0) | Workers that call out, MCP tools, history, a web page. It ran with the prototype in a 16-line job file. Works with this proposal at any time. | A 226 MB binary, state in files, and logs under its own accounts. |
| An engine with a job file, a run history and its own container handling (the previous version of this proposal) | Jobs are versioned with the code. Full logs, live output. | About 1,300 lines by a first guess; comparable parts of Woodpecker are about 4,600. A job format of our own, which pulls towards caches, a matrix and a web page. |
| Serve the protocol of an existing runner | Maintained runners. An unchanged Gitea runner accepted jobs from a 66-line stand-in server. | None of the seven surveyed has a published, versioned protocol, so an update can break it. |
| Dagger inside the server | Pipelines as code in eight languages, caching, parallel steps, the same run on a laptop and in CI. | It runs tests; it does not decide whether a branch may move, so the checks and the gate are needed anyway. Its engine is a privileged container. Better as the command of a runner: `tar x && dagger call test --source=.` needs no change here. Not tried. |
| Only the checks and the gate, no runner | Two fewer calls and one command less. | Without `claim`, a CI must find open requests with `check_list` or the events, and two runners can take the same one. |

## Plan

It is part of step 5 of the main plan. If the main plan falls back to plain git repositories, all of this stays, and the server writes the tar from git's objects (`design/fallback.md`).

| Built | Shown working |
|---|---|
| The table, two tools, the gate, two runner calls, `tal runner`, limits, SQLite and PostgreSQL | An agent's land is refused, tested on a runner behind NAT, and lands. Killing the runner moves the job to another one. |

There is no size estimate. The prototype's 340 lines are a lower bound: tests, limits, token expiry and PostgreSQL come on top.

## Decisions

Now, because it shapes the main proposal:

1. **Checks are rows that CI writes before the land**, not a callback from the server. `proposal.md` already assumes this.
2. **A land without its checks is refused, and the caller lands again.** The alternative is that the server waits and lands by itself: easier for people, but it needs stored requests, delayed actions with someone else's rights, and rules for every way a wait can end.

After the decision point at step 3:

3. **Which first repositories cannot use the CI they have?** If there are none, `tal runner` can be left out; the two calls stay.
4. **Isolation and network** for runners: plain containers or a sandbox, and whether any job needs the internet.

## Not checked

The prototype ran on one machine, so NAT was not tested, nor PostgreSQL, podman, gVisor, large trees or many runners. The re-test of a new branch tip, the marking of missing checks by `land`, the refused first push that keeps its changesets, and the rule that asking again does not undo a pass are not in the prototype; it does undo a pass. Later probes ran most of this on SQLite and PostgreSQL. `design/checks.md` lists what they covered; the refused push was not among them.
