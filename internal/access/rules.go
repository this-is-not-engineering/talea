package access

import (
	"bytes"
	"context"
	"database/sql"
	"slices"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// Step is one changeset on the first-parent chain, with the paths of its rows
// in changeset_files.
type Step struct {
	Changeset format.ID
	Paths     [][]byte
}

// Refusal names the first refused path, its changeset, and the groups that may
// write there. Groups is empty if a scope of the token refused.
type Refusal struct {
	Changeset format.ID
	Path      []byte
	Groups    []string
}

// FoldPath gives the form in which paths are compared: case folded and in NFC,
// because SRC/x and src/x are one file on macOS and Windows. A name that is not
// UTF-8 stays as it is.
func FoldPath(path []byte) []byte {
	parts := bytes.Split(path, []byte{'/'})
	fold := cases.Fold()
	for i, p := range parts {
		if utf8.Valid(p) {
			parts[i] = norm.NFC.Bytes(fold.Bytes(norm.NFD.Bytes(p)))
		}
	}
	return bytes.Join(parts, []byte{'/'})
}

// Protected tells whether a row of ref_rules or path_rules matches the ref.
func Protected(ctx context.Context, tx *sql.Tx, repo format.RowID, ref string) (bool, error) {
	patterns, err := query(ctx, tx, func(r *sql.Rows) (s string, err error) {
		err = r.Scan(&s)
		return
	}, `SELECT pattern FROM ref_rules WHERE repo_id = $1 UNION SELECT pattern FROM path_rules WHERE repo_id = $1`, repo[:])
	return matchAny(patterns, ref), err
}

type pathRule struct {
	pattern string
	path    []byte // folded
	holder  format.RowID
	name    string
}

// PathsAllowed is step 8 of "The check in moveRefs", for a protected ref. Nil,
// nil: allowed. created is true when the ref does not exist yet.
func PathsAllowed(ctx context.Context, tx *sql.Tx, c *Caller, r *Repo, ref string, created bool,
	steps []Step) (*Refusal, error) {
	if c == nil || c.Anonymous {
		return &Refusal{}, nil
	}
	rules, err := query(ctx, tx, func(rows *sql.Rows) (x pathRule, err error) {
		var holder []byte
		err = rows.Scan(&x.pattern, &x.path, &holder, &x.name)
		x.path, x.holder = FoldPath(x.path), rowID(holder)
		return
	}, `SELECT x.pattern, x.path, x.principal_id, p.name FROM path_rules x
		JOIN principals p ON p.principal_id = x.principal_id WHERE x.repo_id = $1 ORDER BY p.name`, r.ID[:])
	if err != nil {
		return nil, err
	}
	rules = slices.DeleteFunc(rules, func(x pathRule) bool { return !Match(x.pattern, ref) })

	mine, err := query(ctx, tx, func(rows *sql.Rows) (id format.RowID, err error) {
		var b []byte
		err = rows.Scan(&b)
		return rowID(b), err
	}, `SELECT m.group_id FROM group_members m JOIN principals g ON g.principal_id = m.group_id
		WHERE m.principal_id = $1 AND g.disabled_at IS NULL`, c.For[:])
	if err != nil {
		return nil, err
	}
	mine = append(mine, c.For)

	// refusedBy gives the groups of the first pattern whose rows do not allow the path.
	refusedBy := func(path []byte) []string {
		folded := FoldPath(path)
		longest := map[string]int{}
		for _, x := range rules {
			if under(folded, x.path) {
				longest[x.pattern] = max(longest[x.pattern], len(x.path))
			}
		}
		allowed := map[string]bool{}
		for _, x := range rules {
			if n, ok := longest[x.pattern]; ok && len(x.path) == n && under(folded, x.path) && slices.Contains(mine, x.holder) {
				allowed[x.pattern] = true
			}
		}
		var groups []string
		for _, x := range rules { // every pattern must agree
			if n, ok := longest[x.pattern]; ok && !allowed[x.pattern] && len(x.path) == n && under(folded, x.path) {
				groups = append(groups, x.name)
			}
		}
		slices.Sort(groups)
		return slices.Compact(groups)
	}

	changed := slices.ContainsFunc(steps, func(s Step) bool { return len(s.Paths) > 0 })
	if created || !changed {
		if groups := refusedBy(nil); groups != nil {
			return &Refusal{Path: []byte{}, Groups: groups}, nil
		}
	}
	places := repoPlaces(r)
	for _, s := range steps {
		for _, path := range s.Paths {
			if groups := refusedBy(path); groups != nil {
				return &Refusal{Changeset: s.Changeset, Path: path, Groups: groups}, nil
			}
			if !layersAllow(c.Layers, places, Ask{Right: "land", Arg: ref, Path: &path}) {
				return &Refusal{Changeset: s.Changeset, Path: path}, nil
			}
		}
	}
	return nil, nil
}
