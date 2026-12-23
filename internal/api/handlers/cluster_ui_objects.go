package handlers

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/swarmobjects"
)

// swarmObjectWriteOps writes the secrets and configs of the cluster page
// through a manager.
type swarmObjectWriteOps interface {
	SwarmObjects(ctx context.Context, hostID string) (agents.SwarmObjectsResp, error)
	SwarmObjectCreate(ctx context.Context, hostID string, req agents.UIObjectCreateReq) (agents.UIObjectCreateResp, error)
	SwarmObjectRemove(ctx context.Context, hostID string, req agents.UIObjectRemoveReq) (agents.UIObjectRemoveResp, error)
}

func (h *Handlers) swarmObjectWrites() swarmObjectWriteOps {
	if a, ok := h.swarm().(swarmObjectWriteOps); ok {
		return a
	}
	return h.Hosts
}

// maxObjectBody bounds a create request: a config's 1000 KB as base64
// plus the JSON around it.
const maxObjectBody = 1400 << 10

type clusterObjectCreateRequest struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	// Encoding of Value: "utf-8" (default) or "base64" for binary data.
	Encoding string `json:"encoding,omitempty"`
}

type clusterObjectCopyRequest struct {
	Cluster string `json:"cluster"`
}

// clusterObjectWritten answers a create, push or copy. Error is set when
// Dockmesh stored the object but the Swarm doesn't have it yet.
type clusterObjectWritten struct {
	ClusterID string `json:"cluster_id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Version   int    `json:"version"`
	SwarmName string `json:"swarm_name"`
	ID        string `json:"id,omitempty"`
	Manager   string `json:"manager,omitempty"`
	InSwarm   bool   `json:"in_swarm"`
	Error     string `json:"error,omitempty"`
}

func managePerm(kind string) rbac.Perm {
	if kind == objectConfig {
		return rbac.PermConfigsManage
	}
	return rbac.PermSecretsManage
}

func objectsOf(res agents.SwarmObjectsResp, kind string) []agents.SwarmObject {
	if kind == objectConfig {
		return res.Configs
	}
	return res.Secrets
}

func (h *Handlers) uiObjectsReady(w http.ResponseWriter) bool {
	if h.SwarmObjects == nil || h.Clusters == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "Swarm secrets and configs are not available")
		return false
	}
	return true
}

// objectsWritable answers 409 for a cluster without quorum or without a
// reachable manager.
func objectsWritable(w http.ResponseWriter, c clusters.Cluster) bool {
	if c.Status == nil {
		return true
	}
	switch c.Status.State {
	case clusters.StateNoQuorum:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the cluster has no quorum; secrets and configs can't change until a majority of managers is back", "code": "swarm_object_refused", "refused": refuseNoQuorum})
		return false
	case clusters.StateUnreachable:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no manager of the cluster can be reached; secrets and configs can't change now", "code": "swarm_object_refused", "refused": refuseUnreachable})
		return false
	}
	return true
}

func objectWriteNotSent(err error) bool {
	return placementNotSent(err) || errors.Is(err, host.ErrAgentNoSwarmObjectsWrite) || errors.Is(err, host.ErrAgentNoSwarmObjects) ||
		errors.Is(err, host.ErrAgentNoSwarmRotate)
}

// forEachObjectManager runs fn with every manager that can write secrets
// and configs and its object list, until fn returns done. The checks and
// the write of one attempt go to the same manager.
func (h *Handlers) forEachObjectManager(ctx context.Context, clusterID string, fn func(ctx context.Context, manager string, objs agents.SwarmObjectsResp) (done bool, err error)) error {
	managers, err := h.Clusters.WriteHosts(ctx, clusterID)
	if err != nil {
		return err
	}
	last := clusters.ErrNoWriter
	for _, m := range managers {
		objs, err := h.swarmObjectWrites().SwarmObjects(ctx, m)
		if err != nil {
			if !objectWriteNotSent(err) {
				return err
			}
			last = err
			continue
		}
		done, err := fn(ctx, m, objs)
		if done {
			return nil
		}
		if err != nil && !objectWriteNotSent(err) {
			return err
		}
		last = err
	}
	return last
}

func writeSwarmObjectError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, host.ErrAgentNoSwarmObjectsWrite), errors.Is(err, host.ErrAgentNoSwarmObjects):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error(), "code": "agent_too_old"})
	case errors.Is(err, clusters.ErrNotFound), errors.Is(err, swarmobjects.ErrNoCluster):
		writeError(w, http.StatusNotFound, clusters.ErrNotFound.Error())
	case errors.Is(err, swarmobjects.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error(), "code": "swarm_object_not_stored"})
	case errors.Is(err, swarmobjects.ErrEncryptionOff), errors.Is(err, secrets.ErrSealedButDisabled):
		writeJSON(w, http.StatusConflict, map[string]string{"error": swarmobjects.ErrEncryptionOff.Error(), "code": "encryption_off"})
	case errors.Is(err, agents.ErrSwarmWriteRefused):
		writeJSON(w, http.StatusConflict, map[string]string{"error": refuseText(err), "code": "swarm_write_refused"})
	default:
		writeSwarmWriteError(w, err)
	}
}

func uiLabels(name string, version int) map[string]string {
	return map[string]string{
		agents.LabelDockmeshObject: agents.ObjectKindUI, agents.LabelDockmeshKey: name, agents.LabelDockmeshVersion: strconv.Itoa(version),
	}
}

// objectValue decodes and bounds the value of a create request.
func objectValue(kind string, body clusterObjectCreateRequest) ([]byte, error) {
	var value []byte
	switch body.Encoding {
	case "", "utf-8":
		value = []byte(body.Value)
	case "base64":
		b, err := base64.StdEncoding.DecodeString(body.Value)
		if err != nil {
			return nil, errors.New("value is not valid base64")
		}
		value = b
	default:
		return nil, errors.New("encoding must be utf-8 or base64")
	}
	limit := agents.MaxUIObjectBytes(kind)
	if len(value) == 0 || len(value) > limit {
		return nil, fmt.Errorf("the value must be 1 byte to %d KB", limit/1024)
	}
	return value, nil
}

// lockObject serialises create, push, copy and delete of one object, so a
// push can't recreate what a delete just removed.
// A caller holds at most one of these locks at a time; two names may share
// a stripe.
func (h *Handlers) lockObject(clusterID, kind, name string) func() {
	f := fnv.New32a()
	_, _ = f.Write([]byte(clusterID + "/" + kind + "/" + name))
	mu := &h.objectLocks[f.Sum32()%uint32(len(h.objectLocks))]
	mu.Lock()
	return mu.Unlock
}

func writeObjectExists(w http.ResponseWriter, kind, name string) {
	writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("a %s named %s exists on this cluster", kind, name), "code": "swarm_object_exists"})
}

// writeTruncated refuses a write checked against a list the manager cut
// short: a name beyond the cut would go unseen.
func writeTruncated(w http.ResponseWriter) {
	writeJSON(w, http.StatusConflict, map[string]string{
		"error": "the Swarm has more secrets and configs than Dockmesh reads at once, so names can't be checked; use the docker CLI", "code": "swarm_object_refused",
	})
}

// takenInSwarm returns a Swarm object whose name is name or one of the
// version names an object of that name would take.
func takenInSwarm(list []agents.SwarmObject, name string) (agents.SwarmObject, bool) {
	for _, o := range list {
		if agents.IsUIObjectVersionOf(o.Name, name) {
			return o, true
		}
	}
	return agents.SwarmObject{}, false
}

// createUIObject stores value as a new object of clusterID and creates its
// first version in the Swarm. When the manager's answer is lost, the
// object stays stored, so Push to Swarm can finish it.
func (h *Handlers) createUIObject(w http.ResponseWriter, r *http.Request, clusterID, kind, name string, value []byte, action string, extra map[string]any) {
	defer h.lockObject(clusterID, kind, name)()
	if _, err := h.SwarmObjects.Get(r.Context(), clusterID, kind, name); err == nil {
		writeObjectExists(w, kind, name)
		return
	}
	actor := middleware.UserID(r.Context())
	details := map[string]any{"cluster": clusterID, "kind": kind}
	for k, v := range extra {
		details[k] = v
	}
	err := h.forEachObjectManager(r.Context(), clusterID, func(ctx context.Context, manager string, objs agents.SwarmObjectsResp) (bool, error) {
		if objs.Truncated {
			writeTruncated(w)
			return true, nil
		}
		if o, taken := takenInSwarm(objectsOf(objs, kind), name); taken {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": fmt.Sprintf("the Swarm already has a %s named %s; pick another name", kind, o.Name), "code": "swarm_object_exists",
			})
			return true, nil
		}
		stored, err := h.SwarmObjects.Create(ctx, clusterID, kind, name, actor, value)
		if errors.Is(err, swarmobjects.ErrExists) {
			writeObjectExists(w, kind, name)
			return true, nil
		}
		if err != nil {
			writeSwarmObjectError(w, err)
			return true, nil
		}
		v, _ := stored.Active()
		details["swarm_name"], details["version"], details["manager"] = v.SwarmName, v.Version, manager
		res, err := h.swarmObjectWrites().SwarmObjectCreate(context.WithoutCancel(ctx), manager,
			agents.UIObjectCreateReq{Kind: kind, Name: v.SwarmName, Labels: uiLabels(name, v.Version), Data: value})
		if err != nil && !errors.Is(err, host.ErrSwarmWriteUnknown) {
			if derr := h.SwarmObjects.Drop(context.WithoutCancel(ctx), stored); derr != nil {
				slog.Warn("swarm object: drop after a failed create", "cluster", clusterID, "name", name, "err", derr)
			}
			if objectWriteNotSent(err) {
				return false, err
			}
			details["error"] = err.Error()
			h.auditDetached(r, action, name, details)
			writeSwarmObjectError(w, err)
			return true, nil
		}
		out := clusterObjectWritten{ClusterID: clusterID, Kind: kind, Name: name, Version: v.Version, SwarmName: v.SwarmName, Manager: manager}
		if err != nil {
			details["error"] = err.Error()
			out.Error = "the manager did not answer; if the list shows the " + kind + " missing in the Swarm, push it"
		} else {
			out.ID, out.InSwarm = res.ID, true
			if serr := h.SwarmObjects.SetSwarmID(context.WithoutCancel(ctx), stored, v.Version, res.ID); serr != nil {
				slog.Warn("swarm object: record id", "cluster", clusterID, "name", name, "err", serr)
			}
		}
		h.auditDetached(r, action, name, details)
		writeJSON(w, http.StatusCreated, out)
		return true, nil
	})
	if err != nil {
		writeSwarmObjectError(w, err)
	}
}

// createClusterObject handles the create of either kind.
func (h *Handlers) createClusterObject(w http.ResponseWriter, r *http.Request, kind, action string) {
	if !h.uiObjectsReady(w) {
		return
	}
	clusterID := chi.URLParam(r, "id")
	var body clusterObjectCreateRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxObjectBody)
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	name := strings.TrimSpace(body.Name)
	if !agents.ValidUIObjectName(name) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("a name has 1 to %d letters, digits, '.', '-' or '_', starts and ends with a letter or digit, and doesn't end in _v<number>", agents.MaxUIObjectName),
			"code":  "swarm_object_invalid",
		})
		return
	}
	value, err := objectValue(kind, body)
	body.Value = ""
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "code": "swarm_object_invalid"})
		return
	}
	if kind == objectSecret && !h.SwarmObjects.SealsSecrets() {
		writeSwarmObjectError(w, swarmobjects.ErrEncryptionOff)
		return
	}
	c, err := h.Clusters.Get(r.Context(), clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	if !objectsWritable(w, c) {
		return
	}
	h.createUIObject(w, r, clusterID, kind, name, value, action, nil)
}

// CreateClusterSecret stores a secret sealed and creates it in the Swarm
// as <name>_v1. Refused while secrets encryption is off.
//
//	POST /api/v1/clusters/{id}/secrets
func (h *Handlers) CreateClusterSecret(w http.ResponseWriter, r *http.Request) {
	h.createClusterObject(w, r, objectSecret, audit.ActionClusterSecretCreate)
}

// CreateClusterConfig stores a config and creates it in the Swarm as
// <name>_v1.
//
//	POST /api/v1/clusters/{id}/configs
func (h *Handlers) CreateClusterConfig(w http.ResponseWriter, r *http.Request) {
	h.createClusterObject(w, r, objectConfig, audit.ActionClusterConfigCreate)
}

// storedObject loads the object of the cluster page named by the URL;
// false when the answer is written.
func (h *Handlers) storedObject(w http.ResponseWriter, r *http.Request, kind string) (swarmobjects.Object, bool) {
	if !h.uiObjectsReady(w) {
		return swarmobjects.Object{}, false
	}
	name := chi.URLParam(r, "name")
	o, err := h.SwarmObjects.Get(r.Context(), chi.URLParam(r, "id"), kind, name)
	if errors.Is(err, swarmobjects.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("no %s named %s was created on this cluster's page", kind, name), "code": "swarm_object_not_stored"})
		return swarmobjects.Object{}, false
	}
	if err != nil {
		slog.Error("swarm object: load", "name", name, "err", err)
		writeError(w, http.StatusInternalServerError, "load secret or config failed")
		return swarmobjects.Object{}, false
	}
	return o, true
}

func (h *Handlers) pushClusterObject(w http.ResponseWriter, r *http.Request, kind, action string) {
	stored, ok := h.storedObject(w, r, kind)
	if !ok {
		return
	}
	defer h.lockObject(stored.ClusterID, kind, stored.Name)()
	clusterID := stored.ClusterID
	c, err := h.Clusters.Get(r.Context(), clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	if !objectsWritable(w, c) {
		return
	}
	v, ok := stored.Active()
	if !ok {
		writeError(w, http.StatusConflict, "no active version is stored")
		return
	}
	out := clusterObjectWritten{ClusterID: clusterID, Kind: kind, Name: stored.Name, Version: v.Version, SwarmName: v.SwarmName}
	err = h.forEachObjectManager(r.Context(), clusterID, func(ctx context.Context, manager string, objs agents.SwarmObjectsResp) (bool, error) {
		out.Manager = manager
		if o, found := findExact(objectsOf(objs, kind), v.SwarmName); found {
			if !agents.OwnedUIObject(o.Labels, stored.Name) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("the Swarm has a %s named %s that was not created here", kind, v.SwarmName), "code": "swarm_object_exists"})
				return true, nil
			}
			if v.SwarmID != "" && o.ID != v.SwarmID {
				writeJSON(w, http.StatusConflict, map[string]string{
					"error": fmt.Sprintf("%s was replaced outside Dockmesh; remove it in the Swarm and push again, or rotate to a new value", v.SwarmName), "code": "swarm_object_replaced",
				})
				return true, nil
			}
			out.ID, out.InSwarm = o.ID, true
			writeJSON(w, http.StatusOK, out)
			return true, nil
		}
		value, err := h.SwarmObjects.Value(ctx, stored, v.Version)
		if err != nil {
			writeSwarmObjectError(w, err)
			return true, nil
		}
		res, err := h.swarmObjectWrites().SwarmObjectCreate(context.WithoutCancel(ctx), manager,
			agents.UIObjectCreateReq{Kind: kind, Name: v.SwarmName, Labels: uiLabels(stored.Name, v.Version), Data: value})
		if objectWriteNotSent(err) {
			return false, err
		}
		details := map[string]any{"cluster": clusterID, "swarm_name": v.SwarmName, "version": v.Version, "manager": manager}
		if err != nil {
			details["error"] = err.Error()
			h.auditDetached(r, action, stored.Name, details)
			writeSwarmObjectError(w, err)
			return true, nil
		}
		if serr := h.SwarmObjects.SetSwarmID(context.WithoutCancel(ctx), stored, v.Version, res.ID); serr != nil {
			slog.Warn("swarm object: record id", "cluster", clusterID, "name", stored.Name, "err", serr)
		}
		h.auditDetached(r, action, stored.Name, details)
		h.refreshObjectNoticesFrom(context.WithoutCancel(ctx), clusterID, manager)
		out.ID, out.InSwarm = res.ID, true
		writeJSON(w, http.StatusOK, out)
		return true, nil
	})
	if err != nil {
		writeSwarmObjectError(w, err)
	}
}

// PushClusterSecret creates the active version of a secret of the cluster
// page again from its stored value, when the Swarm lost it. Nothing
// happens when the Swarm has it.
//
//	POST /api/v1/clusters/{id}/secrets/{name}/push
func (h *Handlers) PushClusterSecret(w http.ResponseWriter, r *http.Request) {
	h.pushClusterObject(w, r, objectSecret, audit.ActionClusterSecretPush)
}

// PushClusterConfig is PushClusterSecret for configs.
//
//	POST /api/v1/clusters/{id}/configs/{name}/push
func (h *Handlers) PushClusterConfig(w http.ResponseWriter, r *http.Request) {
	h.pushClusterObject(w, r, objectConfig, audit.ActionClusterConfigPush)
}

func (h *Handlers) copyClusterObject(w http.ResponseWriter, r *http.Request, kind string) {
	stored, ok := h.storedObject(w, r, kind)
	if !ok {
		return
	}
	var body clusterObjectCopyRequest
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	target := strings.TrimSpace(body.Cluster)
	if target == "" || target == stored.ClusterID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "pick another cluster to copy to", "code": "swarm_object_invalid"})
		return
	}
	perm := managePerm(kind)
	if !middleware.AllowedOn(r.Context(), perm, rbac.Resource{ClusterID: target}) {
		h.writeScopeDenied(w, r, perm, rbac.Resource{ClusterID: target}, kind+"s of cluster "+target)
		return
	}
	c, err := h.Clusters.Get(r.Context(), target)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	if !objectsWritable(w, c) {
		return
	}
	release := h.lockObject(stored.ClusterID, kind, stored.Name)
	v, ok := stored.Active()
	var value []byte
	if ok {
		value, err = h.SwarmObjects.Value(r.Context(), stored, v.Version)
	}
	release()
	if !ok {
		writeError(w, http.StatusConflict, "no active version is stored")
		return
	}
	if err != nil {
		writeSwarmObjectError(w, err)
		return
	}
	h.createUIObject(w, r, target, kind, stored.Name, value, audit.ActionClusterObjectCopy,
		map[string]any{"from_cluster": stored.ClusterID, "from_version": v.Version})
}

// CopyClusterSecret copies a secret of the cluster page to another
// cluster, e.g. the one a rebuilt Swarm became. Needs Manage on both.
//
//	POST /api/v1/clusters/{id}/secrets/{name}/copy
func (h *Handlers) CopyClusterSecret(w http.ResponseWriter, r *http.Request) {
	h.copyClusterObject(w, r, objectSecret)
}

// CopyClusterConfig is CopyClusterSecret for configs.
//
//	POST /api/v1/clusters/{id}/configs/{name}/copy
func (h *Handlers) CopyClusterConfig(w http.ResponseWriter, r *http.Request) {
	h.copyClusterObject(w, r, objectConfig)
}

func findExact(list []agents.SwarmObject, name string) (agents.SwarmObject, bool) {
	for _, o := range list {
		if o.Name == name {
			return o, true
		}
	}
	return agents.SwarmObject{}, false
}

// uiVersions are the Swarm objects that are versions of the UI object
// name.
func uiVersions(list []agents.SwarmObject, name string) []agents.SwarmObject {
	var out []agents.SwarmObject
	for _, o := range list {
		if agents.OwnedUIObject(o.Labels, name) && agents.IsUIObjectVersionOf(o.Name, name) {
			out = append(out, o)
		}
	}
	return out
}

// objectStackRefs names the Dockmesh stacks on the cluster whose files
// reference one of names as a secret or config of kind.
func (h *Handlers) objectStackRefs(ctx context.Context, clusterID, kind string, names map[string]bool) []string {
	if h.Stacks == nil {
		return nil
	}
	var out []string
	for _, stack := range h.dockmeshClusterStacks(ctx, clusterID) {
		snap, err := h.swarmSnapshot(ctx, stack)
		if err != nil {
			continue
		}
		b, err := h.buildSwarm(ctx, stack, snap, "", clusterID)
		if err != nil || b.plan == nil || b.plan.Result == nil {
			continue
		}
		if specsReference(b, kind, names) {
			out = append(out, stack)
		}
	}
	return out
}

func specsReference(b *swarmBuild, kind string, names map[string]bool) bool {
	for _, spec := range b.plan.Result.Services {
		cs := spec.TaskTemplate.ContainerSpec
		if cs == nil {
			continue
		}
		if kind == objectSecret {
			for _, ref := range cs.Secrets {
				if ref != nil && names[ref.SecretName] {
					return true
				}
			}
			continue
		}
		for _, ref := range cs.Configs {
			if ref != nil && names[ref.ConfigName] {
				return true
			}
		}
	}
	return false
}

// visibleNames splits stack or service names into the ones the caller may
// see (with stacks.view on the cluster) and a count of the others.
func visibleNames(acc *rbac.Access, clusterID string, names []string) (shown []string, hidden int) {
	if acc.AllowsOn(rbac.PermStacksView, rbac.Resource{ClusterID: clusterID}) {
		return names, 0
	}
	return nil, len(names)
}

func (h *Handlers) deleteClusterObject(w http.ResponseWriter, r *http.Request, kind, action string) {
	ref := chi.URLParam(r, "name")
	if !agents.ValidObjectName(ref) {
		writeError(w, http.StatusBadRequest, "invalid secret or config name")
		return
	}
	if !h.uiObjectsReady(w) {
		return
	}
	clusterID := chi.URLParam(r, "id")
	c, err := h.Clusters.Get(r.Context(), clusterID)
	if err != nil {
		writeClusterReadError(w, err)
		return
	}
	if !objectsWritable(w, c) {
		return
	}
	stored, err := h.SwarmObjects.Get(r.Context(), clusterID, kind, ref)
	haveStored := err == nil
	if err != nil && !errors.Is(err, swarmobjects.ErrNotFound) {
		slog.Error("swarm object: load", "name", ref, "err", err)
		writeError(w, http.StatusInternalServerError, "load secret or config failed")
		return
	}
	acc := middleware.AccessOf(r.Context())
	err = h.forEachObjectManager(r.Context(), clusterID, func(ctx context.Context, manager string, objs agents.SwarmObjectsResp) (bool, error) {
		if objs.Truncated {
			writeTruncated(w)
			return true, nil
		}
		list := objectsOf(objs, kind)
		name := stored.Name
		if !haveStored {
			o, found := findObject(list, ref)
			if !found {
				writeObjectNotFound(w, kind)
				return true, nil
			}
			if msg, code := notDeletable(acc, clusterID, kind, o); msg != "" {
				writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": code})
				return true, nil
			}
			name = o.Labels[agents.LabelDockmeshKey]
			if s, err := h.SwarmObjects.Get(ctx, clusterID, kind, name); err == nil {
				stored, haveStored = s, true
			}
		}
		// The checks below run under the object's lock on a fresh list, so
		// a push that finished meanwhile is seen.
		defer h.lockObject(clusterID, kind, name)()
		fresh, err := h.swarmObjectWrites().SwarmObjects(ctx, manager)
		if err != nil {
			return false, err
		}
		if fresh.Truncated {
			writeTruncated(w)
			return true, nil
		}
		list = objectsOf(fresh, kind)
		if s, err := h.SwarmObjects.Get(ctx, clusterID, kind, name); err == nil {
			stored, haveStored = s, true
		} else {
			haveStored = false
		}
		versions := uiVersions(list, name)
		if users := usersOf(versions); len(users) > 0 {
			shown, hidden := visibleNames(acc, clusterID, users)
			msg := fmt.Sprintf("%s is in use by %d service(s)", name, len(users))
			if len(shown) > 0 {
				msg = fmt.Sprintf("%s is in use by %s; remove it from those services first", name, strings.Join(shown, ", "))
			}
			writeJSON(w, http.StatusConflict, map[string]any{"error": msg, "code": "swarm_object_in_use", "services": nonNil(shown), "hidden_services": hidden})
			return true, nil
		}
		names := map[string]bool{name: true}
		for _, o := range versions {
			names[o.Name] = true
		}
		for _, v := range stored.Versions {
			names[v.SwarmName] = true
		}
		if refs := h.objectStackRefs(ctx, clusterID, kind, names); len(refs) > 0 {
			shown, hidden := visibleNames(acc, clusterID, refs)
			msg := fmt.Sprintf("%d stack(s) on this cluster reference %s; their next deploy would fail", len(refs), name)
			if len(shown) > 0 {
				msg = fmt.Sprintf("stack %s references %s; remove it from the compose file first, or its next deploy fails", strings.Join(shown, ", "), name)
			}
			writeJSON(w, http.StatusConflict, map[string]any{"error": msg, "code": "swarm_object_referenced", "stacks": nonNil(shown), "hidden_stacks": hidden})
			return true, nil
		}
		details := map[string]any{"cluster": clusterID, "manager": manager, "reason": "user"}
		var removed []string
		for _, o := range versions {
			res, err := h.swarmObjectWrites().SwarmObjectRemove(context.WithoutCancel(ctx), manager, agents.UIObjectRemoveReq{Kind: kind, ID: o.ID, Name: o.Name})
			if err == nil && (res.Result.Action == agents.SwarmActionFailed || res.Result.Action == agents.SwarmActionUnknown) {
				err = fmt.Errorf("%w: %s", agents.ErrSwarmWriteRefused, res.Result.Error)
			}
			if err != nil {
				if len(removed) == 0 && objectWriteNotSent(err) {
					return false, err
				}
				details["removed"], details["error"] = removed, err.Error()
				h.auditDetached(r, action, name, details)
				writeSwarmObjectError(w, err)
				return true, nil
			}
			removed = append(removed, o.Name)
		}
		if haveStored {
			if err := h.SwarmObjects.Delete(context.WithoutCancel(ctx), stored); err != nil {
				slog.Error("swarm object: delete", "name", name, "err", err)
				writeError(w, http.StatusInternalServerError, "removed from the Swarm, but Dockmesh could not forget it")
				return true, nil
			}
		}
		details["removed"] = nonNil(removed)
		h.auditDetached(r, action, name, details)
		h.refreshObjectNoticesFrom(context.WithoutCancel(ctx), clusterID, manager)
		w.WriteHeader(http.StatusNoContent)
		return true, nil
	})
	if err != nil {
		writeSwarmObjectError(w, err)
	}
}

// notDeletable explains why a Swarm object without a stored object of the
// cluster page can't be removed here; "" for one the cluster page created.
func notDeletable(acc *rbac.Access, clusterID, kind string, o agents.SwarmObject) (msg, code string) {
	switch o.Kind() {
	case agents.ObjectKindStack:
		stack := "its stack"
		if acc.AllowsOn(rbac.PermStacksView, rbac.Resource{ClusterID: clusterID}) {
			stack = "stack " + o.Labels[agents.LabelStackNamespace]
		}
		return fmt.Sprintf("%s is owned by %s; remove it from the compose file and deploy", o.Name, stack), "swarm_object_owned"
	case agents.ObjectKindExternal:
		return fmt.Sprintf("%s was created outside Dockmesh and is only shown here; remove it where it was created", o.Name), "swarm_object_external"
	}
	if !agents.IsUIObjectVersionOf(o.Name, o.Labels[agents.LabelDockmeshKey]) {
		return fmt.Sprintf("%s does not carry the labels of a %s created here", o.Name, kind), "swarm_object_external"
	}
	return "", ""
}

func usersOf(list []agents.SwarmObject) []string {
	var out []string
	for _, o := range list {
		for _, u := range o.UsedBy {
			if !slices.Contains(out, u.Service) {
				out = append(out, u.Service)
			}
		}
	}
	slices.Sort(out)
	return out
}

// DeleteClusterSecret removes a secret of the cluster page: every version
// in the Swarm and the stored value. Refused while a service or a stack
// on the cluster uses it; stack-owned secrets and ones created outside
// Dockmesh are never removed here.
//
//	DELETE /api/v1/clusters/{id}/secrets/{name}
func (h *Handlers) DeleteClusterSecret(w http.ResponseWriter, r *http.Request) {
	h.deleteClusterObject(w, r, objectSecret, audit.ActionClusterSecretRemove)
}

// DeleteClusterConfig is DeleteClusterSecret for configs.
//
//	DELETE /api/v1/clusters/{id}/configs/{name}
func (h *Handlers) DeleteClusterConfig(w http.ResponseWriter, r *http.Request) {
	h.deleteClusterObject(w, r, objectConfig, audit.ActionClusterConfigRemove)
}

// resolveUIObjects points the references of the build's services that
// name an object of the cluster page at the Swarm name of its active
// version. The target stays the compose key, so the file in the task
// doesn't change between versions. Other names stay plain external
// references.
func (h *Handlers) resolveUIObjects(ctx context.Context, clusterID string, b *swarmBuild) error {
	if h.SwarmObjects == nil || clusterID == "" || b.plan.Result == nil {
		return nil
	}
	secretNames, err := h.SwarmObjects.ActiveNames(ctx, clusterID, objectSecret)
	if err != nil {
		return err
	}
	configNames, err := h.SwarmObjects.ActiveNames(ctx, clusterID, objectConfig)
	if err != nil {
		return err
	}
	if len(secretNames) == 0 && len(configNames) == 0 {
		return nil
	}
	ownS := agents.StackObjectNames(b.req.Objects, agents.SwarmObjectSecret)
	ownC := agents.StackObjectNames(b.req.Objects, agents.SwarmObjectConfig)
	for _, spec := range b.plan.Result.Services {
		cs := spec.TaskTemplate.ContainerSpec
		if cs == nil {
			continue
		}
		for _, ref := range cs.Secrets {
			if ref == nil || ownS[ref.SecretName] {
				continue
			}
			if n, ok := secretNames[ref.SecretName]; ok {
				ref.SecretName = n
			}
		}
		for _, ref := range cs.Configs {
			if ref == nil || ownC[ref.ConfigName] {
				continue
			}
			if n, ok := configNames[ref.ConfigName]; ok {
				ref.ConfigName = n
			}
		}
	}
	return nil
}
