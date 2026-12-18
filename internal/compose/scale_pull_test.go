package compose

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/client"
)

// Before a scale adds replicas, images that are missing on the host, a
// hook's included, are pulled with the registry credentials; one that is
// there is never pulled again, also with pull_policy: always, so new
// replicas run the image the others run.
func TestScalePullsOnlyMissingImages(t *testing.T) {
	var mu sync.Mutex
	pulled := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/images/"):
			if strings.Contains(r.URL.Path, "hook") {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"No such image"}`))
				return
			}
			_, _ = w.Write([]byte(`{"Id":"sha256:abc"}`))
		case strings.HasSuffix(r.URL.Path, "/images/create"):
			mu.Lock()
			pulled[r.URL.Query().Get("fromImage")] = r.Header.Get("X-Registry-Auth")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":"done"}` + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")), client.WithAPIVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	proj := &composetypes.Project{Name: "demo", Services: composetypes.Services{
		"web": {Name: "web", Image: "registry.example/web:1", PullPolicy: "always",
			PreStart: []composetypes.PreStartHook{{ContainerSpec: composetypes.ContainerSpec{Image: "registry.example/hook:1"}}}},
	}}
	ctx := WithRegistryAuth(WithEngine(context.Background(), EngineCompose), map[string]string{
		"registry.example/hook:1": "hook-cred", "registry.example/web:1": "web-cred",
	})
	if err := (&Service{}).pullNeeded(ctx, cli, proj, []string{"web"}, true); err != nil {
		t.Fatal(err)
	}
	if len(pulled) != 1 || pulled["registry.example/hook"] != "hook-cred" {
		t.Fatalf("pulled %v, want only the hook image with its credentials", pulled)
	}
}
