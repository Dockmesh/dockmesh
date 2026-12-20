package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
	"github.com/dockmesh/dockmesh/internal/swarmobjects"
	"github.com/dockmesh/dockmesh/internal/swarmwrite"
)

// swarmRotateOps switches services to a new version of a secret or config.
type swarmRotateOps interface {
	SwarmServiceRefs(ctx context.Context, hostID string, req agents.SwarmServiceRefsReq) (agents.SwarmWriteResult, error)
	SwarmRotates(hostID string) bool
	SwarmService(ctx context.Context, hostID, service string) (agents.SwarmServiceDetail, error)
}

func (h *Handlers) swarmRotations() swarmRotateOps {
	if a, ok := h.swarm().(swarmRotateOps); ok {
		return a
	}
	return h.Hosts
}

// maxGapChecks bounds the service reads a preview makes to tell which
// consumers restart with a gap.
const maxGapChecks = 50

type rotateRequest struct {
	Value    string `json:"value,omitempty"`
	Encoding string `json:"encoding,omitempty"`
	// Retry switches the consumers still on an older version to the
	// active one, without a new value.
	Retry bool `json:"retry,omitempty"`
	// Confirm is the hash of the preview the user saw.
	Confirm string `json:"confirm"`
	// Switch names the services not deployed by Dockmesh that are switched
	// too, by id. Others keep their version.
	Switch []string `json:"switch,omitempty"`
}

// rotateConsumer is a service whose current spec uses a version of the
// object. Dockmesh switches the services of its stacks; the others only
// when the user ticks them.
type rotateConsumer struct {
	ServiceID string `json:"service_id"`
	Service   string `json:"service"`
	Stack     string `json:"stack,omitempty"`
	Dockmesh  bool   `json:"dockmesh"`
	// Version is the newest version of the object the service uses.
	Version int `json:"version"`
	// Gap: one replica that stops before its replacement starts.
	Gap bool `json:"gap,omitempty"`
	// UpdateState is set while the service's own update runs; it is
	// switched once that ends (Retry).
	UpdateState string `json:"update_state,omitempty"`

	fromIDs []string
}

type rotatePreview struct {
	ClusterID     string `json:"cluster_id"`
	Kind          string `json:"kind"`
	Name          string `json:"name"`
	Retry         bool   `json:"retry"`
	FromVersion   int    `json:"from_version"`
	FromSwarmName string `json:"from_swarm_name"`
	ToVersion     int    `json:"to_version"`
	ToSwarmName   string `json:"to_swarm_name"`
	// Consumers are named only with stacks.view on the cluster; the
	// others are counted in HiddenConsumers and never switched unless
	// Dockmesh deployed them.
	Consumers       []rotateConsumer `json:"consumers"`
	HiddenConsumers int              `json:"hidden_consumers,omitempty"`
	Hash            string           `json:"hash"`

	all []rotateConsumer
}

// rotateResult is one consumer's outcome: updated, unchanged (already on
// the new version), busy, failed, unknown or skipped (not ticked).
type rotateResult struct {
	Service string `json:"service,omitempty"`
	Stack   string `json:"stack,omitempty"`
	Result  string `json:"result"`
	Error   string `json:"error,omitempty"`
}

type rotateResponse struct {
	ClusterID string         `json:"cluster_id"`
	Kind      string         `json:"kind"`
	Name      string         `json:"name"`
	Version   int            `json:"version"`
	SwarmName string         `json:"swarm_name"`
	Manager   string         `json:"manager"`
	Results   []rotateResult `json:"results"`
	// Rolling: some consumers still use an older version.
	Rolling bool `json:"rolling"`
	// Error is set when the new version was stored but the manager did
	// not answer its create; Push to Swarm and Retry finish it.
	Error string `json:"error,omitempty"`
}

const (
	rotateSkipped = "skipped"
	rotateHidden  = "hidden"
)

// rotationPlan lists the services to switch, from one manager's list. For
// a new value every consumer of any version moves; a retry moves the ones
// not on the active version.
func (h *Handlers) rotationPlan(ctx context.Context, acc *rbac.Access, manager, kind string, stored swarmobjects.Object, objs agents.SwarmObjectsResp, retry bool) (rotatePreview, error) {
	active, ok := stored.Active()
	if !ok {
		return rotatePreview{}, swarmobjects.ErrChanged
	}
	p := rotatePreview{
		ClusterID: stored.ClusterID, Kind: kind, Name: stored.Name, Retry: retry,
		FromVersion: active.Version, FromSwarmName: active.SwarmName, ToVersion: active.Version, ToSwarmName: active.SwarmName,
		Consumers: []rotateConsumer{},
	}
	if !retry {
		next, err := h.SwarmObjects.NextVersion(ctx, stored)
		if err != nil {
			return rotatePreview{}, err
		}
		p.ToVersion, p.ToSwarmName = next, agents.UIObjectSwarmName(stored.Name, next)
	}
	byID := map[string]*rotateConsumer{}
	var order []string
	for _, x := range uiVersions(objectsOf(objs, kind), stored.Name) {
		if retry && x.Name == active.SwarmName {
			continue
		}
		v, _ := strconv.Atoi(x.Labels[agents.LabelDockmeshVersion])
		for _, u := range x.UsedBy {
			if !u.Current {
				continue
			}
			c := byID[u.ServiceID]
			if c == nil {
				c = &rotateConsumer{ServiceID: u.ServiceID, Service: u.Service}
				byID[u.ServiceID] = c
				order = append(order, u.ServiceID)
			}
			c.Version = max(c.Version, v)
			c.fromIDs = append(c.fromIDs, x.ID)
		}
	}
	if len(order) > 0 {
		svcs, err := h.swarm().SwarmServices(ctx, manager)
		if err != nil {
			return rotatePreview{}, err
		}
		deployed := h.dockmeshClusterStacks(ctx, stored.ClusterID)
		for _, s := range svcs.Services {
			if c := byID[s.ID]; c != nil {
				c.Dockmesh = s.SpecHash != "" && s.Stack != "" && strings.HasPrefix(s.Name, s.Stack+"_") && slices.Contains(deployed, s.Stack)
				if c.Dockmesh {
					c.Stack = s.Stack
				}
				c.UpdateState = s.UpdateState
			}
		}
	}
	slices.SortFunc(order, func(a, b string) int { return strings.Compare(byID[a].Service, byID[b].Service) })
	seeStacks := acc.AllowsOn(rbac.PermStacksView, rbac.Resource{ClusterID: stored.ClusterID})
	for i, id := range order {
		c := byID[id]
		slices.Sort(c.fromIDs)
		if i < maxGapChecks {
			c.Gap = h.restartsWithGap(ctx, manager, id)
		}
		p.all = append(p.all, *c)
		if seeStacks {
			p.Consumers = append(p.Consumers, *c)
		} else {
			p.HiddenConsumers++
		}
	}
	p.Hash = rotationHash(p)
	return p, nil
}

// restartsWithGap reports a replicated service with one replica whose
// update stops the old task before the new one runs.
func (h *Handlers) restartsWithGap(ctx context.Context, manager, serviceID string) bool {
	d, err := h.swarmRotations().SwarmService(ctx, manager, serviceID)
	if err != nil || d.Mode != "replicated" || d.Replicas == nil || *d.Replicas > 1 {
		return false
	}
	return d.UpdateConfig == nil || d.UpdateConfig.Order != string(swarm.UpdateOrderStartFirst)
}

// rotationHash names what the user confirms: the versions and every
// consumer with the versions it uses. A service deployed, switched or
// removed after the preview makes it stale.
func rotationHash(p rotatePreview) string {
	type entry struct {
		ID, Stack string
		Dockmesh  bool
		From      []string
	}
	v := struct {
		Kind, Name, From, To string
		Retry                bool
		Consumers            []entry
	}{Kind: p.Kind, Name: p.Name, From: p.FromSwarmName, To: p.ToSwarmName, Retry: p.Retry}
	for _, c := range p.all {
		v.Consumers = append(v.Consumers, entry{ID: c.ServiceID, Stack: c.Stack, Dockmesh: c.Dockmesh, From: c.fromIDs})
	}
	slices.SortFunc(v.Consumers, func(a, b entry) int { return strings.Compare(a.ID, b.ID) })
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

func (h *Handlers) previewRotation(w http.ResponseWriter, r *http.Request, kind string) {
	stored, ok := h.storedObject(w, r, kind)
	if !ok {
		return
	}
	var body rotateRequest
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if _, ok := stored.Active(); !ok {
		writeError(w, http.StatusConflict, "no active version is stored")
		return
	}
	c, err := h.Clusters.Get(r.Context(), stored.ClusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	if !objectsWritable(w, c) {
		return
	}
	acc := middleware.AccessOf(r.Context())
	err = h.forEachObjectManager(r.Context(), stored.ClusterID, func(ctx context.Context, manager string, objs agents.SwarmObjectsResp) (bool, error) {
		if !h.swarmRotations().SwarmRotates(manager) {
			return false, host.ErrAgentNoSwarmRotate
		}
		if objs.Truncated {
			writeTruncated(w)
			return true, nil
		}
		p, err := h.rotationPlan(ctx, acc, manager, kind, stored, objs, body.Retry)
		if err != nil {
			return false, err
		}
		writeJSON(w, http.StatusOK, p)
		return true, nil
	})
	if err != nil {
		writeRotateError(w, err)
	}
}

func writeRotateError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, host.ErrAgentNoSwarmRotate):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error(), "code": "agent_too_old"})
	case errors.Is(err, swarmobjects.ErrChanged):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "rotation_changed"})
	default:
		writeSwarmObjectError(w, err)
	}
}

// rotation is one rotate request on its way through a manager.
type rotation struct {
	clusterID, kind, manager string
	stored                   swarmobjects.Object
	toID, toName             string
	toVersion                int
	results                  []rotateResult
	hidden                   bool
}

func (h *Handlers) rotateObject(w http.ResponseWriter, r *http.Request, kind, action string) {
	stored, ok := h.storedObject(w, r, kind)
	if !ok {
		return
	}
	var body rotateRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxObjectBody)
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	var value []byte
	if body.Retry {
		if body.Value != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a retry takes no value", "code": "swarm_object_invalid"})
			return
		}
	} else {
		v, err := objectValue(kind, clusterObjectCreateRequest{Value: body.Value, Encoding: body.Encoding})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "code": "swarm_object_invalid"})
			return
		}
		value = v
	}
	body.Value = ""
	if kind == objectSecret && !body.Retry && !h.SwarmObjects.SealsSecrets() {
		writeSwarmObjectError(w, swarmobjects.ErrEncryptionOff)
		return
	}
	clusterID := stored.ClusterID
	c, err := h.Clusters.Get(r.Context(), clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	if !objectsWritable(w, c) {
		return
	}
	defer h.lockObject(clusterID, kind, stored.Name)()
	// Reread under the lock: a rotation that finished meanwhile changed
	// the active version.
	if stored, err = h.SwarmObjects.Get(r.Context(), clusterID, kind, stored.Name); err != nil {
		writeSwarmObjectError(w, err)
		return
	}
	acc := middleware.AccessOf(r.Context())
	actor := middleware.UserID(r.Context())
	err = h.forEachObjectManager(r.Context(), clusterID, func(ctx context.Context, manager string, objs agents.SwarmObjectsResp) (bool, error) {
		if !h.swarmRotations().SwarmRotates(manager) {
			return false, host.ErrAgentNoSwarmRotate
		}
		if objs.Truncated {
			writeTruncated(w)
			return true, nil
		}
		p, err := h.rotationPlan(ctx, acc, manager, kind, stored, objs, body.Retry)
		if err != nil {
			return false, err
		}
		if body.Confirm != p.Hash {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "the services using it changed since the preview; check the preview again", "code": "rotation_changed", "preview": p,
			})
			return true, nil
		}
		ticked := map[string]bool{}
		for _, id := range body.Switch {
			i := slices.IndexFunc(p.Consumers, func(c rotateConsumer) bool { return c.ServiceID == id })
			if i < 0 || p.Consumers[i].Dockmesh {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "switch names a service the preview doesn't offer", "code": "swarm_object_invalid"})
				return true, nil
			}
			ticked[id] = true
		}
		rot := &rotation{clusterID: clusterID, kind: kind, manager: manager, stored: stored,
			hidden: !acc.AllowsOn(rbac.PermStacksView, rbac.Resource{ClusterID: clusterID})}
		active, _ := stored.Active()
		details := map[string]any{"cluster": clusterID, "manager": manager, "from_version": active.Version, "retry": body.Retry}
		out := rotateResponse{ClusterID: clusterID, Kind: kind, Name: stored.Name, Manager: manager, Results: []rotateResult{}}
		if body.Retry {
			x, found := findExact(objectsOf(objs, kind), active.SwarmName)
			if !found || !agents.OwnedUIObject(x.Labels, stored.Name) {
				writeJSON(w, http.StatusConflict, map[string]string{
					"error": fmt.Sprintf("%s is not in the Swarm; push it first", active.SwarmName), "code": "swarm_object_missing",
				})
				return true, nil
			}
			if active.SwarmID != "" && x.ID != active.SwarmID {
				writeJSON(w, http.StatusConflict, map[string]string{
					"error": fmt.Sprintf("%s was replaced outside Dockmesh; rotate to a new value", active.SwarmName), "code": "swarm_object_replaced",
				})
				return true, nil
			}
			rot.toID, rot.toName, rot.toVersion = x.ID, x.Name, active.Version
		} else {
			done, err := h.createRotatedVersion(ctx, w, r, rot, actor, value, action, details)
			value = nil
			if done || err != nil {
				return done, err
			}
		}
		details["to_version"], details["swarm_name"] = rot.toVersion, rot.toName
		out.Version, out.SwarmName = rot.toVersion, rot.toName
		results := make([]agents.SwarmWriteResult, len(p.all))
		byStack := map[string][]int{}
		var stacks []string
		for i, cons := range p.all {
			switch {
			case cons.Dockmesh:
				if _, seen := byStack[cons.Stack]; !seen {
					stacks = append(stacks, cons.Stack)
				}
				byStack[cons.Stack] = append(byStack[cons.Stack], i)
			case ticked[cons.ServiceID]:
				results[i] = h.switchService(ctx, rot, cons, "", 0, "")
			default:
				results[i] = agents.SwarmWriteResult{Action: rotateSkipped}
			}
		}
		for _, stack := range stacks {
			h.switchStackServices(ctx, rot, stack, p.all, byStack[stack], results)
		}
		for i, cons := range p.all {
			rot.add(cons, results[i])
		}
		out.Results = rot.results
		var switched, skipped, failed []string
		for i, res := range rot.results {
			name := p.all[i].Service
			switch res.Result {
			case agents.SwarmActionUpdated, agents.SwarmActionUnchanged:
				switched = append(switched, name)
			case rotateSkipped:
				skipped = append(skipped, name)
			default:
				failed = append(failed, name+": "+res.Result)
				out.Rolling = true
			}
		}
		out.Rolling = out.Rolling || len(skipped) > 0
		details["switched"], details["skipped"], details["not_switched"] = nonNil(switched), nonNil(skipped), nonNil(failed)
		h.auditDetached(r, action, stored.Name, details)
		h.collectUIVersions(context.WithoutCancel(ctx), r, clusterID, kind, stored.Name, manager)
		h.refreshObjectNoticesFrom(context.WithoutCancel(ctx), clusterID, manager)
		writeJSON(w, http.StatusOK, out)
		return true, nil
	})
	if err != nil {
		writeRotateError(w, err)
	}
}

func (rot *rotation) add(c rotateConsumer, res agents.SwarmWriteResult) {
	out := rotateResult{Service: c.Service, Stack: c.Stack, Result: res.Action, Error: res.Error}
	// The error texts name services and stacks.
	if rot.hidden {
		out.Service, out.Stack = "", ""
		switch res.Action {
		case agents.SwarmActionBusy:
			out.Error = "busy; retry later"
		case agents.SwarmActionFailed:
			out.Error = "the switch failed; retry"
		case agents.SwarmActionUnknown:
			out.Error = "the manager did not answer"
		}
	}
	rot.results = append(rot.results, out)
}

// createRotatedVersion stores value as the next version and creates it in
// the Swarm. done is true once the answer is written.
func (h *Handlers) createRotatedVersion(ctx context.Context, w http.ResponseWriter, r *http.Request, rot *rotation, actor string, value []byte, action string, details map[string]any) (bool, error) {
	stored := rot.stored
	prev, _ := stored.Active()
	v, err := h.SwarmObjects.Rotate(ctx, stored, actor, value)
	if err != nil {
		writeRotateError(w, err)
		return true, nil
	}
	res, err := h.swarmObjectWrites().SwarmObjectCreate(context.WithoutCancel(ctx), rot.manager,
		agents.UIObjectCreateReq{Kind: rot.kind, Name: v.SwarmName, Labels: uiLabels(stored.Name, v.Version), Data: value})
	if err != nil && !errors.Is(err, host.ErrSwarmWriteUnknown) {
		if uerr := h.SwarmObjects.UndoRotate(context.WithoutCancel(ctx), stored, v.Version, prev.Version); uerr != nil {
			slog.Error("swarm object: undo a rotation", "cluster", rot.clusterID, "name", stored.Name, "err", uerr)
		}
		if objectWriteNotSent(err) {
			return false, err
		}
		details["to_version"], details["error"] = v.Version, err.Error()
		h.auditDetached(r, action, stored.Name, details)
		writeSwarmObjectError(w, err)
		return true, nil
	}
	if err == nil {
		if serr := h.SwarmObjects.SetSwarmID(context.WithoutCancel(ctx), stored, v.Version, res.ID); serr != nil {
			slog.Warn("swarm object: record id", "cluster", rot.clusterID, "name", stored.Name, "err", serr)
		}
		rot.toID, rot.toName, rot.toVersion = res.ID, v.SwarmName, v.Version
		return false, nil
	}
	details["to_version"], details["swarm_name"], details["error"] = v.Version, v.SwarmName, err.Error()
	h.auditDetached(r, action, stored.Name, details)
	writeJSON(w, http.StatusOK, rotateResponse{
		ClusterID: rot.clusterID, Kind: rot.kind, Name: stored.Name, Version: v.Version, SwarmName: v.SwarmName, Manager: rot.manager,
		Results: []rotateResult{}, Rolling: true,
		Error: "the manager did not answer; if the list shows the " + rot.kind + " missing in the Swarm, push it, then retry the rotation",
	})
	return true, nil
}

// switchStackServices switches the services of one Dockmesh stack under
// the stack's cluster lock, which it holds while Swarm rolls them out. The
// spec-hash label follows the switch when a service ran what Dockmesh
// deployed, as the stack's next deploy resolves the name to the same
// version and must not see a change made outside.
func (h *Handlers) switchStackServices(ctx context.Context, rot *rotation, stack string, all []rotateConsumer, idx []int, results []agents.SwarmWriteResult) {
	release, err := h.StackLocks.TryLock(stacklock.ClusterKey(rot.clusterID, stack), stacklock.OpObjectRotation)
	if err != nil {
		for _, i := range idx {
			results[i] = agents.SwarmWriteResult{Action: agents.SwarmActionBusy, Error: "stack " + stack + " is busy; retry once it is done"}
		}
		return
	}
	exp, _, err := h.exportSwarmStack(ctx, rot.clusterID, stack)
	netNames := swarmNetNames(stack, exp.Networks)
	var states map[string]stacks.SwarmServiceState
	if err == nil {
		states, _ = h.Deployments.SwarmServiceStates(ctx, stack, rot.clusterID)
	}
	updated := false
	for _, i := range idx {
		c := all[i]
		j := slices.IndexFunc(exp.Services, func(s swarm.Service) bool { return s.ID == c.ServiceID })
		if err != nil || j < 0 {
			results[i] = agents.SwarmWriteResult{Action: agents.SwarmActionBusy, Error: "the stack's services could not be read; retry"}
			continue
		}
		s := exp.Services[j]
		from := map[string]bool{}
		for _, id := range c.fromIDs {
			from[id] = true
		}
		switched, changed := swarmwrite.SwitchedSpec(s.Spec, rot.kind, from, rot.toID, rot.toName)
		if !changed {
			results[i] = agents.SwarmWriteResult{Action: agents.SwarmActionUnchanged}
			continue
		}
		liveHash, newHash := swarmconvert.SpecHash(s.Spec, netNames), swarmconvert.SpecHash(switched, netNames)
		label := ""
		if s.Spec.Labels[agents.LabelSpecHash] == liveHash {
			label = newHash
		}
		results[i] = h.switchService(ctx, rot, c, stack, s.Version.Index, label)
		if results[i].Action != agents.SwarmActionUpdated {
			continue
		}
		updated = true
		if st, ok := states[s.Spec.Name]; ok && st.KeptHash != "" && st.KeptHash == liveHash {
			if err := h.Deployments.KeepSwarmLive(ctx, stack, rot.clusterID, s.Spec.Name, newHash, st.Replicas); err != nil {
				slog.Warn("swarm rotation: record the kept spec", "stack", stack, "service", s.Spec.Name, "err", err)
			}
		}
	}
	if !updated {
		release()
		return
	}
	h.holdWhileRollingOutThen(ctx, rot.clusterID, stack, release, nil)
}

func (h *Handlers) switchService(ctx context.Context, rot *rotation, c rotateConsumer, stack string, version uint64, label string) agents.SwarmWriteResult {
	res, err := h.swarmRotations().SwarmServiceRefs(context.WithoutCancel(ctx), rot.manager, agents.SwarmServiceRefsReq{
		Kind: rot.kind, Key: rot.stored.Name, ServiceID: c.ServiceID, Service: c.Service, Stack: stack, Version: version,
		SpecHash: label, FromIDs: c.fromIDs, ToID: rot.toID, ToName: rot.toName,
	})
	switch {
	case errors.Is(err, host.ErrSwarmWriteUnknown):
		return agents.SwarmWriteResult{Action: agents.SwarmActionUnknown, Error: "the manager did not answer; the list shows whether it switched"}
	case errors.Is(err, agents.ErrSwarmWriteRefused):
		return agents.SwarmWriteResult{Action: agents.SwarmActionFailed, Error: refuseText(err)}
	case err != nil:
		slog.Warn("swarm rotation: switch", "cluster", rot.clusterID, "service", c.Service, "err", err)
		return agents.SwarmWriteResult{Action: agents.SwarmActionFailed, Error: "the switch failed; retry"}
	}
	return res
}

// collectUIVersions removes the retired versions of a cluster page object
// that no service names in its current or previous spec, and forgets
// their values. The caller holds the object's lock. A failed remove is
// tried again next time.
func (h *Handlers) collectUIVersions(ctx context.Context, r *http.Request, clusterID, kind, name, manager string) {
	stored, err := h.SwarmObjects.Get(ctx, clusterID, kind, name)
	if err != nil || len(stored.Retiring()) == 0 {
		return
	}
	objs, err := h.swarmObjectWrites().SwarmObjects(ctx, manager)
	if err != nil || objs.Truncated {
		return
	}
	list := objectsOf(objs, kind)
	for _, v := range stored.Retiring() {
		x, found := findExact(list, v.SwarmName)
		if found && agents.OwnedUIObject(x.Labels, name) {
			if len(x.UsedBy) > 0 {
				continue
			}
			res, err := h.swarmObjectWrites().SwarmObjectRemove(ctx, manager, agents.UIObjectRemoveReq{Kind: kind, ID: x.ID, Name: x.Name})
			if err != nil || res.Result.Action != agents.SwarmActionRemoved && res.Result.Action != agents.SwarmActionMissing {
				slog.Info("swarm object: remove an unused version", "cluster", clusterID, "name", x.Name, "err", err)
				continue
			}
			if res.Result.Action == agents.SwarmActionRemoved {
				details := map[string]any{"cluster": clusterID, "manager": manager, "id": x.ID, "version": v.Version, "reason": "unused version"}
				if kind == objectConfig {
					h.auditDetached(r, audit.ActionClusterConfigRemove, x.Name, details)
				} else {
					h.auditDetached(r, audit.ActionClusterSecretRemove, x.Name, details)
				}
			}
		}
		if err := h.SwarmObjects.Gone(ctx, stored, v.Version); err != nil {
			slog.Warn("swarm object: forget a removed version", "cluster", clusterID, "name", v.SwarmName, "err", err)
		}
	}
}

// collectClusterUIVersions runs collectUIVersions for every object of the
// cluster page with retired versions, e.g. once a stack deploy moved its
// services' previous spec on.
func (h *Handlers) collectClusterUIVersions(ctx context.Context, r *http.Request, clusterID string) {
	if h.SwarmObjects == nil {
		return
	}
	var pending []swarmobjects.Object
	for _, kind := range []string{objectSecret, objectConfig} {
		for _, o := range h.storedObjects(ctx, clusterID, kind) {
			if len(o.Retiring()) > 0 {
				pending = append(pending, o)
			}
		}
	}
	if len(pending) == 0 {
		return
	}
	managers, err := h.Clusters.WriteHosts(ctx, clusterID)
	if err != nil {
		return
	}
	i := slices.IndexFunc(managers, h.swarmRotations().SwarmRotates)
	if i < 0 {
		return
	}
	for _, o := range pending {
		release := h.lockObject(clusterID, o.Kind, o.Name)
		h.collectUIVersions(ctx, r, clusterID, o.Kind, o.Name, managers[i])
		release()
	}
}

func objectMissingKey(clusterID, kind, name string) string {
	return clusters.ObjectMissingPrefix(clusterID) + kind + "." + name
}

// RefreshSwarmObjectNotices keeps a warning open for every secret or
// config of the cluster page whose active version the Swarm lost, read
// through manager. The cluster reconcile calls it.
func (h *Handlers) RefreshSwarmObjectNotices(ctx context.Context, clusterID, manager string) {
	h.refreshObjectNoticesFrom(ctx, clusterID, manager)
}

func (h *Handlers) refreshObjectNoticesFrom(ctx context.Context, clusterID, manager string) {
	if h.Notices == nil || h.SwarmObjects == nil {
		return
	}
	stored := map[string][]swarmobjects.Object{
		objectSecret: h.storedObjects(ctx, clusterID, objectSecret),
		objectConfig: h.storedObjects(ctx, clusterID, objectConfig),
	}
	if len(stored[objectSecret])+len(stored[objectConfig]) == 0 {
		if open, err := h.Notices.OpenKeys(ctx, clusters.ObjectMissingPrefix(clusterID)); err != nil || len(open) == 0 {
			return
		}
	}
	objs, err := h.swarmObjectReads().SwarmObjects(ctx, manager)
	if err != nil {
		return
	}
	h.refreshObjectNotices(ctx, clusterID, objs, stored)
}

// refreshObjectNotices raises the missing notices objs calls for and
// resolves the others of the cluster. A list cut short changes nothing.
func (h *Handlers) refreshObjectNotices(ctx context.Context, clusterID string, objs agents.SwarmObjectsResp, stored map[string][]swarmobjects.Object) {
	if h.Notices == nil || objs.Truncated {
		return
	}
	open, err := h.Notices.OpenKeys(ctx, clusters.ObjectMissingPrefix(clusterID))
	if err != nil {
		slog.Warn("swarm object notice", "cluster", clusterID, "err", err)
		return
	}
	want := map[string]bool{}
	clusterName := ""
	for _, kind := range []string{objectSecret, objectConfig} {
		for _, s := range stored[kind] {
			v, ok := s.Active()
			if !ok {
				continue
			}
			if x, found := findExact(objectsOf(objs, kind), v.SwarmName); found && agents.OwnedUIObject(x.Labels, s.Name) && (v.SwarmID == "" || x.ID == v.SwarmID) {
				continue
			}
			key := objectMissingKey(clusterID, kind, s.Name)
			want[key] = true
			if slices.Contains(open, key) {
				continue
			}
			if clusterName == "" {
				clusterName = clusterID
				if c, err := h.Clusters.Get(ctx, clusterID); err == nil {
					clusterName = c.Name
				}
			}
			in := notices.RaiseInput{
				Key: key, Audience: notices.WithPermission(string(managePerm(kind))), Severity: notices.SevWarning,
				Title: i18n.Msg("notice.swarm_secret_missing.title", s.Name, clusterName),
				Body:  i18n.Msg("notice.swarm_secret_missing.body", s.Name, clusterName, v.SwarmName),
				Link:  "/clusters/" + clusterID + "?tab=" + kind + "s",
			}
			if kind == objectConfig {
				in.Title = i18n.Msg("notice.swarm_config_missing.title", s.Name, clusterName)
				in.Body = i18n.Msg("notice.swarm_config_missing.body", s.Name, clusterName, v.SwarmName)
			}
			if err := h.Notices.Raise(ctx, in); err != nil {
				slog.Warn("swarm object notice", "cluster", clusterID, "name", s.Name, "err", err)
			}
		}
	}
	for _, k := range open {
		if !want[k] {
			if err := h.Notices.Resolve(ctx, k); err != nil {
				slog.Warn("swarm object notice", "cluster", clusterID, "key", k, "err", err)
			}
		}
	}
}

// objectRolling is a rotation that has not reached every service: Behind
// still use an older version.
type objectRolling struct {
	Version      int      `json:"version"`
	Switched     int      `json:"switched"`
	Behind       []string `json:"behind"`
	HiddenBehind int      `json:"hidden_behind,omitempty"`
}

// markRotations marks the rows of retired versions of the cluster page's
// objects, and the active version's row of an object some services have
// not been switched to.
func markRotations(acc *rbac.Access, clusterID string, out []clusterObject, list []agents.SwarmObject, stored []swarmobjects.Object) {
	for _, s := range stored {
		v, ok := s.Active()
		if !ok {
			continue
		}
		retiring := map[string]bool{}
		for _, x := range s.Retiring() {
			retiring[x.SwarmName] = true
		}
		var switched, behind []string
		for _, x := range uiVersions(list, s.Name) {
			for _, u := range x.UsedBy {
				if !u.Current {
					continue
				}
				if x.Name == v.SwarmName {
					switched = append(switched, u.ServiceID)
				} else if !slices.Contains(behind, u.Service) {
					behind = append(behind, u.Service)
				}
			}
		}
		slices.Sort(behind)
		for i := range out {
			o := &out[i]
			if o.Kind != agents.ObjectKindUI || o.Key != s.Name {
				continue
			}
			if retiring[o.Name] {
				o.Retiring = true
			}
			if o.Name == v.SwarmName && len(behind) > 0 {
				shown, hidden := visibleNames(acc, clusterID, behind)
				o.Rolling = &objectRolling{Version: v.Version, Switched: len(switched), Behind: nonNil(shown), HiddenBehind: hidden}
			}
		}
	}
}

// PreviewClusterSecretRotation lists the services a rotation of a secret
// of the cluster page switches, and the ones only switched when ticked.
//
//	POST /api/v1/clusters/{id}/secrets/{name}/rotate/preview
func (h *Handlers) PreviewClusterSecretRotation(w http.ResponseWriter, r *http.Request) {
	h.previewRotation(w, r, objectSecret)
}

// RotateClusterSecret stores a new value of a secret of the cluster page
// as its next version, creates it in the Swarm and switches the services
// to it; the old version is removed once no service uses it. With retry
// it switches the services still on an older version.
//
//	POST /api/v1/clusters/{id}/secrets/{name}/rotate
func (h *Handlers) RotateClusterSecret(w http.ResponseWriter, r *http.Request) {
	h.rotateObject(w, r, objectSecret, audit.ActionClusterSecretRotate)
}

// PreviewClusterConfigRotation is PreviewClusterSecretRotation for configs.
//
//	POST /api/v1/clusters/{id}/configs/{name}/rotate/preview
func (h *Handlers) PreviewClusterConfigRotation(w http.ResponseWriter, r *http.Request) {
	h.previewRotation(w, r, objectConfig)
}

// RotateClusterConfig is RotateClusterSecret for configs.
//
//	POST /api/v1/clusters/{id}/configs/{name}/rotate
func (h *Handlers) RotateClusterConfig(w http.ResponseWriter, r *http.Request) {
	h.rotateObject(w, r, objectConfig, audit.ActionClusterConfigRotate)
}
