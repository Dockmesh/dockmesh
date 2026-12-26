package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/mount"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

type swarmServiceOps interface {
	SwarmServiceAction(ctx context.Context, hostID string, req agents.SwarmServiceActionReq) (agents.SwarmWriteResult, error)
}

func (h *Handlers) swarmService() swarmServiceOps {
	if a, ok := h.swarm().(swarmServiceOps); ok {
		return a
	}
	return h.Hosts
}

// While Swarm rolls out an update, the stack's cluster lock stays held, so
// no deploy, rollback or resume starts on top of it. A paused update frees
// it, otherwise the actions that resolve it would be blocked.
var (
	swarmUpdatePoll = 5 * time.Second
	swarmUpdateMax  = 30 * time.Minute
)

func rollingOut(state string) bool {
	return state == "updating" || state == "rollback_started"
}

// stackRollingOut reports whether a service of stack is mid-update.
func (h *Handlers) stackRollingOut(ctx context.Context, clusterID, stack string) (bool, error) {
	reader, err := h.Clusters.ReadHost(ctx, clusterID)
	if err != nil {
		return false, err
	}
	list, err := h.swarm().SwarmServices(ctx, reader)
	if err != nil {
		return false, err
	}
	for _, s := range list.Services {
		if s.Stack == stack && rollingOut(s.UpdateState) {
			return true, nil
		}
	}
	return false, nil
}

// swarmUpdateGrace is how long a write's lock is kept while Swarm has not
// reported the update it starts yet.
var swarmUpdateGrace = 3 * time.Second

// holdWhileRollingOut takes over release, the lock of a request that wrote
// to the stack's services, and keeps the stack locked for as long as
// Swarm updates one of them, at most swarmUpdateMax. A rollback cancels
// the hold.
func (h *Handlers) holdWhileRollingOut(ctx context.Context, clusterID, stack string, release func()) {
	h.holdWhileRollingOutThen(ctx, clusterID, stack, release, nil)
}

// holdWhileRollingOutThen is holdWhileRollingOut that runs settled, while
// it still holds the stack's lock, once every service has finished
// rolling out. A hold that runs out or is cancelled does not run it.
func (h *Handlers) holdWhileRollingOutThen(ctx context.Context, clusterID, stack string, release func(), settled func(context.Context)) {
	poll, limit, grace := swarmUpdatePoll, swarmUpdateMax, swarmUpdateGrace
	if h.swarmNoGrace {
		grace = 0
	}
	if settled == nil {
		settled = func(context.Context) {}
	}
	key := stacklock.ClusterKey(clusterID, stack)
	hold, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	check := func() bool {
		c, done := context.WithTimeout(hold, 5*time.Second)
		defer done()
		busy, err := h.stackRollingOut(c, clusterID, stack)
		return err == nil && busy
	}
	busy := check()
	if !busy && grace <= 0 {
		settled(hold)
		cancel()
		release()
		return
	}
	entry := &swarmHold{cancel: cancel, settled: settled}
	h.swarmHolds.Store(key, entry)
	go func() {
		defer cancel()
		defer h.swarmHolds.CompareAndDelete(key, entry)
		for start := time.Now(); !busy; busy = check() {
			if time.Since(start) >= grace || hold.Err() != nil {
				if hold.Err() == nil {
					settled(hold)
				}
				release()
				return
			}
			time.Sleep(time.Second)
		}
		release()
		if hold.Err() != nil {
			return
		}
		held, err := h.StackLocks.TryLock(key, stacklock.OpSwarmUpdate)
		if err != nil {
			return
		}
		defer held()
		for {
			select {
			case <-hold.Done():
				if errors.Is(hold.Err(), context.DeadlineExceeded) {
					slog.Warn("swarm update still rolling out; freeing the stack's lock", "stack", stack, "cluster", clusterID, "after", limit)
				}
				return
			case <-time.After(poll):
			}
			// A cancelled hold can't read the services either.
			if !check() && hold.Err() == nil {
				settled(hold)
				return
			}
		}
	}()
}

type swarmHold struct {
	cancel  context.CancelFunc
	settled func(context.Context)
}

// endSwarmHold stops a hold on the stack's cluster lock and waits up to a
// few seconds for the lock to come free. It returns the hold it ended, or
// nil.
func (h *Handlers) endSwarmHold(clusterID, stack, op string) (func(), *swarmHold, error) {
	key := stacklock.ClusterKey(clusterID, stack)
	var ended *swarmHold
	if v, ok := h.swarmHolds.Load(key); ok {
		ended = v.(*swarmHold)
		ended.cancel()
	}
	var err error
	for range 20 {
		var release func()
		if release, err = h.StackLocks.TryLock(key, op); err == nil {
			return release, ended, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, ended, err
}

// SwarmServiceRollback rolls a service of a stack on a cluster back to its
// previous spec, Swarm's own rollback.
//
//	POST /api/v1/stacks/{name}/swarm-services/{service}/rollback
func (h *Handlers) SwarmServiceRollback(w http.ResponseWriter, r *http.Request) {
	h.swarmServiceAction(w, r, agents.SwarmServiceRollback, rbac.PermStacksOperate, audit.ActionSwarmServiceRollback)
}

// SwarmServiceResume continues a paused update of a service of a stack on
// a cluster.
//
//	POST /api/v1/stacks/{name}/swarm-services/{service}/resume
func (h *Handlers) SwarmServiceResume(w http.ResponseWriter, r *http.Request) {
	h.swarmServiceAction(w, r, agents.SwarmServiceResume, rbac.PermStacksDeploy, audit.ActionSwarmServiceResume)
}

// refuseUnseenRollback answers the request and returns true unless the
// caller may view every secret and config the service's previous spec
// mounts, as for a deploy. The stack's own objects are covered by its
// stack rights.
func (h *Handlers) refuseUnseenRollback(w http.ResponseWriter, r *http.Request, clusterID, reader, stack, serviceID string) bool {
	res := rbac.Resource{ClusterID: clusterID}
	seeSecrets := middleware.AllowedOn(r.Context(), rbac.PermSecretsView, res)
	seeConfigs := middleware.AllowedOn(r.Context(), rbac.PermConfigsView, res)
	if seeSecrets && seeConfigs {
		return false
	}
	objs, err := h.swarmObjectReads().SwarmObjects(r.Context(), reader)
	if err != nil {
		writeClusterObjectError(w, err)
		return true
	}
	// A cut-off list may lack the very object the previous spec mounts.
	if !seeSecrets && (objs.Truncated || mountedByPrevious(objs.Secrets, stack, serviceID)) {
		h.writeScopeDenied(w, r, rbac.PermSecretsView, res, "secrets of cluster "+clusterID)
		return true
	}
	if !seeConfigs && (objs.Truncated || mountedByPrevious(objs.Configs, stack, serviceID)) {
		h.writeScopeDenied(w, r, rbac.PermConfigsView, res, "configs of cluster "+clusterID)
		return true
	}
	return false
}

// refuseOwnMountsRollback is refuseOwnMountsSwarm for the spec a rollback
// goes back to.
func (h *Handlers) refuseOwnMountsRollback(w http.ResponseWriter, r *http.Request, clusterID, reader, stack, serviceID string) bool {
	if h.callerIsAdmin(r) {
		return false
	}
	d, err := h.swarmRotations().SwarmService(r.Context(), reader, serviceID)
	if err != nil {
		writeClusterReadError(w, err)
		return true
	}
	// A cut-off list may lack the very volume.
	if d.PreviousMounts == nil || len(*d.PreviousMounts) >= agents.MaxListItems {
		writeError(w, http.StatusConflict, "can't tell which volumes the previous version mounts; update the agent on "+h.hostDisplayName(r.Context(), reader)+", or ask an admin to roll back")
		return true
	}
	return h.refuseOwnServiceMounts(w, r, clusterID, stack, *d.PreviousMounts)
}

// refuseOwnMountsLive is refuseOwnMountsSwarm for what the service mounts
// now, which can differ from the stack's file.
func (h *Handlers) refuseOwnMountsLive(w http.ResponseWriter, r *http.Request, clusterID, reader, stack, serviceID string) bool {
	if h.callerIsAdmin(r) {
		return false
	}
	d, err := h.swarmRotations().SwarmService(r.Context(), reader, serviceID)
	if err != nil {
		writeClusterReadError(w, err)
		return true
	}
	if len(d.Mounts) >= agents.MaxListItems {
		writeError(w, http.StatusConflict, "the service has too many mounts to check them; ask an admin")
		return true
	}
	return h.refuseOwnServiceMounts(w, r, clusterID, stack, d.Mounts)
}

func (h *Handlers) refuseOwnServiceMounts(w http.ResponseWriter, r *http.Request, clusterID, stack string, mounts []agents.SwarmMount) bool {
	var m compose.Mounts
	for _, mp := range mounts {
		switch mount.Type(mp.Type) {
		case mount.TypeVolume:
			m.Volumes = append(m.Volumes, mp.Source)
			m.Paths = append(m.Paths, mp.HostPaths...)
		case mount.TypeBind:
			m.Paths = append(m.Paths, mp.Source)
		}
	}
	return h.refuseOwnMountsSwarm(w, r, clusterID, stack, m)
}

// mountedByPrevious reports whether the previous spec of the service
// references an object of list that is not one of stack's own.
func mountedByPrevious(list []agents.SwarmObject, stack, serviceID string) bool {
	return slices.ContainsFunc(list, func(o agents.SwarmObject) bool {
		if agents.OwnedStackObject(o.Labels, stack) {
			return false
		}
		return slices.ContainsFunc(o.UsedBy, func(u agents.SwarmObjectUse) bool {
			return u.ServiceID == serviceID && u.Previous
		})
	})
}

type swarmServiceActionResponse struct {
	Stack     string `json:"stack"`
	Service   string `json:"service"`
	ClusterID string `json:"cluster_id"`
	Manager   string `json:"manager"`
	agents.SwarmWriteResult
}

func (h *Handlers) swarmServiceAction(w http.ResponseWriter, r *http.Request, action string, perm rbac.Perm, auditAction string) {
	if h.Clusters == nil || h.Deployments == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return
	}
	name, service := chi.URLParam(r, "name"), chi.URLParam(r, "service")
	full := name + "_" + service
	if !agents.ValidStackName(name) || !agents.ValidObjectName(full) {
		writeError(w, http.StatusBadRequest, "invalid service name")
		return
	}
	targetRelease, err := h.StackLocks.TryLock(stacklock.TargetKey(name), stacklock.OpDeploy)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer targetRelease()
	d, err := h.Deployments.Get(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "load stack deployment failed")
		return
	}
	if d == nil || d.TargetKind != stacks.TargetCluster {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "stack " + name + " is not deployed to a Swarm cluster", "code": "stack_not_on_cluster"})
		return
	}
	clusterID := d.TargetID
	res := h.stackTargetReq(stacks.Target{Kind: stacks.TargetCluster, ID: clusterID}, name)
	if !middleware.AllowedOn(r.Context(), perm, res) {
		h.writeScopeDenied(w, r, perm, res, "stack "+name)
		return
	}
	// A rollback is what resolves a bad rollout, so it ends the hold an
	// update in progress keeps on the stack; resume and deploy wait.
	var (
		release func()
		ended   *swarmHold
	)
	if action == agents.SwarmServiceRollback {
		release, ended, err = h.endSwarmHold(clusterID, name, stacklock.OpDeploy)
	} else {
		release, err = h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, name), stacklock.OpDeploy)
	}
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	wrote := false
	// A rollback that ended a hold and then wrote nothing hands the lock
	// back, so the rollout stays held and still runs what was to follow it.
	defer func(ctx context.Context) {
		switch {
		case wrote:
			h.holdWhileRollingOut(ctx, clusterID, name, release)
		case ended != nil:
			h.holdWhileRollingOutThen(ctx, clusterID, name, release, ended.settled)
		default:
			release()
		}
	}(r.Context())
	if h.refuseMigrating(w, r, name) {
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
	var svc *agents.SwarmService
	for i := range list.Services {
		if s := list.Services[i]; s.Name == full && s.Stack == name && s.SpecHash != "" {
			svc = &list.Services[i]
			break
		}
	}
	if svc == nil {
		writeError(w, http.StatusNotFound, "no service "+service+" of stack "+name+" on the cluster")
		return
	}
	if action == agents.SwarmServiceRollback && (h.refuseUnseenRollback(w, r, clusterID, reader, name, svc.ID) || h.refuseOwnMountsRollback(w, r, clusterID, reader, name, svc.ID)) {
		return
	}
	managers, err := h.Clusters.WriteHosts(r.Context(), clusterID)
	if err != nil {
		writeSwarmWriteError(w, err)
		return
	}
	req := agents.SwarmServiceActionReq{Stack: name, Service: full, ID: svc.ID, Action: action}
	wctx := context.WithoutCancel(r.Context())
	var (
		out     agents.SwarmWriteResult
		manager string
	)
	for _, m := range managers {
		hostRelease, lerr := h.StackLocks.TryLock(stacklock.HostKey(m, name), stacklock.OpDeploy)
		if lerr != nil {
			err = lerr
			continue
		}
		manager = m
		out, err = h.swarmService().SwarmServiceAction(wctx, m, req)
		hostRelease()
		if !writeNotSent(err) {
			break
		}
	}
	unknown := errors.Is(err, host.ErrSwarmWriteUnknown)
	if errors.Is(err, agents.ErrSwarmWriteRefused) {
		h.auditDetached(r, auditAction, full, map[string]any{
			"stack": name, "cluster": clusterID, "manager": manager, "id": svc.ID, "result": "refused", "error": err.Error(),
		})
	}
	if err != nil && !unknown {
		if writeStackBusy(w, err) {
			return
		}
		writeSwarmWriteError(w, err)
		return
	}
	if unknown {
		out = agents.SwarmWriteResult{Name: full, ID: svc.ID, Action: agents.SwarmActionUnknown, Error: err.Error()}
	}
	wrote = true
	h.auditDetached(r, auditAction, full, map[string]any{
		"stack": name, "cluster": clusterID, "manager": manager, "id": svc.ID, "result": out.Action, "error": out.Error,
		"update_state": svc.UpdateState,
	})
	status := http.StatusOK
	if out.Action != agents.SwarmActionUpdated {
		status = http.StatusBadGateway
	}
	writeJSON(w, status, swarmServiceActionResponse{Stack: name, Service: service, ClusterID: clusterID, Manager: manager, SwarmWriteResult: out})
}
