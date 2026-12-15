package updater

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/moby/moby/api/types/container"
)

// sharedNetDocker runs stack "app" with a vpn container and an api
// container in its network. New vpn containers exit at once when broken.
type sharedNetDocker struct {
	mu      sync.Mutex
	broken  bool
	ids     map[string]string // name → ID
	created map[string]string // name → network mode
}

func (d *sharedNetDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, path, _ := strings.Cut(r.URL.Path, "/containers/")
	nameOf := func(ref string) string {
		for n, id := range d.ids {
			if id == ref || n == ref {
				return n
			}
		}
		return ""
	}
	ref, action, _ := strings.Cut(path, "/")
	name := nameOf(ref)
	switch {
	case path == "json":
		var out []map[string]any
		for n, id := range d.ids {
			out = append(out, map[string]any{"Id": id, "Names": []string{"/" + n}, "State": "running",
				"Labels": map[string]string{compose.LabelProject: "app", compose.LabelService: strings.Split(n, "-")[1]}})
		}
		_ = json.NewEncoder(w).Encode(out)
	case path == "create":
		var body struct{ HostConfig container.HostConfig }
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := r.URL.Query().Get("name")
		d.ids[n] = "new-" + n
		d.created[n] = string(body.HostConfig.NetworkMode)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"new-` + n + `"}`))
	case action == "rename":
		d.ids[r.URL.Query().Get("name")] = ref
		delete(d.ids, name)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete:
		delete(d.ids, name)
		w.WriteHeader(http.StatusNoContent)
	case action == "json":
		state := map[string]any{"Running": true, "Status": "running"}
		if d.broken && ref == "new-app-vpn-1" {
			state = map[string]any{"Running": false, "Status": "exited", "ExitCode": 1}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": ref, "Name": "/" + name, "Image": "sha256:x", "State": state,
			"Config": map[string]any{"Image": "x"}, "HostConfig": map[string]any{}})
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func TestUpdateRecreatesContainersInItsNetwork(t *testing.T) {
	vpn := composetypes.ServiceConfig{Name: "vpn"}
	vpn.Image = "x:1"
	api := composetypes.ServiceConfig{Name: "api"}
	api.Image, api.NetworkMode = "y:1", "service:vpn"
	proj := &composetypes.Project{Name: "app", Services: composetypes.Services{"vpn": vpn, "api": api}}
	tests := []struct {
		name   string
		broken bool
		want   string
	}{
		{"updated", false, "container:new-app-vpn-1"},
		// The old container runs again, but with a new network.
		{"update failed", true, "container:old-vpn"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &sharedNetDocker{broken: tt.broken, created: map[string]string{},
				ids: map[string]string{"app-vpn-1": "old-vpn", "app-api-1": "old-api"}}
			cli := fakeClient(t, d)
			_, err := (&Service{}).swapService(context.Background(), cli, &stackTarget{stack: "app", proj: proj, svc: &vpn}, "app-vpn-1", "x:2", "x:1")
			if (err != nil) != tt.broken {
				t.Fatalf("err = %v", err)
			}
			if got := d.created["app-api-1"]; got != tt.want {
				t.Errorf("api joined %q, want %q", got, tt.want)
			}
			if d.ids["app-api-1"] == "old-api" {
				t.Error("the old api container is still there")
			}
		})
	}
}
