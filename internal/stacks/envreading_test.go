package stacks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/envfile"
)

// TestMarkLegacyEnvsOnce is an upgrade: the stacks exist before the
// server first starts with readings, then it starts twice more.
func TestMarkLegacyEnvsOnce(t *testing.T) {
	ctx := context.Background()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	root := t.TempDir()
	start := func() *Manager {
		m, err := NewManager(root, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.Close() })
		m.SetEnvReadingStore(NewEnvReadingStore(database))
		if err := m.MarkLegacyEnvs(ctx); err != nil {
			t.Fatal(err)
		}
		return m
	}

	old, err := NewManager(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]string{
		"same":    "A=1\n# comment\nB=two words\n",
		"quoted":  "PW=\"secret\"\n",
		"dollar":  "PW=a$hunter2\n",
		"broken":  "A=x${y\n",
		"empty":   "",
		"exports": "export A=1\n",
	} {
		if _, err := old.Create(name, "services: {}\n", env); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()
	if err := os.Mkdir(filepath.Join(root, "lost"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "lost", ".env"), []byte("PW=\"secret\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	want := map[string]envfile.Reading{
		"lost": envfile.Legacy,
		"same": envfile.Compose, "empty": envfile.Compose,
		"quoted": envfile.Legacy, "dollar": envfile.Legacy, "broken": envfile.Legacy, "exports": envfile.Legacy,
	}
	m := start()
	for name, r := range want {
		if got := m.EnvReading(ctx, name); got != r {
			t.Errorf("first start: %s reads %s, want %s", name, got, r)
		}
	}

	if _, err := m.Create("fresh", "services: {}\n", "PW=\"secret\"\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Update("same", "services: {}\n", "A=\"changed\"\n"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetEnvReading(ctx, "quoted", envfile.Compose); err != nil {
		t.Fatal(err)
	}
	want["fresh"], want["quoted"] = envfile.Compose, envfile.Compose
	m.Close()

	for i := range 2 {
		m = start()
		for name, r := range want {
			if got := m.EnvReading(ctx, name); got != r {
				t.Errorf("start %d: %s reads %s, want %s", i+2, name, got, r)
			}
		}
		m.Close()
	}
}

// TestMarkLegacyEnvsFailureKeepsLegacy: a failed start-up marking must not
// let an unmarked stack read its .env with compose's rules, and a later
// start that succeeds marks the stacks as usual.
func TestMarkLegacyEnvsFailureKeepsLegacy(t *testing.T) {
	ctx := context.Background()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	root := t.TempDir()
	old, err := NewManager(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]string{"same": "A=1\n", "quoted": "PW=\"secret\"\n"} {
		if _, err := old.Create(name, "services: {}\n", env); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()

	if _, err := database.ExecContext(ctx, `CREATE TRIGGER fail_mark BEFORE INSERT ON stack_env_legacy
		BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.SetEnvReadingStore(NewEnvReadingStore(database))
	if err := m.MarkLegacyEnvs(ctx); err == nil {
		t.Fatal("marking with the injected failure succeeded")
	}
	if !m.EnvReadingsUnchecked() {
		t.Error("readings are not flagged unchecked after the failure")
	}
	for _, name := range []string{"same", "quoted"} {
		if got := m.EnvReading(ctx, name); got != envfile.Legacy {
			t.Errorf("after the failure %s reads %s, want legacy", name, got)
		}
	}
	if err := m.SetEnvReading(ctx, "quoted", envfile.Compose); !errors.Is(err, ErrEnvReadingsUnchecked) {
		t.Errorf("switch while unchecked: %v", err)
	}
	if _, err := m.Create("between", "services: {}\n", "PW=\"x\"\n"); err != nil {
		t.Fatal(err)
	}
	if got := m.EnvReading(ctx, "between"); got != envfile.Legacy {
		t.Errorf("a stack created while unchecked reads %s, want legacy", got)
	}
	m.Close()

	if _, err := database.ExecContext(ctx, `DROP TRIGGER fail_mark`); err != nil {
		t.Fatal(err)
	}
	m, err = NewManager(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.SetEnvReadingStore(NewEnvReadingStore(database))
	if err := m.MarkLegacyEnvs(ctx); err != nil {
		t.Fatal(err)
	}
	if m.EnvReadingsUnchecked() {
		t.Error("readings still unchecked after a start that succeeded")
	}
	for name, want := range map[string]envfile.Reading{"same": envfile.Compose, "quoted": envfile.Legacy, "between": envfile.Legacy} {
		if got := m.EnvReading(ctx, name); got != want {
			t.Errorf("after the retry %s reads %s, want %s", name, got, want)
		}
	}
}

func TestDeleteForgetsEnvReading(t *testing.T) {
	ctx := context.Background()
	m := newSumManager(t)
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	m.SetEnvReadingStore(NewEnvReadingStore(database))
	if _, err := m.Create("web", "services: {}\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := m.SetEnvReading(ctx, "web", envfile.Legacy); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create("web", "services: {}\n", ""); err != nil {
		t.Fatal(err)
	}
	if got := m.EnvReading(ctx, "web"); got != envfile.Compose {
		t.Errorf("a new stack with the name of a deleted one reads %s", got)
	}
}
