package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/network"
)

type networkRequest struct {
	Name   string            `json:"name"`
	Driver string            `json:"driver"`
	Labels map[string]string `json:"labels,omitempty"`
}

// networkRow is the all-mode row type for ListNetworks.
type networkRow struct {
	network.Inspect
	HostID   string `json:"host_id"`
	HostName string `json:"host_name"`
}

func (h *Handlers) ListNetworks(w http.ResponseWriter, r *http.Request) {
	hostID := r.URL.Query().Get("host")

	if host.IsAll(hostID) && h.Hosts != nil {
		targets := h.filterHostsByScope(r, h.Hosts.PickAll(r.Context()))
		res := host.FanOut(r.Context(), targets, func(ctx context.Context, hh host.Host) ([]networkRow, error) {
			list, err := hh.ListNetworks(ctx)
			if err != nil {
				return nil, err
			}
			list = h.enrichNetworkMembers(r.WithContext(ctx), hh, h.filterNetworksByScope(r, hh.ID(), list))
			rows := make([]networkRow, len(list))
			for i, n := range list {
				rows[i] = networkRow{
					Inspect:  n,
					HostID:   hh.ID(),
					HostName: hh.Name(),
				}
			}
			return rows, nil
		})
		writeJSON(w, http.StatusOK, res)
		return
	}

	// Single-host path via the host.Host interface (pre-P.6 this handler
	// always returned local networks regardless of the selected host).
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if !h.requireHostAccess(w, r, target.ID()) {
		return
	}
	nets, err := target.ListNetworks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	nets = h.enrichNetworkMembers(r, target, h.filterNetworksByScope(r, target.ID(), nets))
	writeJSON(w, http.StatusOK, nets)
}

// filterNetworksByScope keeps the networks on hostID the caller may see;
// compose networks count as part of their stack.
func (h *Handlers) filterNetworksByScope(r *http.Request, hostID string, in []network.Inspect) []network.Inspect {
	if h.callerUnscoped(r) {
		return in
	}
	out := make([]network.Inspect, 0, len(in))
	for _, n := range in {
		if h.inReadScope(r, hostID, n.Labels["com.docker.compose.project"]) {
			out = append(out, n)
		}
	}
	return out
}

// enrichNetworkMembers populates each network's Containers map by
// walking the container list (which Docker DOES populate with per-
// container network memberships via NetworkSettings.Networks). The
// NetworkList API itself only fills Containers when the caller is
// NetworkInspect — so the straight ListNetworks response lies about
// "0 containers attached" for every network. Fixing it means listing
// containers once and reverse-indexing.
//
// Best-effort: if the container list fails, we return the unenriched
// network list rather than 500 — the UI can still render everything
// except the container counts.
//
// Only containers the caller may see are listed as members.
func (h *Handlers) enrichNetworkMembers(r *http.Request, hh host.Host, nets []network.Inspect) []network.Inspect {
	if len(nets) == 0 {
		return nets
	}
	containers, err := hh.ListContainers(r.Context(), true) // include stopped — compose stacks that are "down" still hold network refs
	if err != nil || len(containers) == 0 {
		return nets
	}
	containers = h.filterContainersByRoleScope(r, hh.ID(), containers)
	// Build networkID → map[containerID]EndpointResource. Docker's
	// container list populates NetworkSettings.Networks keyed by
	// network *name*, with NetworkID embedded — we key our index by
	// NetworkID because that's what matches the NetworkList response.
	idx := make(map[string]map[string]network.EndpointResource)
	for _, c := range containers {
		if c.NetworkSettings == nil {
			continue
		}
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		for _, endpoint := range c.NetworkSettings.Networks {
			if endpoint == nil || endpoint.NetworkID == "" {
				continue
			}
			inner, ok := idx[endpoint.NetworkID]
			if !ok {
				inner = make(map[string]network.EndpointResource)
				idx[endpoint.NetworkID] = inner
			}
			inner[c.ID] = endpointToResource(name, endpoint)
		}
	}
	for i := range nets {
		members, ok := idx[nets[i].ID]
		if !ok {
			continue
		}
		// Preserve any pre-existing Containers entries (shouldn't happen
		// for a plain NetworkList response but defensive doesn't hurt).
		if nets[i].Containers == nil {
			nets[i].Containers = make(map[string]network.EndpointResource, len(members))
		}
		for id, ep := range members {
			nets[i].Containers[id] = ep
		}
	}
	return nets
}

func endpointToResource(name string, ep *network.EndpointSettings) network.EndpointResource {
	res := network.EndpointResource{
		Name:       name,
		EndpointID: ep.EndpointID,
		MacAddress: ep.MacAddress,
	}
	if ep.IPAddress.IsValid() {
		res.IPv4Address = netip.PrefixFrom(ep.IPAddress, ep.IPPrefixLen)
	}
	if ep.GlobalIPv6Address.IsValid() {
		res.IPv6Address = netip.PrefixFrom(ep.GlobalIPv6Address, ep.GlobalIPv6PrefixLen)
	}
	return res
}

func (h *Handlers) InspectNetwork(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	net, err := target.InspectNetwork(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if !h.inReadScope(r, target.ID(), net.Labels["com.docker.compose.project"]) {
		h.denyPerm(w, r, rbac.PermNetworksView, "out of scope: your role does not include this network")
		return
	}
	if !h.callerUnscoped(r) {
		// Swarm services and peers on the network may belong to other stacks.
		net.Services, net.Peers = nil, nil
		if len(net.Containers) > 0 {
			h.scopeNetworkContainers(r, target, &net)
		}
	}
	writeJSON(w, http.StatusOK, net)
}

// scopeNetworkContainers drops the members of net the caller may not see.
// Without the container list nothing is known about them, so all go.
func (h *Handlers) scopeNetworkContainers(r *http.Request, hh host.Host, net *network.Inspect) {
	list, err := hh.ListContainers(r.Context(), true)
	if err != nil {
		net.Containers = map[string]network.EndpointResource{}
		return
	}
	visible := map[string]bool{}
	for _, c := range h.filterContainersByRoleScope(r, hh.ID(), list) {
		visible[c.ID] = true
	}
	for id := range net.Containers {
		if !visible[id] {
			delete(net.Containers, id)
		}
	}
}

func (h *Handlers) CreateNetwork(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	scopeReq := h.hostScopeReq(target.ID())
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermNetworksCreate, scopeReq, "host "+target.ID())
		return
	}
	var req networkRequest
	if err := decodeJSON(r, &req); err != nil || req.Name == "" {
		writeError(w, http.StatusBadRequest, "name required")
		return
	}
	driver := strings.ToLower(strings.TrimSpace(req.Driver))
	if driver == "overlay" {
		writeSwarmScopeRefused(w, "overlay networks span the whole Swarm and are created on the cluster's Networks tab")
		return
	}
	if !localDrivers[driver] {
		// On a manager the daemon hands a network of a global-scope plugin
		// driver to the Swarm, so only Docker's local drivers are created
		// on a Swarm node.
		list, err := target.ListNetworks(r.Context())
		if err != nil {
			writeError(w, imageErrorStatus(err), err.Error())
			return
		}
		if swarmNode(list) {
			writeSwarmScopeRefused(w, "on a Swarm node only the bridge, macvlan and ipvlan drivers are created here; networks of other drivers may span the Swarm")
			return
		}
	}
	resp, err := target.CreateNetwork(r.Context(), req.Name, req.Driver, req.Labels)
	if err != nil {
		writeError(w, imageErrorStatus(err), err.Error())
		return
	}
	h.audit(r, audit.ActionNetworkCreate, req.Name, map[string]string{"host": target.ID()})
	writeJSON(w, http.StatusCreated, resp)
}

func (h *Handlers) RemoveNetwork(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	scopeReq := h.hostScopeReq(target.ID())
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermNetworksDelete, scopeReq, "host "+target.ID())
		return
	}
	id := chi.URLParam(r, "id")
	n, err := target.InspectNetwork(r.Context(), id)
	if err != nil {
		writeError(w, imageErrorStatus(err), err.Error())
		return
	}
	if n.Scope == "swarm" {
		writeSwarmScopeRefused(w, "network "+n.Name+" spans the whole Swarm and is removed on the cluster's Networks tab")
		return
	}
	id = n.ID
	if err := target.RemoveNetwork(r.Context(), id); err != nil {
		writeError(w, imageErrorStatus(err), err.Error())
		return
	}
	h.audit(r, audit.ActionNetworkRemove, id, map[string]string{"host": target.ID()})
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handlers) PruneNetworks(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	scopeReq := h.hostScopeReq(target.ID())
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermNetworksDelete, scopeReq, "host "+target.ID())
		return
	}
	report, err := pruneHostNetworks(r.Context(), target)
	if err != nil {
		writeError(w, imageErrorStatus(err), err.Error())
		return
	}
	h.audit(r, audit.ActionNetworkRemove, "", map[string]any{"pruned": len(report.NetworksDeleted), "host": target.ID()})
	writeJSON(w, http.StatusOK, report)
}

// writeSwarmScopeRefused answers a host network call that would act on a
// network of the whole Swarm, which needs the cluster's scope.
func writeSwarmScopeRefused(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": "network_swarm_scope"})
}

// localDrivers are Docker's built-in drivers whose networks stay on one
// host.
var localDrivers = map[string]bool{"": true, "bridge": true, "macvlan": true, "ipvlan": true}

// swarmNode reports a host whose network list holds Swarm networks:
// every Swarm node lists at least ingress.
func swarmNode(list []network.Inspect) bool {
	return slices.ContainsFunc(list, func(n network.Inspect) bool { return n.Scope == "swarm" })
}

// hostOnlyNetworks are the networks of every Docker host that a prune
// never removes.
var hostOnlyNetworks = map[string]bool{"bridge": true, "host": true, "none": true, "docker_gwbridge": true}

// pruneHostNetworks prunes the host's unused networks. On a Swarm manager
// the daemon's prune also removes the cluster's unused overlay networks
// and takes no scope filter, so on a Swarm node only local networks are
// removed one by one; the daemon refuses those still in use.
func pruneHostNetworks(ctx context.Context, target host.Host) (network.PruneReport, error) {
	list, err := target.ListNetworks(ctx)
	if err != nil {
		return network.PruneReport{}, err
	}
	if !swarmNode(list) {
		return target.PruneNetworks(ctx)
	}
	report := network.PruneReport{NetworksDeleted: []string{}}
	for _, n := range list {
		if n.Scope != "local" || n.ConfigOnly || hostOnlyNetworks[n.Name] {
			continue
		}
		if err := target.RemoveNetwork(ctx, n.ID); err != nil {
			slog.Debug("prune: network kept", "host", target.ID(), "network", n.Name, "err", err)
			continue
		}
		report.NetworksDeleted = append(report.NetworksDeleted, n.Name)
	}
	return report, nil
}
