package handlers

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

type stackSwarmServicesResponse struct {
	Stack     string                `json:"stack"`
	ClusterID string                `json:"cluster_id"`
	Services  []agents.SwarmService `json:"services"`
	Truncated bool                  `json:"truncated,omitempty"`
}

// SwarmStackServices lists the services of a stack on its cluster. Unlike
// the cluster's own service list it needs no access beyond the stack.
//
//	GET /api/v1/stacks/{name}/swarm-services
func (h *Handlers) SwarmStackServices(w http.ResponseWriter, r *http.Request) {
	name, clusterID, ok := h.viewedClusterStack(w, r)
	if !ok {
		return
	}
	reader, err := h.Clusters.ReadHost(r.Context(), clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	list, err := h.swarm().SwarmServices(r.Context(), reader)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	out := stackSwarmServicesResponse{Stack: name, ClusterID: clusterID, Services: []agents.SwarmService{}, Truncated: list.Truncated}
	for _, s := range list.Services {
		if s.Stack == name {
			out.Services = append(out.Services, s)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// nameClusterTargets sets the cluster's name on the deployments that
// target one.
func (h *Handlers) nameClusterTargets(ctx context.Context, deps map[string]*stacks.Deployment) {
	var names map[string]string
	for _, d := range deps {
		if d.TargetKind != stacks.TargetCluster || h.Clusters == nil {
			continue
		}
		if names == nil {
			names = map[string]string{}
			list, err := h.Clusters.List(ctx)
			if err != nil {
				slog.Warn("list stacks: cluster names", "err", err)
			}
			for _, c := range list {
				names[c.ID] = c.Name
			}
		}
		d.TargetName = names[d.TargetID]
	}
}
