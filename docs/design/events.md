# Events, another forge beside this server, branches and tags, and metrics

This part tells programs what happened in a repository, in an order they can trust. It also covers the time when a repository lives on this server and on another forge, the calls that move branches and tags and manage repositories, and what the server measures. The main decision: an event gets its number in the transaction that causes it, and is shown only when the git copy holds the move.

Nothing here is built. `[P]` marks a probe, listed at the end.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| The event row and its number are written in the transaction of the change. A second number on the repository, `event_shown`, says how far readers may read. | No change can exist without its event, so no crash can lose one. | Number after the update of the git copy (`git-compat.md`, step 4). A crash there leaves a move without an event, and a repair must find it. |
| One counter for each repository. | One counter for the server makes every land wait on one row. A PostgreSQL sequence has gaps and shows numbers out of order. | Both. |
| One function, `syncCopy`, brings the git copy up to date, after a move and after a crash. | Two moves that each update the copy can show an event too early `[P]`. | One update for each move, in parallel. |
| Waiting callers wake through a channel in the process. Between servers, each server asks PostgreSQL once every 500 ms for all repositories that somebody waits for. | One mechanism on both databases. It keeps no connection open and loses nothing after a network fault. | `LISTEN/NOTIFY`. It wakes in about 0.1 ms and not 250 ms, but it needs a connection of its own and still a poll as a safety net. In a probe it cut commits from 2,828 to 1,631 a second `[P]`. |
| No event for a draft. | A draft is made without a lock on the repository row. An event would put every agent in one queue. | An event `draft`. |
| The server sends no webhooks. | A program of about 100 lines does it, below. A sender needs its own queue, retries and protection against internal addresses. | A webhook table and sender. |
| One writer for each repository. One row in `follows` has one direction, `in` or `out`. | Two writers give two histories. The primary key makes the wrong state impossible. | Sync in both directions. |
| The mirror to the other forge never overwrites a value that this server did not write. | Somebody may still push there. `git push --force-with-lease` with an explicit value refuses it `[P]`. | `git push --mirror`. |
| Metrics are written by about 100 lines of our own. | The text format is small `[P]`. | The Prometheus client library. |

## Data

This part needs one more column in `repos` (owner: storage): `event_shown BIGINT NOT NULL`, 0 for a new repository. `repos.event_no` exists there already.

```sql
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

CREATE TABLE follows (
  repo_id      BYTEA  NOT NULL PRIMARY KEY REFERENCES repos (repo_id),
  direction    TEXT   NOT NULL,          -- 'in': the forge writes. 'out': this server writes
  url          TEXT   NOT NULL,          -- https only, no user or password inside
  credential   BYTEA,                    -- encrypted {"user","password"}; NULL: none
  hook_hash    BYTEA  UNIQUE,            -- SHA-256 of the hook token; direction 'in' only
  principal_id BYTEA  NOT NULL,          -- who set it up; the author of the moves it makes
  state        TEXT   NOT NULL,          -- 'running', 'failing', 'stopped'
  problem      TEXT,                     -- JSON, NULL when running
  failures     BIGINT NOT NULL,          -- in a row
  pushed_move  BIGINT NOT NULL,          -- direction 'out': the forge has every move up to this one
  last_try_at  BIGINT NOT NULL,
  last_ok_at   BIGINT,                   -- NULL: the first run is not done
  created_at   BIGINT NOT NULL
) /*sqlite STRICT */;
```

## Events

### Kinds and JSON

Every event has the same outer form. Ids are lower-case hex. Times are microseconds since 1970, UTC. `repo` and `by.name` are looked up when the event is read, so they show the present names. `by` is `null` when the server acted by itself.

```json
{"repo_id": "9f3c…32 hex", "repo": "acme/app", "event_no": 412, "kind": "ref",
 "at": 1798340412345678, "by": {"id": "52aa…", "name": "agent-7"}, "data": { }}
```

| Kind | Written when | `data` |
|---|---|---|
| `ref` | One for each row of `ref_moves`: a branch or tag was created, moved or deleted | `{"ref":"refs/heads/main","move_no":57,"old":{"changeset_id":"…","git_id":"…"},"new":{"changeset_id":"…","git_id":"…"},"forced":false,"via":"land","source_id":"…"}` |
| `check` | A check became `requested`, `pass` or `fail` | `{"changeset_id":"…","git_id":"…","name":"test","state":"requested","ref":"refs/heads/main"}` |
| `repo` | See the next table | `{"change":"renamed", …}` |
| `rule` | A ref rule, path rule or grant changed | `{"what":"ref_rule","change":"created","id":"…"}`; `change` is `created`, `changed` or `deleted` |
| `removal` | A secret removal starts or ends | `{"removal_id":"…","state":"done","git_ids_changed":true}`; `state` is `started` or `done` |

| `repo` change | More fields |
|---|---|
| `created` | `visibility`, `default_branch`, `forked` (true or false) |
| `renamed` | `from`, `to`: `owner/name` |
| `visibility` | `from`, `to` |
| `default_branch` | `from`, `to` |
| `mode` | `from`, `to`: `normal`, `following`, `removing` |
| `deleted` | `purge_at` |
| `restored` | none |

- `old` is `null` for a new ref, `new` is `null` for a deleted one. `git_id` is the id that `git ls-remote` shows. For an annotated tag it is the id of the tag object, `tag_id` is present too, and `changeset_id` is the changeset at its end.
- `via` has the values of `ref_moves.via`. `source_id` is present for `land`: the changeset that the caller named.
- `ref` in a `check` event is present when a refused land or push asked for the check.
- A push of three branches gives three events with consecutive numbers. A fork gives `created`, then one `ref` for each branch and tag.
- A `rule` event says that a rule changed, not its content. `rule_list` gives the content.
- A fork gives no event in its source, because the source's readers may not see the fork.
- Refs that the server keeps for itself (`refs/tal/*`) give no event.
- `data` has no file path, message or author. A consumer asks `history` for those, under its own rights.
- A client ignores kinds and fields that it does not know. New ones may be added in `/v1`.

### Writing an event

`appendEvent(tx, repo, kind, moveNo, principal, data)` is called by `moveRefs`, by the check calls, and by the repository, rule and removal operations. The caller already holds the lock on the repository row.

```sql
UPDATE repos SET event_no = event_no + 1,
  event_shown = CASE WHEN CAST(:move_no AS BIGINT) IS NULL AND event_shown = event_no
                     THEN event_no + 1 ELSE event_shown END
WHERE repo_id = :repo RETURNING event_no;
INSERT INTO events (…) VALUES (…);
```

An event that is not a move is shown at once, unless an earlier move is still hidden. Then it waits behind it, so the order holds. A transaction that is rolled back gives its number back.

### Showing an event

After its transaction commits, the caller of `moveRefs` calls `syncCopy(repo, my_event_no)`. It replaces steps 3 and 4 of `git-compat.md`.

1. Take the mutex of this repository in the home server's process.
2. Read `event_no` as `last`, and `event_shown`. If `event_shown >= my_event_no`, another caller has done the work: return.
3. Read the moves of the hidden events up to `last`. For each ref keep the old value of its first move and the new value of its last move.
4. Run `git update-ref --stdin` with these old values for the deletions, then a second time for the rest. One transaction with both fails when `feat` goes and `feat/x` comes `[P]`. If git reports another old value, repair as after a crash.
5. In one transaction: lock the repository row, check the epoch, then run

```sql
UPDATE repos SET event_shown = COALESCE(
  (SELECT MIN(event_no) - 1 FROM events
   WHERE repo_id = :repo AND event_no > :last AND move_no IS NOT NULL), event_no)
WHERE repo_id = :repo AND event_shown < :last;
```

6. Wake the waiting callers of this repository. Release the mutex.

The lock in step 5 must be a statement of its own, `SELECT … FOR UPDATE` on PostgreSQL. Without it the update can wait for a new move, see the new `event_no` but not the new event row, and show an event whose move is not in the git copy. The probe produced exactly that: `event_shown` was 2 and had to be 1 `[P]`. On SQLite, `BEGIN IMMEDIATE` is enough.

Moves that arrive while one caller runs git are taken together by the next one. So a busy repository starts fewer git processes than it makes moves.

**After a crash** `event_shown` is smaller than `event_no`. The number exists, and only the mark is behind. At start, when it becomes home of a repository, and once a minute, a server looks for its repositories with `event_shown < event_no`. It takes the mutex, reads `last`, and only then reads `refs`. It compares all refs of the copy with them, sets those that differ, and runs steps 5 and 6. This covers a crash before, during and after git's update. A branch row without a number cannot exist.

For a copy that is being served, `event_shown = event_no` is also the cheap test for "the git copy is current". A fetch or push can use it and need not compare all refs.

A copy that is absent or being rebuilt hides the events of its repository until it is served again. Lands go on. The metric `tal_event_oldest_held_seconds` shows it.

### Reading events

`events` takes one repository, or up to 100.

```json
{"repo": "acme/app", "after": 411, "limit": 100, "wait_s": 25}
{"repos": [{"repo": "acme/app", "after": 411}, {"repo": "9f3c…", "after": 0}], "limit": 100, "wait_s": 25}
```

```json
{"events": [ … ],
 "repos": [{"repo": "acme/app", "after": 412},
           {"repo": "9f3c…", "after": 0, "error": {"code": "not_found", "retry": false}}],
 "more": false}
```

`limit` is 100 by default and at most 1,000. `wait_s` is 0 by default and at most 25, as for `check_list`. nginx cuts a silent upstream after 60 seconds by default, so 25 is safe. `repos[].after` is the position for the next call. Everywhere in the API, `repo` is `owner/name` or the id; a consumer should keep the id, because names change.

1. Check the input. Exactly one of `repo` and `repos` is given.
2. Register one wake channel for all named repositories. This comes before the first read, so no event is missed between read and wait.
3. For each repository: check the right `read`; otherwise its error is `not_found`.
4. Read `event_shown`. If it equals `after`, there is nothing new.
5. Else read rows with `after < event_no <= event_shown`, in order, at most `max(1, limit / number of repositories)`. Stop before the first missing number. The equal share keeps one busy repository from hiding the others.
6. If that gives no row, the position is lost: error `invalid` with `details.reason = "position_lost"`.
7. If there is an event, an error, or no time left, answer. A call with one repository fails with its error; a call with several carries it in `repos[]`. The consumer must drop or resync such a repository, because every later call with it returns at once.
8. Else wait for the channel, the end of the time, or the end of the connection. Then go to step 3. Rights are checked again, so a token that is revoked during a wait sees nothing more.

A waiting call holds one connection and one goroutine, never a database connection. A server that stops answers all waiting calls at once with an empty list.

**Wake-up.** `hub` is a map from repository to the set of waiting channels. The poll runs while somebody waits: `SELECT repo_id, event_no, event_shown FROM repos WHERE repo_id = ANY($1)` every 500 ms, and it wakes a repository whose numbers changed. For 10,000 waiting repositories it took 14 ms `[P]`. On SQLite there is one process, so the poll does not run. `check_list` waits on the same hub.

### Guarantee and resync

- **At least once, in order, without a gap, for each repository.** There is no order between repositories.
- Every row up to `event_shown` is fixed and readable, except those deleted by age.
- When a consumer sees a `ref` event, a clone finds that commit by id, unless a later move or a removal took it away. The branch may already be further.
- The answer of `land`, `ref_set` or a push comes after its event is shown, except when it carries `copy_behind: true`.

Events older than 90 days are deleted once a day by the job `events_expire`: for each repository, find the highest `event_no` older than that and not above `event_shown`, and delete all rows up to it. It deletes by number and not by time, so a clock that went back cannot make a hole. `ref_moves` stays, as the permanent record.

A consumer that starts, or gets `position_lost`, does a **resync**:

1. Call `ref_list`. The first page carries `event_no`, read before the refs.
2. Replace the stored refs with the list, all pages.
3. Continue with `events` from the `event_no` of the **first** page.

The list can be newer than that position. The consumer then sees some events again. So it sets a ref to `new` and does not require that `old` fits.

**After a restore from backup**, numbers that consumers have seen would be given again to other events. So the restore, and a failover that may have lost commits, must raise both numbers by 1,000,000 before the server starts. The gap makes every old position `position_lost`, and all consumers resync. This is the only gap that can exist.

### How a product or a CI uses it

- **Forge product.** One process with the ids of its repositories calls `events` with up to 100 of them. It handles an event and stores the position in the same transaction of its own database. For new repositories it adds the id when it calls `repo_create`; others it finds by calling `repo_list` every few minutes.
- **CI after a move.** On a `ref` event of `refs/heads/main` it fetches `new.git_id` and reports with `check_set`.
- **CI before a land.** On a `check` event with `requested` it starts the workflow with `changeset_id` as input. `tal runner` needs no events, because it claims.
- **A webhook sender.** This whole program was run against a receiver that failed one request in seven, and was killed every two seconds. All 40 events arrived in order `[P]`. Headers and signature follow the Standard Webhooks text.

```go
// webhook: sends the events of one repository to one URL. An outside program.
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

var (
	server, token = os.Getenv("TAL_URL"), os.Getenv("TAL_TOKEN")
	repo, target  = os.Getenv("REPO"), os.Getenv("TARGET") // REPO: the id
	posFile       = os.Getenv("POSITION_FILE")             // first content: event_no of ref_list
	client        = &http.Client{Timeout: 40 * time.Second}
)

type page struct {
	Events []json.RawMessage `json:"events"`
}

func main() {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(os.Getenv("SECRET"), "whsec_"))
	if err != nil || len(key) < 24 {
		log.Fatal("SECRET must be whsec_ and base64 of at least 24 bytes")
	}
	b, err := os.ReadFile(posFile)
	if err != nil {
		log.Fatal(err)
	}
	after, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		log.Fatal(err)
	}
	for {
		in, _ := json.Marshal(map[string]any{"repo": repo, "after": after, "limit": 100, "wait_s": 25})
		req, err := http.NewRequest("POST", server+"/v1/events", bytes.NewReader(in))
		if err != nil {
			log.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		var p page
		if err := do(req, &p); err != nil {
			log.Print("events: ", err) // 400 with position_lost needs a resync
			time.Sleep(5 * time.Second)
			continue
		}
		for _, ev := range p.Events {
			var head struct {
				No int64 `json:"event_no"`
			}
			if err := json.Unmarshal(ev, &head); err != nil {
				log.Fatal(err)
			}
			for wait := time.Second; ; wait = min(2*wait, time.Hour) {
				err := send(key, head.No, ev)
				if err == nil {
					break
				}
				log.Print("send: ", err)
				time.Sleep(wait) // the next event waits, so the order holds
			}
			after = head.No
			if err := os.WriteFile(posFile+".new", []byte(strconv.FormatInt(after, 10)), 0o600); err != nil {
				log.Fatal(err)
			}
			if err := os.Rename(posFile+".new", posFile); err != nil {
				log.Fatal(err)
			}
		}
	}
}

func send(key []byte, no int64, body []byte) error {
	id, ts := fmt.Sprintf("%s-%d", repo, no), strconv.FormatInt(time.Now().Unix(), 10)
	m := hmac.New(sha256.New, key)
	fmt.Fprintf(m, "%s.%s.%s", id, ts, body)
	req, err := http.NewRequest("POST", target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id) // the same for a second delivery
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(m.Sum(nil)))
	return do(req, nil)
}

func do(req *http.Request, out any) error {
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("%s", res.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}
```

A product that lets its users type the target address must block internal addresses first.

## Living beside another forge

```
          follow_start(in)             follow_switch(out)
 no row ───────────────► phase A: in ───────────────────► phase B: out
    ▲                    mode following ◄───────────────  mode normal
    │                         │         follow_switch(in)      │
    └───────── follow_stop ───┴──────────── follow_stop ───────┘
```

| | Phase A, `in` | Phase B, `out` |
|---|---|---|
| Who writes | The forge | This server |
| `repos.mode` | `following` | `normal` |
| `land`, push, `ref_set` here | Refused: `denied`, `details.reason = "following"` | Work as always |
| Reads, `changeset_create`, checks on drafts | Work | Work |
| A write on the forge | Arrives here within about a minute | Is never overwritten; the row becomes `failing` and names it |

| `state` | Meaning | How it ends |
|---|---|---|
| `running` | The last run worked, or the first has not ended | |
| `failing` | The last run had a problem. It is tried again after 1, 2, 4 … 60 minutes | By itself after a good run, or by a person when `problem.reason` is `diverged` or `refused` |
| `stopped` | A person must look. No run happens | `follow_run`. If the mode went back to `normal` meanwhile, it sets `following` again and clears `last_ok_at`, so the first-run check (step 7) applies again |

**How agents land in phase A: they do not.** The server cannot land for them, because the forge would then have a second writer. An agent can create drafts and have them tested. A product can turn a draft into a pull request: it reads the draft with `changeset_get` and `diff`, makes the branch on the forge with the forge's own API, and the merged result comes back through the follow. The commit from the forge is another changeset than the draft, so the draft expires.

### Phase A: one run

A run is a job of kind `follow`, one for each repository. It uses the fetch, the checks and the conversion of the import part, with a staging repository that borrows from the git copy.

1. Read the row. End if the direction is not `in`, the state is `stopped`, or `repos.mode` is not `following`.
2. `git ls-remote --symref <url>`. It gives all refs and the default branch. If refs and default branch equal ours, go to step 9.
3. If the source has **no** branch and no tag while we have some, set `stopped` with reason `source_empty`. A forge project that was deleted and made again must not empty ours.
4. `git fetch --prune --no-auto-gc --no-write-fetch-head <url> '+refs/heads/*:refs/heads/*' '+refs/tags/*:refs/tags/*'` into the staging repository, with the import's strict checks. The refs in staging, not those of step 2, are now what we follow.
5. Convert the new commits and tags to rows. Write their git objects into the copy.
6. Compare the staging refs with `refs`. Each difference is a move: create, move or delete. `forced` is 1 if the old changeset is not an ancestor of the new one.
7. If this is the first run and the repository is not empty, every branch here must be an ancestor of the branch with the same name there, and every tag must be equal. If not, nothing moves: set `mode` back to `normal`, set `stopped`, and list the refs. A follow therefore never drops a commit that exists only here.
8. `moveRefs` with `via = 'follow'`, deletions first, at most 1,000 refs in one transaction. It checks the row lock, the epoch, that the mode is still `following`, that the principal of the row still has `import`, and the old values. It skips path rules, required checks and the rules for protected branches and tags, because the forge has already decided. In the last of these transactions also set the default branch. A default branch that is not in the source is kept.
9. `syncCopy`. Set `state = 'running'`, `last_ok_at`, `failures = 0`.

Force pushes, deleted branches, moved tags and a renamed default branch are followed like this. A probe with real git ended after each of them with the same refs and ids on both sides `[P]`. The commits that were pushed away stay readable to nobody, but `ref_moves` keeps their ids, and the rows stay until the storage part collects them.

**When it runs.** The job ends with this statement, so a hook that arrives during a run is not lost:

```sql
UPDATE jobs SET lease_until = 0, attempts = 0,
  run_after = CASE WHEN run_after >= :started THEN run_after ELSE :next END
WHERE job_key = :key;
```

`:next` is 60 seconds later, or the longer pause after a failure. The run with nothing new costs one `git ls-remote`.

**The incoming hook.** `follow_start` returns a URL, `https://<server>/hooks/follow/<token>`, with 32 random bytes as the token. The person enters it on the forge as a webhook for pushes. The handler reads no body and trusts nothing: it finds the row by the hash of the token and sets `run_after = max(now, last_try_at + 10 s)`. It answers 202 in every case, also for an unknown token. So one handler fits every forge, and a stolen URL can only cause a fetch every ten seconds. GitHub advises against secrets in the URL; here the token gives no more power than that.

### The switch

To this server, `follow_switch(repo, "out", credential)`. The credential must be able to write on the forge.

1. A person stops writes on the forge: protect all branches for everyone except the mirror's account.
2. Run steps 2 to 9 of phase A once more. On any problem, stop here; the repository is still in phase A.
3. `git push --dry-run` with the new credential. It asks the forge's write service and changes nothing `[P]`.
4. `git ls-remote` again, and compare with `refs`. If they differ, answer `behind`: somebody still writes.
5. In one transaction: lock the row, check that the mode is `following` and `repos.move_no` is the one of step 4, set `mode = 'normal'`, `direction = 'out'`, `pushed_move = repos.move_no`, clear `hook_hash`, store the credential, and write the event `mode`.

Between steps 4 and 5 somebody can still push to the forge. That push is not lost: the first mirror push to that branch is refused, and it is reported.

Back to the forge, `follow_switch(repo, "in", credential)`, uses the same row:

1. Set `mode = 'following'` while the direction is still `out`. No move can start here now.
2. Run one mirror push. Compare `git ls-remote` with `refs`.
3. If equal, set the direction to `in`, with a new hook token. If not, set the mode back to `normal` and answer `conflict` with the refs.

A server that finds `following` together with `out` at start had a crash between these steps. It sets the mode back to `normal`.

**Ids do not change** at any point. The same commit has the same git id on both sides, and its native id depends only on its content. A land in phase B makes the final commit here first, and the forge gets that commit.

### Phase B: one run

A run is a job of kind `mirror`. `syncCopy` sets its `run_after` to now; it also runs once an hour.

1. `M` = the highest `move_no` of an event that is shown. Read the rows of `ref_moves` after `pushed_move` up to `M`. If there are none, end.
2. For each ref: `expect` = git id of the old value of its first move, empty if it was created. `want` = git id of the new value of its last move, or delete.
3. Push from the git copy, at most 500 refs in one call:

```
git push --porcelain --force-with-lease=refs/heads/main:<expect> … <url> <want>:refs/heads/main …
```

4. Read one result line for each ref. The flags space, `+`, `-`, `*` and `=` are good. `=` means that the forge has the value already, so a run whose answer was lost can be repeated `[P]`.
5. For `!` with `stale info`, ask `git ls-remote` for this ref. If the value equals `want`, or both are absent, it is good. If it is a value that this server gave the ref after `pushed_move`, push once more with that value as `expect`. Else record `{"ref","expected","found"}` under `diverged`.
6. For any other `!`, record the forge's reason under `refused`: a protected branch, a file that is too large, a missing right.
7. If all are good, set `pushed_move = M` and `state = 'running'`. Else set `failing`. The other refs are up to date all the same, and lands here go on.

A person ends `diverged` in one of two ways. To keep the foreign commit, fetch it from the forge and push it here. Then, or to drop it, call `follow_run` with `overwrite: [{"ref","found"}]`: the server pushes with exactly that value as the lease.

After the removal of a secret all later git ids change, so every ref diverges. The removal sets the row to `stopped` with reason `removal`. `follow_run` with `overwrite` for all refs replaces them. The old commits can stay visible on the forge until the forge deletes them; that is a request to its operator.

The mirror deletes only refs that this server had. Other refs on the forge, such as `refs/pull/*`, are left alone. The default branch cannot be set by a push.

`follow_start(repo, "out", url, credential)` also works for a repository born here. Then `pushed_move` is 0, and each ref must be absent or equal on the forge.

### Credentials

- Encrypted with AES-256-GCM and a new random nonce, with `repo_id` and `url` as additional data. A row copied to another repository or URL cannot be opened. No call ever returns it.
- The key is a file, `credential_key`: 32 random bytes, mode 0600, made at the first start. All servers use the same one. Like the signing key it is not in the backup, and the backup says so. Without it, every follow becomes `stopped` with reason `credential`, and a person enters the credential again.
- Given to git in its environment: `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_0=http.<url>.extraHeader`, `GIT_CONFIG_VALUE_0=Authorization: Basic …`. It is not in the arguments, so it is in no process list `[P]`. The server's own account can read it.
- Also set: `http.followRedirects=false`, `GIT_TERMINAL_PROMPT=0`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`. The rest of the environment is empty. Network access goes through the import part's proxy, for the push as well.

## Branch, tag and repository operations

Each is a `/v1` call and a `tal` subcommand. The rights are defined in `access.md`.

| Operation | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `events` | above | above | `read` | `not_found`, `invalid` | 2 | no: an agent waits with `check_list` |
| `ref_list` | `repo`, `prefix?`, `limit?`, `cursor?` | `refs[]`, `event_no`, `default_branch`, `mode`, `cursor` | `read` | `not_found` | 2 | yes |
| `ref_set` | below | `ref`, `old`, `new`, `forced`, `event_no` | `land` on the ref | `conflict`, `denied`, `checks_missing`, `invalid`, `not_found`, `unavailable` | 4 | yes |
| `repo_create` | `repo`, `visibility?` = `private`, `default_branch?` = `refs/heads/main` | the repository | `repo_create` on the owner | `conflict`, `invalid`, `denied` | 1 | no |
| `repo_get` | `repo` | the repository | `read` | `not_found` | 1 | no |
| `repo_list` | `owner?`, `deleted?`, `limit?`, `cursor?` | those the token may read; with `deleted`, those it administers | none | | 1 | no |
| `repo_rename` | `repo`, `to` | the repository | `repo_admin`, and `repo_create` on the new owner | `conflict`, `invalid` | 5 | no |
| `repo_set` | `repo`, `visibility?`, `default_branch?`, `confirm_forks?` | the repository | `repo_admin` | `conflict`, `invalid` | 5 | no |
| `repo_delete` | `repo` | `purge_at` | `repo_admin` | | 5 | no |
| `repo_restore` | `repo` | the repository | `repo_admin` | `not_found` | 5 | no |
| `repo_fork` | `repo`, `to` | the new repository | `read`, and `repo_create` on the new owner | `conflict`, `not_found` | 5 | no |
| `follow_start` | `repo`, `direction`, `url`, `credential?` | the row, `hook_url` | `import` and `repo_admin` | `conflict`, `invalid`, `denied` | 3, `out` 4 | no |
| `follow_get` | `repo` | the row without secrets | `repo_admin` | `not_found` | 3 | no |
| `follow_run` | `repo`, `overwrite?` | the row | `repo_admin` | `conflict` | 3 | no |
| `follow_switch` | `repo`, `direction`, `credential?` | the row | `import` and `repo_admin` | `behind`, `conflict`, `unavailable` | 4 | no |
| `follow_stop` | `repo` | | `repo_admin` | | 3 | no |

`tal import --follow <url>` calls `repo_create` if needed and then `follow_start`. `repo_get` returns `repo_id`, `repo`, `visibility`, `default_branch`, `mode`, `created_at`, `event_no` (the shown one), `purge_at` if deleted, `forked_from` only if the caller can read the source, and `follow` with direction, state and `last_ok_at`.

### `ref_set`

```json
{"repo": "acme/app", "ref": "refs/tags/v1.0", "expect": null, "to": "main",
 "tag": {"message": "Release 1.0"}, "request_key": "rel-1.0"}
```

| Want | `expect` | `to` | Also |
|---|---|---|---|
| Create | `null` | revision | |
| Move forward | the present id | revision | |
| Move elsewhere | the present id | revision | `force: true` |
| Delete | the present id | `null` | |

`expect` and `to` must both be present. An id is a changeset id, a tag id or a git id. `ref` is a full name; a name without `refs/` means `refs/heads/`. `to` accepts what `rev` accepts elsewhere, and is resolved once, before the transaction. The caller must be able to read it in this repository.

`request_key` works as for `land`: the same key returns the first successful result (`ref_moves.request_key`).

Rules, in `moveRefs`, so a push meets them too. Place: with the rights check, before path rules.

1. **Name.** It starts with `refs/heads/` or `refs/tags/`. It passes git's rules for ref names, is valid UTF-8, has parts of at most 250 bytes (git writes `<part>.lock`, and 251 failed `[P]`), and is at most 1,000 bytes long. A branch or tag named `HEAD`, or with exactly 40 or 64 hex digits, is refused, because it looks like something else. An import keeps such names if git accepts them.
2. **No name inside a name.** `a` and `a/b` cannot both exist, because the git copy cannot hold them. On create, after the deletions of the same call: no ref equals a parent part of the name, and none starts with the name and `/`. Else `conflict`.
3. **Branches.** Without `force`, a move to a changeset that does not contain the old one is `conflict`. A protected branch takes no `force` and no deletion, and keeps the first-parent rule. The default branch cannot be deleted.
4. **Tags are created and never moved.** Deleting one needs `repo_admin`, because delete and create is a move, and is refused if a rule matches the tag (`access.md`).
5. Path rules and required checks as for every move.

If `to` is the present value and `expect` fits, nothing is written and the call succeeds. If the ref already has the wanted value and the caller expected something else, the answer is `conflict` with `details.current`. The caller decides.

**Annotated tag.** With `tag`, the server writes a tag object: the lines `object`, `type commit`, `tag <the name after refs/tags/>`, `tagger <name> <email> <seconds> +0000`, an empty line, the message and a line end. Name and email come from the principal; a principal without an email is `invalid`. The message has at most 64 KiB, valid UTF-8, no NUL. In a probe the same bytes gave the same id as `git tag -a` `[P]`. The server does not sign. A signed tag is made in a clone and pushed.

`ref_list` returns for each ref: `ref`, `changeset_id`, `git_id`, `tag_id?`, `moved_at`, `by`, sorted by name.

### Repositories

- **Names.** `owner` and `name` are 1 to 100 characters of `a-z 0-9 . _ -`, start with a letter or digit, and do not contain `..` or end with `.git` or `.lock`. Input is turned to lower case first, so two names never differ only in case. The owner is an account that exists. The owners `v1`, `v1beta`, `mcp` and `hooks` are reserved, because they are paths of the server.
- **Create** also adds the rule that protects the default branch (`access.md`). A change of the default branch adds the same rule for the new one.
- **Rename** changes one row and writes an event. The old name works no more, for git remotes also. The answer and `tal` say so.
- **Delete** sets `mode = 'deleted'`, writes the event, stops the follow, and adds the job `purge_repo` for 30 days later. From then on every call answers `not_found`, except `repo_get`, `repo_list` with `deleted`, `repo_restore` (with `repo_admin`), and `events` (with `read`), so that consumers see the last event. The name stays taken; to use it at once, rename first and then delete. A repository in mode `removing` cannot be deleted: `unavailable`.
- **Restore** sets the mode back to `normal`, deletes the job and writes an event. A follow does not start again by itself: its row becomes `stopped`.
- **Purge** locks the row, checks that the mode is still `deleted`, and deletes all rows that carry the repository, the git copy, and last the row in `repos`. The pool's contents go with the storage part's collector.
- **Fork** follows `repositories.md`: rows for the repository, its refs and their moves in one transaction, then the base and the git copy as a job. The fork has the visibility of its source. Its `ref` events stay hidden until its git copy is ready, so a CI cannot clone too early. A repository that is not `normal` or `following` cannot be forked.
- **Visibility.** If the repository shares its pool, the first call answers `conflict` with `details.forks`. The second call repeats these ids in `confirm_forks`; a list that no longer fits is `conflict` again. To make it private, the row changes at once and the split of the pool follows as a job. To make it public, the split comes first and the row changes at its end. A fork cannot be made more visible than its source while they share a pool.

## Metrics

`tal serve` answers `GET /metrics` on a separate address, `--metrics-addr`, by default `127.0.0.1:9464`. It is never on the public address, and it has no login. The answer is Prometheus text, `text/plain; version=0.0.4`. No label holds a repository, principal, ref or path: the number of series must stay small, and `/metrics` must not name private things. Those are in the request log.

| Metric | Labels | Why |
|---|---|---|
| `tal_requests_total` | `op`, `via`, `code` | Load and errors. `via`: `http`, `mcp`, `git_https`, `git_ssh`. `code`: `ok` or an error code |
| `tal_request_seconds` (histogram) | `op`, `via` | Speed. The time spent waiting for events or checks is left out |
| `tal_request_bytes_total` | `via`, `direction` | Traffic through git against the tool API |
| `tal_auth_failures_total` | `via` | Attack or a broken client |
| `tal_moves_total` | `via`, `result` | Land and push. `result`: `ok`, `same_file`, `lost_race`, `rule`, `checks_missing`, `copy_behind` |
| `tal_move_seconds` (histogram) | `phase` | Cost inside a land. `phase`: `objects`, `commit`, `copy`, `show`. Step 2 asks for the first |
| `tal_changesets_total` | `event` | `created`, `landed`, `expired`: how many drafts are waste |
| `tal_event_oldest_held_seconds` | | Age of the oldest move that the git copy lacks. Alarm above 60 |
| `tal_event_held_repos` | | One stuck repository, or all |
| `tal_waiting_calls` | `op` | Open long waits |
| `tal_git_processes` | `service` | Git programs running now |
| `tal_git_cpu_seconds_total` | `service` | Processor time of finished git programs, from `ProcessState` |
| `tal_git_refused_total` | `reason` | `behind`, `removal`, `unreachable_id`, `limit` |
| `tal_scanned_rows` (histogram) | `op` | Rows read by one `history`, `file_read` or reach test |
| `tal_db_wait_seconds` (histogram) | | Wait for a connection, or for SQLite's write lock |
| `tal_store_bytes` | `kind` | `contents`, `database`, `git_copies`. Measured once an hour |
| `tal_disk_free_bytes` | | Alarm below 10 % |
| `tal_follows` | `direction`, `state` | Follows that need a person |
| `tal_follow_oldest_seconds` | `direction` | Longest time since a good run. Alarm above 900 |
| `tal_job_late_seconds` | `kind` | Oldest job that is due |
| `tal_job_failures_total` | `kind` | |
| `tal_process_cpu_seconds_total`, `tal_heap_bytes`, `tal_goroutines` | | The server itself |
| `tal_build_info` | `version`, `git_version` | Always 1 |

Histogram limits for seconds: 0.001, 0.005, 0.02, 0.1, 0.5, 2, 10, 60. For rows: 10, 100, 1,000, 10,000, 100,000.

**What starts each item of step 6.** These limits are proposals without a measurement behind them. Each must hold for one week.

| Item | Signal |
|---|---|
| Content merge | `same_file` above 5 % of all lands |
| Index for history and blame | 95th percentile of `tal_request_seconds` for `history` above 1 s while the 95th percentile of `tal_scanned_rows` is above 10,000 |
| Checkout client | More than half of the bytes sent are `git_https` and `git_ssh`, and full clones by CI are the cause (request log) |
| Several servers and object storage | Processor above 70 % at the busiest hour, or free disk below 20 %, or the group cannot accept one server without failover |
| PostgreSQL in place of SQLite | 99th percentile of `tal_db_wait_seconds` above 0.1 s |
| Packs made from the native store | Git programs use more than half of the processor after repack and bitmaps are in place, or `git_copies` is more than half of `tal_store_bytes` |

### Request log

One JSON line for each request, through `log/slog`, to standard error:

```json
{"time":"…","level":"INFO","msg":"request","id":"01K…","op":"land","via":"mcp","principal":"52aa…",
 "token":"77c1…","addr":"203.0.113.9","repo":"9f3c…","rev":"c41d…","status":200,"code":"ok",
 "dur_us":18250,"wait_us":0,"bytes_in":412,"bytes_out":380}
```

`id` is also the answer header `X-Request-Id`. `token` is the row id, never the token. `rev` is the changeset id that the server read, not the text that the client sent. For a git request `op` is `git_fetch` or `git_push`, and `clone` is true when the client sent no `have`. Calls and bytes for each principal or repository are sums over this log.

**No secret in a log.** Four rules:

1. The line is built from a Go struct with exactly these fields. There is no field for a URL, header, body, or a client's text.
2. Tokens, passwords and hook tokens have the type `Secret`. Its `String`, `GoString`, `LogValue` and `MarshalJSON` give `[secret]` `[P]`.
3. A path with a token is logged as its pattern, `/hooks/follow/{token}`.
4. Error text from git or a forge goes into `follows.problem`, at most 4 KiB, never into the log.

## When things fail

| Case | Outcome |
|---|---|
| Crash before the move commits | No move, no event, the number is free again |
| Crash after the commit: before, during or after the update of the copy | The event has a number and is hidden. The repair at start sets the copy and shows it |
| `git update-ref` fails (disk full, lock file) | The land is done. Its answer waits two seconds, then says so with `copy_behind: true`. Retried every minute; the metric rises |
| Two lands at the same time | One waits for the row lock. Their events have the commit order |
| A consumer handles an event and dies before it stores the position | It gets the event again |
| Server restarts during a long wait | The call ends or breaks. The client calls again with the same position |
| Two servers, and the event is written on the other one | Seen after 500 ms at most |
| A hook is lost, or comes ten times | The timer finds the change. Ten hooks give one or two runs |
| The forge is down | `failing`. Retry with a longer pause. The last state stays readable |
| The forge's history changes between `ls-remote` and `fetch` | Staging decides; the next run takes the rest |
| Two runs for one repository | The job's lease allows one. If a lease ends too early, the old values in `moveRefs` refuse the later one |
| The switch happens during a run | `moveRefs` finds another mode and refuses |
| A mirror push arrives but its answer is lost | The next run sees `=` |

## Security

- Events follow `read` on the repository, checked at every wake-up. A consumer never learns a repository's name through a fork, a rule or a check.
- A follow writes with the rights that `import` gave to one person. When this person loses `import` or `repo_admin`, the next run stops with reason `denied`.
- A follow trusts the forge completely for this repository. Whoever controls the forge controls the branches here. Its objects still pass the import's checks.
- A waiting call counts as a running one for the limit `calls_at_once` of `access.md`. With 100 repositories in one call, that is enough for a large product.
- Text from the forge in `problem` is data from outside. It is shown only to `repo_admin`.
- `/hooks/follow/` is open to everyone: no body is read, it has a rate limit for each address, and it can only start a job that exists.

## Left out

| What | Why | What brings it back |
|---|---|---|
| Events for drafts and for `running` checks | Many writes on the counter, no consumer that needs them | A product that must show live state and cannot poll `check_list` |
| One stream for the whole server | One counter for all lands | Products with thousands of repositories. Then a stream only for `repo` events |
| Filter by kind | The consumer skips what it does not need | Measured waste |
| Server-sent events, WebSocket | A long wait gives the same with one plain call | |
| Refs outside branches and tags, such as `refs/pull/7/head` | `access.md` allows no others. A product uses a branch, `pr/7` | A client that expects the name |
| Redirect after a rename | An old name can later belong to a new repository, and old clones would push into it | Users who rename often |
| `ref_log` | `events` covers 90 days, and a product can keep them | An audit that must go through the API |
| Signed tags by the server | A server key that signs for others | A decision on signing commits |
| Mirror to several places, SSH to the forge, choice of branches | One target is what the switch needs | A real case |
| Purge at once | A person can delete by mistake. Secrets have the removal | A legal duty with a shorter time |
| Traces (OpenTelemetry) | The log and the histograms answer the known questions | Several servers |

## Tests that prove it

Every database test runs on SQLite and on PostgreSQL.

1. **No gap.** Twelve writers on two repositories mix moves, checks and refused moves. Kill the process with SIGKILL twelve times. At the end `COUNT(*) = MAX(event_no) = event_no = event_shown`. A reader that ran the whole time saw no gap and no `ref` event whose ref was not yet in the copy.
2. **Order of the lock.** Hold a second move open while the first is being shown. `event_shown` must be 1.
3. **Crash points.** Stop the process before `update-ref`, between its two calls, and before the last transaction. After a restart, `git for-each-ref` equals `refs`, and the event is shown once.
4. **Wait.** 200 callers read 400 events that are written at full speed. All get all 400, and no call with `wait_s: 5` returns empty before the last event.
5. **Two servers** on one PostgreSQL. An event written on the first wakes a caller on the second within 600 ms.
6. **Position.** `after` below the oldest event, above the newest, and at a jump after a restore gives `position_lost`. A page before the jump ends exactly there.
7. **Revoked.** Revoke the token during a wait, then land. The caller gets no event.
8. **Follow.** Force push, delete `feat` and create `feat/x`, move a tag, rename the default branch, empty the source. After each run, refs and ids are equal, and in the last case nothing changed here. `land` answers `denied` all the time.
9. **First run** on a repository with one commit of its own: nothing moves, and the ref is named.
10. **Hook during a run** starts a second run.
11. **Mirror.** Push to the forge behind the server's back, then land here. The forge keeps the foreign commit, another branch still arrives, and `follow_get` shows both values. `overwrite` with an old value is refused.
12. **There and back.** Follow, switch out, land, switch in. All commit ids are the same on both sides, and a commit that existed before has the same native id.
13. **Rules.** For each rule of `ref_set`, the same case through `ref_set` and through `git push` gives the same decision.
14. **Tag.** The id of a server-made tag equals that of `git mktag` for the same bytes. `git fsck --strict` passes.
15. **Metrics** pass the parser of `prometheus/common/expfmt`.
16. **Log.** Run the whole suite with known secrets in tokens, credentials, hook URLs and git passwords. Search logs, `/metrics`, error answers and `ps` for each of them, also in base64. Nothing is found.

## Needs from other parts

- **storage:** `repos.event_shown`. `moveRefs` returns the `event_no` of each move. The finish of a job must keep a newer `run_after`, as shown. A PostgreSQL database with `C` or `C.UTF-8` collation, or `COLLATE "C"` on ref names: rule 2 uses a range on names, and other collations order `/` differently `[P]`. No prune of the git copy while `event_shown < event_no`. Git objects that a move of the last hour names must survive a prune.
- **backup and servers:** after a restore, or a failover that may have lost commits, `UPDATE repos SET event_no = event_no + 1000000, event_shown = event_no + 1000000`, before the first request. Git copies older or newer than the restored rows are thrown away and rebuilt, because the two numbers then say nothing about them. The mutex of `syncCopy` is valid only on the home.
- **import:** fetch into staging, checks, and conversion as functions that a follow can call. The proxy must also carry a push. A ref name that is not valid UTF-8 is left out and reported.
- **access:** the main email of each principal that makes tags; `principal_create` refuses the reserved owner names; the skip of its rules for `via = 'follow'` covers `ref_set`'s rules 3 and 4 as well.
- **ci:** `check_set` locks the repository row and calls `appendEvent` when a check becomes `requested`, `pass` or `fail`. `check_list` waits on the hub.
- **removal:** calls `appendEvent` at start and end, stops the mirror, and may rewrite `events.data` when a ref name itself is the secret. The number stays.

## Conflicts

1. `git-compat.md`, step 4, gives the number after the copy is updated, and lets a crash leave a row without one. The brief puts the event row into the move transaction. This file follows the brief: the number is given at once, and the showing waits. Steps 3 and 4 there should point here.
2. `git-compat.md` says that the copy is updated in the order of the ref rows, but not how. With one update for each caller, the probe showed an event too early. The mutex and the common update are needed for the guarantee.
3. `proposal.md` puts the delivery of events in step 5 and only the number in step 2. The call is small once the number exists, so this file puts both in step 2.
4. `repositories.md` says that a change of visibility first moves the repository to its own pool. For a change to private that would leave it public during the split. Here the row changes first. Forks in the same pool still see only what their own refs reach.
5. `gaps.md` asks for land latency by path prefix and for bytes by principal as metrics. Both have no upper limit on the number of series, so they come from the request log.

## Checked and not checked

Ran on 2026-12-27, on one machine with four processors that also ran other work, so all times are rough. Go 1.27.5, git 2.43.0, PostgreSQL 16.16, `pgx` v5.14.1, `modernc.org/sqlite` v1.64.0.

| Probe | Result |
|---|---|
| Numbers under 12 writers and 12 times SIGKILL, on both databases | No gap in 11 runs of 1,233 to 11,089 events. Killing the PostgreSQL server itself (`immediate` stop) three times: also no gap |
| Showing with the common update (`syncCopy`; a file stood for the ref in the copy) | No event shown too early in 5 runs |
| Showing with one update for each caller | 2 events too early in each of 2 out of 6 runs. This was the first design |
| `event_shown` without the separate lock | Wrong value, every time in a fixed order of steps. Correct with the lock |
| Wake in the same process | Half within 0.1 ms, all within 0.8 ms |
| `LISTEN` on a second connection | Half within 0.09 ms, all within 8.3 ms |
| Poll every 500 ms | Half within 258 ms, all within 497 ms. One poll for 100 repositories 0.14 ms, for 10,000 of 100,000 14 ms |
| Event transactions a second | PostgreSQL, 32 repositories: 2,828; with `NOTIFY` 1,631; one repository 663. SQLite with full sync: 1,338 |
| The `events` call as described, on SQLite | Tests 4 and 6, the equal share and `not_found` pass |
| The webhook program | 40 events in order, 47 requests, all signatures good |
| Follow with real git over local paths | The six cases of test 8 end with equal refs and ids. There was no native store: git refs stood for `refs`, and the refusal of `land` was not tried |
| Mirror with real git over HTTP | Create, move, delete, tag; a foreign push stays; `=` for a repeated push; the lease with the seen value works; the password is in no process list |
| The tables above together with `schema.sql`, and each `UPDATE` in this file | Same results on PostgreSQL 16.16 and SQLite 3.55.0 |
| Tag bytes, length of names, collation, `--dry-run` | As stated above |
| Metrics text and the `Secret` type | Parsed by `expfmt` v0.72.0; the secret did not appear in any format |

Read on 2026-12-27: [NOTIFY](https://www.postgresql.org/docs/current/sql-notify.html) (version 19; it says nothing about locks at commit), [Read Committed](https://www.postgresql.org/docs/current/transaction-iso.html) (an update "does not see effects of those commands on other rows"), [git push](https://git-scm.com/docs/git-push), [nginx proxy_read_timeout](https://nginx.org/en/docs/http/ngx_http_proxy_module.html), [Prometheus text format](https://prometheus.io/docs/instrumenting/exposition_formats/), [Standard Webhooks](https://raw.githubusercontent.com/standard-webhooks/standard-webhooks/main/spec/standard-webhooks.md), [GitHub on webhooks](https://docs.github.com/en/webhooks/using-webhooks/best-practices-for-using-webhooks), [GitLab pull mirrors](https://docs.gitlab.com/user/project/repository/mirror/pull/) (every 30 minutes; it does not follow deletions).

Not checked: a real GitHub or GitLab on either side, and their limits on a `git ls-remote` every minute; the whole follow or mirror job in code; the switch; the encryption; two real servers; `NOTIFY` on PostgreSQL 19; the thresholds for step 6; how long a forge shows commits that were pushed away.
