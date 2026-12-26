# Pando compared with Scion and with this design

Source: [Scaling Git at OpenAI](https://openai.com/index/scaling-git-at-openai/), published 2026-11-02, read in full on 2026-12-26. Pando is closed source; everything here comes from that article. The Scion column comes from [Redesigning source control at Anthropic](https://www.anthropic.com/research/redesigning-source-control).

## What Pando is

Pando is a new server backend for Git repositories. The Git protocol and the Git client stay. Engineers and agents keep running `git commit` and `git push`; only the server changed. It serves all development in OpenAI's monorepo.

It is not a new version control system. Scion is: it has its own data model, protocol and client.

## How Pando works

- **Push.** The server streams the incoming packfile to blob storage and validates it in one pass, without unpacking it into a repository. One transaction records a "ref version" (new tip, the pack that supplied it, the ref versions the pack depends on) and moves the ref pointer. The cost is a constant number of metadata reads and writes. The only contended key is the ref pointer.
- **Reusable packs.** On a push the server advertises only the trunk branch, not every ref. The client therefore builds a pack that depends on trunk alone, and the server can hand that same pack to any reader that has trunk. The cost is some resent objects: the median pack is under 20 KiB, the 99th percentile under 3 MiB.
- **Fetch.** The server maps the client's `have` and `want` commits to ref versions and picks stored packs that cover the gap, in a logarithmic number of metadata reads. It answers with links through Git's `packfile-uri` feature and an empty inline pack. A delivery service caches packs in each region, with a hit rate above 99%.
- **Consistency.** Updates to one ref are serializable. There is no point-in-time view across refs: a reader of several branches can see them at different moments. The article calls this causal consistency.
- **Compaction.** Each push is a level-0 pack. Background workers merge packs into larger "covers" up to level 4, like a log-structured merge tree. Packs at every level are kept and nothing is garbage collected. The covers double as a skip list for fetch planning.
- **Client.** OpenAI ships its own Git build, public at `github.com/openai/git`, with parallel pack download and "explicit haves". Several patches are in upstream Git.

Reported results: median push latency down by nearly 80%, nearly a petabyte of Git data served a day, clone and fetch saturating 10 Gbps links.

Built in Rust, from kick-off to production in 10 weeks: the core designed by one engineer, implemented by teams of agents, and deployed by a handful of engineers. It was first deployed as a read-through and write-through proxy in front of the existing system. Tested with a conformance suite against standard Git, deterministic simulation, and models in Lean and TLA+.

## Side by side

| | Scion | Pando | This design (`design.md`) |
|---|---|---|---|
| Kind | New version control system | New backend for Git | New version control system |
| Client | Own thin client, always online | Stock Git (patched build recommended) | Own thin client and MCP tools |
| Where a commit is made | On the server, by an API call | Locally, then `git push` | On the server, by an API call |
| Stored unit | Changeset: diff against the first parent, in a database row; file contents in blob storage | The pushed packfile as it arrived, in blob storage; one ref version row per branch move | Same as Scion |
| Fetch | Object by object, by id; any cache can answer | Whole stored packs through `packfile-uri`; a client may download objects it already has | Same as Scion |
| Refs | Discouraged except main and release branches | Millions of branches; that is the workload it is built for | Few; append-only rows |
| Repository-wide consistency | Not discussed | Given up on purpose | One ref row per move |
| Maintenance | None: there are no packs | Background compaction; no garbage collection | None |
| Reading without a clone (history, blame, diff) | Core feature, served from derived data | Not the focus; the article mentions separate tools and APIs | Core feature |
| Existing Git tools | Do not work | Work unchanged | Do not work |
| Availability | Closed; no release planned | Closed; "exploring ways to share"; client patches are public | Not built |

What the two share: immutable content-addressed data, a horizontally scalable metadata store beside a blob store, regional caches with hit rates above 99%, and servers that do little computation per request.

## What this means for the project goal

The goal stated on 2026-12-26 is to be a base for the kind of products GitHub and GitLab built on Git.

- A forge needs two things from the layer below: server-side operations it can call (read, history, diff, blame, create a commit, merge, move a ref safely), and a way for users to get code in and out.
- The Scion model gives the first directly: the server is already an API, and a forge is an API client. It gives the second only through a new client, so every user and every tool has to change.
- The Pando model gives the second for free, because users keep Git. It says little about the first.
- Both systems began as a layer over existing Git. Scion first answered only metadata queries, before it had its own client, format or protocol. Pando first ran as a proxy in front of the old backend.

So the storage decision can wait. A service that exposes the tool list of `design.md` over real Git repositories serves the goal first, keeps every Git tool working, and leaves both storage paths open: keep Git's format and scale it the Pando way, or move to changesets the Scion way.

## Not checked

- Pando's numbers are self-reported and from one workload.
- The interactive simulation in the article was not run.
- `github.com/openai/git` and the upstream patches were not read.
