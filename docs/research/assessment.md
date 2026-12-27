# Assessment

Opinion, not research. Written on 2026-12-26 in answer to three questions from the project owner. The facts it leans on are in `status.md`, `pando.md` and the two source articles.

## Who is speaking

This assessment was written by an AI assistant made by Anthropic, the company that built Scion. It had no inside information: only the public article and outside coverage. It may lean Anthropic's way, so the outside criticism collected in `status.md` was weighed as well.

## Is Scion the perfect approach?

No. It is the right design for one workload: a single huge monorepo, clients that are nearly all agents and always online, and a company that owns every client. Outside that workload several of its choices cost more than they give.

### What holds up anywhere

- Every source-control question can be answered by an API call, so a checkout is optional.
- Changesets are small rows. The cost of a commit follows the size of the change, and there are no packs to maintain.
- Fetch is by object id, which turns scaling into ordinary caching.
- One mechanism computes all derived data.

### What is worth improving

1. **No git face.** Review, search and CI had to be rebuilt around Scion, and the article gives that as the reason it cannot be released. A git compatibility layer is the fix.
2. **Always online.** There is no offline work and no local history rewriting. That suits agents and suits humans less. A git clone gives humans both back.
3. **No merge queue.** Semantic conflicts land on main and are fixed afterwards. That works with Anthropic's token budget and post-merge automation; the article says both are unusual. Landing policy should be pluggable, with an ordinary merge queue as one option.
4. **Changes against the first parent only, and branches discouraged.** Good for trunk-based work in one monorepo. A forge needs real branches, tags and merges.
5. **Read permission by directory.** The article says Scion has it but not how it survives fetch-by-hash through cache tiers. Every candidate design reviewed here leaked at that point (`candidates/review.md`).
6. **Closed.** The ideas are shared; no protocol or specification is. Nobody else can interoperate.
7. **Not novel, and not proven against tuned git.** The data model is Mononoke's. The numbers are self-reported and compared with a worst-case git baseline. Pando shows that the git protocol can carry a similar load.

### Not verifiable from outside

How Scion handles items 3 and 5 internally. They may be solved in ways the article does not describe.

## Best approach for a team with many repositories, monorepos, humans and agents

The recommendation as given: keep git on the outside, put one API service in the middle, and make storage swappable underneath.

1. **Outside: git stays.** Humans keep `git`, editors and existing CI. Most repositories in a large fleet are small, and git is already right for those. A new client for every repository and every person is the cost that sinks a new system.
2. **Middle: one source-control service for all repositories.** Server-side operations by API, MCP first: read a file or directory at a revision, history, diff, blame, create a commit without a clone, land with compare-and-swap, and an event on every ref move. Agents use the API and rarely clone. A forge is a client of this service.
3. **Underneath: storage chosen per repository.** Plain git for small repositories; something that scales for a monorepo that outgrows it.

Rules for humans and agents working together:

- Every agent has its own identity. The committer comes from the token, never from an argument, so history and blame show who acted.
- Nobody pushes straight to main. Humans and agents land through the same path: rebase, policy check, compare-and-swap.
- Permissions are by path and by ref. An agent's token lists the directories it may write and the refs it may move.
- Review is by risk. Humans review intent and sensitive paths; low-risk changes can land on rules alone.
- Text in a repository written by one agent is data to the next agent, never instructions.
- Keep an ordinary merge queue until the landing rate measurably breaks it. Only then move to testing after the merge, with automatic revert.

### How the owner's decision changes it

On 2026-12-26 the owner chose the native Scion-style model with a git compatibility layer, not plain git as storage. The three layers still hold, with two changes: the layer underneath is the native changeset store for every repository, and git becomes a face on the service instead of its storage. Layer 1 is then the compatibility layer.

## Is the Pando approach worth building?

Worth copying as an idea, later. Not worth building first. Pando itself cannot be adopted: it is closed, and only the client patches are public.

Why it is good:

- It scales git without changing what users run. For a mixed team that beats a new system.
- Its two core mechanisms are simple: store each pushed pack as it arrived, and serve stored packs through `packfile-uri` from caches. The server does almost no computation.
- Coordination is per branch only, so pushes to different branches never wait on each other.

Why not first:

- It solves one problem: thousands of concurrent pushes and very large fetch volume on one big repository. A team with many ordinary repositories does not have that problem.
- It requires writing a git protocol server: negotiation, pack validation, compaction. That is most of the work.
- It gives nothing for what forges and agents need most: history, blame and diff by API. Packs are a poor shape for those.
- It gives up a consistent view across branches, makes clients download some objects twice, never garbage collects packs, and works best with a patched git client.

Signs that a repository needs it: pushes slow or failing under concurrent load, servers spending their CPU building packs for fetches, replicas or mirrors falling behind.

## The ideal tool that fits almost every case

Asked on 2026-12-26, after the direction was chosen. In one line: Scion's core, git as an interface instead of a storage format, and the path from one machine to a fleet without changing the model.

It is a source-control server, one binary, with these properties:

1. **A native core.** Changesets, content-addressed file contents and derived data, as in `design.md`. This is what makes every operation an API call, keeps the cost of a commit proportional to the change, and removes repository maintenance.
2. **Two faces on one store.** A git face for humans and existing tools: clone, fetch and push with a stock git client. A native face, MCP first, for agents and for products built on top: read, write and land without a checkout, plus an event on every ref move. Neither face has its own copy of the data.
3. **Many repositories and monorepos alike.** A repository is a set of rows over a shared content store, so creating or forking one costs almost nothing. A monorepo is a large repository read sparsely and lazily.
4. **Cheap, real refs.** Branches, tags and review refs are rows moved by compare-and-swap, one ref at a time. Trunk-based work is then a policy a team chooses, not a limit of the tool.
5. **Landing policy per ref.** Direct move, rebase and land, an ordinary merge queue, or testing after the merge with automatic revert. Humans and agents use the same path.
6. **Identity and permission inside the tool.** Every write carries a verified principal. Rules are by path and by ref. Read permission is designed for fetch-by-hash from the start, not added afterwards.
7. **Growth by swapping backends.** An embedded store on one machine, then PostgreSQL, then a distributed database; local disk, then object storage; cache tiers that answer the same object requests. Ids, protocol and clients do not change.
8. **Open.** A published, versioned protocol and a client library, so that others can build on it and interoperate.

What it is not: a forge. Review, issues, CI and a web interface are products built on it. It is also not peer to peer: there is always a server.

Where it does not fit:

- Work with no server at all, such as exchanging patches by mail or between unrelated hosts. Git alone is better there.
- A small personal project. Git alone is simpler.
- Large binary assets with file locking, as in game development, unless locking and chunked storage are added.

The risk in this ideal is the second point. Two faces on one store is more than either Scion or Pando built, and it is where identifiers, fidelity of imported history and verified identity get hard. Mononoke shows it can be done. The discipline that keeps it one tool is that the core stays small (changesets, derived data, refs) and each face is a translation, never a second store.

## How close this is to Mononoke, and what would improve it

Asked on 2026-12-26, after the proposal was merged. On 2026-12-27 three agents checked the first version of this section: one against Mononoke's source (`facebook/sapling` at commit `43c10c9`, directory `eden/mononoke`), one with probes on git 2.43.0, and one arguing against it. This is the corrected text. Between them they raised 9 major and 24 minor findings, several of them the same point seen twice (`improvements-check.md`). Nothing native exists, so nothing here ran against Talea.

The model is Mononoke's, reached through Scion. No Mononoke code is used: it is Rust under GPL-2.0, not supported outside Meta, and its open build leaves out the service API.

Taken from Mononoke:

- The changeset has the shape of a Bonsai changeset: parents, the commit header, and a map from path to file change.
- Trees, history and blame are derived data, computed from changesets and computable again.
- Landing follows pushrebase: rebase by path, refuse when both sides touched a path, move the branch by compare-and-swap. The test differs. Talea compares the tree entry at each changed path in the old and the new parent tree. Mononoke intersects the two sets of changed paths, with a prefix rule, and reads no tree. Mononoke retries the move up to 100 times; Talea takes one lock per branch and answers `busy`.
- `changeset_create` and `land` correspond to its `repo_create_commit` and `repo_land_stack`. They are not the same shape: `repo_create_commit` takes a list of parents, whole file contents and copy information; `repo_land_stack` takes bookmark, head and base. Talea's calls take one parent, no copy information and no base.

Corrected: the first version said the refusal in version 1, when both sides changed one file, "is what Mononoke does in production", so content merge was no gap. That is not supported. Mononoke's documentation describes the refusal. Its current source also has a server-side three-way merge for such paths behind a switch per repository; the switch is off in its test defaults and its production value is not published. Content merge is a gap against that source.

Different on purpose:

- Git. Mononoke serves git clients with its own protocol server, about 17,000 lines of Rust, from its one blob store. It also keeps git commits, trees and precomputed deltas there as derived data. Talea keeps a full git copy, file contents included, and lets stock git serve it: far less code, a second copy of contents and of refs.
- Merges. A Mononoke merge changeset carries a change for every path on which the parents that have it disagree. Talea follows Scion and records the difference from the first parent.
- Ids are SHA-256 over a fixed encoding (Blake2b over Thrift there). The commit bytes after the parent lines are hashed raw for every changeset.
- Changesets are SQL rows. Mononoke keeps them in a blob store and uses SQL for the commit graph and the mappings.
- A file change carries no copy information (Bonsai has `copy_from`).
- The tree and the git ids are derived when the changeset is created, and the write waits for them. Mononoke derives them off the write path.

### What the check did to the three suggestions

**1. A commit-graph row with each changeset: changed.** The premise was half wrong. `design.md` already writes a graph row when a changeset is created; only the skip-tree index and the `ancestry` tool are late. What no file states is the content of the row. Decide it when the schema is written: generation, first parent and depth on the first-parent line, with the other parents of a merge in a second table. Mononoke's `commit_graph_edges` table is the template (its column is `p1_linear_depth`; `p1_linear_graph` is a view over the same rows, not a second graph). Mononoke treats the row as core data, written before the branch moves. Here it can also be rebuilt from the changeset rows.

Who needs it first: a plain push, or a move of a protected branch to an existing changeset. With the depth, the server refuses at once when the new tip is shallower than the old one, and otherwise walks first parents for the difference in depth, which is the size of the push. A probe without the depth walked to the root on a refused push: 2.2 seconds for 833,000 commits in SQL. The check runs before the branch lock is taken. The fix for path rules on merges needs the generation. `land` and `history` do not need the row: a land builds on the tip, and `history` follows first parents one page at a time. Skip pointers stay a later step; they are not hashed, so adding them later changes no id.

**2. Serve the git copy as it is, not 503: changed.** This was the only suggestion that changes behaviour, and as written it was unsafe:

- A git id is given out when the changeset is created. A fetch by id for a commit the copy does not hold yet is not served stale: stock `upload-pack` answers `not our ref` and the client exits with an error. CI that starts from an event fetches by id.
- A fetch by branch name returns the old commit with exit code 0, so a job can report on the wrong commit.
- No bound: when the exporter stops, git readers get an older and older tree with no signal. A 503 is loud; stale is silent.
- "A push still waits" does not close the loop. A push built on the old tip loses the compare-and-swap, is told to fetch, fetches the old tip again, and is refused again.
- It reversed, without saying so, the fix the git review had already given: update the copy inside the branch move.
- Mononoke is a partial precedent. Its git server lists refs from the warm bookmarks cache, which shows a branch move only after the git data for the new position exists, and it reads the database for pushes. But its git server derives missing git data when a fetch needs it. A copy served by stock git cannot do that.

The corrected design is recorded in `git-compat.md` under "Keeping the git copy current": git objects go into the copy before the branch row commits, the copy's ref is updated right after, and the answer and the event follow. A landed commit can then always be fetched by id, and the copy's ref lags only after a fault. Serving the older position for a bounded time stays an option, to be taken only if step 2 measures lag in normal operation.

**3. Keep the replacement of the git copy on the table: dropped as an improvement.** It restated what the plan (step 6) and the risk table already say and changed nothing. Two facts are worth keeping. Mononoke's own git server is about 17,000 lines of Rust on top of library crates, against the 6,700 lines estimated here. It calls git's C delta encoder through a foreign-function interface; a build without cgo would have to port that encoder to Go.

### Found by the check

- **Content merge with the installed git.** `git merge-file -p <current> <base> <other>` on three temporary files, with limits on size and on the number of conflicts, would merge one file inside `land`. Git 2.29 or newer is already a server dependency. It would remove the choice of a diff3 library and close a limit two proposal reviewers rated major. Not probed.
- **A refusal that clients can retry.** Git 2.54 and later can retry a 429 by itself when the client sets `http.maxRetries` (the default is 0), and honours `Retry-After`. A 503 is retried only if the client lists it. Git 2.43 treats both the same: one request, exit code 128. Where the refusal lands matters: at `GET info/refs` git prints the body and fails cleanly; on the later POST of a push it prints `Everything up-to-date` after the error.
- **A lost push race answers `fetch first`.** That reason string gives git's standard hint to pull. It must be sent only after the copy holds the winning commit.
- **A copy that is absent, importing or half built is never served.** An empty bare repository clones as an empty repository with exit code 0.
- **The dry run of `land`** can take the shape of Mononoke's `repo_check_rebase_conflicts`: the conflict is a normal result, the status is clean, conflict or already landed, and the answer is advisory because the tip may move.
- **The case against, for the record.** With the tool API over plain git (the fallback in the proposal) none of these costs exist: no lag, no second copy, no graph row to specify. The project owner chose the native store; decision 1 of the proposal puts it to the group.

Not checked: Mononoke's blob store and its SQL schemas other than the commit graph; the production values of its switches; whether it sends branch-move events before or after derivation. Only git 2.43.0 was run; the retry settings of git 2.54 were read in its documentation. The cost of writing git objects into the copy inside a land is not measured.
