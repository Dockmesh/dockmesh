package handlers

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/network"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// managerHost is a Swarm manager's host: its network list holds the
// cluster's overlays next to its own networks, and the daemon's prune
// would remove unused overlays of the whole cluster.
type managerHost struct {
	recordingHost
	nets  []network.Inspect
	inUse map[string]bool
}

func (m *managerHost) ListNetworks(context.Context) ([]network.Inspect, error) { return m.nets, nil }

func (m *managerHost) InspectNetwork(_ context.Context, ref string) (network.Inspect, error) {
	for _, n := range m.nets {
		if n.ID == ref || n.Name == ref {
			return n, nil
		}
	}
	return network.Inspect{}, errors.New("not found")
}

func (m *managerHost) RemoveNetwork(ctx context.Context, id string) error {
	if m.inUse[id] {
		return errors.New("network has active endpoints")
	}
	return m.recordingHost.RemoveNetwork(ctx, id)
}

func hostNet(id, name, driver, scope string) network.Inspect {
	return network.Inspect{Network: network.Network{ID: id, Name: name, Driver: driver, Scope: scope}}
}

// The host network routes act on one host; on a Swarm manager they must
// not create, remove or prune overlay networks of the whole cluster.
func TestHostNetworkRoutesLeaveSwarmNetworksAlone(t *testing.T) {
	e := newScopeEnv(t)
	mgr := &managerHost{
		recordingHost: recordingHost{id: "local"},
		nets: []network.Inspect{
			hostNet("b1", "bridge", "bridge", "local"),
			hostNet("g1", "docker_gwbridge", "bridge", "local"),
			hostNet("i1", "ingress", "overlay", "swarm"),
			hostNet("o1", "shared", "overlay", "swarm"),
			hostNet("l1", "old_default", "bridge", "local"),
			hostNet("l2", "busy_default", "bridge", "local"),
			{Network: network.Network{ID: "c1", Name: "macvlan-config", Driver: "null", Scope: "local", ConfigOnly: true}},
		},
		inUse: map[string]bool{"l2": true},
	}
	e.h.Hosts = host.NewFixedRegistry(mgr)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermNetworksCreate)).Post("/networks", e.h.CreateNetwork)
		r.With(middleware.RequirePerm(rbac.PermNetworksDelete)).Delete("/networks/{id}", e.h.RemoveNetwork)
		r.With(middleware.RequirePerm(rbac.PermNetworksDelete)).Post("/networks/prune", e.h.PruneNetworks)
	})
	e.user("boss", "admin")
	tok := e.login("boss").AccessToken

	for _, driver := range []string{"overlay", " Overlay "} {
		rr := e.do(http.MethodPost, "/networks", tok, map[string]string{"name": "x", "driver": driver})
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "network_swarm_scope") {
			t.Fatalf("create %q: %d %s", driver, rr.Code, rr.Body)
		}
	}
	rr := e.do(http.MethodPost, "/networks", tok, map[string]string{"name": "x", "driver": "weaveworks/net-plugin"})
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "network_swarm_scope") {
		t.Fatalf("plugin driver on a Swarm node: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodDelete, "/networks/missing", tok, nil); rr.Code < 400 {
		t.Fatalf("remove of a network inspect can't find: %d", rr.Code)
	}
	for _, ref := range []string{"o1", "shared", "ingress"} {
		rr := e.do(http.MethodDelete, "/networks/"+ref, tok, nil)
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "network_swarm_scope") {
			t.Fatalf("remove %s: %d %s", ref, rr.Code, rr.Body)
		}
	}
	if got := mgr.took(); len(got) != 0 {
		t.Fatalf("refused calls reached the host: %v", got)
	}

	if rr := e.do(http.MethodPost, "/networks", tok, map[string]string{"name": "lan", "driver": "bridge"}); rr.Code != http.StatusCreated {
		t.Fatalf("bridge create: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodDelete, "/networks/old_default", tok, nil); rr.Code != http.StatusNoContent {
		t.Fatalf("local remove: %d %s", rr.Code, rr.Body)
	}
	rr = e.do(http.MethodPost, "/networks/prune", tok, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("prune: %d %s", rr.Code, rr.Body)
	}
	got := mgr.took()
	want := []string{"network.create lan", "network.remove l1", "network.remove l1"}
	if !slices.Equal(got, want) {
		t.Fatalf("calls %v, want %v", got, want)
	}
	if slices.Contains(got, "network.prune") {
		t.Fatal("the daemon's prune ran on a Swarm node")
	}
}

// A host outside any Swarm keeps the daemon's own prune.
func TestHostNetworkPruneOutsideSwarm(t *testing.T) {
	e := newScopeEnv(t)
	h := &managerHost{recordingHost: recordingHost{id: "local"}, nets: []network.Inspect{hostNet("b1", "bridge", "bridge", "local"), hostNet("l1", "old", "bridge", "local")}}
	e.h.Hosts = host.NewFixedRegistry(h)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermNetworksDelete)).Post("/networks/prune", e.h.PruneNetworks)
	})
	e.user("boss", "admin")
	if rr := e.do(http.MethodPost, "/networks/prune", e.login("boss").AccessToken, nil); rr.Code != http.StatusOK {
		t.Fatalf("prune: %d %s", rr.Code, rr.Body)
	}
	if got := h.took(); !slices.Equal(got, []string{"network.prune"}) {
		t.Fatalf("calls %v", got)
	}
}
