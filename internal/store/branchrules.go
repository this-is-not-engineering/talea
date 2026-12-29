package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// rule_set and rule_list: the rules of branches and tags (access.md,
// "Branch rules"). The rules of the rows are in rules.go.

var checkName = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,99}$`)

// BranchRule is one row of ref_rules or path_rules: Protect, Check, or Path with
// Principal.
type BranchRule struct {
	Ref       string  `json:"ref"`
	Protect   bool    `json:"protect,omitempty"`
	Check     string  `json:"check,omitempty"`
	OnResult  bool    `json:"on_result,omitempty"`
	Path      *string `json:"path,omitempty"` // "": the whole tree
	Principal string  `json:"principal,omitempty"`
}

// RuleSetInput is the input of rule_set.
type RuleSetInput struct {
	Repo string `json:"repo"`
	BranchRule
	Remove bool `json:"remove,omitempty"`
}

// RuleSetOutput is the output of rule_set.
type RuleSetOutput struct {
	BranchRule
	Branches []string `json:"branches"` // those that the pattern of the rule matches now
}

// checkRule refuses a pattern, a check name or a path that nothing could match.
func checkRule(r BranchRule) error {
	invalid := func(message string, args ...any) error {
		return fmt.Errorf("%w: "+message, append([]any{format.ErrInvalid}, args...)...)
	}
	// A pattern that ends in * is good if a ref name can begin like it.
	prefix, wild := strings.CutSuffix(r.Ref, "*")
	switch {
	case !wild:
		if err := format.CheckRefName(r.Ref); err != nil {
			return err
		}
	case format.CheckRefName(prefix+"x") == nil:
	case strings.HasPrefix(prefix, "refs/") && (strings.HasPrefix("refs/heads/", prefix) || strings.HasPrefix("refs/tags/", prefix)):
	default:
		return invalid("%q matches no ref", r.Ref)
	}
	kinds := 0
	for _, set := range []bool{r.Protect, r.Check != "", r.Path != nil || r.Principal != ""} {
		if set {
			kinds++
		}
	}
	switch {
	case kinds != 1:
		return invalid("give one of protect, check, or path with principal")
	case r.OnResult && r.Check == "":
		return invalid("on_result belongs to a check")
	case r.Check != "" && !checkName.MatchString(r.Check):
		return invalid("%q is not the name of a check", r.Check)
	case (r.Path == nil) != (r.Principal == ""):
		return invalid("path and principal come together")
	case r.Path != nil && *r.Path != "":
		p := []byte(*r.Path)
		if format.CheckPath(p, format.ModeDir) != nil {
			return format.CheckPath(p, format.ModeFile)
		}
	}
	return nil
}

// RuleSet is the operation rule_set.
func (s *Store) RuleSet(ctx context.Context, c *access.Caller, in RuleSetInput) (out RuleSetOutput, err error) {
	if err := checkRule(in.BranchRule); err != nil {
		return out, err
	}
	var repo format.RowID
	changed := false
	err = s.update(ctx, func(tx *sql.Tx) error {
		out, changed = RuleSetOutput{BranchRule: in.BranchRule, Branches: []string{}}, false
		r, err := findRepo(ctx, tx, in.Repo)
		if err != nil {
			return err
		}
		repo = r.Access.ID
		// The lock that moveRefs takes too: a rule is before or after a land.
		if s.db.Postgres() {
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR NO KEY UPDATE`, repo[:]); err != nil {
				return err
			}
		}
		if r.Mode == "deleted" || r.Mode == "purging" {
			return noRepo()
		}
		if err := access.Require(ctx, tx, c, access.Ask{Right: "repo_admin"}, &r.Access, r.Name); err != nil {
			return err
		}
		change, err := writeRule(ctx, tx, c, repo, in)
		if err != nil {
			return err
		}
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var name string
			err := rows.Scan(&name)
			if err == nil && access.Match(in.Ref, name) {
				out.Branches = append(out.Branches, name)
			}
			return err
		}, `SELECT name FROM refs WHERE repo_id=$1 AND name>'refs/heads/' AND name<'refs/heads0' ORDER BY name`, repo[:]); err != nil {
			return err
		}
		if change == "" {
			return nil
		}
		changed = true
		if err := access.Record(ctx, tx, c, repo, "rule_set", in); err != nil {
			return err
		}
		what := "ref_rule"
		if in.Path != nil {
			what = "path_rule"
		}
		_, err = s.AppendEvent(ctx, tx, repo, "rule", nil, &c.Principal, map[string]string{"what": what, "change": change})
		return err
	})
	if err != nil {
		return RuleSetOutput{}, err
	}
	if changed {
		s.Wake(repo)
	}
	return out, nil
}

// writeRule changes the row. change is the word of the event; "": the row was
// so already.
func writeRule(ctx context.Context, tx *sql.Tx, c *access.Caller, repo format.RowID, in RuleSetInput) (change string, err error) {
	var table, where string
	args := []any{repo[:], in.Ref}
	if in.Path == nil {
		table, where = "ref_rules", `repo_id=$1 AND pattern=$2 AND check_name=$3`
		args = append(args, in.Check)
	} else {
		var principal []byte
		var kind string
		err := tx.QueryRowContext(ctx, `SELECT principal_id, kind FROM principals WHERE name=$1`,
			strings.ToLower(in.Principal)).Scan(&principal, &kind)
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w: no such account", access.ErrNotFound)
		}
		if err != nil {
			return "", err
		}
		if kind != "person" && kind != "service" && kind != "group" {
			return "", fmt.Errorf("%w: a path rule names a person, a service or a group", format.ErrInvalid)
		}
		table, where = "path_rules", `repo_id=$1 AND pattern=$2 AND path=$3 AND principal_id=$4`
		args = append(args, []byte(*in.Path), principal)
	}
	var onResult int64
	if in.OnResult {
		onResult = 1
	}
	column := "0"
	if in.Path == nil {
		column = "on_result"
	}
	var was int64
	err = tx.QueryRowContext(ctx, `SELECT `+column+` FROM `+table+` WHERE `+where, args...).Scan(&was)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	switch {
	case in.Remove && !exists:
		return "", fmt.Errorf("%w: no such rule", access.ErrNotFound)
	case in.Remove:
		change, err = "deleted", nil
		_, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+where, args...)
	case exists && (in.Path != nil || was == onResult):
		return "", nil
	case exists:
		change = "changed"
		_, err = tx.ExecContext(ctx, `UPDATE ref_rules SET on_result=$4 WHERE `+where, append(args, onResult)...)
	case in.Path == nil:
		change = "created"
		_, err = tx.ExecContext(ctx, `INSERT INTO ref_rules (repo_id, pattern, check_name, on_result, created_by, created_at)
			VALUES ($1,$2,$3,$4,$5,$6)`, append(args, onResult, c.Principal[:], now())...)
	default:
		change = "created"
		_, err = tx.ExecContext(ctx, `INSERT INTO path_rules (repo_id, pattern, path, principal_id, created_by, created_at)
			VALUES ($1,$2,$3,$4,$5,$6)`, append(args, c.Principal[:], now())...)
	}
	return change, err
}

// RuleList is the operation rule_list, in the order of the patterns.
func (s *Store) RuleList(ctx context.Context, c *access.Caller, repo string) (rules []BranchRule, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		r, err := opened(ctx, tx, c, repo)
		if err != nil {
			return err
		}
		rules = []BranchRule{}
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var rule BranchRule
			var onResult int64
			err := rows.Scan(&rule.Ref, &rule.Check, &onResult)
			rule.Protect, rule.OnResult = rule.Check == "", onResult != 0
			rules = append(rules, rule)
			return err
		}, `SELECT pattern, check_name, on_result FROM ref_rules WHERE repo_id=$1 ORDER BY pattern, check_name`, r.Access.ID[:]); err != nil {
			return err
		}
		return each(ctx, tx, func(rows *sql.Rows) error {
			var rule BranchRule
			var path []byte
			err := rows.Scan(&rule.Ref, &path, &rule.Principal)
			p := string(path)
			rule.Path = &p
			rules = append(rules, rule)
			return err
		}, `SELECT r.pattern, r.path, p.name FROM path_rules r JOIN principals p ON p.principal_id=r.principal_id
			WHERE r.repo_id=$1 ORDER BY r.pattern, r.path, p.name`, r.Access.ID[:])
	})
	if err != nil {
		return nil, err
	}
	return rules, nil
}
