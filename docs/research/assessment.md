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

Asked on 2026-12-26, after the proposal was merged. The facts about Mononoke are from `prior-art.md`, which was read from its source. The suggestions are an opinion; they are not tested or reviewed.

The model is Mononoke's, reached through Scion. No Mononoke code is used: it is Rust under GPL-2.0, not supported outside Meta, and its open build leaves out the service API.

Taken from Mononoke:

- The changeset has the shape of a Bonsai changeset: parents, the commit header, and a map from path to file change.
- Trees, history and blame are derived data, computed from changesets and computable again.
- Landing is Mononoke's pushrebase. A conflict is a path changed on both sides, file contents are not compared, and the branch moves by compare-and-swap. So the refusal in version 1 when both sides changed one file is what Mononoke does in production, and content merge is not a gap against it.
- `changeset_create` and `land` match its `repo_create_commit` and `repo_land_stack`.

Different on purpose:

- Git. Mononoke serves git clients with its own protocol server, from the one store. Talea keeps a git copy and lets stock git serve it: far less code, one more copy.
- Merges. A Mononoke merge changeset carries every path that differs between its parents. Talea follows Scion and records the difference from the first parent.
- Ids are SHA-256 over a fixed encoding (Blake2b over Thrift there), and the git commit bytes are kept raw.
- The interface is MCP and HTTP tools, and storage is SQL on SQLite or PostgreSQL.

What would improve it, most valuable first:

1. **Write a commit-graph row with each changeset**, as Mononoke's write path does, with the position on the first-parent line (its `p1_linear_graph`). The rule for protected branches and the `history` tool ask exactly that question. `design.md` puts the commit graph in a late step. One row per changeset at write time is cheap, and it is derived data that can be rebuilt.
2. **Treat the git copy as one more kind of derived data.** When the copy is behind, serve it as it is instead of answering 503, and send the branch-move event only after the export. A git client accepts a branch that is a second old and does not accept an error. A push still waits for the copy to catch up. Mononoke keeps its public bookmarks derived with a "warm bookmark cache", which is the same idea.
3. **Keep the replacement of the git copy on the table.** Mononoke shows that git can be served from the one store. The design that does it here is the 6,700-line one whose review found holes, so it stays a later step, taken when measurements ask for it.

Not checked: Mononoke's blobstore and SQL schemas, and how its git server handles a bookmark whose derived data is not ready.
