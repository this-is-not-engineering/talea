# Access: who someone is and what they may do

This part defines accounts, tokens, sign-in, rights, branch rules, path rules, limits and signatures. The main decision: **an account holds rights as rows, a token can only narrow them, and an agent borrows the rights of its owner.** People sign in at an outside identity provider. Our server only checks what that provider signed; it has no passwords, no login page and no OAuth server.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| Rights are rows in `grants`, given to an account or a group. A token never adds a right. | One place to look and to revoke. A leaked token is never stronger than its account. | Rights stored only on tokens, as the first design had. To remove a person you would have to find all their tokens. |
| An agent is an account with an owner and with no grants of its own. | "Never more than the owner" needs no check: there is nothing else to use. Every row still names the agent. | Agents as ordinary accounts with copied grants. The copies go stale when the owner loses a right. |
| Flat groups. An organisation is a group whose name owns repositories. | Removing one membership row takes away everything at once. | Nested groups. Groups kept only by a product, which must then edit many grants for one change. |
| One call, `token_exchange`, turns a signed identity into our token. It serves people, CI jobs and web products. | One verifier, one place to attack and to test. | A browser flow in the server, with cookies, redirects and a client secret. |
| For MCP the server is an OAuth resource server only. | The MCP specification needs no more. The identity provider is the authorization server. | Our own authorization server: consent pages, client registration, refresh tokens, key rotation. |
| Path rules have **no exception for merges**. They apply to protected branches only. | Both exceptions proposed so far were broken in probes. Without one there is nothing to attack, and ordinary work still passes. | The "merged from main" exception of `git-compat.md`, and its tighter form in `dev-styles.md`. |
| "Who may land on this branch" is a path rule on the whole tree. | One table and one algorithm for both questions. | A second list of allowed people on each branch. |
| No right skips a branch rule. An administrator changes the rule, and that is recorded. | A silent bypass is what an audit cannot find. | Bypass lists. |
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
| `service` | A program that acts for nobody: CI, a forge product | Yes | Own, and those of its groups | `acme.runner` |
| `group` | An organisation or a team | Never | Yes, for all members | `acme`, `acme.core` |

A fifth kind, `retired`, only blocks an old name, so that nobody can take it over.

**Names.** Each part is `[a-z0-9]` and then up to 38 of `[a-z0-9-]`. A person or group with no dot in its name can own repositories: `ana/notes`, `acme/shop`. A name with one dot belongs to the account before the dot, which is its `owner_id`. So `ana.claude` is Ana's agent, and `acme.core` is a team of `acme`. Agents, teams and most services have a dot. A service of the operator may have none. An agent's owner is a person or a service. An `owner_id` never changes. A group member is a person or a service.

**Rename.** `principal_set` with a new name changes the row and `repos.owner` in one transaction, renames the dotted names below it, and inserts a `retired` row for each old name. Accounts are never deleted, only disabled, because history points to them. To erase a person, rename the account to `gone-<8 hex digits>`, empty `display`, delete its emails, and delete the `retired` row. The name is then free again. That is safe for rights, because grants, rules and scopes hold ids.

**Who an agent acts for** needs no extra column in the log rows: `principal_id` names the agent, and its owner is fixed. **Model, workflow and run** are one free text, `tokens.label`, at most 200 bytes, for example `model=x workflow=triage run=812`. The server copies it to `acting_for` in `origins` and `ref_moves`. It is a claim of whoever made the token. No rule reads it.

**Anonymous** is a real value in Go, not a missing one. A nil caller is always refused. An anonymous caller can only read public repositories, and only when the operator sets `anonymous_read`. Otherwise "public" means every signed-in account.

## Data

Follows the rules at the top of `schema.sql`: random ids have 16 bytes, and the `/*sqlite */` comments are opened for SQLite. All of it ran on both databases.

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
  scope        TEXT   NOT NULL,          -- 'server', 'owner:<hex principal_id>', 'repo:<hex repo_id>'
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

`repos.visibility` has two values: `private` and `public`. Changing the rows of `grants`, `ref_rules` and `path_rules` for a repository locks the repository row first, so a branch move sees either the old rules or the new ones.

The job `expire` deletes a token row 400 days after it expired, once no other token names it as parent. `ssh_keys.token_id` has no foreign key for that reason. A key lives at most 366 days, so its token's row is always there while the key can be used.

## Rights

The final list. A right on a repository always includes `read` of it.

| Right | Pattern | Allows | Checked in |
|---|---|---|---|
| `read` | | Every read, clone and fetch, events, check results | The start of each read operation; the git handler before it starts `upload-pack` |
| `write` | | Create drafts, upload contents | `changeset_create`, the upload handler, git `pre-receive` |
| `land` | ref | Create or move a matching branch, create a matching tag, delete a matching unprotected branch | `moveRefs` |
| `push_others` | | Push new commits whose committer is someone else | git `pre-receive` |
| `check_request` | | Ask for a check, which runs code on a runner | `check_set` |
| `check_report` | check name | Report `pass` or `fail`; claim that check | `check_set`, `claim` |
| `import` | | Import and follow. Branch rules do not apply to an import. | `import`, `moveRefs` |
| `repo_admin` | | `read`, `write`, `land` on all refs, `push_others`, `check_request`, `import`; grants, rules, visibility, rename, delete. On an owner name: also the teams, services and members of that owner. | Each administration operation |
| `repo_create` | | Create or fork a repository under an owner name | `repo_create`, `repo_fork` |
| `principal_admin` | | Create and disable people, groups and services; register emails; set limits. For a forge product. | The operations below |
| `server_admin` | | Everything above except `check_report`; removal of secrets; server settings | Everywhere |

- **`check_report` is never implied.** An administrator who wants to report a check must have the grant. So an agent of an administrator cannot pass its own test by accident.
- `principal_admin` is new. Without it a forge product would need `server_admin`, which includes the removal of secrets.
- A right is given in one of three places: `server`, `owner:<id>` (all repositories of that owner, future ones included), or `repo:<id>`. `principal_admin` and `server_admin` exist only on `server`.
- A pattern is an exact name, or a prefix that ends in `*`. There is no other wildcard.
- Who may give a right: `repo_admin` of the repository or of the owner, for grants there. `server_admin` for grants on `server`. A grant to an agent is `invalid`.
- A new person gets `repo_admin` and `repo_create` on their own name. A new repository gets one row in `ref_rules` that protects its default branch. A fork gets the same, and copies no grants and no other rules.

**A fork of a private repository** needs `read` on the fork **and** on its source. Someone who leaves the organisation then cannot read the fork they kept. The check on the source looks at the account, not at the token, so a token for the fork alone is enough. It follows `forked_from` up to the first public repository, and answers "no" after 10 levels.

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

Callers send `owner/name`, `owner/*` or `*`. The server stores ids, so a token never moves to a new repository with an old name. `land` without `refs`, or `check_report` without `checks`, is `invalid` at creation. A person's login token may have `null`. A token for an agent must have a list. One word exists only in scopes: `credentials`. It allows SSH keys, email changes, and tokens that outlive this one. `null` includes it. A list must name it. `repo_admin` in a list covers all refs, but no checks.

**Life.**

| Token | Made by | Default | Maximum |
|---|---|---|---|
| Login of a person | `token_exchange` | 7 days | 7 days |
| Agent run | `token_create` from the owner's token | 2 hours | 7 days |
| CI job | `token_exchange` with a trust | 1 hour | 12 hours |
| Service, or a person's script | `token_create` with `credentials` | 90 days | 366 days |

Every token expires, and none outlives its parent unless the parent has `credentials`. **Rotation** is two calls: create the new one, then revoke the old one; both work in between. There is no renewal call, so a stolen token cannot extend itself.

**Child tokens.** A token made from another one stores `parent_id`. Every request checks the scope of **each** token up the chain, at most 4. The server therefore never has to prove that one scope is inside another, which is hard to get right. A child that asks for more simply gets nothing more. `for` in `token_create` names the caller itself, an agent that the caller owns, or a service that the caller administers. Only `server_admin` can name another person; until sign-in exists (step 5) that is how people get their tokens. So an agent can make narrower tokens for its helpers, under its own name, and can never make one in the name of its owner. A token for a service or for another person has no parent: it must survive the token of whoever made it.

**End.** `token_revoke` stops a token and all its children and keys at the next request, because the chain is read each time. `tal logout` only ends the token itself (`expires_at = now`): running agents and SSH keys go on. Disabling an account stops all its tokens, keys and agents.

**First token.** `tal admin init` writes to the database directly, on the server's machine. It creates a person with `server_admin` and prints one token. It works again later, for an operator who lost access.

### Where each credential is accepted

| Door | Accepted |
|---|---|
| `/v1`, `raw`, uploads | `Authorization: Bearer tal_…` |
| `/mcp` | The same, or an access token of the identity provider for this server (below) |
| git over HTTPS | Basic, with a `tal_…` token as the password. The user name is ignored. |
| git over SSH | A registered key. The user name is `git`. |
| `tal mcp` (stdio) | A `tal_…` token from the environment, sent on to `/mcp` |

A token in a URL is refused. A request with no credential gets 401 for everything that is not public, also for what does not exist: git sends its password only after a 401, and the answer must not tell the two apart. A bad credential is also 401. The error code in both is `denied`.

## Sign-in

### Configuration

These fields go in the server's configuration. The file format belongs to the servers part.

```json
{
  "public_url": "https://tal.example",
  "anonymous_read": false,
  "signing_key": "/etc/talea/signing_key",
  "issuers": [
    { "url": "https://login.example",
      "people": { "client_id": "tal-cli", "web_clients": ["review-web"], "sign_up": false },
      "mcp_audience": "https://tal.example/mcp" },
    { "url": "https://token.actions.githubusercontent.com" }
  ]
}
```

Only the operator can add an issuer, because the server fetches its keys. At start the server refuses a URL that is not `https`, and an `mcp_audience` equal to one of the client ids. A repository administrator can only choose among these issuers.

### `token_exchange`

Input: `token`, and optional `as`, `scope`, `label`, `seconds`. It needs no authentication. The input is at most 16 KiB.

1. Read `iss` from the token without trusting it. Find the configured issuer with exactly that text. If there is none, answer `denied`.
2. Verify with `github.com/coreos/go-oidc/v3`: signature with a key from the issuer, algorithm RS256 or ES256, `iss`, `exp` (with 60 seconds of tolerance through `Config.Now`), `nbf`. Never `none` and never HS256.
3. **Without `as`, a person.** The issuer must have `people`. `aud` must contain `client_id` or one of `web_clients`; `azp`, if present, must be one too. `iat` must be at most 10 minutes old.
4. Look up (`iss`, `sub`) in `identities`. If it is missing and `sign_up` is off, answer `denied`: "no account; ask the operator". If it is on, create the person, the row and the two grants in one transaction.
5. If `email_verified` is true and the address is free, insert it in `emails`. An address that belongs to someone else is left alone. **An email never selects an account**; only (`iss`, `sub`) does.
6. **With `as`, a CI job.** `as` names a service. `aud` must be exactly `public_url`. Take the service's rows in `trusts` for this issuer. One row must match: each claim it lists is in the token with exactly that text. No row: `denied`, with the same text as for an unknown service.
7. Insert the token row and return the text, the account name and the expiry. A person's token gets the asked `scope`, or `null`. A job's token gets `trusts.scope`.

The library fetches the issuer's keys again for every token it cannot verify. In a probe 50 forged tokens caused 14 requests to the issuer. A small `http.RoundTripper` that answers a repeated fetch from memory for one minute reduced it to 1. The server uses it. A key that the issuer changed is then accepted up to one minute late.

The new name comes from `preferred_username`, else from the part of the email before `@`, else `user-` and 6 random letters. Letters that are not allowed are dropped. A taken name gets `-2`, `-3` and so on. A short list is reserved: `admin`, `api`, `mcp`, `v1`, `git`, `tal`, `root`, `system`.

### People: `tal login`

`GET /v1/sign_in` returns the issuer URLs and the `client_id`. `tal` is a public OAuth client of the identity provider and talks to it directly:

- With a browser: it listens on `127.0.0.1` with a random port, opens the provider's page, and takes the code with PKCE (S256) and `state`.
- Without one, or with `--device`: the device flow. It prints a short code and a URL and waits.

Either way `tal` receives an ID token, calls `token_exchange`, and keeps only our token, in the system's keychain. It registers itself as git's credential helper. Our server never sees the provider's code, refresh token or password. With a provider that offers neither flow, the operator makes the token with `token_create`.

This is the only sign-in that needs `tal`. A person who uses only git can get a token from the forge product's web page, or from the operator.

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
- **Account.** (`iss`, `sub`) selects the person, as in step 4. `acting_for` becomes `oauth client <client_id or azp>`.
- **Scopes** are the right names `read`, `write`, `land` and `check_request`. They become one scope item on `server`, with all refs and all paths. Other words are ignored. A token with none of the four can do nothing. Administration is never possible through such a token.
- **Step-up.** Before the MCP library runs, a small handler reads the tool name from the `Mcp-Name` header and compares the tool's right with the scopes. If one is missing it answers 403 with `error="insufficient_scope"`, `scope="…"` and `resource_metadata`. The library checks that the header and the body name the same tool. This answer is only for a missing **scope**. A person who lacks the **right** gets a normal `denied` result, because a new token would not help.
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

- A trust must list at least one claim besides `iss`. Values are compared as whole text. There is no wildcard.
- Use the claims that cannot be renamed: `repository_id` on GitHub, `project_id` on GitLab. Add `ref`, or `ref_protected` on GitLab. Without a branch claim, every branch of that CI project may act as the service. On GitHub add `event_name=push` too: a workflow of the kind `pull_request_target` runs with the `ref` of the base branch, and may handle a stranger's code.
- GitHub changed its default `sub` for repositories created after 15 July 2026, so a trust on `sub` is fragile.

### What a run of an agent looks like

```
tal agent token claude --in acme/shop --right write --right land \
    --ref 'refs/heads/agent/*' --path docs --hours 2 --label 'model=x run=812'
```

This is `token_create` with `for: "ana.claude"`. The agent account is created on first use. The run can write drafts and `agent/*` branches in one repository, under `docs`, for two hours, and never more than Ana can do herself.

### What the server must not become

It has no passwords, login page, sessions, consent page, second factor, password reset, SAML, LDAP, SCIM or mail. It issues no ID tokens, and nobody else should accept a `tal_` token. A directory sync, such as SCIM, is a product with `principal_admin` that calls `principal_set` and `member_set`. That call, and not the 7 days of a login token, is how a person who leaves is locked out: SSH keys and running agents stop with it.

## Emails and SSH keys

**Emails** matter for two things: the committer line that the server writes, and the check on pushed commits. An address enters in two ways: the identity provider says it is verified, or a holder of `principal_admin` registers it. The server sends no mail. An address belongs to one account. Every account also has a built-in one, `<name>@users.<host of public_url>`, which needs no row.

- *Written commits.* The committer line is the account's display name and primary address, or the built-in address. An agent always uses its built-in address.
- *Pushed commits.* The committer address of each commit that this repository does not have yet must belong to the account that pushes. For an agent, its owner's addresses count as well. Two exceptions: the right `push_others`, and, in a fork, commits that the source already shows to this caller. The second one makes "update my fork" work without a special right.

**SSH keys.** Accepted: `ssh-ed25519`, `ecdsa-sha2-nistp256`, their security-key forms, and RSA of at least 3072 bits. A key gets a scope like a token, stays bound to the scope and the revocation of the token that registered it (but not to its expiry), and lives 366 days at most. It needs `credentials`. One key belongs to one account, because the key alone says who connects. `authorized_keys` options are refused. The key is only for git; it is not used to judge signatures on people's commits.

## May this caller do this?

```go
type Caller struct {
	Principal ID      // who: recorded in every row
	For       ID      // whose grants count: the owner of an agent, else the same
	Anonymous bool
	Layers    []Scope // one for each token in the chain that has a scope
	TokenID   ID
	Label     string
}
type Ask struct { Right, Arg string; Path *[]byte } // Arg: ref or check name
```

**From token to caller**, on every request, with no cache:

1. Check the shape and the checksum. Hash the text and find the row by hash.
2. Refuse if it has expired. Walk up `parent_id`: refuse if any token in the chain is revoked, or if the chain is longer than 4. The expiry of a parent does not matter.
3. Load the account and, for an agent, its owner. Refuse if either is disabled.
4. Every refusal here is 401 with one text, "token is not valid". The log has the reason.

**`May(caller, ask, repo)`** answers yes, `no_scope` or `no_grant`:

```
if caller is nil:                          no_grant
for layer in caller.Layers:
    if no single item in layer covers repo, right, ref or check name, and path:
                                           no_scope
if right is read, repo is public, and (caller is not anonymous or anonymous_read):
                                           yes
if caller is anonymous:                    no_grant
if repo is a fork of a private source and
        May(caller without layers, read, source) is not yes:
                                           that answer
for g in grants of caller.For and of its groups,
        with scope in ('server', owner of repo, repo), not expired:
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
| 8 | Eve | `read` of her private fork of `shop` | no_grant | She cannot read the source |
| 9 | Anonymous | `write` to `docs` | no_grant | |
| 10 | Run token | `write` to `docs/a` in `shop` | yes | |
| 11 | Run token | `write` to `src/x` | no_scope | Path |
| 12 | Run token | `land` on `main` | no_scope | Ana could; this token cannot |
| 13 | Child of the run token, scope "all refs" | `land` on `main` | no_scope | The parent's scope still counts |
| 14 | Child with only `read` and `land` | `write` to `docs/a` | no_scope | |

## Branch rules and path rules

Both are rows, set with `rule_set` by a `repo_admin`. They are not a file in the repository. A file would raise the question which version counts, and a change could loosen its own rule. A product can copy a file into rows.

**Protected.** A ref is protected when any row of `ref_rules` or `path_rules` matches its name. A protected branch:

- moves only to a changeset whose first-parent chain contains the old tip, so it cannot be forced or moved back;
- cannot be deleted.

**Not protected:** `land` on the branch also allows force and deletion. **Tags:** every tag is created once and never moved. Deleting one needs `repo_admin`, and is refused if a rule matches the tag. Only `refs/heads/` and `refs/tags/` can be written by callers.

**Required checks.** Each row of `ref_rules` with a `check_name` adds one. All matching rows count together. The gate itself is in the ci part.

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
1. ref starts with refs/heads/ or refs/tags/, else invalid.
2. An import or follow job with the right import: skip 3 to 8.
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

**Why this is safe.** The old tip is on the chain. If a path differs between the old and the new tip, at least one step on the chain changed it, and that step was checked. No parent, however it was chosen, can bring a change in unseen.

**Why it does not stop daily work.** The complaint was that a writer limited to `docs` is refused when their branch merged `main`. Their own branch has no rule, so that push is free. When it comes to `main`, by `land` or as a merge made on top of `main`, the difference to `main` holds only their own change. What stays refused is a writer for `docs` who merges a release branch with changes in `src` into `main`. That is right: they would bring `src` changes to `main`.

So do not put path rules on personal branches: a rule on `refs/heads/*` protects every branch, and nobody can rebase one any more. `rule_set` returns the existing branches that a new rule protects, so the mistake shows.

**Paths in a token** also apply when changesets are created, on any branch: in `changeset_create`, and in `pre-receive` for each changeset that the push brings. For a merge, a path counts there only if it differs from **every** parent. A stock merge of `main` therefore passes, and an extra edit inside the merge does not. This weaker form is never used for a protected branch.

### The attack, tried on real git merges

A writer may change `docs` only. "Exception 1" is the text in `git-compat.md`, "exception 2" the tighter one in `dev-styles.md`.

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

A forge product reads the changed paths, knows its owners, collects the approvals, and reports `pass`. Only its service has `check_report` on `approval/*`.

**An approval belongs to exact content.** It is a check on a changeset id. That id covers the message, the changed files and all parents, so an approval of the top of a stack covers the stack and nothing else. Three cases:

1. *The author changes something.* The id is new and has no approval. The product decides whether an old approval still counts, and may report again.
2. *The land rebases.* The landed ids are new, but the check of the source counts, because a rebase by path gives **the same files with the same contents**. Only the ground below moved. The gate must verify this: each changed path of a landed changeset has the same mode and content there as in its source.
3. *The land merges contents* (step 6). The result has a file that nobody approved and nobody tested. Then the source's checks do **not** count. The land is refused with `checks_missing`, the result stays as a draft, and its id is in the answer. The caller asks for checks on that one.

**Put the branch in the name.** A check row has no branch. If `main` and `release/1.0` both require `approval`, an approval for `main` also opens `release/1.0`, where the same changeset can bring more commits along. So use `approval/main` and `approval/release`.

**No callback is left.** What the plan called admission is this: a product protects a branch with a check that only it can report. A push without it is refused, the product sees the request, decides in its own time, and the second push passes. What this cannot do is decide on each *read*, or by network address. A reverse proxy can.

## Read permission by directory

There is none, and none is planned. A clone needs every tree and file. Even without contents, tree ids, diffs, `git log --stat`, blame and conflict messages show names and prove guesses about contents.

The way round: put the private directory in a **repository of its own**, with its own grants, and include it as a submodule, or let the build fetch it. `git filter-repo` splits an existing directory out with its history. The old history of the first repository still holds the files; if they are secret, use the removal of secrets as well.

## Outside contributors

1. The operator turns on `sign_up` for an issuer. Anyone who can sign in there gets an account that can read public repositories and own repositories under its own name.
2. The contributor calls `repo_fork` with their own name as the owner. This needs `read` on the source, nothing else.
3. They push to the fork or use `changeset_create` there.
4. A forge product shows the change. Checks are requested in the target repository by someone with `check_request` there. An outsider does not have it, so an outsider cannot start code on your runners.
5. A maintainer lands it with `land(source repository, changeset, target branch)`. The author line stays the contributor's. The committer is the maintainer.

The outsider needs no right in the target at any time. The limits below apply to them from the first call.

## Limits

They belong to an account. A call of an agent counts for the agent and for its owner, so ten agents do not give ten times the limit, and one wild agent cannot use up everything its owner has. `limits` overrides a number for one account. The numbers are guesses to be replaced by measurements.

| Name | Person, service | Agent | No token, per address | Enforced in |
|---|---|---|---|---|
| `calls_per_minute` | 600 | 300 | 60 | The wrapper around every operation |
| `calls_at_once` | 20 | 10 | 4 | The same |
| `git_at_once` | 10 | 4 | 2 | The git handler, before it starts git |
| `upload_bytes_per_day` | 10 GiB | 2 GiB | 0 | The upload handler and the pack reader |
| `open_drafts` | 2,000 | 500 | 0 | The transaction that inserts into `drafts` |
| `open_checks` | 100 | 20 | 0 | `check_set` |
| `owned_repos` | 100 for a person; none for an organisation | | 0 | `repo_create`, `repo_fork` |

- Over a limit: `rate_limited`, HTTP 429, with `Retry-After` for the first four. For the counted ones the text says what to remove.
- The first four live in memory (`golang.org/x/time/rate`), in each server. Two servers therefore allow up to twice the number. A restart forgets them. That is enough to stop a loop, which is their purpose. The map holds at most 100,000 entries and drops the oldest.
- The last three are a `SELECT count(*)` in the same transaction. Two calls at the same moment can pass the limit by one or two.
- 20 failed tokens in a minute from one address give 429 for that address. `token_exchange` counts there as well.
- Size limits for one request (files, paths, message, stack) belong to the parts that read them.

## Signatures of the server

**The server signs every commit it writes**: `changeset_create`, a rebase or merge by `land`, a revert. It never signs a pushed or imported commit, which keeps its own signature or none. This must exist in step 1, before the first real commit, because the signature is inside `Tail`.

- **Format:** git's SSH signature (`gpg.format=ssh`): namespace `git`, SHA-512, Ed25519, in the `gpgsig` header after the committer line. It adds 306 bytes. Go code of about 30 lines writes it with `golang.org/x/crypto/ssh`; no `ssh-keygen` on the server.
- **Same input, same id.** An Ed25519 signature has no random part, so a repeated `changeset_create` still gives the same id. After a change of the key a repeated call gives a second draft, which is harmless.
- **What it says:** "this server wrote this commit, and the committer line is the account that asked". It does not say that the content is good.
- **When `land` rebases**, it drops the old `gpgsig`, writes the new committer line and signs again.
- **The key** is one file, `signing_key`, mode 0600, made at the first start if it is missing. It is not in the database, because then every backup would hold it. Several servers use the same file. `tal backup` does not copy it and says so.
- **Change of key:** put the new file on every server and restart them. The first one that starts adds a row to `signing_keys` and ends the old row one day later, so that a server not yet restarted still signs validly.
- **How to verify:** `GET /v1/signing_keys` returns an `allowed_signers` file.

```
$ curl -s https://tal.example/v1/signing_keys > ~/.config/talea-signers
$ git config gpg.ssh.allowedSignersFile ~/.config/talea-signers
$ git verify-commit HEAD
Good "git" signature for tal@tal.example with ED25519 key SHA256:HCZ4…
```

A line looks like `tal@tal.example valid-after="20261231",namespaces="git" ssh-ed25519 AAAA…`. A date without a zone is read as local time, so the server writes one day of margin on each side. The client needs git with SSH signatures (2.34) and an OpenSSH that knows these dates (8.8). The dates are compared with the time **in the commit**, which a thief of the key can choose. So a stolen key must be removed from the list, not only ended: `tal admin key-revoke` deletes the row, and all commits signed with it stop verifying.

After the removal of a secret, later commits get new git ids, and the signatures in them no longer verify, those of the server included. The new ids are in the published list.

**Proof of who landed what.** `ref_moves` is the record. `ref_move_proof(repo, move_no)` returns it as a signed statement that can be kept or sent on. It is made on request and not stored:

```json
{ "_type": "https://in-toto.io/Statement/v1",
  "subject": [{ "name": "acme/shop refs/heads/main", "digest": { "gitCommit": "9fce…" } }],
  "predicateType": "urn:talea:ref-move:v1",
  "predicate": { "move_no": 4711, "old": "81aa…", "principal": "ana.claude", "for": "ana",
                 "via": "land", "label": "model=x run=812", "at": "2027-01-05T10:00:00Z",
                 "rules": ["refs/heads/main"], "checks": ["test"] } }
```

The signature is the same kind, with the namespace `ref-move@talea`, so `ssh-keygen -Y verify` checks it, and it can never pass as a commit signature. `rules` and `checks` are those in force **now**. The statement proves what our database says; it does not protect against someone who can change the database.

## Records

- **Changes of access** go to `access_changes`, in the transaction of the change: account, token, operation and its JSON input. Tokens for agent runs are left out, because the `tokens` row is the record.
- **Reads are not stored in the database.** Every request writes one line of JSON to the server's log: time, account, token id, operation, repository, revision, result, bytes, duration, address. A clone is one line. The operator keeps these lines as long as their rules ask. A row for each read would make reads write, which is what a large installation can least afford.
- A token, an ID token or a private key never appears in either. The log shows `token_id`.

## Operations

All are `/v1` calls and `tal` subcommands. **None is an MCP tool**: an agent almost never needs one, and each tool costs context in every turn. A `denied` answer already says what is missing. Errors that all share are left out: `invalid`, `not_found`, `denied`, `rate_limited`.

| Operation | Input | Output | Right | Step |
|---|---|---|---|---|
| `whoami` | `repo?` | account, owner, label, expiry; with a repository: rights and patterns | any token | 1 |
| `token_create` | `for?`, `scope`, `label`, `seconds` | text (once), id, expiry | oneself or one's agent: any token; a service: `repo_admin` on its owner; another person: `server_admin`; `credentials` to outlive this token | 1 |
| `token_list` | `principal?`, `cursor` | rows without the hash | own and own agents, or as above | 1 |
| `token_revoke` | `token_id`, `only_this` | number stopped | the same | 1 |
| `principal_create` | `kind`, `name`, `display` | account | agent: its owner; team or service: `repo_admin` on the owner; person, organisation, or a service without an owner: `principal_admin` | 1 |
| `principal_set` | `name`, `display?`, `new_name?`, `disabled?` | account | display: itself; an agent: its owner; a team or service: `repo_admin` on its owner; else `principal_admin`. Only `server_admin` may change an account that has `server_admin`. | 1 |
| `grant_set` | `principal`, `in`, `right`, `pattern`, `expires?`, `remove` | row | `repo_admin` there, or `server_admin` | 1 |
| `grant_list` | `in` or `principal`, `cursor` | rows | the same; or about oneself | 1 |
| `limit_set` | `principal`, `name`, `value?` | row | `principal_admin` | 1 |
| `access_change_list` | `repo?`, `after`, `cursor` | rows | `repo_admin` of the repository, else `server_admin` | 1 |
| `email_set` | `principal`, `email`, `primary`, `remove` | rows | add: `principal_admin`; primary and remove: oneself with `credentials` | 1 |
| `member_set` | `group`, `principal`, `remove` | row | `repo_admin` on the group's owner, or `principal_admin` | 2 |
| `rule_set` | `repo`, `ref`, one of `protect`, `check`, (`path`, `principal`), `remove` | row | `repo_admin` | 2 |
| `rule_list` | `repo` | rows | `read` | 2 |
| `ref_move_proof` | `repo`, `move_no` | statement, signature | `read` | 2 |
| `ssh_key_add` | `public_key`, `scope?`, `label`, `seconds` | key id, fingerprint | oneself with `credentials`; `conflict` if the key is taken | 4 |
| `ssh_key_list`, `ssh_key_revoke` | `principal?` / `key_id` | rows | oneself, or `principal_admin` | 4 |
| `token_exchange` | `token`, `as?`, `scope?`, `label?`, `seconds?` | text (once), account, expiry | none | 5 |
| `trust_set`, `trust_list` | `service`, `issuer`, `claims`, `scope`, `remove` | row | `repo_admin` on the service's owner | 5 |

Plain `GET`, without a token: `/v1/sign_in` (step 5), `/v1/signing_keys` (step 1), the metadata document (step 5).

The code is one Go package, `access`, with the functions `Resolve`, `May`, `PathsAllowed`, `Exchange` and `Sign`. New dependencies: `go-oidc` with `go-jose`, `golang.org/x/oauth2` in the client, `x/time`. `x/text` and `x/crypto` are already there through pgx and the SSH server.

**Before the format freezes** only two things are needed: the signature in `Tail`, and the built-in email form, because both end up in hashed bytes.

## When things fail

| Case | Outcome |
|---|---|
| The identity provider is down | No new sign-in and no new CI token. All existing `tal_` tokens work, because they need only our database. MCP access tokens work while the keys are in memory. |
| Crash during the first sign-in | One transaction: the account with its rows exists, or nothing. A second try works. |
| Two first sign-ins of one person at once | The primary key of `identities` stops the second. It reads the row of the first and goes on. |
| The answer of `token_create` is lost | A token exists that nobody knows. It expires. `token_list` shows it. The caller creates another. |
| A right is taken away while a land runs | Rights are read inside the transaction. If the land committed first, it stands; else it is refused. |
| A rule changes while a land runs | Both lock the repository row, so one is first. |
| A token expires during a long clone or push | A clone goes on: it was checked at the start. A push is checked again in `moveRefs` and refused. The client gets the text with "token is not valid". |
| A write is forwarded to another server | The first server sends the account, the token id and the layers. The home reads the grants again in its transaction. |
| The signing key file is missing on a server that has signed before | The server refuses to start. A silently new key would break verification for everyone. `tal admin key-new` makes one on purpose. |
| The clocks differ | Outside tokens: 60 seconds for `exp` and `iat`; the library allows 5 minutes for `nbf`. Ours: none, they use our own clock. |

## Security

- **Stolen token.** It gives its scope until its expiry. It cannot make itself live longer. `token_revoke` stops it, its children and its keys. It does not stop what an administrator's token gave to others: tokens for services, grants, trusts. `access_changes` lists those, with the `token_id` that made them.
- **Text in a repository tells an agent to do harm.** The agent can do only what its run token allows. Give runs `land` on `agent/*` and let required checks guard `main`.
- **Laundering.** An agent limited to `docs` cannot create a changeset outside `docs`. But rules at the branch test the account that **lands**. If a strong account lands a stranger's draft, the strong account's rights count. A product that lands for its users must use each user's token, not its own service.
- **An agent passes its own test.** `check_report` is never implied, never through OAuth, and must be named in the token.
- **An ID token for another program.** `aud` must be ours. A CI token has `public_url`, a person's has a client id; one cannot be used as the other.
- **Account takeover by email.** Impossible here: email is never a key.
- **Name takeover.** Old names stay blocked, and scopes and grants hold ids.
- **Trusting a team or a service of another organisation.** A grant to `acme.core` trusts whoever administers `acme`, because they choose its members and make its tokens. `grant_set` returns that owner.
- **Guessing.** Tokens have 256 random bits. Wrong and unknown repositories give the same answer. Response times were not measured.
- **The server fetches URLs** only from the configured issuers, over `https`, with a limit of 1 MiB and 10 seconds.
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
| Signed attestation stored at each move, chained rows | The rows are the record; signing on request is one function | An auditor who does not trust the database operator, or SLSA source level 2, which wants the statement made at the time of the move |
| Signature rules for people ("only signed commits") | A product can report it as a check | |
| Limits shared between servers | Needs a write for each call | Abuse that a factor of two does not stop |
| Token renewal, IP allow lists | A stolen token would renew itself; a proxy filters addresses | |

## Tests that prove it

Each runs on SQLite and PostgreSQL unless it needs no database.

1. The truth table above, as a table test on `May`. Nil caller: refused for every operation in the table of operations.
2. For every operation and a token with no rights: `not_found` for a private repository, and the same bytes for a missing one.
3. Token chain: login, run, sub-run. `logout` stops only the first. `token_revoke` on the first stops all three and an SSH key. Disabling the owner stops all.
4. An agent's `token_create` with `for` set to its owner is refused.
5. A token whose repository was deleted and created again with the same name does not work on the new one.
6. A fake issuer on `httptest`: right token accepted; wrong audience, wrong issuer, expired, `alg: none`, HS256 with the public key, and changed payload refused; a new key accepted after one minute; 50 forged tokens cause one key fetch.
7. `tal login` against the fake issuer, with the device flow and with the loopback flow; a wrong PKCE verifier fails.
8. MCP: no token gives 401 with metadata; missing scope gives 403 with `insufficient_scope`; a header that names another tool than the body gives 400; an access token for another audience gives 401.
9. Path rules: the table of attacks with a stock git client pushing over HTTPS. Then a fuzz test: random histories and merges; if a push by the `docs` writer is accepted, `git diff --name-only old new` lists only `docs`.
10. A property test: adding any row to `ref_rules`, or a row with a new pattern to `path_rules`, never turns a refusal into an acceptance.
11. A rule change and a land at the same moment, 1,000 times: each landed move obeys the rules that were in force at its `move_no`.
12. `git verify-commit` on a commit from `changeset_create`, from a rebasing `land`, and after a key change. The same call twice gives the same id.
13. A `docs` approval: `pass` on the source; `main` moves in another file: lands. The author amends: refused. A land with a merged file: refused, and the new id is returned.
14. Limits: call 601 in a minute gives 429 with `Retry-After`. Two agents together cannot pass the owner's limit.
15. The log of a full test run contains no text that matches `tal_[a-z2-7]{58}`.

## Needs from other parts

| Part | Needed |
|---|---|
| format, merging | Server-written commits carry `gpgsig` as the last header of `Tail`. It is made after the git tree id and the parents' git ids are known, and before the native id. A rebase drops the old one. |
| storage | `repos.visibility`, `repos.forked_from`, `repos.owner` equal to a `principals.name`. The columns `acting_for` and `via` as they are; `acting_for` gets the token's label. `repo_list` built on `grants` and `visibility`. The job `expire` also cleans `tokens` and `ssh_keys`. Backup leaves out the signing key. |
| storage (`moveRefs`) | The place of the check: after the mode, before the required checks, on the rebased changesets, inside the transaction. |
| ci | The gate reads `ref_rules.check_name`. It counts a source's checks only when the landed files equal the source's (see "An owner must approve"). `check_set` accepts a changeset of a fork: it takes the source repository as well, and the row belongs to the target. |
| git side | Basic and SSH credentials go to `Resolve`. `pre-receive` runs the committer check and the token's path check for each new changeset. |
| servers | The configuration fields above. The caller's address when a proxy stands in front, for the limits. The same signing key on all servers. The forwarded call carries account, token id and layers. |
| protocol | The operations above in the common table, each with `mcp: false`. |
| removal | Its list of new ids also says that server signatures in rewritten commits no longer verify. |

## Conflicts

1. **Path rules and merges.** `git-compat.md` exempts paths merged from a protected branch. `dev-styles.md` found a hole and added a condition. A probe broke that condition as well, with a stock merge of a release branch. This file removes the exception. The risk row in `proposal.md` can be closed.
2. **Rights on tokens.** `design.md` and `mcp-surface.md` put paths, refs and rights on the token only, set by the operator. Here they are grants of the account, and the token narrows them.
3. **Callbacks.** `proposal.md` plans "sign-in and admission callbacks" in step 5. Both are gone. The demonstration of step 5 ("an outside program refuses a push") still works, with a required check.
4. **SSH keys.** `interfaces.md` says that revoking the token that registered a key revokes the key. This stays true for `token_revoke`. `tal logout` is not a revocation and leaves keys alone; otherwise a login that lasts 7 days would make keys useless.
5. **No identity.** `design.md` rejects every call with no identity. With `anonymous_read` on, a public repository is an exception, off by default.
6. **The brief's list of rights** gets one more, `principal_admin`. The tables `group_members`, `identities`, `trusts`, `signing_keys` and `access_changes` are new names.

## Checked and not checked

**Run on 2026-12-27**, with Go 1.27.5, git 2.43.0, PostgreSQL 16.16, `modernc.org/sqlite` v1.64.0, `pgx` v5.14.0, `go-oidc` v3.22.0, `oauth2` v0.38.0, MCP Go SDK v1.9.1, OpenSSH 9.6p1. The programs were throwaway probes, not product code.

- The tables of this file on both databases, with a stand-in for `repos`. 22 cases of `May` and 10 cases of the token chain on both.
- Lookup among 100,000 tokens plus the account: 0.15 ms on SQLite and 0.4 ms on PostgreSQL over local TCP; `May`: 0.12 and 0.23 ms. The machine was busy with other work; an earlier, simpler form took 0.02 to 0.05 ms.
- Token text: 62 characters. Of all one-letter changes the checksum missed 3, all in the last letter, which has two unused bits. The hash lookup still refuses them.
- Folding: `SRC`, `é` in two forms, and `ß` against `SS` compare equal; bytes that are not UTF-8 stay distinct.
- The identity provider was a local fake over TLS. Every line of test 6 and both flows of test 7 ran with it.
- The answers 401, 403 and 400 of test 8 with the MCP Go SDK behind the small handler.
- The table of attacks with real git merges (`git merge-tree`, `git commit-tree`, `git diff-tree`) and 186 random pushes. The rules ran in a Python model, not in `moveRefs`.
- SSH signatures from about 30 lines of Go: `git verify-commit` accepted a good one and refused an ended key, an unlisted key and a changed message. Same id twice. 0.17 ms and 306 bytes for each commit. `ssh-keygen -Y verify` accepted a statement, and refused it under the namespace `git`.

**Read on 2026-12-27:** the MCP authorization pages of revision 2026-07-28 ([overview](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization), [discovery](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/authorization-server-discovery), [registration](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/client-registration), [security](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/security-considerations)) and the [list of extensions](https://github.com/modelcontextprotocol/ext-auth); the ID token pages of [GitHub](https://docs.github.com/en/actions/reference/security/oidc) and [GitLab](https://docs.gitlab.com/ci/secrets/id_token_authentication/); [SLSA source requirements 1.2](https://slsa.dev/spec/v1.2/source-requirements); git's text on [`gpg.ssh.*`](https://raw.githubusercontent.com/git/git/master/Documentation/config/gpg.adoc); the [digest names of in-toto](https://github.com/in-toto/attestation/blob/main/spec/v1/digest_set.md). The GitHub, GitLab, SLSA, git and in-toto pages were read through a summarising tool, not word by word.

**Not checked.** No real identity provider and no real CI token. Which providers can put our URL in `aud`, and which offer the device flow: not looked up. The RFCs for token exchange (8693), the device flow (8628) and native apps (8252) were not opened; the two flows ran through the Go library. The SSH server, security-key signatures, the race tests (4, 5, 9 with a real push, 10, 11, 13, 14) and response times as a leak. All numbers under Limits and all token lifetimes are choices, not measurements. The minimum versions git 2.34 and OpenSSH 8.8 for the client come from documentation and memory; only git 2.43 with OpenSSH 9.6 ran.
