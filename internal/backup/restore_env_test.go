package backup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

func envStacks(t *testing.T, encrypt bool) (*stacks.Manager, string) {
	t.Helper()
	sec, err := secrets.New(filepath.Join(t.TempDir(), "key"), encrypt)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	m, err := stacks.NewManager(root, sec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m, root
}

func archiveOf(t *testing.T, root string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	if _, err := tarStackWithVolumes(context.Background(), &fakeHost{}, nil, filepath.Join(root, "web"), "web", stackEnv{}, &buf); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// A restored stack has the environment of the backup, whether the archive
// holds it encrypted or plain and whatever the stack has now.
func TestRestoreStackEnv(t *testing.T) {
	const compose = "services:\n  web:\n    image: nginx\n"
	for _, encrypt := range []bool{true, false} {
		for name, change := range map[string]func(*testing.T, *stacks.Manager){
			"changed since": func(t *testing.T, m *stacks.Manager) {
				if _, err := m.Update("web", compose, "PW=new\n"); err != nil {
					t.Fatal(err)
				}
			},
			"deleted since": func(t *testing.T, m *stacks.Manager) {
				if err := m.Delete(context.Background(), "web"); err != nil {
					t.Fatal(err)
				}
			},
		} {
			file := map[bool]string{true: ".env.age", false: ".env"}[encrypt]
			t.Run(file+" "+name, func(t *testing.T) {
				m, root := envStacks(t, encrypt)
				if _, err := m.Create("web", compose, "PW=old\n"); err != nil {
					t.Fatal(err)
				}
				archive := archiveOf(t, root)
				change(t, m)
				report := &RestoreReport{}
				if err := (&Service{stacks: m}).restoreStackInto(context.Background(), "web", archive, nil, nil, false, report); err != nil {
					t.Fatal(err)
				}
				d, err := m.Get("web")
				if err != nil || d.Env != "PW=old\n" {
					t.Fatalf("env after the restore = %+v, %v", d, err)
				}
				if len(report.Warnings) != 0 {
					t.Errorf("warnings %v", report.Warnings)
				}
				if st, err := os.Stat(filepath.Join(root, "web", file)); err != nil || st.Mode().Perm() != 0o600 {
					t.Errorf("%s: %v, %v", file, st, err)
				}
			})
		}
	}
}

// An environment sealed by another server's key is kept as it is and the
// restore says that it can't be read.
func TestRestoreStackEnvOtherKey(t *testing.T) {
	src, srcRoot := envStacks(t, true)
	if _, err := src.Create("web", "services: {}\n", "PW=old\n"); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(srcRoot, "web", ".env.age"))
	if err != nil {
		t.Fatal(err)
	}
	m, root := envStacks(t, true)
	report := &RestoreReport{}
	if err := (&Service{stacks: m}).restoreStackInto(context.Background(), "web", archiveOf(t, srcRoot), nil, nil, false, report); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "web", ".env.age")); err != nil || !bytes.Equal(got, want) {
		t.Fatalf(".env.age changed: %v", err)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "encryption key can't open it") {
		t.Fatalf("warnings %v", report.Warnings)
	}
}
