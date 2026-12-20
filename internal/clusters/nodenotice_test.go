package clusters

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

func setAvailability(f *fakeHosts, node, a string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for h, list := range f.nodes {
		for i := range list {
			if list[i].ID == node {
				list[i].Availability = a
			}
		}
		f.nodes[h] = list
	}
}

// The notice follows the node list of every reconcile, but an unchanged
// list writes nothing: a dismissed notice stays dismissed across polls
// and restarts. A restart resolves the notice of a node that left the
// Swarm while the server was down.
func TestDrainedNodeNotice(t *testing.T) {
	ctx := context.Background()
	db, err := dbtest.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`INSERT INTO users (id, username, password) VALUES ('u1', 'ann', 'x')`); err != nil {
		t.Fatal(err)
	}
	n := notices.NewService(db)
	f := lab()
	start := func() *Service {
		s := New(db, f)
		s.SetNotices(n)
		return s
	}
	s := start()
	c, err := s.Create(ctx, "m1", "", "u1")
	if err != nil {
		t.Fatal(err)
	}
	key := nodeDrainedKey(c.ID, "n3")
	admin := notices.Viewer{UserID: "u1", Allowed: func(p string) bool { return p == string(rbac.PermHostsUpdate) }}
	shown := func() (open, dismissed bool) {
		t.Helper()
		list, err := n.ForViewer(ctx, admin)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range list {
			if x.Key == key {
				return true, x.Dismissed
			}
		}
		return false, false
	}

	setAvailability(f, "n3", "drain")
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	open, _ := shown()
	if !open {
		t.Fatal("no notice for the drained node")
	}
	list, _ := n.ForViewer(ctx, admin)
	for _, x := range list {
		if x.Key == key {
			if err := n.Dismiss(ctx, admin, x.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := range 2 {
		if err := s.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		s = start()
		if err := s.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if open, dismissed := shown(); !open || !dismissed {
			t.Fatalf("round %d: open %v dismissed %v", i, open, dismissed)
		}
	}

	setAvailability(f, "n3", "active")
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if open, _ := shown(); open {
		t.Fatal("notice still open for an active node")
	}

	stale := nodeDrainedKey(c.ID, "gone")
	if err := n.Raise(ctx, notices.RaiseInput{Key: stale, Audience: notices.All(), Severity: notices.SevInfo, Title: i18n.Msg("notice.swarm_node_drained.title", "gone", "prod")}); err != nil {
		t.Fatal(err)
	}
	s = start()
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if keys, _ := n.OpenKeys(ctx, nodeDrainedPrefix(c.ID)); len(keys) != 0 {
		t.Fatalf("open after restart: %v", keys)
	}
}

// A node going from pause to drain gets its notice again, with the text
// for drain; deleting the cluster ends its node notices.
func TestDrainedNodeNoticeFollowsAvailability(t *testing.T) {
	ctx := context.Background()
	db, err := dbtest.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	n := notices.NewService(db)
	f := lab()
	s := New(db, f)
	s.SetNotices(n)
	c, err := s.Create(ctx, "m1", "", "u1")
	if err != nil {
		t.Fatal(err)
	}
	title := func() string {
		open, err := n.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range open {
			if x.Key == nodeDrainedKey(c.ID, "n4") {
				return x.Title
			}
		}
		return ""
	}
	setAvailability(f, "n4", "pause")
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := title(); got == "" || !strings.Contains(got, "paused") {
		t.Fatalf("pause title %q", got)
	}
	setAvailability(f, "n4", "drain")
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := title(); !strings.Contains(got, "drained") {
		t.Fatalf("drain title %q", got)
	}
	if _, _, err := s.Delete(ctx, c.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got := title(); got != "" {
		t.Fatalf("notice after delete: %q", got)
	}
}
