package store

import (
	"slices"
	"testing"
)

// Columns of type TEXT with values from a fixed set, ids or names of files that
// this server made, or the configuration of the operator.
var noFreeText = []string{"access_changes.operation", "checks.state", "contents.file_name", "emails.proven_by",
	"events.kind", "follows.direction", "follows.state", "git_ids.kind", "grants.right_name", "grants.scope", "imports.state",
	"jobs.job_key", "jobs.kind", "limits.name", "origins.via", "principals.kind", "ref_moves.via",
	"removal_repos.old_mode", "removal_repos.state", "removal_rewrites.kind", "removal_targets.kind",
	"removals.phase", "removals.state", "repos.mode", "repos.visibility", "retired_git_ids.kind", "rewrites.how",
	"servers.addr", "servers.name", "signing_keys.public_key", "snapshots.files", "snapshots.kind", "trusts.issuer"}

// A new TEXT column has to say whether a removal cleans it (removal.md, "Text
// columns").
func TestEveryTextColumnIsAccountedFor(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		q := `SELECT m.name||'.'||p.name FROM sqlite_master m, pragma_table_info(m.name) p
			WHERE m.type='table' AND upper(p.type)='TEXT'`
		if s.db.Postgres() {
			q = `SELECT table_name||'.'||column_name FROM information_schema.columns
				WHERE table_schema=current_schema() AND data_type='text'`
		}
		rows, err := s.db.Read.QueryContext(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		known := append(slices.Clone(reportedColumns), noFreeText...)
		for _, c := range exchangedColumns {
			known = append(known, c.table+"."+c.column)
		}
		seen := map[string]bool{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			seen[name] = true
			if !slices.Contains(known, name) {
				t.Errorf("%s is in none of the three lists", name)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for _, name := range known {
			// path_rules.path holds bytes; git_ids.kind is TEXT on PostgreSQL only.
			if !seen[name] && name != "path_rules.path" && name != "git_ids.kind" {
				t.Errorf("%s is listed and the schema has no such TEXT column", name)
			}
		}
	})
}
