package store

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// The path query of history and blame uses its index, on an empty and on a full
// database (reading.md, test 12).
func TestPathPlan(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "plan")
		plan := func() string {
			var out strings.Builder
			must(t, s.inTx(func(tx *sql.Tx) error {
				out.Reset()
				explain := "EXPLAIN QUERY PLAN "
				if s.db.Postgres() {
					explain = "EXPLAIN "
					// Without this a table of a few rows is read in full.
					if _, err := tx.ExecContext(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
						return err
					}
				}
				rows, err := tx.QueryContext(ctx, explain+pathRows, pool[:], []byte("a"), []byte("a/"), []byte("a0"), 10)
				if err != nil {
					return err
				}
				defer rows.Close()
				cols, err := rows.Columns()
				if err != nil {
					return err
				}
				for rows.Next() {
					values := make([]any, len(cols))
					for i := range values {
						values[i] = new(sql.NullString)
					}
					if err := rows.Scan(values...); err != nil {
						return err
					}
					out.WriteString(values[len(values)-1].(*sql.NullString).String + "\n")
				}
				return rows.Err()
			}))
			return out.String()
		}
		check := func(when string) {
			if p := plan(); !strings.Contains(p, "changeset_files_by_path") {
				t.Errorf("%s:\n%s", when, p)
			}
		}
		check("empty")
		var parents []format.ID
		for i := range 20 {
			files := map[string]string{}
			for j := range 20 {
				files[fmt.Sprintf("a/%d-%d", i, j)] = "x\n"
			}
			parents = []format.ID{commit(t, s, repo, "more\n", files, parents...)}
		}
		check("full")
		exec(t, s, "ANALYZE")
		check("analyzed")
	})
}
