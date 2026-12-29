package access

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Init is the part of `tal admin init` that writes accounts: it makes the
// person, if it is missing, gives it server_admin and returns one token for 90
// days. It works again later, for an operator who lost access.
func Init(ctx context.Context, tx *sql.Tx, name, display string) (string, error) {
	if !nameForm.MatchString(name) || strings.Contains(name, ".") {
		return "", invalid("not a name of a person: %q", name)
	}
	a, err := accountByName(ctx, tx, name)
	switch {
	case errors.Is(err, ErrNotFound):
		if err := checkDisplay(display); err != nil {
			return "", err
		}
		if err := free(ctx, tx, name); err != nil {
			return "", err
		}
		if a, err = insertAccount(ctx, tx, none, "person", name, display, none); err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	case a.kind != "person":
		return "", invalid("%q is not a person", name)
	}
	if err := exec(ctx, tx, `UPDATE principals SET disabled_at = NULL WHERE principal_id = $1`, a.id[:]); err != nil {
		return "", err
	}
	if err := insertGrant(ctx, tx, a.id, "server", "server_admin", "", a.id, nil); err != nil {
		return "", err
	}
	scope := []ScopeItem{{In: []string{"server"}, Rights: []string{"server_admin", "credentials"}}}
	t, err := insertToken(ctx, tx, a.id, none, scope, "admin init", a.id, time.Now().Add(serviceLife))
	if err != nil {
		return "", err
	}
	c := &Caller{Principal: a.id, TokenID: t.ID}
	return t.Token, Record(ctx, tx, c, none, "admin_init", map[string]string{"name": name})
}
