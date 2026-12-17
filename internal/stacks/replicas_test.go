package stacks

import (
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
)

func TestReplicaRecord(t *testing.T) {
	ctx := t.Context()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	m, err := NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	m.SetReplicaStore(NewReplicaStore(database))
	if _, err := m.Create("web", "services: {}\n", ""); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		name string
		do   func() error
		want bool
	}{
		{"created", func() error { return nil }, false},
		{"adopted", func() error { m.MarkAdopted("web"); return nil }, true},
		{"adopted again", func() error { m.MarkAdopted("web"); return nil }, true},
		{"follows the file", func() error { return m.FollowFileReplicas(ctx, "web") }, false},
		{"adopted after the opt-in", func() error { m.MarkAdopted("web"); return nil }, true},
		{"deleted and created again", func() error {
			if err := m.Delete(ctx, "web"); err != nil {
				return err
			}
			_, err := m.Create("web", "services: {}\n", "")
			return err
		}, false},
	}
	for _, s := range steps {
		if err := s.do(); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if got := m.ReplicasKept("web"); got != s.want {
			t.Errorf("%s: kept = %v, want %v", s.name, got, s.want)
		}
	}
}
