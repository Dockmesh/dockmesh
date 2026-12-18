package stacks

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
)

func unfinishedDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

// mustGet returns what is left of stack web on host h1.
func mustGet(t *testing.T, s *UnfinishedStore) *Unfinished {
	t.Helper()
	u, err := s.Get(context.Background(), "h1", "web")
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestUnfinishedLifecycle(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		run  func(s *UnfinishedStore)
		// want is the op of the row left, "" for none.
		want      string
		wantError bool
	}{
		{"success leaves nothing", func(s *UnfinishedStore) { s.Begin(ctx, "h1", "web", OpDeploy)(nil) }, "", false},
		{"failure stays", func(s *UnfinishedStore) {
			s.Begin(ctx, "h1", "web", OpRollingUpdate)(errors.New("replica 2 unhealthy"))
		}, OpRollingUpdate, true},
		{"a deploy clears what failed before", func(s *UnfinishedStore) {
			s.Begin(ctx, "h1", "web", OpImageUpdate)(errors.New("boom"))
			s.Begin(ctx, "h1", "web", OpDeploy)(nil)
		}, "", false},
		{"a scale doesn't clear a failed deploy", func(s *UnfinishedStore) {
			s.Begin(ctx, "h1", "web", OpDeploy)(errors.New("boom"))
			s.Begin(ctx, "h1", "web", OpScale)(nil)
		}, OpDeploy, true},
		{"another host or stack is not cleared", func(s *UnfinishedStore) {
			s.Begin(ctx, "h1", "web", OpDeploy)(errors.New("boom"))
			s.Begin(ctx, "h2", "web", OpDeploy)(nil)
			s.Begin(ctx, "h1", "db", OpDeploy)(nil)
		}, OpDeploy, true},
		{"the earliest is reported", func(s *UnfinishedStore) {
			s.Begin(ctx, "h1", "web", OpDeploy)(errors.New("first"))
			s.Begin(ctx, "h1", "web", OpScale)(errors.New("second"))
		}, OpDeploy, true},
		{"clear forgets everything", func(s *UnfinishedStore) {
			s.Begin(ctx, "h1", "web", OpDeploy)(errors.New("boom"))
			if err := s.Clear(ctx, "h1", "web"); err != nil {
				t.Fatal(err)
			}
		}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewUnfinishedStore(unfinishedDB(t))
			tt.run(s)
			u := mustGet(t, s)
			if tt.want == "" {
				if u != nil {
					t.Fatalf("left %+v, want nothing", u)
				}
				return
			}
			if u == nil || u.Op != tt.want || (u.Error != "") != tt.wantError || u.Running || u.EndedAt == nil {
				t.Fatalf("left %+v, want a failed %s", u, tt.want)
			}
		})
	}
}

// A failure that repeats keeps one row with the first start and the last
// error, so a retry loop doesn't grow the table; a long error is cut.
func TestUnfinishedRepeatedFailures(t *testing.T) {
	ctx := context.Background()
	s := NewUnfinishedStore(unfinishedDB(t))
	s.Begin(ctx, "h1", "web", OpScale)(errors.New("first"))
	first := mustGet(t, s)
	long := strings.Repeat("x", 3*maxUnfinishedError)
	for range 5 {
		s.Begin(ctx, "h1", "web", OpScale)(errors.New(long))
	}
	u := mustGet(t, s)
	if u.ID != first.ID || !u.StartedAt.Equal(first.StartedAt) || len(u.Error) > maxUnfinishedError+len("…") || !strings.HasPrefix(u.Error, "xxx") {
		t.Fatalf("after repeats: %+v, want row %d with the last error cut", u, first.ID)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM stack_unfinished`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("%d rows, %v, want 1", rows, err)
	}
	if err := s.ClearStack(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if u := mustGet(t, s); u != nil {
		t.Fatalf("left %+v after the stack was deleted", u)
	}
}

// An operation the server process didn't outlive stays without an end and
// shows as not running to the next process.
func TestUnfinishedAfterRestart(t *testing.T) {
	ctx := context.Background()
	database := unfinishedDB(t)
	before := NewUnfinishedStore(database)
	end := before.Begin(ctx, "h1", "web", OpRollingUpdate)
	if u := mustGet(t, before); u == nil || !u.Running {
		t.Fatalf("while it runs: %+v, want running", u)
	}
	after := NewUnfinishedStore(database)
	u := mustGet(t, after)
	if u == nil || u.Running || u.EndedAt != nil || u.Error != "" || u.Op != OpRollingUpdate {
		t.Fatalf("after the restart: %+v, want an interrupted rolling update", u)
	}
	end(nil)
	end(errors.New("ended twice"))
	if u := mustGet(t, after); u != nil {
		t.Fatalf("left %+v after it succeeded", u)
	}
}
