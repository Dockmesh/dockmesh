package main

import (
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
)

func TestWebPortInstallNoticeIsClosedOnce(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	n := notices.NewService(database)
	if err := n.Raise(t.Context(), notices.RaiseInput{
		Key: webPortInstallNoticeKey, Audience: notices.Admins(), Severity: notices.SevWarning,
		Title: i18n.Msg("notice.agent_legacy_layout.title", "1"), Body: i18n.Msg("notice.agent_legacy_layout.body", "x"),
	}); err != nil {
		t.Fatal(err)
	}
	var first string
	for start := range 2 {
		if err := resolveWebPortInstallNotice(t.Context(), n); err != nil {
			t.Fatal(err)
		}
		open, err := n.Open(t.Context())
		if err != nil || len(open) > 0 {
			t.Fatalf("start %d: open notices %v, err %v", start+1, open, err)
		}
		var at string
		if err := database.QueryRowContext(t.Context(), `SELECT resolved_at FROM notices WHERE key = ?`, webPortInstallNoticeKey).Scan(&at); err != nil {
			t.Fatal(err)
		}
		if start > 0 && at != first {
			t.Errorf("the second start changed the closed notice: %s, then %s", first, at)
		}
		first = at
	}
}
