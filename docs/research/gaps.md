# What the proposal does not cover

Asked by the project owner on 2026-12-26: "any other thing i'm not seeing?" One agent read the proposal and the research files on 2026-12-27 and looked for subjects that no file covers, or covers only as an open note. Step numbers are those of `../proposal.md`.

The five gaps rated high are in the proposal as a table, with the smallest next action for each. Nothing else was applied; the plan is the group's to change.

| Priority | Gap | Belongs in | Smallest next action |
|---|---|---|---|
| high | Erasure of a secret or personal data from a commit message, author line or path name | this proposal | Step 0: decide and write down what a tombstoned `Tail` or path does to the native id, to id verification and to the git id. Add one test vector for it. Add the case to the secret-removal risk row. |
| high | Living beside the existing forge: who writes, and sync in each direction | this proposal | Add one paragraph: one writer per repository at a time. Phase A: the forge writes, the importer follows, agents read through the tool API and do not land. Phase B: the server writes and pushes a mirror to the forge. Add a step 3 criterion: an incremental import of N new commits changes no existing id. |
| high | Event feed: order, replay and loss are not designed, and its schema is written three steps earlier | this proposal | Step 2 schema: give each repository a feed position written with the branch row. Add a pull call `events(repo, after, limit)`. State the guarantee: at least once, ordered per repository, replayable from any position. Webhook push stays a product. |
| high | Drafts and unreferenced contents are never deleted; no limit per principal | this proposal | Step 0: decide that a changeset on no branch expires after N days unless a ref pins it, and that its mapping rows go with it. Step 1: record creation time and reach in the schema; put rate, concurrency and byte limits per principal in the tool wrapper. The collector itself can be a later step. |
| high | Finding code without a clone: no search and no multi-file read in any plan step | this proposal | Add to step 2: `grep(rev, pattern, path_prefix, cursor)` with a scan budget, and several paths in one `file_read`. Add a step 3 criterion: an agent finds a symbol in the imported repository with no clone. An indexed search stays a product. |
| medium | The freeze gate is one repository; no regression check from release to release or across git versions | this proposal | Change the step 3 gate: the real repository plus a public corpus (git.git, linux.git, one with odd encodings) must rebuild with every id. Name three fuzz targets: changeset decoder, fetch want lines, push hook packets. Keep the corpus as a test every release must pass, run on the oldest supported git and on git master. Create git copies with `--object-format=sha1 --ref-format=files` stated. |
| medium | No check of every stored hash, and no rule for a consistent backup of database plus contents | this proposal | Add `tal verify` to step 1: rehash every content file, re-encode every changeset and compare ids, recompute git ids against the mapping rows, check that each branch's history is complete. State the backup order. Make step 1's demonstration "restore, then verify passes". |
| medium | What a principal is: stored shape, who an agent acts for, short-lived tokens | this proposal | Fix the origin-row columns in step 1: issuer, subject, token id, acting-for, interface, time. Treat static tokens as one built-in issuer. Sign-in through a provider and token exchange stay in step 5. |
| medium | Commits the server writes carry no signature; proof of who landed lives only in unhashed rows | this proposal | Add one line to decision 2: the server signs the commits it writes, or it does not, decided before the first real commit after step 3. If yes, key handling joins step 1. Attestations per branch move, built from origin rows, are a later step. |
| medium | No measurement plan, and no size figure for the native store | this proposal | Step 1: list the metrics and expose them: land latency and outcome by path prefix, export lag, 503 count, CPU of git children, drafts created against landed, bytes per store, calls and bytes per principal. Tie each step 6 item to a threshold. Step 3: record bytes of source `.git`, rows, contents and git copy, and add a limit to the criteria. |
| low | Writes through the tool API skip what a git client does at check-in | a later step | Before git users and agents share a repository (step 4): `changeset_create` applies the `text` and `eol` attributes or refuses CRLF; it refuses non-pointer content on an LFS-tracked path until LFS exists; a branch rule refuses a new case-fold collision. It is a rule, not format, so imported history is unaffected. Add three cases to the differential test. |
| low | The table of systems omits hosted git infrastructure for agents, and the decision point has no outside check | this proposal | Add one row to the table. Read the Code Storage API docs during the step 0 days already set aside for Gitaly and git-ai. Add to the step 3 decision: check again GitLab's beta, a Pando or Code Storage release, the Git 3.0 date and the MCP revision. |

## Each gap

### Erasure of a secret or personal data from a commit message, author line or path name

Priority: high.

The native id hashes `Tail` (author line, committer line, message) and each changed path. Secret removal is designed for file contents only. A key pasted into a commit message, or an erasure request for an author's email, has no path that keeps native ids. This is a format decision: free before the freeze at step 3, impossible after. Inference: if the id hashes the SHA-256 of `Tail` instead of its bytes, the bytes can be tombstoned later and the id still verifies.

Covered today: Not at all for `Tail` and paths. Contents only: ../proposal.md:140, git-compat.md:55 ("mark the blob"), :21 (git ids may change, native ids stay).

Smallest next action: Step 0: decide and write down what a tombstoned `Tail` or path does to the native id, to id verification and to the git id. Add one test vector for it. Add the case to the secret-removal risk row.

Evidence: git-compat.md:27 (one hashed field `Tail`); design.md:65-70 (paths inside hashed `Changes`). GDPR Art. 17: erasure "without undue delay" (https://gdpr-info.eu/art-17-gdpr/). SLSA v1.2 source track, Safe Expunging Process: covers "files, history, references, or any other metadata stored by the SCS" (https://slsa.dev/spec/v1.2/source-requirements). No legal analysis done.

### Living beside the existing forge: who writes, and sync in each direction

Priority: high.

Git users are invited after step 4, but review, CI and issues stay on the current forge: the server is not a forge and the forge hooks of step 5 are not designed. No document says how one repository is used on both systems in that period. Two writers give id drift: a `refs/for` land rebases, and a merge on the forge must come back. The import is described as one run, not as a follower.

Covered today: Not at all in the proposal. Ideas only: candidates/review.md:201 (importer "can follow a live git repository"), git-compat/research-requirements.md:17 (mirror out by cron, inferred), git-compat/research-bridges.md:45 (Plastic two-way sync warnings).

Smallest next action: Add one paragraph: one writer per repository at a time. Phase A: the forge writes, the importer follows, agents read through the tool API and do not land. Phase B: the server writes and pushes a mirror to the forge. Add a step 3 criterion: an incremental import of N new commits changes no existing id.

Evidence: ../proposal.md:52, :115, :117, :158; :149 (committer-email rule refuses a sync bot without a special token). GitLab docs: bidirectional mirroring "might cause conflicts", "no guarantee that either repository can update without errors" (https://docs.gitlab.com/user/project/repository/mirror/bidirectional/). Anthropic: early in its migration Scion "only answered these metadata queries" (https://www.anthropic.com/research/redesigning-source-control). Code Storage lists "GitHub/3rd party sync: Supported" (https://code.storage/).

### Event feed: order, replay and loss are not designed, and its schema is written three steps earlier

Priority: high.

Every product on the base consumes branch moves: review, CI trigger, search index, the mirror of the gap above. A consumer that was down must resume with no lost move. That needs a gap-free position per repository, assigned in the branch-move transaction. The branch rows are built in step 2; the event is planned for step 5. The research already found that PostgreSQL sequence values commit out of order, so a naive cursor skips rows.

Covered today: Known and still open as "not designed": ../proposal.md:117, design.md:126. Order, replay, at-least-once and events for non-branch changes (repository created, rule changed, secret removed): not at all.

Smallest next action: Step 2 schema: give each repository a feed position written with the branch row. Add a pull call `events(repo, after, limit)`. State the guarantee: at least once, ordered per repository, replayable from any position. Webhook push stays a product.

Evidence: design.md:83 ("No global sequence"); storage.md:25; candidates/review.md:33 and :148 (sequence 6 commits before 5, cursor skips 5); assessment.md:122 (send the event after the export); git-compat/review.md:23 (CI reads a stale copy after an event).

### Drafts and unreferenced contents are never deleted; no limit per principal

Priority: high.

Version 1 refuses a land when both sides changed a file, and the caller creates the change again. Each retry is a new permanent changeset with permanent git-id rows. Agents make this the main source of growth. A read token can fill the disk. Deletion later is hard: mapping rows are called write-once primary data, drafts are readable by id, and a sweep races with the rule that accepts a content reference the caller uploaded.

Covered today: Known and still open for limits: proposal-review.md:22 ("Not applied: limits per principal in step 1"), mcp-review.md:23-24 (no limiter, no quota, "unreferenced blobs nothing deletes"). Lifetime of a draft changeset: not at all.

Smallest next action: Step 0: decide that a changeset on no branch expires after N days unless a ref pins it, and that its mapping rows go with it. Step 1: record creation time and reach in the schema; put rate, concurrency and byte limits per principal in the tool wrapper. The collector itself can be a later step.

Evidence: ../proposal.md:81; git-compat.md:18-19; mcp-review.md:27; design.md:91; candidates/review.md:190 (a million orphan changesets). GitLab names "no clean way to discard abandoned work" as one of three agent failures (https://about.gitlab.com/blog/gitlab-next-gen-scm/, 2026-08-26). The MCP review says the specification makes rate limiting a server MUST (mcp-review.md:23).

### Finding code without a clone: no search and no multi-file read in any plan step

Priority: high.

The case for the tool API is that agents rarely clone. With `dir_list` and one `file_read` of 24 KiB per call, an agent that must locate code will run `git clone` instead, and the git copy carries the load the API was meant to remove. The checkout client is step 6. The comparable systems all ship this.

Covered today: Known and still open, rated minor and left out of the plan: mcp-review.md:168, design.md:52 ("a bounded search", later), mcp-surface.md:164. Steps 0 to 6 never name it: ../proposal.md:112-118.

Smallest next action: Add to step 2: `grep(rev, pattern, path_prefix, cursor)` with a scan budget, and several paths in one `file_read`. Add a step 3 criterion: an agent finds a symbol in the imported repository with no clone. An indexed search stays a product.

Evidence: ../proposal.md:85 ("until then agents work with text"). Anthropic shipped "code search" with Scion (https://www.anthropic.com/research/redesigning-source-control). GitLab's agent interface: "a single batch-read instead of a full clone, a diff-stat request ..., a last-commit-for-path lookup" (https://about.gitlab.com/blog/gitlab-next-gen-scm/). Code Storage: "Stream files, grep codebases, select globs" (https://code.storage/).

### The freeze gate is one repository; no regression check from release to release or across git versions

Priority: medium.

The format becomes permanent when one real repository imports. The research designed a wider test (random repositories, public corpus, differential runs, fault injection) but the proposal's gate does not carry it. After the freeze, a release that changes tree derivation meets write-once mapping rows and the exporter stops that repository. New parsers face untrusted input with no fuzz target named. Git itself will change defaults.

Covered today: Known in research, not in the plan: git-compat/design-mirror.md:91-95, git-compat/review.md:61 and :89. Gate as written: ../proposal.md:124. Regression per release and upgrade of the SQL schema on two databases: not at all (storage.md:27, schema not written).

Smallest next action: Change the step 3 gate: the real repository plus a public corpus (git.git, linux.git, one with odd encodings) must rebuild with every id. Name three fuzz targets: changeset decoder, fetch want lines, push hook packets. Keep the corpus as a test every release must pass, run on the oldest supported git and on git master. Create git copies with `--object-format=sha1 --ref-format=files` stated.

Evidence: git-compat/design-mirror.md:21 (exporter stops the repository on a mismatch); proposal-review.md:220; pando.md:22 (conformance suite, deterministic simulation, Lean and TLA+ models). Anthropic: "hermetic simulations ... as well as fuzzing" (article URL above). Git master is 2.98 heading to 2.99; Git 3.0 has "no planned release date" and will default new repositories to sha256 and reftable (https://raw.githubusercontent.com/git/git/master/Documentation/BreakingChanges.adoc, GIT-VERSION-GEN, read 2026-12-26).

### No check of every stored hash, and no rule for a consistent backup of database plus contents

Priority: medium.

Git has `git fsck`. Here a damaged content file or mapping row is found only when a client reads it. Agent-made changes exist on the server alone until exported. Backup spans two stores (SQL and the content directory or bucket) with no stated order, so a restore can hold rows that point at missing contents. The git copy is rebuilt after a restore at 1.2 to 2.6 hours per million commits.

Covered today: Backup and restore: covered in step 1 (../proposal.md:113, design.md:120). A verify command and the backup order: not at all in the plan; named once as a test idea (candidates/review.md:76 and :139).

Smallest next action: Add `tal verify` to step 1: rehash every content file, re-encode every changeset and compare ids, recompute git ids against the mapping rows, check that each branch's history is complete. State the backup order. Make step 1's demonstration "restore, then verify passes".

Evidence: git-compat.md:19 (mapping tables are primary and backed up); ../proposal.md:141; candidates/review.md:138 (clients hold no history). The backup order (contents before the database snapshot) is my inference, not tested.

### What a principal is: stored shape, who an agent acts for, short-lived tokens

Priority: medium.

Origin rows and branch rows are the audit record and are written from step 1. Version 1 uses static tokens named by the operator. If those names go into the rows, later sign-in through an identity provider gives principals that do not join the old rows. Nothing records which person, workflow or model an agent acted for, so an agent cannot be told from its owner.

Covered today: Known and still open: static tokens (../proposal.md:48), sign-in callback not designed (:117), token-to-email registration not stated (:152), issuer later (design.md:126 and :131), one short-lived token per agent proposed (mcp-review.md:58). Row shape and acting-for: not at all.

Smallest next action: Fix the origin-row columns in step 1: issuer, subject, token id, acting-for, interface, time. Treat static tokens as one built-in issuer. Sign-in through a provider and token exchange stay in step 5.

Evidence: git-compat.md:28. GitLab: "Our agent APIs attribute every agent action to a specific workflow, model, and token" (https://about.gitlab.com/blog/gitlab-next-gen-scm/). SLSA v1.2 source level 2 asks for evidence of "who made them" through the system's identity management (https://slsa.dev/spec/v1.2/source-requirements).

### Commits the server writes carry no signature; proof of who landed lives only in unhashed rows

Priority: medium.

An agent's commit and every rebased land is written by the server with no signature. A git clone, or a mirror on the old forge, shows them unverified, and tools that check signatures refuse them. The signature header sits inside the hashed `Tail`, so one cannot be added later without a new id (my inference from the format). The verified identity is a database row that leaves with no clone.

Covered today: Loss on rebase and no signed pushes: covered as stated limits (../proposal.md:147, :151). Server signing: named once as a late forge feature (git-compat/research-requirements.md:84). A decision on it, and an exportable attestation: not at all.

Smallest next action: Add one line to decision 2: the server signs the commits it writes, or it does not, decided before the first real commit after step 3. If yes, key handling joins step 1. Attestations per branch move, built from origin rows, are a later step.

Evidence: git-compat.md:27-28; git-compat/research-requirements.md:46 (Flux verification breaks after a server rebase). SLSA v1.2 source level 2: the system "issues Source Provenance Attestations for each new Source Revision", "tamper-resistant evidence of when changes were made, who made them, and which technical controls were enforced" (https://slsa.dev/spec/v1.2/source-requirements).

### No measurement plan, and no size figure for the native store

Priority: medium.

Step 6 is built "as measurements require" and the design says "not built until measured", but no document names a metric, a log or a threshold. The decision point has a clone-time criterion and no disk criterion. Contents are stored whole per version with no delta; a probe of that shape took 152 MiB for a 12 MiB repository. The git copy is added to that. Cost to run cannot be stated.

Covered today: Not at all: no metric, trace or request log in any document. Related open items: export lag not measured (proposal-review.md:314); compression in a late step (design.md:117).

Smallest next action: Step 1: list the metrics and expose them: land latency and outcome by path prefix, export lag, 503 count, CPU of git children, drafts created against landed, bytes per store, calls and bytes per principal. Tie each step 6 item to a threshold. Step 3: record bytes of source `.git`, rows, contents and git copy, and add a limit to the criteria.

Evidence: ../proposal.md:118, :124-126, :73; design.md:122; git-compat/design-mirror.md:49; status.md:9 (Scion's author: delta-like compression can be hidden on the server). That the native content store has the size of the undeltified export is my inference; nothing measured it.

### Writes through the tool API skip what a git client does at check-in

Priority: low.

Line-ending normalisation and clean filters (LFS among them) run in the git client, driven by `.gitattributes`. `changeset_create` writes bytes straight to the store. In a shared repository git users then see files that look modified, or a raw binary where a pointer is expected. Two paths that differ only in case break checkouts on macOS and Windows; the validator covers only spellings of `.git`.

Covered today: Not at all. Validator scope: git-compat.md:33. `.gitattributes` appears only in a note on Jujutsu (git-compat/research-bridges.md:24).

Smallest next action: Before git users and agents share a repository (step 4): `changeset_create` applies the `text` and `eol` attributes or refuses CRLF; it refuses non-pointer content on an LFS-tracked path until LFS exists; a branch rule refuses a new case-fold collision. It is a rule, not format, so imported history is unaffected. Add three cases to the differential test.

Evidence: Git docs: "When a matching file is added to the index, the file's line endings are normalized to LF in the index"; "the `clean` command is used to convert the contents of worktree file upon checkin" (https://raw.githubusercontent.com/git/git/master/Documentation/gitattributes.adoc, lines 138-140 and 412-418). Mononoke tracks case conflicts in its skeleton manifest (prior-art.md:17).

### The table of systems omits hosted git infrastructure for agents, and the decision point has no outside check

Priority: low.

Code Storage does the stated job today as a closed service: git protocol plus SDKs in TypeScript, Python and Go, webhooks, grep, sync with GitHub, and a bring-your-own-cloud option. OpenAI announced its acquisition on 2026-11-04. It does not make an open base, but a reader will raise it against "none can be adopted", and its feature list is a checklist for this base. Four vendors moved in six months; the plan has no point where that is looked at again.

Covered today: Not at all for this category: absent from status.md and from ../proposal.md:31-37. Waiting as an alternative: known and still open (proposal-review.md:23).

Smallest next action: Add one row to the table. Read the Code Storage API docs during the step 0 days already set aside for Gitaly and git-ai. Add to the step 3 decision: check again GitLab's beta, a Pando or Code Storage release, the Git 3.0 date and the MCP revision.

Evidence: https://code.storage/ (read 2026-12-26); https://openai.com/index/openai-to-acquire-pierre/ (2026-11-04, closing pending). GitLab, 2026-08-26: "new entrants, including Git hosts built specifically for agent-scale concurrency"; next-generation SCM still "in private beta" (https://about.gitlab.com/blog/gitlab-next-gen-scm/). Pando not released: search excerpt of https://thenewstack.io/openai-pando-git-backend/ only, page not opened.

## Looked at and not a gap

- Editor integration: editors run the installed git, so the git interface covers them (git-compat/research-requirements.md:10).
- Instructions hidden in repository content: handled in the design (data-not-instructions rule, landed flag, escaping): design.md:50, mcp-review.md:27-28.
- Many agents on one file: a stated limit of version 1, the same as Mononoke's pushrebase; content merge is step 6 (../proposal.md:81, assessment.md:109).
- Large and binary files: limits are stated; LFS is step 5 and the content id already equals the LFS oid; file locking is declared out of fit (../proposal.md:85, git-compat/review.md:58, assessment.md:95).
- Sparse checkout for monorepos: stock partial clone and sparse checkout through the git copy; the large-repository test is a known open item (git-compat/design-mirror.md:47, ../proposal.md:158).
- Review ownership by path and finding what a change affects: products on top; the base gives path write rules and the changed paths of `diff`.
- Read permission by path, several repositories and forks, one node with no failover: known and still open in the risk table (../proposal.md:138, :139, :142).
- Licence, maintainer and operator: known and still open, decision 4 (../proposal.md:159).
- Audit of writes: covered by the branch log and origin rows (../proposal.md:79, git-compat.md:28). Audit of reads is not planned; a later step.
- SHA-256 repositories: refused on purpose, with a mapping key per object format reserved; Git 3.0 has no release date (../proposal.md:151, git-compat/review.md:72).
- MCP revision: 2026-07-28 is still current (https://modelcontextprotocol.io/specification/versioning, read 2026-12-26), deprecated features stay at least twelve months; the single-version pin is deliberate (design.md:24). A test with a real host is a known open item (README.md:48).
- Way out: the git copy is a full git repository, so history leaves with a mirror clone (git-compat.md:9). Origin rows and drafts do not leave that way.
- Threat model: no single page, but attacks are listed per surface in mcp-review.md and git-compat/review.md; a summary would not change the plan. One case not listed: import by URL (git-compat/review.md:120) can reach internal hosts.
- Commit-graph row at write time and serving a stale git copy: already written down as suggestions (assessment.md:121-122).

## Not checked

- Nothing was built or probed. The suggestions to hash `Tail` by reference, the backup order, and the size of the native store are inference.
- Read by search only, not in full: candidates/api-first.md, mvp-first.md, scale-first.md, naming.md, go-ecosystem.md, mcp-surface.md, git-compat/design-front-end.md, design-client-helper.md, research-go-blocks.md.
- Code Storage: home page only. Not read: its API docs, self-hosting terms, licence. Whether the OpenAI acquisition has closed: not checked.
- Pando release status: search excerpts only; the OpenAI article and The New Stack page were not opened in this run.
- GitLab: the early-access page and any published specification of its agent interface were not opened.
- SLSA: the v1.2 source page was opened; whether v1.2 is the current approved version was not checked.
- Git: state of SHA-1 and SHA-256 interoperation (`compatObjectFormat`) not read. Whether `safe.bareRepository=explicit` in Git 3.0 affects how the server starts git on the copy: not tested.
- GDPR: article text only. No legal reading of whether commit metadata must be erased.
- Whether any MCP host in use speaks revision 2026-07-28: not checked.
- The Anthropic, GDPR, Code Storage and OpenAI pages came from a scrape cache dated 2026-12-26, not a live fetch.
- No note asked for an action.

Two of the sources were opened a second time on 2026-12-27 and held: the home page of Code Storage (a closed hosted service with a bring-your-own-cloud option) and OpenAI's announcement of 2026-11-04 that it will acquire the company behind it, with the closing still pending.
