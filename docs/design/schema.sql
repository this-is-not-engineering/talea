-- Talea: tables that the storage part owns. Read storage.md for the reasons.
--
-- This text runs unchanged on PostgreSQL 16 and on SQLite 3.54.
-- For SQLite the migration runner makes three textual replacements first:
--   BYTEA -> BLOB,  BIGINT -> INTEGER,  and it opens the /*sqlite ... */ comments.
-- That gives STRICT tables: SQLite then refuses a text where bytes belong.
--
-- Fixed rules for every table, also those of other parts:
--   content ids      32 bytes (SHA-256)     git ids     20 bytes (SHA-1)
--   random row ids   16 bytes (crypto/rand) times       microseconds since 1970, UTC
--   ref names, owner and repository names: TEXT, valid UTF-8, compared byte by byte
--   paths: bytes. Enumerations are TEXT and are checked in Go, not by a CHECK.

CREATE TABLE schema_migrations (
  version    BIGINT NOT NULL PRIMARY KEY,
  applied_at BIGINT NOT NULL
) /*sqlite STRICT */;

-- ---------------------------------------------------------------- repositories

CREATE TABLE pools (
  pool_id    BYTEA  NOT NULL PRIMARY KEY CHECK (length(pool_id) = 16),
  split_from BYTEA,                      -- pool this one was split from; no foreign key, it may be gone
  salt_key   BYTEA  NOT NULL CHECK (length(salt_key) = 32), -- secret; format part. Copied when a pool is split
  created_at BIGINT NOT NULL
) /*sqlite STRICT */;

CREATE TABLE repos (
  repo_id        BYTEA  NOT NULL PRIMARY KEY CHECK (length(repo_id) = 16),
  pool_id        BYTEA  NOT NULL REFERENCES pools (pool_id),
  owner          TEXT   NOT NULL,
  name           TEXT   NOT NULL,
  visibility     TEXT   NOT NULL,        -- values: access part
  default_branch TEXT   NOT NULL,        -- full name, 'refs/heads/main'; the branch may not exist yet
  forked_from    BYTEA,                  -- repo_id; no foreign key, the source may be gone
  mode           TEXT   NOT NULL,        -- 'normal', 'following', 'removing', 'deleted'
  move_no        BIGINT NOT NULL,        -- last number used in ref_moves
  event_no       BIGINT NOT NULL,        -- last number used in events
  event_shown    BIGINT NOT NULL,        -- last event that readers may see; events part
  removal_no     BIGINT NOT NULL DEFAULT 0, -- removals finished; older git copies and snapshots are invalid
  created_at     BIGINT NOT NULL,
  UNIQUE (owner, name),
  UNIQUE (repo_id, pool_id)              -- target of the foreign keys that carry pool_id
) /*sqlite STRICT */;
CREATE INDEX repos_by_pool ON repos (pool_id);

-- ---------------------------------------------------------------- history of a pool

CREATE TABLE changesets (
  pool_id      BYTEA  NOT NULL REFERENCES pools (pool_id),
  changeset_id BYTEA  NOT NULL CHECK (length(changeset_id) = 32),
  tail         BYTEA  NOT NULL,          -- raw git commit bytes from the author line to the end
  git_tree_fix BYTEA,                    -- hashed root git tree id, only if the derived one differs
  -- derived, not hashed:
  git_id       BYTEA  NOT NULL CHECK (length(git_id) = 20),
  tree_id      BYTEA  NOT NULL,          -- native root tree
  generation   BIGINT NOT NULL,          -- 1 + highest generation of the parents; a root has 1
  chain_id     BIGINT NOT NULL,          -- random; a chain is a run of first parents
  depth        BIGINT NOT NULL,          -- 1 + depth of the first parent; a root has 1
  committed_at BIGINT NOT NULL,          -- time of the committer line in tail
  created_at   BIGINT NOT NULL,          -- when this server received it
  PRIMARY KEY (pool_id, changeset_id),
  UNIQUE (pool_id, git_id),
  UNIQUE (pool_id, chain_id, depth)
) /*sqlite STRICT */;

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

CREATE TABLE trees (                     -- derived: one row for each distinct directory
  pool_id    BYTEA  NOT NULL REFERENCES pools (pool_id),
  tree_id    BYTEA  NOT NULL CHECK (length(tree_id) = 32),
  git_id     BYTEA  NOT NULL CHECK (length(git_id) = 20),
  base_id    BYTEA,                      -- NULL: data holds all entries; else only the difference to base_id
  base_depth BIGINT NOT NULL,            -- 0 without a base, else 1 + base_depth of the base; at most 31
  data       BYTEA  NOT NULL,
  PRIMARY KEY (pool_id, tree_id),
  FOREIGN KEY (pool_id, base_id) REFERENCES trees (pool_id, tree_id)
) /*sqlite STRICT */;
CREATE INDEX trees_by_base ON trees (pool_id, base_id) WHERE base_id IS NOT NULL;

CREATE TABLE changeset_trees (           -- derived: the directories that a changeset rewrote
  pool_id      BYTEA NOT NULL,
  changeset_id BYTEA NOT NULL,
  tree_id      BYTEA NOT NULL,
  PRIMARY KEY (pool_id, changeset_id, tree_id),
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE,
  FOREIGN KEY (pool_id, tree_id)      REFERENCES trees (pool_id, tree_id)
) /*sqlite STRICT */;
CREATE INDEX changeset_trees_by_tree ON changeset_trees (pool_id, tree_id);

CREATE TABLE git_trees (                 -- git trees kept as received, because derivation gives another id
  pool_id BYTEA NOT NULL REFERENCES pools (pool_id),
  git_id  BYTEA NOT NULL CHECK (length(git_id) = 20),
  data    BYTEA NOT NULL,
  PRIMARY KEY (pool_id, git_id)
) /*sqlite STRICT */;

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

-- The map between git ids and native ids. The columns above hold it; this is the one place to look it up.
CREATE VIEW git_ids AS
  SELECT pool_id, git_id, 'commit' AS kind, changeset_id AS native_id FROM changesets
  UNION ALL
  SELECT pool_id, git_id, 'blob' AS kind, content_id AS native_id FROM contents
  UNION ALL
  SELECT pool_id, git_id, 'tag' AS kind, tag_id AS native_id FROM tags;

CREATE TABLE origins (                   -- who brought a changeset, verified; imports write none
  pool_id      BYTEA  NOT NULL,
  changeset_id BYTEA  NOT NULL,
  repo_id      BYTEA  NOT NULL,          -- no foreign key: the row outlives the repository
  principal_id BYTEA  NOT NULL,
  token_id     BYTEA,
  acting_for   TEXT,                     -- claim of the caller: person, workflow or model
  via          TEXT   NOT NULL,          -- 'mcp', 'http', 'git', 'land'
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (pool_id, changeset_id, repo_id),
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id) ON DELETE CASCADE
) /*sqlite STRICT */;

-- ---------------------------------------------------------------- what a repository shows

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
  via          TEXT   NOT NULL,          -- 'land', 'git', 'ref_set', 'import', 'follow', 'fork'
  request_key  TEXT,                     -- of the caller; the same key returns this result
  created_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, move_no)
) /*sqlite STRICT */;
CREATE INDEX ref_moves_by_ref ON ref_moves (repo_id, ref, move_no);
CREATE UNIQUE INDEX ref_moves_by_key ON ref_moves (repo_id, principal_id, request_key, ref)
  WHERE request_key IS NOT NULL;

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

CREATE TABLE reached (                   -- derived: what the refs of a repository reach
  repo_id  BYTEA  NOT NULL REFERENCES repos (repo_id),
  chain_id BIGINT NOT NULL,
  depth    BIGINT NOT NULL,              -- this depth and all below it on the chain are reached
  PRIMARY KEY (repo_id, chain_id)
) /*sqlite STRICT */;

CREATE TABLE drafts (
  repo_id      BYTEA  NOT NULL,
  changeset_id BYTEA  NOT NULL,
  pool_id      BYTEA  NOT NULL,
  principal_id BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  expires_at   BIGINT NOT NULL,
  PRIMARY KEY (repo_id, changeset_id),
  FOREIGN KEY (repo_id, pool_id)      REFERENCES repos (repo_id, pool_id) ON UPDATE CASCADE,
  FOREIGN KEY (pool_id, changeset_id) REFERENCES changesets (pool_id, changeset_id)
) /*sqlite STRICT */;
CREATE INDEX drafts_by_changeset ON drafts (pool_id, changeset_id);
CREATE INDEX drafts_by_expiry    ON drafts (expires_at);
CREATE INDEX drafts_by_time      ON drafts (repo_id, created_at, changeset_id);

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

-- ---------------------------------------------------------------- work in the background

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
