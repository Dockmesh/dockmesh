package handlers

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/swarmobjects"
)

// swarmObjectOps reads a Swarm's secrets and configs through a manager.
type swarmObjectOps interface {
	SwarmObjects(ctx context.Context, hostID string) (agents.SwarmObjectsResp, error)
	SwarmConfigContent(ctx context.Context, hostID, configID string) (agents.SwarmConfigContentResp, error)
}

func (h *Handlers) swarmObjectReads() swarmObjectOps {
	if a, ok := h.swarm().(swarmObjectOps); ok {
		return a
	}
	return h.Hosts
}

const (
	objectSecret = "secret"
	objectConfig = "config"
)

// clusterObject is a Swarm secret or config as the API shows it: never
// its data. Managed is false for objects created outside Dockmesh, which
// stay read-only.
type clusterObject struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Kind      string            `json:"kind"` // stack | ui | external
	Managed   bool              `json:"managed"`
	Stack     string            `json:"stack,omitempty"`
	Key       string            `json:"key,omitempty"`
	Version   int               `json:"version,omitempty"`
	Driver    string            `json:"driver,omitempty"`
	Templated bool              `json:"templated,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
	// UsedBy lists the services that reference the object in their
	// current or previous spec. Callers without stacks.view on the
	// cluster get only HiddenUsers, the count.
	UsedBy      []agents.SwarmObjectUse `json:"used_by"`
	HiddenUsers int                     `json:"hidden_users,omitempty"`
	// Stored: Dockmesh keeps the value (created on the cluster page), so
	// it can push the object again. Missing: such an object's active
	// version is not in the Swarm; ID is empty then.
	Stored  bool `json:"stored,omitempty"`
	Missing bool `json:"missing,omitempty"`
	// Retiring: a rotation replaced this version; it goes once no service
	// uses it. Rolling is set on the active version while some services
	// still use an older one.
	Retiring bool           `json:"retiring,omitempty"`
	Rolling  *objectRolling `json:"rolling,omitempty"`
}

type clusterObjectsResponse struct {
	ReadHost  string          `json:"read_host"`
	Objects   []clusterObject `json:"objects"`
	Truncated bool            `json:"truncated,omitempty"`
	// SecretsEncrypted: secrets can be created on the cluster page, which
	// needs secrets encryption.
	SecretsEncrypted bool `json:"secrets_encrypted"`
	// ReadError: no manager answered; Objects are only the ones Dockmesh
	// stores, without their state in the Swarm.
	ReadError string `json:"read_error,omitempty"`
}

// clusterObjectVersion is another Swarm object of the same stack or UI
// object, e.g. the previous value kept for a rollback.
type clusterObjectVersion struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Version   int       `json:"version,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	InUse     bool      `json:"in_use"`
}

type clusterObjectDetail struct {
	ClusterID string                 `json:"cluster_id"`
	ReadHost  string                 `json:"read_host"`
	Object    clusterObject          `json:"object"`
	Versions  []clusterObjectVersion `json:"versions"`
	// ReferencedBy names the Dockmesh stacks on the cluster whose files
	// use an object of the cluster page, deployed or not.
	ReferencedBy     []string `json:"referenced_by,omitempty"`
	HiddenReferences int      `json:"hidden_references,omitempty"`
}

type configContentResponse struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Size     int    `json:"size"`
	Encoding string `json:"encoding"` // utf-8 | base64
	Content  string `json:"content"`
}

// showObject turns a manager's entry into the API shape for the caller.
func showObject(acc *rbac.Access, clusterID, kind string, o agents.SwarmObject) clusterObject {
	out := clusterObject{
		ID: o.ID, Name: o.Name, Kind: o.Kind(), Driver: o.Driver, Templated: o.Templated,
		CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt, UsedBy: []agents.SwarmObjectUse{},
	}
	out.Managed = out.Kind != agents.ObjectKindExternal
	if out.Managed {
		out.Key = o.Labels[agents.LabelDockmeshKey]
		out.Version, _ = strconv.Atoi(o.Labels[agents.LabelDockmeshVersion])
	}
	seeStacks := acc.AllowsOn(rbac.PermStacksView, rbac.Resource{ClusterID: clusterID})
	if seeStacks {
		out.Stack = o.Labels[agents.LabelStackNamespace]
		out.UsedBy = o.UsedBy
	} else {
		out.HiddenUsers = len(o.UsedBy)
	}
	// Only configs show labels, and only with stacks.view: a secret's
	// labels can say more than its name.
	if kind == objectConfig && seeStacks {
		out.Labels = o.Labels
	}
	return out
}

func (h *Handlers) readClusterObjects(w http.ResponseWriter, r *http.Request) (string, agents.SwarmObjectsResp, bool) {
	reader, ok := h.clusterReadHost(w, r)
	if !ok {
		return "", agents.SwarmObjectsResp{}, false
	}
	res, err := h.swarmObjectReads().SwarmObjects(r.Context(), reader)
	if err != nil {
		writeClusterObjectError(w, err)
		return "", agents.SwarmObjectsResp{}, false
	}
	return reader, res, true
}

func writeClusterObjectError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, host.ErrAgentNoSwarmObjects):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error(), "code": "agent_too_old"})
	case errors.Is(err, agents.ErrSwarmObjectNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		writeClusterReadError(w, err)
	}
}

func writeObjectNotFound(w http.ResponseWriter, kind string) {
	if kind == objectConfig {
		writeError(w, http.StatusNotFound, "config not found")
		return
	}
	writeError(w, http.StatusNotFound, "secret not found")
}

// storedObjects lists the objects of the cluster page; nil without a
// store or when it can't be read.
func (h *Handlers) storedObjects(ctx context.Context, clusterID, kind string) []swarmobjects.Object {
	if h.SwarmObjects == nil {
		return nil
	}
	list, err := h.SwarmObjects.List(ctx, clusterID, kind)
	if err != nil {
		slog.Warn("swarm objects: list stored", "cluster", clusterID, "err", err)
		return nil
	}
	return list
}

// withStored marks the Swarm objects Dockmesh stores and adds the stored
// ones the Swarm lacks. inSwarm is false when the Swarm couldn't be read,
// so nothing is called missing.
func withStored(out []clusterObject, stored []swarmobjects.Object, inSwarm bool) []clusterObject {
	added := false
	for _, s := range stored {
		v, ok := s.Active()
		if !ok {
			continue
		}
		i := slices.IndexFunc(out, func(o clusterObject) bool {
			return o.Name == v.SwarmName && o.Kind == agents.ObjectKindUI && o.Key == s.Name
		})
		if i >= 0 {
			out[i].Stored = true
			continue
		}
		out = append(out, clusterObject{
			Name: v.SwarmName, Kind: agents.ObjectKindUI, Managed: true, Key: s.Name, Version: v.Version,
			CreatedAt: v.CreatedAt, UpdatedAt: v.CreatedAt, UsedBy: []agents.SwarmObjectUse{}, Stored: true, Missing: inSwarm,
		})
		added = true
	}
	if added {
		sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	}
	return out
}

func (h *Handlers) listClusterObjects(w http.ResponseWriter, r *http.Request, kind string) {
	clusterID := chi.URLParam(r, "id")
	if h.Clusters == nil || h.Hosts == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return
	}
	stored := h.storedObjects(r.Context(), clusterID, kind)
	resp := clusterObjectsResponse{SecretsEncrypted: h.SwarmObjects != nil && h.SwarmObjects.SealsSecrets()}
	reader, err := h.Clusters.ReadHost(r.Context(), clusterID)
	var res agents.SwarmObjectsResp
	if err == nil {
		res, err = h.swarmObjectReads().SwarmObjects(r.Context(), reader)
	}
	if err != nil {
		if len(stored) == 0 || errors.Is(err, clusters.ErrNotFound) {
			writeClusterObjectError(w, err)
			return
		}
		slog.Info("swarm objects: read", "cluster", clusterID, "err", err)
		resp.ReadError = "no manager of the cluster answered; this lists only what Dockmesh stores"
		resp.Objects = withStored([]clusterObject{}, stored, false)
		writeJSON(w, http.StatusOK, resp)
		return
	}
	list := res.Secrets
	if kind == objectConfig {
		list = res.Configs
	}
	acc := middleware.AccessOf(r.Context())
	out := make([]clusterObject, 0, len(list))
	for _, o := range list {
		out = append(out, showObject(acc, clusterID, kind, o))
	}
	resp.ReadHost, resp.Objects, resp.Truncated = reader, withStored(out, stored, true), res.Truncated
	markRotations(acc, clusterID, resp.Objects, list, stored)
	if h.Notices != nil && h.SwarmObjects != nil {
		other := objectConfig
		if kind == objectConfig {
			other = objectSecret
		}
		h.refreshObjectNotices(r.Context(), clusterID, res, map[string][]swarmobjects.Object{kind: stored, other: h.storedObjects(r.Context(), clusterID, other)})
	}
	writeJSON(w, http.StatusOK, resp)
}

// findObject matches ref against the names, then the ids, of list.
func findObject(list []agents.SwarmObject, ref string) (agents.SwarmObject, bool) {
	for _, o := range list {
		if o.Name == ref {
			return o, true
		}
	}
	for _, o := range list {
		if o.ID == ref {
			return o, true
		}
	}
	return agents.SwarmObject{}, false
}

// versionsOf lists the objects that belong to the same stack or UI object
// as o, o included. An external object has only itself.
func versionsOf(list []agents.SwarmObject, o agents.SwarmObject) []clusterObjectVersion {
	same := func(x agents.SwarmObject) bool {
		if x.ID == o.ID {
			return true
		}
		if o.Kind() == agents.ObjectKindExternal || x.Kind() != o.Kind() || o.Labels[agents.LabelDockmeshKey] == "" {
			return false
		}
		return x.Labels[agents.LabelDockmeshKey] == o.Labels[agents.LabelDockmeshKey] &&
			x.Labels[agents.LabelStackNamespace] == o.Labels[agents.LabelStackNamespace]
	}
	out := []clusterObjectVersion{}
	for _, x := range list {
		if !same(x) {
			continue
		}
		v, _ := strconv.Atoi(x.Labels[agents.LabelDockmeshVersion])
		out = append(out, clusterObjectVersion{ID: x.ID, Name: x.Name, Version: v, CreatedAt: x.CreatedAt, InUse: len(x.UsedBy) > 0})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (h *Handlers) clusterObject(w http.ResponseWriter, r *http.Request, kind string) {
	ref := chi.URLParam(r, "name")
	if !agents.ValidObjectName(ref) {
		writeError(w, http.StatusBadRequest, "invalid secret or config name")
		return
	}
	reader, res, ok := h.readClusterObjects(w, r)
	if !ok {
		return
	}
	list := res.Secrets
	if kind == objectConfig {
		list = res.Configs
	}
	clusterID := chi.URLParam(r, "id")
	acc := middleware.AccessOf(r.Context())
	o, found := findObject(list, ref)
	var stored *swarmobjects.Object
	if h.SwarmObjects != nil {
		key := ref
		if found {
			key = o.Labels[agents.LabelDockmeshKey]
		}
		if s, err := h.SwarmObjects.Get(r.Context(), clusterID, kind, key); err == nil && (!found || o.Kind() == agents.ObjectKindUI) {
			stored = &s
		}
	}
	var out clusterObjectDetail
	switch {
	case found:
		out = clusterObjectDetail{Object: showObject(acc, clusterID, kind, o), Versions: versionsOf(list, o)}
		if stored != nil {
			out.Object.Stored = true
		}
	case stored != nil:
		v, ok := stored.Active()
		if active, inSwarm := findExact(list, v.SwarmName); ok && inSwarm && agents.OwnedUIObject(active.Labels, stored.Name) {
			out = clusterObjectDetail{Object: showObject(acc, clusterID, kind, active), Versions: versionsOf(list, active)}
			out.Object.Stored = true
			break
		}
		out.Object = withStored([]clusterObject{}, []swarmobjects.Object{*stored}, true)[0]
		out.Versions = []clusterObjectVersion{}
		if xs := uiVersions(list, stored.Name); len(xs) > 0 {
			out.Versions = versionsOf(list, xs[0])
		}
	default:
		writeObjectNotFound(w, kind)
		return
	}
	out.ClusterID, out.ReadHost = clusterID, reader
	if stored != nil {
		row := []clusterObject{out.Object}
		markRotations(acc, clusterID, row, list, []swarmobjects.Object{*stored})
		out.Object = row[0]
	}
	if out.Object.Kind == agents.ObjectKindUI && out.Object.Key != "" {
		names := map[string]bool{out.Object.Key: true, out.Object.Name: true}
		for _, v := range out.Versions {
			names[v.Name] = true
		}
		refs := h.objectStackRefs(r.Context(), clusterID, kind, names)
		out.ReferencedBy, out.HiddenReferences = visibleNames(acc, clusterID, refs)
	}
	writeJSON(w, http.StatusOK, out)
}

// ClusterSecrets lists the Swarm's secrets: names, who created them and
// which services use them. A secret's value is never read.
//
//	GET /api/v1/clusters/{id}/secrets
func (h *Handlers) ClusterSecrets(w http.ResponseWriter, r *http.Request) {
	h.listClusterObjects(w, r, objectSecret)
}

// ClusterSecret shows one secret, its other versions and its consumers.
//
//	GET /api/v1/clusters/{id}/secrets/{name}
func (h *Handlers) ClusterSecret(w http.ResponseWriter, r *http.Request) {
	h.clusterObject(w, r, objectSecret)
}

// ClusterConfigs lists the Swarm's configs without their content.
//
//	GET /api/v1/clusters/{id}/configs
func (h *Handlers) ClusterConfigs(w http.ResponseWriter, r *http.Request) {
	h.listClusterObjects(w, r, objectConfig)
}

// ClusterConfig shows one config, its other versions and its consumers.
//
//	GET /api/v1/clusters/{id}/configs/{name}
func (h *Handlers) ClusterConfig(w http.ResponseWriter, r *http.Request) {
	h.clusterObject(w, r, objectConfig)
}

// ClusterConfigContent returns a config's data, as text when it is valid
// UTF-8. Every read is audited.
//
//	GET /api/v1/clusters/{id}/configs/{name}/content
func (h *Handlers) ClusterConfigContent(w http.ResponseWriter, r *http.Request) {
	ref := chi.URLParam(r, "name")
	if !agents.ValidObjectName(ref) {
		writeError(w, http.StatusBadRequest, "invalid secret or config name")
		return
	}
	reader, res, ok := h.readClusterObjects(w, r)
	if !ok {
		return
	}
	o, found := findObject(res.Configs, ref)
	if !found {
		writeObjectNotFound(w, objectConfig)
		return
	}
	c, err := h.swarmObjectReads().SwarmConfigContent(r.Context(), reader, o.ID)
	if err != nil {
		writeClusterObjectError(w, err)
		return
	}
	clusterID := chi.URLParam(r, "id")
	h.audit(r, audit.ActionClusterConfigRead, c.Name, map[string]any{"cluster": clusterID, "id": c.ID, "manager": reader})
	out := configContentResponse{ID: c.ID, Name: c.Name, Size: len(c.Data), Encoding: "utf-8", Content: string(c.Data)}
	if !utf8.Valid(c.Data) {
		out.Encoding, out.Content = "base64", base64.StdEncoding.EncodeToString(c.Data)
	}
	writeJSON(w, http.StatusOK, out)
}
