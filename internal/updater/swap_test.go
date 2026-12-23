package updater

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/compose"
)

// fakeDocker records the container API calls a swap makes and fails
// the step named in failOn.
type fakeDocker struct {
	mu     sync.Mutex
	calls  []string
	failOn string
	// health is the State.Health of the new container, as JSON.
	health string
}

var apiVersion = regexp.MustCompile(`^/v[0-9.]+`)

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := apiVersion.ReplaceAllString(r.URL.Path, "")
	call := r.Method + " " + path
	if n := r.URL.Query().Get("name"); n != "" {
		call += "?name=" + n
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	fail := f.failOn != "" && strings.HasPrefix(call, f.failOn)
	f.mu.Unlock()
	if fail {
		http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasPrefix(call, "POST /containers/create"):
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"new"}`))
	case call == "GET /containers/new/json" && f.health != "":
		_, _ = w.Write([]byte(`{"Id":"new","State":{"Running":true,"Health":` + f.health + `}}`))
	case call == "GET /containers/new/json":
		_, _ = w.Write([]byte(`{"Id":"new","State":{"Running":true,"ExitCode":0}}`))
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeDocker) client(t *testing.T) *client.Client {
	t.Helper()
	return fakeClient(t, f)
}

// fakeClient is a Docker client talking to h.
func fakeClient(t *testing.T, h http.Handler) *client.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")), client.WithAPIVersion("1.43"))
	if err != nil {
		t.Fatal(err)
	}
	return cli
}

func oldContainer() *container.InspectResponse {
	return &container.InspectResponse{
		ID:         "old",
		Name:       "/web",
		State:      &container.State{Running: true},
		HostConfig: &container.HostConfig{},
		Config:     &container.Config{Image: "nginx:1.27"},
	}
}

func TestSwapContainerRestoresOldOnFailure(t *testing.T) {
	tests := []struct {
		failOn string
		want   []string
	}{
		{
			failOn: "POST /containers/create",
			want: []string{
				"POST /containers/old/rename?name=web-dmold-",
				"POST /containers/old/stop",
				"POST /containers/create?name=web",
				"POST /containers/old/rename?name=web",
				"POST /containers/old/start",
			},
		},
		{
			failOn: "POST /containers/new/start",
			want: []string{
				"POST /containers/old/rename?name=web-dmold-",
				"POST /containers/old/stop",
				"POST /containers/create?name=web",
				"POST /containers/new/start",
				"DELETE /containers/new",
				"POST /containers/old/rename?name=web",
				"POST /containers/old/start",
			},
		},
	}
	for _, tt := range tests {
		f := &fakeDocker{failOn: tt.failOn}
		cli := f.client(t)
		old := oldContainer()
		_, err := swapContainer(context.Background(), cli, old, standaloneSpec(old, "nginx:1.28", nil, nil))
		if err == nil {
			t.Fatalf("%s: swap succeeded", tt.failOn)
		}
		assertCalls(t, f.calls, tt.want)
	}
}

func TestSwapContainerRemovesOldAfterSuccess(t *testing.T) {
	f := &fakeDocker{}
	cli := f.client(t)
	old := oldContainer()
	id, err := swapContainer(context.Background(), cli, old, standaloneSpec(old, "nginx:1.28", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if id != "new" {
		t.Fatalf("id = %q", id)
	}
	last := f.calls[len(f.calls)-1]
	if last != "DELETE /containers/old" {
		t.Fatalf("last call = %q, want old container removed", last)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "DELETE /containers/old") && c != last {
			t.Fatalf("old container removed before the new one ran: %v", f.calls)
		}
	}
}

func TestSwapContainerMasksHealthcheckOutput(t *testing.T) {
	f := &fakeDocker{health: `{"Status":"unhealthy","Log":[{"Output":"login hunter2-long failed"}]}`}
	old := oldContainer()
	old.Config.Env = []string{"PW=hunter2-long"}
	old.Config.Healthcheck = &container.HealthConfig{Test: []string{"CMD", "check"}}
	_, err := swapContainer(context.Background(), f.client(t), old, standaloneSpec(old, "nginx:1.28", nil, nil))
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "login ******** failed") {
		t.Errorf("err = %v", err)
	}
}

// An image update of a stack hides the stack's values, but the message
// still names the service that didn't answer.
func TestSwapReplicaMasksHealthcheckOutput(t *testing.T) {
	proj, err := compose.LoadProject(t.Context(), writeCompose(t, `services:
  postgres: {image: postgres}
  web:
    image: nginx:1.27
    network_mode: none
    environment: {DB_HOST: postgres, USER_PART: hunter}
    healthcheck: {test: [CMD, check], interval: 1s, retries: 1}
x-other: ${PASSWORD}
`), "demo", "PASSWORD=hunter2-long")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeDocker{health: `{"Status":"unhealthy","Log":[{"Output":"postgres refused hunter2-long"}]}`}
	svc := proj.Services["web"]
	_, err = new(Service).swapReplica(t.Context(), f.client(t), &stackTarget{stack: "demo", proj: proj, svc: &svc}, "new", "nginx:1.28")
	if err == nil || !strings.Contains(err.Error(), "postgres refused ********") || strings.Contains(err.Error(), "2-long") {
		t.Errorf("err = %v", err)
	}
}

func writeCompose(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSwapContainerRefusesAutoRemove(t *testing.T) {
	f := &fakeDocker{}
	cli := f.client(t)
	old := oldContainer()
	old.HostConfig.AutoRemove = true
	if _, err := swapContainer(context.Background(), cli, old, standaloneSpec(old, "nginx:1.28", nil, nil)); err == nil {
		t.Fatal("swap of an auto-remove container succeeded")
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls made: %v", f.calls)
	}
}

func assertCalls(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("calls:\n got %v\nwant %v", got, want)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Fatalf("call %d = %q, want prefix %q\nall: %v", i, got[i], want[i], got)
		}
	}
}
