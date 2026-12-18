package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The compose files go to the server merged in the request, so the bundle
// leaves all of them out, the override too; .env only with --with-env.
func TestBuildBundleLeavesComposeFilesOut(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"compose.yaml": "services: {}\n", "compose.override.yaml": "services: {}\n",
		".env": "A=1\n", "stack.env": "B=2\n", "conf/app.ini": "x\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, withEnv := range []bool{false, true} {
		_, files, _, err := buildBundle(dir, []string{"compose.yaml", "compose.override.yaml"}, withEnv, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"conf/app.ini", "stack.env"}
		if withEnv {
			want = []string{".env", "conf/app.ini", "stack.env"}
		}
		slices.Sort(files)
		for i := range files {
			files[i] = filepath.ToSlash(files[i])
		}
		if !slices.Equal(files, want) {
			t.Errorf("with env %v: %v, want %v", withEnv, files, want)
		}
	}
}
