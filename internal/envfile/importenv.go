package envfile

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Import statuses of a pasted key against the stack's .env.
const (
	ImportNew     = "new"
	ImportSame    = "same"
	ImportChanged = "changed"
)

// ImportRow is one key of a pasted .env, compared with the stack's.
type ImportRow struct {
	Key     string
	Value   string
	Current string
	Status  string
}

// ErrImportUnwritable means a value can't be written so that the stack's
// reading reads it back unchanged; the error names the keys.
var ErrImportUnwritable = errors.New("these values can't be written to the stack's .env as they are")

var secretKey = regexp.MustCompile(`(?i)password|passwd|secret|token|api[_-]?key|credential|access[_-]?key|private[_-]?key`)

// LooksSecret reports whether a variable name looks like it holds a secret.
func LooksSecret(key string) bool { return secretKey.MatchString(key) }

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

// PlanImport reads pasted with docker compose's rules and compares every
// key with current, the stack's .env read its own way.
func PlanImport(current, pasted string, r Reading) ([]ImportRow, error) {
	in, err := ReadCompose(pasted, nil)
	if err != nil {
		return nil, err
	}
	have, err := Values(current, r)
	if err != nil {
		return nil, err
	}
	rows := make([]ImportRow, 0, len(in))
	for _, k := range slices.Sorted(maps.Keys(in)) {
		row := ImportRow{Key: k, Value: in[k], Status: ImportNew}
		if cur, ok := have[k]; ok {
			row.Current = cur
			row.Status = ImportSame
			if cur != in[k] {
				row.Status = ImportChanged
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// ApplyImport adds the new keys of pasted to current and replaces the
// changed keys named in replace; every other line stays as it is. It
// returns the new .env and the keys it wrote. The result is read back
// with r, and refused unless it holds exactly the intended values.
func ApplyImport(current, pasted string, r Reading, replace []string) (string, []string, error) {
	rows, err := PlanImport(current, pasted, r)
	if err != nil {
		return "", nil, err
	}
	want, err := Values(current, r)
	if err != nil {
		return "", nil, err
	}
	lines := strings.Split(current, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	var written, bad []string
	for _, row := range rows {
		if row.Status == ImportSame || (row.Status == ImportChanged && !slices.Contains(replace, row.Key)) {
			continue
		}
		line, ok := encodeLine(row.Key, row.Value, r)
		if !ok {
			bad = append(bad, row.Key)
			continue
		}
		if row.Status == ImportChanged {
			lines = replaceKey(lines, row.Key, line)
		} else {
			lines = append(lines, line)
		}
		want[row.Key] = row.Value
		written = append(written, row.Key)
	}
	if len(bad) > 0 {
		return "", nil, fmt.Errorf("%w: %s", ErrImportUnwritable, strings.Join(bad, ", "))
	}
	out := strings.Join(lines, "\n")
	if out != "" {
		out += "\n"
	}
	got, err := Values(out, r)
	if err != nil {
		return "", nil, fmt.Errorf("%w: the file would no longer be readable", ErrImportUnwritable)
	}
	if !maps.Equal(got, want) {
		var diff []string
		for k := range maps.Keys(want) {
			if got[k] != want[k] {
				diff = append(diff, k)
			}
		}
		for k := range maps.Keys(got) {
			if _, ok := want[k]; !ok {
				diff = append(diff, k)
			}
		}
		slices.Sort(diff)
		return "", nil, fmt.Errorf("%w: %s", ErrImportUnwritable, strings.Join(diff, ", "))
	}
	return out, written, nil
}

var plainValue = regexp.MustCompile(`^[A-Za-z0-9_./:@,+=-]*$`)

// encodeLine writes key=value so that r reads value back.
func encodeLine(key, value string, r Reading) (string, bool) {
	if strings.ContainsAny(value, "\r\n") && r == Legacy {
		return "", false
	}
	if r == Legacy {
		return key + "=" + value, value == strings.TrimSpace(value)
	}
	switch {
	case plainValue.MatchString(value):
		return key + "=" + value, true
	case !strings.ContainsAny(value, "'\r\n"):
		return key + "='" + value + "'", true
	}
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "$", `\$`).Replace(value)
	return key + `="` + esc + `"`, true
}

// replaceKey puts line in place of the last line that sets key and drops
// earlier ones; a quoted value spanning lines shows up in the read-back
// check of ApplyImport.
func replaceKey(lines []string, key, line string) []string {
	re := regexp.MustCompile(`^\s*(export\s+)?` + regexp.QuoteMeta(key) + `\s*=`)
	last := -1
	for i, l := range lines {
		if re.MatchString(l) {
			last = i
		}
	}
	if last < 0 {
		return append(lines, line)
	}
	out := make([]string, 0, len(lines))
	for i, l := range lines {
		switch {
		case i == last:
			out = append(out, line)
		case re.MatchString(l):
		default:
			out = append(out, l)
		}
	}
	return out
}
