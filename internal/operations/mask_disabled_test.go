package operations

import (
	"slices"
	"testing"

	"github.com/dockmesh/dockmesh/internal/envfile"
)

// A disabled value is still masked in operation output.
func TestEnvValuesIncludesDisabled(t *testing.T) {
	got := EnvValues("A=1\n" + envfile.DisabledPrefix + "PW=\"hunter2\"\n# note\n")
	if !slices.Equal(got, []string{"1", "hunter2"}) {
		t.Errorf("values %v", got)
	}
}
