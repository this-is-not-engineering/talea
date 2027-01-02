# Access: who someone is and what they may do

This part defines accounts, tokens, sign-in, rights, branch rules, path rules, limits and signatures. The main decision: **an account holds rights as rows, a token can only narrow them, and an agent works either with the rights of its owner or under a shared identity that has rights of its own.** People sign in at an outside identity provider. Our server only checks what that provider signed; it has no passwords, no login page and no OAuth server.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| Rights are rows in `grants`, given to an account or a group. A token never adds a right. | One place to look and to revoke. A leaked token is never stronger than its account. | Rights stored only on tokens. To remove a person you would have to find all their tokens. |
| An agent is an account with an owner and with no grants of its own. | "Never more than the owner" needs no check: there is nothing else to use. Every row still names the agent. | Agents as ordinary accounts with copied grants. The copies go stale when the owner loses a right. |
| A role that agents share, such as `acme.reviewer`, is a service with its own grants. Whoever has the right `assume` on it may start runs under it. Every changeset and every move of a branch or tag records the service and who started the run. | Some work belongs to a role and not to a person. The role keeps its rights when people change, and one place says what it may do. | An account with grants for each single agent: hundreds of accounts that nobody reviews. An agent that acts under the name of a person: the record would then say that the person did it. |
| Flat groups. An organisation is a group whose name owns repositories. | Removing one membership row takes away every right of the group at once. | Nested groups. Groups kept only by a product, which must then edit many grants for one change. |
| One call, `token_exchange`, turns a signed identity into our token. It serves people, CI jobs and web products. | One verifier, one place to attack and to test. | A browser flow in the server, with cookies, redirects and a client secret. |
| For MCP the server is an OAuth resource server only. | The MCP specification needs no more. The identity provider is the authorization server. | Our own authorization server: consent pages, client registration, refresh tokens, key rotation. |
| Path rules have **no exception for merges**. They apply to protected branches only. | Both exceptions that we tried were broken in probes. Without one there is nothing to attack, and ordinary work still passes. | "A path that was merged from a protected branch is free", and a tighter form of it. See the attacks below. |
| "Who may land on this branch" is a path rule on the whole tree. | One table and one algorithm for both questions. | A second list of allowed people on each branch. |
| No right skips a branch rule. An administrator changes the rule, and that is recorded. Only an import and a follow skip rules, and only while nobody writes here. | A silent bypass is what an audit cannot find. | Bypass lists. |
| An approval is a required check that a product reports. | Who counts as an owner, and how many must agree, is product policy. The base only needs "yes, for this content". | An approvals table in the base. |
| No callback to outside programs, for sign-in or for admission. | A call to a stranger inside the branch lock makes every push depend on their uptime. | `Authenticate` and `Admit` callbacks. |
| Read permission is for a whole repository. This is final. | Clone, tree ids, diff, blame and forks all show more than one directory. | Read rules by directory. |
| The server signs every commit it writes, with one SSH key. | A rebase drops the author's signature. Without ours, agent commits look unverified in every clone. | Signing nothing. Signing later is impossible: the signature is inside the hashed `Tail`. |

## Accounts

An account is a row in `principals`. There are four kinds in use:

| Kind | What it is | Tokens | Grants | Example |
|---|---|---|---|---|
| `person` | A human | Yes | Own, and those of its groups | `ana` |
| `agent` | A program that acts for its owner | Yes | None. It uses its owner's. | `ana.claude` |
| `service` | A program that acts for nobody: CI, a review tool. Or a role that agents take on | Yes | Own, and those of its groups | `acme.runner`, `acme.reviewer` |
| `group` | An organisation or a team | Never | Yes, for all members | `acme`, `acme.core` |

A fifth kind, `retired`, only blocks an old name, so that nobody can take it over.

**Names.** Each part is `[a-z0-9]` and then up to 38 of `[a-z0-9-]`. A person or group with no dot in its name can own repositories: `ana/notes`, `acme/shop`. A name with one dot belongs to the account before the dot, which is its `owner_id`. So `ana.claude` is Ana's agent, and `acme.core` is a team of `acme`. Agents, teams and most services have a dot. A service of the operator may have none. An agent's owner is a person or a service. An `owner_id` never changes. A group member is a person or a service.

These names are reserved, because they are paths of the server or would mislead: `admin`, `api`, `git`, `hooks`, `mcp`, `root`, `system`, `tal`, `v1`, `v1beta`. `principal_create`, `principal_set` and the first sign-in refuse them.

`display` is empty, or follows the rule for names in `format.md`: 1 to 255 bytes, without control characters, `<` and `>`. It goes into commits.

**Rename.** `principal_set` with `new_name` is one transaction. It locks the repositories of this owner in the order of `repo_id`, then the account row. It changes the name, `repos.owner` and the dotted names below it, and inserts a `retired` row for each old name. `repo_create`, `repo_fork` and `repo_rename` read the owner's row `FOR KEY SHARE` in their own transaction. Without that, a repository made at the same moment keeps a name that no account has. SQLite has one writer and needs nothing.

**Erase a person.** Accounts are never deleted, only disabled, because history points to them. `principal_set` with `erase` disables the account, renames it to `gone-<8 hex digits>`, empties `display`, and deletes its emails and identities. The rows in `access_changes` stay, with the addresses, the subjects of the identity provider and the names that they hold. The names in its `retired` rows become `erased:<SHA-256 of the name in hex>`. A new account may not take a name whose hash is there. So a stranger cannot take over old clone URLs, and nobody reads the name in the table. Someone who has the database can still test a guess. The name in commits and in `access_changes` is text; the removal takes it out (`removal.md`).

**Who an agent acts for** needs no extra column in the log rows: `principal_id` names the agent, and its owner is fixed. **Model, workflow and run** are one free text, `tokens.label`, at most 200 bytes, for example `model=x workflow=triage run=812`. The server copies it to `acting_for` in `origins` and `ref_moves`. It is a claim of whoever made the token. No rule reads it.

**Who started a run** under a shared identity is not a claim. The server takes it from the token chain and writes it to `launched_by` in `origins` and `ref_moves`. See "Shared identities for agents".

**Anonymous** is a real value in Go, not a missing one. A nil caller is always refused. An anonymous caller can only read public repositories, and only when the operator sets `anonymous_read`. Otherwise "public" means every signed-in account.

## Data

Follows the rules at the top of `schema.sql`: random ids have 16 bytes, and the `/*sqlite */` comments are opened for SQLite.

```sql
CREATE TABLE principals (
  principal_id BYTEA  NOT NULL PRIMARY KEY CHECK (length(principal_id) = 16),
  kind         TEXT   NOT NULL,          -- 'person', 'agent', 'service', 'group', 'retired'
  name         TEXT   NOT NULL UNIQUE,   -- 'ana', 'acme', 'ana.claude', 'acme.runner'
  display      TEXT   NOT NULL,          -- for people to read; may be empty
  owner_id     BYTEA  REFERENCES principals (principal_id), -- the name before the dot; never changes
  created_by   BYTEA,                    -- NULL: made by `tal admin init` or by its own first sign-in
  created_at   BIGINT NOT NULL,
  disabled_at  BIGINT
) /*sqlite STRICT */;
CREATE INDEX principals_by_owner ON principals (owner_id);

CREATE TABLE group_members (
  group_id     BYTEA  NOT NULL REFERENCES principals (principal_id),
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id), -- a person or a service
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (group_id, principal_id)
) /*sqlite WITHOUT ROWID, STRICT */;
CREATE INDEX group_members_by_member ON group_members (principal_id);

CREATE TABLE emails (
  email        TEXT   NOT NULL PRIMARY KEY, -- lower case; used to compare
  shown        TEXT   NOT NULL,             -- as given; used in commit lines
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id),
  is_primary   BIGINT NOT NULL,
  proven_by    TEXT   NOT NULL,             -- issuer URL, or 'admin'
  created_at   BIGINT NOT NULL
) /*sqlite STRICT */;
CREATE INDEX emails_by_principal ON emails (principal_id);

CREATE TABLE identities (                -- sign-in: which account an outside identity is
  issuer       TEXT   NOT NULL,
  subject      TEXT   NOT NULL,
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id),
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (issuer, subject)
) /*sqlite WITHOUT ROWID, STRICT */;

CREATE TABLE tokens (
  token_hash   BYTEA  NOT NULL PRIMARY KEY CHECK (length(token_hash) = 32), -- SHA-256 of the whole text
  token_id     BYTEA  NOT NULL UNIQUE CHECK (length(token_id) = 16),        -- safe to show and to log
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id),
  parent_id    BYTEA  REFERENCES tokens (token_id),
  ssh_key_id   BYTEA,                    -- made for this SSH key, for git-lfs; no foreign key, see text
  scope        TEXT   NOT NULL,          -- JSON list of scope items, or 'null' for no narrowing
  label        TEXT   NOT NULL,          -- claim of whoever made it: model, workflow, run
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  expires_at   BIGINT NOT NULL,
  revoked_at   BIGINT,
  last_used_at BIGINT                    -- written at most once an hour
) /*sqlite STRICT */;
CREATE INDEX tokens_by_principal ON tokens (principal_id, expires_at);
CREATE INDEX tokens_by_parent    ON tokens (parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX tokens_by_expiry    ON tokens (expires_at);

CREATE TABLE ssh_keys (
  fingerprint  BYTEA  NOT NULL PRIMARY KEY CHECK (length(fingerprint) = 32), -- SHA-256 of the key's wire form
  key_id       BYTEA  NOT NULL UNIQUE CHECK (length(key_id) = 16),
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id),
  token_id     BYTEA  NOT NULL,          -- the token that registered it; no foreign key, see text
  public_key   BYTEA  NOT NULL,
  scope        TEXT   NOT NULL,
  label        TEXT   NOT NULL,
  created_at   BIGINT NOT NULL,
  expires_at   BIGINT NOT NULL,
  revoked_at   BIGINT,
  last_used_at BIGINT
) /*sqlite STRICT */;
CREATE INDEX ssh_keys_by_principal ON ssh_keys (principal_id);

CREATE TABLE trusts (                    -- which CI jobs may act as a service without a stored secret
  trust_id     BYTEA  NOT NULL PRIMARY KEY CHECK (length(trust_id) = 16),
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id), -- a service
  issuer       TEXT   NOT NULL,          -- one of the configured issuers
  claims       TEXT   NOT NULL,          -- JSON object: claim name to exact text
  scope        TEXT   NOT NULL,
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL
) /*sqlite STRICT */;
CREATE INDEX trusts_by_principal ON trusts (principal_id, issuer);

CREATE TABLE grants (
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id), -- person, service or group
  scope        TEXT   NOT NULL,          -- 'server', 'owner:<hex principal_id>', 'repo:<hex repo_id>', 'service:<hex principal_id>'
  right_name   TEXT   NOT NULL,
  pattern      TEXT   NOT NULL,          -- ref for 'land', check name for 'check_report', else ''
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  expires_at   BIGINT,
  PRIMARY KEY (principal_id, scope, right_name, pattern)
) /*sqlite WITHOUT ROWID, STRICT */;
CREATE INDEX grants_by_scope ON grants (scope);

CREATE TABLE ref_rules (                 -- a row makes every matching ref protected
  repo_id      BYTEA  NOT NULL REFERENCES repos (repo_id),
  pattern      TEXT   NOT NULL,          -- 'refs/heads/main', 'refs/heads/release/*'
  check_name   TEXT   NOT NULL,          -- required check; '' only protects
  on_result    BIGINT NOT NULL,          -- 1: only a check on the new tip counts, not one on its source
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, pattern, check_name)
) /*sqlite WITHOUT ROWID, STRICT */;

CREATE TABLE path_rules (                -- a row makes every matching ref protected, too
  repo_id      BYTEA  NOT NULL REFERENCES repos (repo_id),
  pattern      TEXT   NOT NULL,
  path         BYTEA  NOT NULL,          -- empty: the whole tree; 'docs'; 'ci.sh'. No slash at the end
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id), -- person, service or group
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, pattern, path, principal_id)
) /*sqlite WITHOUT ROWID, STRICT */;

CREATE TABLE limits (                    -- only where a principal differs from the built-in number
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id),
  name         TEXT   NOT NULL,
  value        BIGINT NOT NULL,
  PRIMARY KEY (principal_id, name)
) /*sqlite WITHOUT ROWID, STRICT */;

CREATE TABLE signing_keys (              -- public halves only
  public_key   TEXT   NOT NULL PRIMARY KEY, -- 'ssh-ed25519 AAAA…'
  valid_from   BIGINT NOT NULL,
  valid_until  BIGINT                    -- NULL: in use
) /*sqlite STRICT */;

CREATE TABLE access_changes (            -- append only
  change_id    BYTEA  NOT NULL PRIMARY KEY CHECK (length(change_id) = 16),
  created_at   BIGINT NOT NULL,
  principal_id BYTEA  NOT NULL,
  token_id     BYTEA,
  repo_id      BYTEA,                    -- NULL: not about one repository
  operation    TEXT   NOT NULL,
  input        TEXT   NOT NULL           -- JSON input of the operation; never a secret
) /*sqlite STRICT */;
CREATE INDEX access_changes_by_time ON access_changes (created_at);
CREATE INDEX access_changes_by_repo ON access_changes (repo_id, created_at);
```

`repos.visibility` has two values: `private` and `public`. Changing the rows of `grants`, `ref_rules` and `path_rules` for a repository first locks the repository row (`FOR NO KEY UPDATE`), so a branch move sees either the old rules or the new ones.

The job `expire` deletes a token row 400 days after it expired, once no other token names it as parent, and a key row 400 days after the key expired. For that reason `ssh_keys.token_id` and `tokens.ssh_key_id` have no foreign key. A key lives at most 366 days, so its token's row is always there while the key can be used. A row that is named and missing means "refused".

## Rights

The final list. A right on a repository always includes `read` of it. `assume` is not a right on a repository.

| Right | Pattern | Allows | Checked in |
|---|---|---|---|
| `read` | | Every read, clone and fetch, events, check results | The start of each read operation; the git handler before it starts `upload-pack` |
| `write` | | Create drafts, upload contents | `changeset_create`, the upload handler, git `pre-receive` |
| `land` | ref | Create or move a matching branch, create a matching tag, delete a matching unprotected branch | `moveRefs` |
| `push_others` | | Push new commits whose committer is someone else | git `pre-receive` |
| `check_request` | | Ask for a check, which runs code on a runner. A refused `land` or push asks for the missing ones without this right (`checks.md`). | `check_set` |
| `check_report` | check name | Report `pass` or `fail`; claim that check | `check_set`, `claim` |
| `import` | | Import and follow | The import and follow operations, `moveRefs` |
| `repo_admin` | | `read`, `write`, `land` on all refs, `push_others`, `check_request`, `import`; grants, rules, visibility, archive, rename, delete, and the block of a secret (`removal.md`). On an owner name: also the teams, services and members of that owner. | Each administration operation |
| `repo_create` | | Create, fork or move a repository under an owner name | `repo_create`, `repo_fork`, `repo_rename` |
| `principal_admin` | | Create and disable people, groups and services; change members; register emails; set limits. For a program that manages accounts. | The operations below |
| `assume` | | Start runs under one service | `token_create` with `as`, and every request of such a run |
| `server_admin` | | Everything above except `check_report` and `assume`; removal of secrets; server settings | Everywhere |

- **`check_report` is never implied.** An administrator who wants to report a check must have the grant. So an agent of an administrator cannot pass its own test by accident.
- Without `principal_admin` a program that manages accounts would need `server_admin`, which includes the removal of secrets.
- A right is given in one of three places: `server`, `owner:<id>` (all repositories of that owner, future ones included), or `repo:<id>`. `principal_admin` and `server_admin` exist only on `server`. `assume` has a place of its own, `service:<id>`, and exists only there.
- A pattern is an exact name, or a prefix that ends in `*`. There is no other wildcard.
- Who may give a right: `repo_admin` of the repository or of the owner, for grants there. `server_admin` for grants on `server`. For `assume`: `repo_admin` on the owner of the service, or `server_admin` if it has no owner. A grant to an agent is `invalid`. So is a grant on `server` to a name with a dot: whoever administers the name before the dot makes its tokens and chooses its members.
- A new person gets `repo_admin` and `repo_create` on their own name. A new repository gets one row in `ref_rules` that protects its default branch. A fork gets the same, and copies no grants and no other rules.

**A fork of a private repository** needs `read` on the fork **and** on its source. Someone who leaves the organisation then cannot read the fork they kept. The check on the source looks at the account, not at the token, so a token for the fork alone is enough. It follows `forked_from` up to the first public repository, and answers "no" after 10 levels.

The source can disappear. Until the purge its row is still there, so its grants still decide. When a **private** source is purged, `forked_from` keeps its id, and a source that is gone counts as unreadable: only a grant on `server` opens the fork. Otherwise a person who left would get the fork back on the day the source is deleted. A `server_admin` can clear `forked_from` with `repo_set` and so give the fork to its owner. When a **public** source is purged, the purge clears `forked_from` in its forks, because everyone could read it.

## Tokens

**Format.** `tal_` and 58 letters: base32 (lower case, no padding) of 32 random bytes and the CRC-32 (IEEE) of `tal_` plus those bytes. 62 characters in all. Example of a made-up one: `tal_sq67pu6dp6huv2zci3gvugij7gxhrplnqvq2vrncbjs46vae2qpiaai75m`. The prefix lets secret scanners find it: `\btal_[a-z2-7]{58}\b`. The checksum tells a real token from noise without a database call. Nothing in the text says whose it is.

**Storage.** Only `SHA-256(text)` is stored. A slow password hash is not needed, because the text has 256 random bits. The lookup is by the hash, so no comparison leaks the token through time. The text is shown once.

**Scope** is a JSON list. A request passes when **one** item allows all of it. `null` means no narrowing.

```go
type ScopeItem struct {
	In     []string `json:"in"`               // same words as grants.scope
	Rights []string `json:"rights"`
	Refs   []string `json:"refs,omitempty"`   // for land; none means no ref
	Paths  []string `json:"paths,omitempty"`  // for write and land; none means every path
	Checks []string `json:"checks,omitempty"` // for check_report; none means no check
}
```

Callers send `owner/name`, `owner/*` or `*`. The server stores ids, so a token never moves to a new repository with an old name. `land` without `refs`, or `check_report` without `checks`, is `invalid` at creation. A person's login token may have `null`. A token for an agent must have a list. `repo_admin` in a list covers all refs, but no checks. For `assume` the caller sends `service:acme.reviewer`. An item with `assume` names only services and no other right; anything else is `invalid`.

One word exists only in scopes: `credentials`. It allows SSH keys, email changes, and tokens that outlive this one. Every token of the chain must allow it at that moment. A list allows it by naming it. `null` allows it only in the first 10 minutes of the token. After that the person signs in again, and `tal` starts this by itself. So a stolen login of yesterday cannot make a token for a year.

**Life.**

| Token | Made by | Default | Maximum |
|---|---|---|---|
| Login of a person | `token_exchange` | 7 days | 7 days |
| Agent run | `token_create` from the owner's token | 2 hours | 7 days |
| Run under a shared identity | `token_create` with `as` | 2 hours | 7 days, and never longer than its parent |
| CI job | `token_exchange` with a trust | 1 hour | 12 hours |
| git-lfs over SSH | The server, for `git-lfs-authenticate` | 1 hour | 1 hour |
| Service, or a person's script | `token_create` with `credentials` | 90 days | 366 days |

Every token expires, and none outlives its parent unless the parent has `credentials`. A token made with `as` never does, also not then. **Rotation** is two calls: create the new one, then revoke the old one; both work in between. There is no renewal call.

**Child tokens.** A token made from another one stores `parent_id`. Every request checks the scope of **each** token up the chain, at most 4. The server therefore never has to prove that one scope is inside another, which is hard to get right. A child that asks for more simply gets nothing more. `for` in `token_create` names the caller itself, an agent that the caller owns, or a service that the caller administers. Only `server_admin` can name another person, or a service without an owner; that is how a person gets a token on a server without sign-in. So an agent can make narrower tokens for its helpers, under its own name, and can never make one in the name of its owner. A token that `for` makes for another account has no parent if that account is a service or a person: it must survive the token of whoever made it. Every other token has one: a token for the caller's own account, also when the caller is a service; a token for the caller's agent; and a token made with `as`.

**Token for git-lfs.** A person who uses SSH needs a token for the HTTPS side of git-lfs (`large-files.md`). The server makes one for the account of the key, with `ssh_key_id` and no parent. Its scope is one repository with `read`, or `read` and `write`. The scope and the revocation of the key, and those of the token that registered the key, count as well.

**End.** `token_revoke` stops a token and all its children and keys at the next request, because the chain is read each time. `tal logout` only ends the token itself (`expires_at = now`): running agents and SSH keys go on. Disabling an account stops all its tokens, keys and agents.

**First token.** `tal admin init` writes to the database directly, on the server's machine. It creates a person with `server_admin` and prints one token for 90 days, whose scope names `server_admin` and `credentials`. It works again later, for an operator who lost access. The list does not name `assume`, so neither this token nor one that is made from it can use `as`.

### Where each credential is accepted

| Door | Accepted |
|---|---|
| `/v1`, `raw`, uploads | `Authorization: Bearer tal_…` |
| `/mcp` | The same, or an access token of the identity provider for this server (below) |
| git over HTTPS | Basic, with a `tal_…` token as the password. The user name is ignored. |
| git over SSH | A registered key. The user name is `git`. |
| `tal mcp` (stdio) | The `tal_…` token in `TAL_TOKEN`, sent on to `/mcp` of the server in `TAL_SERVER` and to no other host. These two are its only settings; it never reads the keychain. |

A token in a URL is refused. A request with no credential gets 401 for everything that is not a read of a public repository with `anonymous_read` on. That covers a **push to a public repository**, its first request `info/refs?service=git-receive-pack` included, and names that do not exist. Git asks for a password and calls its credential helper only after a 401; after a 403 it stops. For git the answer has `WWW-Authenticate: Basic realm="Talea"`, for `/v1` it has `Bearer`. A bad credential is also 401. The error code in both is `denied`.

## Sign-in

### Configuration

The complete file is in `servers.md`. This part reads `public_url` and owns two fields:

```json
{
  "anonymous_read": false,
  "issuers": [
    { "url": "https://login.example",
      "people": { "client_id": "tal-cli", "web_clients": ["review-web"], "sign_up": false },
      "mcp_audience": "https://tal.example/mcp" },
    { "url": "https://token.actions.githubusercontent.com" }
  ]
}
```

Only the operator can add an issuer, because the server fetches its keys. At start the server refuses a URL that is not `https` or has a user, a query or a fragment, a URL that stands twice, an empty client id, and an `mcp_audience` equal to one of the client ids or to `public_url`. A repository administrator can only choose among these issuers.

### `token_exchange`

Input: `token`, and optional `as`, `scope`, `label`, `seconds`. It needs no authentication. The input is at most 16 KiB. `scope` together with `as` is `invalid`.

1. Read `iss` from the token without trusting it. Find the configured issuer with exactly that text. If there is none, answer `denied`.
2. Verify with `github.com/coreos/go-oidc/v3`: signature with a key from the issuer, algorithm RS256 or ES256, `iss`, `exp` (with 60 seconds of tolerance through `Config.Now`), `nbf`; `iat` at most 60 seconds ahead. Never `none` and never HS256. If the keys cannot be fetched, the answer is `unavailable`.
3. **Without `as`, a person.** The issuer must have `people`. `aud` must contain `client_id` or one of `web_clients`; `azp`, if present, must be one too. `aud` must not contain `mcp_audience`: an access token for `/mcp` has less than a login and must not become one. `iat` must be at most 10 minutes old, with 60 seconds of tolerance.
4. Look up (`iss`, `sub`) in `identities`; `sub` has at most 255 bytes. The `sub` of a CI job is not stored there and has no such limit. Only a person that is not disabled signs in. If the row is missing and `sign_up` is off, answer `denied`: "no account; ask the operator". If it is on, create the person, the row and the two grants in one transaction. `display` is the claim `name` without the characters that are not allowed. If the identity is removed or the person erased while the call runs, the answer is `denied`.
5. If `email_verified` is true and the address is free, insert it in `emails`. An address that belongs to someone else is left alone. **An email never selects an account**; only (`iss`, `sub`) does.
6. **With `as`, a CI job.** `as` names a service. `aud` must be exactly `public_url`. Take the service's rows in `trusts` for this issuer, oldest first. The first row that matches counts: each claim it lists is in the token with exactly that text. No row: `denied`, with the same text as for an unknown service.
7. Insert the token row and return the text, its id, the account name and the expiry. A person's token gets the asked `scope`, or `null`. A job's token gets `trusts.scope`. Write the call to `access_changes`, with the issuer and `sub`, without the token.

The library fetches the issuer's keys again for every token it cannot verify. In a probe 50 forged tokens caused 14 requests to the issuer. A small `http.RoundTripper` that answers a repeated fetch from memory for one minute reduced it to 1. The server uses it. A key that the issuer changed is then accepted up to one minute late. Only an answer 200 with JSON is remembered, so a maintenance page is not. A provider that fails is asked again by the next request, and requests that wait at the same moment share one fetch.

The new name comes from `preferred_username`, else from the part of the email before `@`, else `user-` and 6 random letters. Letters that are not allowed are dropped. A taken or reserved name gets `-2`, `-3` and so on.

**An account that exists** gets its sign-in with `identity_set` (`tal identity set <account> --issuer <url> --subject <sub>`), also where `sign_up` is off. Only `server_admin` may call it, because whoever holds the identity is the account; adding needs `credentials`. An agent cannot add one to its owner, or it could sign in as its owner; removing is allowed. This stops a mistake, not an agent with `server_admin` and `credentials`: it can make a token for another administrator with `token_create`, and that one can add the identity. The project owner decided to allow this (2026-12-30). Give an agent both only if it may do everything that its owner may. The issuer must be a configured one, the account a person, the subject 1 to 255 bytes, and an identity of another account is `conflict`. Adding the same one again changes nothing. Removing an identity does not end the tokens that were already issued. A login token lives up to 7 days; `token_revoke` ends it. No operation lists identities.

### People: `tal login`

`GET /v1/sign_in` returns the issuer URLs and the `client_id`. `tal` is a public OAuth client of the identity provider and talks to it directly:

- With a browser: it listens on `127.0.0.1` with a random port, opens the provider's page, and takes the code with PKCE (S256) and `state`.
- Without one, or with `--device`: the device flow. It prints a short code and a URL and waits.

Either way `tal` receives an ID token, calls `token_exchange`, and keeps only our token, in the system's keychain, in an entry for this scheme and host, with the token id, the account and the issuer. It makes itself git's only credential helper for this address, in the global configuration. `tal logout` ends the token and removes the entry and the helper. Our server never sees the provider's code, refresh token or password.

`tal login [<url>] [--device] [--issuer <url>]`: `--issuer` is needed when the server has several issuers for people. When `tal` signs in again by itself, it takes the issuer of the last time, or the only one if that has gone. If that sign-in is of another account than the kept one, it keeps nothing and the command stops with an error that names both. The keychain is `secret-tool` on Linux and `security` on macOS. Without one, `tal login` refuses before the sign-in, also with `--device`, and says to set `TAL_TOKEN`. With a provider that offers neither flow, the operator makes the token with `token_create`.

This is the only sign-in that needs `tal`. A person who uses only git can get a token from a web page that calls `token_exchange`, or from the operator.

### Web products

A web product signs its user in at the same provider, with its own client id. It sends the user's ID token to `token_exchange` and keeps our token on its server, never in the browser. It then acts **as that user**, and all rules apply to the user. The operator lists the product in `web_clients`; a listed product can do all that its signed-in users can do, so this list is a list of trusted programs.

A product with its own accounts and passwords must be an OpenID Connect issuer itself, for example with Dex, Keycloak or Ory Hydra. Some code hosts offer a user login that is plain OAuth with no ID token; Dex can stand between.

### MCP clients that speak OAuth

This follows the MCP authorization specification of revision 2026-07-28.

- With an `mcp_audience`, the server publishes the metadata at `/.well-known/oauth-protected-resource/mcp`:

```json
{ "resource": "https://tal.example/mcp",
  "authorization_servers": ["https://login.example"],
  "scopes_supported": ["read"],
  "bearer_methods_supported": ["header"] }
```

- A call without a token gets 401 with `WWW-Authenticate: Bearer resource_metadata="…", scope="read"`.
- **Audience.** The access token must be a signed JWT from that issuer, with `mcp_audience` in `aud` and an `exp` at most 24 hours ahead. An access token that is not a JWT is refused. The token is used here and never sent on.
- **Account.** (`iss`, `sub`) selects the person. It never signs anyone up, or a client that still holds a token would undo an erasure: without an identity the answer is 401. At an issuer without `people`, only `identity_set` links a person. `acting_for` becomes `oauth client <client_id or azp>`.
- **Scopes** are the right names `read`, `write`, `land` and `check_request`. They become one scope item on `server`, with all refs and all paths. Other words are ignored. A token with none of the four can do nothing. Administration is never possible through such a token.
- **Step-up.** Before the MCP library runs, a small handler reads the tool name from the `Mcp-Name` header, or without it from the body of a `tools/call`, and compares the tool's right with the scopes. If one is missing it answers 403 with `error="insufficient_scope"`, `scope="…"` and `resource_metadata`. The library checks that the header and the body name the same tool. This answer is only for a missing **scope**. A person who lacks the **right** gets a normal `denied` result, because a new token would not help.
- **Client registration** is between the client and the provider: a client id document, or a client registered by hand. Dynamic registration is deprecated in this revision. Our server takes no part.
- Without an `mcp_audience`, the 401 is a plain `Bearer` and there is no metadata document. The client is set up with a `tal_…` token in its header. This also covers providers that cannot put our URL in `aud`.

### CI jobs without a stored secret

An administrator creates a service, gives it grants, and adds a trust:

```
tal trust add acme.deploy --issuer https://token.actions.githubusercontent.com \
    --claim repository_id=123456 --claim ref=refs/heads/main \
    --in acme/shop --right read
```

The job asks its CI for an ID token with the audience `https://tal.example`, and calls `token_exchange` with `as: "acme.deploy"`.

- `tal trust add`, `tal trust remove` and `tal trust list <service>` are `trust_set` and `trust_list`. A second trust with the same service, issuer and claims replaces the first, and removing names these three. Adding needs `credentials` and a configured issuer.
- A trust has 1 to 20 claims. Its scope is a list, as for a token, without `credentials`.

- A trust must list one claim that names the project: `sub`, `repository_id`, `repository`, `project_id` or `project_path`. Else it is `invalid`. A public CI service signs for all its users, so a trust on `ref` alone would let every project in the world act as this service.
- Values are compared as whole text. There is no wildcard.
- Use the claims that cannot be renamed: `repository_id` on GitHub, `project_id` on GitLab. Add `ref`, or `ref_protected` on GitLab. Without a branch claim, every branch of that CI project may act as the service. On GitHub add `event_name=push` too: a workflow of the kind `pull_request_target` runs with the `ref` of the base branch, and may handle a stranger's code.
- GitHub changed its default `sub` for repositories created after 15 July 2026, so a trust on `sub` is fragile.

### What a run of an agent looks like

```
tal agent token claude --in acme/shop --right write --right land \
    --ref 'refs/heads/agent/*' --path docs --hours 2 --label 'model=x run=812'
```

This is `token_create` with `for: "ana.claude"`. The agent account is created on first use. The run can write drafts and `agent/*` branches in one repository, under `docs`, for two hours, and never more than Ana can do herself.

### Shared identities for agents

`ana.claude` is right for Ana's own work. A role that many people start, such as review, triage or release, gets a service of its own. It is one service for each role, not one for each agent. `label` says which model and run it was.

```
tal principal create service acme.release
tal grant set acme.release --in acme/shop --right land --ref 'refs/heads/release/*'
tal grant set acme.core --in service:acme.release --right assume

tal agent token --as acme.release --in acme/shop --right land \
    --ref 'refs/heads/release/*' --hours 2 --label 'model=x run=813'
```

An administrator of `acme` runs the first three. Then each member of `acme.core` can run the last one, which is `token_create` with `as: "acme.release"`. The run may land on `release/*`, also when its starter may not. That is the purpose: **to give someone `assume` is to give them what the service may do.**

- **The caller** needs `assume` on the service, from a grant to their account or to one of their groups. For an agent the grant of its owner counts. Every token of the caller's chain that has a list, of whatever account, must also name `assume` on that service; `null` allows it. So a narrow token without it cannot change identity. `May` does not answer this, because no repository is involved: `token_create` tests the scopes and the grant, and step 3 of "From token to caller" tests the grant again on each request.
- **The parent** is the caller's token. Its scope still counts in every request, as for each child token. Taking on an identity changes whose grants count, and never widens a token. An access token of the identity provider has no row and cannot be a parent.
- **The scope** must be a list. Only `read`, `write`, `land` and `check_request` work, whatever the service holds. Administration, `import`, `push_others` and `credentials` do not. `check_report` does not either: whoever starts a run also writes its instructions, and could so approve their own change. A service that reports checks gets its token from its administrator or from a trust, never from a person who asks for it.
- **Grants on `server`, of the service or of its groups, do not count** in such a run. Otherwise the administrator of a team that may assume the service could reach the whole server.
- **No second step.** Such a token can make tokens with `for` set to its own account, and no others. It cannot use `as`. So a run has exactly one starter.
- **Operations.** Of the operations below it can call `whoami`, `rule_list` and `token_create`, and `token_list` and `token_revoke` for itself and its children only. It cannot touch the runs of other people under the same service.
- **It ends** at the next request after the starter's token is revoked, the starter or the owner of a starting agent is disabled, or `assume` is taken away, also by leaving the group. Nothing is left behind, so `left` does not list it.

**The record.** `principal_id` is the service, and `launched_by` is the account that used `as`: `ana`, or `ana.claude` if Ana's agent did it. `changeset_get` and `ref_log` show both. For other writes, such as asking for a check, the row names only the service, and the request log has the starter. The commit has only the service in its committer line, so a git clone does not show the starter. A token that an administrator made with `for` has no starter. Its `launched_by` is NULL, and `tokens.created_by` says who made it.

**A `git push`** in such a run follows the rule for pushed commits: the committer address must belong to the service. The run sets `user.email` to the service's address.

### What the server must not become

It has no passwords, login page, sessions, consent page, second factor, password reset, SAML, LDAP, SCIM or mail. It issues no ID tokens, and nobody else should accept a `tal_` token. A directory sync, such as SCIM, is a product with `principal_admin` that calls `principal_set` and `member_set`. That call, and not the 7 days of a login token, is how a person who leaves is locked out: SSH keys and running agents stop with it. What stays is in `left`, see "Operations".

## Emails and SSH keys

**Emails** matter for two things: the committer line that the server writes, and the check on pushed commits. An address enters in two ways: the identity provider says it is verified, or a holder of `principal_admin` registers it. The server sends no mail. An address belongs to one account. Every account also has a built-in one, `<name>@users.<host>`, which needs no row. `<host>` is the host of `public_url` in lower case and without the port, so `https://Tal.example:8443` gives `ana@users.tal.example`.

- *Written commits and tags.* The committer line, and the tagger line of a tag that the server makes, hold the display name and the primary address. If `display` is empty, the name is the account name, such as `ana.claude`. Without a primary address, and always for an agent, the address is the built-in one. So every account has both.
- *Pushed commits.* The committer address of each commit that this repository does not have yet must belong to the account that pushes. For an agent, its owner's addresses count as well. Two exceptions: the right `push_others`, and, in a fork, commits that the source already shows to this caller. The second one makes "update my fork" work without a special right.

**SSH keys.** Accepted: `ssh-ed25519`, `ecdsa-sha2-nistp256`, their security-key forms, and RSA of at least 3072 bits. A key gets a scope like a token, stays bound to the scope and the revocation of the token that registered it (but not to its expiry), and lives 366 days at most. It needs `credentials`. One key belongs to one account, because the key alone says who connects. `authorized_keys` options are refused. The key is only for git; it is not used to judge signatures on people's commits.

**Proof of the private key.** `ssh_key_add` also takes `proof`: the output of `ssh-keygen -Y sign -n talea-ssh-key`, with this key, over the line `talea ssh key of <account>@users.<host>`. So nobody can register the public key of another person and receive that person's connections. An `ssh-rsa` signature, which uses SHA-1, is refused. `tal ssh-key add <file.pub>` makes the proof with the private file beside it, or with `ssh-agent`. The limits of a connection are in [git-side.md](git-side.md), "SSH details".

## May this caller do this?

```go
type Caller struct {
	Principal   RowID // who: recorded in every row
	For         RowID // whose grants count: the owner of an agent, else the same
	Launcher    RowID // who started a run under a shared identity, else none; recorded as launched_by
	Anonymous   bool
	Layers      [][]ScopeItem // one for each token and key in the chain that has a scope
	Credentials bool          // every token of the chain allows `credentials` now
	TokenID     RowID         // the token that was sent; rows of other tables record it as token_id
	KeyID       RowID         // or the SSH key that was used; recorded in the same columns
	Label       string
	Via         string // the door: "mcp", "http", "git_https" or "git_ssh"; empty in a job
}

type Ask struct {
	Right, Arg string // Arg: ref or check name
	Path       *[]byte
}

// Repo is what May must know about a repository, read in the same transaction.
type Repo struct {
	ID, Owner  RowID  // Owner: the account whose name is in repos.owner
	Visibility string // "private" or "public"
	ForkedFrom *RowID // nil: not a fork. May reads the source itself
}

type Answer int

const (
	NoGrant Answer = iota // the zero value refuses
	NoScope
	Yes
)

// Credential is what a request brought. Exactly one of the first six fields is set.
type Credential struct {
	Token       string      // the text `tal_…`
	Fingerprint []byte      // the SSH key that signed the connection
	TokenID     RowID       // on the home and in the job of an import: a token by its row
	KeyID       RowID       // the same for an SSH key
	OAuth       *OAuthToken // an access token of the identity provider, already verified
	Anonymous   bool
	NoExpiry    bool // only in the job of an import: do not test expires_at
}
type OAuthToken struct {
	Principal RowID
	Scopes    []string
	Client    string
}

// Resolve makes the caller. Its only error for the client is ErrToken, "token is not valid".
func Resolve(ctx context.Context, tx *sql.Tx, cr Credential, via string) (*Caller, error)

// May answers one question. An error means that the database failed; the answer is then NoGrant.
func May(ctx context.Context, tx *sql.Tx, c *Caller, a Ask, r *Repo) (Answer, error)

// Step is one changeset on the first-parent chain, with the paths of its rows in changeset_files.
type Step struct {
	Changeset ID
	Paths     [][]byte
}

// Refusal names the first refused path, its changeset, and the groups that may write there.
// Groups is empty if a scope of the token refused.
type Refusal struct {
	Changeset ID
	Path      []byte
	Groups    []string
}

// PathsAllowed is step 8 of "The check in moveRefs", for a protected ref. Nil, nil: allowed.
// created is true when the ref does not exist yet.
func PathsAllowed(ctx context.Context, tx *sql.Tx, c *Caller, r *Repo, ref string, created bool,
	steps []Step) (*Refusal, error)

// Sign returns the armored signature over the git bytes of a commit that has no gpgsig header yet.
// It ends with a line end. The caller inserts it as the header gpgsig (format.md).
func Sign(key ed25519.PrivateKey, commit []byte) ([]byte, error)
```

`RowID` and `ID` are types of `internal/format`. A `RowID` of 16 zero bytes means "none". `origins.via` stores both git doors as `git`. A follow and a mirror have no credential: their job reads the account itself and makes a `Caller` with `Principal`, `For` and no layers, if the account and its owner are not disabled.

`access` never reads the tables of the native store. In `moveRefs` the package `store` finds the steps and their paths in the rows, and gives them to `PathsAllowed`.

**From token to caller**, on every request, with no cache:

1. Check the shape and the checksum. Hash the text and find the row by hash. An SSH connection starts with the row of the key instead: not revoked, not expired, its scope is a layer, and then its token as in step 2.
2. Refuse if it has expired. Walk up `parent_id`: refuse if any token in the chain is revoked, or if the chain is longer than 4. The expiry of a parent does not matter. A token with `ssh_key_id` goes on with the row of that key.
3. Load the account and, for an agent, its owner. Refuse if either is disabled. If the account is a service and a token up the chain belongs to another account, the account of the nearest such token is the `Launcher`. Refuse if it or its owner is disabled, or if it (for an agent, its owner) or one of its groups has no `assume` on the service that is in force.
4. Every refusal here is 401 with one text, "token is not valid". The log has the reason.

**On another server.** A write that is forwarded to the home carries the ids of the account and of its token or key, and no rights. The home runs steps 2 and 3 again and then `May`. Only an access token of the identity provider has no row. For it the first server sends its scopes and its client name, and the home builds the one layer from them. The home refuses a caller that has neither a token, a key nor scopes and is not marked as anonymous.

**In a job.** An import may run longer than its token lives. Its job runs steps 2 and 3 with the ids in the row of `imports`, at the start of each run and again before refs move, and leaves out the test of the expiry. So a revoked token or a disabled account ends the import, and an expired token does not. A follow and a mirror have no token: only the grants of the account in `follows.principal_id` count.

**`May`** answers yes, `no_scope` or `no_grant`:

```
if caller is nil:                          no_grant
if caller.Launcher is set, and right is not one of read, write, land, check_request:
                                           no_scope
for layer in caller.Layers:
    if no single item in layer covers repo, right, ref or check name, and path:
                                           no_scope
if right is read, repo is public, and (caller is not anonymous or anonymous_read):
                                           yes
if caller is anonymous:                    no_grant
if repo is a fork of a private source:
    if the row of the source is gone:      below, count only grants with scope 'server'
    else if May(caller without layers, read, source) is not yes:
                                           that answer
for g in grants of caller.For and of its groups,
        with scope in ('server', owner of repo, repo), not expired,
        and not 'server' if caller.Launcher is set:
    if g.right is the asked right and its pattern matches, or g.right implies the asked right:
                                           yes
no_grant
```

**The answer to the caller.** If `May(read)` is not yes, every operation answers `not_found`, also for a repository that does not exist. Otherwise a missing right is `denied`, and the text names the right, the ref, and whether the token or the account lacks it.

### Examples

`acme` gives its members `write`, and `land` on `refs/heads/*`, for all its repositories. Ana is also `repo_admin` of `acme/shop`. Bob is a member. Eve left. `acme/docs` is public. The run token is the one above. The tests cover these rows, on both databases.

| # | Caller | Asks | Answer | Reason |
|---|---|---|---|---|
| 1 | Bob | `land` on `main` of `shop` | yes | Grant to the group |
| 2 | Bob | `land` on `refs/tags/v1` | no_grant | The pattern covers branches only |
| 3 | Ana | `land` on `refs/tags/v1` | yes | `repo_admin` |
| 4 | Ana | report check `test` | no_grant | Never implied |
| 5 | `acme.runner` | report `test`, then `approval` | yes, then no_grant | Pattern `test` |
| 6 | Eve | `read` of `shop` | no_grant, so `not_found` | Left the group |
| 7 | Eve | `read` of `docs` | yes | Public |
| 8 | Eve | `read` of her private fork of `shop`, before and after `shop` is purged | no_grant | She cannot read the source |
| 9 | Anonymous | `write` to `docs` | no_grant | |
| 10 | Run token | `write` to `docs/a` in `shop` | yes | |
| 11 | Run token | `write` to `src/x` | no_scope | Path |
| 12 | Run token | `land` on `main` | no_scope | Ana could; this token cannot |
| 13 | Child of the run token, scope "all refs" | `land` on `main` | no_scope | The parent's scope still counts |
| 14 | Child with only `read` and `land` | `write` to `docs/a` | no_scope | |

Now `acme.bot` has `land` on `refs/heads/release/*` and `check_report` on `review` in `shop`, and is in the operator's group `readers`, which has `read` on `server`. The members of `acme` have `assume` on it. "Bob's run" is a token that Bob made with `as`, for `read`, `write`, `land`, `check_request` and `check_report` on `*`. `token_create` accepts such a list; a right that does not work in a run is refused when it is used.

| # | Caller | Asks | Answer | Reason |
|---|---|---|---|---|
| 15 | Bob's run | `land` on `refs/heads/release/1` | yes | Grant to the service |
| 16 | Bob's run | `land` on `main` | no_grant | Bob could; the service cannot |
| 17 | Bob's run | report check `review` | no_scope | Never in a run that someone started with `as` |
| 18 | `acme.bot` with its own token | report check `review` | yes | |
| 19 | Bob's run | `read` of a private repository outside `acme` | no_grant | A grant on `server`, here from its group, does not count |
| 20 | The run token of Ana above | `token_create` with `as` | denied | Its scope does not name `assume` |
| 21 | Bob's run, after Bob left `acme` | anything | 401 | No `assume` any more |

## Branch rules and path rules

Both are rows, set with `rule_set` by a `repo_admin`. They are not a file in the repository. A file would raise the question which version counts, and a change could loosen its own rule. A product can copy a file into rows.

**Protected.** A ref is protected when any row of `ref_rules` or `path_rules` matches its name. A protected branch:

- moves only to a changeset whose first-parent chain contains the old tip, so it cannot be forced or moved back;
- cannot be deleted.

**Not protected:** `land` on the branch also allows force and deletion. **Tags:** every tag is created once and never moved. Deleting one needs `repo_admin`, and is refused if a rule matches the tag. Only `refs/heads/` and `refs/tags/` can be written by callers.

**Required checks.** Each row of `ref_rules` with a `check_name` adds one. All matching rows count together. A row with `on_result = 1` accepts only a check on the new tip, not one on its source; `merging.md` says when that is needed. The gate itself is in `checks.md`. `rule_set` answers `invalid` for a check name, a pattern or a path that `checks.md` and `format.md` do not allow.

### Which path rule counts

1. Take the rows whose `pattern` matches the ref. Group them by pattern.
2. In each group, take the rows whose `path` is the changed path or a directory above it. Keep those with the longest `path`.
3. If any remain, the caller's account, or one of its groups, must be in one of them. For an agent this is its owner.
4. **Every** group must agree. A rule on `refs/heads/*` can therefore never open what a rule on `main` closed.

A path with no matching row is free. Paths are compared after Unicode case folding and NFC, because `SRC/x` and `src/x` are one file on macOS and Windows. Bytes that are not UTF-8 are compared as they are.

| Rows on `refs/heads/main` | Writer in `docs-team` | Writer in `core` |
|---|---|---|
| (whole tree) → `core`; `docs` → `docs-team` | may land changes in `docs` only | may land everything except `docs` |
| add `docs` → `core` | the same | may land everything |

A row on the whole tree is also "who may land here". It is asked when a move changes no path at all, and when the ref is created.

### The check in `moveRefs`

It runs after the mode check and before the required checks, in the transaction that holds the repository row, on the **final** changesets, so after a rebase.

```
input: caller, repo, ref, old, new
1. A follow job while the mode is `following`, or an import job while
   ref_moves has no row of this repository with
   via NOT IN ('import', 'follow', 'fork'): May(import), then done.
   The rules about names, and that a branch is a commit (events.md), still hold.
2. ref starts with refs/heads/ or refs/tags/, else invalid.
3. May(land, ref) is yes, else denied.
4. Tag: old must be empty. A delete needs repo_admin and no matching rule.
5. If the ref is not protected: done.
6. new must not be empty. If old is not empty, it must be on the first-parent
   chain of new, else conflict: "run git pull --rebase".
7. steps = changesets on the first-parent chain of new, down to old (not included).
   If the ref is new: down to the first one that a protected ref of this repository
   already reaches, or to the root.
8. If old is empty, or no step changes a path, ask for the empty path once.
   For each step and each row of its changeset_files:
       the path rules allow it for the caller, and
       every layer of the token allows land on this ref with this path; else denied.
```

`changeset_files` already is the difference to the first parent, for merges too, so step 8 reads rows and compares no trees. The answer names the first refused path, the changeset and the groups that may write there.

**Import and rules.** An import may move refs freely as long as nobody has landed, pushed or set a ref here. A fresh fork and a repository that only followed another forge are in this state too. From the first other move on it is a move like any other: a move that a rule forbids is refused, and the import reports it (`import.md`). Otherwise an administrator could put any commit on a protected branch with an import from a server of their own, and nobody would see a change of a rule.

**Why this is safe.** The old tip is on the chain. If a path differs between the old and the new tip, at least one step on the chain changed it, and that step was checked. No parent, however it was chosen, can bring a change in unseen.

**Why it does not stop daily work.** Think of a writer limited to `docs` whose branch merged `main`. Their own branch has no rule, so that push is free. When it comes to `main`, by `land` or as a merge made on top of `main`, the difference to `main` holds only their own change. What stays refused is a writer for `docs` who merges a release branch with changes in `src` into `main`. That is right: they would bring `src` changes to `main`.

So do not put path rules on personal branches: a rule on `refs/heads/*` protects every branch, and nobody can rebase one any more. `rule_set` returns the existing branches that a new rule protects, so the mistake shows.

**Paths in a token** also apply when changesets are created, on any branch: in `changeset_create`, and in `pre-receive` for each changeset that the push brings. For a merge, a path counts there only if it differs from **every** parent. A stock merge of `main` therefore passes, and an extra edit inside the merge does not. `changeset_combine` checks each path in `resolve`, and each path of a result whose entry differs both from `onto` and from every changeset that it was made from; for a `revert` it compares with `onto` only (`merging.md`). This weaker form is never used for a protected branch.

### The attack, tried on real git merges

A writer may change `docs` only. Exception 1 leaves out a path that is equal in a parent which a protected branch reaches. Exception 2 asks in addition that the path did not change on the pusher's side since the two sides split.

| Push | Exception 1 | Exception 2 | This design |
|---|---|---|---|
| Own branch that merged `main` | accepted | accepted | accepted: no rule there |
| Same, with an extra edit in `src` inside the merge | refused | refused | the token's paths refuse it |
| To `main`: a hand-made merge with an **older `main`** as second parent, which restores the old `src/x` | **accepted** | refused | refused |
| To `main`: a **stock** merge of a release branch that went back to the old `src/x` | **accepted** | **accepted** | refused |
| To `main`: a docs commit; a `--no-ff` merge of a docs branch | accepted | accepted | accepted |
| To `main`: a merge of three branches, one with changes in `src` | refused | refused | refused |

Then 186 random pushes on random histories with two protected branches. Accepted although a file outside `docs` changed on `main`: exception 1: 55, exception 2: 9, this design: 0. It accepted 128 of the 186.

## An owner must approve

Two tools exist, and they answer different questions:

- **A path rule** says who may *put* a change on the branch. Use it when nobody else should ever do so.
- **A required check** named, for example, `approval/main` says that someone agreed. Use it when anyone may write, and an owner must look first.

A review tool reads the changed paths, knows its owners, collects the approvals, and reports `pass`. Only its service has `check_report` on `approval/*`.

**An approval belongs to exact content.** It is a check on a changeset id. That id covers the message, the changed files and all parents, so an approval of the top of a stack covers the stack and nothing else. Three cases:

1. *The author changes something.* The id is new and has no approval. The product decides whether an old approval still counts, and may report again.
2. *The land rebases.* The landed ids are new, but the check of the source counts, because a rebase by path gives **the same files with the same contents**. Only the ground below moved. The gate must verify this: each changed path of a landed changeset has the same mode and content there as in its source.
3. *The land merges contents.* The result has a file that nobody approved and nobody tested. Then the source's checks do **not** count. The land is refused with `checks_missing`, the result stays as a draft, its missing checks are marked requested, and its id is in the answer. The caller waits for them and lands again.

**Put the branch in the name.** A check row has no branch. If `main` and `release/1.0` both require `approval`, an approval for `main` also opens `release/1.0`, where the same changeset can bring more commits along. So use `approval/main` and `approval/release`.

**No callback is needed.** A product protects a branch with a check that only it can report. A push without it is refused, the product sees the request, decides in its own time, and the second push passes. What this cannot do is decide on each *read*, or by network address. A reverse proxy can.

## Read permission by directory

There is none, and none is planned. A clone needs every tree and file. Even without contents, tree ids, diffs, `git log --stat`, blame and conflict messages show names and prove guesses about contents.

The way round: put the private directory in a **repository of its own**, with its own grants, and include it as a submodule, or let the build fetch it. `git filter-repo` splits an existing directory out with its history. The old history of the first repository still holds the files; if they are secret, use the removal of secrets as well.

## Outside contributors

1. The operator turns on `sign_up` for an issuer. Anyone who can sign in there gets an account that can read public repositories and own repositories under its own name. With a public issuer, git then reads data that strangers sent, so run it in a sandbox first (`servers.md`, "Left out"). There is no limit on the total bytes of an owner, so watch the disk.
2. The contributor calls `repo_fork` with their own name as the owner. This needs `read` on the source, nothing else.
3. They push to the fork or use `changeset_create` there.
4. A review tool shows the change. Checks are requested in the target repository by someone with `check_request` there. An outsider does not have it, so an outsider cannot start code on your runners.
5. A maintainer lands it with `land(source repository, changeset, target branch)`. The author line stays the contributor's. The committer is the maintainer.

The outsider needs no right in the target at any time. The limits below apply to them from the first call.

## Limits

They belong to an account. A call of an agent counts for the agent and for its owner, so ten agents do not give ten times the limit, and one wild agent cannot use up everything its owner has. For a run under a shared identity the first five limits count for the service and for its starter, in the same way. `open_drafts` counts, for such a run, only the drafts of the service whose row in `origins` has the same `launched_by`. `open_checks` counts for the service alone, so one starter can use it up until the checks end. `limits` overrides a number for one account. The numbers are guesses to be replaced by measurements.

| Name | Person, service | Agent | No token, per address | Enforced in |
|---|---|---|---|---|
| `calls_per_minute` | 600 | 300 | 60 | The wrapper around every operation |
| `calls_at_once` | 20 | 10 | 4 | The same |
| `git_at_once` | 10 | 4 | 2 | The git handler, before it starts git |
| `upload_bytes_per_day` | 10 GiB | 2 GiB | 0 | The upload handler, `changeset_create` for text in the call, the pack reader, and each download of an import or a follow |
| `unknown_ids_per_day` | 1,000 | 1,000 | 1,000 | `git_id_lookup`, a git id in `rev`, an unknown `want` of git; `removal.md` says why |
| `open_drafts` | 2,000 | 500 | 0 | The transaction of `changeset_create`, `changeset_combine` and `land`. It counts the rows of `drafts` with this account. A push leaves one such row for each ref that did not move, an import none; neither is refused by this limit. |
| `open_checks` | 100 | 20 | 0 | `check_set`; the refused `land`, push or `ref_set` that asks for its missing checks |
| `owned_repos` | 100 for a person; none for an organisation | | 0 | `repo_create`, `repo_fork` |

- The `PUT` of a content does not count for `calls_per_minute`, only for `calls_at_once`. Its bytes count, and each content, sent alone or as text in `changeset_create`, and each new object of a push counts as at least 4 KiB. So one account cannot fill the disk with millions of tiny files.
- The bytes that an import, a follow or the LFS part of an import fetches count for the account that started it (`follows.principal_id`). A first import above 10 GiB needs `limit_set` first.
- Over a limit: `rate_limited`, HTTP 429, with `Retry-After` for the first five. For the counted ones the text says what to remove. A refused move is different: it stays `checks_missing`, and `details.not_requested` names the checks that were not asked for.
- The first five live in memory (`golang.org/x/time/rate`), in each server. Two servers therefore allow up to twice the number. A restart forgets them. That is enough to stop a loop, which is their purpose. The map holds at most 100,000 entries and drops the oldest.
- The last three are a `SELECT count(*)` in the same transaction. A draft that exists already does not count again. Two calls at the same moment can pass the limit by one or two.
- A call with a bad token, `token_exchange`, and an access token on `/mcp` while the keys of its issuer cannot be fetched, count as calls without a token, for their address. Calls with a good token from the same address go on. An IPv6 address counts by its /64.
- Size limits for one request (files, paths, message, stack) belong to the parts that read them.

## Signatures of the server

**The server signs every commit it writes**: `changeset_create`, a rebase or merge by `land`, a revert. It never signs a pushed or imported commit, which keeps its own signature or none. This must exist in step 1, before the first real commit, because the signature is inside `Tail`.

- **Format:** git's SSH signature (`gpg.format=ssh`): namespace `git`, SHA-512, Ed25519, in the `gpgsig` header, the last header. The base64 lines have 70 characters, as `ssh-keygen` writes them; another width would give another commit id. It adds 306 bytes. Go code of about 30 lines writes it with `golang.org/x/crypto/ssh`; no `ssh-keygen` on the server.
- **Same input, same id.** An Ed25519 signature has no random part, so a repeated `changeset_create` still gives the same id. After a change of the key a repeated call gives a second draft, which is harmless.
- **What it says:** "this server wrote this commit, and the committer line is the account that asked". It does not say that the content is good.
- **When `land` rebases**, it drops the old `gpgsig`, writes the new committer line and signs again.
- **The key** is the file `signing_key` in `data_dir/keys/`, mode 0600. `tal admin init` makes it. It is not in the database, because then every backup would hold it. Several servers use the same file. `tal backup` does not copy it and says so.
- **Change of key:** put the new file on every server and restart them. The first one that starts adds a row to `signing_keys` and ends the old row one day later, so that a server not yet restarted still signs validly.
- **How to verify:** `GET /v1/signing_keys` returns an `allowed_signers` file.

```
$ curl -s https://tal.example/v1/signing_keys > ~/.config/talea-signers
$ git config gpg.ssh.allowedSignersFile ~/.config/talea-signers
$ git verify-commit HEAD
Good "git" signature for tal@tal.example with ED25519 key SHA256:HCZ4…
```

A line looks like `tal@tal.example valid-after="20261231",namespaces="git" ssh-ed25519 AAAA…`. A date without a zone is read as local time, so the server writes one day of margin on each side. The client needs git with SSH signatures (2.34) and an OpenSSH that knows these dates (8.8). The dates are compared with the time **in the commit**, which a thief of the key can choose. So a stolen key must be removed from the list, not only ended: `tal admin key-revoke` deletes the row, and all commits signed with it stop verifying.

After the removal of a secret, later commits get new git ids and lose their signatures, those of the server included. A caller who has an old id asks `git_id_lookup` for the new one (`removal.md`).

## Records

- **Changes of access** go to `access_changes`, in the transaction of the change: account, token, operation and its JSON input. An operation names the fields of its input that must not be stored; `removal_create` leaves out the text that it removes. Tokens for agent runs are left out, because the `tokens` row is the record.
- **Reads are not stored in the database.** Every request writes one line of JSON to the server's log: time, account, starter of the run, token id, operation, repository, revision, result, bytes, duration, address. A clone is one line. The operator keeps these lines as long as their rules ask. A row for each read would make reads write, which is what a large installation can least afford.
- A token, an ID token or a private key never appears in either. The log shows `token_id`.

## Operations

All are `/v1` calls and `tal` subcommands. **None is an MCP tool**: an agent almost never needs one, and each tool costs context in every turn. A `denied` answer already says what is missing. Errors that all share are left out: `invalid`, `not_found`, `denied`, `rate_limited`.

| Operation | Input | Output | Right | Step |
|---|---|---|---|---|
| `whoami` | `repo?` | account, owner, label, expiry; with a repository: rights and patterns | any token | 1 |
| `token_create` | `for?` or `as?`, `scope`, `label`, `seconds` | text (once), id, expiry | `as`: `assume` on that service; `for`: oneself or one's agent: any token; a service: `repo_admin` on its owner; another person, or a service without an owner: `server_admin`; `credentials` to outlive this token, not with `as` | 1 |
| `token_list` | `principal?`, `cursor` | rows without the hash | own, own agents, and runs that one or one's own agent started with `as`; `repo_admin` on the owner of the service; else `server_admin`. In a run under a shared identity: only itself and its children | 1 |
| `token_revoke` | `token_id`, `only_this` | number stopped | the same | 1 |
| `principal_create` | `kind`, `name`, `display` | account | agent: its owner; team or service: `repo_admin` on the owner; person, organisation, or a service without an owner: `principal_admin` | 1 |
| `principal_set` | `name`, `display?`, `new_name?`, `disabled?`, `erase?` | account; `left` with `disabled` or `erase` | display: itself; an agent: its owner; a team or service: `repo_admin` on its owner; else `principal_admin`. Only `server_admin` may erase, or change an account that has a grant on `server`, also through a group. | 1 |
| `grant_set` | `principal`, `in`, `right`, `pattern`, `expires?`, `remove` | row | `repo_admin` there, or `server_admin`; for `assume`, `repo_admin` on the owner of the service, or `server_admin` if it has none | 1 |
| `grant_list` | `in` or `principal`, `cursor` | rows | the same; or about oneself | 1 |
| `limit_set` | `principal`, `name`, `value?` | row | `principal_admin` | 1 |
| `access_change_list` | `repo?`, `after`, `cursor` | rows | `repo_admin` of the repository, else `server_admin` | 1 |
| `email_set` | `principal`, `email`, `primary`, `remove` | rows | add: `principal_admin`; primary and remove: oneself with `credentials` | 1 |
| `member_set` | `group`, `principal`, `remove` | row; `left` with `remove` | `repo_admin` on the group or on its owner, or `principal_admin`. A group that has a grant on `server`: only `server_admin`. | 2 |
| `rule_set` | `repo`, `ref`, one of `protect`, `check` with `on_result?` (default false), (`path`, `principal`), `remove` | row, branches that it protects | `repo_admin` | 2 |
| `rule_list` | `repo` | rows | `read` | 2 |
| `ssh_key_add` | `public_key`, `proof`, `scope?`, `label`, `seconds` | key id, fingerprint | oneself with `credentials`; `conflict` if the key is taken | 4 |
| `ssh_key_list`, `ssh_key_revoke` | `principal?` / `key_id` | rows | oneself, or `principal_admin` | 4 |
| `token_exchange` | `token`, `as?`, `scope?`, `label?`, `seconds?` | text (once), id, account, expiry | none | 5 |
| `trust_set`, `trust_list` | `service`, `issuer`, `claims`, `scope`, `remove` / `service` | row / rows | `repo_admin` on the service's owner, or `server_admin` if it has none; `credentials` to add | 5 |
| `identity_set` | `principal`, `issuer`, `subject`, `remove` | the input | `server_admin`; `credentials` to add | 5 |

**`left`.** A person who leaves may have made things that go on without them: tokens and trusts of services. Taking them out of a group, or disabling them, does not stop these. So both operations return them as `left`: the live tokens without a parent and the trusts of services whose `created_by` is this person. The answer has the trusts as `left_trusts`. A token made with `as` has a parent and is not listed: it stops when its starter is disabled or loses `assume`. `member_set` looks at the services of this organisation, `principal_set` at all. The caller ends them with `token_revoke` and `trust_set`.

Plain `GET`, without a token: `/v1/sign_in` (step 5), `/v1/signing_keys` (step 1), the metadata document (step 5).

The code is one Go package, `access`, with the functions `Resolve`, `May`, `PathsAllowed` and `Sign` (above), `MayReport` (one check name in many repositories, grants loaded once, for `claim`; it follows the rules of `May`, so it answers no for every name if `Launcher` is set), `Exchange`, `KeyToken` (for git-lfs) and `FoldPath` (case folding and NFC, also for `large-files.md`). New dependencies: `go-oidc` with `go-jose`, `golang.org/x/oauth2` in the client, `x/time`. `x/text` and `x/crypto` are already there through pgx and the SSH server.

**Before the format freezes** only two things are needed: the signature in `Tail`, and the built-in email form, because both end up in hashed bytes.

## When things fail

| Case | Outcome |
|---|---|
| The identity provider is down | No new sign-in and no new CI token. All existing `tal_` tokens work, because they need only our database. MCP access tokens work while the keys are in memory. Whatever needs a fetch gets `unavailable` (503). |
| Crash during the first sign-in | One transaction: the account with its rows exists, or nothing. A second try works. |
| Two first sign-ins of one person at once | The primary key of `identities` stops the second. It reads the row of the first and goes on. |
| The answer of `token_create` is lost | A token exists that nobody knows. It expires. `token_list` shows it. The caller creates another. |
| A right is taken away while a land runs | Rights are read inside the transaction. For a grant or a rule of the repository, the row lock puts one first. For a group or a grant on the owner or the server, a land that read it just before still finishes. |
| A rule changes while a land runs | Both lock the repository row, so one is first. |
| A token expires during a long clone or push | A clone goes on: it was checked at the start. A push is checked again in `moveRefs` and refused. The client gets the text with "token is not valid". |
| A token expires during an import | The import goes on. It ends when the token is revoked or the account is disabled. |
| A token is revoked while its write travels to another server | The home loads the token again and refuses. |
| A new repository and a rename of its owner at once | One waits for the other. The repository has a name that exists. |
| The signing key file is missing, and `signing_keys` has a row | The server does not start, and `tal admin init` makes no new key either. A silently new key would break verification for everyone. `tal admin key-new` makes one on purpose. |
| The clocks differ | Outside tokens: 60 seconds for `exp` and `iat`; 4 minutes for `nbf`. Ours: none, they use our own clock. |
| An SSH key is revoked, or its account disabled, while a connection is open | The connection closes within 30 seconds. |
| An SSH key expires while a command runs | The command goes on. The connection closes when no command runs. |

## Security

- **Stolen token.** It gives its scope until its expiry. A login token can make longer tokens and SSH keys only in its first 10 minutes; a token whose list names `credentials` can do it until it expires, so name it rarely. `token_revoke` stops a token, its children and its keys; `tal logout` does not stop the children and keys. Neither stops what an administrator's token gave to others: tokens for services, grants, trusts. `access_changes` lists those, with the `token_id` that made them.
- **A token with `principal_admin`** can put an account into every group that has no grant on `server`. So it reaches every organisation. Keep it like the token of an administrator.
- **Text in a repository tells an agent to do harm.** The agent can do only what its run token allows. Give runs `land` on `agent/*` and let required checks guard `main`.
- **Laundering.** An agent limited to `docs` cannot create a changeset that brings a new content outside `docs`, with `changeset_create`, `changeset_combine` or a push. But rules at the branch test the account that **lands**. If a strong account lands a stranger's draft, the strong account's rights count. A product that lands for its users must use each user's token, not its own service.
- **An agent passes its own test.** `check_report` is never implied, never through OAuth, and must be named in the token.
- **Too many people may assume a strong service.** Each of them has its rights. `grant_list` with `in: "service:…"` shows who. Give `assume` to a small group, and keep required checks on the branches that the service may land on: they hold for it as for everyone.
- **Approving one's own change through another identity.** A run cannot report a check. A product that wants a second person must compare persons: `by` and `launched_by` in `changeset_get`, each replaced by its owner if it is an agent. It does this for every changeset that the approval covers: the whole stack, and the source of each changeset that `land` or `changeset_combine` rewrote.
- **An ID token for another program.** `aud` must be ours. A CI token has `public_url`, a person's has a client id; one cannot be used as the other.
- **Account takeover by email.** Impossible here: email is never a key.
- **Name takeover.** Old names stay blocked, also after a person is erased, and scopes and grants hold ids.
- **Trusting a team or a service of another organisation.** A grant to `acme.core` trusts whoever administers `acme`, because they choose its members and make its tokens. `grant_set` returns that owner.
- **Guessing.** Tokens have 256 random bits. Wrong and unknown repositories give the same answer. Response times were not measured.
- **The server fetches URLs** only from the configured issuers, over `https`, with a limit of 1 MiB and 10 seconds, and follows no redirect.
- **Unicode.** Folding covers case and accents. It does not cover characters that old macOS file systems ignore. git's own check covers those for `.git` only.
- **The operator** can do everything, with the database and the key. Nothing here protects against the operator.

## Left out

| Not built | Reason | What would bring it back |
|---|---|---|
| Our own OAuth server | See above | None. A provider beside us does it. |
| Opaque access tokens (introspection) | One request to the provider for each call | A provider in use that has no signed access tokens |
| Proof-of-possession tokens (DPoP) | An experimental MCP extension | Stable in the specification, and supported by clients in use |
| Group names from the ID token | Rights would then change outside our record, and only at sign-in | A product can already do it with `member_set` |
| Nested groups, roles, "deny" grants | Each makes "who can do this?" hard to answer | A real organisation that flat groups cannot describe |
| Wildcards inside a path (`**/*.sql`) | "The longest path wins" would no longer be clear | A product can use a required check for it |
| Signed statement about a move, on request or stored at each move; chained rows | `ref_moves` is the record and `ref_log` shows it. A statement made later says no more than our database does | An auditor who does not trust the database operator, or SLSA source level 2, which wants the statement made at the time of the move |
| A limit on the total bytes of an owner | Forks share contents, so the owner of a byte is not clear. `repo_get` shows `stored_bytes` to administrators | A server that is open to strangers |
| Signature rules for people ("only signed commits") | A product can report it as a check | |
| Limits shared between servers | Needs a write for each call | Abuse that a factor of two does not stop |
| Token renewal, IP allow lists | A stolen token would renew itself; a proxy filters addresses | |

## Tests that prove it

Each runs on SQLite and PostgreSQL unless it needs no database.

1. The truth table above, rows 1 to 19, as a table test on `May`; rows 20 and 21 are in test 21. Nil caller: refused for every operation in the table of operations.
2. For every operation and a token with no rights: `not_found` for a private repository, and the same bytes for a missing one.
3. Token chain: login, run, sub-run. `logout` stops only the first. `token_revoke` on the first stops all three, an SSH key and a git-lfs token of this key. `ssh_key_revoke` stops the git-lfs token. Disabling the owner stops all.
4. `credentials`: a login token makes a token for 90 days in minute 9 and is refused in minute 11. A child that it makes in minute 20 with `credentials` in its list is refused as well.
5. An agent's `token_create` with `for` set to its owner is refused.
6. A token whose repository was deleted and created again with the same name does not work on the new one.
7. A fake issuer on `httptest`: right token accepted; wrong audience, wrong issuer, expired, `alg: none`, HS256 with the public key, and changed payload refused; a new key accepted after one minute; 50 forged tokens cause one key fetch. A trust with only `ref` is `invalid`.
8. `tal login` against the fake issuer, with the device flow and with the loopback flow; a wrong PKCE verifier fails.
9. MCP: no token gives 401 with metadata; missing scope gives 403 with `insufficient_scope`; a header that names another tool than the body gives 400; an access token for another audience gives 401. A `land` with only the scope `read` is refused also when the home is another server.
10. A stock `git push` over HTTPS to a public repository with `anonymous_read` on: git calls its credential helper, and the push lands. A clone asks for nothing.
11. Path rules: the table of attacks with a stock git client pushing over HTTPS. Then a fuzz test: random histories and merges; if a push by the `docs` writer is accepted, `git diff --name-only old new` lists only `docs`. `changeset_combine` with `src/x` in `resolve` and a token for `docs` is refused.
12. A property test: adding any row to `ref_rules`, or a row with a new pattern to `path_rules`, never turns a refusal into an acceptance.
13. A rule change and a land at the same moment, 1,000 times: each landed move obeys the rules that were in force at its `move_no`.
14. An import into a new repository and a second import pass without rules. So do an import into a fresh fork, and one after `follow_stop`. After one `land`, an import that rewinds `main` is refused. An import whose token has expired finishes; one whose token was revoked does not.
15. `principal_admin` cannot change a group that has a grant on `server`. `grant_set` refuses a grant on `server` for `acme.core`. `member_set` with `remove` returns the token that this person made for a service.
16. PostgreSQL: renames, new repositories and `rule_set` at once for 10 seconds. Every repository has an owner that exists. After an erasure, the old name is refused for a new account.
17. `git verify-commit` on a commit from `changeset_create`, from a rebasing `land`, and after a key change. The same call twice gives the same id. An account with an empty `display` can create and land.
18. A `docs` approval: `pass` on the source; `main` moves in another file: lands. The author amends: refused. A land with a merged file: refused, and the new id is returned. With `on_result`, a `pass` on the source alone is refused.
19. Limits: call 601 in a minute gives 429 with `Retry-After`; 1,000 `PUT`s of a content do not. Two agents together cannot pass the owner's limit. 100 calls with bad tokens from one address do not stop a good token from there.
20. The log of a full test run contains no text that matches `tal_[a-z2-7]{58}`.
21. Runs under a shared identity: rows 15 to 21 of the truth table. A token that asks for more than its parent gets nothing more. The run is refused after each of these alone: the starter's token is revoked, the starter is disabled, the owner of a starting agent is disabled, the starter leaves the group, the grant expires. It cannot use `as`, cannot make a token for another account, and cannot list or revoke another person's run. A land writes the service and the starter to `ref_moves`. A second starter who uses the same `request_key` gets `invalid`.

The eight rules of this part for `tal verify`, from `account_name` to `one_signing_key`, stand in `quality.md`, each with the damage that its test makes.

## Checked and not checked

**Run on 2026-12-27**, with Go 1.27.5, git 2.43.0, PostgreSQL 16.16, `modernc.org/sqlite` v1.64.0, `pgx` v5.14.0, `go-oidc` v3.22.0, `oauth2` v0.38.0, MCP Go SDK v1.9.1, OpenSSH 9.6p1. The programs were throwaway probes, not product code.

- The complete `schema.sql` on both databases. On it, on both: 22 cases of `May` and 10 of the token chain; forks whose source is private, public or purged, also at the second level; a git-lfs token made from an SSH key, with the key's paths, after the revocation of the key and of the token that registered it; the 10 minutes of `credentials`.
- The eight rules of this part for `tal verify` (`quality.md`): silent on good rows, and each one reports its damage, on both databases.
- PostgreSQL, 8 seconds each: six connections that create repositories, four that set path rules, one that renames the owner. Without `FOR KEY SHARE` 305 of 2,816 new repositories kept an old name. With it, and with the order "repositories, then account": 2,908 creations, 268 renames, no lost name, no deadlock. With the account first: 9 deadlocks and one rename.
- A stock git client against `git http-backend` behind a small server. With 403 for a push without a credential, git stopped and did not call the credential helper. With 401 it called the helper and pushed.
- Lookup among 100,000 tokens plus the account: 0.15 ms on SQLite and 0.4 ms on PostgreSQL over local TCP; `May`: 0.12 and 0.23 ms. The machine was busy with other work.
- Token text: 62 characters. Of all one-letter changes the checksum missed 3, all in the last letter, which has two unused bits. The hash lookup still refuses them.
- Folding: `SRC`, `é` in two forms, and `ß` against `SS` compare equal; bytes that are not UTF-8 stay distinct.
- The identity provider was a local fake over TLS. Test 7 without its last sentence, and both flows of test 8, ran with it.
- The answers 401, 403 and 400 of test 9 with the MCP Go SDK behind the small handler.
- The table of attacks with real git merges (`git merge-tree`, `git commit-tree`, `git diff-tree`) and 186 random pushes. The rules ran in a Python model, not in `moveRefs`.
- SSH signatures from about 30 lines of Go: `git verify-commit` accepted a good one and refused an ended key, an unlisted key and a changed message. Same id twice. 0.17 ms and 306 bytes for each commit. The lines had 64 characters there; `writing.md` has the probe with 70, which has the same length.
- Shared identities, added later on the same day: rows 15 to 19 and 21 of the truth table, a child of such a run, a run that an agent started, and the end of a run for each of the five reasons in test 21, on both databases. `token_create` with `as`, the list and revoke rules, and the limits did not run.

**Read on 2026-12-27:** the MCP authorization pages of revision 2026-07-28 ([overview](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization), [discovery](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/authorization-server-discovery), [registration](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/client-registration), [security](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/security-considerations)) and the [list of extensions](https://github.com/modelcontextprotocol/ext-auth); the ID token pages of [GitHub](https://docs.github.com/en/actions/reference/security/oidc) and [GitLab](https://docs.gitlab.com/ci/secrets/id_token_authentication/); [SLSA source requirements 1.2](https://slsa.dev/spec/v1.2/source-requirements); git's text on [`gpg.ssh.*`](https://raw.githubusercontent.com/git/git/master/Documentation/config/gpg.adoc). The GitHub, GitLab, SLSA and git pages were read through a summarising tool, not word by word.

**Not checked.** No real identity provider and no real CI token. Which providers can put our URL in `aud`, and which offer the device flow: not looked up. The RFCs for token exchange (8693), the device flow (8628) and native apps (8252) were not opened; the two flows ran through the Go library. Also not run: the SSH server, security-key signatures, a real `moveRefs`, the tests 5, 6, 12 to 15, 18 and 19, and test 11 with a real push. Nobody measured whether response times leak something. All numbers under Limits and all token lifetimes are choices, not measurements. The minimum versions git 2.34 and OpenSSH 8.8 for the client come from documentation and memory; only git 2.43 with OpenSSH 9.6 ran.

**Built (2026-12-29):** sign-in as Go code: `token_exchange` for persons and CI jobs, `trust_set`, `trust_list`, `identity_set`, `tal login` with both flows, `logout` and the git credential helper, access tokens on `/mcp`, and the proof of an SSH key. Tests ran with a fake provider over TLS, on both databases, on one machine. The keychain programs were stand-ins. Not run: a real identity provider or CI token, a real browser, `secret-tool`, the macOS keychain.
