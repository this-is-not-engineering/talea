-- Talea: the complete database schema of all parts. It is the first migration.
--
-- Above each table stands [file, step]: the file in this directory that owns the table and gives
-- the reasons, and the step of the plan that first writes rows. Tables of later steps stay empty
-- until then. A file that shows its own tables shows exactly this text.
-- The working copy of a client has its own small database; see checkout.md.
--
-- One text serves SQLite and PostgreSQL 16. PostgreSQL runs it unchanged. For SQLite the migration
-- runner first makes three textual replacements:
--   BYTEA -> BLOB     BIGINT -> INTEGER     /*sqlite X */ -> X
-- X is STRICT or WITHOUT ROWID, STRICT. A strict table refuses a text where bytes belong. The Go
-- driver of PostgreSQL turns such a text into bytes without an error, so this test needs SQLite.
--
-- How the two differ, and what the program does about it:
--   foreign keys   SQLite checks them only with PRAGMA foreign_keys = 1, on each connection.
--   TEXT           PostgreSQL refuses a NUL and invalid UTF-8; SQLite takes both. So every text is
--                  checked in Go before it is written, also the end of a log or an error of git.
--   order of TEXT  SQLite compares bytes. PostgreSQL does so only with the collation C or C.UTF-8;
--                  the server refuses to start with another one.
--   index rows     PostgreSQL refuses an index row above 2,704 bytes. Paths have at most 2,048
--                  bytes, ref names and patterns at most 512 (format.md). Every other text that
--                  a caller puts into a key has at most 255 bytes: request_key, names of checks,
--                  identities. Then every key fits.
--   row locks      SQLite has none: a write transaction is BEGIN IMMEDIATE.
--   statistics     After the migrations the runner turns off the statistics of PostgreSQL for every
--                  pool_id and repo_id. A new pool would else be read as a whole (storage.md).
--
-- Fixed rules for every table:
--   content ids      32 bytes (SHA-256)     git ids     20 bytes (SHA-1)
--   random row ids   16 bytes (crypto/rand) times       microseconds since 1970, UTC
--   ref names, owner and repository names: TEXT, valid UTF-8, compared byte by byte
--   paths: bytes. Truth values: BIGINT, 0 or 1.
--   Lists of words are TEXT and are checked in Go, not by a CHECK, because SQLite cannot change one.
--   Each foreign key whose target rows are deleted in daily work has an index on its own side.

-- ======================================================================
-- This schema

-- [storage.md, step 1] the migrations that ran; version = release * 100 + counter (servers.md)
CREATE TABLE schema_migrations (
  version    BIGINT NOT NULL PRIMARY KEY,
  applied_at BIGINT NOT NULL
) /*sqlite STRICT */;

-- ======================================================================
-- Repositories and pools: storage.md

-- [storage.md, step 1] repositories that share stored objects: a source and its forks
CREATE TABLE pools (
  pool_id    BYTEA  NOT NULL PRIMARY KEY CHECK (length(pool_id) = 16),
  split_from BYTEA,                      -- pool this one was split from; no foreign key, it may be gone
  salt_key   BYTEA  NOT NULL CHECK (length(salt_key) = 32), -- secret; copied when a pool is split
  created_at BIGINT NOT NULL
) /*sqlite STRICT */;

-- [storage.md, step 1] one repository; its row is the lock for all its writes
CREATE TABLE repos (
  repo_id        BYTEA  NOT NULL PRIMARY KEY CHECK (length(repo_id) = 16),
  pool_id        BYTEA  NOT NULL REFERENCES pools (pool_id),
  owner          TEXT   NOT NULL,
  name           TEXT   NOT NULL,
  visibility     TEXT   NOT NULL,        -- 'private', 'public'
  default_branch TEXT   NOT NULL,        -- full name, 'refs/heads/main'; the branch may not exist yet
  forked_from    BYTEA,                  -- repo_id; no foreign key, the source may be gone
  mode           TEXT   NOT NULL,        -- 'normal', 'archived', 'following', 'removing', 'deleted', 'purging'
  move_no        BIGINT NOT NULL,        -- last number used in ref_moves
  event_no       BIGINT NOT NULL,        -- last number used in events
  event_shown    BIGINT NOT NULL,        -- last event that readers may see
  removal_no     BIGINT NOT NULL DEFAULT 0, -- removals finished; older git copies and snapshots are invalid
  created_at     BIGINT NOT NULL,
  UNIQUE (owner, name),
  UNIQUE (repo_id, pool_id)              -- target of the foreign keys that carry pool_id
) /*sqlite STRICT */;
CREATE INDEX repos_by_pool ON repos (pool_id);

-- ======================================================================
-- History of a pool: storage.md; the hashed bytes are in format.md

-- [storage.md, step 1] one changeset, equal to one git commit
CREATE TABLE changesets (
  pool_id      BYTEA  NOT NULL REFERENCES pools (pool_id),
  changeset_id BYTEA  NOT NULL CHECK (length(changeset_id) = 32),
  tail         BYTEA  NOT NULL,          -- raw git commit bytes from the author line to the end
  git_tree_fix BYTEA,                    -- hashed root git tree id, only if the derived one differs
  -- derived, not hashed:
  git_id       BYTEA  NOT NULL CHECK (length(git_id) = 20),
  tree_id      BYTEA  NOT NULL,          -- native root tree
  generation   BIGINT NOT NULL,          -- 1 + highest generation of the parents; a root has 1
  chain_id     BIGINT NOT NULL,          -- random; a chain is a run of first parents. A move can change it (storage.md)
  depth        BIGINT NOT NULL,          -- 1 + depth of the first parent; a root has 1
  committed_at BIGINT NOT NULL,          -- time of the committer line in tail
  created_at   BIGINT NOT NULL,          -- when this server received it
  PRIMARY KEY (pool_id, changeset_id),
  UNIQUE (pool_id, git_id),
  UNIQUE (pool_id, chain_id, depth)
) /*sqlite STRICT */;

-- [storage.md, step 1] parents in their order
CREATE TABLE changeset_parents (
  pool_id      BYTEA  NOT NULL,
  changeset_id BYTEA  NOT NULL,
  position     BIGINT NOT NULL,          -- 0 is the first parent
  parent_id    BYTEA  NOT NULL,
  PRIMARY KEY (pool_id, changeset_id, position),
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE,
  FOREIGN KEY (pool_id, parent_id)    REFERENCES changesets (pool_id, changeset_id)
) /*sqlite STRICT */;
CREATE INDEX changeset_parents_by_parent ON changeset_parents (pool_id, parent_id);

-- [storage.md, step 1] one stored file content; the bytes are in a file or a bucket
CREATE TABLE contents (
  pool_id     BYTEA  NOT NULL REFERENCES pools (pool_id),
  content_id  BYTEA  NOT NULL CHECK (length(content_id) = 32),
  git_id      BYTEA  NOT NULL CHECK (length(git_id) = 20),
  size        BIGINT NOT NULL,           -- of the raw bytes
  file_name   TEXT   NOT NULL,           -- 'ab/ab12…34.<16 hex>[.gz]' below the pool's directory; never reused
  stored_size BIGINT NOT NULL,           -- bytes of the file
  created_at  BIGINT NOT NULL,
  PRIMARY KEY (pool_id, content_id),
  UNIQUE (pool_id, git_id)
) /*sqlite STRICT */;

-- [storage.md, step 1]
CREATE TABLE changeset_files (           -- hashed: the exact difference to the first parent
  pool_id      BYTEA  NOT NULL,
  changeset_id BYTEA  NOT NULL,
  path         BYTEA  NOT NULL,
  mode         BIGINT NOT NULL,          -- 0 deleted, 1 regular, 2 executable, 3 symbolic link, 4 submodule
  content_id   BYTEA,                    -- modes 1 to 3
  submodule_id BYTEA,                    -- mode 4: commit id in the other repository
  PRIMARY KEY (pool_id, changeset_id, path),
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE,
  FOREIGN KEY (pool_id, content_id)   REFERENCES contents (pool_id, content_id)
) /*sqlite STRICT */;
CREATE INDEX changeset_files_by_content ON changeset_files (pool_id, content_id);
CREATE INDEX changeset_files_by_path    ON changeset_files (pool_id, path, changeset_id);

-- [storage.md, step 1]
CREATE TABLE trees (                     -- derived: one row for each distinct directory
  pool_id    BYTEA  NOT NULL REFERENCES pools (pool_id),
  tree_id    BYTEA  NOT NULL CHECK (length(tree_id) = 32),
  git_id     BYTEA  NOT NULL CHECK (length(git_id) = 20),
  base_id    BYTEA,                      -- NULL: data holds all entries; else only the difference to base_id
  base_depth BIGINT NOT NULL,            -- 0 without a base, else 1 + base_depth of the base; at most 31
  data       BYTEA  NOT NULL,            -- an empty tree has empty bytes, not NULL (a nil slice of Go becomes NULL)
  PRIMARY KEY (pool_id, tree_id),
  FOREIGN KEY (pool_id, base_id) REFERENCES trees (pool_id, tree_id)
) /*sqlite STRICT */;
CREATE INDEX trees_by_base ON trees (pool_id, base_id) WHERE base_id IS NOT NULL;
CREATE INDEX trees_by_git_id ON trees (pool_id, git_id);

-- [storage.md, step 1]
CREATE TABLE changeset_trees (           -- derived: the directories that a changeset rewrote
  pool_id      BYTEA NOT NULL,
  changeset_id BYTEA NOT NULL,
  tree_id      BYTEA NOT NULL,
  PRIMARY KEY (pool_id, changeset_id, tree_id),
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE,
  FOREIGN KEY (pool_id, tree_id)      REFERENCES trees (pool_id, tree_id)
) /*sqlite STRICT */;
CREATE INDEX changeset_trees_by_tree ON changeset_trees (pool_id, tree_id);

-- [storage.md, step 3] only imports and pushes bring them
CREATE TABLE git_trees (                 -- git trees kept as received, because derivation gives another id
  pool_id BYTEA NOT NULL REFERENCES pools (pool_id),
  git_id  BYTEA NOT NULL CHECK (length(git_id) = 20),
  data    BYTEA NOT NULL,
  PRIMARY KEY (pool_id, git_id)
) /*sqlite STRICT */;

-- [storage.md, step 3]
CREATE TABLE tags (                      -- annotated tag objects
  pool_id       BYTEA  NOT NULL,
  tag_id        BYTEA  NOT NULL CHECK (length(tag_id) = 32),
  git_id        BYTEA  NOT NULL CHECK (length(git_id) = 20),
  changeset_id  BYTEA  NOT NULL,         -- the changeset at the end of the chain of tags
  target_tag_id BYTEA,                   -- set when this tag points to another tag
  tail          BYTEA  NOT NULL,         -- raw git tag bytes after the object and type lines
  created_at    BIGINT NOT NULL,
  PRIMARY KEY (pool_id, tag_id),
  UNIQUE (pool_id, git_id),
  FOREIGN KEY (pool_id, changeset_id)  REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE,
  FOREIGN KEY (pool_id, target_tag_id) REFERENCES tags (pool_id, tag_id)
) /*sqlite STRICT */;
CREATE INDEX tags_by_changeset ON tags (pool_id, changeset_id);
CREATE INDEX tags_by_target ON tags (pool_id, target_tag_id) WHERE target_tag_id IS NOT NULL;

-- [storage.md, step 1] git id to native id
CREATE VIEW git_ids AS
  SELECT pool_id, git_id, 'commit' AS kind, changeset_id AS native_id FROM changesets
  UNION ALL
  SELECT pool_id, git_id, 'blob' AS kind, content_id AS native_id FROM contents
  UNION ALL
  SELECT pool_id, git_id, 'tag' AS kind, tag_id AS native_id FROM tags;

-- [storage.md, step 1]
CREATE TABLE origins (                   -- who brought a changeset, verified; imports write none
  pool_id      BYTEA  NOT NULL,
  changeset_id BYTEA  NOT NULL,
  repo_id      BYTEA  NOT NULL,          -- no foreign key: the row outlives the repository
  principal_id BYTEA  NOT NULL,
  token_id     BYTEA,
  acting_for   TEXT,                     -- claim of the caller: person, workflow or model
  launched_by  BYTEA,                    -- verified: who started a run under a shared identity (access.md), else NULL
  via          TEXT   NOT NULL,          -- 'mcp', 'http', 'git', 'land'
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (pool_id, changeset_id, repo_id),
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE
) /*sqlite STRICT */;

-- ======================================================================
-- What a repository shows: storage.md

-- [storage.md, step 2] branches and tags
CREATE TABLE refs (
  repo_id      BYTEA  NOT NULL,
  name         TEXT   NOT NULL,          -- full name, 'refs/heads/main'
  pool_id      BYTEA  NOT NULL,
  changeset_id BYTEA  NOT NULL,          -- for an annotated tag: the changeset it leads to
  tag_id       BYTEA,                    -- set for an annotated tag
  move_no      BIGINT NOT NULL,          -- the row of ref_moves that set this value
  PRIMARY KEY (repo_id, name),
  FOREIGN KEY (repo_id, pool_id)      REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id),
  FOREIGN KEY (pool_id, tag_id)       REFERENCES tags (pool_id, tag_id)
) /*sqlite STRICT */;
CREATE INDEX refs_by_changeset ON refs (pool_id, changeset_id);
CREATE INDEX refs_by_tag ON refs (pool_id, tag_id) WHERE tag_id IS NOT NULL;

-- [storage.md, step 2]
CREATE TABLE ref_moves (                 -- append only
  repo_id      BYTEA  NOT NULL REFERENCES repos (repo_id),
  move_no      BIGINT NOT NULL,          -- 1, 2, 3 without a gap in each repository
  ref          TEXT   NOT NULL,
  old_id       BYTEA,                    -- changeset; NULL: the ref was created
  new_id       BYTEA,                    -- changeset; NULL: the ref was deleted
  old_tag_id   BYTEA,
  new_tag_id   BYTEA,
  forced       BIGINT NOT NULL,          -- 1 if the old changeset is not an ancestor of the new one
  principal_id BYTEA  NOT NULL,
  token_id     BYTEA,
  acting_for   TEXT,
  launched_by  BYTEA,                    -- as in origins
  via          TEXT   NOT NULL,          -- 'land', 'git', 'ref_set', 'import', 'follow', 'fork'
  request_key  TEXT,                     -- of the caller, at most 255 bytes; the same key returns this result
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, move_no)
) /*sqlite STRICT */;
CREATE INDEX ref_moves_by_ref ON ref_moves (repo_id, ref, move_no);
CREATE UNIQUE INDEX ref_moves_by_key ON ref_moves (repo_id, principal_id, request_key, ref)
  WHERE request_key IS NOT NULL;

-- [storage.md, step 2] where a changeset landed
CREATE TABLE landed (
  repo_id   BYTEA  NOT NULL,
  ref       TEXT   NOT NULL,
  source_id BYTEA  NOT NULL,             -- the changeset the caller named, or one below it in the stack
  landed_id BYTEA  NOT NULL,             -- the changeset on the branch; equal to source_id if not rebased
  move_no   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, ref, source_id),
  FOREIGN KEY (repo_id, move_no) REFERENCES ref_moves (repo_id, move_no)
) /*sqlite STRICT */;
CREATE INDEX landed_by_result ON landed (repo_id, landed_id);
CREATE INDEX landed_by_move   ON landed (repo_id, move_no);

-- [storage.md, step 2] answers "may this repository show this id?"; the test reads it from step 1 on
CREATE TABLE reached (                   -- derived: what the refs of a repository reach
  repo_id  BYTEA  NOT NULL REFERENCES repos (repo_id),
  chain_id BIGINT NOT NULL,
  depth    BIGINT NOT NULL,              -- this depth and all below it on the chain are reached
  PRIMARY KEY (repo_id, chain_id)
) /*sqlite STRICT */;

-- [storage.md, step 1] changesets on no branch, for a limited time
CREATE TABLE drafts (
  repo_id      BYTEA  NOT NULL,
  changeset_id BYTEA  NOT NULL,
  pool_id      BYTEA  NOT NULL,
  principal_id BYTEA,                    -- whose open_drafts limit counts it. NULL: nobody's; the account is in origins
  created_at   BIGINT NOT NULL,
  expires_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, changeset_id),
  FOREIGN KEY (repo_id, pool_id)      REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id)
) /*sqlite STRICT */;
CREATE INDEX drafts_by_changeset ON drafts (pool_id, changeset_id);
CREATE INDEX drafts_by_expiry    ON drafts (expires_at);
CREATE INDEX drafts_by_time      ON drafts (repo_id, created_at, changeset_id);
CREATE INDEX drafts_by_principal ON drafts (principal_id);

-- [storage.md, step 1]
CREATE TABLE uploads (                   -- "this principal sent these bytes to this repository"
  repo_id      BYTEA  NOT NULL,
  content_id   BYTEA  NOT NULL,
  principal_id BYTEA  NOT NULL,
  pool_id      BYTEA  NOT NULL,
  expires_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, content_id, principal_id),
  FOREIGN KEY (repo_id, pool_id)    REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, content_id) REFERENCES contents (pool_id, content_id)
) /*sqlite STRICT */;
CREATE INDEX uploads_by_content ON uploads (pool_id, content_id);
CREATE INDEX uploads_by_expiry  ON uploads (expires_at);

-- ======================================================================
-- Work in the background: storage.md

-- [storage.md, step 1] the only scheduler
CREATE TABLE jobs (
  job_key     TEXT   NOT NULL PRIMARY KEY,  -- 'expire', 'purge_repo/<hex>'; the key makes work single
  kind        TEXT   NOT NULL,
  repo_id     BYTEA,                        -- no foreign key: a job may outlive the repository
  payload     TEXT   NOT NULL,              -- JSON
  run_after   BIGINT NOT NULL,
  lease_until BIGINT NOT NULL,              -- 0: nobody holds it
  attempts    BIGINT NOT NULL,
  last_error  TEXT
) /*sqlite STRICT */;
CREATE INDEX jobs_by_time ON jobs (run_after);

-- ======================================================================
-- Accounts, tokens, rights and rules: access.md

-- [access.md, step 1] people, agents, services and groups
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

-- [access.md, step 2] who is in a group
CREATE TABLE group_members (
  group_id     BYTEA  NOT NULL REFERENCES principals (principal_id),
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id), -- a person or a service
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (group_id, principal_id)
) /*sqlite WITHOUT ROWID, STRICT */;
CREATE INDEX group_members_by_member ON group_members (principal_id);

-- [access.md, step 1] verified addresses
CREATE TABLE emails (
  email        TEXT   NOT NULL PRIMARY KEY, -- lower case; used to compare
  shown        TEXT   NOT NULL,             -- as given; used in commit lines
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id),
  is_primary   BIGINT NOT NULL,
  proven_by    TEXT   NOT NULL,             -- issuer URL, or 'admin'
  created_at   BIGINT NOT NULL
) /*sqlite STRICT */;
CREATE INDEX emails_by_principal ON emails (principal_id);

-- [access.md, step 5]
CREATE TABLE identities (                -- sign-in: which account an outside identity is
  issuer       TEXT   NOT NULL,
  subject      TEXT   NOT NULL,
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id),
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (issuer, subject)
) /*sqlite WITHOUT ROWID, STRICT */;

-- [access.md, step 1] hashes of tokens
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

-- [access.md, step 4] keys for git over SSH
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

-- [access.md, step 5]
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

-- [access.md, step 1] the rights of an account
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

-- [access.md, step 1] repo_create writes one row; moves read it from step 2 on; merging.md explains on_result
CREATE TABLE ref_rules (                 -- a row makes every matching ref protected
  repo_id      BYTEA  NOT NULL REFERENCES repos (repo_id),
  pattern      TEXT   NOT NULL,          -- 'refs/heads/main', 'refs/heads/release/*'
  check_name   TEXT   NOT NULL,          -- required check; '' only protects
  on_result    BIGINT NOT NULL,          -- 1: only a check on the new tip counts, not one on its source
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, pattern, check_name)
) /*sqlite WITHOUT ROWID, STRICT */;

-- [access.md, step 2]
CREATE TABLE path_rules (                -- a row makes every matching ref protected, too
  repo_id      BYTEA  NOT NULL REFERENCES repos (repo_id),
  pattern      TEXT   NOT NULL,
  path         BYTEA  NOT NULL,          -- empty: the whole tree; 'docs'; 'ci.sh'. No slash at the end
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id), -- person, service or group
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, pattern, path, principal_id)
) /*sqlite WITHOUT ROWID, STRICT */;

-- [access.md, step 1]
CREATE TABLE limits (                    -- only where a principal differs from the built-in number
  principal_id BYTEA  NOT NULL REFERENCES principals (principal_id),
  name         TEXT   NOT NULL,
  value        BIGINT NOT NULL,
  PRIMARY KEY (principal_id, name)
) /*sqlite WITHOUT ROWID, STRICT */;

-- [access.md, step 1]
CREATE TABLE signing_keys (              -- public halves only
  public_key   TEXT   NOT NULL PRIMARY KEY, -- 'ssh-ed25519 AAAA…'
  valid_from   BIGINT NOT NULL,
  valid_until  BIGINT                    -- NULL: in use
) /*sqlite STRICT */;

-- [access.md, step 1]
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

-- ======================================================================
-- Events, other forges and imports: events.md, import.md

-- [events.md, step 2] what happened, for programs
CREATE TABLE events (
  repo_id      BYTEA  NOT NULL REFERENCES repos (repo_id),
  event_no     BIGINT NOT NULL,          -- 1, 2, 3 without a gap in each repository
  kind         TEXT   NOT NULL,          -- 'ref', 'check', 'repo', 'rule', 'removal'
  move_no      BIGINT,                   -- set for kind 'ref' only: hidden until the git copy has this move
  principal_id BYTEA,                    -- NULL: the server did it by itself
  data         TEXT   NOT NULL,          -- JSON, as below; never changed, except by a removal
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, event_no),
  FOREIGN KEY (repo_id, move_no) REFERENCES ref_moves (repo_id, move_no)
) /*sqlite STRICT */;
CREATE INDEX events_by_time ON events (created_at);

-- [events.md, step 3] copy from or to another forge
CREATE TABLE follows (
  repo_id      BYTEA  NOT NULL PRIMARY KEY REFERENCES repos (repo_id),
  direction    TEXT   NOT NULL,          -- 'in': the forge writes. 'out': this server writes
  url          TEXT   NOT NULL,          -- https only, no user or password inside
  credential   BYTEA,                    -- encrypted {"user","password"}; NULL: none
  hook_hash    BYTEA  UNIQUE,            -- SHA-256 of the hook token; direction 'in' only
  principal_id BYTEA  NOT NULL,          -- who set it up; the author of the moves it makes
  state        TEXT   NOT NULL,          -- 'running', 'failing', 'stopped', 'switching'
  problem      TEXT,                     -- JSON; NULL: none
  skipped      TEXT   NOT NULL,          -- JSON list: refs of the source that this server cannot hold; '[]' if none
  failures     BIGINT NOT NULL,          -- in a row
  pushed_move  BIGINT NOT NULL,          -- direction 'out': the forge has every move up to this one
  last_try_at  BIGINT NOT NULL,
  last_ok_at   BIGINT,                   -- NULL: the first run is not done
  created_at   BIGINT NOT NULL
) /*sqlite STRICT */;

-- [import.md, step 3] the last import of a repository; a follow writes its last report here too
CREATE TABLE imports (
  repo_id      BYTEA  NOT NULL PRIMARY KEY REFERENCES repos (repo_id),
  url          TEXT   NOT NULL,          -- https only, no user or password inside; '' for an uploaded bundle
  credential   BYTEA,                    -- encrypted {"user","password"}; NULL: none, or the import has ended
  principal_id BYTEA  NOT NULL,          -- who started it; the author of the moves it makes
  token_id     BYTEA,
  state        TEXT   NOT NULL,          -- 'waiting', 'running', 'done', 'failed', 'stopped'
  progress     TEXT,                     -- JSON {"phase","done","total"}; NULL when it has ended
  report       TEXT,                     -- JSON, NULL until it has ended
  started_at   BIGINT NOT NULL,
  finished_at  BIGINT                    -- NULL: it waits or runs
) /*sqlite STRICT */;

-- ======================================================================
-- Checks: checks.md. This table is also the queue of the runners; there is no other queue table

-- [checks.md, step 5] named test results of a changeset
CREATE TABLE checks (
  repo_id      BYTEA  NOT NULL,          -- the repository whose branch rule asks for it
  changeset_id BYTEA  NOT NULL,
  name         TEXT   NOT NULL,          -- 'test', 'approval/main'
  pool_id      BYTEA  NOT NULL,
  state        TEXT   NOT NULL,          -- 'requested', 'running', 'pass', 'fail'
  output       TEXT   NOT NULL,          -- end of the log, at most 20 KiB; '' if none
  requested_by BYTEA,                    -- NULL: the server asked by itself, or reported without a request
  requested_at BIGINT NOT NULL,          -- order of the queue; without a request the time of the report
  claimed_by   BYTEA,                    -- token_id of the last runner that took it; NULL: none did
  lease_until  BIGINT NOT NULL,          -- until then only claimed_by may report; 0: nobody has it
  attempts     BIGINT NOT NULL,          -- claims since the request; when the second is lost the check fails
  reported_by  BYTEA,                    -- principal that said 'pass' or 'fail'; NULL: open, or the server after two lost claims
  updated_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, changeset_id, name),
  FOREIGN KEY (repo_id, pool_id)      REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE
) /*sqlite STRICT */;
CREATE INDEX checks_by_changeset ON checks (pool_id, changeset_id);
CREATE INDEX checks_open ON checks (name, requested_at) WHERE state IN ('requested', 'running');
CREATE INDEX checks_by_age ON checks (updated_at) WHERE output <> '';

-- ======================================================================
-- Changesets made from others, and names of changes: merging.md

-- [merging.md, step 2] every land that rebases or merges writes here
CREATE TABLE rewrites (                  -- the server made this changeset from another one
  repo_id      BYTEA  NOT NULL,
  changeset_id BYTEA  NOT NULL,          -- the new changeset
  from_id      BYTEA  NOT NULL,          -- its source; a squash has one row for each changeset of the chain
  pool_id      BYTEA  NOT NULL,
  how          TEXT   NOT NULL,          -- 'rebase', 'merge', 'squash', 'pick', 'revert'
  onto_id      BYTEA  NOT NULL,          -- the changeset that the call named as the target
  principal_id BYTEA  NOT NULL,
  merged_files BIGINT NOT NULL,          -- files in it whose contents the server merged
  resolved_files BIGINT NOT NULL,        -- files that the caller sent in `resolve`; at least 1 if work of from_id is left out
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (pool_id, changeset_id, repo_id, from_id),
  FOREIGN KEY (repo_id, pool_id)      REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE
) /*sqlite STRICT */;
CREATE INDEX rewrites_by_from ON rewrites (repo_id, from_id, onto_id);

-- [merging.md, step 5]
CREATE TABLE changes (                   -- one piece of work, whatever its changeset ids are
  repo_id    BYTEA  NOT NULL REFERENCES repos (repo_id),
  change_id  BYTEA  NOT NULL CHECK (length(change_id) = 16),
  label      TEXT   NOT NULL,            -- name found in the commit; '' if none
  target     TEXT   NOT NULL,            -- branch of a push to refs/for; '' if unknown
  versions   BIGINT NOT NULL,            -- last version number used
  landed_id  BYTEA,                      -- NULL: open
  created_at BIGINT NOT NULL,
  PRIMARY KEY (repo_id, change_id)
) /*sqlite STRICT */;
CREATE UNIQUE INDEX changes_by_label ON changes (repo_id, label, target)
  WHERE landed_id IS NULL AND label <> '';
CREATE INDEX changes_open ON changes (repo_id, target, change_id)
  WHERE landed_id IS NULL;

-- [merging.md, step 5] the changesets that a change had
CREATE TABLE change_versions (
  repo_id      BYTEA  NOT NULL,
  change_id    BYTEA  NOT NULL,
  version      BIGINT NOT NULL,          -- 1, 2, 3
  changeset_id BYTEA  NOT NULL,
  pool_id      BYTEA  NOT NULL,
  PRIMARY KEY (repo_id, change_id, version),
  UNIQUE (pool_id, changeset_id, repo_id),
  FOREIGN KEY (repo_id, change_id)    REFERENCES changes (repo_id, change_id),
  FOREIGN KEY (repo_id, pool_id)      REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE
) /*sqlite STRICT */;

-- ======================================================================
-- Large files: large-files.md

-- [large-files.md, step 5]
CREATE TABLE lfs_objects (               -- this repository was given these bytes
  repo_id      BYTEA  NOT NULL,
  oid          BYTEA  NOT NULL,          -- equals contents.content_id
  pool_id      BYTEA  NOT NULL,
  principal_id BYTEA  NOT NULL,          -- who sent the bytes, or who made the fork or the import
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, oid),
  FOREIGN KEY (repo_id, pool_id) REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, oid)     REFERENCES contents (pool_id, content_id)
) /*sqlite WITHOUT ROWID, STRICT */;
CREATE INDEX lfs_objects_by_oid ON lfs_objects (pool_id, oid);

-- [large-files.md, step 1] filled with each new content, so that step 5 need not read old files
CREATE TABLE lfs_pointers (              -- derived: which contents are LFS pointer files
  pool_id    BYTEA  NOT NULL,
  content_id BYTEA  NOT NULL,            -- the pointer file itself
  oid        BYTEA  NOT NULL,            -- what it points to; those bytes may be absent
  size       BIGINT NOT NULL,            -- as the pointer says
  PRIMARY KEY (pool_id, content_id),
  FOREIGN KEY (pool_id, content_id) REFERENCES contents (pool_id, content_id) ON DELETE CASCADE
) /*sqlite WITHOUT ROWID, STRICT */;
CREATE INDEX lfs_pointers_by_oid ON lfs_pointers (pool_id, oid);

-- ======================================================================
-- Removal of secrets: removal.md

-- [removal.md, step 5]
CREATE TABLE removals (                  -- one row for each request and pool
  removal_id   BYTEA  NOT NULL PRIMARY KEY CHECK (length(removal_id) = 16),
  case_id      BYTEA  NOT NULL,          -- the same for all pools of one request
  pool_id      BYTEA  NOT NULL,          -- no foreign key: the row outlives the pool
  repo_id      BYTEA,                    -- set: a block by a repo_admin, for this repository only
  state        TEXT   NOT NULL,          -- 'blocked', 'running', 'done', 'cancelled'
  phase        TEXT   NOT NULL,          -- 'scan', 'ready', then 'rewrite', 'copies', 'hold', 'switch', 'open', 'purge', ''
  position     BYTEA,                    -- where the phase goes on after a crash
  whole_repo   BIGINT NOT NULL,          -- 1: every read of the repositories is refused meanwhile
  plan_id      BYTEA,                    -- SHA-256 over the sorted targets and repositories; set with 'ready'
  request      BYTEA,                    -- JSON with the literals; NULL as soon as the removal ends
  reason       TEXT   NOT NULL,          -- for the log; must not hold the secret
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  started_by   BYTEA,
  started_at   BIGINT,
  finished_at  BIGINT,
  last_error   TEXT
) /*sqlite STRICT */;
CREATE INDEX removals_by_pool ON removals (pool_id, state);

-- [removal.md, step 5]
CREATE TABLE removal_targets (           -- the block list; server only, never shown with its ids
  removal_id   BYTEA  NOT NULL REFERENCES removals (removal_id),
  kind         TEXT   NOT NULL,          -- 'content', 'lfs', 'tail', 'tag', 'name'
  target_id    BYTEA  NOT NULL,          -- content id, content id, changeset id, tag id, SHA-256 of the component
  pool_id      BYTEA  NOT NULL,
  replacement  BYTEA,                    -- new content id, NULL, new tail, new tag tail, new component
  PRIMARY KEY (removal_id, pool_id, kind, target_id) -- a pool split off gets copies of the rows
) /*sqlite WITHOUT ROWID, STRICT */;
CREATE INDEX removal_targets_by_id ON removal_targets (pool_id, kind, target_id);

-- [removal.md, step 5]
CREATE TABLE removal_prints (            -- recognise a removed literal without holding it
  print_id     BYTEA  NOT NULL PRIMARY KEY CHECK (length(print_id) = 16),
  removal_id   BYTEA  NOT NULL REFERENCES removals (removal_id),
  pool_id      BYTEA  NOT NULL,
  repo_id      BYTEA,                    -- as in removals: a block for one repository only
  key          BYTEA  NOT NULL,          -- 32 random bytes; all prints of a pool share one key
  length       BIGINT NOT NULL,          -- of the literal
  roll         BYTEA  NOT NULL,          -- 8 bytes: rolling hash with a base from key
  mac          BYTEA  NOT NULL           -- HMAC-SHA256(key, literal)
) /*sqlite STRICT */;
CREATE INDEX removal_prints_by_pool ON removal_prints (pool_id);

-- [removal.md, step 5] repositories of a removal
CREATE TABLE removal_repos (
  removal_id   BYTEA  NOT NULL REFERENCES removals (removal_id),
  repo_id      BYTEA  NOT NULL,
  old_mode     TEXT   NOT NULL,          -- repos.mode before the block; 'deleted' stays 'deleted'
  state        TEXT   NOT NULL,          -- 'closed', 'built', 'open'
  PRIMARY KEY (removal_id, repo_id)
) /*sqlite WITHOUT ROWID, STRICT */;

-- [removal.md, step 5]
CREATE TABLE removal_rewrites (          -- prepared new values; deleted at the end
  removal_id       BYTEA  NOT NULL REFERENCES removals (removal_id),
  object_id        BYTEA  NOT NULL,      -- changeset or tag
  kind             TEXT   NOT NULL,      -- 'commit' or 'tag'
  new_git_id       BYTEA  NOT NULL,
  new_tree_id      BYTEA,                -- NULL for a tag
  new_git_tree_fix BYTEA,
  new_tail         BYTEA,                -- NULL: the tail stays
  new_changes      BYTEA,                -- the 'changes' part in the bytes of format.md; NULL: it stays
  record           BYTEA,                -- with the salts: the row for erased; NULL: no part is erased
  tail_salt        BYTEA,
  changes_salt     BYTEA,
  git_tree_salt    BYTEA,
  signed_tail_salt BYTEA,
  PRIMARY KEY (removal_id, object_id)
) /*sqlite STRICT */;

-- [removal.md, step 5]
CREATE TABLE retired_git_ids (           -- old ids of commits and tags; server only
  pool_id      BYTEA  NOT NULL,
  git_id       BYTEA  NOT NULL CHECK (length(git_id) = 20),
  kind         TEXT   NOT NULL,          -- 'commit' or 'tag'
  native_id    BYTEA  NOT NULL,          -- its row in changesets or tags has the present git id
  removal_id   BYTEA  NOT NULL REFERENCES removals (removal_id),
  PRIMARY KEY (pool_id, git_id)
) /*sqlite WITHOUT ROWID, STRICT */;

-- [removal.md, step 5] proof of what is left of an object; columns explained in format.md
CREATE TABLE erased (
  pool_id          BYTEA  NOT NULL REFERENCES pools (pool_id),
  object_id        BYTEA  NOT NULL,      -- changeset_id or tag_id; no foreign key, whoever deletes the object deletes this row
  removal_id       BYTEA  NOT NULL,      -- the last removal that changed this object; no foreign key, tal verify checks it
  record           BYTEA  NOT NULL,      -- the bytes that hash to object_id
  tail_salt        BYTEA,                -- NULL: this part is erased
  changes_salt     BYTEA,                -- NULL: erased; always NULL for a tag
  git_tree_salt    BYTEA,                -- NULL: erased, or the record has no such part
  signed_tail_salt BYTEA,                -- NULL: erased, or the record has no such part
  PRIMARY KEY (pool_id, object_id)
) /*sqlite STRICT */;

-- ======================================================================
-- Servers and git copies: servers.md

-- [servers.md, step 1] one row with SQLite
CREATE TABLE servers (                   -- one row for each running process
  server_id   BYTEA  NOT NULL PRIMARY KEY CHECK (length(server_id) = 16), -- random at each start
  name        TEXT   NOT NULL,           -- belongs to the data directory; the same after a restart
  addr        TEXT   NOT NULL,           -- host:port of the internal gRPC listener; '' without internal_addr, so always with SQLite
  cert_sha256 BYTEA  NOT NULL CHECK (length(cert_sha256) = 32),
  release     BIGINT NOT NULL,           -- number of the release, 1, 2, 3, ...
  disk_free   BIGINT NOT NULL,           -- bytes, for the choice of a home
  started_at  BIGINT NOT NULL,
  lease_until BIGINT NOT NULL            -- by the clock of the database
) /*sqlite STRICT */;
CREATE INDEX servers_by_name ON servers (name);

-- [servers.md, step 1] which server writes; the epoch is checked in every move
CREATE TABLE homes (
  repo_id     BYTEA  NOT NULL PRIMARY KEY REFERENCES repos (repo_id) ON DELETE CASCADE,
  server_id   BYTEA,                     -- NULL: nobody; no foreign key, the server may be gone
  epoch       BIGINT NOT NULL,           -- goes up by 1 with every change of server_id
  read_copies BIGINT NOT NULL            -- how many further servers shall hold a copy; usually 0
) /*sqlite STRICT */;
CREATE INDEX homes_by_server ON homes (server_id);

-- [servers.md, step 6] only with several servers
CREATE TABLE copies (                    -- read copies: git copies outside the home
  repo_id    BYTEA  NOT NULL REFERENCES repos (repo_id) ON DELETE CASCADE,
  server_id  BYTEA  NOT NULL,
  ready      BIGINT NOT NULL,            -- 1: can serve reads; -1: a removal took from it
  created_at BIGINT NOT NULL,
  PRIMARY KEY (repo_id, server_id)
) /*sqlite STRICT */;

-- [servers.md, step 5]
CREATE TABLE snapshots (                 -- sets of immutable files of a git directory
  snapshot_id BYTEA  NOT NULL PRIMARY KEY CHECK (length(snapshot_id) = 16),
  repo_id     BYTEA  NOT NULL,           -- for a base: the repository whose home built it
  pool_id     BYTEA  NOT NULL,
  kind        TEXT   NOT NULL,           -- 'copy', 'base'
  epoch       BIGINT NOT NULL,           -- of the home that wrote it
  event_no    BIGINT NOT NULL,           -- the copy held all events up to this one
  removal_no  BIGINT NOT NULL,           -- repos.removal_no when it was written
  files       TEXT   NOT NULL,           -- JSON, see "The file list"
  bytes       BIGINT NOT NULL,
  created_at  BIGINT NOT NULL
) /*sqlite STRICT */;
CREATE INDEX snapshots_by_repo ON snapshots (repo_id, kind, created_at);
CREATE UNIQUE INDEX snapshots_base ON snapshots (pool_id) WHERE kind = 'base'; -- one for each pool
