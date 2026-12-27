package migration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
)

// profileEnv is volumeEnv with the database behind COMPOSE_PROFILES and an
// env_file, on two hosts with the compose engine.
func profileEnv(t *testing.T) *migrationEnv {
	t.Helper()
	e := volumeEnv(t)
	e.source.engine, e.target.engine = compose.EngineCompose, compose.EngineCompose
	if _, err := e.mgr.Update("db", "services:\n  web:\n    image: nginx\n  db:\n    image: postgres\n    profiles: [data]\n    env_file: db.env\n    volumes:\n      - pgdata:/var/lib/postgresql/data\nvolumes:\n  pgdata: {}\n", "COMPOSE_PROFILES=data\n"); err != nil {
		t.Fatal(err)
	}
	dir, err := e.mgr.Dir("db")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "db.env"), []byte("PW=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := e.svc.Snapshot(context.Background(), "db", "agent1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(snap.Changed, "db.env") {
		t.Fatalf("the env_file of the active profile is not listed: %v", snap.Changed)
	}
	if err := e.mgr.AcceptSnapshot(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	return e
}

// A service that only a profile switches on moves with its volume and its
// env_file.
func TestMigrationOfAnActiveProfile(t *testing.T) {
	e := profileEnv(t)
	if m := e.migrateDB(t); m.Status != StatusCompleted {
		t.Fatalf("status %s: %s", m.Status, m.ErrorMessage)
	}
	if !e.target.vols.hasPG() {
		t.Error("the volume of the service behind the profile was not copied")
	}
	if got := string(e.target.files[0]["db.env"]); got != "PW=x\n" {
		t.Errorf("the target got db.env = %q", got)
	}
}

func TestMigrationAsksAboutMountsOfAnActiveProfile(t *testing.T) {
	e := profileEnv(t)
	e.svc.SetMountCheck(func(_ context.Context, _ string, m compose.Mounts, _ string) error {
		if slices.Contains(m.Volumes, "db_pgdata") {
			return errors.New("not for you")
		}
		return nil
	})
	if m := e.migrateDB(t); m.Status == StatusCompleted || !strings.Contains(m.ErrorMessage, "not for you") {
		t.Errorf("status %s: %s", m.Status, m.ErrorMessage)
	}
}

// The classic engine never starts the service: moving there keeps its data,
// and the way back finds the files.
func TestMigrationFromProfilesToClassic(t *testing.T) {
	e := profileEnv(t)
	e.target.engine = compose.EngineClassic
	e.target.deployErr = errors.New("target refused")
	if m := e.migrateDB(t); m.Status != StatusRolledBack {
		t.Fatalf("status %s: %s", m.Status, m.ErrorMessage)
	}
	if len(e.source.files) != 1 || string(e.source.files[0]["db.env"]) != "PW=x\n" {
		t.Errorf("the source was restored with %v", e.source.files)
	}
}

// moveVolumeToOverride leaves the volume of stack db to its default
// override alone.
func moveVolumeToOverride(t *testing.T, e *migrationEnv) {
	t.Helper()
	if _, err := e.mgr.Update("db", "services:\n  db:\n    image: postgres\n", ""); err != nil {
		t.Fatal(err)
	}
	dir, err := e.mgr.Dir("db")
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"compose.prod.yaml":   "services:\n  db:\n    volumes:\n      - pgdata:/var/lib/postgresql/data\nvolumes:\n  pgdata: {}\n",
		".dockmesh.meta.json": `{"active_environment":"prod"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.mgr.AcceptExternal(context.Background(), "db"); err != nil {
		t.Fatal(err)
	}
	if err := e.mgr.RecordOverride("db", "prod"); err != nil {
		t.Fatal(err)
	}
}

// A volume that only the default override adds holds data as well.
func TestMigrationCopiesVolumesOfTheOverride(t *testing.T) {
	e := volumeEnv(t)
	moveVolumeToOverride(t, e)
	if m := e.migrateDB(t); m.Status != StatusCompleted {
		t.Fatalf("status %s: %s", m.Status, m.ErrorMessage)
	}
	if !e.target.vols.hasPG() {
		t.Error("the volume of the override was not copied")
	}
}

func TestDrainPlanSeesVolumesOfTheOverride(t *testing.T) {
	e := volumeEnv(t)
	moveVolumeToOverride(t, e)
	plan, err := NewDrainService(e.svc, e.svc.db).Plan(t.Context(), "agent0")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range plan.Entries {
		if entry.StackName == "db" && (entry.Feasible || !strings.Contains(entry.Detail, "db_pgdata")) {
			t.Errorf("db: %+v, want it refused for its volume", entry)
		}
	}
	if plan.Feasible {
		t.Error("the drain would start")
	}
}
