package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

type swarmNetworkOps interface {
	SwarmNodes(ctx context.Context, hostID string) ([]agents.SwarmNode, error)
	SwarmNetworkCreate(ctx context.Context, hostID string, req agents.SwarmNetworkCreateReq) (agents.SwarmNetworkCreateResp, error)
	SwarmNetworkRemove(ctx context.Context, hostID string, req agents.SwarmNetworkRemoveReq) (agents.SwarmNetworkRemoveResp, error)
}

func (h *Handlers) swarmNetworkWrites() swarmNetworkOps {
	if a, ok := h.swarm().(swarmNetworkOps); ok {
		return a
	}
	return h.Hosts
}

// memberListTimeout bounds the container list of one node's host while
// "in use by" is collected.
const memberListTimeout = 10 * time.Second

// Why a delete is refused; the UI shows one line per reason.
const (
	netRefuseIngress    = "ingress"
	netRefuseStack      = "stack"
	netRefuseServices   = "services"
	netRefuseExternal   = "external"
	netRefuseUnreadable = "unreadable"
	netRefuseContainers = "containers"
)

type clusterNetworkCreateRequest struct {
	Name       string            `json:"name"`
	Attachable bool              `json:"attachable"`
	Internal   bool              `json:"internal"`
	Encrypted  bool              `json:"encrypted"`
	Subnet     string            `json:"subnet,omitempty"`
	Gateway    string            `json:"gateway,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
}

type clusterNetworkCreated struct {
	ClusterID string `json:"cluster_id"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Manager   string `json:"manager"`
}

// networkStackUse is a stack that owns the network (namespace) or names
// it as external in its compose file.
type networkStackUse struct {
	Name     string `json:"name"`
	How      string `json:"how"` // "namespace" | "external"
	Dockmesh bool   `json:"dockmesh"`
}

type networkContainerUse struct {
	HostID   string `json:"host_id"`
	HostName string `json:"host_name,omitempty"`
	ID       string `json:"id"`
	Name     string `json:"name"`
}

// networkUse is what holds a cluster network. Objects the caller may not
// see are only counted.
type networkUse struct {
	Services         []serviceRef          `json:"services"`
	HiddenServices   int                   `json:"hidden_services,omitempty"`
	Stacks           []networkStackUse     `json:"stacks"`
	HiddenStacks     int                   `json:"hidden_stacks,omitempty"`
	Containers       []networkContainerUse `json:"containers"`
	HiddenContainers int                   `json:"hidden_containers,omitempty"`
	// UncheckedHosts are node hosts whose containers couldn't be listed;
	// NodesWithoutAgent nodes Dockmesh can't ask at all. The manager still
	// refuses a remove while containers there use the network.
	UncheckedHosts       []string `json:"unchecked_hosts"`
	HiddenUncheckedHosts int      `json:"hidden_unchecked_hosts,omitempty"`
	NodesWithoutAgent    int      `json:"nodes_without_agent"`
	// UnreadableStacks are Dockmesh stacks on the cluster whose compose
	// file couldn't be read, so their external networks are unknown.
	UnreadableStacks       []string `json:"unreadable_stacks"`
	HiddenUnreadableStacks int      `json:"hidden_unreadable_stacks,omitempty"`
	// Partial: external references and containers were not read, since
	// the caller may not remove the network.
	Partial bool `json:"partial,omitempty"`
}

type clusterNetworkDetail struct {
	ClusterID string              `json:"cluster_id"`
	ReadHost  string              `json:"read_host"`
	Network   agents.SwarmNetwork `json:"network"`
	// CreatedHere: the network carries the marker of the cluster page.
	CreatedHere   bool       `json:"created_here"`
	InUse         networkUse `json:"in_use"`
	DeleteRefused []string   `json:"delete_refused"`
}

// refuseText drops the sentinel's prefix for a 400 answer.
func refuseText(err error) string {
	return strings.TrimPrefix(err.Error(), agents.ErrSwarmWriteRefused.Error()+": ")
}

func (h *Handlers) clusterNetworksReady(w http.ResponseWriter) bool {
	if h.Clusters == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return false
	}
	return true
}

// clusterWritable answers 409 for a cluster without quorum or without a
// reachable manager, where a write can't go through.
func clusterWritable(w http.ResponseWriter, c clusters.Cluster) bool {
	if c.Status == nil {
		return true
	}
	switch c.Status.State {
	case clusters.StateNoQuorum:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the cluster has no quorum; networks can't change until a majority of managers is back", "code": "swarm_network_refused", "refused": refuseNoQuorum})
		return false
	case clusters.StateUnreachable:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no manager of the cluster can be reached; networks can't change now", "code": "swarm_network_refused", "refused": refuseUnreachable})
		return false
	}
	return true
}

// networkWriteNotSent reports a manager that can't take the network
// write at all, so the next one is tried.
func networkWriteNotSent(err error) bool {
	return placementNotSent(err) || errors.Is(err, host.ErrAgentNoSwarmNetworksWrite)
}

// forEachWriteManager runs fn with every manager that can take a write and
// its Swarm network list, until fn returns done; a manager that can't be
// asked is skipped. Reads and the write of one attempt go to the same
// manager, so the checks see the Swarm the write changes.
func (h *Handlers) forEachWriteManager(ctx context.Context, clusterID string, fn func(ctx context.Context, manager string, nets agents.SwarmNetworksResp) (done bool, err error)) error {
	managers, err := h.Clusters.WriteHosts(ctx, clusterID)
	if err != nil {
		return err
	}
	last := clusters.ErrNoWriter
	for _, m := range managers {
		nets, err := h.swarm().SwarmNetworks(ctx, m)
		if err != nil {
			if !networkWriteNotSent(err) {
				return err
			}
			last = err
			continue
		}
		done, err := fn(ctx, m, nets)
		if done {
			return nil
		}
		if err != nil && !networkWriteNotSent(err) {
			return err
		}
		last = err
	}
	return last
}

// CreateClusterNetwork creates an overlay network on the cluster. The name
// must be free and outside Docker's own names, the dockmesh prefix and the
// <stack>_ prefix of the cluster's stacks; a subnet must not overlap
// another Swarm network or hold a node's address; encryption needs every
// node on an engine with the 2023 fix.
//
//	POST /api/v1/clusters/{id}/networks
func (h *Handlers) CreateClusterNetwork(w http.ResponseWriter, r *http.Request) {
	if !h.clusterNetworksReady(w) {
		return
	}
	clusterID := chi.URLParam(r, "id")
	var body clusterNetworkCreateRequest
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if _, ok := body.Labels[agents.LabelDockmeshNetwork]; ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "label " + agents.LabelDockmeshNetwork + " is reserved", "code": "swarm_network_invalid"})
		return
	}
	labels := maps.Clone(body.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[agents.LabelDockmeshNetwork] = middleware.UserID(r.Context())
	if labels[agents.LabelDockmeshNetwork] == "" {
		labels[agents.LabelDockmeshNetwork] = "api"
	}
	req := agents.SwarmNetworkCreateReq{
		Name: strings.TrimSpace(body.Name), Attachable: body.Attachable, Internal: body.Internal, Encrypted: body.Encrypted,
		Subnet: strings.TrimSpace(body.Subnet), Gateway: strings.TrimSpace(body.Gateway), Labels: labels,
	}
	if err := req.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": refuseText(err), "code": "swarm_network_invalid"})
		return
	}
	c, err := h.Clusters.Get(r.Context(), clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	if !clusterWritable(w, c) {
		return
	}
	details := map[string]any{
		"attachable": req.Attachable, "internal": req.Internal, "encrypted": req.Encrypted,
		"subnet": req.Subnet, "gateway": req.Gateway, "cluster": clusterID, "labels": body.Labels,
	}
	err = h.forEachWriteManager(r.Context(), clusterID, func(ctx context.Context, manager string, nets agents.SwarmNetworksResp) (bool, error) {
		if msg, code := h.createConflict(ctx, c, manager, nets.Networks, req); msg != "" {
			details["manager"], details["refused"] = manager, code
			h.auditDetached(r, audit.ActionSwarmNetworkCreate, req.Name, details)
			writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": code})
			return true, nil
		}
		res, err := h.swarmNetworkWrites().SwarmNetworkCreate(context.WithoutCancel(ctx), manager, req)
		if networkWriteNotSent(err) {
			return false, err
		}
		details["manager"] = manager
		if err != nil {
			details["error"] = err.Error()
			h.auditDetached(r, audit.ActionSwarmNetworkCreate, req.Name, details)
			writeSwarmNetworkError(w, err)
			return true, nil
		}
		details["id"] = res.ID
		h.auditDetached(r, audit.ActionSwarmNetworkCreate, req.Name, details)
		writeJSON(w, http.StatusCreated, clusterNetworkCreated{ClusterID: clusterID, ID: agents.SanitizeObjectID(res.ID), Name: req.Name, Manager: manager})
		return true, nil
	})
	if err != nil {
		writeSwarmNetworkError(w, err)
	}
}

// createConflict checks a create against the cluster as the manager sees
// it and returns the refusal, "" when there is none.
func (h *Handlers) createConflict(ctx context.Context, c clusters.Cluster, manager string, nets []agents.SwarmNetwork, req agents.SwarmNetworkCreateReq) (msg, code string) {
	for _, n := range nets {
		if n.Name == req.Name {
			return "a network named " + req.Name + " exists on the cluster", "swarm_network_exists"
		}
	}
	for _, stack := range h.clusterStackNames(ctx, c.ID, manager, nets) {
		if strings.HasPrefix(req.Name, stack+"_") {
			return "names starting with " + stack + "_ belong to a stack on this cluster; pick another name", "swarm_network_stack_prefix"
		}
	}
	subnet, _, _ := req.IPAM()
	nodes, err := h.swarmNetworkWrites().SwarmNodes(ctx, manager)
	if (subnet.IsValid() || req.Encrypted) && err != nil {
		slog.Info("cluster network create: read nodes", "cluster", c.ID, "err", err)
		return "the cluster's nodes can't be read to check the network; try again", "swarm_network_unchecked"
	}
	if subnet.IsValid() {
		for _, n := range nets {
			for _, s := range n.Subnets {
				if p, err := netip.ParsePrefix(s); err == nil && p.Overlaps(subnet) {
					return "subnet " + subnet.String() + " overlaps " + s + " of network " + n.Name, "swarm_network_subnet_overlap"
				}
			}
		}
		for _, node := range nodes {
			if a, err := netip.ParseAddr(node.Addr); err == nil && subnet.Contains(a.Unmap()) {
				return "subnet " + subnet.String() + " holds the address of node " + nodeLabel(node) + "; pick a range the nodes don't use", "swarm_network_subnet_overlap"
			}
		}
	}
	if req.Encrypted {
		var old []string
		for _, node := range nodes {
			if !agents.EncryptionSafeEngine(node.EngineVersion) {
				v := node.EngineVersion
				if v == "" {
					v = "unknown version"
				}
				old = append(old, nodeLabel(node)+" ("+v+")")
			}
		}
		if len(old) > 0 {
			return "encrypted overlay networks need Docker 23.0.3, 20.10.24 or newer on every node, since older engines could send their traffic unencrypted; update " + strings.Join(old, ", "), "swarm_network_old_engine"
		}
	}
	return "", ""
}

func nodeLabel(n agents.SwarmNode) string {
	if n.Hostname != "" {
		return n.Hostname
	}
	return n.ID
}

// clusterStackNames lists the stacks on the cluster: Dockmesh's own
// deployments there and every stack namespace the manager shows.
func (h *Handlers) clusterStackNames(ctx context.Context, clusterID, manager string, nets []agents.SwarmNetwork) []string {
	seen := map[string]bool{}
	for _, name := range h.dockmeshClusterStacks(ctx, clusterID) {
		seen[name] = true
	}
	for _, n := range nets {
		if n.Stack != "" {
			seen[n.Stack] = true
		}
	}
	if svcs, err := h.swarm().SwarmServices(ctx, manager); err == nil {
		for _, s := range svcs.Services {
			if s.Stack != "" {
				seen[s.Stack] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// dockmeshClusterStacks lists the Dockmesh stacks deployed to the cluster.
func (h *Handlers) dockmeshClusterStacks(ctx context.Context, clusterID string) []string {
	if h.Deployments == nil {
		return nil
	}
	all, err := h.Deployments.All(ctx)
	if err != nil {
		slog.Warn("cluster networks: list deployments", "err", err)
		return nil
	}
	var out []string
	for name, d := range all {
		if t := d.Target(); t.Kind == stacks.TargetCluster && t.ID == clusterID {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// externalRefs maps each network name the cluster's Dockmesh stacks name
// as external to those stacks; unreadable lists the stacks whose files
// couldn't be converted.
func (h *Handlers) externalRefs(ctx context.Context, clusterID string) (refs map[string][]string, unreadable []string) {
	refs = map[string][]string{}
	if h.Stacks == nil {
		return refs, nil
	}
	for _, name := range h.dockmeshClusterStacks(ctx, clusterID) {
		snap, err := h.swarmSnapshot(ctx, name)
		if err != nil {
			unreadable = append(unreadable, name)
			continue
		}
		b, err := h.buildSwarm(ctx, name, snap, "", clusterID)
		if err != nil || b.plan == nil || b.plan.Result == nil {
			unreadable = append(unreadable, name)
			continue
		}
		for _, n := range b.plan.Result.ExternalNetworks {
			refs[n] = append(refs[n], name)
		}
	}
	return refs, unreadable
}

// findNetwork picks ref (an id or an exact name) from the manager's list.
func findNetwork(nets []agents.SwarmNetwork, ref string) (agents.SwarmNetwork, error) {
	var byName []agents.SwarmNetwork
	for _, n := range nets {
		if n.ID == ref {
			return n, nil
		}
		if n.Name == ref {
			byName = append(byName, n)
		}
	}
	switch len(byName) {
	case 1:
		return byName[0], nil
	case 0:
		return agents.SwarmNetwork{}, errNetworkNotFound
	}
	return agents.SwarmNetwork{}, errNetworkAmbiguous
}

var (
	errNetworkNotFound  = errors.New("network not found on the cluster")
	errNetworkAmbiguous = errors.New("more than one network has this name; use its id")
)

// networkUseOf collects what holds network n on cluster c, as far as the
// caller may see it, and the reasons a delete is refused. Without full only
// services and the owning stack are read: external references and the
// node hosts' containers cost a compose load per stack and a container list
// per node, so they are read for callers who may remove the network.
func (h *Handlers) networkUseOf(r *http.Request, c clusters.Cluster, manager string, nets []agents.SwarmNetwork, n agents.SwarmNetwork, full bool) (networkUse, []string) {
	ctx := r.Context()
	acc := middleware.AccessOf(ctx)
	use := networkUse{
		Services: []serviceRef{}, Stacks: []networkStackUse{}, Containers: []networkContainerUse{},
		UncheckedHosts: []string{}, UnreadableStacks: []string{}, Partial: !full,
	}
	refused := []string{}
	if n.Ingress {
		refused = append(refused, netRefuseIngress)
	}
	if n.Stack != "" {
		own := slices.Contains(h.dockmeshClusterStacks(ctx, c.ID), n.Stack)
		use.Stacks = append(use.Stacks, networkStackUse{Name: n.Stack, How: "namespace", Dockmesh: own || n.Dockmesh})
		refused = append(refused, netRefuseStack)
	}

	if svcs, err := h.swarm().SwarmServices(ctx, manager); err == nil {
		for _, cn := range attachServices(nets, svcs.Services) {
			if cn.ID != n.ID || len(cn.Services) == 0 {
				continue
			}
			if acc.AllowsOn(rbac.PermStacksView, rbac.Resource{ClusterID: c.ID}) {
				use.Services = cn.Services
			} else {
				use.HiddenServices = len(cn.Services)
			}
			refused = append(refused, netRefuseServices)
		}
	} else {
		slog.Info("cluster network use: list services", "cluster", c.ID, "err", err)
	}
	if !full {
		return use, refused
	}

	refs, unreadable := h.externalRefs(ctx, c.ID)
	for _, s := range refs[n.Name] {
		if acc.AllowsOn(rbac.PermStacksView, rbac.Resource{ClusterID: c.ID, StackName: s}) {
			use.Stacks = append(use.Stacks, networkStackUse{Name: s, How: "external", Dockmesh: true})
		} else {
			use.HiddenStacks++
		}
	}
	if len(refs[n.Name]) > 0 {
		refused = append(refused, netRefuseExternal)
	}
	for _, s := range unreadable {
		if acc.AllowsOn(rbac.PermStacksView, rbac.Resource{ClusterID: c.ID, StackName: s}) {
			use.UnreadableStacks = append(use.UnreadableStacks, s)
		} else {
			use.HiddenUnreadableStacks++
		}
	}
	if len(unreadable) > 0 {
		refused = append(refused, netRefuseUnreadable)
	}

	if h.standaloneOn(r, c, n.ID, &use) > 0 {
		refused = append(refused, netRefuseContainers)
	}
	if nodes, err := h.swarmNetworkWrites().SwarmNodes(ctx, manager); err == nil {
		withAgent := map[string]bool{}
		for _, m := range c.Members {
			withAgent[m.NodeID] = true
		}
		for _, node := range nodes {
			if !withAgent[node.ID] {
				use.NodesWithoutAgent++
			}
		}
	}
	return use, refused
}

type memberList struct {
	hostID, name string
	list         []container.Summary
	err          error
}

// standaloneOn lists the containers outside Swarm attached to network id
// on the cluster's node hosts, all hosts at once within memberListTimeout,
// and returns how many there are. A container is shown with
// containers.view on it, else counted.
func (h *Handlers) standaloneOn(r *http.Request, c clusters.Cluster, id string, use *networkUse) int {
	if h.Hosts == nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(r.Context(), memberListTimeout)
	defer cancel()
	results := make([]memberList, len(c.Members))
	var wg sync.WaitGroup
	for i, m := range c.Members {
		results[i].hostID = m.HostID
		target, err := h.Hosts.Pick(m.HostID)
		if err != nil {
			results[i].err = err
			continue
		}
		results[i].name = target.Name()
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i].list, results[i].err = target.ListContainers(ctx, true)
		}()
	}
	wg.Wait()

	acc := middleware.AccessOf(r.Context())
	total := 0
	for _, res := range results {
		visibleHost := acc.AllowsOn(rbac.PermHostsView, h.hostScopeReq(res.hostID))
		if res.err != nil {
			slog.Debug("cluster network use: list containers", "host", res.hostID, "err", res.err)
			use.noteUnchecked(res.hostID, visibleHost)
			continue
		}
		tags := h.hostTags(res.hostID)
		for _, ct := range res.list {
			if ct.Labels[labelSwarmTaskID] != "" || ct.NetworkSettings == nil || !attachedTo(ct, id) {
				continue
			}
			total++
			if !acc.AllowsOn(rbac.PermContainersView, rbac.Resource{HostID: res.hostID, HostTags: tags, StackName: ct.Labels["com.docker.compose.project"]}) {
				use.HiddenContainers++
				continue
			}
			name := ct.ID
			if len(ct.Names) > 0 {
				name = strings.TrimPrefix(ct.Names[0], "/")
			}
			hostName := ""
			if visibleHost {
				hostName = res.name
			}
			use.Containers = append(use.Containers, networkContainerUse{HostID: res.hostID, HostName: hostName, ID: ct.ID, Name: name})
		}
	}
	return total
}

func attachedTo(ct container.Summary, networkID string) bool {
	for _, ep := range ct.NetworkSettings.Networks {
		if ep != nil && ep.NetworkID == networkID {
			return true
		}
	}
	return false
}

func (u *networkUse) noteUnchecked(hostID string, visible bool) {
	if visible {
		u.UncheckedHosts = append(u.UncheckedHosts, hostID)
	} else {
		u.HiddenUncheckedHosts++
	}
}

// redactNetwork drops the creator marker and, for a network of a stack the
// caller can't view, the labels the stack's compose file set.
func redactNetwork(acc *rbac.Access, clusterID string, n agents.SwarmNetwork) agents.SwarmNetwork {
	if len(n.Labels) == 0 {
		return n
	}
	if n.Stack != "" && !acc.AllowsOn(rbac.PermStacksView, rbac.Resource{ClusterID: clusterID, StackName: n.Stack}) {
		n.Labels = nil
		return n
	}
	labels := maps.Clone(n.Labels)
	delete(labels, agents.LabelDockmeshNetwork)
	n.Labels = labels
	return n
}

// ClusterNetwork shows one Swarm network of the cluster and what uses it:
// services, stacks by namespace and by external reference, and containers
// outside Swarm on the nodes with an agent.
//
//	GET /api/v1/clusters/{id}/networks/{network}
func (h *Handlers) ClusterNetwork(w http.ResponseWriter, r *http.Request) {
	ref := chi.URLParam(r, "network")
	if !agents.ValidObjectName(ref) {
		writeError(w, http.StatusBadRequest, "invalid network")
		return
	}
	if !h.clusterNetworksReady(w) {
		return
	}
	clusterID := chi.URLParam(r, "id")
	c, err := h.Clusters.Get(r.Context(), clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	reader, ok := h.clusterReadHost(w, r)
	if !ok {
		return
	}
	nets, err := h.swarm().SwarmNetworks(r.Context(), reader)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	n, err := findNetwork(nets.Networks, ref)
	if err != nil {
		writeNetworkLookupError(w, err)
		return
	}
	acc := middleware.AccessOf(r.Context())
	full := acc.AllowsOn(rbac.PermNetworksDelete, rbac.Resource{ClusterID: clusterID})
	use, refused := h.networkUseOf(r, c, reader, nets.Networks, n, full)
	writeJSON(w, http.StatusOK, clusterNetworkDetail{
		ClusterID: clusterID, ReadHost: reader, Network: redactNetwork(acc, clusterID, n),
		CreatedHere: n.Labels[agents.LabelDockmeshNetwork] != "", InUse: use, DeleteRefused: refused,
	})
}

func writeNetworkLookupError(w http.ResponseWriter, err error) {
	if errors.Is(err, errNetworkAmbiguous) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "swarm_network_ambiguous"})
		return
	}
	writeError(w, http.StatusNotFound, err.Error())
}

// DeleteClusterNetwork removes an overlay network of the cluster. It is
// refused for ingress, networks of a stack, and networks that services,
// a stack's external reference or containers on a node use; the answer
// names them.
//
//	DELETE /api/v1/clusters/{id}/networks/{network}
func (h *Handlers) DeleteClusterNetwork(w http.ResponseWriter, r *http.Request) {
	ref := chi.URLParam(r, "network")
	if !agents.ValidObjectName(ref) {
		writeError(w, http.StatusBadRequest, "invalid network")
		return
	}
	if !h.clusterNetworksReady(w) {
		return
	}
	clusterID := chi.URLParam(r, "id")
	c, err := h.Clusters.Get(r.Context(), clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	if !clusterWritable(w, c) {
		return
	}
	err = h.forEachWriteManager(r.Context(), clusterID, func(ctx context.Context, manager string, nets agents.SwarmNetworksResp) (bool, error) {
		n, err := findNetwork(nets.Networks, ref)
		if err != nil {
			writeNetworkLookupError(w, err)
			return true, nil
		}
		use, refused := h.networkUseOf(r, c, manager, nets.Networks, n, true)
		if len(refused) > 0 {
			h.auditDetached(r, audit.ActionSwarmNetworkRemove, n.Name, map[string]any{"cluster": clusterID, "id": n.ID, "manager": manager, "refused": refused})
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   deleteRefusedText(n, refused, use),
				"code":    "swarm_network_in_use",
				"refused": refused,
				"in_use":  use,
			})
			return true, nil
		}
		_, err = h.swarmNetworkWrites().SwarmNetworkRemove(context.WithoutCancel(ctx), manager, agents.SwarmNetworkRemoveReq{ID: n.ID, Name: n.Name})
		if networkWriteNotSent(err) {
			return false, err
		}
		details := map[string]any{"cluster": clusterID, "id": n.ID, "manager": manager}
		if err != nil {
			details["error"] = err.Error()
			h.auditDetached(r, audit.ActionSwarmNetworkRemove, n.Name, details)
			writeSwarmNetworkError(w, err)
			return true, nil
		}
		h.auditDetached(r, audit.ActionSwarmNetworkRemove, n.Name, details)
		w.WriteHeader(http.StatusNoContent)
		return true, nil
	})
	if err != nil {
		writeSwarmNetworkError(w, err)
	}
}

// deleteRefusedText is the first refusal as one sentence.
func deleteRefusedText(n agents.SwarmNetwork, refused []string, use networkUse) string {
	switch refused[0] {
	case netRefuseIngress:
		return "ingress carries the Swarm's routing mesh and is not removed here; recreating it is a CLI task with all services stopped"
	case netRefuseStack:
		for _, s := range use.Stacks {
			if s.How == "namespace" && s.Dockmesh {
				return fmt.Sprintf("%s belongs to stack %s; remove it from the stack's compose file and deploy again", n.Name, s.Name)
			}
		}
		return fmt.Sprintf("%s belongs to stack %s, which was deployed outside Dockmesh", n.Name, n.Stack)
	case netRefuseServices:
		return fmt.Sprintf("%s is in use by %d service(s)", n.Name, len(use.Services)+use.HiddenServices)
	case netRefuseExternal:
		return fmt.Sprintf("%s is named as external network by %d stack(s) on this cluster; their next deploy would fail", n.Name, countHow(use.Stacks, "external")+use.HiddenStacks)
	case netRefuseUnreadable:
		return unreadableRefusedText(n.Name, use.UnreadableStacks, use.HiddenUnreadableStacks)
	case netRefuseContainers:
		return fmt.Sprintf("%s is in use by %d container(s) outside Swarm", n.Name, len(use.Containers)+use.HiddenContainers)
	}
	return "the network can't be removed"
}

// unreadableRefusedText names the stacks the caller may see; the others
// only count, since their names are hidden from this caller.
func unreadableRefusedText(network string, stacks []string, hidden int) string {
	fix := "open the stack, fix its compose file until its Swarm deploy preview shows no error (or delete the stack), then remove the network again"
	switch {
	case len(stacks) == 0:
		return fmt.Sprintf("%d stack(s) on this cluster that you can't view have a compose file that can't be read, so they may need %s; someone who can view them has to fix them first", hidden, network)
	case hidden > 0:
		return fmt.Sprintf("the compose file of stack %s (and of %d stack(s) you can't view) can't be read, so it may need %s; %s", strings.Join(stacks, ", "), hidden, network, fix)
	default:
		return fmt.Sprintf("the compose file of stack %s can't be read, so it may need %s; %s", strings.Join(stacks, ", "), network, fix)
	}
}

func countHow(list []networkStackUse, how string) int {
	n := 0
	for _, s := range list {
		if s.How == how {
			n++
		}
	}
	return n
}

func writeSwarmNetworkError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, host.ErrAgentNoSwarmNetworksWrite):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error(), "code": "agent_too_old"})
	case errors.Is(err, clusters.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, agents.ErrSwarmWriteRefused):
		writeJSON(w, http.StatusConflict, map[string]string{"error": refuseText(err), "code": "swarm_write_refused"})
	default:
		writeSwarmWriteError(w, err)
	}
}
