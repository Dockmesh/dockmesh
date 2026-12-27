package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
	"github.com/dockmesh/dockmesh/internal/tunnel"
)

// swarmOps is the part of the host registry the Swarm executor uses.
type swarmOps interface {
	SwarmDeploy(ctx context.Context, hostID string, req agents.SwarmDeployReq) (agents.SwarmDeployResp, error)
	SwarmRemove(ctx context.Context, hostID string, req agents.SwarmRemoveReq) (agents.SwarmRemoveResp, error)
	SwarmServices(ctx context.Context, hostID string) (agents.SwarmServicesResp, error)
	SwarmNetworks(ctx context.Context, hostID string) (agents.SwarmNetworksResp, error)
	RegistryAuthFor(ctx context.Context, hostID string, images []string) (map[string]string, error)
	SwarmTakesContainerOptions(hostID string) bool
	SwarmTakesStackObjects(hostID string) bool
	SwarmCollectObjects(ctx context.Context, hostID string, req agents.SwarmObjectsGCReq) (agents.SwarmObjectsGCResp, error)
}

func (h *Handlers) swarm() swarmOps {
	if h.SwarmOps != nil {
		return h.SwarmOps
	}
	return h.Hosts
}

var errSwarmEnvNotActive = errors.New("a Swarm deploy uses the stack's active environment; make it the active one first")

// swarmBuild is a stack converted for one cluster from the snapshot bytes.
type swarmBuild struct {
	env  string
	plan *swarmconvert.Plan
	req  agents.SwarmDeployReq
}

// buildSwarm converts snap the way a deploy to a cluster sends it: the
// snapshot's files only, the global env merged in, every service labelled
// with its spec hash and every network it creates with the stack. The
// preview and the deploy share it, so a confirmed plan hash names exactly
// what gets written. clusterID resolves the names of the secrets and
// configs created on that cluster's page; "" leaves them as written.
func (h *Handlers) buildSwarm(ctx context.Context, name string, snap *stacks.Snapshot, env, clusterID string) (*swarmBuild, error) {
	return h.buildSwarmWith(ctx, name, snap, env, clusterID, h.liveStackConfigs)
}

// buildSwarmRefs is buildSwarm for the callers that only look at the
// external networks, secrets and configs a stack references: it doesn't
// read the stack's own configs from the cluster.
func (h *Handlers) buildSwarmRefs(ctx context.Context, name string, snap *stacks.Snapshot, clusterID string) (*swarmBuild, error) {
	return h.buildSwarmWith(ctx, name, snap, "", clusterID, func(context.Context, string, string) (map[string]bool, error) { return nil, nil })
}

func (h *Handlers) buildSwarmWith(ctx context.Context, name string, snap *stacks.Snapshot, env, clusterID string,
	liveConfigs func(ctx context.Context, clusterID, stack string) (map[string]bool, error)) (*swarmBuild, error) {
	if env == "" {
		env = snap.ActiveOverride
	}
	if env != snap.ActiveOverride {
		return nil, errSwarmEnvNotActive
	}
	if env != "" && snap.OverrideFile == nil {
		return nil, fmt.Errorf("%w: compose.%s.yaml", compose.ErrEnvironmentNotFound, env)
	}
	if refusals := otherComposeFiles(ownFiles(snap, "", env)); len(refusals) > 0 {
		return &swarmBuild{env: env, plan: &swarmconvert.Plan{Refusals: refusals}}, nil
	}
	staged, envContent, cleanup, err := h.stageSwarm(ctx, snap, env)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	unresolved, refs, err := compose.LoadForSwarm(ctx, staged, name, envContent, env)
	if err != nil {
		return nil, err
	}
	envFiles, refusals := swarmEnvFiles(snap, refs, envContent, env)
	if len(refusals) > 0 {
		return &swarmBuild{env: env, plan: &swarmconvert.Plan{Refusals: refusals}}, nil
	}
	project, err := compose.ResolveForSwarm(ctx, staged, name, envContent, env, envFiles)
	var envErr *compose.EnvFileError
	if errors.As(err, &envErr) {
		return &swarmBuild{env: env, plan: &swarmconvert.Plan{Refusals: []swarmconvert.Finding{envFileInvalid}}}, nil
	}
	if err != nil {
		return nil, err
	}
	b := &swarmBuild{env: env, plan: swarmconvert.NewPlan(project, unresolved, name)}
	b.plan.Refusals = append(b.plan.Refusals, reservedSwarmLabels(unresolved)...)
	dir, err := h.Stacks.Dir(name)
	if err != nil {
		return nil, err
	}
	var cli *client.Client
	if h.Docker != nil && h.Docker.Connected() {
		cli = h.Docker.Raw()
	}
	if err := compose.CheckSwarmMountLinks(ctx, cli, project, dir); errors.Is(err, compose.ErrComposeFileRef) {
		b.plan.Refusals = append(b.plan.Refusals, swarmconvert.Finding{Key: "volumes", Message: err.Error()})
	} else if err != nil {
		return nil, err
	}
	b.plan.Refusals = append(b.plan.Refusals, stackObjectLabels(unresolved)...)
	if b.plan.Result == nil || len(b.plan.Refusals) > 0 {
		return b, nil
	}
	if objs := b.plan.Result.Objects; len(objs) > 0 {
		data, refusals := stackObjectData(snap, project, unresolved, objs)
		if len(refusals) > 0 {
			b.plan.Refusals = append(b.plan.Refusals, refusals...)
			return b, nil
		}
		key, err := h.swarmNamingKey(ctx)
		if err != nil {
			return nil, fmt.Errorf("naming key of swarm secrets and configs: %w", err)
		}
		var live map[string]bool
		if slices.ContainsFunc(objs, func(o swarmconvert.StackObject) bool { return o.Kind == agents.SwarmObjectConfig }) {
			if live, err = liveConfigs(ctx, clusterID, name); err != nil {
				slog.Info("swarm: read the stack's configs", "stack", name, "cluster", clusterID, "err", err)
				b.plan.Refusals = append(b.plan.Refusals, swarmconvert.Finding{Key: "configs", Code: "swarm_configs_unknown",
					Message: "The cluster's configs can't be read, so the names of this stack's configs are unknown. Check that a manager is online and try again."})
				return b, nil
			}
		}
		writes, refusals := b.plan.Result.BindObjects(name, data, key, live)
		if len(refusals) > 0 {
			b.plan.Refusals = append(b.plan.Refusals, refusals...)
			return b, nil
		}
		b.req.Objects = writes
	}
	if err := h.resolveUIObjects(ctx, clusterID, b); err != nil {
		return nil, fmt.Errorf("swarm secrets and configs of the cluster: %w", err)
	}
	b.req.Stack, b.req.ExternalNetworks = name, b.plan.Result.ExternalNetworks
	for _, n := range b.plan.Result.Networks {
		if !strings.HasPrefix(n.Name, name+"_") {
			b.plan.Refusals = append(b.plan.Refusals, swarmconvert.Finding{
				Key:     "networks " + n.Name,
				Message: "A network a Swarm stack creates is named " + name + "_<network>. Use external: true to attach to an existing network.",
			})
			continue
		}
		n.Labels = maps.Clone(n.Labels)
		n.Labels[agents.LabelDockmeshStack] = name
		b.req.Networks = append(b.req.Networks, n)
	}
	for _, spec := range b.plan.Result.Services {
		for _, m := range spec.TaskTemplate.ContainerSpec.Mounts {
			if m.Type == mount.TypeBind && (m.Source == staged || strings.HasPrefix(m.Source, staged+string(filepath.Separator))) {
				b.plan.Refusals = append(b.plan.Refusals, swarmconvert.Finding{
					Service: strings.TrimPrefix(spec.Name, name+"_"), Key: "volumes " + m.Target,
					Message: "Relative bind mounts have no fixed place in a Swarm. Use a named volume, or an absolute path with a placement constraint.",
				})
			}
		}
		b.req.Services = append(b.req.Services, agents.SwarmServiceWrite{Spec: swarmconvert.WithSpecHash(spec)})
	}
	if len(b.plan.Refusals) > 0 {
		return b, nil
	}
	if err := b.req.Validate(); err != nil {
		b.plan.Refusals = append(b.plan.Refusals, swarmconvert.Finding{Key: "spec", Message: err.Error()})
		return b, nil
	}
	return b, nil
}

// reservedSwarmLabels refuses labels only Dockmesh and compose set. On a
// task container they would make it count as one of Dockmesh's own or as
// part of a host stack on every node it runs on. A service's labels may
// open its tasks to the proxy (tunnel.OptInLabel); on deploy.labels that
// has no effect, so it stays refused there.
func reservedSwarmLabels(p *composetypes.Project) []swarmconvert.Finding {
	var out []swarmconvert.Finding
	check := func(service, key string, labels map[string]string) {
		for _, k := range slices.Sorted(maps.Keys(labels)) {
			if key == "labels" && tunnel.OptInLabel(k) {
				continue
			}
			if strings.HasPrefix(k, "dockmesh.") || strings.HasPrefix(k, "com.docker.compose.") {
				out = append(out, swarmconvert.Finding{Service: service, Key: key + " " + k, Message: "This label is reserved for Dockmesh; remove it from the compose file."})
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.Services)) {
		svc := p.Services[name]
		check(name, "labels", svc.Labels)
		if svc.Deploy != nil {
			check(name, "deploy.labels", svc.Deploy.Labels)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.Networks)) {
		if n := p.Networks[name]; !bool(n.External) {
			check("", "networks "+name+" labels", n.Labels)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.Volumes)) {
		if v := p.Volumes[name]; !bool(v.External) {
			check("", "volumes "+name+" labels", v.Labels)
		}
	}
	return out
}

// swarmPrune lists services and networks of a stack to remove from its
// cluster: services Dockmesh deployed or adopted, networks it created.
type swarmPrune struct {
	Services []string `json:"services"`
	Networks []string `json:"networks"`
}

func (p swarmPrune) empty() bool { return len(p.Services) == 0 && len(p.Networks) == 0 }

var errPruneUnknown = errors.New("the cluster's services and networks can't be read, so what a deploy would leave behind is unknown")

// pruneCandidates reads the cluster for what a deploy of req would leave
// behind. Only objects carrying Dockmesh's marks for the stack are listed;
// the agent checks the marks again before it removes anything.
func (h *Handlers) pruneCandidates(ctx context.Context, clusterID string, req agents.SwarmDeployReq) (swarmPrune, error) {
	reader, err := h.Clusters.ReadHost(ctx, clusterID)
	if err != nil {
		return emptyPrune(), fmt.Errorf("%w: %w", errPruneUnknown, err)
	}
	out, _, err := h.stackLeftovers(ctx, reader, req)
	return out, err
}

// stackLeftovers reads through manager hostID what the cluster has of the
// stack besides req: what Dockmesh created, and the names of the rest.
func (h *Handlers) stackLeftovers(ctx context.Context, hostID string, req agents.SwarmDeployReq) (out swarmPrune, others []string, err error) {
	out, others = emptyPrune(), []string{}
	svcs, err := h.swarm().SwarmServices(ctx, hostID)
	if err != nil {
		return out, others, fmt.Errorf("%w: %w", errPruneUnknown, err)
	}
	nets, err := h.swarm().SwarmNetworks(ctx, hostID)
	if err != nil {
		return out, others, fmt.Errorf("%w: %w", errPruneUnknown, err)
	}
	if svcs.Truncated || nets.Truncated {
		return out, others, errPruneUnknown
	}
	keep := map[string]bool{}
	for _, s := range req.Services {
		keep[s.Spec.Name] = true
	}
	for _, n := range req.Networks {
		keep[n.Name] = true
	}
	for _, n := range req.ExternalNetworks {
		keep[n] = true
	}
	for _, s := range svcs.Services {
		if s.Stack != req.Stack || keep[s.Name] {
			continue
		}
		if s.SpecHash != "" && strings.HasPrefix(s.Name, req.Stack+"_") {
			out.Services = append(out.Services, s.Name)
		} else {
			others = append(others, s.Name)
		}
	}
	for _, n := range nets.Networks {
		if n.Stack != req.Stack || keep[n.Name] {
			continue
		}
		if n.Dockmesh {
			out.Networks = append(out.Networks, n.Name)
		} else {
			others = append(others, n.Name)
		}
	}
	if len(out.Services) > agents.MaxSwarmWriteServices || len(out.Networks) > agents.MaxSwarmWriteNetworks {
		return emptyPrune(), others, errPruneUnknown
	}
	slices.Sort(out.Services)
	slices.Sort(out.Networks)
	slices.Sort(others)
	return out, others, nil
}

// unknownPrune stands in the plan hash when the leftovers can't be read: a
// deploy without prune still goes ahead, one with prune is refused.
var unknownPrune = swarmPrune{Services: []string{"?"}, Networks: []string{"?"}}

// planHash names what a deploy writes, what it would leave behind or
// prune and which changes made outside Dockmesh it overwrites; the deploy
// only runs when the caller confirms the hash its preview showed.
func planHash(req agents.SwarmDeployReq, prune swarmPrune, outside []string) string {
	// The object names end in a hash of the value, so a changed value
	// changes the plan hash without the value going into it.
	type object struct {
		Kind   string            `json:"kind"`
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	}
	var objects []object
	for _, o := range req.Objects {
		objects = append(objects, object{o.Kind, o.Name, o.Labels})
	}
	b, err := json.Marshal(struct {
		Networks []network.CreateRequest    `json:"networks"`
		External []string                   `json:"external"`
		Objects  []object                   `json:"objects,omitempty"`
		Services []agents.SwarmServiceWrite `json:"services"`
		Prune    swarmPrune                 `json:"prune"`
		Outside  []string                   `json:"outside"`
	}{req.Networks, req.ExternalNetworks, objects, req.Services, prune, outside})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeSwarmBuildError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, compose.ErrEnvironmentNotFound):
		writeError(w, http.StatusNotFound, "environment not found")
	case errors.Is(err, errSwarmEnvNotActive):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "swarm_environment_not_active"})
	default:
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	}
}

type swarmDeployRequest struct {
	PlanHash string `json:"plan_hash"`
	// Prune removes what the preview listed under prune, once every
	// write of the deploy was applied.
	Prune bool `json:"prune,omitempty"`
	// OverwriteOutside confirms that the deploy replaces the changes made
	// outside Dockmesh the preview listed.
	OverwriteOutside bool `json:"overwrite_outside,omitempty"`
}

type swarmServiceOutcome struct {
	agents.SwarmWriteResult
	// Applied is set when the outcome had to be read back from the cluster.
	Applied      *bool  `json:"applied,omitempty"`
	RunningTasks uint64 `json:"running_tasks"`
	DesiredTasks uint64 `json:"desired_tasks"`
	UpdateState  string `json:"update_state,omitempty"`
}

type swarmDeployResponse struct {
	Stack     string `json:"stack"`
	ClusterID string `json:"cluster_id"`
	Manager   string `json:"manager"`
	// Outcome: applied, partial (a write failed, the ones before it
	// stay), unknown (the manager did not answer and the cluster could not
	// confirm every service).
	Outcome    string                    `json:"outcome"`
	CheckedVia string                    `json:"checked_via,omitempty"`
	Error      string                    `json:"error,omitempty"`
	Networks   []agents.SwarmWriteResult `json:"networks"`
	Secrets    []agents.SwarmWriteResult `json:"secrets"`
	Configs    []agents.SwarmWriteResult `json:"configs"`
	Services   []swarmServiceOutcome     `json:"services"`
	Warnings   []swarmconvert.Finding    `json:"warnings"`
	// Pruned is what was removed with prune; NotPruned what the cluster
	// still runs that the file no longer has.
	Pruned     *agents.SwarmRemoveResp `json:"pruned,omitempty"`
	NotPruned  *swarmPrune             `json:"not_pruned,omitempty"`
	PruneError string                  `json:"prune_error,omitempty"`
}

const (
	swarmOutcomeApplied = "applied"
	swarmOutcomePartial = "partial"
	swarmOutcomeUnknown = "unknown"
)

// SwarmDeploy deploys a stack to a Swarm cluster through one of its
// verified managers. The caller confirms the plan its preview showed by
// its hash; anything that changed since answers 409. A write that got no
// answer is never sent again to another manager: the outcome is read back
// from the cluster and reported as it is.
//
//	POST /api/v1/stacks/{name}/swarm-deploy?cluster=<id>[&environment=<env>][&confirm_external=<confirm_token>]
func (h *Handlers) SwarmDeploy(w http.ResponseWriter, r *http.Request) {
	if h.Clusters == nil || h.Deployments == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return
	}
	name := chi.URLParam(r, "name")
	id := r.URL.Query().Get("cluster")
	if id == "" {
		writeError(w, http.StatusBadRequest, "cluster is required")
		return
	}
	var body swarmDeployRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil || body.PlanHash == "" {
		writeError(w, http.StatusBadRequest, "plan_hash from the preview is required")
		return
	}
	target := h.stackTargetReq(stacks.Target{Kind: stacks.TargetCluster, ID: id}, name)
	if !h.allowedOn(r, target) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, target, "stack "+name)
		return
	}
	if !h.canReadStackEnv(r, name) {
		h.writeScopeDenied(w, r, rbac.PermContainersEnv, h.stackRes(r, name), "env of stack "+name)
		return
	}
	if _, err := h.Clusters.Get(r.Context(), id); errors.Is(err, clusters.ErrNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	} else if err != nil {
		slog.Error("swarm deploy: load cluster", "cluster", id, "err", err)
		writeError(w, http.StatusInternalServerError, "load cluster failed")
		return
	}
	if !h.Stacks.Has(name) {
		writeStackError(w, stacks.ErrNotFound)
		return
	}
	targetRelease, err := h.StackLocks.TryLock(stacklock.TargetKey(name), stacklock.OpDeploy)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer targetRelease()
	release, err := h.StackLocks.TryLock(stacklock.ClusterKey(id, name), stacklock.OpDeploy)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	wrote := false
	defer func(ctx context.Context) {
		if wrote {
			h.holdWhileRollingOutThen(ctx, id, name, release, func(ctx context.Context) {
				h.collectStackObjects(ctx, r, id, name, "", "unused version", nil)
				h.collectClusterUIVersions(ctx, r, id)
			})
		} else {
			release()
		}
	}(r.Context())
	if h.refuseOtherTarget(w, r, name, id) {
		return
	}
	if h.refuseMigrating(w, r, name) {
		return
	}
	snap, ok := h.checkSwarmStack(w, r, name)
	if !ok {
		return
	}
	if h.refuseDependencyTargets(w, r, name, id) {
		return
	}
	b, err := h.buildSwarm(r.Context(), name, snap, r.URL.Query().Get("environment"), id)
	if err != nil {
		writeSwarmBuildError(w, err)
		return
	}
	if len(b.plan.Refusals) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "the stack can't be deployed to a Swarm", "code": "swarm_refused", "refusals": b.plan.Refusals,
		})
		return
	}
	if secrets, configs := unseenObjects(r, id, b.req); len(secrets) > 0 {
		h.writeScopeDenied(w, r, rbac.PermSecretsView, rbac.Resource{ClusterID: id}, "secrets of cluster "+id)
		return
	} else if len(configs) > 0 {
		h.writeScopeDenied(w, r, rbac.PermConfigsView, rbac.Resource{ClusterID: id}, "configs of cluster "+id)
		return
	}
	if h.refuseOwnMountsSwarm(w, r, id, name, swarmMounts(b.req)) {
		return
	}
	prune, err := h.pruneCandidates(r.Context(), id, b.req)
	if err != nil {
		slog.Info("swarm deploy: prune candidates", "stack", name, "err", err)
		if body.Prune {
			writeJSON(w, http.StatusConflict, map[string]string{"error": errPruneUnknown.Error(), "code": "swarm_prune_unknown"})
			return
		}
		prune = unknownPrune
	}
	outside, oerr := h.readSwarmChanges(r.Context(), id, name, specsOf(b.req))
	var old *managersTooOldError
	if errors.As(oerr, &old) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": old.Error(), "code": "swarm_agent_too_old"})
		return
	}
	if oerr != nil {
		slog.Info("swarm deploy: changes outside", "stack", name, "err", oerr)
	} else {
		resetReplicas(&b.req, outside)
	}
	if planHash(b.req, prune, outsideMarks(outside, oerr)) != body.PlanHash {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "the stack, its environment or its services on the cluster changed since the preview; preview it again", "code": "swarm_plan_changed",
		})
		return
	}
	managers, err := h.Clusters.WriteHosts(r.Context(), id)
	if err != nil {
		writeSwarmWriteError(w, err)
		return
	}
	managers, tooOld := h.managersFor(b.req, managers)
	if len(managers) == 0 {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": h.tooOldMessage(r.Context(), b.req, tooOld), "code": "swarm_agent_too_old",
		})
		return
	}
	if (oerr != nil || len(outside.Services) > 0) && !body.OverwriteOutside {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "services of the stack were changed outside Dockmesh; confirm that the deploy overwrites the changes", "code": "swarm_changed_outside",
		})
		return
	}

	// The write must not stop half-way because the browser went away.
	wctx := context.WithoutCancel(r.Context())
	var (
		resp      agents.SwarmDeployResp
		manager   string
		confirmed bool
		collected bool
	)
	for _, m := range managers {
		hostRelease, lerr := h.StackLocks.TryLock(stacklock.HostKey(m, name), stacklock.OpDeploy)
		if lerr != nil {
			err = lerr
			continue
		}
		req, aerr := h.withRegistryAuth(wctx, m, b.req)
		if aerr != nil {
			hostRelease()
			slog.Error("swarm deploy: registry auth", "stack", name, "err", aerr)
			writeError(w, http.StatusInternalServerError, "resolving registry credentials failed")
			return
		}
		if !confirmed {
			if !h.confirmStack(w, r, snap) {
				hostRelease()
				return
			}
			h.clearGitPending(wctx, name)
			confirmed = true
		}
		if !collected && h.swarm().SwarmTakesStackObjects(m) {
			keep := make([]string, 0, len(req.Objects))
			for _, o := range req.Objects {
				keep = append(keep, o.Name)
			}
			h.collectStackObjects(wctx, r, id, name, m, "unused version", keep)
			collected = true
		}
		manager = m
		wrote = true
		resp, err = h.swarm().SwarmDeploy(wctx, m, req)
		hostRelease()
		if !writeNotSent(err) {
			break
		}
		slog.Info("swarm deploy: manager did not take the write, trying the next", "stack", name, "manager", m, "err", err)
	}
	if err != nil && !errors.Is(err, host.ErrSwarmWriteUnknown) {
		if confirmed {
			h.auditDetached(r, audit.ActionStackDeploy, name, map[string]any{
				"cluster": id, "manager": manager, "outcome": "not_written", "error": err.Error(),
			})
		}
		if writeStackBusy(w, err) {
			return
		}
		writeSwarmWriteError(w, err)
		return
	}

	out := swarmDeployResponse{
		Stack: name, ClusterID: id, Manager: manager,
		Networks: nonNil(resp.Networks), Secrets: nonNil(resp.Secrets), Configs: nonNil(resp.Configs),
		Warnings: nonNil(b.plan.Warnings),
	}
	for _, s := range resp.Services {
		out.Services = append(out.Services, swarmServiceOutcome{SwarmWriteResult: s})
	}
	switch {
	case err != nil:
		out.Outcome, out.Error = swarmOutcomeUnknown, err.Error()
	case resp.Error != "":
		out.Outcome, out.Error = swarmOutcomePartial, resp.Error
	default:
		out.Outcome = swarmOutcomeApplied
	}
	live := h.readBack(wctx, id, b.req, &out)
	if !prune.empty() && !slices.Equal(prune.Services, unknownPrune.Services) {
		switch {
		case !body.Prune:
			out.NotPruned = &prune
		case out.Outcome != swarmOutcomeApplied || out.CheckedVia != "":
			out.NotPruned = &prune
			out.PruneError = "nothing was pruned because the manager did not confirm every write of the deploy"
		default:
			h.pruneSwarm(wctx, r, name, id, manager, prune, &out)
		}
	}

	if err := h.Deployments.SetCluster(wctx, name, id, "deployed"); err != nil {
		slog.Warn("set stack deployment", "stack", name, "cluster", id, "err", err)
	}
	h.recordDeployedServices(wctx, name, id, b.req, live)
	h.forgetSwarmChanges(name)
	if err := h.Stacks.RecordOverride(name, b.env); err != nil {
		slog.Warn("record deployed environment override", "stack", name, "err", err)
	}
	nets := out.Networks
	if out.Outcome == swarmOutcomeUnknown && len(nets) == 0 {
		for _, n := range b.req.Networks {
			nets = append(nets, agents.SwarmWriteResult{Name: n.Name, Action: agents.SwarmActionUnknown})
		}
	}
	h.auditSwarmWrites(r, name, id, manager, nets, "network")
	for _, s := range out.Services {
		h.auditSwarmService(r, name, id, manager, s)
	}
	h.auditDetached(r, audit.ActionStackDeploy, name, map[string]any{
		"services": len(out.Services), "cluster": id, "manager": manager, "outcome": out.Outcome,
		"prune_requested": body.Prune, "pruned": out.Pruned != nil, "prune_error": out.PruneError,
		"secrets": objectOutcomes(out.Secrets), "configs": objectOutcomes(out.Configs),
	})
	status := http.StatusOK
	if out.Outcome != swarmOutcomeApplied || out.PruneError != "" {
		status = http.StatusBadGateway
	}
	out.Services = nonNil(out.Services)
	writeJSON(w, status, out)
}

// objectOutcomes is "<name>: <action>" per secret or config a deploy
// wrote or reused, for its audit entry.
func objectOutcomes(res []agents.SwarmWriteResult) []string {
	out := make([]string, 0, len(res))
	for _, x := range res {
		out = append(out, x.Name+": "+x.Action)
	}
	return out
}

// pruneSwarm removes what the confirmed plan listed for pruning through the
// manager that applied the deploy.
func (h *Handlers) pruneSwarm(ctx context.Context, r *http.Request, stack, clusterID, manager string, prune swarmPrune, out *swarmDeployResponse) {
	release, err := h.StackLocks.TryLock(stacklock.HostKey(manager, stack), stacklock.OpDeploy)
	if err != nil {
		out.NotPruned, out.PruneError = &prune, err.Error()
		return
	}
	defer release()
	res, err := h.swarm().SwarmRemove(ctx, manager, agents.SwarmRemoveReq{Stack: stack, Services: prune.Services, Networks: prune.Networks})
	if err != nil {
		out.NotPruned, out.PruneError = &prune, err.Error()
		h.auditSwarmRemoves(r, stack, clusterID, manager, notRemoved(prune, err))
		return
	}
	out.Pruned = &res
	out.PruneError = removeError(res)
	h.auditSwarmRemoves(r, stack, clusterID, manager, res)
}

// auditSwarmRemoves writes one entry per object a prune tried to remove,
// with its result; one already gone is left out.
func (h *Handlers) auditSwarmRemoves(r *http.Request, stack, clusterID, manager string, res agents.SwarmRemoveResp) {
	entry := func(x agents.SwarmWriteResult) map[string]any {
		return map[string]any{"stack": stack, "cluster": clusterID, "manager": manager, "id": x.ID, "result": x.Action, "error": x.Error}
	}
	for _, x := range res.Services {
		if x.Action != agents.SwarmActionMissing {
			h.auditDetached(r, audit.ActionSwarmServiceRemove, x.Name, entry(x))
		}
	}
	for _, x := range res.Networks {
		if x.Action != agents.SwarmActionMissing {
			h.auditDetached(r, audit.ActionSwarmNetworkRemove, x.Name, entry(x))
		}
	}
}

// managersFor splits managers into those whose agent takes every
// container option and the stack secrets and configs req uses and those
// whose agent is too old for them, both in the order given.
func (h *Handlers) managersFor(req agents.SwarmDeployReq, managers []string) (ok, tooOld []string) {
	opts, objects := len(req.ContainerOptions()) > 0, len(req.Objects) > 0
	if !opts && !objects {
		return managers, nil
	}
	for _, m := range managers {
		if (!opts || h.swarm().SwarmTakesContainerOptions(m)) && (!objects || h.swarm().SwarmTakesStackObjects(m)) {
			ok = append(ok, m)
		} else {
			tooOld = append(tooOld, m)
		}
	}
	return ok, tooOld
}

// tooOldMessage names the options req uses and the managers whose agent
// has to be updated for them.
func (h *Handlers) tooOldMessage(ctx context.Context, req agents.SwarmDeployReq, managers []string) string {
	names := make([]string, 0, len(managers))
	for _, m := range managers {
		names = append(names, h.hostDisplayName(ctx, m))
	}
	needs := req.ContainerOptions()
	if len(req.Objects) > 0 {
		needs = append(slices.Clone(needs), "stack secrets and configs")
	}
	return fmt.Sprintf("Manager agent too old for: %s. Update the agent on %s.",
		strings.Join(needs, ", "), strings.Join(names, ", "))
}

// writeNotSent reports whether err proves the manager never got the write:
// it is offline, or its agent answered without writing.
func writeNotSent(err error) bool {
	var busy *stacklock.BusyError
	return errors.Is(err, host.ErrAgentOffline) || errors.Is(err, agents.ErrNotSwarmManager) ||
		errors.Is(err, host.ErrAgentNoSwarmWrite) || errors.Is(err, host.ErrAgentNoContainerOptions) || errors.Is(err, host.ErrAgentNoStackObjects) || errors.Is(err, host.ErrAgentNoSwarmAdopt) || errors.Is(err, host.ErrAgentNoSwarmService) || errors.Is(err, host.ErrAgentNoSwarmImages) || errors.As(err, &busy)
}

func writeSwarmWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, agents.ErrSwarmWriteRefused):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "swarm_write_refused"})
	case errors.Is(err, clusters.ErrNoWriter), errors.Is(err, host.ErrAgentOffline),
		errors.Is(err, agents.ErrNotSwarmManager), errors.Is(err, host.ErrAgentNoSwarmWrite), errors.Is(err, host.ErrAgentNoContainerOptions), errors.Is(err, host.ErrAgentNoStackObjects), errors.Is(err, host.ErrAgentNoSwarmAdopt), errors.Is(err, host.ErrAgentNoSwarmService), errors.Is(err, host.ErrAgentNoSwarmImages),
		errors.Is(err, host.ErrNoDocker):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		slog.Warn("swarm write", "err", err)
		writeError(w, http.StatusBadGateway, err.Error())
	}
}

func (h *Handlers) withRegistryAuth(ctx context.Context, manager string, req agents.SwarmDeployReq) (agents.SwarmDeployReq, error) {
	images := make([]string, 0, len(req.Services))
	for _, s := range req.Services {
		images = append(images, s.Spec.TaskTemplate.ContainerSpec.Image)
	}
	auth, err := h.swarm().RegistryAuthFor(ctx, manager, images)
	if err != nil {
		return req, err
	}
	out := req
	out.Services = make([]agents.SwarmServiceWrite, len(req.Services))
	for i, s := range req.Services {
		s.RegistryAuth = auth[s.Spec.TaskTemplate.ContainerSpec.Image]
		out.Services[i] = s
	}
	return out, nil
}

// readBack fills in the task counts of the stack's services, read through
// the cluster's current reader, and returns them by name. With an unknown
// outcome it also decides, per service, whether the cluster runs the spec
// this deploy wrote.
func (h *Handlers) readBack(ctx context.Context, clusterID string, req agents.SwarmDeployReq, out *swarmDeployResponse) map[string]agents.SwarmService {
	reader, err := h.Clusters.ReadHost(ctx, clusterID)
	if err != nil {
		slog.Info("swarm deploy: read back", "cluster", clusterID, "err", err)
		return nil
	}
	list, err := h.swarm().SwarmServices(ctx, reader)
	if err != nil {
		slog.Info("swarm deploy: read back", "cluster", clusterID, "err", err)
		return nil
	}
	live := map[string]agents.SwarmService{}
	for _, s := range list.Services {
		if s.Stack == req.Stack {
			live[s.Name] = s
		}
	}
	if out.Outcome == swarmOutcomeUnknown {
		out.CheckedVia = reader
		written := map[string]int{}
		for i, s := range out.Services {
			written[s.Name] = i
		}
		all := !list.Truncated
		for _, w := range req.Services {
			s, ok := live[w.Spec.Name]
			applied := ok && s.SpecHash == w.Spec.Labels[agents.LabelSpecHash]
			all = all && applied
			i, seen := written[w.Spec.Name]
			if !seen {
				out.Services = append(out.Services, swarmServiceOutcome{SwarmWriteResult: agents.SwarmWriteResult{Name: w.Spec.Name, Action: agents.SwarmActionUnknown}})
				i = len(out.Services) - 1
			}
			out.Services[i].Applied = &applied
		}
		if all {
			out.Outcome = swarmOutcomeApplied
		}
	}
	for i := range out.Services {
		if s, ok := live[out.Services[i].Name]; ok {
			out.Services[i].RunningTasks = s.RunningTasks
			out.Services[i].DesiredTasks = s.DesiredTasks
			out.Services[i].UpdateState = s.UpdateState
		}
	}
	return live
}

// specsOf is the specs of req by service name.
func specsOf(req agents.SwarmDeployReq) map[string]swarm.ServiceSpec {
	out := map[string]swarm.ServiceSpec{}
	for _, s := range req.Services {
		out[s.Spec.Name] = s.Spec
	}
	return out
}

// recordDeployedServices records, for every service the deploy wrote and
// the cluster runs with this deploy's spec hash, the replica count it runs
// with: a file without replicas keeps the running count.
func (h *Handlers) recordDeployedServices(ctx context.Context, stack, clusterID string, req agents.SwarmDeployReq, live map[string]agents.SwarmService) {
	for _, w := range req.Services {
		s, ok := live[w.Spec.Name]
		if !ok || s.SpecHash != w.Spec.Labels[agents.LabelSpecHash] {
			continue
		}
		spec := w.Spec
		if r := spec.Mode.Replicated; r != nil {
			spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: s.Replicas}
		}
		h.recordSwarmDeployed(ctx, stack, clusterID, spec)
	}
}

func (h *Handlers) auditSwarmWrites(r *http.Request, stack, clusterID, manager string, results []agents.SwarmWriteResult, kind string) {
	for _, res := range results {
		d := map[string]any{"stack": stack, "cluster": clusterID, "manager": manager, "id": res.ID, "result": res.Action}
		switch {
		case kind == "network" && (res.Action == agents.SwarmActionCreated || res.Action == agents.SwarmActionUnknown):
			h.auditDetached(r, audit.ActionSwarmNetworkCreate, res.Name, d)
		case kind == "service" && res.Action == agents.SwarmActionCreated:
			h.auditDetached(r, audit.ActionSwarmServiceCreate, res.Name, d)
		case kind == "service" && (res.Action == agents.SwarmActionUpdated || res.Action == agents.SwarmActionUnknown):
			h.auditDetached(r, audit.ActionSwarmServiceUpdate, res.Name, d)
		}
	}
}

func (h *Handlers) auditSwarmService(r *http.Request, stack, clusterID, manager string, s swarmServiceOutcome) {
	if s.Applied == nil {
		h.auditSwarmWrites(r, stack, clusterID, manager, []agents.SwarmWriteResult{s.SwarmWriteResult}, "service")
		return
	}
	if s.Action != agents.SwarmActionCreated && s.Action != agents.SwarmActionUpdated && s.Action != agents.SwarmActionUnknown {
		return
	}
	h.auditDetached(r, audit.ActionSwarmServiceUpdate, s.Name, map[string]any{
		"stack": stack, "cluster": clusterID, "manager": manager, "id": s.ID, "result": s.Action, "applied": *s.Applied,
	})
}

// unseenObjects returns the secrets and configs the services of req
// reference that the caller may not view on the cluster. A stack-scoped
// deployer could otherwise mount any of them into a service it controls
// and read it through a terminal or the logs.
func unseenObjects(r *http.Request, clusterID string, req agents.SwarmDeployReq) (secrets, configs []string) {
	res := rbac.Resource{ClusterID: clusterID}
	seeSecrets := middleware.AllowedOn(r.Context(), rbac.PermSecretsView, res)
	seeConfigs := middleware.AllowedOn(r.Context(), rbac.PermConfigsView, res)
	// The stack's own objects take their values from its files and
	// environment, which deploy rights already cover.
	ownS := agents.StackObjectNames(req.Objects, agents.SwarmObjectSecret)
	ownC := agents.StackObjectNames(req.Objects, agents.SwarmObjectConfig)
	for _, s := range req.Services {
		cs := s.Spec.TaskTemplate.ContainerSpec
		if cs == nil {
			continue
		}
		for _, ref := range cs.Secrets {
			if ref != nil && !seeSecrets && !ownS[ref.SecretName] && !slices.Contains(secrets, ref.SecretName) {
				secrets = append(secrets, ref.SecretName)
			}
		}
		for _, ref := range cs.Configs {
			if ref != nil && !seeConfigs && !ownC[ref.ConfigName] && !slices.Contains(configs, ref.ConfigName) {
				configs = append(configs, ref.ConfigName)
			}
		}
	}
	slices.Sort(secrets)
	slices.Sort(configs)
	return secrets, configs
}

func unseenFindings(secrets, configs []string) []swarmconvert.Finding {
	var out []swarmconvert.Finding
	if len(secrets) > 0 {
		out = append(out, swarmconvert.Finding{Key: "secrets",
			Message: "Using the Swarm secrets " + strings.Join(secrets, ", ") + " needs Swarm secrets & configs: View on the cluster."})
	}
	if len(configs) > 0 {
		out = append(out, swarmconvert.Finding{Key: "configs",
			Message: "Using the Swarm configs " + strings.Join(configs, ", ") + " needs Swarm secrets & configs: View on the cluster."})
	}
	return out
}

// refuseOtherTarget answers 409 when the stack is deployed anywhere but
// cluster id. Moving a stack from a host to a cluster is not offered.
func (h *Handlers) refuseOtherTarget(w http.ResponseWriter, r *http.Request, name, clusterID string) bool {
	d, err := h.Deployments.Get(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "load stack deployment failed")
		return true
	}
	if d == nil || d.TargetKind == stacks.TargetCluster && d.TargetID == clusterID {
		return false
	}
	msg := "stack " + name + " runs on a host; moving a stack from a host to a Swarm is not supported"
	if d.TargetKind == stacks.TargetHost && h.hostVisible(r, d.TargetID) {
		msg = "stack " + name + " runs on host " + d.TargetID + "; moving a stack from a host to a Swarm is not supported"
	}
	if d.TargetKind == stacks.TargetCluster {
		msg = "stack " + name + " runs on another Swarm cluster"
	}
	writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": "stack_other_target"})
	return true
}

// refuseDependencyTargets answers 409 unless every stack name depends on
// is already deployed to the same cluster.
func (h *Handlers) refuseDependencyTargets(w http.ResponseWriter, r *http.Request, name, clusterID string) bool {
	if h.Dependencies == nil {
		return false
	}
	order, err := h.Dependencies.TopoOrder(r.Context(), name)
	if err != nil {
		if errors.Is(err, stacks.ErrDependencyCycle) {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return true
		}
		writeError(w, http.StatusInternalServerError, "resolve dependencies failed")
		return true
	}
	for _, dep := range order[:len(order)-1] {
		d, err := h.Deployments.Get(r.Context(), dep)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "load stack deployment failed")
			return true
		}
		if d != nil && d.TargetKind == stacks.TargetCluster && d.TargetID == clusterID {
			continue
		}
		msg := "Dependencies must deploy to the same target. " + dep + " is not deployed to this cluster; deploy it there first."
		if d != nil && d.TargetKind == stacks.TargetHost {
			msg = "Dependencies must deploy to the same target. " + dep + " runs on a host."
			if h.hostVisible(r, d.TargetID) {
				msg = "Dependencies must deploy to the same target. " + dep + " runs on host " + d.TargetID + "."
			}
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": "dependency_other_target"})
		return true
	}
	return false
}
