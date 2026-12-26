# Scion status as of 2026-12-26

Tags: **C** = confirmed (page opened), **U** = unverified (snippet/metadata only).

## 1. Open-sourcing and follow-ups
- **Not open-sourced.** No code, spec, protocol or paper found for Scion, `scn` or Antique. Article calls a public version impractical (2026-10-13, updated 10-15). C: https://www.anthropic.com/research/redesigning-source-control
- Reason given by Nick G.: "Mostly bandwidth"; code churns, git-compat layers still being removed. Same interview: server and client are **Rust**, Antique is Go + React, 4 of 7 engineers on core (2026-10-22). C: https://blog.pragmaticengineer.com/the-pulse-anthropic-builds-its-own-source-control-system/
- Official statements after 10-13: Mononoke/Bonsai footnote (10-15, C, article); Nick G. on HN: "working to share the learnings with the right companies and maintainers" (10-14, C: https://news.ycombinator.com/item?id=50089160), "ideas on how this can be improved upstream" (C: https://news.ycombinator.com/item?id=50082026).
- Design details Nick G. added on HN (10-13, C): "any database would work", Spanner is convenience (https://news.ycombinator.com/item?id=50080222); changesets and tree manifests stay Merkle-verifiable (https://news.ycombinator.com/item?id=50080404); delta-like blob compression can be hidden server-side (https://news.ycombinator.com/item?id=50078179); unpublished feature: shareable workspaces tracking heads (https://news.ycombinator.com/item?id=50078963).
- Antique post, talk, podcast: **not found**. Business Insider recap (2026-12-06) adds nothing new. C: https://www.businessinsider.com/anthropic-claude-ai-coding-git-scion-2026-12

## 2. Public reimplementations
Metadata from GitHub search API, 2026-12-26 (C); READMEs opened for the first four (C).
- **feder-cr/git-ai** — Go, 841 stars, MIT per README, v0.4.2, last push 11-22. Gitaly fork: CAS landing, derived data, cache tiers over real Git repos. Tested on one machine only. https://github.com/feder-cr/git-ai
- **CarterT27/scion** — Rust, 376 stars, Apache-2.0, pushed 12-20. Most complete clean-room: server, CLI, daemon, Git importer, gRPC, CockroachDB + S3, SPEC.md. Deferred: regional cache, virtualized checkout, fs watcher, copy detection. https://github.com/CarterT27/scion
- **tinyhumansai/openscion** — Rust, 191 stars, GPL-3.0, last push 10-27 (stalled). https://github.com/tinyhumansai/openscion
- **bnsd55/openscion** — Rust, 31 stars, alpha, pushed 12-23. Has `scion-server`, `scn`, `scion-cache`, `scion-daemon`, protocol-v1 and format-v1 docs; no branch/merge flow. https://github.com/bnsd55/openscion
- Long tail (U beyond metadata): about 20 more, mostly Rust, 0–33 stars. Go ones: CompleteTech-Infrastructure/scion-recreation (0 stars, pushed 12-25), garyships/kudzu (2), vkopitsa/sgit (0).
- Clean-room **Go** implementation of the native model with traction: **not found**.

## 3. Technical reactions
- **Git list:** no thread names Scion (search returns only 2015 hits). C, 2026-12-26: https://lore.kernel.org/git/?q=scion . Adjacent patches continue (packfile-URI fsck, promisor-remote fixes, Nov–Dec; titles only, U). Server-side RPC standardization or new negotiation commitment: **not found**.
- **GitLab** (CEO post, 2026-10-13): "next-gen SCM" in private beta; keeps Git protocol, stateless compute on object storage, agent-native interfaces; says Nick G. joined them on stage in June and collaboration continues. Product, not a cross-forge standard. C: https://about.gitlab.com/blog/scaling-git-for-the-agentic-software-factory/
- **GitHub:** response to Scion **not found**. Separately rebuilding Git storage (write-once to blob storage, replacing Spokes), reported 2026-10-09. C: https://www.theregister.com/devops/2026/10/09/so-long-spokes-github-rewrites-storage-to-restore-reliability-just-in-time-for-agentic-hordes/5302148
- **OpenAI Pando** (2026-11-02): opposite bet. Keeps Git protocol and client; Rust backend; reuses packfiles via `packfile-uri`; per-ref consistency; patches sent upstream. Closed source. C: https://openai.com/index/scaling-git-at-openai/
- **Mononoke creator:** Scion changesets equal Bonsai changesets, derived data likewise; later accepted the added attribution (10-14, 10-15). C: https://sunshowers.io/posts/anthropic-mononoke-2/ . Anthropic reply (10-15), C: https://news.ycombinator.com/item?id=50107559
- **Jujutsu side:** steveklabnik (ERSC) calls it validation (10-13, C: https://news.ycombinator.com/item?id=50075405); arxanas: "pre-validated recipe", and a central backend can keep local commit rewriting (10-14, C: https://news.ycombinator.com/item?id=50081069). Martin von Zweigbergk or Meta statement: **not found**.

## 4. Strongest criticisms
Main HN thread: 900 points, about 1,010 comments (C: https://news.ycombinator.com/item?id=50073633).
1. **Derivative, not novel.** Data model is Mononoke's, which is open source; attribution came only after complaint. C, sunshowers link above.
2. **Strawman baseline.** "600 PB naive" is worst-case Git; no numbers against Git with a common caching setup (10-14). C: https://news.ycombinator.com/item?id=50082489
3. **Server-only commits** kill local history rework and offline use (10-13). C: https://news.ycombinator.com/item?id=50075586 . Anthropic: client would have to reimplement the server. C: https://news.ycombinator.com/item?id=50079495
4. **No merge queue.** Semantic conflicts land on main; fixes rely on post-merge tests; bisecting across ~200k commits a week is doubtful. C: https://lobste.rs/s/5ucftp/redesigning_source_control_at_anthropic ; Anthropic concedes semantic conflicts, never textual ones (C: https://news.ycombinator.com/item?id=50082255)
5. **Build versus buy.** Perforce served comparable commit rates at Google on one 16-core box; no landscape review published (10-13). C: https://news.ycombinator.com/item?id=50079504
6. **Lock-in.** Custom VCS forces custom review, search, CI; debt multiplies (lobste.rs, C, link above).
7. **Wrong layer.** 25M checkouts for 30k merges (~833 each) is a CI problem (10-13). C: https://news.ycombinator.com/item?id=50077231
8. **Unverifiable.** Numbers are self-reported, internal workload (2026-10-27). C: https://www.infoq.com/news/2026/10/anthropic-source-control/

## 5. Name collisions for "scion"
- **scionproto/scion** — Go, SCION Internet architecture, since 2014, 595 stars, v0.15.2 on 2026-11-23. Builds a `scion` CLI and a daemon; owns module path `github.com/scionproto/scion`. C: https://github.com/scionproto/scion
- **GoogleCloudPlatform/scion** — Go, AI-agent orchestration, 2,256 stars, created 2026-03-10, pushed 12-26; `scion` CLI plus Homebrew tap. Worst clash: same language, same audience. C: https://github.com/GoogleCloudPlatform/scion
- Registries (APIs, C, 2026-12-26): crates.io `scion` (game library) and `scn` taken; npm `scion` (SCXML); PyPI `scion` (agent tool). Homebrew core `scion`, `scn`: free.
- At least five clones already use `scion` or `openscion`.
- Trademark status: not checked.

Skipped: X/Bluesky/LinkedIn, YouTube, conference programmes, GitHub's own blog post, long-tail repo code.
Risk: star counts say nothing about correctness; no reimplementation was built or run.
