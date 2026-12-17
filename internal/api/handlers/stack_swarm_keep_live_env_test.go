package handlers

import (
	"testing"

	"github.com/dockmesh/dockmesh/internal/envfile"
)

// Keep-live must not set a variable the user disabled again.
func TestEnvNamesCountsDisabled(t *testing.T) {
	got := envNames("A=1\nexport B=2\n" + envfile.DisabledPrefix + "PW=x\n# C=3\n")
	for _, k := range []string{"A", "B", "PW"} {
		if !got[k] {
			t.Errorf("%s missing: %v", k, got)
		}
	}
	if got["C"] {
		t.Errorf("a plain comment counted: %v", got)
	}
}
