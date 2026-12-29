package taltest

import "testing"

func TestTooOld(t *testing.T) {
	for out, old := range map[string]bool{
		"git version 2.43.0\n":       false,
		"git version 2.56.1.windows": false,
		"git version 3.0.0-rc1":      false,
		"git version 2.42.9":         true,
		"git version 1.99.0":         true,
		"something else":             true,
		"":                           true,
	} {
		if tooOld(out) != old {
			t.Errorf("tooOld(%q) = %v", out, !old)
		}
	}
}
