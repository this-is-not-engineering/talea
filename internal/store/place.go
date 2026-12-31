package store

// The operations server_list and repo_place (servers.md, "Operations").

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const mostReadCopies = 5

// ErrNotLive says that repo_place names no server that could be the home.
var ErrNotLive = fmt.Errorf("%w: no live server has this name", db.ErrUnavailable)

// ServerListInput is the input of server_list.
type ServerListInput struct{}

// ServerInfo is one row of servers.
type ServerInfo struct {
	Name      string `json:"name"`
	Addr      string `json:"addr"`
	Release   int64  `json:"release"`
	Live      bool   `json:"live"`
	DiskFree  int64  `json:"disk_free"`
	Homes     int64  `json:"homes"`
	Copies    int64  `json:"copies"`
	StartedAt int64  `json:"started_at"`
}

// ServerListOutput is the answer of server_list.
type ServerListOutput struct {
	Servers []ServerInfo `json:"servers"`
}

// ServerList is the operation server_list: also the processes that ended, for as
// long as their rows stay.
func (s *Store) ServerList(ctx context.Context, c *access.Caller, _ ServerListInput) (ServerListOutput, error) {
	var out ServerListOutput
	err := s.view(ctx, func(tx *sql.Tx) error {
		if err := access.RequireServerAdmin(ctx, tx, c); err != nil {
			return err
		}
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		// SQLite has one server and never reads its lease: the newest row is it.
		live := `lease_until > $1`
		if !s.db.Postgres() {
			live = `started_at = (SELECT max(started_at) FROM servers) AND $1 > 0`
		}
		out.Servers = []ServerInfo{}
		return each(ctx, tx, func(rows *sql.Rows) error {
			var v ServerInfo
			err := rows.Scan(&v.Name, &v.Addr, &v.Release, &v.Live, &v.DiskFree, &v.Homes, &v.Copies, &v.StartedAt)
			out.Servers = append(out.Servers, v)
			return err
		}, `SELECT name, addr, release, `+live+`, disk_free,
			(SELECT count(*) FROM homes h WHERE h.server_id = servers.server_id),
			(SELECT count(*) FROM copies c WHERE c.server_id = servers.server_id), started_at
			FROM servers ORDER BY name, started_at`, t)
	})
	return out, err
}

// RepoPlaceInput is the input of repo_place.
type RepoPlaceInput struct {
	Repo       string `json:"repo"`
	Home       string `json:"home,omitempty" jsonschema:"the name of the server that shall be the home"`
	ReadCopies *int64 `json:"read_copies,omitempty" jsonschema:"0 to 5"`
}

// RepoPlaceOutput is where a repository is now.
type RepoPlaceOutput struct {
	Home       string   `json:"home"` // a server name; empty: nobody
	Epoch      int64    `json:"epoch"`
	Copies     []string `json:"copies"` // the servers with a read copy
	SnapshotAt int64    `json:"snapshot_at,omitempty"`
}

// RepoPlace is the operation repo_place. A new home is only asked for here: the
// present one makes a snapshot and gives the repository away, as the job
// snapshot.
func (s *Store) RepoPlace(ctx context.Context, c *access.Caller, in RepoPlaceInput) (RepoPlaceOutput, error) {
	var out RepoPlaceOutput
	if n := in.ReadCopies; n != nil && (*n < 0 || *n > mostReadCopies) {
		return out, fmt.Errorf("%w: read_copies is 0 to %d", format.ErrInvalid, mostReadCopies)
	}
	err := s.update(ctx, func(tx *sql.Tx) error {
		if err := access.RequireServerAdmin(ctx, tx, c); err != nil {
			return err
		}
		r, err := FindRepo(ctx, tx, in.Repo)
		if err != nil {
			return err
		}
		repo := r.Access.ID
		if in.ReadCopies != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE homes SET read_copies = $1 WHERE repo_id = $2`, *in.ReadCopies, repo[:]); err != nil {
				return err
			}
		}
		if in.Home != "" {
			if err := s.wishHome(ctx, tx, repo, in.Home); err != nil {
				return err
			}
		}
		if in.Home != "" || in.ReadCopies != nil {
			if err := access.Record(ctx, tx, c, repo, "repo_place", in); err != nil {
				return err
			}
		}
		out = RepoPlaceOutput{Copies: []string{}}
		var home sql.NullString
		var at sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT s.name, h.epoch,
				(SELECT max(created_at) FROM snapshots n WHERE n.repo_id = h.repo_id AND n.kind = 'copy')
			FROM homes h LEFT JOIN servers s ON s.server_id = h.server_id WHERE h.repo_id = $1`, repo[:]).
			Scan(&home, &out.Epoch, &at); err != nil {
			return err
		}
		out.Home, out.SnapshotAt = home.String, at.Int64
		return nil
	})
	if err != nil {
		return RepoPlaceOutput{}, err
	}
	return out, nil
}

// wishHome writes the live server of this name into the job snapshot and makes
// it due. The present home as the wish changes nothing.
func (s *Store) wishHome(ctx context.Context, tx *sql.Tx, repo format.RowID, name string) error {
	t, err := s.clock(ctx, tx)
	if err != nil {
		return err
	}
	var to []byte
	if isText(name) {
		// SQLite never reads a lease.
		live := ` AND lease_until > $2`
		if !s.db.Postgres() {
			live = ` AND $2 > 0`
		}
		err = tx.QueryRowContext(ctx, `SELECT server_id FROM servers WHERE name = $1`+live+`
			ORDER BY started_at DESC LIMIT 1`, name, t).Scan(&to)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if to == nil {
		return ErrNotLive
	}
	var here sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT s.name FROM homes h LEFT JOIN servers s ON s.server_id = h.server_id
		WHERE h.repo_id = $1`, repo[:]).Scan(&here); err != nil || here.String == name {
		return err
	}
	id := format.RowID(to)
	wish, err := json.Marshal(SnapshotWork{&id})
	if err != nil {
		return err
	}
	key := "snapshot/" + repo.String()
	if err := s.AddJob(ctx, tx, key, "snapshot", repo, struct{}{}, 0); err != nil {
		return err
	}
	// Due now, also while it runs: endJob keeps a run_after set during a run.
	_, err = tx.ExecContext(ctx, `UPDATE jobs SET payload = $1, run_after = $2 WHERE job_key = $3`, string(wish), t, key)
	return err
}
