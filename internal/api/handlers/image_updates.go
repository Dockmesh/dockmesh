package handlers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/updater"
)

// ListImageUpdates returns the update watcher's results for one host
// (?host=, default the server's own) keyed by image reference.
//
//	GET /api/v1/images/updates
func (h *Handlers) ListImageUpdates(w http.ResponseWriter, r *http.Request) {
	id := hostIDFromRequest(r)
	if h.UpdateWatcher == nil || !h.hostVisible(r, id) {
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	writeJSON(w, http.StatusOK, h.UpdateWatcher.Snapshot(id))
}

type imageCheckTarget struct {
	updater.TargetStatus
	Name string `json:"name"`
}

type imageUpdateChecks struct {
	Checks  []updater.UpdateInfo `json:"checks"`
	Targets []imageCheckTarget   `json:"targets"`
	// CheckEvery is the seconds between automatic checks.
	CheckEvery int `json:"check_every"`
}

// imageCheckVisible reports whether the caller may see the results of a
// host or cluster.
func (h *Handlers) imageCheckVisible(r *http.Request) func(kind, id string) bool {
	return func(kind, id string) bool {
		if kind == updater.KindCluster {
			return h.allowedOn(r, rbac.Resource{ClusterID: id})
		}
		return h.hostVisible(r, id)
	}
}

// ListImageUpdateChecks returns every image check on the hosts and Swarm
// clusters the caller may see, with the outcome of each target's last
// check.
//
//	GET /api/v1/images/update-checks
func (h *Handlers) ListImageUpdateChecks(w http.ResponseWriter, r *http.Request) {
	out := imageUpdateChecks{Checks: []updater.UpdateInfo{}, Targets: []imageCheckTarget{}}
	if h.UpdateWatcher == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	checks, targets := h.UpdateWatcher.Results(h.imageCheckVisible(r))
	out.Checks = checks
	out.CheckEvery = int(h.UpdateWatcher.Interval().Seconds())
	names := map[string]string{}
	if h.Hosts != nil {
		if list, err := h.Hosts.List(r.Context()); err == nil {
			for _, x := range list {
				names[updater.KindHost+"/"+x.ID] = x.Name
			}
		}
	}
	if h.Clusters != nil {
		if list, err := h.Clusters.List(r.Context()); err == nil {
			for _, c := range list {
				names[updater.KindCluster+"/"+c.ID] = c.Name
			}
		}
	}
	for _, t := range targets {
		name := names[t.Kind+"/"+t.ID]
		if name == "" {
			name = t.ID
		}
		out.Targets = append(out.Targets, imageCheckTarget{TargetStatus: t, Name: name})
	}
	writeJSON(w, http.StatusOK, out)
}

type imageCheckNowReq struct {
	HostID string `json:"host_id,omitempty"`
}

// CheckImageUpdatesNow starts a check of one host, or of everything the
// caller may see, in the background: at most once a minute per host, and
// per caller for a check of everything (globally for unscoped callers);
// the scheduled checks run regardless.
//
//	POST /api/v1/images/update-checks
func (h *Handlers) CheckImageUpdatesNow(w http.ResponseWriter, r *http.Request) {
	if h.UpdateWatcher == nil {
		writeError(w, http.StatusServiceUnavailable, "image update checks are not available")
		return
	}
	var req imageCheckNowReq
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid body")
			return
		}
	}
	key, only := "", (*updater.Targets)(nil)
	switch {
	case req.HostID != "":
		if len(req.HostID) > 128 {
			writeError(w, http.StatusNotFound, "host not found")
			return
		}
		if !h.hostVisible(r, req.HostID) {
			h.denyPerm(w, r, h.missingOnHost(r, req.HostID), "out of scope: none of your assignments covers this host")
			return
		}
		if !h.knownHost(r.Context(), req.HostID) {
			writeError(w, http.StatusNotFound, "host not found")
			return
		}
		key, only = "host:"+req.HostID, &updater.Targets{Hosts: []string{req.HostID}}
	case !h.callerUnscoped(r):
		only = &updater.Targets{}
		visible := h.imageCheckVisible(r)
		if h.Hosts != nil {
			if list, err := h.Hosts.List(r.Context()); err == nil {
				for _, x := range list {
					if visible(updater.KindHost, x.ID) {
						only.Hosts = append(only.Hosts, x.ID)
					}
				}
			}
		}
		if h.Clusters != nil {
			if list, err := h.Clusters.List(r.Context()); err == nil {
				for _, c := range list {
					if visible(updater.KindCluster, c.ID) {
						only.Clusters = append(only.Clusters, c.ID)
					}
				}
			}
		}
		key = "user:" + middleware.UserID(r.Context())
	}
	wait, started := h.UpdateWatcher.CheckNow(key, only)
	if !started && wait > 0 {
		secs := int(wait.Round(time.Second).Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "a check was started less than a minute ago", "retry_after": secs})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"started": started})
}

// missingOnHost names the first route permission the caller lacks on
// host id, for the audit entry of a refusal.
func (h *Handlers) missingOnHost(r *http.Request, id string) rbac.Perm {
	acc := middleware.AccessOf(r.Context())
	res := h.hostScopeReq(id)
	for _, p := range scopePerms(r) {
		if !acc.AllowsOn(p, res) {
			return p
		}
	}
	return rbac.PermImagesView
}
