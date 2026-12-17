package envfile

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// fixture is the .env of the corpus case env-interpolation.
const fixture = `# A comment
PLAIN=plain
QUOTED="two words"
SINGLE='single $PLAIN'
COMMENTED=value # not part of it
EQUALS=a=b=c
HASH="a#b"
NESTED=${PLAIN}-nested
export EXPORTED=exported
MULTILINE="first
second"
ESCAPES="tab\tend"
EMPTY=
`

func vars(t *testing.T, list []string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, kv := range list {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

func TestParseLegacy(t *testing.T) {
	got := ParseLegacy("# comment\n\nFOO=bar\nBAZ=qux\nNOEQ\n")
	if want := []string{"FOO=bar", "BAZ=qux"}; !slices.Equal(got, want) {
		t.Errorf("ParseLegacy = %q, want %q", got, want)
	}
}

func TestInterpolation(t *testing.T) {
	tests := []struct {
		name    string
		reading Reading
		key     string
		want    string
	}{
		{"compose drops quotes", Compose, "QUOTED", "two words"},
		{"compose keeps single quotes literal", Compose, "SINGLE", "single $PLAIN"},
		{"compose drops a comment", Compose, "COMMENTED", "value"},
		{"compose keeps # in quotes", Compose, "HASH", "a#b"},
		{"compose resolves an earlier key", Compose, "NESTED", "plain-nested"},
		{"compose reads export", Compose, "EXPORTED", "exported"},
		{"compose reads multiple lines", Compose, "MULTILINE", "first\nsecond"},
		{"compose expands escapes", Compose, "ESCAPES", "tab\tend"},
		{"compose keeps = in values", Compose, "EQUALS", "a=b=c"},
		{"legacy keeps quotes", Legacy, "QUOTED", `"two words"`},
		{"legacy keeps the comment", Legacy, "COMMENTED", "value # not part of it"},
		{"legacy keeps ${...}", Legacy, "NESTED", "${PLAIN}-nested"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			list, err := Interpolation(fixture, tt.reading)
			if err != nil {
				t.Fatal(err)
			}
			if got := vars(t, list)[tt.key]; got != tt.want {
				t.Errorf("%s = %q, want %q", tt.key, got, tt.want)
			}
		})
	}
}

func TestInterpolationGlobals(t *testing.T) {
	text := WithGlobals([]string{"G=global", "PLAIN=from global"}, "PLAIN=stack\nUSE=${G}-x\n")
	for _, r := range []Reading{Compose, Legacy} {
		list, err := Interpolation(text, r)
		if err != nil {
			t.Fatal(err)
		}
		got := vars(t, list)
		if got["G"] != "global" || got["PLAIN"] != "stack" {
			t.Errorf("%s: G = %q, PLAIN = %q; want the global and the stack's value", r, got["G"], got["PLAIN"])
		}
		if r == Compose && got["USE"] != "global-x" {
			t.Errorf("compose: USE = %q, want the global resolved", got["USE"])
		}
	}
}

func TestInterpolationUnreadable(t *testing.T) {
	_, err := Interpolation("A=\"secret-value\nB=x${y\n", Compose)
	if !errors.Is(err, ErrUnreadable) {
		t.Fatalf("err = %v, want ErrUnreadable", err)
	}
	if strings.Contains(err.Error(), "secret-value") {
		t.Error("the error quotes a value")
	}
	if _, err := Interpolation("B=x${y\n", Legacy); err != nil {
		t.Errorf("legacy refused a line it always took literally: %v", err)
	}
}

func TestStackOnly(t *testing.T) {
	tests := []struct {
		name, text, want string
	}{
		{"no globals", "A=1\n", "A=1\n"},
		{"globals", WithGlobals([]string{"G=1"}, "A=1\n"), "A=1\n"},
		{"globals, empty stack", WithGlobals([]string{"G=1"}, ""), ""},
		{"a stack that starts like the lines", "#dockmesh:globals 4\nA=1\n", "#dockmesh:globals 4\nA=1\n"},
		{"no globals, a stack that looks wrapped", WithGlobals(nil, "#dockmesh:globals 4\nA=1\n#dockmesh:stack\nB=2\n"), "#dockmesh:globals 4\nA=1\n#dockmesh:stack\nB=2\n"},
		{"a global holding the stack line", WithGlobals([]string{"A=x\n#dockmesh:stack\nB=leak", "Z=secret"}, "OWN=1\n"), "OWN=1\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := StackOnly(tt.text); got != tt.want {
				t.Errorf("StackOnly = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDiff(t *testing.T) {
	tests := []struct {
		name           string
		env            string
		want           []string
		wantUnreadable bool
	}{
		{"same", "# c\nA=1\nB=two words\n", nil, false},
		{"quotes", "A=\"x\"\nB=1\n", []string{"A"}, false},
		{"dollar", "PW=a$hunter2\n", []string{"PW"}, false},
		{"comment", "A=1 # c\n", []string{"A"}, false},
		{"export", "export A=1\n", []string{"A", "export A"}, false},
		{"unreadable", "A=1\nB=x${y\n", []string{"A", "B"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, unreadable := Diff(tt.env)
			if !slices.Equal(got, tt.want) || unreadable != tt.wantUnreadable {
				t.Errorf("Diff = %q, %v; want %q, %v", got, unreadable, tt.want, tt.wantUnreadable)
			}
		})
	}
}
