package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/dockmesh/dockmesh/internal/api/middleware"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/swarmtask"
	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"
)

// containerRow is the all-mode row for ListContainers. The embedded
// container.Summary marshals its fields flat alongside host_id / host_name
// so the frontend reads everything off one JSON object instead of having
// to follow a .row indirection.
type containerRow struct {
	container.Summary
	HostID               string `json:"host_id"`
	HostName             string `json:"host_name"`
	HealthStatus         string `json:"health_status,omitempty"`          // healthy / unhealthy / starting / "" (none)
	RestartCount         int    `json:"restart_count,omitempty"`          // populated via per-row inspect
	ImageUpdateAvailable bool   `json:"image_update_available,omitempty"` // from the update watcher cache
	SwarmService         string `json:"swarm_service,omitempty"`          // set on Swarm task containers, which are never updated here
}

// parseHealthFromStatus extracts the healthcheck verdict from Docker's
// Status string. Docker formats it as e.g. "Up 5 minutes (healthy)",
// "Up 5 minutes (unhealthy)", "Up 5 minutes (health: starting)" — or
// leaves the parens out entirely when the container has no healthcheck.
// Returning a structured enum lets the UI stop string-parsing.
func parseHealthFromStatus(status string) string {
	open := strings.IndexByte(status, '(')
	close := strings.IndexByte(status, ')')
	if open < 0 || close < 0 || close <= open {
		return ""
	}
	inner := strings.ToLower(strings.TrimSpace(status[open+1 : close]))
	switch {
	case strings.HasPrefix(inner, "health: starting"), inner == "starting":
		return "starting"
	case inner == "healthy":
		return "healthy"
	case inner == "unhealthy":
		return "unhealthy"
	default:
		return ""
	}
}

// enrichRestartCounts populates RestartCount for each row by inspecting
// containers in parallel against one host. Bound to maxInflight workers
// so we don't flood the docker daemon when a host has many containers.
// Inspect failures are swallowed (count stays 0); the list response is
// best-effort and never blocks on enrichment errors.
func enrichRestartCounts(ctx context.Context, target host.Host, rows []containerRow) {
	const maxInflight = 8
	sem := make(chan struct{}, maxInflight)
	var wg sync.WaitGroup
	for i := range rows {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			info, err := target.InspectContainer(ctx, rows[i].ID)
			if err != nil {
				return
			}
			rows[i].RestartCount = info.RestartCount
		}(i)
	}
	wg.Wait()
}

// applyImageUpdateFlags sets SwarmService per row and ImageUpdateAvailable
// from the background watcher cache, never for a Swarm task container.
func (h *Handlers) applyImageUpdateFlags(rows []containerRow) {
	for i := range rows {
		rows[i].SwarmService = swarmtask.Service(rows[i].Labels)
		if h.UpdateWatcher == nil || rows[i].SwarmService != "" {
			continue
		}
		if info, ok := h.UpdateWatcher.Get(rows[i].HostID, rows[i].Image); ok && info.UpdateAvailable {
			rows[i].ImageUpdateAvailable = true
		}
	}
}

func (h *Handlers) ListContainers(w http.ResponseWriter, r *http.Request) {
	all := r.URL.Query().Get("all") == "true"
	hostID := r.URL.Query().Get("host")

	// All-mode: fan out across every online host, collect rows with per-
	// row host metadata, report unreachable hosts in a structured way so
	// the frontend can show "Showing data from N of M hosts".
	if host.IsAll(hostID) {
		if h.Hosts == nil {
			// No registry wired — legacy single-host boot. Degrade to local.
			hostID = "local"
		} else {
			targets := h.Hosts.PickAll(r.Context())
			targets = h.filterHostsByScope(r, targets)
			res := host.FanOut(r.Context(), targets, func(ctx context.Context, hh host.Host) ([]containerRow, error) {
				list, err := hh.ListContainers(ctx, all)
				if err != nil {
					return nil, err
				}
				rows := make([]containerRow, len(list))
				for i, c := range list {
					rows[i] = containerRow{
						Summary:      c,
						HostID:       hh.ID(),
						HostName:     hh.Name(),
						HealthStatus: parseHealthFromStatus(c.Status),
					}
				}
				enrichRestartCounts(ctx, hh, rows)
				return rows, nil
			})
			// Flatten + filter, then re-pack into the FanOutResult shape.
			res.Items = h.filterContainerRowsByRoleScope(r, res.Items)
			h.applyImageUpdateFlags(res.Items)
			writeJSON(w, http.StatusOK, res)
			return
		}
	}

	// Single-host path — unchanged shape, unchanged single-host callers.
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if !h.requireHostAccess(w, r, target.ID()) {
		return
	}
	list, err := target.ListContainers(r.Context(), all)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	list = h.filterContainersByRoleScope(r, target.ID(), list)
	rows := make([]containerRow, len(list))
	for i, c := range list {
		rows[i] = containerRow{
			Summary:      c,
			HostID:       target.ID(),
			HostName:     target.Name(),
			HealthStatus: parseHealthFromStatus(c.Status),
		}
	}
	enrichRestartCounts(r.Context(), target, rows)
	h.applyImageUpdateFlags(rows)
	writeJSON(w, http.StatusOK, rows)
}

func (h *Handlers) InspectContainer(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	id := chi.URLParam(r, "id")
	if !h.requireContainerScope(w, r, rbac.PermContainersView, target.ID(), id) {
		return
	}
	info, err := target.InspectContainer(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	// Environment values often carry secrets; they need the env extra.
	if info.Config != nil && !middleware.AllowedOn(r.Context(), rbac.PermContainersEnv, h.containerScopeReq(r.Context(), target.ID(), id)) {
		cfg := *info.Config
		cfg.Env = nil
		info.Config = &cfg
	}
	writeJSON(w, http.StatusOK, info)
}

func (h *Handlers) StartContainer(w http.ResponseWriter, r *http.Request) {
	h.containerAction(w, r, "start", audit.ActionContainerStart)
}

func (h *Handlers) StopContainer(w http.ResponseWriter, r *http.Request) {
	h.containerAction(w, r, "stop", audit.ActionContainerStop)
}

func (h *Handlers) RestartContainer(w http.ResponseWriter, r *http.Request) {
	h.containerAction(w, r, "restart", audit.ActionContainerKill)
}

// PauseContainer freezes a running container's processes via the freezer
// cgroup. Data is preserved in memory — useful for incident response.
//
//	POST /api/v1/containers/:id/pause
func (h *Handlers) PauseContainer(w http.ResponseWriter, r *http.Request) {
	h.containerAction(w, r, "pause", "container.pause")
}

// UnpauseContainer resumes a paused container.
//
//	POST /api/v1/containers/:id/unpause
func (h *Handlers) UnpauseContainer(w http.ResponseWriter, r *http.Request) {
	h.containerAction(w, r, "unpause", "container.unpause")
}

// KillContainer sends a signal to the container's main process. Body
// may specify {"signal": "SIGKILL"}; empty/missing body defaults to
// SIGKILL (Docker's default). Separate from the generic action helper
// because it takes a body + derives the signal label for audit.
//
//	POST /api/v1/containers/:id/kill
func (h *Handlers) KillContainer(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	id := chi.URLParam(r, "id")
	release, ok := h.requireContainerWrite(w, r, rbac.PermContainersUpdate, target.ID(), id)
	if !ok {
		return
	}
	defer release()
	var body struct {
		Signal string `json:"signal"`
	}
	if r.ContentLength > 0 {
		_ = decodeJSON(r, &body)
	}
	if err := target.KillContainer(r.Context(), id, body.Signal); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	signalStr := body.Signal
	if signalStr == "" {
		signalStr = "SIGKILL"
	}
	h.audit(r, "container.kill", id, map[string]string{
		"host":   target.ID(),
		"signal": signalStr,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handlers) RemoveContainer(w http.ResponseWriter, r *http.Request) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	id := chi.URLParam(r, "id")
	release, ok := h.requireContainerWrite(w, r, rbac.PermContainersDelete, target.ID(), id)
	if !ok {
		return
	}
	defer release()
	force := r.URL.Query().Get("force") == "true"
	if err := target.RemoveContainer(r.Context(), id, force); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, audit.ActionContainerRm, id, map[string]string{"host": target.ID()})
	w.WriteHeader(http.StatusNoContent)
}

// containerAction dispatches a start/stop/restart op against whichever host
// (local or agent) the request is targeted at via ?host=.
func (h *Handlers) containerAction(w http.ResponseWriter, r *http.Request, op string, action string) {
	target, err := h.pickHost(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	id := chi.URLParam(r, "id")
	release, ok := h.requireContainerWrite(w, r, rbac.PermContainersUpdate, target.ID(), id)
	if !ok {
		return
	}
	defer release()
	switch op {
	case "start":
		err = target.StartContainer(r.Context(), id)
	case "stop":
		err = target.StopContainer(r.Context(), id)
	case "restart":
		err = target.RestartContainer(r.Context(), id)
	case "pause":
		err = target.PauseContainer(r.Context(), id)
	case "unpause":
		err = target.UnpauseContainer(r.Context(), id)
	default:
		err = errors.New("unknown op: " + op)
	}
	if svc, ok := swarmtask.AsManaged(err); ok {
		writeSwarmManaged(w, svc)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.audit(r, action, id, map[string]string{"host": target.ID()})
	w.WriteHeader(http.StatusNoContent)
}
