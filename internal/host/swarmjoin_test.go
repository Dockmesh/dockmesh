package host

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// The handler tells a refused join, a join without an answer and other
// failures apart by their sentinel, so scrubbing must keep it.
func TestScrubbedJoinErrorKeepsTheSentinel(t *testing.T) {
	tok := "SWMTKN-1-abc-def"
	cases := []struct {
		err      error
		sentinel error
	}{
		{ErrJoinUnknown, ErrJoinUnknown},
		{fmt.Errorf("%w: bad token %s", agents.ErrSwarmWriteRefused, tok), agents.ErrSwarmWriteRefused},
		{errors.New("join swarm: rpc error " + tok), nil},
	}
	for _, c := range cases {
		got := scrubbedJoinError(c.err)
		if strings.Contains(got.Error(), "SWMTKN") {
			t.Fatalf("token kept: %v", got)
		}
		if c.sentinel != nil && !errors.Is(got, c.sentinel) {
			t.Fatalf("%v lost %v", got, c.sentinel)
		}
		if c.sentinel == nil && (errors.Is(got, agents.ErrSwarmWriteRefused) || errors.Is(got, ErrJoinUnknown)) {
			t.Fatalf("%v gained a sentinel", got)
		}
	}
}
