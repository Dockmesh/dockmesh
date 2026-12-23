package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/opencontainers/go-digest"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/imagecheck"
	"github.com/dockmesh/dockmesh/internal/pki"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/settings"
	"github.com/dockmesh/dockmesh/internal/updater"
)

// checkHost runs one container of nginx:1 pulled at an old digest.
type checkHost struct {
	host.Host
	id string
}

func (h checkHost) ID() string { return h.id }
func (h checkHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return []container.Summary{{ID: "c-" + h.id, Image: "nginx:1", ImageID: "sha256:i"}}, nil
}
func (h checkHost) ListImages(context.Context, bool) ([]image.Summary, error) {
	return []image.Summary{{ID: "sha256:i", RepoDigests: []string{"nginx@" + digest.FromString("old").String()}}}, nil
}

type checkHosts []string

func (c checkHosts) List(context.Context) ([]host.Info, error) {
	var out []host.Info
	for _, id := range c {
		out = append(out, host.Info{ID: id, Name: "name-" + id, Status: "online"})
	}
	return out, nil
}
func (checkHosts) Pick(id string) (host.Host, error) { return checkHost{id: id}, nil }
func (checkHosts) DaemonInfo(context.Context, string) (*agents.DaemonInfo, error) {
	return nil, nil
}
func (checkHosts) ImageDigests(context.Context, string, agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error) {
	return agents.SwarmImageCheckResp{}, host.ErrAgentNoImageDigests
}
func (checkHosts) SwarmServices(context.Context, string) (agents.SwarmServicesResp, error) {
	return agents.SwarmServicesResp{}, nil
}

type newDigestRegistry struct{}

func (newDigestRegistry) Head(context.Context, string, string) (imagecheck.Manifest, error) {
	return imagecheck.Manifest{Digest: digest.FromString("new").String()}, nil
}
func (newDigestRegistry) Tags(context.Context, string, string) ([]string, error) {
	return nil, nil
}
func (newDigestRegistry) Platforms(context.Context, string, string, string) (map[string]string, error) {
	return nil, nil
}

func checkedWatcher(t *testing.T, hosts ...string) *updater.Watcher {
	t.Helper()
	w := updater.NewWatcher(nil, 0)
	w.SetHosts(checkHosts(hosts))
	w.SetRegistry(newDigestRegistry{})
	t.Cleanup(w.Stop)
	if _, started := w.CheckNow("setup", nil); !started {
		t.Fatal("check did not start")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, targets := w.Results(func(string, string) bool { return true }); len(targets) == len(hosts) {
			return w
		}
		if time.Now().After(deadline) {
			t.Fatal("check did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func imagesAccess(scopes ...rbac.Scope) *rbac.Access {
	return &rbac.Access{Authenticated: true, Grants: []rbac.Grant{{
		Perms:  map[rbac.Perm]bool{rbac.PermImagesView: true, rbac.PermImagesCreate: true},
		Scopes: scopes,
	}}}
}

func asCaller(r *http.Request, acc *rbac.Access) *http.Request {
	return r.WithContext(middleware.WithIdentity(r.Context(), middleware.Identity{UserID: "u1", Access: acc}))
}

func TestImageUpdateChecksByScope(t *testing.T) {
	h := &Handlers{UpdateWatcher: checkedWatcher(t, "local", "a1")}
	tests := []struct {
		name  string
		acc   *rbac.Access
		hosts []string
	}{
		{"unscoped", imagesAccess(), []string{"a1", "local"}},
		{"host a1", imagesAccess(rbac.Scope{Type: rbac.ScopeHost, Host: "a1"}), []string{"a1"}},
		{"other host", imagesAccess(rbac.Scope{Type: rbac.ScopeHost, Host: "a9"}), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ListImageUpdateChecks(rec, asCaller(httptest.NewRequest(http.MethodGet, "/api/v1/images/update-checks", nil), tt.acc))
			var out imageUpdateChecks
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range out.Checks {
				if !c.UpdateAvailable {
					t.Errorf("%s shows no update", c.HostID)
				}
				got = append(got, c.HostID)
			}
			if strings.Join(got, ",") != strings.Join(tt.hosts, ",") || len(out.Targets) != len(tt.hosts) {
				t.Errorf("checks on %v, %d targets; want %v", got, len(out.Targets), tt.hosts)
			}

			rec = httptest.NewRecorder()
			h.ListImageUpdates(rec, asCaller(httptest.NewRequest(http.MethodGet, "/api/v1/images/updates?host=a1", nil), tt.acc))
			var byRef map[string]updater.UpdateInfo
			if err := json.Unmarshal(rec.Body.Bytes(), &byRef); err != nil {
				t.Fatal(err)
			}
			wantA1 := strings.Contains(strings.Join(tt.hosts, ","), "a1")
			if _, ok := byRef["nginx:1"]; ok != wantA1 {
				t.Errorf("results of a1 visible = %v, want %v", ok, wantA1)
			}
		})
	}
}

func TestCheckImageUpdatesNow(t *testing.T) {
	h := &Handlers{UpdateWatcher: checkedWatcher(t, "local")}
	post := func(acc *rbac.Access, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/images/update-checks", strings.NewReader(body))
		h.CheckImageUpdatesNow(rec, asCaller(r, acc))
		return rec
	}
	scoped := imagesAccess(rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	if rec := post(scoped, `{"host_id":"a1"}`); rec.Code != http.StatusForbidden {
		t.Errorf("host out of scope: %d %s", rec.Code, rec.Body)
	}
	if rec := post(imagesAccess(), `{"host_id":"nope"}`); rec.Code != http.StatusNotFound {
		t.Errorf("unknown host: %d %s", rec.Code, rec.Body)
	}
	if rec := post(imagesAccess(), `{"host_id":"local"}`); rec.Code != http.StatusAccepted {
		t.Errorf("first check: %d %s", rec.Code, rec.Body)
	}
	rec := post(scoped, `{"host_id":"local"}`)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("second check within a minute: %d %s", rec.Code, rec.Body)
	}
	if rec := post(imagesAccess(), ``); rec.Code != http.StatusAccepted {
		t.Errorf("global check: %d %s", rec.Code, rec.Body)
	}
	if rec := post(imagesAccess(), `{`); rec.Code != http.StatusBadRequest {
		t.Errorf("bad body: %d", rec.Code)
	}
}

func TestImageUpdateMinAgeSetting(t *testing.T) {
	e := newAuthzEnv(t)
	e.h.Settings = settings.NewStore(e.db)
	tests := []struct {
		value string
		code  int
	}{
		{"3", http.StatusOK},
		{"0", http.StatusOK},
		{"", http.StatusOK},
		{"366", http.StatusBadRequest},
		{"-1", http.StatusBadRequest},
		{"three", http.StatusBadRequest},
	}
	for _, tt := range tests {
		rr := post(t, e.h.UpdateSettings, "/settings", "127.0.0.1:1",
			[]map[string]string{{"key": settings.KeyImageUpdateMinAge, "value": tt.value}})
		if rr.Code != tt.code {
			t.Errorf("%q: %d, want %d", tt.value, rr.Code, tt.code)
		}
	}
	if got := e.h.Settings.Stored(settings.KeyImageUpdateMinAge); got != "" {
		t.Errorf("saved %q, want the last valid value \"\"", got)
	}
}

// Check now needs images.view and containers.update on the same host:
// holding each on a different host allows neither.
func TestCheckImageUpdatesNowNeedsBothOnTheHost(t *testing.T) {
	h := &Handlers{UpdateWatcher: checkedWatcher(t, "local", "a1")}
	split := &rbac.Access{Authenticated: true, Grants: []rbac.Grant{
		{Perms: map[rbac.Perm]bool{rbac.PermImagesView: true}, Scopes: []rbac.Scope{{Type: rbac.ScopeHost, Host: "local"}}},
		{Perms: map[rbac.Perm]bool{rbac.PermContainersUpdate: true}, Scopes: []rbac.Scope{{Type: rbac.ScopeHost, Host: "a1"}}},
	}}
	both := &rbac.Access{Authenticated: true, Grants: []rbac.Grant{
		{Perms: map[rbac.Perm]bool{rbac.PermImagesView: true, rbac.PermContainersUpdate: true}, Scopes: []rbac.Scope{{Type: rbac.ScopeHost, Host: "local"}}},
	}}
	request := func(acc *rbac.Access, body string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/images/update-checks", strings.NewReader(body))
		ctx := middleware.WithRoutePerm(middleware.WithRoutePerm(r.Context(), rbac.PermImagesView), rbac.PermContainersUpdate)
		return asCaller(r.WithContext(ctx), acc)
	}
	tests := []struct {
		name    string
		acc     *rbac.Access
		host    string
		want    int
		missing rbac.Perm
	}{
		{"images.view only on local", split, "local", http.StatusForbidden, rbac.PermContainersUpdate},
		{"containers.update only on a1", split, "a1", http.StatusForbidden, rbac.PermImagesView},
		{"both on local", both, "local", http.StatusAccepted, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"host_id":"` + tt.host + `"}`
			rec := httptest.NewRecorder()
			h.CheckImageUpdatesNow(rec, request(tt.acc, body))
			if rec.Code != tt.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tt.want, rec.Body)
			}
			if tt.missing != "" {
				if got := h.missingOnHost(request(tt.acc, body), tt.host); got != tt.missing {
					t.Errorf("refusal names %s, want %s", got, tt.missing)
				}
			}
		})
	}
}

// oneCluster is a cluster read through the local host.
type oneCluster struct{}

func (oneCluster) ClusterIDs(context.Context) ([]string, error)      { return []string{"c1"}, nil }
func (oneCluster) ReadHost(context.Context, string) (string, error)  { return "local", nil }
func (oneCluster) ManagerOf(context.Context, string) (string, error) { return "c1", nil }

// Deleting a host or a cluster drops its image checks with the same
// request, without waiting for the next check.
func TestDeletedTargetsLeaveTheImageChecks(t *testing.T) {
	e := newAuthzEnv(t)
	mgr, err := pki.New(t.TempDir(), []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	e.h.Agents = agents.NewService(e.db, mgr, "http://dockmesh.test", "")
	e.h.Clusters = clusters.New(e.db, swarmHosts{})
	u := e.user("root", "admin")
	ctx := middleware.WithIdentity(context.Background(), middleware.Identity{UserID: u.ID, Access: e.h.Roles.AccessFor(u.ID)})
	agent, err := e.h.Agents.Create(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.Clusters.Create(ctx, "local", "prod", ""); err != nil {
		t.Fatal(err)
	}

	w := updater.NewWatcher(nil, 0)
	w.SetHosts(checkHosts{"local", agent.Agent.ID})
	w.SetClusters(oneCluster{})
	w.SetRegistry(newDigestRegistry{})
	if _, started := w.CheckNow("setup", nil); !started {
		t.Fatal("check did not start")
	}
	w.Stop()
	e.h.UpdateWatcher = w

	targets := func() string {
		var out imageUpdateChecks
		rr := clusterCall(ctx, e.h.ListImageUpdateChecks, http.MethodGet, nil)
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, x := range out.Targets {
			ids = append(ids, x.ID)
		}
		for _, c := range out.Checks {
			ids = append(ids, "check:"+c.HostID+c.ClusterID)
		}
		return strings.Join(ids, " ")
	}
	del := func(f http.HandlerFunc, id string) {
		t.Helper()
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", id)
		rr := httptest.NewRecorder()
		f(rr, httptest.NewRequest(http.MethodDelete, "/", nil).WithContext(context.WithValue(ctx, chi.RouteCtxKey, rc)))
		if rr.Code != http.StatusNoContent {
			t.Fatalf("delete %s: %d %s", id, rr.Code, rr.Body)
		}
	}
	if got := targets(); !strings.Contains(got, agent.Agent.ID) || !strings.Contains(got, "c1") {
		t.Fatalf("before: %s", got)
	}
	del(e.h.DeleteAgent, agent.Agent.ID)
	if got := targets(); strings.Contains(got, agent.Agent.ID) || !strings.Contains(got, "c1") {
		t.Errorf("after the host delete: %s", got)
	}
	del(e.h.DeleteCluster, "c1")
	if got := targets(); got != "local check:local" {
		t.Errorf("after the cluster delete: %q", got)
	}
}
