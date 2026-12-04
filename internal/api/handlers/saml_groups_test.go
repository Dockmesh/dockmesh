package handlers

import (
	"slices"
	"strings"
	"testing"
)

func TestSAMLLoginDetails(t *testing.T) {
	if d := samlLoginDetails("corp", nil); len(d) != 2 {
		t.Errorf("details of a matched sign-in = %v", d)
	}
	groups := slices.Repeat([]string{strings.Repeat("ä", maxAuditGroupName+1)}, maxAuditGroups+3)
	d := samlLoginDetails("corp", groups)
	shown := d["unmatched_groups"].([]string)
	if len(shown) != maxAuditGroups || shown[0] != strings.Repeat("ä", maxAuditGroupName)+"…" || d["more_groups"] != 3 {
		t.Errorf("%d groups shown, first %q, %v more", len(shown), shown[0], d["more_groups"])
	}
	if got := samlLoginDetails("corp", []string{})["unmatched_groups"]; len(got.([]string)) != 0 {
		t.Errorf("groups of a user without any = %v", got)
	}
}
