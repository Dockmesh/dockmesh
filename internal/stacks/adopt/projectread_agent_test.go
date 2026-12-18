package adopt

import (
	"context"
	"errors"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/projectfiles"
	"github.com/moby/moby/api/types/container"
)

// readingHost is an agent host that reads project folders itself.
type readingHost struct {
	*fakeHost
	got []agents.ProjectFilesReq
	err error
}

func (r *readingHost) ReadProjectFiles(_ context.Context, req agents.ProjectFilesReq) (*projectfiles.Project, error) {
	r.got = append(r.got, req)
	if r.err != nil {
		return nil, r.err
	}
	return &projectfiles.Project{Dir: req.Dir, Compose: []byte("services: {}\n"), ComposeFiles: []projectfiles.File{{Path: "compose.yaml"}}}, nil
}

type readingSource struct{ h *readingHost }

func (s readingSource) Pick(string) (ContainerLister, error) { return s.h, nil }
func (s readingSource) List(context.Context) ([]host.Info, error) {
	return nil, nil
}

// On an agent host the agent reads the folder the labels name; the server
// never opens that path on its own disk.
func TestReadProjectOnAgentHost(t *testing.T) {
	labels := map[string]string{
		labelProject: "shop", labelWorkingDir: "/srv/shop",
		labelConfigFiles: "/srv/shop/compose.yaml, /srv/shop/compose.prod.yaml", labelEnvFile: "/srv/shop/.env",
	}
	h := &readingHost{fakeHost: &fakeHost{id: "agent-1", containers: []container.Summary{{Labels: labels}}}}
	s := &Service{Hosts: readingSource{h}}
	p, err := s.ReadProject(context.Background(), "agent-1", "shop", true, []string{"/srv"})
	if err != nil {
		t.Fatal(err)
	}
	want := agents.ProjectFilesReq{Dir: "/srv/shop", ConfigFiles: []string{"/srv/shop/compose.yaml", "/srv/shop/compose.prod.yaml"}, EnvFile: "/srv/shop/.env", WithEnv: true}
	if len(h.got) != 1 || h.got[0].Dir != want.Dir || h.got[0].EnvFile != want.EnvFile || !h.got[0].WithEnv ||
		len(h.got[0].ConfigFiles) != 2 || h.got[0].ConfigFiles[1] != want.ConfigFiles[1] || p.Dir != "/srv/shop" {
		t.Fatalf("asked %+v, got %+v", h.got, p)
	}

	h.err = host.ErrProjectFilesAgentOld
	if _, err := s.ReadProject(context.Background(), "agent-1", "shop", false, nil); !errors.Is(err, ErrProjectFilesAgent) {
		t.Errorf("old agent: %v", err)
	}
}
