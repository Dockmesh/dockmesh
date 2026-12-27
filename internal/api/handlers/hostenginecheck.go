package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"
	"golang.org/x/sync/semaphore"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// Where a stack stands before its host switches to the compose engine.
const (
	switchStateClassic    = "classic"     // runs containers the classic engine created
	switchStateAdopted    = "adopted"     // its containers carry compose's labels already
	switchStateNotRunning = "not_running" // no containers: the next deploy creates them
)

type composeSwitchStack struct {
	Name  string `json:"name"`
	State string `json:"state"`
	compose.SwitchCheck
	EnvReading    string   `json:"env_reading"`
	EnvKeys       []string `json:"env_keys"`
	EnvUnreadable bool     `json:"env_unreadable,omitempty"`
	EnvHidden     bool     `json:"env_hidden,omitempty"`
	// ChecksHidden: the lists depend on .env values the caller may not see.
	ChecksHidden bool `json:"checks_hidden,omitempty"`
	// Error says why the stack could not be checked.
	Error string `json:"error,omitempty"`
}

type composeSwitchAnswer struct {
	HostID string               `json:"host_id"`
	Engine host.EngineInfo      `json:"engine"`
	Stacks []composeSwitchStack `json:"stacks"`
}

// CheckComposeSwitch lists, for each stack of a host the caller may see,
// what its first deploy with the compose engine would change. It changes
// nothing.
//
//	GET /api/v1/hosts/{id}/compose-engine/check
func (h *Handlers) CheckComposeSwitch(w http.ResponseWriter, r *http.Request) {
	if h.Hosts == nil || h.Stacks == nil {
		writeError(w, http.StatusServiceUnavailable, "compose engine settings unavailable")
		return
	}
	id := chi.URLParam(r, "id")
	scopeReq := h.hostScopeReq(id)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermHostsView, scopeReq, "host "+id)
		return
	}
	if !h.requireHostAccess(w, r, id) {
		return
	}
	target, err := h.Hosts.Pick(id)
	switch {
	case errors.Is(err, host.ErrUnknownHost):
		writeError(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, host.ErrAgentOffline), err == nil && target == nil:
		writeError(w, http.StatusServiceUnavailable, "the host is offline")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	cs, err := target.ListContainers(r.Context(), true)
	if err != nil {
		slog.Warn("compose switch check: list containers", "host", id, "err", err)
		writeError(w, http.StatusBadGateway, "cannot list the host's containers")
		return
	}
	out := composeSwitchAnswer{HostID: id, Engine: h.Hosts.Engine(id), Stacks: []composeSwitchStack{}}
	for _, s := range h.Stacks.List() {
		if !h.stackOnHost(r.Context(), s.Name, id) {
			continue
		}
		res := h.stackScopeReq(id, s.Name)
		if !middleware.AllowedOn(r.Context(), rbac.PermStacksView, res) {
			continue
		}
		out.Stacks = append(out.Stacks, h.checkStackSwitch(r, s.Name, res, cs))
		if r.Context().Err() != nil {
			writeError(w, http.StatusServiceUnavailable, "the check was cancelled")
			return
		}
	}
	h.audit(r, audit.ActionHostComposeEngineCheck, "host:"+id, map[string]any{"stacks": len(out.Stacks)})
	writeJSON(w, http.StatusOK, out)
}

// stackOnHost reports whether the stack deploys to host id: its deployment
// target or, before its first deploy, the host it was created for.
func (h *Handlers) stackOnHost(ctx context.Context, name, id string) bool {
	if h.Deployments == nil {
		return id == "local"
	}
	hostID, err := h.Deployments.HostOf(ctx, name)
	if err != nil {
		if !errors.Is(err, stacks.ErrClusterTarget) {
			slog.Warn("compose switch check: stack host", "stack", name, "err", err)
		}
		return false
	}
	return hostID == id
}

// switchCheckLoads bounds the compose loads of all checks running at once.
var switchCheckLoads = semaphore.NewWeighted(2)

func (h *Handlers) checkStackSwitch(r *http.Request, name string, res rbac.Resource, cs []container.Summary) composeSwitchStack {
	ctx := compose.WithEngine(r.Context(), compose.EngineCompose)
	out := composeSwitchStack{Name: name, State: switchState(cs, name), EnvKeys: []string{},
		SwitchCheck: compose.SwitchCheck{NowApplied: []compose.KeyWarning{}, Refused: []compose.KeyWarning{}, Replicas: []compose.ReplicaCount{}}}
	out.EnvReading = string(h.Stacks.EnvReading(ctx, name))
	// The lists and load errors can reveal values of .env and globals.
	readsEnv := middleware.AllowedOn(ctx, rbac.PermStacksDeploy, res) || middleware.AllowedOn(ctx, rbac.PermContainersEnv, res)
	if !readsEnv {
		out.ChecksHidden = true
		out.EnvHidden = out.EnvReading == string(envfile.Legacy)
		return out
	}
	fail := func(err error) composeSwitchStack {
		out.Error = err.Error()
		return out
	}
	if err := switchCheckLoads.Acquire(ctx, 1); err != nil {
		return fail(err)
	}
	defer switchCheckLoads.Release(1)
	if d, err := h.Stacks.Get(name); err == nil && len(d.Compose) > maxWarningsYAML {
		out.Error = "the compose file is too large to check here"
		return out
	}
	snap, err := h.hostSnapshot(ctx, name)
	if snap == nil || err != nil && !errors.Is(err, stacks.ErrModifiedOutside) {
		if err == nil {
			err = stacks.ErrNotFound
		}
		return fail(err)
	}
	if out.EnvReading == string(envfile.Legacy) {
		out.EnvKeys, out.EnvUnreadable = envfile.Diff(snap.Detail.Env)
		if out.EnvKeys == nil {
			out.EnvKeys = []string{}
		}
	}
	dir, err := h.Stacks.Dir(name)
	if err != nil {
		return fail(err)
	}
	ctx = deploy.WithSnapshotFiles(ctx, snap)
	spec, err := deploy.ResolveSnapshot(ctx, h.globalVars(), h.Stacks, dir, snap, true)
	if err != nil {
		return fail(err)
	}
	if len(snap.Detail.Compose) > maxWarningsYAML || len(spec.Compose) > maxWarningsYAML {
		out.Error = "the compose file is too large to check here"
		return out
	}
	proj, err := host.LoadComposeText(ctx, name, spec.Compose, spec.Env)
	if err != nil {
		return fail(err)
	}
	out.SwitchCheck = compose.CheckSwitch(proj, cs)
	return out
}

func switchState(cs []container.Summary, name string) string {
	switch {
	case compose.HasClassicContainers(cs, name):
		return switchStateClassic
	case slices.ContainsFunc(cs, func(c container.Summary) bool { return compose.IsReplica(c, name) }):
		return switchStateAdopted
	}
	return switchStateNotRunning
}
