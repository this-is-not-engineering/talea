package api

import (
	"strings"
	"testing"
)

// check_set and claim take at most 1 MiB (checks.md, "Security"), and no caller
// without a token.
func TestCheckCallsRefused(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		big := `{"name":"test","minutes":1,"pad":"` + strings.Repeat("a", checkBody) + `"}`
		for _, op := range []string{"claim", "check_set"} {
			if a := e.v1(e.ana, op, big); a.status != 413 || !strings.Contains(a.body, `"too_large"`) {
				t.Errorf("%s with a large body: %d %s", op, a.status, a.body)
			}
			if a := e.v1("", op, `{}`); a.status != 401 {
				t.Errorf("%s without a token: %d %s", op, a.status, a.body)
			}
		}
		if a := e.v1(e.ana, "check_set", `{"repo":"ana/none","changeset_id":"`+strings.Repeat("0", 64)+
			`","name":"test","state":"pass"}`); a.status != 404 {
			t.Errorf("check_set on no repository: %d %s", a.status, a.body)
		}
	})
}
