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
	"regexp"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/gitsource"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
)

type keepLivePreview struct {
	Stack     string `json:"stack"`
	ClusterID string `json:"cluster_id"`
	// Services are the services whose running spec the file takes over.
	Services []string `json:"services"`
	// Compose is the stack's compose file with them written in;
	// CurrentCompose the file as it is.
	Compose        string `json:"compose"`
	CurrentCompose string `json:"current_compose"`
	// EnvKeys are the variables added to the environment file; the values
	// come from the cluster and are never returned.
	EnvKeys []string `json:"env_keys"`
	// NotCarried is what the file can't take over; keeping is refused
	// while it is not empty.
	NotCarried []swarmconvert.Finding `json:"not_carried"`
	PlanHash   string                 `json:"plan_hash"`
}

type keepLiveBuild struct {
	view     keepLivePreview
	snap     *stacks.Snapshot
	env      string
	selected []swarmChangedService
	// want is the stack's file converted, by service name.
	want map[string]swarm.ServiceSpec
}

type keepLiveRequest struct {
	Services []string `json:"services"`
	PlanHash string   `json:"plan_hash"`
}

type keepLiveError struct {
	status int
	code   string
	msg    string
}

func (e *keepLiveError) Error() string { return e.msg }

func keepLiveConflict(code, msg string) error {
	return &keepLiveError{status: http.StatusConflict, code: code, msg: msg}
}

// keepLiveAllowed checks what preview and keep share and returns the
// stack's cluster: the stack runs on a cluster, and the caller may deploy
// and change it there and read its environment, which gets the values
// from the cluster.
func (h *Handlers) keepLiveAllowed(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	if h.Clusters == nil || h.Deployments == nil || h.Stacks == nil || h.Hosts == nil && h.SwarmOps == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return "", false
	}
	d, err := h.Deployments.Get(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "load stack deployment failed")
		return "", false
	}
	if d == nil || d.TargetKind != stacks.TargetCluster {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "stack " + name + " is not deployed to a Swarm cluster", "code": "stack_not_on_cluster"})
		return "", false
	}
	res := h.stackTargetReq(stacks.Target{Kind: stacks.TargetCluster, ID: d.TargetID}, name)
	for _, p := range []rbac.Perm{rbac.PermStacksDeploy, rbac.PermStacksUpdate} {
		if !middleware.AllowedOn(r.Context(), p, res) {
			h.writeScopeDenied(w, r, p, res, "stack "+name)
			return "", false
		}
	}
	if !h.canReadStackEnv(r, name) {
		h.writeScopeDenied(w, r, rbac.PermContainersEnv, h.stackRes(r, name), "env of stack "+name)
		return "", false
	}
	return d.TargetID, true
}

// envNames are the variables an environment file sets, disabled ones
// included, so keep-live doesn't set a disabled one again.
func envNames(env string) map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(env, "\n") {
		line, _ = envfile.Enabled(line)
		line = strings.TrimPrefix(strings.TrimSpace(line), "export ")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, _, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(k)] = true
		}
	}
	return out
}

// buildKeepLive writes the running specs of the stack's services changed
// outside Dockmesh into its files (only the named ones when services is
// not empty) and checks that the files convert back to exactly those
// specs and leave every other service as it is. Nothing is written.
func (h *Handlers) buildKeepLive(ctx context.Context, clusterID, name string, services []string) (*keepLiveBuild, error) {
	snap, err := h.swarmSnapshot(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(snap.Changed) > 0 {
		return nil, keepLiveConflict("modified_outside", "the stack files changed outside Dockmesh ("+strings.Join(snap.Changed, ", ")+"); review them first")
	}
	if snap.ActiveOverride != "" {
		return nil, keepLiveConflict("swarm_keep_live_override", "the stack deploys with environment "+snap.ActiveOverride+"; write the running settings into the files by hand")
	}
	if h.GitSource != nil {
		if _, err := h.GitSource.Get(ctx, name); err == nil {
			return nil, keepLiveConflict("swarm_keep_live_git", "the stack's files come from git; change them in the repository")
		} else if !errors.Is(err, gitsource.ErrNotFound) {
			return nil, err
		}
	}
	want, own := h.fileSpecs(ctx, name, clusterID, snap)
	if want == nil {
		return nil, keepLiveConflict("swarm_refused", "the stack can't be deployed to the Swarm right now; its deploy preview says why")
	}
	ch, err := h.readSwarmChanges(ctx, clusterID, name, want)
	if err != nil {
		return nil, err
	}
	var selected []swarmChangedService
	for _, s := range ch.Services {
		if !s.Unmarked && (len(services) == 0 || slices.Contains(services, s.Service)) {
			selected = append(selected, s)
		}
	}
	for _, n := range services {
		if !slices.ContainsFunc(selected, func(s swarmChangedService) bool { return s.Service == n }) {
			return nil, keepLiveConflict("swarm_not_changed_outside", "service "+n+" was not changed outside Dockmesh")
		}
	}
	if len(selected) == 0 {
		return nil, keepLiveConflict("swarm_not_changed_outside", "no service of the stack was changed outside Dockmesh")
	}
	live := make([]swarm.Service, 0, len(selected))
	keepReplicas := map[string]bool{}
	for _, s := range selected {
		if cs := s.live.Spec.TaskTemplate.ContainerSpec; cs != nil {
			if o := own.olderObject(cs); o != "" {
				return nil, keepLiveConflict("swarm_keep_live_refused", "service "+s.Service+" still runs another value of "+o+" than the stack's files have; put the old value back, keep the running settings, then deploy the new value")
			}
		}
		live = append(live, s.live)
		if w, ok := want[s.Name]; s.ReplicasChanged || ok && w.Mode.Replicated != nil && w.Mode.Replicated.Replicas != nil {
			keepReplicas[s.Service] = true
		}
	}
	kept, err := swarmconvert.KeepLive(name, snap.Detail.Compose, live, ch.networks, envNames(snap.Detail.Env), keepReplicas, own.keys)
	if err != nil {
		return nil, keepLiveConflict("swarm_keep_live_refused", err.Error())
	}
	env := snap.Detail.Env
	if kept.Env != "" && env != "" && !strings.HasSuffix(env, "\n") {
		env += "\n"
	}
	env += kept.Env
	out := &keepLiveBuild{snap: snap, env: env, selected: selected, want: want}
	out.view = keepLivePreview{
		Stack: name, ClusterID: clusterID, Services: []string{}, Compose: kept.Compose, CurrentCompose: snap.Detail.Compose,
		EnvKeys: nonNil(kept.EnvKeys), NotCarried: nonNil(kept.Findings),
	}
	next := &stacks.Snapshot{Name: name, Detail: &stacks.Detail{Name: name, Compose: kept.Compose, Env: env}, EnvFiles: snap.EnvFiles}
	b, err := h.buildSwarm(ctx, name, next, "", clusterID)
	if err != nil {
		return nil, keepLiveConflict("swarm_keep_live_refused", err.Error())
	}
	out.view.NotCarried = append(out.view.NotCarried, b.plan.Refusals...)
	got := map[string]swarm.ServiceSpec{}
	if b.plan.Result != nil {
		for _, s := range b.plan.Result.Services {
			got[s.Name] = s
		}
	}
	type marked struct {
		Name     string  `json:"name"`
		ID       string  `json:"id"`
		Version  uint64  `json:"version"`
		Hash     string  `json:"hash"`
		Replicas *uint64 `json:"replicas"`
	}
	var marks []marked
	for _, s := range selected {
		out.view.Services = append(out.view.Services, s.Service)
		marks = append(marks, marked{s.Name, s.ID, s.live.Version.Index, s.liveHash, s.liveReplicas()})
		g, ok := got[s.Name]
		if !ok {
			out.view.NotCarried = append(out.view.NotCarried, swarmconvert.Finding{Service: s.Service, Key: "service", Message: "The service is missing from the written file."})
			continue
		}
		if swarmconvert.SpecHash(g, nil) != s.liveHash {
			for _, p := range swarmconvert.Diff(s.live.Spec, g, ch.netNames) {
				if p == "Mode.Replicated.Replicas" {
					continue
				}
				out.view.NotCarried = append(out.view.NotCarried, swarmconvert.Finding{Service: s.Service, Key: p, Message: "The running setting can't be written to the file exactly."})
			}
		}
	}
	for n, w := range want {
		if slices.ContainsFunc(selected, func(s swarmChangedService) bool { return s.Name == n }) {
			continue
		}
		if g, ok := got[n]; !ok || swarmconvert.SpecHash(g, nil) != swarmconvert.SpecHash(w, nil) {
			out.view.NotCarried = append(out.view.NotCarried, swarmconvert.Finding{
				Service: strings.TrimPrefix(n, name+"_"), Key: "service",
				Message: "Writing the kept services would change this service too; edit the file by hand.",
			})
		}
	}
	raw, err := json.Marshal(struct {
		Compose  string   `json:"compose"`
		EnvKeys  []string `json:"env_keys"`
		Services []marked `json:"services"`
		Current  string   `json:"current"`
	}{kept.Compose, kept.EnvKeys, marks, snap.Detail.ComposeVersion + "/" + snap.Detail.EnvVersion})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	out.view.PlanHash = hex.EncodeToString(sum[:])
	return out, nil
}

// ownObjects are the secrets and configs a stack's files define: their
// compose keys by <kind>/<name in the Swarm> and by <kind>/<name before the
// hash>.
type ownObjects struct {
	keys, bases map[string]string
}

var stackObjectHash = regexp.MustCompile(`_[0-9a-f]{8}$`)

// olderKey is the compose key of the secret or config that name is another
// version of than the files give; "" when it is none.
func (o ownObjects) olderKey(kind, name string) string {
	if o.keys[kind+"/"+name] != "" || !stackObjectHash.MatchString(name) {
		return ""
	}
	return o.bases[kind+"/"+stackObjectHash.ReplaceAllString(name, "")]
}

// olderObject names the secret or config of the stack that cs runs with
// another value than the files have.
func (o ownObjects) olderObject(cs *swarm.ContainerSpec) string {
	for _, ref := range cs.Secrets {
		if k := o.olderKey(agents.SwarmObjectSecret, ref.SecretName); k != "" {
			return "secret " + k
		}
	}
	for _, ref := range cs.Configs {
		if k := o.olderKey(agents.SwarmObjectConfig, ref.ConfigName); k != "" {
			return "config " + k
		}
	}
	return ""
}

// refuseUnseenKeepLive is refuseUnseenRefs for the running services of b,
// leaving out the secrets and configs the stack's files name themselves.
func (h *Handlers) refuseUnseenKeepLive(w http.ResponseWriter, r *http.Request, clusterID string, b *keepLiveBuild) bool {
	secrets, configs := map[string]bool{}, map[string]bool{}
	for _, spec := range b.want {
		for _, ref := range spec.TaskTemplate.ContainerSpec.Secrets {
			secrets[ref.SecretName] = true
		}
		for _, ref := range spec.TaskTemplate.ContainerSpec.Configs {
			configs[ref.ConfigName] = true
		}
	}
	var svcs []swarm.Service
	for _, s := range b.selected {
		cs := s.live.Spec.TaskTemplate.ContainerSpec
		if cs == nil {
			continue
		}
		foreign := &swarm.ContainerSpec{}
		for _, ref := range cs.Secrets {
			if !secrets[ref.SecretName] {
				foreign.Secrets = append(foreign.Secrets, ref)
			}
		}
		for _, ref := range cs.Configs {
			if !configs[ref.ConfigName] {
				foreign.Configs = append(foreign.Configs, ref)
			}
		}
		svcs = append(svcs, swarm.Service{Spec: swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: foreign}}})
	}
	return h.refuseUnseenRefs(w, r, clusterID, svcs)
}

func (h *Handlers) writeKeepLiveError(w http.ResponseWriter, err error) {
	var ke *keepLiveError
	switch {
	case errors.As(err, &ke):
		writeJSON(w, ke.status, map[string]string{"error": ke.msg, "code": ke.code})
	case errors.Is(err, stacks.ErrNotFound):
		writeStackError(w, err)
	default:
		writeAdoptBuildError(w, err)
	}
}

// SwarmKeepLivePreview shows how keeping the running specs of the stack's
// services changed outside Dockmesh would change its files: the compose
// file with them written in and the variables its environment file gets.
// Nothing is written.
//
//	GET /api/v1/stacks/{name}/swarm-keep-live[?service=<s>…]
func (h *Handlers) SwarmKeepLivePreview(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	clusterID, ok := h.keepLiveAllowed(w, r, name)
	if !ok {
		return
	}
	b, err := h.buildKeepLive(r.Context(), clusterID, name, r.URL.Query()["service"])
	if err != nil {
		h.writeKeepLiveError(w, err)
		return
	}
	if h.refuseUnseenKeepLive(w, r, clusterID, b) {
		return
	}
	writeJSON(w, http.StatusOK, b.view)
}

// SwarmKeepLive makes the running specs of the stack's services changed
// outside Dockmesh its own: their settings are written into the stack's
// files, so the next deploy keeps them, and Dockmesh no longer reports
// them as changed. Nothing on the cluster is touched.
//
//	POST /api/v1/stacks/{name}/swarm-keep-live
func (h *Handlers) SwarmKeepLive(w http.ResponseWriter, r *http.Request) {
	var body keepLiveRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil || body.PlanHash == "" {
		writeError(w, http.StatusBadRequest, "plan_hash from the preview is required")
		return
	}
	name := chi.URLParam(r, "name")
	clusterID, ok := h.keepLiveAllowed(w, r, name)
	if !ok {
		return
	}
	targetRelease, err := h.StackLocks.TryLock(stacklock.TargetKey(name), stacklock.OpSave)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer targetRelease()
	release, err := h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, name), stacklock.OpSave)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer release()
	b, err := h.buildKeepLive(r.Context(), clusterID, name, body.Services)
	if err != nil {
		h.writeKeepLiveError(w, err)
		return
	}
	if h.refuseUnseenKeepLive(w, r, clusterID, b) {
		return
	}
	if b.view.PlanHash != body.PlanHash {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "the stack's files or its services on the cluster changed since the preview; preview it again", "code": "swarm_plan_changed",
		})
		return
	}
	if len(b.view.NotCarried) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "the stack's files can't carry every running setting", "code": "swarm_keep_live_refused", "not_carried": b.view.NotCarried,
		})
		return
	}
	wctx := context.WithoutCancel(r.Context())
	defer h.forgetSwarmChanges(name)
	if _, _, err := h.Stacks.Save(name, stacks.SaveInput{
		Compose: b.view.Compose, Env: b.env,
		ComposeVersion: b.snap.Detail.ComposeVersion, EnvVersion: b.snap.Detail.EnvVersion,
	}); err != nil {
		if errors.Is(err, stacks.ErrModifiedOnDisk) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "stack_modified_on_disk"})
			return
		}
		writeStackError(w, err)
		return
	}
	for _, s := range b.selected {
		if err := h.Deployments.KeepSwarmLive(wctx, name, clusterID, s.Name, s.liveHash, s.liveReplicas()); err != nil {
			slog.Error("keep swarm service", "stack", name, "service", s.Name, "err", err)
			h.auditDetached(r, audit.ActionStackKeepLive, name, map[string]any{"cluster": clusterID, "services": b.view.Services, "outcome": "failed", "error": err.Error()})
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("the files were written but recording service %s failed; keep it again", s.Service))
			return
		}
	}
	h.auditDetached(r, audit.ActionStackKeepLive, name, map[string]any{
		"cluster": clusterID, "services": b.view.Services, "env_keys": b.view.EnvKeys, "outcome": "applied",
	})
	writeJSON(w, http.StatusOK, map[string]any{"stack": name, "cluster_id": clusterID, "services": b.view.Services})
}
