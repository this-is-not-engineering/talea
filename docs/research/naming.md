# Naming

Decided on 2026-12-26: the owner took the name `talea` and asked for the repository to be renamed.

Checked 2026-12-26. Recommendation: **talea**, binary `tal`. Runners-up: `bole`, `mainstem`.

## What already uses "scion"

Checked 2026-12-26. "scion" is heavily used in software, including two Go projects that each ship a `scion` binary.

1. scionproto/scion (https://github.com/scionproto/scion): SCION Internet Architecture ("Scalability, Control and Isolation On next-generation Networks"). Go, 595 stars, 108 contributors, 20 releases. Its README builds binaries from ./scion/, ./daemon/, ./router/, ./control/, ./gateway/ and ./scion-pki/, so a Go `scion` binary and a SCION daemon already exist. Go module github.com/scionproto/scion is on pkg.go.dev. Ecosystem: netsec-ethz/scion-apps (Go), Anapaya/scion-sdk, MystenLabs/scion-rs, scionproto/awesome-scion.

2. GoogleCloudPlatform/scion (https://github.com/GoogleCloudPlatform/scion): "open-source orchestration platform for teams of AI agents". Go, 2,256 stars. It ships a `scion` CLI and targets coding agents (Claude Code, Codex, Gemini CLI), with git worktrees. Same audience as this project.

3. Reimplementations of Anthropic's Scion that already use the name: CarterT27/scion (Rust, 376 stars, https://github.com/CarterT27/scion), tinyhumansai/openscion (Rust, 191), bnsd55/openscion (Rust, 31), adrianchifor/scn (Rust, 3), rizaust/open-scion (Python), CompleteTech-Infrastructure/scion-recreation (Go), and zero-to-two-star repos tekeburak/scion, krisyotam/scion, stigenai/scion, Hanam824/scion, owenqwenstarsky/scion, fenwii/openscion, jmsbooth/openscion, huzjie/scionforge, Lvstw1205/scion-lite, MeroZemory/scion-clone.

4. Other names already taken by Scion-inspired projects: garyships/kudzu (Go), feder-cr/git-ai (Go, 841 stars), yuchenZhangTG/graft (Rust, 24), rossja/opengraft, rntjr/budwood, eggdev/sprig, wrencanfly/wren, virajbhartiya/flux, utopia-ia/elffuss-braid, dymini/dockside, SiLeader/kasu.

5. Unrelated software named scion: SchweizerischeBundesbahnen/scion-workbench and scion-microfrontend-platform (TypeScript), jerthz/scion (Rust 2D game library, also crates.io `scion`), dwjclark11/Scion2D (C++), jbeard4/SCION (SCXML in JavaScript, also npm `scion`), nominolo/scion (Haskell, deprecated), jrainlau/scion (project scaffold), inigo99/scion (Mach-O compatibility layer), PyPI `scion` (coding-AI session to agent, v0.2.1). GitHub user `scion` exists. No Homebrew formula or cask and no Debian man page is named scion.

6. Context: OpenAI's counterpart is named Pando ("We built Pando, a new backend for Git repositories", post dated 2026-11-02, https://openai.com/index/scaling-git-at-openai/). Tree-themed names in this space are filling fast.

Consequence: the working repository is itself named scion. A Go project with that name and a `scion` binary collides directly with items 1 and 2.

## Top three

1. talea (binary `tal`): Latin for a cutting or scion and the root of 'tally', the notched-stick record. Nothing of that name on crates.io, npm, RubyGems, Homebrew, Debian man pages, Arch, AUR or as a Go module; only PyPI is taken. `tal` clashes with one Homebrew formula that has 33 installs a year; `talea` as the binary has no clash.
2. bole (binary `bole`): the trunk of a tree. Four letters, binary equals name, no Homebrew, Debian, Arch or AUR clash and no Go project of note. Costs: sounds like 'bowl'; npm (1.06M downloads a week), PyPI, crates.io and RubyGems names are taken.
3. mainstem (binary `stem`): the main trunk or channel that tributaries flow into; contains 'main'. Nothing of that name in any registry checked, and mainstem.dev and mainstem.sh returned NXDOMAIN. Costs: 8 letters, generic, binary differs from name, GitHub organization MainStem exists.

## Shortlist

### talea (binary `tal`)

Latin talea: a rod or stick; a cutting or set for planting; by extension a scion (Wiktionary). Italian talea: cutting, scion. It is also the root of English 'tally', the notched stick used as a record and split so each party kept a matching half (Etymonline). So it means scion in another language and a change log cut into wood. Sources: https://en.wiktionary.org/wiki/talea and https://www.etymonline.com/word/tally

Verdict: SHORTLIST, rank 1. Nothing named talea on crates.io, npm, RubyGems, Homebrew, Debian man pages, Arch or AUR, and no Go module of that name on pkg.go.dev. Easy to type, pleasant to say (TAY-lee-uh or TAH-leh-ah). If the small Homebrew `tal` clash matters, ship the binary as `talea` (5 characters, no clash found).

- **minor**: PyPI package talea: 'Modern Python data contracts with strict validation, serialization, and JSON Schema', v0.6.0 (tarsil/talea). A Python client SDK could not take the bare name. https://pypi.org/project/talea/
- **minor**: Homebrew formula tal: 'Align line endings if they match', 33 installs in 365 days. It clashes only with the short binary `tal`; the binary name `talea` has no clash. https://formulae.brew.sh/formula/tal
- **minor**: SuPerCxyz/talea: Go, 0 stars, 'Local-first session index, token timeline analyzer and resume launcher for AI coding agents'. Same audience, no traction. Also carloseberhardt/talea (Go, 0 stars). https://github.com/SuPerCxyz/talea
- **minor**: uri-nyx/Talea: C, 7 stars, a custom RISC CPU architecture. Highest-starred repository with the exact name. https://github.com/uri-nyx/Talea
- **minor**: GitHub user account `talea` exists, so the bare organization name is not available. https://github.com/talea
- **minor**: talea.io, talea.org and talea.app have DNS records. talea.sh returned NXDOMAIN. The talea.dev lookup failed (SERVFAIL). https://dns.google/resolve?name=talea.io&type=NS

### bole (binary `bole`)

The trunk of a tree (Merriam-Webster: 'trunk', pronounced like 'bowl'). In forestry use it is the clear stem below the first branch (that narrower sense is from memory). One trunk, no branches. Source: https://www.merriam-webster.com/dictionary/bole

Verdict: SHORTLIST, rank 2. Four letters, binary equals project name, exact meaning. No Homebrew formula, Debian man page, Arch or AUR package. Costs: it sounds like 'bowl', and the npm, PyPI, crates.io and RubyGems names are taken, so client SDKs need a suffix or scope.

- **notable**: npm package bole: 'A tiny JSON logger' (rvagg/bole, 276 stars). 1,062,031 downloads in the week 2026-12-18 to 2026-12-24. A JavaScript library, not a CLI, but a well-used name. https://www.npmjs.com/package/bole
- **minor**: crates.io bole: 'Manage all package managers on your system' (lemorage/bole), 2,061 downloads, updated 2025-11-13. A small Rust CLI with the same binary name. https://crates.io/crates/bole
- **minor**: PyPI bole: 'Cascading configuration manager and logger for python', v0.0.13. https://pypi.org/project/bole/
- **minor**: Trevoke/bole: OCaml, 0 stars, 'A version-controlled database. Branch, diff, and merge structured data.' Same domain, no traction. https://github.com/Trevoke/bole
- **minor**: gitlab.com/lamados/bole is the only Go package named bole in the pkg.go.dev search, with 0 importers. https://pkg.go.dev/search?q=bole&m=package
- **minor**: GitHub user `bole` exists. bole.dev points at Afternic name servers (parked for sale). A RubyGems gem named bole exists (contents not read). https://github.com/bole

### mainstem (binary `stem`)

The main stem: 'a main trunk or channel', such as the main course of a river (Merriam-Webster lists it as two words, 'main stem'; the one-word form is a closed compound, not a headword there). It contains 'main', the one ref the design keeps, and tributaries flow into a mainstem as changesets land on main. Source: https://www.merriam-webster.com/dictionary/mainstem

Verdict: SHORTLIST, rank 3. The safe, self-explanatory choice. Nothing named mainstem on crates.io, npm, PyPI, RubyGems, pkg.go.dev, Homebrew, Debian man pages, Arch or AUR; mainstem.dev and mainstem.sh returned NXDOMAIN. Costs: 8 letters, generic, binary differs from project name.

- **minor**: MainStem: B2B procurement software for cannabis operators and their suppliers. Not developer tooling. The GitHub organization `MainStem` exists, so the bare organization name is taken. https://www.mainstem.io/
- **minor**: haimbj1/mainstem: HTML, 1 star, 'A local-first dev control board for Claude Code: worktrees, sessions, PR reviews'. Same audience, no traction. https://github.com/haimbj1/mainstem
- **minor**: AUR package `stem` (an st terminal fork) uses the proposed binary name. https://aur.archlinux.org/packages/stem
- **minor**: PyPI `stem` is the Tor controller library (v1.8.2); crates.io and npm also have a `stem`. These are libraries; no `stem` command was found in Homebrew, Debian man pages or Arch. https://pypi.org/project/stem/

### stion (binary `stn`)

Merriam-Webster: 'a plant consisting of a stock and a scion', from st(ock) + (sc)ion, pronounced STY-un. An open stock plus the Scion design. `stn` mirrors Anthropic's `scn`. Source: https://www.merriam-webster.com/dictionary/stion

Verdict: SHORTLIST, wildcard (rank 4). Best story and the cleanest namespace: nothing named stion on crates.io, npm, PyPI, RubyGems, pkg.go.dev, Homebrew, Debian man pages, Arch or AUR. Kept out of the top 3 because every sentence that explains it also contains 'scion', and most people will not know how to say it.

- **notable**: One letter from 'scion' and nearly the same sound. Two Go projects named scion already exist (GoogleCloudPlatform/scion, scionproto/scion). Readers will take 'stion' for a typo, and search engines may correct it. https://github.com/GoogleCloudPlatform/scion
- **minor**: crates.io `stn`: 'A command line tool for managing nodes' (d1onys1us-org/stn), 52,725 downloads total, 49 recent. Same short binary name. npm, PyPI and RubyGems also have unrelated `stn` packages. https://crates.io/crates/stn
- **minor**: Stion: US thin-film solar panel maker founded 2006, shut down 2017. Not software. https://en.wikipedia.org/wiki/Stion
- **minor**: GitHub user `stion` exists. stion.dev has Cloudflare name servers (registered); stion.sh and stion.io returned NXDOMAIN. https://github.com/stion

### auxin (binary `auxin`)

The plant hormone made in the growing shoot tip that moves down the stem and suppresses side buds (apical dominance). It is the signal that keeps one leader and no branches. Source: https://en.wikipedia.org/wiki/Apical_dominance

Verdict: SHORTLIST, rank 5. Clever and fairly clean: nothing on PyPI, RubyGems, pkg.go.dev, Homebrew, Debian man pages, Arch or AUR; auxin.dev and auxin.sh returned NXDOMAIN. Costs: the metaphor needs explaining, and the binary cannot be shortened to `aux` (a reserved device name on Windows; from memory, not looked up).

- **minor**: npm package auxin: 'Auxin is a powerful Node.js utility toolkit', v1.17.9, last modified 2025-04-30. https://www.npmjs.com/package/auxin
- **minor**: inconvergent/auxin: Common Lisp, 91 stars, 'Auxiliary Common Lisp Utilities for Generative Art'. https://github.com/inconvergent/auxin
- **minor**: mobilecoinofficial/auxin: Rust, 9 stars, last push 2022, wrapper around the Signal protocol. https://github.com/mobilecoinofficial/auxin
- **minor**: crates.io auxin is a parked placeholder (22 downloads). GitHub user `auxin` exists. https://crates.io/crates/auxin

### caber (binary `caber`)

Merriam-Webster: a pole, especially 'a young tree trunk used for tossing as a trial of strength in a Scottish sport'. A trunk with the branches trimmed off. Source: https://www.merriam-webster.com/dictionary/caber

Verdict: SHORTLIST, rank 6. Clear to say and spell, binary equals name, nothing on PyPI, pkg.go.dev, Homebrew, Debian man pages, Arch or AUR. Costs: playful 'tossing' connotation, and three registries already use the name.

- **minor**: crates.io caber: 'Embed binary data into JavaScript and TypeScript projects', 2,879 downloads, last update 2022-09-05. https://crates.io/crates/caber
- **minor**: npm caber: 'Workout log parser', v5.0.5. https://www.npmjs.com/package/caber
- **minor**: manyfold3d/caber: Ruby, 14 stars, 'A simple ReBAC / Zanzibar gem for Rails apps'. A RubyGems gem named caber exists. https://github.com/manyfold3d/caber
- **minor**: GitHub user `caber` and organization `Caber-Systems` exist. caber.dev has AWS name servers (registered). https://github.com/Caber-Systems/ComparePDFparsers

### duramen (binary `dur`)

Merriam-Webster: 'heartwood'. The dead, stable core that carries the tree, like immutable content-addressed history. Source: https://www.merriam-webster.com/dictionary/duramen

Verdict: SHORTLIST, rank 7. Clean: nothing named duramen on crates.io, npm, PyPI, RubyGems, pkg.go.dev, Homebrew, Debian man pages, Arch or AUR. Costs: 7 letters, less catchy, no natural short binary, and it echoes Radicle's Heartwood.

- **minor**: radicle-dev/heartwood: Rust, 299 stars, 'Radicle Heartwood Protocol & Stack'. Radicle's version-control stack uses the English synonym, so the name reads as derivative. https://github.com/radicle-dev/heartwood
- **minor**: SkillPanel/duramen: Java, 49 stars, last push 2018, 'Java persistent event bus'. https://github.com/SkillPanel/duramen
- **minor**: kanggui/Duramen: Rust, 1 star, 'Fine-grained authorization for AI coding agents'. Same audience, no traction. https://github.com/kanggui/Duramen
- **minor**: crates.io `dur` (duration parser, 90,332 downloads) and npm `dur` use the short binary name as a library name. GitHub user `duramen` exists; duramen.dev is registered. https://crates.io/crates/dur

### culm (binary `culm`)

Merriam-Webster sense 2: 'a monocotyledonous stem (as of a grass or sedge)', for example a bamboo cane: one jointed stem. Sense 1 is 'refuse coal screenings: slack'. Source: https://www.merriam-webster.com/dictionary/culm

Verdict: SHORTLIST, rank 8. Short, binary equals name, nothing on npm, RubyGems, pkg.go.dev, Homebrew, Debian man pages, Arch or AUR. Costs: the first dictionary sense is coal waste, and a new crate of the same name sits in monorepo tooling.

- **minor**: crates.io culm: 'Workspace tooling for polyglot repositories: scaffold a workspace from composable layers, then run its tasks with a content-addressed cache' (Zunetra/culm), 23 downloads, updated 2026-12-05. New, tiny, but in the adjacent repository-tooling space. https://crates.io/crates/culm
- **minor**: PyPI culm: LAN tooling for 3D printers, v0.2.0. https://pypi.org/project/culm/
- **minor**: Luzifer/culmqtt: Go, 5 stars, connector between a USB-CUL device and MQTT. https://github.com/Luzifer/culmqtt
- **minor**: GitHub user `culm` exists. culm.dev is registered (name.com name servers). https://github.com/culm

## Rejected

### cordon (binary `cord`)

A fruit tree trained to a single stem (definition from memory). Seed name.

Verdict: REJECTED (seed). Best literal meaning of the seeds, but an existing `cordon` CLI already targets coding agents.

- **fatal**: Codezero Cordon: credential containment layer for AI coding agents, launched 2026-04-29, run as `cordon setup claude-code`. Same audience and the same command name. https://www.newswire.ca/news-releases/codezero-launches-cordon-one-command-to-keep-credentials-safe-across-ai-coding-agents-818889246.html
- **notable**: calebevans/cordon: Python, 166 stars, 'Reduce logs to their semantic anomalies'; also PyPI `cordon`. https://github.com/calebevans/cordon
- **notable**: pkg.go.dev results for cordon are Kubernetes node-drain packages (for example liqoctl/cordon); `kubectl cordon` is a well-known verb in Go infrastructure (from memory). https://pkg.go.dev/search?q=cordon&m=package

### rootstock (binary `rs`)

The rooted plant a scion is grafted onto. Seed name.

Verdict: REJECTED (seed). Right metaphor, crowded name, 9 letters, no good short binary.

- **notable**: GitHub organization `rootstock` exists and rsksmart publishes 'Rootstock' repositories (for example rootstock-integration-tests), a blockchain platform (the Bitcoin-sidechain detail is from memory). https://github.com/rsksmart/rootstock-integration-tests
- **notable**: manubot/rootstock: 484 stars, manuscript template. https://github.com/manubot/rootstock
- **notable**: Mazhron/rootstock-os (48 stars, 'A Project Operating System for Claude'), corewood-tech/rootstock (Go, 9 stars), crates.io rootstock (project templates updated by three-way merge), PyPI rootstock. https://github.com/Mazhron/rootstock-os

### cambium (binary `cam`)

The thin growth layer where new wood is added; stock and scion cambium must line up for a graft to take (from memory). Seed name.

Verdict: REJECTED (seed). Good meaning, too many live projects.

- **notable**: KimGLee/Cambium: Python, 432 stars, 'Governance standard and reference toolset for LLM-maintained knowledge corpora'. https://github.com/KimGLee/Cambium
- **notable**: crates.io cambium ('A Meristem backend and application toolkit for Genet'), github.com/signalbreak-labs/cambium/go/cambium on pkg.go.dev, redwood-labs-ai/cambium, GitHub organization `Cambium`. https://crates.io/crates/cambium

### espalier (binary `esp`)

A tree trained flat against a wall or frame (from memory). Seed name.

Verdict: REJECTED (seed). Hard to spell, and active agent-tooling projects use it.

- **notable**: npm espalier: 'An architecture compiler for agent-driven development', v0.18.0, modified 2026-12-24. https://www.npmjs.com/package/espalier
- **notable**: Junhanliu-dev/espalier-engineering: 70 stars, 'Train your AI coders the way you'd train a vine'. https://github.com/Junhanliu-dev/espalier-engineering

### coppice (binary `cop`)

Woodland cut back to the stump so it regrows as many stems (from memory). The opposite picture from one trunk. Seed name.

Verdict: REJECTED (seed). Wrong meaning and a same-audience product.

- **fatal**: fertile-org/coppice: Rust, 185 stars, 'Local desktop app for multi-agent coding with Claude Code, Codex, Cursor, and more'. https://github.com/fertile-org/coppice
- **notable**: iamfozzy/coppice: 'A desktop app for managing Git worktrees, AI agents, and development workflows'. steventroughtonsmith/coppice: Swift, 173 stars. https://github.com/iamfozzy/coppice

### graft (binary `gft`)

To join a scion to a stock. Seed name.

Verdict: REJECTED (seed). 2,377 GitHub repositories match the name; one is a direct competitor.

- **fatal**: yuchenZhangTG/graft: Rust, 24 stars, 'High-performance Git alternative for AI agents'. Same category. https://github.com/yuchenZhangTG/graft
- **notable**: orbitinghail/graft: Rust, 1,633 stars, transactional storage engine. nats-io/graft is a Go package with 10 importers. https://github.com/orbitinghail/graft
- **notable**: `graft` is already a version-control verb: Mercurial has `hg graft` (from memory, not looked up).

### heartwood (binary `hw`)

The dead central wood of a trunk. Seed name.

Verdict: REJECTED (seed). Taken inside the version-control field.

- **fatal**: radicle-dev/heartwood: Rust, 299 stars, 'Radicle Heartwood Protocol & Stack'. A version-control project owns the name. https://github.com/radicle-dev/heartwood

### caudex (binary `cdx`)

Latin for tree trunk and the origin of 'codex', hence 'code' (etymology from memory).

Verdict: REJECTED. Same-audience product, and it sounds like 'Codex'.

- **notable**: Caudex (caudex.sh): terminal app for Claude Code with multi-tab terminals and cost monitoring, launched 2026. https://www.producthunt.com/products/caudex
- **minor**: PyPI caudex: 'Run Jupyter notebooks and Python scripts on Kaggle's GPUs from your terminal', v0.11.3. crates.io caudex: actor runtime for LLM agents (15 downloads). https://pypi.org/project/caudex/

### ortet (binary `ortet`)

The original plant from which a clone descends (from memory).

Verdict: REJECTED. Clean but obscure; reads as a typo of 'octet'. `ort` is not usable as a short form (OSS Review Toolkit, from memory).

- **minor**: crates.io ortet: 'Name reservation. Ortet is the raw Genet host'. GitHub user `ortet` exists. https://crates.io/crates/ortet

### varve (binary `varve`)

One year's layer of lake sediment: an ordered record (from memory).

Verdict: REJECTED. Several young Go tools already use it.

- **notable**: varve-sh/varve: Go, 9 stars, 'Decision memory for AI coding agents'. varveio/varve: Go, 8 stars. Both ship a Go binary named varve. https://github.com/varve-sh/varve
- **minor**: crates.io varve (toolchain layer manager) and PyPI varve (pipelines, v0.7.0). https://crates.io/crates/varve

### xylem (binary `xyl`)

The tissue that carries water up from the roots on demand (from memory).

Verdict: REJECTED. Awkward to type and moderately crowded.

- **notable**: compnerd/xylem: Swift, 149 stars, XML parsing library. github.com/nicholls-inc/xylem/cli is a Go CLI on pkg.go.dev. crates.io xylem has 11,834 downloads. https://github.com/compnerd/xylem

### midrib (binary `mid`)

The central vein of a leaf (from memory).

Verdict: REJECTED. Clean, but a midrib has side veins and there is no natural short binary.

- **minor**: No package on crates.io, npm, PyPI or pkg.go.dev; 17 GitHub repositories match, none with stars. GitHub user `midrib` exists. https://github.com/midrib/midrib

### understock (binary `us`)

Another word for rootstock (from memory).

Verdict: REJECTED. Clean, but 10 letters and it reads as 'under-stocked'.

- **minor**: No registry hits and no GitHub account of that name; 10 zero-star repositories, mostly stock-portfolio apps. https://github.com/leducthinhbui/understock

### excurrent (binary `exc`)

Botanical term for a tree with one undivided main trunk running to the top, as in conifers (from memory).

Verdict: REJECTED. The cleanest name checked and the exact concept, but an adjective, 9 letters, and unknown to most readers.

- **minor**: GitHub repository search for the name returned 0 results; no package on crates.io, npm, PyPI or pkg.go.dev. https://pkg.go.dev/search?q=excurrent&m=package

### propago (binary `ppg`)

Latin for a layer or slip of a plant, and for offspring (from memory).

Verdict: REJECTED. Obscure, no natural short binary.

- **minor**: crates.io propago: 'Graph neural network primitives', 108 downloads. GitHub organization `Propago` exists. https://crates.io/crates/propago

### stirp (binary `stirp`)

A stock or line of descent, from Latin stirps, stem or root (from memory).

Verdict: REJECTED. Clean, but unpleasant to say.

- **minor**: No package on crates.io, npm, PyPI or pkg.go.dev. GitHub user `stirp` and organization stirps-ai exist. https://github.com/stirps-ai/stirps-gov

### whip (binary `whip`)

A young unbranched tree; also a grafting cut (from memory).

Verdict: REJECTED. A well-starred Go tool for the same audience.

- **fatal**: context-labs/whip: Go, 889 stars, 'A fast coding-agent harness in Go'. https://github.com/context-labs/whip

### pith (binary `pith`)

The soft centre of a stem (from memory).

Verdict: REJECTED. Crowded.

- **notable**: crates.io pith: 'Generate optimized codebase context for LLMs'. github.com/chinudotdev/pith/agent is a Go package. 1,985 GitHub repositories match. https://crates.io/crates/pith

### stele (binary `stele`)

The central vascular core of a stem, and an inscribed stone slab (from memory).

Verdict: REJECTED. Several Go binaries of that name; pronunciation is ambiguous.

- **notable**: lictor-ai/stele: Go, 9 stars, 'Enforce your project's rules on coding agents'. pkg.go.dev lists several other Go commands named stele. https://github.com/lictor-ai/stele

### taproot (binary `tap`)

The single main root (from memory).

Verdict: REJECTED.

- **fatal**: lightninglabs/taproot-assets: Go, 530 stars. The name belongs to Bitcoin's Taproot in Go land. https://github.com/lightninglabs/taproot-assets

### sapwood (binary `sap`)

The living outer wood that carries sap (from memory).

Verdict: REJECTED. Agent-tooling projects already use it.

- **notable**: npm sapwood: 'sapwood orchestration engine (conductor, worker, forge, guard, state)'. herehigher/sapwood: 'The autonomous coding loop with governance built in'. https://www.npmjs.com/package/sapwood

### meristem (binary `mer`)

The growing tissue at a shoot tip (from memory).

Verdict: REJECTED.

- **notable**: PyPI meristem: agent harness, v6.1.4. crates.io meristem: core of the Cambium GUI toolkit. https://pypi.org/project/meristem/

### budwood (binary `bud`)

Shoots cut as a source of buds for grafting (from memory).

Verdict: REJECTED.

- **fatal**: rntjr/budwood: 'Server-first version control for agent-scale development, written in Rust', created 2026-10-13. Another Scion-inspired project already took it. https://github.com/rntjr/budwood

### trunk (binary `trunk`)

The main stem of a tree.

Verdict: REJECTED.

- **fatal**: trunk-rs/trunk: Rust, 4,462 stars. A Homebrew formula named trunk exists. trunk-io publishes developer tooling under the same name. https://github.com/trunk-rs/trunk

## Not checked

Not checked, or checked only in part:
- Trademarks (USPTO, EUIPO, WIPO): not checked for any name.
- Domains: DNS NS/SOA lookups through dns.google only, no WHOIS or registrar check. NXDOMAIN suggests but does not prove a name is free. The talea.dev lookup failed (SERVFAIL).
- GitHub: repository search API only, top 7 name matches by stars per name. Low-star exact-name repositories can be missed. Account existence came from the search API's `user:` qualifier. github.com pages were not opened, except scionproto/scion and GoogleCloudPlatform/scion. No code search.
- pkg.go.dev: first page of the fuzzy package search only. 'None' means no package or module of that name on that page. The Go module proxy was not queried.
- Homebrew: homebrew-core formula and cask names only, no third-party taps.
- Existing commands: Debian man pages (manpages.debian.org), Arch official and AUR exact names only. nixpkgs, Fedora, Alpine, Snap, Flatpak, winget, Scoop and Chocolatey were not checked.
- RubyGems: existence by HTTP status only; contents not read. Gems named tal, stn, stem, bole and caber exist.
- npm organization scopes, Docker Hub, GitLab, Codeberg, SourceHut, social handles and app stores: not checked.
- Non-developer brands named Talea (music education, printed books, a brewery, home care) appeared in search listings; those pages were not opened.
- Meanings in other languages and slang: not checked.
- From memory, not looked up: the definitions given for rejected names, the narrower forestry sense of bole, `hg graft`, `kubectl cordon`, the Windows reserved name AUX, the OSS Review Toolkit `ort` binary, and Rootstock being a Bitcoin sidechain.
- Star and download counts are as of 2026-12-26.
