# Talea

> Talea is Latin for a cutting used to grow a new plant.

An open source-control server, written in Go, for teams where people and AI agents work in the same repositories.

**Status: under construction. A server of one machine runs. It does what steps 0 to 5 of the plan build, except `v1` of the protocol, and it can keep contents and snapshots in object storage, the first part of step 6.** An agent can create, read and land changesets, a stock `git` can clone, fetch and push over HTTPS and SSH, and `tal import` brings in a git repository. A branch can require checks, which `tal runner` runs. There are also forks, merge, squash, cherry-pick and revert, names of changes, Git LFS, a mirror to another forge, sign-in with an identity provider or a CI token, and the removal of a secret. Programs can use the Go package `client`. Several servers over one store are not built. No team has used it. It ran on one machine only, and no real identity provider, forge, LFS server, cloud object storage or container isolation was tried. [Try it](#try-it).

**Do not put it on the internet or give it your only copy of anything yet.** Known faults are still open; they are listed in the [build notes](docs/research/build-notes.md). No release has been made.

## What it will be

- **A native store.** History is kept as changesets in SQL: embedded SQLite, or PostgreSQL. Trees, history and blame are computed from them.
- **Git stays the default for people.** Clone, fetch and push work with a stock `git`, over HTTPS and SSH.
- **A tool API over MCP and HTTP.** Agents and products read files, commit and land changes without a clone.
- **One write path.** A push and a tool call pass the same checks.
- **Identities for agents.** An agent works with at most the rights of its owner, or under a shared identity for a role, such as `acme.reviewer`, with rights of its own.
- **`tal`**, an optional command for what git cannot do, such as `tal log` or `tal land` without a clone.

Talea is not a forge: reviews, issues, CI and web pages are products to build on it.

## Where to read

| Document | What it holds |
|---|---|
| [Proposal](docs/proposal.md) | The short version for discussion: why, how, plan, risks and decisions. **Start here.** |
| [CI proposal](docs/proposal-ci.md) | Tests before a change lands |
| [Design](docs/design/README.md) | The detailed design, one file per part, with the SQL schema |
| [Research](docs/research/README.md) | Sources, comparisons and reviews behind the choices |

Where the documents differ, the design wins.

## Try it

This needs Go 1.27, git 2.43 or newer and curl, on Linux. These commands ran as written, with SQLite, on port 8080:

```sh
# Build, configure, first start.
d=$(mktemp -d)
go build -o $d/tal ./cmd/tal
PATH=$d:$PATH
echo "{\"data_dir\":\"$d/data\",\"public_url\":\"http://127.0.0.1:8080\"}" > $d/tal.json
export TAL_TOKEN=$(tal admin init --config $d/tal.json --name ana)
export TAL_SERVER=http://127.0.0.1:8080
tal serve --config $d/tal.json 2> $d/log &
server=$!
until curl -sf $TAL_SERVER/readyz; do sleep 0.2; done; echo

# A repository and a first changeset.
tal repo create ana/shop
echo hello > $d/readme
tal changeset create ana/shop --parent none -m Start --put README.md=$d/readme | tee $d/out
id=$(tail -n 1 $d/out)
tal show ana/shop $id
tal ls ana/shop --rev $id
tal cat ana/shop README.md --rev $id

# Land it on main. A stock git clones it, with the token as the password.
tal land ana/shop $id
git -c credential.helper= -c credential.helper='!f() { echo username=ana; echo "password=$TAL_TOKEN"; }; f' \
  clone $TAL_SERVER/ana/shop $d/shop
git -C $d/shop log --format='%h %an: %s'
git -C $d/shop fsck

# A second change, landed, read without a clone.
echo 'hello again' > $d/readme
tal changeset create ana/shop --parent $id -m 'Say more' --put README.md=$d/readme | tee $d/out
id=$(tail -n 1 $d/out)
tal land ana/shop $id
tal log ana/shop
tal diff ana/shop main

# A third change, with a stock git.
login='!f() { echo username=ana; echo "password=$TAL_TOKEN"; }; f'
git -C $d/shop config credential.helper "$login"
git -C $d/shop config user.name ana
git -C $d/shop config user.email ana@users.127.0.0.1
git -C $d/shop pull -q --rebase
echo bye >> $d/shop/README.md
git -C $d/shop commit -q -a -m 'Say bye'
git -C $d/shop push
tal log ana/shop

# A token for an agent, which then uses the tools over MCP.
tal principal create agent ana.claude --display Claude
agent=$(tal agent token claude --in ana/shop --right read --right write --hours 1)
echo "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"file_read\",\"arguments\":{\"repo\":\"ana/shop\",\"rev\":\"$id\",\"files\":[{\"path\":\"README.md\"}]}}}" |
  TAL_TOKEN=$agent tal mcp

# Check, back up and stop.
tal verify --config $d/tal.json
tal backup --config $d/tal.json $d/backups
kill $server
wait $server
```

For git over SSH, set `"ssh_addr": "127.0.0.1:8022"` in `tal.json`, register a key with `tal ssh-key add <file.pub>`, with the private key beside that file or in `ssh-agent`, and use `ssh://git@127.0.0.1:8022/ana/shop.git`.

`tal help` lists all commands. An operation without a command is called on `/v1`.

## Plan

| Step | Built |
|---|---|
| 0 | The format and the repository model |
| 1 | The store, and tools to create and read |
| 2 | Branches, landing, history and search; git clone and fetch |
| 3 | Import of git repositories. **Decision point:** go on, or return to plain git |
| 4 | `git push` over HTTPS and SSH |
| 5 | What a forge needs: required checks, forks, sign-in, LFS, removal of secrets |
| 6 | Several servers with object storage |

The [proposal](docs/proposal.md#plan) says what each step must show before the next one starts.

## Credits

Talea is built on ideas from three systems:

- **[Scion](https://www.anthropic.com/research/redesigning-source-control)** (Anthropic): the design starts from it. History is changesets on a server, and agents work through an API.
- **[Mononoke](https://github.com/facebook/sapling/tree/main/eden/mononoke)** (Meta): the data model that Scion follows, and the open example of one store that also serves git clients.
- **[Pando](https://openai.com/index/scaling-git-at-openai/)** (OpenAI): it shows how far a new server can go while people keep a stock git. We compared our choices with it.

Talea is a separate project, not affiliated with any of them.

## Take part

See [CONTRIBUTING.md](CONTRIBUTING.md) and the [code of conduct](CODE_OF_CONDUCT.md). Report security faults in private, as [SECURITY.md](SECURITY.md) says.

## License

[Apache License 2.0](LICENSE).
