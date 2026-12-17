// Package envfile reads a stack's .env, the legacy way or with docker
// compose's rules, and carries the global variables next to it.
package envfile

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
)

// Reading is how the variables of a stack's .env are read for ${VAR} in
// its compose file.
type Reading string

const (
	// Compose follows docker compose: quotes, comments, escapes, export
	// and ${VAR} inside values.
	Compose Reading = "compose"
	// Legacy takes everything after the first = literally.
	Legacy Reading = "legacy"
)

// ParseReading accepts the names of the readings.
func ParseReading(s string) (Reading, error) {
	switch r := Reading(s); r {
	case Compose, Legacy:
		return r, nil
	}
	return "", fmt.Errorf("unknown .env reading %q; use %s or %s", s, Compose, Legacy)
}

// ErrUnreadable doesn't repeat the parser's error, which can quote a value.
var ErrUnreadable = errors.New("the stack's .env can't be read with docker compose's rules; check the quotes and ${...} on every line")

// The text a deploy hands to a host puts the global variables in front of
// the stack's .env, after a line with their length in bytes and before a
// line of its own, so the host can keep them out of env_file: .env
// whatever the values hold. Hosts that don't know the lines skip them as
// comments and read the whole text as before.
const (
	globalsStart = "#dockmesh:globals "
	stackStart   = "#dockmesh:stack\n"
)

// WithGlobals puts globals, in KEY=VALUE form, in front of stackEnv.
func WithGlobals(globals []string, stackEnv string) string {
	if len(globals) == 0 && !strings.HasPrefix(stackEnv, globalsStart) {
		return stackEnv
	}
	var block strings.Builder
	for _, kv := range globals {
		block.WriteString(kv + "\n")
	}
	return globalsStart + strconv.Itoa(block.Len()) + "\n" + block.String() + stackStart + stackEnv
}

// split undoes WithGlobals. Text without the lines is the stack's own .env.
func split(s string) (globals, stackEnv string) {
	rest, ok := strings.CutPrefix(s, globalsStart)
	if !ok {
		return "", s
	}
	size, rest, ok := strings.Cut(rest, "\n")
	n, err := strconv.Atoi(size)
	if !ok || err != nil || n < 0 || n > len(rest) {
		return "", s
	}
	stack, ok := strings.CutPrefix(rest[n:], stackStart)
	if !ok {
		return "", s
	}
	return rest[:n], stack
}

// StackOnly is the stack's own .env out of a text from WithGlobals; it is
// what env_file: .env reads.
func StackOnly(s string) string {
	_, stack := split(s)
	return stack
}

// Interpolation is the KEY=VALUE list ${VAR} in the compose file is
// resolved with: the globals, then the stack's .env read with r, so a
// stack key wins.
func Interpolation(s string, r Reading) ([]string, error) {
	globals, stack := split(s)
	out := ParseLegacy(globals)
	if r != Compose {
		return append(out, ParseLegacy(stack)...), nil
	}
	known := map[string]string{}
	for _, kv := range out {
		k, v, _ := strings.Cut(kv, "=")
		known[k] = v
	}
	vars, err := ReadCompose(stack, known)
	if err != nil {
		return nil, err
	}
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		out = append(out, k+"="+vars[k])
	}
	return out, nil
}

// DisabledPrefix starts the line of a variable the user disabled: a comment
// to every reading, so the value is kept but neither passed on nor used
// for ${VAR}.
const DisabledPrefix = "#dockmesh:disabled "

// Enabled returns the KEY=value text of a disabled line, trimmed and
// without "export ", and whether line was one.
func Enabled(line string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), DisabledPrefix)
	if !ok {
		return line, false
	}
	return strings.TrimPrefix(strings.TrimSpace(rest), "export "), true
}

// ParseLegacy is the legacy reading: comment and blank lines are skipped
// and everything after the first = is the value, quotes and $ included.
func ParseLegacy(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// maxVarsPerLine bounds the ${ on one line: compose-go scans the rest of
// the line again for each of them, so many cost time quadratic in its
// length, nested or side by side.
const maxVarsPerLine = 64

func tooManyVars(s string) bool {
	for line := range strings.Lines(s) {
		if strings.Count(line, "${") > maxVarsPerLine {
			return true
		}
	}
	return false
}

// Values reads a .env the way the reading r does.
func Values(s string, r Reading) (map[string]string, error) {
	if r == Compose {
		return ReadCompose(s, nil)
	}
	out := map[string]string{}
	for _, kv := range ParseLegacy(s) {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out, nil
}

// ReadCompose reads a .env as docker compose does; ${VAR} in a value may
// name an earlier line or one of known.
func ReadCompose(s string, known map[string]string) (map[string]string, error) {
	if tooManyVars(s) {
		return nil, ErrUnreadable
	}
	vars, err := dotenv.UnmarshalWithLookup(s, func(k string) (string, bool) {
		v, ok := known[k]
		return v, ok
	})
	if err != nil {
		return nil, ErrUnreadable
	}
	return vars, nil
}

// Diff lists the keys of a .env whose value differs between the legacy and
// the compose reading, including keys only one of them has. unreadable is
// set when compose's rules can't read the file at all; keys then lists
// every key of the legacy reading.
func Diff(stackEnv string) (keys []string, unreadable bool) {
	legacy, _ := Values(stackEnv, Legacy)
	composed, err := ReadCompose(stackEnv, nil)
	if err != nil {
		return slices.Sorted(maps.Keys(legacy)), true
	}
	seen := map[string]bool{}
	for k, v := range legacy {
		if cv, ok := composed[k]; !ok || cv != v {
			seen[k] = true
		}
	}
	for k := range composed {
		if _, ok := legacy[k]; !ok {
			seen[k] = true
		}
	}
	return slices.Sorted(maps.Keys(seen)), false
}
