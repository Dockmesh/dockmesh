package stacks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/secrets"
)

const linkCompose = "services:\n  web:\n    image: nginx:1.27\n"

// Every file a save writes, with an entry a container put in its place:
// the save goes through, the stack holds the new content in a regular
// file, what a link pointed to stays as it was, the deployers are told and
// the next deploy needs no confirmation.
func TestSaveReplacesPlantedEntries(t *testing.T) {
	plants := map[string]func(t *testing.T, path, outside string){
		"link outside": func(t *testing.T, path, outside string) { symlink(t, outside, path) },
		"link inside":  func(t *testing.T, path, _ string) { symlink(t, "data.txt", path) },
		"broken link":  func(t *testing.T, path, _ string) { symlink(t, "/nowhere/at/all", path) },
		"FIFO": func(t *testing.T, path, _ string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	saves := map[string]func(m *Manager) (*Detail, error){
		"update": func(m *Manager) (*Detail, error) { return m.Update("web", linkCompose, "B=2\n") },
		"forced save": func(m *Manager) (*Detail, error) {
			d, _, err := m.Save("web", SaveInput{Compose: linkCompose, Env: "B=2\n", ComposeVersion: "x", EnvVersion: "x", Force: true})
			return d, err
		},
	}
	for _, encrypt := range []bool{false, true} {
		files := []string{"compose.yaml", ".env"}
		if encrypt {
			files = append(files, ".env.age")
		}
		for _, file := range files {
			for plant, put := range plants {
				for save, run := range saves {
					t.Run(strings.Join([]string{map[bool]string{true: "encrypted", false: "plain"}[encrypt], file, plant, save}, "/"), func(t *testing.T) {
						m := newSumManager(t)
						sec, err := secrets.New(filepath.Join(t.TempDir(), "key"), encrypt)
						if err != nil {
							t.Fatal(err)
						}
						m.secrets = sec
						m.SetNotices(notices.NewService(m.sums.db))
						if _, err := m.Create("web", linkCompose, "A=1\n"); err != nil {
							t.Fatal(err)
						}
						dir, outside := filepath.Join(m.Root(), "web"), filepath.Join(t.TempDir(), "outside")
						write(t, outside, "keep")
						write(t, filepath.Join(dir, "data.txt"), "data")
						path := filepath.Join(dir, file)
						if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
							t.Fatal(err)
						}
						put(t, path, outside)

						d, err := run(m)
						if err != nil {
							t.Fatal(err)
						}
						if len(d.ReplacedLinks) != 1 || d.ReplacedLinks[0].File != file {
							t.Errorf("replaced links %v, want %s", d.ReplacedLinks, file)
						}
						if b, _ := os.ReadFile(outside); string(b) != "keep" {
							t.Errorf("the outside file holds %q", b)
						}
						if b, _ := os.ReadFile(filepath.Join(dir, "data.txt")); string(b) != "data" {
							t.Errorf("data.txt holds %q", b)
						}
						got, err := m.Get("web")
						if err != nil || got.Compose != linkCompose || got.Env != "B=2\n" {
							t.Errorf("stack holds %+v (%v)", got, err)
						}
						for _, f := range []string{"compose.yaml", ".env", ".env.age"} {
							if fi, err := os.Lstat(filepath.Join(dir, f)); err == nil && !fi.Mode().IsRegular() {
								t.Errorf("%s is %v", f, fi.Mode())
							}
						}
						if changed, err := m.ModifiedOutside("web"); err != nil || len(changed) != 0 {
							t.Errorf("deploy asks about %v (%v)", changed, err)
						}
						var body string
						if err := m.sums.db.QueryRow(`SELECT body FROM notices WHERE key = ? AND resolved_at IS NULL`, linksReplacedNoticeKey("web")).Scan(&body); err != nil || !strings.Contains(body, file) {
							t.Errorf("notice %q (%v)", body, err)
						}
					})
				}
			}
		}
	}
}

// Someone who links .env on purpose reads it through the link, saves
// without a conflict and gets the content in a file of its own.
func TestSaveOfALinkedEnv(t *testing.T) {
	m, dir, _ := saveFixture(t)
	shared := filepath.Join(t.TempDir(), "shared.env")
	write(t, shared, "SHARED=1\n")
	if err := os.Remove(filepath.Join(dir, ".env")); err != nil {
		t.Fatal(err)
	}
	symlink(t, shared, filepath.Join(dir, ".env"))
	loaded, err := m.Get("app")
	if err != nil || loaded.Env != "SHARED=1\n" {
		t.Fatalf("loaded %+v (%v)", loaded, err)
	}
	d, _, err := m.Save("app", SaveInput{Compose: "a: 2\n", Env: loaded.Env, ComposeVersion: loaded.ComposeVersion, EnvVersion: loaded.EnvVersion})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.ReplacedLinks) != 1 || d.ReplacedLinks[0].Target != shared {
		t.Errorf("replaced links %v", d.ReplacedLinks)
	}
	// A save that doesn't touch .env leaves the link.
	envPath := filepath.Join(dir, ".env")
	if err := os.Remove(envPath); err != nil {
		t.Fatal(err)
	}
	symlink(t, shared, envPath)
	if d, err := m.UpdateCompose("app", "a: 3\n"); err != nil || len(d.ReplacedLinks) != 0 {
		t.Errorf("compose-only save: %+v (%v)", d, err)
	}
	if target, err := os.Readlink(envPath); err != nil || target != shared {
		t.Errorf("link %q (%v)", target, err)
	}
}

// A container that mounts the single file sees a save, and the file keeps
// its mode.
func TestSaveWritesRegularFilesInPlace(t *testing.T) {
	m, dir, _ := saveFixture(t)
	for _, f := range []string{"compose.yaml", ".env"} {
		if err := os.Chmod(filepath.Join(dir, f), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(dir, f), filepath.Join(dir, f+".mounted")); err != nil {
			t.Fatal(err)
		}
	}
	if d, err := m.Update("app", "a: 2\n", "K=2\n"); err != nil || len(d.ReplacedLinks) != 0 {
		t.Fatalf("%+v (%v)", d, err)
	}
	for f, want := range map[string]string{"compose.yaml": "a: 2\n", ".env": "K=2\n"} {
		if b, _ := os.ReadFile(filepath.Join(dir, f+".mounted")); string(b) != want {
			t.Errorf("mounted %s holds %q", f, b)
		}
		if fi, err := os.Stat(filepath.Join(dir, f)); err != nil || fi.Mode().Perm() != 0o640 {
			t.Errorf("%s: %v (%v)", f, fi.Mode(), err)
		}
	}
}

// Only the last replacement is shown, and the notice goes with the stack.
func TestReplacedLinksNotice(t *testing.T) {
	m := newSumManager(t)
	n := notices.NewService(m.sums.db)
	m.SetNotices(n)
	if _, err := m.Create("web", linkCompose, ""); err != nil {
		t.Fatal(err)
	}
	dir, _ := m.Dir("web")
	for _, f := range []string{"compose.yaml", ".env"} {
		_ = os.Remove(filepath.Join(dir, f))
		symlink(t, "/nowhere", filepath.Join(dir, f))
		if _, err := m.Update("web", linkCompose, "A=1\n"); err != nil {
			t.Fatal(err)
		}
		var body string
		if err := m.sums.db.QueryRow(`SELECT body FROM notices WHERE resolved_at IS NULL`).Scan(&body); err != nil || !strings.Contains(body, f+" → /nowhere") {
			t.Errorf("notice after %s: %q (%v)", f, body, err)
		}
	}
	if err := m.Delete(context.Background(), "web"); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := m.sums.db.QueryRow(`SELECT COUNT(*) FROM notices WHERE resolved_at IS NULL`).Scan(&open); err != nil || open != 0 {
		t.Errorf("%d notices open after the delete (%v)", open, err)
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
