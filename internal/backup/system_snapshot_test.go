package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
)

// The database copy of a system backup is private while it exists and gone
// afterwards.
func TestSystemBackupDatabaseCopyIsPrivate(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	data := t.TempDir()
	database, err := dbtest.Open(filepath.Join(data, "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	w := writerFunc(func(p []byte) (int, error) {
		copies, _ := filepath.Glob(filepath.Join(tmp, "dockmesh-backup-*.db"))
		if len(copies) != 1 {
			t.Fatalf("copies: %v", copies)
		}
		if fi, err := os.Stat(copies[0]); err != nil || fi.Mode().Perm() != 0o600 || fi.Size() == 0 {
			t.Errorf("copy: %v %v", fi, err)
		}
		return len(p), nil
	})
	paths := SystemPaths{DBPath: filepath.Join(data, "dockmesh.db"), StacksRoot: t.TempDir(), DataDir: data}
	if _, err := tarSystem(context.Background(), database, paths, nil, w); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
