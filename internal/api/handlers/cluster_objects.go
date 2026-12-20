package handlers

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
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
}

type clusterObjectsResponse struct {
	ReadHost  string          `json:"read_host"`
	Objects   []clusterObject `json:"objects"`
	Truncated bool            `json:"truncated,omitempty"`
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
	// Config labels are metadata like the content; a secret's labels can
	// say more than its name, and secrets.view shows names only.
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

func (h *Handlers) listClusterObjects(w http.ResponseWriter, r *http.Request, kind string) {
	reader, res, ok := h.readClusterObjects(w, r)
	if !ok {
		return
	}
	list := res.Secrets
	if kind == objectConfig {
		list = res.Configs
	}
	acc := middleware.AccessOf(r.Context())
	clusterID := chi.URLParam(r, "id")
	out := make([]clusterObject, 0, len(list))
	for _, o := range list {
		out = append(out, showObject(acc, clusterID, kind, o))
	}
	writeJSON(w, http.StatusOK, clusterObjectsResponse{ReadHost: reader, Objects: out, Truncated: res.Truncated})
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
	o, found := findObject(list, ref)
	if !found {
		writeObjectNotFound(w, kind)
		return
	}
	clusterID := chi.URLParam(r, "id")
	writeJSON(w, http.StatusOK, clusterObjectDetail{
		ClusterID: clusterID, ReadHost: reader,
		Object:   showObject(middleware.AccessOf(r.Context()), clusterID, kind, o),
		Versions: versionsOf(list, o),
	})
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
		writeError(w, http.StatusNotFound, "config not found")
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
