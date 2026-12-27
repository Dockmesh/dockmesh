package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
)

// swarmChangedService is a service of a stack on a cluster whose running
// spec is not what Dockmesh deployed (or kept), or whose replica count is
// not the one Dockmesh last set.
type swarmChangedService struct {
	Name            string `json:"name"`
	Service         string `json:"service"`
	ID              string `json:"id"`
	SpecChanged     bool   `json:"spec_changed"`
	ReplicasChanged bool   `json:"replicas_changed"`
	// Unmarked is set when the service no longer carries the spec hash
	// label; Dockmesh neither deploys over it nor keeps it.
	Unmarked bool                  `json:"unmarked,omitempty"`
	Changes  []swarmconvert.Change `json:"changes"`

	live     swarm.Service
	liveHash string
	// setReplicas is the count Dockmesh last set, when it recorded one.
	setReplicas *uint64
}

func (s swarmChangedService) liveReplicas() *uint64 {
	if r := s.live.Spec.Mode.Replicated; r != nil {
		return r.Replicas
	}
	return nil
}

// swarmChanges is what changed outside Dockmesh on a stack's services.
type swarmChanges struct {
	Stack     string                `json:"stack"`
	ClusterID string                `json:"cluster_id"`
	Services  []swarmChangedService `json:"services"`
	// FileChanged is set when the stack's file no longer converts to what
	// was deployed: the changes are then named against the file as it is.
	FileChanged bool `json:"file_changed,omitempty"`
	// Unknown says why the services could not be checked.
	Unknown string `json:"unknown,omitempty"`

	networks []network.Summary
	netNames map[string]string
}

var errChangesUnknown = errors.New("the stack's services on the cluster can't be read, so changes made outside Dockmesh are unknown")

// exportSwarmStack reads the full specs of a stack's services and their
// networks through a verified manager.
func (h *Handlers) exportSwarmStack(ctx context.Context, clusterID, stack string) (agents.SwarmExportResp, string, error) {
	managers, err := h.Clusters.WriteHosts(ctx, clusterID)
	if err != nil {
		return agents.SwarmExportResp{}, "", err
	}
	var (
		exp     agents.SwarmExportResp
		manager string
		tooOld  []string
	)
	for _, m := range managers {
		manager = m
		exp, err = h.swarmAdopt().SwarmExport(ctx, m, agents.SwarmExportReq{Stack: stack})
		if errors.Is(err, host.ErrAgentNoSwarmAdopt) {
			tooOld = append(tooOld, h.hostDisplayName(ctx, m))
		}
		if !writeNotSent(err) {
			break
		}
	}
	if writeNotSent(err) && len(tooOld) > 0 {
		err = &managersTooOldError{hosts: tooOld}
	}
	return exp, manager, err
}

// managersTooOldError names the hosts whose agents are too old to export a
// stack's services.
type managersTooOldError struct{ hosts []string }

func (e *managersTooOldError) Error() string {
	return "Manager agent too old for this stack. Update the agent on " + strings.Join(e.hosts, ", ") + "."
}

func (e *managersTooOldError) Unwrap() error { return host.ErrAgentNoSwarmAdopt }

// changesUnknown is the reason shown when a stack's changes can't be read.
// It names no hosts: whoever views the stack may not see them.
func changesUnknown(err error) string {
	if errors.Is(err, host.ErrAgentNoSwarmAdopt) {
		return "the agents on the cluster's managers are too old; update them"
	}
	return errChangesUnknown.Error()
}

// swarmNetNames maps the ids of the networks a stack's services attach to
// to their names. A network named like one of the stack's own is only
// named when the stack created it (Dockmesh or the CLI): one recreated
// under that name by hand stays an id and so shows as a change.
func swarmNetNames(stack string, nets []network.Summary) map[string]string {
	out := map[string]string{}
	for _, n := range nets {
		if strings.HasPrefix(n.Name, stack+"_") && n.Labels[agents.LabelDockmeshStack] != stack && n.Labels[agents.LabelStackNamespace] != stack {
			continue
		}
		out[n.ID] = n.Name
	}
	return out
}

// fileSpecs converts the stack's files as a deploy would, by service name;
// nil when a deploy would refuse them. own are the secrets and configs the
// files define.
func (h *Handlers) fileSpecs(ctx context.Context, name, clusterID string, snap *stacks.Snapshot) (specs map[string]swarm.ServiceSpec, own ownObjects) {
	b, err := h.buildSwarm(ctx, name, snap, "", clusterID)
	if err != nil || b.plan.Result == nil || len(b.plan.Refusals) > 0 {
		return nil, ownObjects{}
	}
	specs = map[string]swarm.ServiceSpec{}
	own = ownObjects{keys: map[string]string{}, bases: map[string]string{}}
	for _, s := range b.plan.Result.Services {
		specs[s.Name] = s
	}
	for _, o := range b.req.Objects {
		own.keys[o.Kind+"/"+o.Name] = o.Labels[agents.LabelDockmeshKey]
	}
	for _, o := range b.plan.Result.Objects {
		own.bases[o.Kind+"/"+o.Name] = o.Key
	}
	return specs, own
}

func rolledBack(s swarm.Service) bool {
	return s.UpdateStatus != nil && strings.HasPrefix(string(s.UpdateStatus.State), "rollback_")
}

// readSwarmChanges compares every service Dockmesh deployed for stack on
// the cluster with what Dockmesh wrote: the spec hash of the running spec
// with the service's label (or the hash the user kept), the replica count
// with the one Dockmesh last set. want is the stack's file converted, by
// service name, to name the changes; nil names none. A service rolled
// back by Swarm runs a spec Dockmesh wrote, with that spec's replicas.
func (h *Handlers) readSwarmChanges(ctx context.Context, clusterID, stack string, want map[string]swarm.ServiceSpec) (*swarmChanges, error) {
	out := &swarmChanges{Stack: stack, ClusterID: clusterID, Services: []swarmChangedService{}}
	reader, err := h.Clusters.ReadHost(ctx, clusterID)
	if err != nil {
		return out, err
	}
	list, err := h.swarm().SwarmServices(ctx, reader)
	if err != nil {
		return out, err
	}
	if !slices.ContainsFunc(list.Services, func(s agents.SwarmService) bool { return s.Stack == stack }) {
		return out, nil
	}
	exp, _, err := h.exportSwarmStack(ctx, clusterID, stack)
	if err != nil {
		return out, err
	}
	states, err := h.Deployments.SwarmServiceStates(ctx, stack, clusterID)
	if err != nil {
		return out, err
	}
	out.networks = exp.Networks
	out.netNames = swarmNetNames(stack, exp.Networks)
	for _, s := range exp.Services {
		if !strings.HasPrefix(s.Spec.Name, stack+"_") {
			continue
		}
		label := s.Spec.Labels[agents.LabelSpecHash]
		st, recorded := states[s.Spec.Name]
		c := swarmChangedService{
			Name: s.Spec.Name, Service: strings.TrimPrefix(s.Spec.Name, stack+"_"), ID: s.ID, live: s,
			Changes: []swarmconvert.Change{},
		}
		if label == "" {
			if recorded {
				c.SpecChanged, c.Unmarked, c.Changes = true, true, []swarmconvert.Change{{Field: "unmarked"}}
				out.Services = append(out.Services, c)
			}
			continue
		}
		c.liveHash, c.setReplicas = swarmconvert.SpecHash(s.Spec, out.netNames), st.Replicas
		c.SpecChanged = c.liveHash != label && c.liveHash != st.KeptHash
		live := c.liveReplicas()
		c.ReplicasChanged = live != nil && st.Replicas != nil && *live != *st.Replicas && !rolledBack(s)
		if !c.SpecChanged && !c.ReplicasChanged {
			continue
		}
		if c.ReplicasChanged {
			c.Changes = append(c.Changes, swarmconvert.Change{
				Field: "replicas", From: strconv.FormatUint(*st.Replicas, 10), To: strconv.FormatUint(*live, 10),
			})
		}
		if c.SpecChanged {
			if w, ok := want[s.Spec.Name]; ok {
				if fh := swarmconvert.SpecHash(w, nil); fh != label && fh != st.KeptHash {
					out.FileChanged = true
				}
				c.Changes = append(c.Changes, swarmconvert.Changes(w, s.Spec, out.netNames)...)
			} else {
				c.Changes = append(c.Changes, swarmconvert.Change{Field: "spec"})
			}
		}
		out.Services = append(out.Services, c)
	}
	return out, nil
}

// outsideMarks names the changes a deploy would overwrite, for the plan
// hash: a change made after the preview makes the confirmed hash stale.
func outsideMarks(ch *swarmChanges, err error) []string {
	if err != nil {
		return []string{"?"}
	}
	out := []string{}
	for _, s := range ch.Services {
		r := ""
		if n := s.liveReplicas(); n != nil {
			r = strconv.FormatUint(*n, 10)
		}
		out = append(out, s.Name+"@"+s.liveHash+"/"+r)
	}
	return out
}

// resetReplicas puts the replica count Dockmesh last set back into the
// specs of services scaled outside Dockmesh whose file sets none; a deploy
// would otherwise keep the outside count, as the CLI does.
func resetReplicas(req *agents.SwarmDeployReq, ch *swarmChanges) {
	set := map[string]uint64{}
	for _, s := range ch.Services {
		if s.ReplicasChanged && s.setReplicas != nil {
			set[s.Name] = *s.setReplicas
		}
	}
	for i := range req.Services {
		spec := &req.Services[i].Spec
		n, ok := set[spec.Name]
		if r := spec.Mode.Replicated; ok && r != nil && r.Replicas == nil {
			spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &n}
		}
	}
}

// viewedClusterStack is the stack of a read request and the Swarm cluster it
// is deployed to, when the caller may view it there. On ok=false the answer
// is written.
func (h *Handlers) viewedClusterStack(w http.ResponseWriter, r *http.Request) (name, clusterID string, ok bool) {
	if h.Clusters == nil || h.Deployments == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return "", "", false
	}
	name = chi.URLParam(r, "name")
	d, err := h.Deployments.Get(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "load stack deployment failed")
		return "", "", false
	}
	if d == nil || d.TargetKind != stacks.TargetCluster {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "stack " + name + " is not deployed to a Swarm cluster", "code": "stack_not_on_cluster"})
		return "", "", false
	}
	res := h.stackTargetReq(stacks.Target{Kind: stacks.TargetCluster, ID: d.TargetID}, name)
	if !middleware.AllowedOn(r.Context(), rbac.PermStacksView, res) {
		h.writeScopeDenied(w, r, rbac.PermStacksView, res, "stack "+name)
		return "", "", false
	}
	return name, d.TargetID, true
}

// SwarmChanges lists the services of a stack on its cluster that were
// changed outside Dockmesh, with what differs. Env variables and labels
// are named by key only.
//
//	GET /api/v1/stacks/{name}/swarm-changes
func (h *Handlers) SwarmChanges(w http.ResponseWriter, r *http.Request) {
	name, clusterID, ok := h.viewedClusterStack(w, r)
	if !ok {
		return
	}
	key := clusterID + "/" + name
	ch, ok := h.cachedSwarmChanges(key)
	if !ok {
		ctx := context.WithoutCancel(r.Context())
		v, _, _ := h.swarmChangesFlight.Do(key, func() (any, error) { //nolint:contextcheck // the shared read uses ctx, which outlives the first caller

			var want map[string]swarm.ServiceSpec
			if snap, err := h.swarmSnapshot(ctx, name); err == nil {
				want, _ = h.fileSpecs(ctx, name, clusterID, snap)
			}
			fresh, err := h.readSwarmChanges(ctx, clusterID, name, want)
			if err != nil {
				slog.Info("swarm changes", "stack", name, "err", err)
				fresh.Services, fresh.FileChanged, fresh.Unknown = []swarmChangedService{}, false, changesUnknown(err)
			}
			h.swarmChangesCache.Store(key, cachedChanges{at: time.Now(), changes: fresh})
			return fresh, nil
		})
		ch = v.(*swarmChanges)
	}
	out := *ch
	if !h.canReadStackEnv(r, name) {
		out.Services = withoutValues(ch.Services)
	}
	writeJSON(w, http.StatusOK, out)
}

// swarmChangesTTL is how long a read of a stack's changes answers the
// read endpoint again; each read exports the stack's specs through a
// manager. Dockmesh's own writes to the stack drop it.
const swarmChangesTTL = 10 * time.Second

type cachedChanges struct {
	at      time.Time
	changes *swarmChanges
}

func (h *Handlers) cachedSwarmChanges(key string) (*swarmChanges, bool) {
	v, ok := h.swarmChangesCache.Load(key)
	if !ok || h.swarmChangesUncached {
		return nil, false
	}
	c := v.(cachedChanges)
	return c.changes, time.Since(c.at) < swarmChangesTTL
}

// forgetSwarmChanges drops the cached changes of a stack, on any cluster.
func (h *Handlers) forgetSwarmChanges(stack string) {
	h.swarmChangesCache.Range(func(k, _ any) bool {
		if strings.HasSuffix(k.(string), "/"+stack) {
			h.swarmChangesCache.Delete(k)
		}
		return true
	})
}

// withoutValues leaves only the field names and replica counts: the other
// values of the file side are interpolated from the stack's environment,
// which the caller may not read.
func withoutValues(svcs []swarmChangedService) []swarmChangedService {
	out := make([]swarmChangedService, len(svcs))
	for i, s := range svcs {
		s.Changes = slices.Clone(s.Changes)
		for j, c := range s.Changes {
			if c.Field != "replicas" {
				s.Changes[j].From, s.Changes[j].To = "", ""
			}
		}
		out[i] = s
	}
	return out
}

// recordSwarmDeployed records that a service runs the spec Dockmesh wrote,
// with the replica count of spec (none for a global service).
func (h *Handlers) recordSwarmDeployed(ctx context.Context, stack, clusterID string, spec swarm.ServiceSpec) {
	var n *uint64
	if r := spec.Mode.Replicated; r != nil {
		n = r.Replicas
		if n == nil {
			return
		}
	}
	if err := h.Deployments.SetSwarmDeployed(ctx, stack, clusterID, spec.Name, n); err != nil {
		slog.Warn("record swarm service", "stack", stack, "service", spec.Name, "err", err)
	}
}
