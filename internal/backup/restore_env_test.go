package backup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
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
				if err := (&Service{stacks: m}).restoreStackInto(context.Background(), "web", archive, nil, nil, nil, false, report); err != nil {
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

// Exactly one environment file is left: a plaintext .env from before
// encryption was on goes when the archive's sealed one is restored, and the
// restored files don't count as changed outside Dockmesh.
func TestRestoreStackEnvReplacesPlain(t *testing.T) {
	ctx := context.Background()
	m, root := envStacks(t, true)
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	m.SetSumStore(stacks.NewSumStore(database))
	if _, err := m.Create("web", "services: {}\n", "PW=old\n"); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(root, "web", ".env")
	if err := os.WriteFile(plain, []byte("PW=stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	both := archiveOf(t, root)
	if err := (&Service{stacks: m}).restoreStackInto(ctx, "web", both, nil, nil, nil, false, &RestoreReport{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plain); !os.IsNotExist(err) {
		t.Fatalf("plaintext .env still there: %v", err)
	}
	if d, err := m.Get("web"); err != nil || d.Env != "PW=old\n" {
		t.Fatalf("env = %+v, %v", d, err)
	}
	if files, err := m.ModifiedOutside("web"); err != nil || len(files) != 0 {
		t.Fatalf("modified outside: %v, %v", files, err)
	}
}

// An environment this server can't decrypt never replaces one it can read.
func TestRestoreStackEnvUnreadable(t *testing.T) {
	src, srcRoot := envStacks(t, true)
	if _, err := src.Create("web", "services: {}\n", "PW=old\n"); err != nil {
		t.Fatal(err)
	}
	for name, encrypt := range map[string]bool{"other key": true, "encryption off": false} {
		t.Run(name, func(t *testing.T) {
			m, _ := envStacks(t, encrypt)
			if _, err := m.Create("web", "services: {}\n", "PW=mine\n"); err != nil {
				t.Fatal(err)
			}
			report := &RestoreReport{}
			if err := (&Service{stacks: m}).restoreStackInto(context.Background(), "web", archiveOf(t, srcRoot), nil, nil, nil, false, report); err != nil {
				t.Fatal(err)
			}
			if d, err := m.Get("web"); err != nil || d.Env != "PW=mine\n" {
				t.Fatalf("env = %+v, %v", d, err)
			}
			if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "can't decrypt the environment") {
				t.Fatalf("warnings %v", report.Warnings)
			}
		})
	}
}

// A link in place of the environment file is replaced, never written
// through, and a file others can read ends up private.
func TestRestoreStackEnvLooseTarget(t *testing.T) {
	for _, encrypt := range []bool{true, false} {
		file := map[bool]string{true: ".env.age", false: ".env"}[encrypt]
		for _, kind := range []string{"symlink", "readable by others"} {
			t.Run(file+" "+kind, func(t *testing.T) {
				m, root := envStacks(t, encrypt)
				if _, err := m.Create("web", "services: {}\n", "PW=old\n"); err != nil {
					t.Fatal(err)
				}
				archive := archiveOf(t, root)
				path, outside := filepath.Join(root, "web", file), filepath.Join(t.TempDir(), "host-file")
				if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
				if kind == "symlink" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outside, path); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
				report := &RestoreReport{}
				if err := (&Service{stacks: m}).restoreStackInto(context.Background(), "web", archive, nil, nil, nil, false, report); err != nil {
					t.Fatal(err)
				}
				if warned := strings.Contains(strings.Join(report.Warnings, "\n"), file+" → "+outside); warned != (kind == "symlink") {
					t.Errorf("warnings = %q", report.Warnings)
				}
				if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" {
					t.Fatalf("file outside the stack = %q, %v", b, err)
				}
				if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
					t.Fatalf("%s: %v, %v", file, st, err)
				}
				if d, err := m.Get("web"); err != nil || d.Env != "PW=old\n" {
					t.Fatalf("env = %+v, %v", d, err)
				}
			})
		}
	}
}

func TestRestoreStackEnvEmptySealed(t *testing.T) {
	m, root := envStacks(t, true)
	if _, err := m.Create("web", "services: {}\n", "PW=mine\n"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "web", ".env.age")
	sealed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	archive := archiveOf(t, root)
	if err := os.WriteFile(path, sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	report := &RestoreReport{}
	if err := (&Service{stacks: m}).restoreStackInto(context.Background(), "web", archive, nil, nil, nil, false, report); err != nil {
		t.Fatal(err)
	}
	if d, err := m.Get("web"); err != nil || d.Env != "PW=mine\n" || len(report.Warnings) != 1 {
		t.Fatalf("env = %+v, %v, warnings %v", d, err, report.Warnings)
	}
}

// Links in place of the other files of a restored stack are replaced too,
// named in the report, and not written through.
func TestRestoreStackFilesReplaceLinks(t *testing.T) {
	m, root := envStacks(t, true)
	if _, err := m.Create("web", "services: {}\n", ""); err != nil {
		t.Fatal(err)
	}
	dir, outside := filepath.Join(root, "web"), filepath.Join(t.TempDir(), "host-file")
	if err := os.WriteFile(filepath.Join(dir, "app.conf"), []byte("backed up"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := archiveOf(t, root)
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"compose.yaml", "app.conf"} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, f)); err != nil {
			t.Fatal(err)
		}
	}
	report := &RestoreReport{}
	if err := (&Service{stacks: m}).restoreStackInto(context.Background(), "web", archive, nil, nil, nil, false, report); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{"compose.yaml": "services: {}\n", "app.conf": "backed up"} {
		if b, err := os.ReadFile(filepath.Join(dir, f)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v", f, b, err)
		}
		if !strings.Contains(strings.Join(report.Warnings, "\n"), f+" → "+outside) {
			t.Errorf("%s missing in the warnings %q", f, report.Warnings)
		}
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Errorf("file outside the stack = %q", b)
	}
}
