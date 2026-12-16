package updater

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/moby/moby/api/types/container"
)

// newStackTargetEnv is a Service managing stack app (one service, web) and
// a container of it.
func newStackTargetEnv(t *testing.T) (*stacks.Manager, *Service, *container.InspectResponse, string) {
	t.Helper()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	m, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	m.SetSumStore(stacks.NewSumStore(database))
	if _, err := m.Create("app", "services:\n  web:\n    image: nginx:1\n", ""); err != nil {
		t.Fatal(err)
	}
	dir, err := m.Dir("app")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{}
	s.SetStacks(m, nil)
	info := &container.InspectResponse{Config: &container.Config{Labels: map[string]string{
		compose.LabelProject: "app", compose.LabelService: "web",
	}}}
	return m, s, info, dir
}

func TestStackTargetRefusesOutsideChanges(t *testing.T) {
	tests := []struct {
		name, file string
		wantErr    bool
	}{
		{"unchanged", "", false},
		{"compose.yaml", "compose.yaml", true},
		{"meta file", stacks.MetaFileName, true},
		{"override file", "compose.prod.yaml", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, s, info, dir := newStackTargetEnv(t)
			if tt.file != "" {
				if err := os.WriteFile(filepath.Join(dir, tt.file), []byte("services:\n  web:\n    image: nginx:1\n    privileged: true\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			st, err := s.stackTarget(context.Background(), info)
			if tt.wantErr {
				if !errors.Is(err, stacks.ErrModifiedOutside) {
					t.Fatalf("err = %v, want ErrModifiedOutside", err)
				}
				return
			}
			if err != nil || st == nil || st.svc.Name != "web" {
				t.Fatalf("stackTarget = %+v, %v", st, err)
			}
		})
	}
}

// A confirmation covers the files the user was shown: stackTarget leaves
// it for accept, and a file changed again since is refused.
func TestStackTargetTakesConfirmation(t *testing.T) {
	m, s, info, dir := newStackTargetEnv(t)
	write := func(image string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  web:\n    image: "+image+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("nginx:2")
	shown, err := m.Snapshot("app")
	if err != nil {
		t.Fatal(err)
	}
	accepted := 0
	ctx := stacks.WithConfirmation(context.Background(), &stacks.Confirmation{Snap: shown, Accept: func(ctx context.Context) error {
		accepted++
		return m.AcceptSnapshot(ctx, shown)
	}})
	st, err := s.stackTarget(ctx, info)
	if err != nil || st.svc.Image != "nginx:2" {
		t.Fatalf("stackTarget = %+v, %v", st, err)
	}
	if accepted != 0 {
		t.Fatal("confirmation recorded before the stack was locked")
	}
	if err := st.accept(ctx); err != nil || accepted != 1 {
		t.Fatalf("accept: %v, %d calls", err, accepted)
	}

	write("nginx:3")
	if _, err := s.stackTarget(ctx, info); !errors.Is(err, stacks.ErrModifiedOutside) {
		t.Fatalf("file changed after the confirmation: err = %v", err)
	}
}

// A stack of another host can share its name and service names with a
// compose project on the server. Its compose.yaml is not for the server's
// containers: whoever may edit it there would decide what runs here.
func TestStackTargetOnlyForStacksOfThisHost(t *testing.T) {
	locked := errors.New("database is locked")
	tests := []struct {
		name    string
		target  stacks.Target
		lookup  error
		wantErr error
		managed string // what ManagedStack's callers check permissions on
		rebuild bool
	}{
		{"on the server", stacks.HostTarget("local"), nil, nil, "app", true},
		{"no record", stacks.Target{}, nil, ErrNoHost, "app", false},
		{"on an agent", stacks.HostTarget("agent1"), nil, nil, "", false},
		{"on a Swarm cluster", stacks.Target{Kind: stacks.TargetCluster, ID: "c1"}, nil, nil, "", false},
		{"lookup fails", stacks.Target{}, locked, locked, "app", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, s, info, _ := newStackTargetEnv(t)
			s.SetTargets(func(context.Context, string) (stacks.Target, error) { return tt.target, tt.lookup })
			st, err := s.stackTarget(t.Context(), info)
			if !errors.Is(err, tt.wantErr) || (st != nil) != tt.rebuild {
				t.Errorf("stackTarget = %+v, %v", st, err)
			}
			d := &fakeInspect{info: info}
			s.docker = docker.Wrap(fakeClient(t, d))
			t.Cleanup(func() { _ = s.docker.Close() })
			if got := s.ManagedStack(t.Context(), "c1"); got != tt.managed {
				t.Errorf("ManagedStack = %q, want %q", got, tt.managed)
			}
		})
	}
}

type fakeInspect struct{ info *container.InspectResponse }

func (f *fakeInspect) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(f.info)
}
