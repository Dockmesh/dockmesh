package updater

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/globalenv"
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
			st, err := s.stackTarget(context.Background(), info, "u1")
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
	st, err := s.stackTarget(ctx, info, "u1")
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
	if _, err := s.stackTarget(ctx, info, "u1"); !errors.Is(err, stacks.ErrModifiedOutside) {
		t.Fatalf("file changed after the confirmation: err = %v", err)
	}
}

// Files the compose file reads count like the tracked ones: a confirmed
// change of one is taken and recorded, a change after the confirmation is
// refused. The env_file is named by a global variable here, so the updater
// has to know those to find it.
func TestStackTargetReferencedFiles(t *testing.T) {
	const composeYAML = "services:\n  web:\n    image: nginx:1\n    env_file: ${WEB_ENV}\n"
	globals := func(context.Context) ([]globalenv.Var, error) {
		return []globalenv.Var{{Key: "WEB_ENV", Value: "web.env"}}, nil
	}
	m, s, info, dir := newStackTargetEnv(t)
	s.SetGlobalEnv(globals)
	if _, err := m.Update("app", composeYAML, ""); err != nil {
		t.Fatal(err)
	}
	write := func(value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "web.env"), []byte("MODE="+value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	confirm := func() context.Context {
		t.Helper()
		shown, err := m.Snapshot("app")
		if err != nil {
			t.Fatal(err)
		}
		if err := deploy.AddReferencedFiles(t.Context(), globals, m, shown, []byte(shown.Detail.Compose), "", nil); err != nil {
			t.Fatal(err)
		}
		return stacks.WithConfirmation(t.Context(), &stacks.Confirmation{Snap: shown, Accept: func(ctx context.Context) error {
			return m.AcceptSnapshot(ctx, shown)
		}})
	}
	mode := func(ctx context.Context) (string, *stackTarget) {
		t.Helper()
		st, err := s.stackTarget(ctx, info, "u1")
		if err != nil {
			t.Fatal(err)
		}
		v := st.svc.Environment["MODE"]
		if v == nil {
			t.Fatal("the env_file is not loaded")
		}
		return *v, st
	}

	for _, value := range []string{"one", "two"} {
		write(value)
		if _, err := s.stackTarget(t.Context(), info, "u1"); !errors.Is(err, stacks.ErrModifiedOutside) {
			t.Fatalf("%s unconfirmed: err = %v, want ErrModifiedOutside", value, err)
		}
		ctx := confirm()
		got, st := mode(ctx)
		if got != value {
			t.Fatalf("MODE = %q, want %q", got, value)
		}
		if err := st.accept(ctx); err != nil {
			t.Fatal(err)
		}
		if got, _ := mode(t.Context()); got != value {
			t.Fatalf("after the recorded confirmation MODE = %q, want %q", got, value)
		}
	}

	write("three")
	ctx := confirm()
	write("four")
	if _, err := s.stackTarget(ctx, info, "u1"); !errors.Is(err, stacks.ErrModifiedOutside) {
		t.Fatalf("changed after the confirmation: err = %v, want ErrModifiedOutside", err)
	}
}

// An optional env_file that disappears after the confirmation leaves
// nothing to compare with its checksum; the update must not run without it.
func TestStackTargetConfirmedFileRemoved(t *testing.T) {
	m, s, info, dir := newStackTargetEnv(t)
	if _, err := m.Update("app", "services:\n  web:\n    image: nginx:1\n    env_file:\n      - path: web.env\n        required: false\n", ""); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "web.env")
	if err := os.WriteFile(file, []byte("AUTH=on\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shown, err := m.Snapshot("app")
	if err != nil {
		t.Fatal(err)
	}
	if err := deploy.AddReferencedFiles(t.Context(), nil, m, shown, []byte(shown.Detail.Compose), "", nil); err != nil {
		t.Fatal(err)
	}
	ctx := stacks.WithConfirmation(t.Context(), &stacks.Confirmation{Snap: shown, Accept: func(ctx context.Context) error {
		return m.AcceptSnapshot(ctx, shown)
	}})
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := s.stackTarget(ctx, info, "u1"); !errors.Is(err, stacks.ErrModifiedOutside) || !strings.Contains(err.Error(), "web.env") {
		t.Fatalf("err = %v, want ErrModifiedOutside naming web.env", err)
	}

	if err := os.WriteFile(file, []byte("AUTH=on\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := s.stackTarget(ctx, info, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.accept(ctx); err != nil {
		t.Fatal(err)
	}
	// The next container of a bulk update carries the same confirmation.
	if _, err := s.stackTarget(ctx, info, "u1"); err != nil {
		t.Fatalf("after the confirmation was recorded: %v", err)
	}

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := s.stackTarget(t.Context(), info, "u1"); !errors.Is(err, stacks.ErrModifiedOutside) || !strings.Contains(err.Error(), "web.env") {
		t.Fatalf("removed later: err = %v, want ErrModifiedOutside naming web.env", err)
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
			st, err := s.stackTarget(t.Context(), info, "u1")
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

// On the compose engine COMPOSE_PROFILES switches services on, and their
// files count like those of the updated service.
func TestStackTargetReadsActiveProfiles(t *testing.T) {
	m, s, info, dir := newStackTargetEnv(t)
	if _, err := m.Update("app", "services:\n  web:\n    image: nginx:1\n  db:\n    image: x\n    profiles: [data]\n    env_file: db.env\n", "COMPOSE_PROFILES=data\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "db.env"), []byte("PW=one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.stackTarget(compose.WithEngine(t.Context(), compose.EngineCompose), info, "u1"); !errors.Is(err, stacks.ErrModifiedOutside) {
		t.Errorf("compose engine: err = %v, want ErrModifiedOutside", err)
	}
	if _, err := s.stackTarget(compose.WithEngine(t.Context(), compose.EngineClassic), info, "u1"); err != nil {
		t.Errorf("classic engine: %v", err)
	}
}

// The compose file on disk may mount one of Dockmesh's own volumes since
// the last deploy, for example after a git sync.
func TestStackTargetAsksAboutMounts(t *testing.T) {
	m, s, info, _ := newStackTargetEnv(t)
	if _, err := m.Update("app", "services:\n  web:\n    image: nginx:2\n    volumes: [state:/d]\nvolumes:\n  state: {name: state, external: true}\n", ""); err != nil {
		t.Fatal(err)
	}
	s.SetMountCheck(func(_ context.Context, m compose.Mounts, userID string) error {
		if userID != "admin" && slices.Contains(m.Volumes, "state") {
			return ErrOwnVolume
		}
		return nil
	})
	if _, err := s.stackTarget(t.Context(), info, "u1"); !errors.Is(err, ErrOwnVolume) {
		t.Errorf("err = %v, want ErrOwnVolume", err)
	}
	if _, err := s.stackTarget(t.Context(), info, "admin"); err != nil {
		t.Errorf("admin: %v", err)
	}
}
