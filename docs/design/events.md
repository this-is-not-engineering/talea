# Events, another forge beside this server, branches and tags, and metrics

This part tells programs what happened in a repository, in an order they can trust. It also covers the time when a repository lives on this server and on another forge, the calls that move branches and tags and manage repositories, and what the server measures. The main decision: an event gets its number in the transaction that causes it, and is shown only when the git copy holds the move.

The last section says what is built. `[P]` marks a probe, listed at the end.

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

This part uses `repos.event_no` and `repos.event_shown`, both 0 for a new repository. An event keeps ids in `data` and has no foreign key for them, so it may outlive the changeset that it names.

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
  state        TEXT   NOT NULL,          -- 'running', 'failing', 'stopped', 'switching'
  problem      TEXT,                     -- JSON; NULL: none
  skipped      TEXT   NOT NULL,          -- JSON list: refs of the source that this server cannot hold; '[]' if none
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
| `ref` | One for each row of `ref_moves`: a branch or tag was created, moved or deleted | `{"ref":"refs/heads/main","move_no":57,"old":{"changeset_id":"…","git_id":"…"},"new":{"changeset_id":"…","git_id":"…"},"forced":false,"via":"land","how":"rebase","source_id":"…","merged_files":0}` |
| `check` | A check became `requested`, `pass` or `fail` | `{"changeset_id":"…","git_id":"…","name":"test","state":"requested","ref":"refs/heads/main"}` |
| `repo` | See the next table | `{"change":"renamed", …}` |
| `rule` | A ref rule, path rule or grant changed | `{"what":"ref_rule","change":"created"}`; `what` is `ref_rule`, `path_rule` or `grant`; `change` is `created`, `changed` or `deleted` |
| `removal` | A secret removal closes the repository, or ends | `{"removal_id":"…","state":"done","git_ids_changed":true}`; `state` is `started`, `done` or `cancelled` |

| `repo` change | More fields |
|---|---|
| `created` | `visibility`, `default_branch`, `forked` (true or false) |
| `renamed` | `from`, `to`: `owner/name` |
| `visibility` | `from`, `to` |
| `default_branch` | `from`, `to` |
| `mode` | `from`, `to`: `normal`, `following`, `archived`. A removal has its own kind |
| `deleted` | `purge_at` |
| `restored` | `mode`: `normal` or `archived` |

The server writes events from step 2 on. What happened in step 1 has no event, not even `created`, and the `event_no` of such a repository begins at 0.

- `old` is `null` for a new ref, `new` is `null` for a deleted one. `git_id` is the id that `git ls-remote` shows. For an annotated tag it is the id of the tag object, `tag_id` is present too, and `changeset_id` is the changeset at its end.
- `via` has the values of `ref_moves.via`. For `land` there are three more fields: `how` (`merging.md`), `source_id` (the changeset that the caller named), and `merged_files` (how many files the server merged).
- `ref` in a `check` event is present when a refused land or push asked for the check.
- A push of three branches gives three events with consecutive numbers. A fork gives `created`, then one `ref` for each branch and tag.
- A `rule` event says that a rule changed, not its content. `rule_list` gives the content. The rule that comes with a new repository or a new default branch gives no event of its own.
- After a removal with `git_ids_changed`, a consumer that stored git ids asks `git_id_lookup` for the new ones (`removal.md`). Changeset ids stay.
- A fork gives no event in its source, because the source's readers may not see the fork.
- Refs that have no row in `refs`, such as `refs/tal/*` and `refs/changes/*`, give no event.
- `data` has no file path, message or author. A consumer asks `history` for those, under its own rights.
- A client ignores kinds and fields that it does not know. New ones may be added in `/v1`.

### Writing an event

`appendEvent(tx, repo, kind, moveNo, principal, data)` is called by `moveRefs`, by the check calls, and by the repository, rule and removal operations. The caller already holds the lock on the repository row. No other code raises `event_no`.

```sql
UPDATE repos SET event_no = event_no + 1,
  event_shown = CASE WHEN CAST(:move_no AS BIGINT) IS NULL AND event_shown = event_no
                     THEN event_no + 1 ELSE event_shown END
WHERE repo_id = :repo RETURNING event_no;
INSERT INTO events (…) VALUES (…);
```

An event that is not a move is shown at once, unless an earlier move is still hidden. Then it waits behind it, so the order holds. A transaction that is rolled back gives its number back. After the commit of an event that is not a move, the caller wakes the waiting callers of the repository.

### Showing an event

After its transaction commits, the caller of `moveRefs` calls `syncCopy(repo, my_event_no)`. A push that needs several transactions calls it once, with the last number.

1. Take the mutex of this repository in the home server's process. Snapshots, `git pack-refs` and read copies use the same mutex (`servers.md`).
2. Read `event_no` as `last`, and `event_shown`. If `event_shown >= my_event_no`, another caller has done the work: return.
3. Read the moves of the hidden events up to `last`. For each ref keep the old value of its first move and the new value of its last move. Leave out a ref whose two values are equal, for example both absent: git stops the whole transaction at a deletion with an empty old value `[P]`.
4. Run `git update-ref --stdin` with these old values for the deletions, then a second time for the rest. One transaction with both fails when `feat` goes and `feat/x` comes `[P]`. The process inherits the open lock file of `data_dir` (`servers.md`). If git or step 5 fails, the copy may hold a part of the moves, or it may lack an object. Then release the mutex and repair the copy at once, as after a crash.
5. In one transaction: lock the repository row, check the epoch, then run

```sql
UPDATE repos SET event_shown = COALESCE(
  (SELECT MIN(event_no) - 1 FROM events
   WHERE repo_id = :repo AND event_no > :last AND move_no IS NOT NULL), event_no)
WHERE repo_id = :repo AND event_shown < :last;
```

6. Wake the waiting callers of this repository. Release the mutex.

The lock in step 5 must be a statement of its own, `SELECT … FOR NO KEY UPDATE` on PostgreSQL. Without it the update can wait for a new move, see the new `event_no` but not the new event row, and show an event whose move is not in the git copy. The probe produced exactly that: `event_shown` was 2 and had to be 1 `[P]`. On SQLite, `BEGIN IMMEDIATE` is enough. `FOR UPDATE` is too strong: it waits for every open create in the repository.

Moves that arrive while one caller runs git are taken together by the next one. So a busy repository starts fewer git processes than it makes moves.

**After a crash** `event_shown` is smaller than `event_no`. The number exists, and only the mark is behind. At start, when it becomes home of a repository, and once a minute, a server looks for its repositories with `event_shown < event_no`. It takes the maintenance lock of the repository (`servers.md`), then the mutex. A caller that already holds the maintenance lock, such as `land`, `ref_set`, an import or a follow, does not take it again. It reads `last`, and only then reads `refs`. It compares all branches and tags of the copy with them. Then it writes the git objects that are missing (next paragraph), sets the refs that differ, and runs steps 5 and 6. Other refs of the copy are not touched. This covers a crash before, during and after git's update. A branch row without a number cannot exist.

**Missing objects.** Every caller of `moveRefs` brings the git objects of its new values into the copy before the move, if the copy is open. While the copy is being opened, nobody can write into it, and lands go on. And git refuses a ref whose object is not there, with every other ref of the same transaction `[P]`. So the repair asks `git cat-file --batch-check` for the new value of each ref that differs. For each one that the copy lacks, it writes the objects with the function of step 3 in `servers.md`, "Opening the git copy". The maintenance lock keeps a repack from deleting objects between this question and the new ref. Under it, a commit that is in the copy has all its objects: a repack keeps whatever a commit that it keeps needs `[P]`.

If the repair of a repository fails, its events stay hidden, the error goes to the log, and the server starts all the same. It tries again once a minute.

**Is the copy current?** A fetch or push reads `event_no` as N. If `event_shown` is below N, it calls `syncCopy(repo, N)` and waits up to two seconds. It goes on when `event_shown >= N`, even if `event_no` is higher by then. It need not compare all refs. This holds only because a server starts after every git process of an earlier server has ended: such a process could still change the copy after the repair (`quality.md` has the run). The inherited lock file makes sure of it.

**`HEAD`.** A change of the default branch is not a move, so `event_no` does not show that the copy lacks it. The home keeps in memory what it last wrote to `HEAD`. It reads `default_branch` in the query that comes before each git process (`servers.md`), and runs `git symbolic-ref HEAD` first if the two differ. It also looks once a minute, so a change made at another server applies within a minute or at the next use.

A copy that is absent or being rebuilt hides the events of its repository until it is served again. Lands go on. The metric `tal_event_oldest_held_seconds` shows it.

### Reading events

`events` takes one repository, or up to 100.

```json
{"repo": "acme/app", "after": 411, "limit": 100, "wait_s": 25}
{"repos": [{"repo": "acme/app", "after": 411}, {"repo": "9f3c…", "after": 0}], "limit": 100, "wait_s": 25}
```

```json
{"events": ["…"],
 "repos": [{"repo": "acme/app", "after": 412},
           {"repo": "9f3c…", "after": 0, "error": {"code": "not_found", "retry": false}}],
 "more": false}
```

`limit` is 100 by default and at most 1,000. `wait_s` is 0 by default and at most 25, as for `check_list`. nginx cuts a silent upstream after 60 seconds by default, so 25 is safe. `repos[].after` is the position for the next call. Everywhere in the API, `repo` is `owner/name` or the id; a consumer should keep the id, because names change.

1. Check the input. Exactly one of `repo` and `repos` is given.
2. Register one wake channel for all named repositories. This comes before the first read, so no event is missed between read and wait.
3. For each repository: check the right `read`; otherwise its error is `not_found`.
4. Read `event_no` and `event_shown` in one statement. If `event_shown <= after <= event_no`, there is nothing new. The number was given, but the event may still be hidden, so this is not a loss.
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

1. Call `ref_list`. The first page carries `event_no`: the value of `event_shown`, read before the refs.
2. Replace the stored refs with the list, all pages.
3. Continue with `events` from the `event_no` of the **first** page.

The list can be newer than that position. The consumer then sees some events again. So it sets a ref to `new` and does not require that `old` fits.

**After a restore from backup**, numbers that consumers have seen would be given again to other events. So `tal db restored` (`servers.md`) raises both numbers by 1,000,000 before a server starts. It is needed after a restore, and after a failover that may have lost commits. The gap makes every old position `position_lost`, and all consumers resync. This is the only gap that can exist.

### How a product or a CI uses it

- **Program that follows many repositories.** One process with the ids of its repositories calls `events` with up to 100 of them. It handles an event and stores the position in the same transaction of its own database. For new repositories it adds the id when it calls `repo_create`; others it finds by calling `repo_list` every few minutes.
- **CI after a move.** On a `ref` event of `refs/heads/main` it fetches `new.git_id` and reports with `check_set`.
- **CI before a land.** On a `check` event with `requested` it starts the workflow with `changeset_id` as input. `tal runner` needs no events, because it claims.
- **A webhook sender.** This whole program was run against a receiver that failed one request in seven, and was killed every two seconds. All 40 events arrived in order. A receiver that answered with a redirect did not get the body sent to the new address `[P]`. Headers and signature follow the Standard Webhooks text.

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
	server, token = os.Getenv("TAL_SERVER"), os.Getenv("TAL_TOKEN")
	repo, target  = os.Getenv("REPO"), os.Getenv("TARGET") // REPO: the id
	posFile       = os.Getenv("POSITION_FILE")             // first content: event_no of ref_list
	client        = &http.Client{Timeout: 40 * time.Second, CheckRedirect: noRedirect}
)

// A checked target must not send the body on to an address that nobody checked.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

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

A product that lets its users type the target address must block internal addresses. It does so in the `Control` function of its `net.Dialer`, which sees the address that is really used. A check of the name alone is not enough, because the name can point elsewhere a moment later.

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
| `land`, push, `ref_set`, import here | Refused: `denied`, `details.reason = "following"` | Work as always |
| Reads, `changeset_create`, checks on drafts | Work | Work |
| A write on the forge | Arrives here within about a minute | Is never overwritten; the row becomes `failing` and names it |

| `state` | Meaning | How it ends |
|---|---|---|
| `running` | The last run worked, or the first has not ended | |
| `failing` | The last run had a problem. It is tried again after 1, 2, 4 … 60 minutes | By itself after a good run, or by a person when `problem.reason` is `diverged` or `refused`. `follow_run` tries at once |
| `switching` | The job of `follow_switch` works | By itself, in the new direction or in the old one |
| `stopped` | A person must look. No run happens | `follow_run`. If the direction is `in` and the mode went back to `normal` meanwhile, it sets `following` again and clears `last_ok_at`, so the first-run check (step 7) applies again |

`follow_start` needs the mode `normal`; an archived repository answers `denied`, and one that has a row in `follows` answers `conflict`. For `in` it sets `following`.

**How agents land in phase A: they do not.** The server cannot land for them, because the forge would then have a second writer. An agent can create drafts and have them tested. A product can turn a draft into a pull request: it reads the draft with `changeset_get` and `diff`, makes the branch on the forge with the forge's own API, and the merged result comes back through the follow. If the forge made a new commit, as after a squash or a rebase, that is another changeset and the draft expires.

### Phase A: one run

A run is a job of kind `follow`, one for each repository. It is a run of `import.md` ("One run") with other rules for the refs. Fetch, checks, conversion, limits and proxy are those of an import.

1. Read the row. End if the direction is not `in`, the state is `stopped` or `switching`, or `repos.mode` is not `following`. If the account in `principal_id` is disabled or has no `repo_admin` any more, set `stopped` with reason `denied`.
2. Ask the source for its refs and its default branch, with `git ls-remote --symref` (step 2 there). Only branches and tags count. If they and the default branch equal ours, go to step 9.
3. If the source has **no** branch and no tag while we have some, set `stopped` with reason `source_empty`. A forge project that was deleted and made again must not empty ours.
4. Fetch into staging and check every pack (steps 3 and 4 there). The checks that `git fetch` makes by itself are not enough. The refs in staging, not those of step 2, are now what we follow.
5. Convert the new commits and tags to rows, fetch the LFS objects that are missing, and give the packs to the git copy (steps 5 to 7 there). The maintenance lock that step 7 there takes is held until `syncCopy` in step 9 has ended, or until the run ends earlier. If a commit is in `retired_git_ids`, the source still has a removed secret: set `stopped` with reason `removal`.
6. Compare the staging refs with `refs`. Each difference is a move: create, move or delete. `forced` is 1 if the old changeset is not an ancestor of the new one.
7. If this is the first run and the repository is not empty, every branch here must be an ancestor of the branch with the same name there, and every tag must be equal. If not, nothing moves: set `mode` back to `normal`, set `stopped` with reason `not_contained`, and list the refs. A follow therefore never drops a commit that exists only here.
8. `moveRefs` with `via = 'follow'` and the set of ids from step 5, deletions first, at most 1,000 refs in one transaction. It checks the row lock, the epoch, that the mode is still `following`, and the old values. It skips path rules, required checks, and the rules 3 and 4 of `ref_set`, because the forge has already decided. Only the test that a branch is a commit stays. In the last of these transactions also set the default branch. A default branch that is not in the source is kept.
9. `syncCopy`. Set `state = 'running'`, `last_ok_at`, `failures = 0`. A run that brings something new also writes its `progress` and `report` into `imports`, where `import_get` shows them.

**Refs that this server cannot hold** are left out of every comparison, in steps 2, 3, 6 and 7 and in the switch. Otherwise a run would never find both sides equal. These are: a name that breaks the rule "Ref names" in `format.md`, a tag that does not lead to a commit, and a branch whose value is not a commit. A bad name shows in the name. `git ls-remote` does not tell the other two `[P]`, so step 5 finds them. The row keeps all three kinds in `skipped`, as `[{"ref","git_id","reason"}]`, and step 2 passes over a ref that stands there with the same id. `follow_get` shows the list. A source with more than 1,000 of them sets `stopped` with reason `too_many_skipped`.

Force pushes, deleted branches, moved tags and a renamed default branch are followed like this. A probe with real git ended after each of them with the same refs and ids on both sides `[P]`. The commits that were pushed away stay readable by id for 14 days, as drafts (`storage.md`). To hide something at once, use a removal. `ref_moves` keeps the ids for ever.

**When it runs.** The job ends with this statement, so a hook that arrives during a run is not lost. `:mine` is the lease that this worker wrote last. No row means that another worker has the job.

```sql
UPDATE jobs SET lease_until = 0, attempts = 0,
  run_after = CASE WHEN run_after >= :started THEN run_after ELSE :next END
WHERE job_key = :key AND lease_until = :mine;
```

`:next` is 60 seconds later, or the longer pause after a failure. The run with nothing new costs one `git ls-remote`.

**The incoming hook.** `follow_start` returns a URL, `https://<server>/hooks/follow/<token>`, with 32 random bytes as the token. The person enters it on the forge as a webhook for pushes. The handler reads no body and trusts nothing: it finds the row by the hash of the token and sets `run_after = max(now, last_try_at + 10 s)`. It answers 202 in every case, also for an unknown token. So one handler fits every forge, and a stolen URL can only cause a fetch every ten seconds. GitHub advises against secrets in the URL; here the token gives no more power than that.

### The switch

`follow_switch(repo, direction, credential)` checks its input, sets `state = 'switching'`, adds a job of kind `follow_switch`, and returns the row. It answers `conflict` when the follow is switching already, has that direction already or is `stopped`, or the mode does not fit; `denied` for an archived repository; and `unavailable` during a removal. The payload of the job holds the encrypted credential. This is a job because only the home of a repository runs git on its copy, and because it can take long. While the state is `switching`, the jobs `follow` and `mirror` do nothing, and `follow_run` and `follow_stop` answer `conflict`.

Each try starts at step 1, so after a crash the switch goes on, also on another server. The job ends at once if the direction is already the wanted one or the repository is deleted. If the mode is `removing`, it tries again in a minute. If a step fails, the repository was archived meanwhile (`denied`), or the state is not `switching` any more because a removal stopped the follow, the job gives up. In one transaction it sets the mode back to `normal` if it is `following` with direction `out`, sets `switching` to `running`, writes the reason into `problem.switch`, and ends. Later runs keep `problem.switch` until the next switch.

**To this server (`out`).** The credential must be able to write on the forge. First a person stops writes on the forge: protect all branches for everyone except the mirror's account.

1. Run steps 2 to 9 of phase A once more. The state stays `switching`. If this is the first run and it finds commits only here (step 7 there), the switch gives up and the row stays `stopped` with reason `not_contained`, in the mode `normal`.
2. `git push --dry-run` with the new credential. It asks the forge's write service and changes nothing `[P]`.
3. `git ls-remote` again, and compare with `refs` as in step 2 of phase A. If they differ, the reason is `behind`: somebody still writes.
4. In one transaction: lock the row, check the epoch, that the mode is `following`, and that `repos.move_no` is the one of step 3. Set `mode = 'normal'`, `direction = 'out'`, `state = 'running'`, `pushed_move = repos.move_no`, clear `hook_hash`, store the credential, and write the event `mode`.

Between steps 3 and 4 somebody can still push to the forge. That push is not lost: the first mirror push to that branch is refused, and it is reported.

**Back to the forge (`in`).** The call also returns the new `hook_url`, and the payload holds the hash of its token.

1. Set the mode from `normal` to `following` while the direction is still `out`, and write the event `mode`. After a crash the mode is `following` already. No move can start here now.
2. Run steps 2 to 8 of phase B once. Compare `git ls-remote` with `refs`. If they differ, the reason is `diverged`, with the refs.
3. In one transaction: lock the row, check the epoch, that the mode is still `following`, and that `repos.move_no` is the one of step 2. Set `direction = 'in'`, `state = 'running'` and the hash, and store the credential.

The checks in the last step make two writers impossible, whatever happened in between.

**Ids do not change** at any point. The same commit has the same git id on both sides, and its native id here stays too. A land in phase B makes the final commit here first, and the forge gets that commit.

### Phase B: one run

A run is a job of kind `mirror`. `syncCopy` sets its `run_after` to now; it also runs once an hour.

1. Read the row. End if the direction is not `out`, the state is `stopped` or `switching`, or `repos.mode` is `removing`, `deleted` or `purging`. A lost right gives `stopped` with reason `denied`, as in phase A.
2. `M` = `move_no` of the first hidden `ref` event minus 1, or `repos.move_no` if none is hidden. Read the rows of `ref_moves` after `pushed_move` up to `M`. If there are none and `follow_run` named no ref, end.
3. For each ref: `expect` = git id of the old value of its first move, empty if it was created. `want` = git id of the new value of its last move, or delete. A ref that only `overwrite` names has as `want` its value here.
4. Send the LFS objects that the new changesets point to and that this repository has, with the client of `large-files.md`. Otherwise the forge refuses the push. A ref that reaches an object which the forge did not take is not pushed, and stands under `refused`. That covers an error or no answer for the object, a refused batch call and a refused link. The answers 501, 507 and 509 count as refused, because another try ends the same. Every other 5xx, 429 or no answer at all is `unreachable`.
5. Ask `git ls-remote`. A ref whose value on the forge is `want` needs nothing. Another ref is pushed if the value on the forge is `expect`, a value that this server gave the ref in these moves, or the one that `overwrite` allows. If `pushed_move` is above 0, a ref that was made and deleted here since, and holds another value there, is left alone. At 0, in a first run or after a removal, such a ref is `diverged` as long as the forge has it, because the forge can hold an id that no move here names. One case is pushed all the same: its last move is newer than the start of the run before, and the forge holds a value that this server gave it. So the mirror still deletes what it pushed, also while one refused ref keeps `pushed_move` at 0. If the run right after the delete fails, the ref is `diverged`. Every other ref stands under `diverged`, as `{"ref","expected","found"}`.
6. Push from the git copy, deletions first, at most 500 refs in one call, with the value seen in step 5 as the lease. Before each call, read `repos.mode` again, and end as in step 1.

```
git push --porcelain --no-verify --force-with-lease=refs/heads/main:<found> … <url> <want>:refs/heads/main …
```

7. Read one result line for each ref. The flags space, `+`, `-`, `*` and `=` are good. `=` means that the forge has the value already, so a run whose answer was lost can be repeated `[P]`.
8. For `!` with `stale info` the forge changed between steps 5 and 6: run steps 5 to 7 once more for these refs. What is still stale is `diverged`. For any other `!`, record the forge's reason under `refused`: a protected branch, a file that is too large, a missing right.
9. If all are good, set `pushed_move = M` and `state = 'running'`. Else set `failing`. The other refs are up to date all the same, and lands here go on.

**A removal stops the mirror.** Step 6 reads the mode before each push. While a push runs, the question that the server asks every two seconds for its clones covers it too, and a push from a repository in mode `removing` is killed (`removal.md`). So the mirror does not publish a secret after the block.

A person ends `diverged` in one of two ways. To keep the foreign commit, fetch it from the forge and push it here. Then, or to drop it, call `follow_run` with `overwrite: [{"ref","found"}]`: the server pushes with exactly that value as the lease. `overwrite` has at most 1,000 entries, no ref twice, only branches and tags that this repository has moved at some time. It serves one run: once that run has pushed, or ended with `diverged` or `refused`, it is forgotten, also for a ref that was held back. While a list waits for its run, a call with another list gets `conflict`.

After the removal of a secret all later git ids change, so every ref diverges. `removal_start` sets the row to `stopped` with reason `removal`, and `pushed_move` to 0, so the next run compares every ref that ever moved. `follow_run` with `overwrite` for all refs replaces them. `follow_get` shows only as many diverged refs as fit into 4 KiB; `git ls-remote` on the forge shows them all. This includes branches that were deleted here and are still on the forge. If the name of such a branch held the text, the removal erased it in `ref_moves` too: the mirror does not name it, `overwrite` refuses it, and a person deletes it on the forge. The old commits can stay visible on the forge until the forge deletes them; that is a request to its operator.

The mirror deletes only refs that this server had. Other refs on the forge, such as `refs/pull/*`, are left alone. The default branch cannot be set by a push.

`follow_start(repo, "out", url, credential)` also works for a repository born here. Then `pushed_move` is 0, and each ref must be absent or equal on the forge.

### Credentials and network

- The credential is encrypted with AES-256-GCM and a new random nonce, with `repo_id` and `url` as additional data. A row copied to another repository or URL cannot be opened. No call ever returns it.
- The key is the file `data_dir/keys/credential_key`: 32 random bytes, mode 0600, made by `tal admin init` (`servers.md`). All servers use the same one. Like the signing key it is not in the backup, and the backup says so. If it is lost and a new one is made, every follow with a credential becomes `stopped` with reason `credential`, and a person enters the credential again.
- Git gets it in its environment, never in its arguments, so it is in no process list `[P]`. The settings of git for a fetch and for a mirror push are those of `import.md`.
- **Network** access goes through the outgoing proxy of `import.md`, for the push and for LFS as well. It refuses internal addresses, except those that the operator lists in `outgoing_hosts`. The bytes that a follow fetches count for the account in `principal_id` (`access.md`).
- **LFS to the forge.** A 401 or 403 of the batch call is `credential`. One of an upload link is `refused`, because a link is signed for a time. A link must be `https`, and only 307 and 308 are followed. An address that is not allowed is `address`, and the follow stops.
- **Time.** A forge that accepts the connection and stays silent would hold a job worker for ever, because git has no time limit of its own. The limits of `import.md` hold for a follow and for a mirror push: 60 seconds for `git ls-remote`, 6 hours for every other git run, and `http.lowSpeedTime=600`. The LFS uploads of one run have 6 hours together. A shorter time there breaks healthy runs: a forge that prepares a pack or runs its own hooks sends almost nothing meanwhile `[P]`.
- **The first question.** `follow_start` runs `git ls-remote` once, on the server that got the call, so a wrong address or credential shows at once. A forge that does not answer gives `unavailable`. GitLab redirects an address without `.git`. If the answer is 301 or 302 and the address does not end in `.git`, the server tries once with `.git` added, and stores the address that worked. Otherwise the answer is `invalid` and says that the address redirects.

`problem.reason` says what is wrong. In the state `failing`, the server tries again: `unreachable`, `limit`, `disk`, `diverged`, `refused`. In the state `stopped`, a person must act: `source_empty`, `not_contained` (the first run found commits that exist only here), `too_many_skipped`, `credential`, `denied`, `removal`, `deleted`, `address`, and the other reasons of `import.md`, for example `bad_object`. The lists in `problem` are cut until the whole fits into 4 KiB.

## Branch, tag and repository operations

Each is a `/v1` call and a `tal` subcommand. The rights are defined in `access.md`. A person makes, moves and deletes branches and tags with `git push`; `ref_set` is for programs and agents. Repositories and follows have no command in git, so a person uses `tal`, `curl` or a product for them.

| Operation | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `events` | above | above | `read` | `not_found`, `invalid` | 2 | no: an agent waits with `check_list` |
| `ref_list` | `repo`, `prefix?`, `contains?`, `limit?`, `cursor?` | `refs[]`, `event_no` (the shown one), `default_branch`, `mode`, `cursor` | `read` | `not_found` | 2 | yes |
| `ref_log` | `repo`, `ref?`, `limit?`, `cursor?` | `moves[]`, `cursor` | `read` | `not_found` | 2 | no |
| `ref_set` | below | `ref`, `old`, `new`, `forced`, `event_no`, `copy_behind?` | `land` on the ref | `conflict`, `denied`, `checks_missing`, `invalid`, `not_found`, `unavailable` | 4 | yes |
| `repo_create` | `repo`, `visibility?` = `private`, `default_branch?` = `refs/heads/main` | the repository | `repo_create` on the owner | `conflict`, `invalid`, `denied` | 1 | no |
| `repo_get` | `repo` | the repository | `read` | `not_found` | 1 | no |
| `repo_list` | `owner?`, `deleted?`, `limit?`, `cursor?` | those the token may read, from `grants` and `visibility`; with `deleted`, those it administers | none | | 1 | yes, with `owner?` and `cursor?` only |
| `repo_rename` | `repo`, `to` | the repository | `repo_admin`, and `repo_create` on the new owner | `conflict`, `invalid` | 5 | no |
| `repo_set` | `repo`, `visibility?`, `default_branch?`, `archived?`, `forked_from?` = `null`, `confirm_forks?` | the repository | `repo_admin`; `server_admin` for `forked_from` | `conflict`, `invalid`, `denied`, `unavailable` | 5 | no |
| `repo_delete` | `repo` | `purge_at` | `repo_admin` | `unavailable` | 5 | no |
| `repo_restore` | `repo` | the repository | `repo_admin` | `not_found`, `unavailable` | 5 | no |
| `repo_fork` | `repo`, `to` | the new repository | `read`, and `repo_create` on the new owner | `not_found`, `conflict`, `invalid`, `unavailable` | 5 | no |
| `follow_start` | `repo`, `direction`, `url`, `credential?` | the row, `hook_url` | `import` and `repo_admin` | `conflict`, `invalid`, `denied`, `unavailable` | 3, `out` 5 | no |
| `follow_get` | `repo` | the row without secrets | `repo_admin` | `not_found` | 3 | no |
| `follow_run` | `repo`, `overwrite?` | the row | `repo_admin` | `conflict`, `invalid`, `unavailable` | 3 | no |
| `follow_switch` | `repo`, `direction`, `credential?` | the row, `hook_url` for `in` | `import` and `repo_admin` | `conflict`, `invalid`, `denied`, `unavailable` | 5 | no |
| `follow_stop` | `repo` | | `repo_admin` | `conflict`, `unavailable` | 3 | no |

The commands are `tal follow start <repo> <in|out> <url>`, `tal follow get|stop <repo>`, `tal follow run <repo> [--overwrite <ref>=<found>]` and `tal follow switch <repo> <in|out>`. `start` and `switch` send what `git credential fill` gives for the forge address. `tal import --follow <url>` calls `repo_create` if needed and then `follow_start`. `follow_stop` deletes the row and sets the mode `following` back to `normal`.

`repo_get` returns `repo_id`, `repo`, `visibility`, `default_branch`, `mode`, `created_at`, `event_no` (the shown one), `purge_at` if deleted, `forked_from` only if the caller can read the source, and `follow` with direction, state and `last_ok_at`. A caller with `repo_admin` or `server_admin` also gets `stored_bytes`: the sum of `contents.stored_size` in the pool. Forks share this number. `repo_rename` adds `renamed_from`, and `repo_set` adds `splitting` when it has started a split.

`ref_list` returns for each ref: `ref`, `changeset_id`, `git_id`, `tag_id?`, `moved_at`, `by`, sorted by name. With `contains`, a revision, it returns only the refs whose history has that changeset (`reading.md`).

`ref_log` returns rows of `ref_moves`, newest first, 100 by default and at most 1,000: `move_no`, `ref`, `old`, `new`, `forced`, `via`, `by`, `acting_for`, `launched_by?`, `at`. `old` and `new` have the form of a `ref` event. Their `git_id` is `null` when the changeset is deleted. It answers "who moved this branch in March", because `ref_moves` is never cleaned.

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

`expect` and `to` must both be present. An id is a changeset id, a tag id or a git id. `ref` is a full name; a name without `refs/` means `refs/heads/`. `to` accepts what `rev` accepts in `reading.md`, but no short id, and is resolved once, before the transaction. The caller must be able to read it in this repository.

**The git objects come first.** The git copy can lack `to`. A draft from the tool API exists only in the store, and a repack deletes the objects of a commit that a forced push dropped, while the commit stays readable here for 14 days. So before `moveRefs`, and after a first check of the mode and of the right `land`, the home writes these objects into the copy, as `land` does (`merging.md`, step 7):

- the new tag object, if there is one;
- all objects of `to` and its ancestors, down to the commits that a ref of the copy reaches. A commit that is in the copy but that no ref reaches is written again.

If a commit is among them, the home takes the maintenance lock of the repository before it writes, and keeps it until `syncCopy` has ended. It waits at most 10 seconds for the lock, then the answer is `unavailable`. Without the lock, a repack that runs at the same moment can delete the objects after the ref is set: if the same pack is there already, git does not write it again, and the pack keeps its old time `[P]`.

If the copy is absent, or closed by a removal, nothing is written here. Whoever opens the copy derives the objects from the rows.

`request_key` works as for `land`: the same key returns the first successful result (`ref_moves.request_key`), as long as the ref still contains it. For a deletion that means: as long as the ref is absent. Otherwise the answer is `invalid`, and the caller sends a new key. A caller that sent no key calls again. It has at most 255 bytes; a longer one is `invalid`, because the key of an index has a limit on PostgreSQL.

`land` creates the default branch if it does not exist. Every other branch comes from `ref_set` or a push.

**Mode.** `ref_set` works in the modes `normal` and `removing`. In `following` and `archived` it answers `denied`, with the mode as `details.reason`. The answer is the same during a removal if the repository had one of these two modes before it (`removal_repos.old_mode`). During a removal the git copy is closed, so the answer has `copy_behind: true`. In the mode `removing`, `moveRefs` refuses every move by a push, an import or a follow.

Rules, in `moveRefs`, so a push meets them too. Place: with the rights check, before path rules.

1. **Name.** It passes the rule "Ref names" in `format.md`. There is one rule for a push, `ref_set`, import and follow.
2. **No name inside a name.** `a` and `a/b` cannot both exist, because the git copy cannot hold them. On create, after the deletions of the same call: no ref equals a parent part of the name, and none starts with the name and `/`. Else `conflict`.
3. **Branches.** The value of a branch is always a commit. If the pushed object or `to` is an annotated tag, the answer is `invalid`: "a branch cannot point to a tag object". This check comes before the commit, because git refuses such a value only afterwards, in `syncCopy`, and then the copy could never become current `[P]`. Without `force`, a move to a changeset that does not contain the old one is `conflict`. A protected branch takes no `force` and no deletion, and keeps the first-parent rule. The default branch cannot be deleted.
4. **Tags are created and never moved.** Deleting one needs `repo_admin`, because delete and create is a move, and is refused if a rule matches the tag (`access.md`).
5. Path rules and required checks as for every move.

If `to` is the present value and `expect` fits, nothing is written and the call succeeds. If the ref already has the wanted value and the caller expected something else, the answer is `conflict` with `details.current`. The caller decides.

**Annotated tag.** With `tag`, the server writes a tag object: the lines `object`, `type commit`, `tag <the name after refs/tags/>`, `tagger <name> <email> <seconds> +0000`, an empty line, the message and a line end. Name and email are those of the committer line in `access.md`, so every account has them. The message has at most 64 KiB, valid UTF-8, no NUL. In a probe the same bytes gave the same id as `git tag -a` `[P]`. The server does not sign. A signed tag is made in a clone and pushed.

### Repositories

- **Names.** `name` is 1 to 100 characters of `a-z 0-9 . _ -`, starts with a letter or digit, and does not contain `..` or end with `.git` or `.lock`. `owner` is an account name without a dot; its form and the reserved names are in `access.md`. Create, fork and rename read the owner's row `FOR KEY SHARE` in their transaction, so that a rename of the owner cannot pass between. Input is turned to lower case first, so two names never differ only in case.
- **Create** also adds the rule that protects the default branch (`access.md`). A change of the default branch adds the same rule for the new one. `tal repo create` prints the two ways to begin: `git clone` of the empty repository, or `git init --object-format=sha1` and a push. A git that makes SHA-256 repositories by default cannot push here without that option (`git-side.md`).
- **The first push** may bring only `master` while the default branch is `main`. A clone would then be empty `[P]`. So when a repository had no branch before a push and the default branch does not exist after it, the server takes `master` if it is there, else the only branch, as the default. It moves the protecting rule to it in the same transaction and writes the event. With several other branches it changes nothing and prints a line for the person who pushed.
- **Archive.** `repo_set` with `archived: true` sets the mode from `normal` to `archived`, and `false` sets it back. In the mode `following` both answer `conflict`. In an archived repository every `land`, push, `ref_set`, `changeset_create`, `changeset_combine`, `draft_keep`, `check_set`, upload and import answers `denied` with `details.reason = "archived"`. Reads, clones, forks and deletion work.
- **Rename** changes one row and writes an event. It needs `repo_create` on the owner of the new name, also when the owner stays the same, and the limit `owned_repos` of a new owner applies. The old name works no more, for git remotes also. The answer and `tal` say so: the answer has `renamed_from`.
- **Delete** sets `mode = 'deleted'`, writes the event, stops the follow, and adds the job `purge_repo` for 30 days later. The payload of this job holds the mode from before, as `{"mode": "archived"}`. From then on every call answers `not_found`, except `repo_get`, `repo_list` with `deleted`, `repo_restore` (with `repo_admin`), and `events` (with `read`), so that consumers see the last event. The name stays taken; to use it at once, rename first and then delete.
- **Restore** reads the mode from the payload of that job. `archived` stays `archived`, and everything else becomes `normal`. It then deletes the job and writes an event. The answer and the event show the mode. A follow does not start again by itself: its row is `stopped` with reason `deleted`.
- **Purge** is the job `purge_repo` of `storage.md`. Its first transaction sets the mode `purging`. From then on `repo_get`, `repo_restore` and `events` answer `not_found` too, and `repo_list` leaves the repository out. Rows in `snapshots` with kind `base`, and their files, stay while another repository is in the pool, because the forks still borrow from them. The purge of the last one deletes them.
- **During a removal.** While `removal_repos` has a row for the repository that is not `open`, and the removal is `blocked` or `running`, every call that changes the mode answers `unavailable`: restore, delete, archive, `follow_start`, `follow_switch` and `follow_stop`. The purge waits. Without this rule a restore would open the old git copy and serve the secret, because a deleted repository keeps its mode during a removal.
- **Fork**: rows for the repository, its refs and their moves in one transaction (`storage.md`), then the base and the git copy as a job (`servers.md`). The fork has the visibility of its source. Its `ref` events stay hidden until its git copy is ready, so a CI cannot clone too early. While the source is `removing`, or a removal of its whole pool is open, the answer is `unavailable`. A fork of an archived repository is `normal`.
- **Visibility.** If the repository shares its pool, the first call answers `conflict` with `details.forks`: the ids of all other repositories in the pool, its source included. The second call repeats these ids in `confirm_forks`; a list that no longer fits is `conflict` again. To make it private, the row changes at once and the split of the pool follows as a job, because the repository must not stay public during the split. Until then, forks in the same pool see only what their own refs reach. To make it public, the split comes first and the row changes at its end. A fork whose source is private, deleted or gone can be made public only by `server_admin`, whether they share a pool or not. Otherwise one member with `read` could fork a private repository and publish it. `repo_set` with `forked_from: null` removes the link to the source repository from the row. Only `server_admin` may do it (`access.md`). While a removal runs, and while the pool of the repository is being split, a change of the visibility answers `unavailable`, and during a split so does `repo_fork` of the repository. The answer of the call that starts a split has `splitting: true`.

## Metrics

`tal serve` answers `GET /metrics` on a separate address, the field `metrics_addr` of the configuration, by default `127.0.0.1:9464`. It is never on the public address, and it has no login. The answer is Prometheus text, `text/plain; version=0.0.4`. No label holds a repository, principal, ref or path: the number of series must stay small, and `/metrics` must not name private things. Those are in the request log.

| Metric | Labels | Why |
|---|---|---|
| `tal_requests_total` | `op`, `via`, `code` | Load and errors. `via`: `http`, `mcp`, `git_https`, `git_ssh`. `code`: `ok` or an error code |
| `tal_request_seconds` (histogram) | `op`, `via` | Speed. The time spent waiting for events, checks or a job is left out |
| `tal_request_bytes_total` | `via`, `direction` | Traffic through git against the tool API |
| `tal_auth_failures_total` | `via` | Attack or a broken client |
| `tal_moves_total` | `via`, `result` | Land and push. `result`: `ok`, `conflict`, `lost_race`, `rule`, `checks_missing`, `copy_behind` |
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
| `tal_follow_oldest_seconds` | `direction` | Longest time since a good run, of the rows that are `running` or `failing`. Alarm above 900 for `in`. A mirror with nothing to push runs once an hour, so `out` needs a limit above that |
| `tal_job_late_seconds` | `kind` | Age of the oldest job that is due |
| `tal_job_failures_total` | `kind` | |
| `tal_checks_total` | `result` | Test work, and runners that die (`checks.md`) |
| `tal_check_wait_seconds` (histogram) | | From the request of a check to its claim. Too few runners |
| `tal_removal_oldest_seconds` | | Age of the oldest removal that has not ended |
| `tal_verify_faults` | `rule` | Faults that the daily check found (`quality.md`). Alarm above 0 |
| `tal_object_bad_total` | | Files from object storage with a wrong hash (`servers.md`) |
| `tal_forward_failures_total` | `call` | Calls to another server that failed after all tries |
| `tal_process_cpu_seconds_total`, `tal_heap_bytes`, `tal_goroutines` | | The server itself |
| `tal_build_info` | `version`, `git_version` | Always 1 |

Histogram limits for seconds: 0.001, 0.005, 0.02, 0.1, 0.5, 2, 10, 60. For `tal_check_wait_seconds`: 1, 5, 20, 60, 300, 1,800, 7,200. For rows: 10, 100, 1,000, 10,000, 100,000.

**What starts each item of step 6.** The numbers here are proposals without a measurement behind them. Each must hold for one week.

| Item | Signal |
|---|---|
| Checkout client | The gate in `checkout.md` |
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

`id` is also the answer header `X-Request-Id`. `token` is the row id, never the token. `rev` is the changeset id that the server read, not the text that the client sent. For a git request `op` is `git_fetch` or `git_push`. It has three more fields: `clone` is true when the client sent no `have`, `shallow` is true when it asked for a limited depth, and `git_cpu_us` is the processor time of the git programs. The gate of the checkout client needs them. Calls and bytes for each principal or repository are sums over this log.

**No secret in a log.** Four rules:

1. The line is built from a Go struct with exactly the fields named here. There is no field for a URL, header, body, or a client's text.
2. Tokens, passwords and hook tokens have the type `Secret`. Its `String`, `GoString`, `LogValue` and `MarshalJSON` give `[secret]` `[P]`.
3. A path with a token is logged as its pattern, `/hooks/follow/{token}`.
4. Error text from git or a forge goes into `follows.problem`, at most 4 KiB, never into the log.

## When things fail

| Case | Outcome |
|---|---|
| Crash before the move commits | No move, no event, the number is free again |
| Crash after the commit: before, during or after the update of the copy | The event has a number and is hidden. The repair at start sets the copy and shows it |
| A land commits while the git copy is being opened | The copy lacks its objects, and git refuses the ref. The repair writes them and sets the ref |
| The repair of one repository fails | Its events stay hidden and git waits. The server starts, and tries again every minute |
| `git update-ref` fails (disk full, lock file) | The land is done. Its answer waits two seconds, then says so with `copy_behind: true`. Retried every minute; the metric rises |
| Two lands at the same time | One waits for the row lock. Their events have the commit order |
| A consumer handles an event and dies before it stores the position | It gets the event again |
| Server restarts during a long wait | The call ends or breaks. The client calls again with the same position |
| Two servers, and the event is written on the other one | Seen after 500 ms at most |
| A hook is lost, or comes ten times | The timer finds the change. Ten hooks give one or two runs |
| The forge is down | `failing`. Retry with a longer pause. The last state stays readable |
| The forge accepts the connection and stays silent | `git ls-remote` ends after 60 seconds, then as above |
| A removal blocks the repository while a mirror push runs | The push is killed within two seconds. Refs that had arrived are found as `=` later |
| The forge's history changes between `ls-remote` and `fetch` | Staging decides; the next run takes the rest |
| Two runs for one repository | The job's lease allows one. A second job for the same repository (import, follow, mirror or switch) goes back for 5 seconds. If a lease ends too early, the old values in `moveRefs` refuse the later one |
| The switch happens during a run | `moveRefs` finds another mode and refuses |
| A server dies during a switch | Its job is taken again and starts at step 1. Until then the repository takes no lands in phase A or on the way back |
| A mirror push arrives but its answer is lost | The next run sees `=` |

## Security

- Events follow `read` on the repository, checked at every wake-up. A consumer never learns a repository's name through a fork, a rule or a check.
- A follow works with the rights of one person. When this person loses `repo_admin`, the next run stops with reason `denied`.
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
| Release files | A product keeps them in its own store and learns of the tag from the `ref` event. An upload here lives 24 hours unless a changeset or an LFS pointer uses it | Several products that build the same store |
| Description, topics, statistics, notifications, web pages | They belong to a product, which keys them by `repo_id` | |
| Signed tags by the server | People read a signature on a tag as the word of the person who releases. The server's own would only say who asked, and `ref_log` says that already | People who check tags made with `ref_set` |
| Mirror to several places, SSH to the forge, choice of branches | One target is what the switch needs | A real case |
| Purge at once | A person can delete by mistake. Secrets have the removal | A legal duty with a shorter time |
| Traces (OpenTelemetry) | The log and the histograms answer the known questions | Several servers |

## Tests that prove it

Every database test runs on SQLite and on PostgreSQL.

1. **No gap.** Twelve writers on two repositories mix moves, checks and refused moves. Kill the process with SIGKILL twelve times. At the end `COUNT(*) = MAX(event_no) = event_no = event_shown`. A reader that ran the whole time saw no gap and no `ref` event whose ref was not yet in the copy.
2. **Order of the lock.** Hold a second move open while the first is being shown. `event_shown` must be 1.
3. **Crash points.** Create and delete a ref while both events are hidden, and move another one: both are shown. Stop the process before `update-ref`, between its two calls, and before the last transaction. Let the last transaction fail once without a restart. After each, `git for-each-ref` equals `refs`, and the event is shown once. Damage the copy of one repository: the server still starts, and serves the others. Land while the copy is being opened: the event is shown, and a clone has the commit.
4. **Wait.** 200 callers read 400 events that are written at full speed. All get all 400, and no call with `wait_s: 5` returns empty before the last event.
5. **Two servers** on one PostgreSQL. An event written on the first wakes a caller on the second within 600 ms.
6. **Position.** `after` at a hidden number waits and then returns the events that follow. `after` below the oldest event, above the newest, and at a jump after a restore gives `position_lost`. A page before the jump ends exactly there.
7. **Revoked.** Revoke the token during a wait, then land. The caller gets no event.
8. **Follow.** Force push, delete `feat` and create `feat/x`, move a tag, rename the default branch, empty the source. After each run, refs and ids are equal, and in the last case nothing changed here. `land` answers `denied` all the time. Then add a tag on a file to the source: `follow_get` lists it, the next run ends at step 2, and the switch works.
9. **First run** on a repository with one commit of its own: nothing moves, and the ref is named.
10. **Hook during a run** starts a second run.
11. **Mirror.** Push to the forge behind the server's back, then land here. The forge keeps the foreign commit, another branch still arrives, and `follow_get` shows both values. `overwrite` with an old value is refused. Block the repository with `removal_create` during a slow push: the forge gets nothing more, also not from the hourly run. A land with an LFS file arrives with its object.
12. **There and back.** Follow, switch out, land, switch in. All commit ids are the same on both sides, and a commit that existed before has the same native id. Kill the home at each step of both switches: at the end one side writes, never both.
13. **Rules.** For each rule of `ref_set`, the same case through `ref_set` and through `git push` gives the same decision. One case is `git push origin v1:refs/heads/x` with an annotated tag `v1`: refused, and the copy stays current. In the mode `removing`, `ref_set` works, and answers `denied` if the repository was archived before. `ref_set` to a draft from `changeset_create`, and to a commit that a forced push dropped before the weekly repack: a clone has the branch, and `git fsck` is clean. Do the second case again while a repack runs that began before the call.
14. **Tag.** The id of a server-made tag equals that of `git mktag` for the same bytes. `git fsck --strict` passes.
15. **Metrics** pass the parser of `prometheus/common/expfmt`.
16. **Log.** Run the whole suite with known secrets in tokens, credentials, hook URLs and git passwords. Search logs, `/metrics`, error answers and `ps` for each of them, also in base64. Nothing is found.
17. **Repositories.** Restore a deleted repository during a removal: `unavailable`. Delete a public source and let the purge run: its fork still clones. After the purge of a private source, only a caller with a grant on `server` can clone the fork, until `repo_set` with `forked_from: null`; then its owner can. Publish a fork of a private repository as its owner: `denied`, also after the source is purged. Push only `master` to a new repository: a clone has files. Every write to an archived repository is `denied`, also after it was deleted and restored.
18. **Silent forge.** A follow of a server that accepts and stays silent frees its worker after 60 seconds.

## Checked and not checked

Ran on 2026-12-27, on one machine with four processors that also ran other work, so all times are rough. Go 1.27.5, git 2.43.0, PostgreSQL 16.16, `pgx` v5.14.1, `modernc.org/sqlite` v1.64.0.

| Probe | Result |
|---|---|
| Numbers under 12 writers and 12 times SIGKILL, on both databases | No gap in 11 runs of 1,233 to 11,089 events. Killing the PostgreSQL server itself (`immediate` stop) three times: also no gap |
| Showing with the common update (`syncCopy`; a file stood for the ref in the copy) | No event shown too early in 5 runs |
| Showing with one update for each caller | 2 events too early in each of 2 out of 6 runs. |
| `event_shown` without the separate lock | Wrong value, every time in a fixed order of steps. Correct with the lock |
| Wake in the same process | Half within 0.1 ms, all within 0.8 ms |
| `LISTEN` on a second connection | Half within 0.09 ms, all within 8.3 ms |
| Poll every 500 ms | Half within 258 ms, all within 497 ms. One poll for 100 repositories 0.14 ms, for 10,000 of 100,000 14 ms |
| Event transactions a second | PostgreSQL, 32 repositories: 2,828; with `NOTIFY` 1,631; one repository 663. SQLite with full sync: 1,338 |
| The `events` call as described, on SQLite | Tests 4 and 6, the equal share and `not_found` pass. A position at a hidden number waits and then gets the event |
| The webhook program as shown | 40 events in order, 47 requests, all signatures good. A target that answered 307 did not get the body sent on |
| Follow with real git over local paths | The six cases of test 8 end with equal refs and ids. There was no native store: git refs stood for `refs`, and the refusal of `land` was not tried |
| Mirror with real git over HTTP | Create, move, delete, tag; a foreign push stays; `=` for a repeated push; the lease with the seen value works; the password is in no process list |
| `schema.sql` with the column `follows.skipped`, each `UPDATE` in this file, `appendEvent` under `FOR NO KEY UPDATE`, the queries for `ref_log`, `stored_bytes` and an open removal | Same results on PostgreSQL 16.16 and SQLite 3.55.0. A finish with an old lease changes no row |
| `git update-ref --stdin` with a tag object as a branch, and with a deletion that has an empty old value | Exit code 128, and no ref of the transaction is written |
| A branch on a commit that the copy lacks: never written, or dropped 3 days ago and then gone with the weekly repack | Exit code 128, "trying to write ref … with nonexistent object" |
| The same pack given twice to `git index-pack --stdin`, the first one 3 days old | Exit code 0, and the file keeps its old time. In the middle of a weekly repack, with the branch set to its commit right after: the repack deleted the pack, and the branch was broken. A pack with other bytes for the same commit stayed |
| A weekly repack with a new commit on top of one that is 3 days old, no ref on either | Both stay, with all their objects |
| `git ls-remote` with tags on trees | It shows ids and no types |
| Clone of a repository whose `HEAD` names a branch that does not exist | "remote HEAD refers to nonexistent ref", and no files |
| Low-speed limits, against a server that thinks for 35 s before it sends a pack or answers a push | 1,000 bytes/s over 15 s: clone and push end with "Operation too slow". The push also with 1 byte/s. Over 45 s: both work |
| Tag bytes, length of names, collation, `--dry-run` | As stated above |
| Metrics text and the `Secret` type | Parsed by `expfmt` v0.72.0; the secret did not appear in any format |

Read on 2026-12-27: [NOTIFY](https://www.postgresql.org/docs/current/sql-notify.html) (version 19; it says nothing about locks at commit), [Read Committed](https://www.postgresql.org/docs/current/transaction-iso.html) (an update "does not see effects of those commands on other rows"), [git push](https://git-scm.com/docs/git-push), [nginx proxy_read_timeout](https://nginx.org/en/docs/http/ngx_http_proxy_module.html), [Prometheus text format](https://prometheus.io/docs/instrumenting/exposition_formats/), [Standard Webhooks](https://raw.githubusercontent.com/standard-webhooks/standard-webhooks/main/spec/standard-webhooks.md), [GitHub on webhooks](https://docs.github.com/en/webhooks/using-webhooks/best-practices-for-using-webhooks), [GitLab pull mirrors](https://docs.gitlab.com/user/project/repository/mirror/pull/) (every 30 minutes; it does not follow deletions).

Not checked: the missing objects and the maintenance lock in the code of the server; a real GitHub or GitLab on either side, and their limits on a `git ls-remote` every minute; the whole follow or mirror job in code; the switch; the LFS step of both; the time limits against a real forge; the encryption; the rules for a first push, archives and forks, which are text only; two real servers; `NOTIFY` on PostgreSQL 19; the thresholds for step 6; how long a forge shows commits that were pushed away.

**Built (2026-12-29):** `repo_rename`, `repo_set`, `repo_delete`, `repo_restore` and `repo_fork` as server code, tested on both databases on one machine. So "text only" above no longer holds for archives and forks.

**Built (2026-12-29):** follows that go out, the job `mirror`, `follow_switch` in both directions with its job, `tal follow`, the upload of LFS objects, and `tal_follows` and `tal_follow_oldest_seconds`, tested on both databases on one machine. The forge was a stock `git` served over HTTP by the tests, and a fake LFS server. A home was really killed at three points of each switch. A removal killed a running mirror push.

Not run: a real GitHub, GitLab or other forge or LFS server; `tal follow start` and `switch` to their end against a forge (the program trusts only the certificates of the machine; they ran against a fake API server); two real server processes (one test moves a follow and a mirror to a new home inside one process); the value of `tal_follow_oldest_seconds`. LFS objects are uploaded one at a time.
