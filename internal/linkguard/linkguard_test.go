package linkguard

import (
	"os"
	"path/filepath"
	"testing"
)

func setup(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		"dockmesh/data/dockmesh.db", "dockmesh/stacks/web/.env", "dockmesh/stacks/web/conf/a.env",
		"dockmesh/stacks/loose.env", "keys/dockmesh.key", "keys/dockmesh.key.old", "keys/app.env", "shared/app.env",
	} {
		p := filepath.Join(base, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := current.Load()
	t.Cleanup(func() { current.Store(before) })
	Set(Paths{
		StackRoots: []string{filepath.Join(base, "dockmesh/stacks"), ""},
		Dirs:       []string{filepath.Join(base, "dockmesh"), "/"},
		Files:      []string{filepath.Join(base, "keys/dockmesh.key"), ""},
	})
	return base
}

func TestLocate(t *testing.T) {
	base := setup(t)
	for path, want := range map[string]Place{
		"dockmesh/data/dockmesh.db":      {Own: true},
		"dockmesh/dockmesh.env":          {Own: true},
		"dockmesh/stacks":                {Own: true},
		"dockmesh/stacks/web":            {Stack: "web", Rel: "."},
		"dockmesh/stacks/web/.env":       {Stack: "web", Rel: ".env"},
		"dockmesh/stacks/web/conf/a.env": {Stack: "web", Rel: "conf/a.env"},
		"dockmesh/stacks/loose.env":      {},
		"keys/dockmesh.key":              {Own: true},
		"keys/dockmesh.key.old":          {Own: true},
		"keys/app.env":                   {},
		"shared/app.env":                 {},
	} {
		if got := Locate(filepath.Join(base, path)); got != want {
			t.Errorf("%s: %+v, want %+v", path, got, want)
		}
	}
	for _, path := range []string{"/proc/self/environ", "/proc/1/root/etc/passwd", "/dev/stdin", "/sys/kernel", "pipe:[1]"} {
		if got := Locate(path); !got.Own {
			t.Errorf("%s: %+v, want Dockmesh's own", path, got)
		}
	}
	if got := Locate(filepath.Join(base, "shared/app.env"), base); got != (Place{Stack: "shared", Rel: "app.env"}) {
		t.Errorf("with an extra root: %+v", got)
	}
}

func TestContains(t *testing.T) {
	base := setup(t)
	for path, want := range map[string]bool{
		"/": true, base: true, filepath.Join(base, "dockmesh"): true, filepath.Join(base, "keys"): true,
		filepath.Join(base, "shared"): false, filepath.Join(base, "dock"): false,
	} {
		if got := Contains(path); got != want {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
	}
}

func TestRealPath(t *testing.T) {
	base := setup(t)
	link := filepath.Join(base, "shared/link")
	target := filepath.Join(base, "shared/app.env")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(link)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// What the name leads to by now doesn't matter.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "keys/app.env"), link); err != nil {
		t.Fatal(err)
	}
	if p, ok, err := descriptorPath(f); ok && (err != nil || p != target) {
		t.Errorf("path %q (%v)", p, err)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if p, err := RealPath(f, link); err == nil {
		t.Errorf("a removed file lies at %q", p)
	}
}
