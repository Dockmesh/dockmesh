//go:build unix

package secrets

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLockRotationRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	s, err := New(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "key.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LockRotation(); err == nil {
		t.Fatal("lock taken through a symlink")
	}
}
