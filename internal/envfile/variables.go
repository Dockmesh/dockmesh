package envfile

import (
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
)

const variableMark = "\x00var\x00"

// UsingVariables lists the keys of a .env whose value docker compose's
// rules fill in from a ${...}, in any syntax compose accepts. Call it only
// after ReadCompose read s, which refuses input too costly to parse.
func UsingVariables(s string) map[string]bool {
	vars, err := dotenv.UnmarshalWithLookup(s, func(string) (string, bool) { return variableMark, true })
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for k, v := range vars {
		if strings.Contains(v, variableMark) {
			out[k] = true
		}
	}
	return out
}
