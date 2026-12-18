package adopt

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/projectfiles"
	"github.com/moby/moby/api/types/container"
)

func TestReadProjectFromLabels(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  web:\n    image: nginx\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	member := func(wd string) container.Summary {
		return container.Summary{Labels: map[string]string{labelProject: "shop", labelWorkingDir: wd}}
	}
	tests := []struct {
		name       string
		hostID     string
		containers []container.Summary
		want       error
	}{
		{"server host", "local", []container.Summary{member(dir), member(dir)}, nil},
		{"agent host", "agent-1", []container.Summary{member(dir)}, ErrProjectFilesAgent},
		{"two folders", "local", []container.Summary{member(dir), member(t.TempDir())}, ErrNoWorkingDir},
		{"no folder", "local", []container.Summary{member("")}, ErrNoWorkingDir},
		{"not running", "local", nil, ErrNoRunning},
		{"deployed by Dockmesh", "local", []container.Summary{{Labels: map[string]string{labelProject: "shop", labelWorkingDir: dir, labelManaged: "true"}}}, ErrNoRunning},
		{"system folder", "local", []container.Summary{member("/etc")}, projectfiles.ErrUnsafeDir},
		{"around a refused folder", "local", []container.Summary{member(data)}, projectfiles.ErrUnsafeDir},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Service{Hosts: &fakeHostSource{byID: map[string]*fakeHost{tt.hostID: {id: tt.hostID, containers: tt.containers}}}}
			p, err := s.ReadProject(context.Background(), tt.hostID, "shop", false, []string{filepath.Join(data, "stacks")})
			if tt.want == nil {
				if err != nil {
					t.Fatal(err)
				}
				if len(p.ComposeFiles) != 1 || p.ComposeFiles[0].Path != "compose.yaml" {
					t.Errorf("compose files %+v", p.ComposeFiles)
				}
				return
			}
			if !errors.Is(err, tt.want) {
				t.Errorf("err %v, want %v", err, tt.want)
			}
		})
	}
}
