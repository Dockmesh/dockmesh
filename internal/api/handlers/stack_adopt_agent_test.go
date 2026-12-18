package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/projectfiles"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// agentDirHost is an agent host that reads its project folder itself, here
// from a local directory, and hands the answer over the wire form.
type agentDirHost struct{ composeDirHost }

func (a agentDirHost) ReadProjectFiles(_ context.Context, req agents.ProjectFilesReq) (*projectfiles.Project, error) {
	p, err := projectfiles.Read(req.Dir, projectfiles.Options{ConfigFiles: req.ConfigFiles, EnvFile: req.EnvFile, WithEnv: req.WithEnv})
	if err != nil {
		return nil, err
	}
	w, err := p.ToWire()
	if err != nil {
		return nil, err
	}
	return w.Project()
}

// A project adopted from an agent host keeps its referenced files, but the
// first deploy lists them for review: the preview showed them by name only.
// On the server's host they count as confirmed.
func TestAdoptFromProjectConfirmsOnlyServerFiles(t *testing.T) {
	for _, tt := range []struct {
		host      string
		confirmed bool
	}{{"local", true}, {"agent-1", false}} {
		t.Run(tt.host, func(t *testing.T) {
			dir := t.TempDir()
			writeProject(t, dir)
			var target host.Host = composeDirHost{id: tt.host, labels: projectLabels(dir)}
			if tt.host != "local" {
				target = agentDirHost{composeDirHost{id: tt.host, labels: projectLabels(dir)}}
			}
			e, mgr := newAdoptProjectEnv(t, target)
			if _, err := e.db.ExecContext(t.Context(), `INSERT INTO agents (id, name, status) VALUES (?, ?, 'online')`, "agent-1", "agent-1"); err != nil {
				t.Fatal(err)
			}
			e.h.Agents = agents.NewService(e.db, nil, "http://dockmesh.test", "")
			mgr.SetSumStore(stacks.NewSumStore(e.db))
			e.role("adopter", []rbac.Perm{rbac.PermStacksAdopt}, rbac.Scope{Type: rbac.ScopeHost, Host: tt.host})
			e.user("plain", "adopter")
			tok := e.login("plain").AccessToken
			rr := e.do(http.MethodPost, "/stacks/adopt/preview", tok, map[string]any{"name": "shop", "host_id": tt.host})
			if rr.Code != http.StatusOK {
				t.Fatalf("preview %d %s", rr.Code, rr.Body)
			}
			var p adoptPreviewResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &p); err != nil {
				t.Fatal(err)
			}
			rr = e.do(http.MethodPost, "/stacks/adopt", tok, map[string]any{"name": "shop", "host_id": tt.host, "compose": p.Compose,
				"from_project": map[string]any{"sum": p.Sum}})
			if rr.Code != http.StatusCreated {
				t.Fatalf("adopt %d %s", rr.Code, rr.Body)
			}
			got, err := mgr.ConfirmedEnvFiles("shop")
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(got, "stack.env") != tt.confirmed {
				t.Errorf("confirmed files %v, want stack.env confirmed: %v", got, tt.confirmed)
			}
		})
	}
}
