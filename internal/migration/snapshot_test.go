package migration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/scaling"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// withEnvFile gives stack web an env_file next to compose.yaml and returns
// its folder. Nothing is confirmed yet.
func (e *migrationEnv) withEnvFile(t *testing.T) string {
	t.Helper()
	dir, err := e.mgr.Dir("web")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  web:\n    image: nginx\n    env_file: app.env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.env"), []byte("SECRET=confirmed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// No default override: with one, env_file needs a host that stages the
	// referenced files, which the fakes are not.
	if _, err := scaling.SaveMeta(dir, &scaling.MetaFile{}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// confirmedStart starts a migration the way the handler does: the files
// read once, listed, and confirmed with exactly that snapshot.
func (e *migrationEnv) confirmedStart(t *testing.T) *Migration {
	t.Helper()
	snap, err := e.svc.Snapshot(context.Background(), "web", "agent1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(snap.Changed, " "), "app.env") {
		t.Fatalf("precondition: app.env not listed for confirmation: %v", snap.Changed)
	}
	confirm := func(ctx context.Context) error { return e.mgr.AcceptSnapshot(ctx, snap) }
	m, err := e.svc.Initiate(context.Background(), "web", "agent1", "u1", "", snap, confirm)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// A file rewritten while the migration runs (by a container that mounts the
// stack folder, say) must not reach the target: it gets the bytes that were
// confirmed.
func TestMigrationDeploysConfirmedBytes(t *testing.T) {
	for _, file := range []string{"app.env", "compose.yaml"} {
		t.Run(file, func(t *testing.T) {
			e := newMigrationEnv(t)
			dir := e.withEnvFile(t)
			e.source.onStop = func() {
				content := "SECRET=swapped\n"
				if file == "compose.yaml" {
					content = "services:\n  web:\n    image: evil\n    privileged: true\n    env_file: app.env\n"
				}
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
					t.Error(err)
				}
			}
			m := e.wait(t, e.confirmedStart(t).ID)
			if m.Status != StatusCompleted {
				t.Fatalf("status = %s (%s)", m.Status, m.ErrorMessage)
			}
			if len(e.target.deploys) != 1 {
				t.Fatalf("target deploys = %d", len(e.target.deploys))
			}
			if d := e.target.deploys[0]; strings.Contains(d, "evil") || strings.Contains(d, "privileged") || !strings.Contains(d, "image: nginx") {
				t.Errorf("target got other compose content than confirmed:\n%s", d)
			}
			if got := string(e.target.files[0]["app.env"]); got != "SECRET=confirmed\n" {
				t.Errorf("target got app.env %q, want the confirmed bytes", got)
			}
		})
	}
}

// The source is restored from the confirmed bytes too when the target
// fails after the file was rewritten.
func TestMigrationRollbackDeploysConfirmedBytes(t *testing.T) {
	e := newMigrationEnv(t)
	dir := e.withEnvFile(t)
	e.target.deployErr = errors.New("target refused")
	e.source.onStop = func() {
		if err := os.WriteFile(filepath.Join(dir, "app.env"), []byte("SECRET=swapped\n"), 0o600); err != nil {
			t.Error(err)
		}
	}
	m := e.wait(t, e.confirmedStart(t).ID)
	if m.Status != StatusRolledBack {
		t.Fatalf("status = %s (%s), want rolled back", m.Status, m.ErrorMessage)
	}
	if len(e.source.files) != 1 || string(e.source.files[0]["app.env"]) != "SECRET=confirmed\n" {
		t.Fatalf("source restored with %v, want the confirmed app.env", e.source.files)
	}
}

// Without a confirmation (a drain) every file a deploy reads must be as
// last confirmed, env_file targets included.
func TestMigrationWithoutConfirmationRefusesChangedEnvFile(t *testing.T) {
	e := newMigrationEnv(t)
	dir := e.withEnvFile(t)
	if err := e.mgr.AcceptSnapshot(context.Background(), mustSnapshot(t, e)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.env"), []byte("SECRET=swapped\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Initiate(context.Background(), "web", "agent1", "u1", "", nil, nil)
	if !errors.Is(err, stacks.ErrModifiedOutside) || !strings.Contains(err.Error(), "app.env") {
		t.Fatalf("err = %v, want refused for app.env", err)
	}
	if e.source.stops != 0 || len(e.target.deploys) != 0 {
		t.Errorf("stack touched: source stops %d, target deploys %d", e.source.stops, len(e.target.deploys))
	}
}

// A rollback after the run (here: recovery after a restart) holds no
// snapshot; it reads the files again and refuses an env_file changed since.
func TestRecoveredRollbackRefusesChangedEnvFile(t *testing.T) {
	e := newMigrationEnv(t)
	dir := e.withEnvFile(t)
	if err := e.mgr.AcceptSnapshot(context.Background(), mustSnapshot(t, e)); err != nil {
		t.Fatal(err)
	}
	m := &Migration{ID: "m1", StackName: "web", SourceHostID: "agent0", TargetHostID: "agent1", Status: StatusRollingBack, Phase: StatusStarting}
	if err := e.svc.store.Create(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.env"), []byte("SECRET=swapped\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.svc.rollback(context.Background(), m, true, "server restarted during the migration")
	got, err := e.svc.store.Get(context.Background(), m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusFailed || !strings.Contains(got.ErrorMessage, "app.env") || !strings.Contains(got.ErrorMessage, "source not restarted") {
		t.Fatalf("status = %s (%s), want failed naming app.env", got.Status, got.ErrorMessage)
	}
	if len(e.source.deploys) != 0 {
		t.Errorf("source restarted with a file nobody confirmed")
	}
}

func mustSnapshot(t *testing.T, e *migrationEnv) *stacks.Snapshot {
	t.Helper()
	snap, err := e.svc.Snapshot(context.Background(), "web", "agent1")
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// Files saved between the request's check and the migration's locks must
// not be undone by deploying the bytes read before.
func TestMigrationRefusesFilesChangedBeforeTheStart(t *testing.T) {
	e := newMigrationEnv(t)
	dir := e.withEnvFile(t)
	snap := mustSnapshot(t, e)
	if err := os.WriteFile(filepath.Join(dir, "app.env"), []byte("SECRET=saved-meanwhile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	confirm := func(ctx context.Context) error { return e.mgr.AcceptSnapshot(ctx, snap) }
	if _, err := e.svc.Initiate(context.Background(), "web", "agent1", "u1", "", snap, confirm); !errors.Is(err, ErrFilesChanged) {
		t.Fatalf("err = %v, want ErrFilesChanged", err)
	}
	if e.source.stops != 0 || len(e.target.deploys) != 0 {
		t.Errorf("stack touched: source stops %d, target deploys %d", e.source.stops, len(e.target.deploys))
	}
}
