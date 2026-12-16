package main

import (
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
)

func TestDocsMatchIgnoredKeys(t *testing.T) {
	if err := run("../../"+page, true); err != nil {
		t.Fatal(err)
	}
}

func TestReplaceTable(t *testing.T) {
	tbl := table([]compose.IgnoredKey{{Key: "a", Message: "M."}, {Key: "b", Message: "M."}, {Key: "c", Message: "N."}})
	if want := header + "| `a`, `b` | M. |\n| `c` | N. |\n"; tbl != want {
		t.Fatalf("table = %q, want %q", tbl, want)
	}
	doc := "| other |\n\n" + ignoredHeading + "\nText.\n\n" + header + "| `old` | x |\n\n### Next\n"
	got, err := replaceTable(doc, ignoredHeading, tbl)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(doc, header+"| `old` | x |\n", tbl, 1); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, bad := range []string{"no heading\n", ignoredHeading + "\n### Next\n\n" + header + "\n"} {
		if _, err := replaceTable(bad, ignoredHeading, tbl); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}
