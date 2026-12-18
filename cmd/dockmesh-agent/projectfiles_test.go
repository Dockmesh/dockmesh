package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/projectfiles"
)

// The agent reads a project folder on its host with the server's rules and
// never its own data or stacks folders, nor a folder around them.
func TestAgentReadProject(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	dirs := stackDirs{current: filepath.Join(root, "stacks"), earlier: []string{filepath.Join(root, "old-stacks")}}
	project := filepath.Join(root, "projects", "shop")
	for _, d := range []string{filepath.Join(data, "x"), filepath.Join(dirs.current, "app"), filepath.Join(dirs.earlier[0], "app"), project} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "compose.yaml"), []byte("services:\n  web:\n    image: nginx\n    env_file: app.env\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, "app.env"), []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := agentReadProject(agents.ProjectFilesReq{Dir: project}, data, dirs)
	if err != nil {
		t.Fatal(err)
	}
	p, err := w.Project()
	if err != nil || len(p.Files) != 1 || p.Files[0].Path != "app.env" {
		t.Fatalf("project %+v, %v", p, err)
	}
	for _, dir := range []string{filepath.Join(data, "x"), filepath.Join(dirs.current, "app"), filepath.Join(dirs.earlier[0], "app"), root, "/etc"} {
		if _, err := agentReadProject(agents.ProjectFilesReq{Dir: dir}, data, dirs); !errors.Is(err, projectfiles.ErrUnsafeDir) {
			t.Errorf("%s: %v", dir, err)
		}
	}
	// The server's own folders, for an agent on the server's machine.
	if _, err := agentReadProject(agents.ProjectFilesReq{Dir: project, Refused: []string{filepath.Join(project, "server-data")}}, data, dirs); !errors.Is(err, projectfiles.ErrUnsafeDir) {
		t.Errorf("around a server folder: %v", err)
	}
}
