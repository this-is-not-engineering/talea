# Design

The detailed design of the server, one file per part. `../proposal.md` is the short version for discussion. `../research/` holds the sources and the reasoning behind the choices.

## Two choices that shape every part

**`tal` is an extra for people, and git stays the default.** `tal` covers what git cannot do:

- `tal log`, `tal cat`, `tal diff` and `tal land` without a clone;
- `tal import`;
- `tal login`, one login that also covers git;
- later, `tal checkout` for repositories too large to clone.

It does not copy git's own commands. For the design this means that nothing a person needs every day may depend on `tal`. If a feature works only through `tal`, its file must say so.

**Git compatibility stays, served by git's own programs.** Without it, every person, editor and CI system needs a new client, and that stops adoption. We do not build our own git engine yet: Mononoke's is about 17,000 lines of Rust, while Gitea and GitLab run the git binary. If the git copy becomes the bottleneck, our own engine can replace it without changing any commit id or URL. For the design this means two things. The git copy holds nothing that the native rows cannot rebuild. And no part may depend on the inner layout of the git copy, except the code that keeps and serves it.
