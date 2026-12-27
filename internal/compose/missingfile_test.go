package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A deploy whose env_file isn't in the stack folder says so, naming the
// missing file and not the first one the staged copy lacks.
func TestMissingEnvFileMessage(t *testing.T) {
	const yaml = "services:\n  a:\n    image: x\n    env_file: [.env, there.env]\n  b:\n    image: x\n    env_file: extra.env\n"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "there.env"), []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, missing := ReferencedFiles(t.Context(), dir, "demo", "", "", []byte(yaml), nil)
	if !IsMissingFile(missing) {
		t.Fatalf("ReferencedFiles: %v, want a missing file", missing)
	}
	staged, cleanup, err := NewStagingDir("", "dockmesh-demo-")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := os.WriteFile(filepath.Join(staged, "compose.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadProject(WithMissingFile(t.Context(), missing), staged, "demo", "")
	if err == nil || !strings.Contains(err.Error(), "env_file extra.env not found in the stack folder") {
		t.Errorf("load: %v", err)
	}
	// Another stack of the same request has its files.
	ctx := WithMissingFile(WithMissingFile(t.Context(), missing), nil)
	if HasMissingFile(ctx) {
		t.Error("the error stays on the context")
	}
}
