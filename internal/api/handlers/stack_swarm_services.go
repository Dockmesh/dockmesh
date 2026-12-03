package handlers

import (
	"net/http"

	"github.com/dockmesh/dockmesh/internal/agents"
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
