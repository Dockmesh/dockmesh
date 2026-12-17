package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/notices"
)

// A git deploy that takes over classic containers goes ahead and tells
// the deployers which settings now apply.
func TestGitDeployNoticesNowApplied(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	n := notices.NewService(database)
	g := &gitDeployer{notices: n}
	g.noticeNowApplied(t.Context(), "demo", nil)
	g.noticeNowApplied(t.Context(), "demo", []compose.KeyWarning{{Service: "db", Key: "devices"}})
	g.noticeNowApplied(t.Context(), "demo", []compose.KeyWarning{{Service: "db", Key: "mem_limit"}, {Key: "networks.back.ipam"}})
	list, err := n.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Key != SettingsNowApplyNoticeKey("demo") {
		t.Fatalf("notices = %+v", list)
	}
	if strings.Contains(list[0].Body, "devices") {
		t.Errorf("the notice kept the older list: %s", list[0].Body)
	}
	for _, want := range []string{"db: mem_limit", "networks.back.ipam", "demo"} {
		if !strings.Contains(list[0].Title+list[0].Body, want) {
			t.Errorf("notice lacks %q: %s / %s", want, list[0].Title, list[0].Body)
		}
	}
}
