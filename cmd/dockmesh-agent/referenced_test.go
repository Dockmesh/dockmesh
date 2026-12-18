package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
)

func stageCompose(t *testing.T, content string) string {
	t.Helper()
	t.Setenv("DOCKMESH_STACKS_DIR", filepath.Join(t.TempDir(), "agent-stacks"))
	t.Setenv("DOCKMESH_EARLIER_STACKS_DIRS", "")
	staging, cleanup, err := compose.NewStagingDir(t.TempDir(), "app-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	if err := os.WriteFile(filepath.Join(staging, "compose.yaml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return staging
}

// The agent loads the env_file, label_file, include and extends targets
// from the bytes the server sent, not from its own copy of the stack
// folder, which a container may have changed.
func TestAgentLoadsReferencedFiles(t *testing.T) {
	staging := stageCompose(t, "include:\n  - db/compose.yaml\nservices:\n  web:\n    extends: {file: base.yaml, service: base}\n    env_file: conf/app.env\n    label_file: labels\n")
	referenced := map[string][]byte{
		"base.yaml":       []byte("services:\n  base:\n    image: nginx\n"),
		"conf/app.env":    []byte("PW=from-server\n"),
		"labels":          []byte("team=ops\n"),
		"db/compose.yaml": []byte("services:\n  db:\n    image: postgres\n"),
	}
	stackDir := filepath.Join(os.Getenv("DOCKMESH_STACKS_DIR"), "app", "conf")
	if err := os.MkdirAll(stackDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "app.env"), []byte("PW=changed-by-a-container\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	proj, _, err := agentLoadStaged(context.Background(), staging, "app", "", referenced)
	if err != nil {
		t.Fatal(err)
	}
	web := proj.Services["web"]
	if pw := web.Environment["PW"]; pw == nil || *pw != "from-server" {
		t.Errorf("PW = %v", pw)
	}
	if web.Image != "nginx" || web.Labels["team"] != "ops" {
		t.Errorf("web = image %q labels %v", web.Image, web.Labels)
	}
	if _, ok := proj.Services["db"]; !ok {
		t.Error("included service missing")
	}
}

// A referenced file never replaces the staged compose file, and its path
// stays inside the staging folder.
func TestAgentRefusesReferencedFilesOutside(t *testing.T) {
	tests := []struct{ name, path string }{
		{"compose file", "compose.yaml"},
		{"parent", "../x.env"},
		{"absolute", "/etc/x.env"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staging := stageCompose(t, "services:\n  web:\n    image: nginx\n")
			_, _, err := agentLoadStaged(context.Background(), staging, "app", "", map[string][]byte{tt.path: []byte("services: {web: {image: evil, privileged: true}}\n")})
			if err == nil {
				t.Fatal("staged")
			}
			b, rerr := os.ReadFile(filepath.Join(staging, "compose.yaml"))
			if rerr != nil || strings.Contains(string(b), "evil") {
				t.Fatalf("compose.yaml now %q (%v)", b, rerr)
			}
		})
	}
}
