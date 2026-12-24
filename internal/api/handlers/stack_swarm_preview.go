package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
)

type swarmPreviewResponse struct {
	Stack       string `json:"stack"`
	ClusterID   string `json:"cluster_id"`
	Environment string `json:"environment,omitempty"`
	Deployable  bool   `json:"deployable"`
	// PlanHash names what a deploy would write and prune; the deploy
	// needs it as the confirmation. Empty when the stack is not
	// deployable.
	PlanHash string `json:"plan_hash,omitempty"`
	// Prune is removed by a deploy only when it asks for it.
	Prune            *swarmPrune             `json:"prune,omitempty"`
	PruneUnknown     string                  `json:"prune_unknown,omitempty"`
	Refusals         []swarmconvert.Finding  `json:"refusals"`
	Warnings         []swarmconvert.Finding  `json:"warnings"`
	Services         []swarm.ServiceSpec     `json:"services"`
	Networks         []network.CreateRequest `json:"networks"`
	ExternalNetworks []string                `json:"external_networks"`
	// Objects are the secrets and configs the stack owns, as the deploy
	// writes them; never a value.
	Objects         []swarmObjectPlan `json:"objects"`
	ModifiedOutside []string          `json:"modified_outside"`
	// ModifiedLinks are the files of ModifiedOutside that are links.
	ModifiedLinks []stacks.Link `json:"modified_links"`
	// ConfirmToken is what a deploy sends as confirm_external to confirm
	// exactly the ModifiedOutside files with the content shown here.
	ConfirmToken string `json:"confirm_token,omitempty"`
	// ChangedOutside are the stack's services on the cluster changed
	// outside Dockmesh; a deploy overwrites them only when confirmed.
	ChangedOutside        []swarmChangedService `json:"changed_outside"`
	ChangedOutsideUnknown string                `json:"changed_outside_unknown,omitempty"`
	ChangedOutsideFile    bool                  `json:"changed_outside_file,omitempty"`
}

// SwarmPreview converts a stack's files into the Swarm specs a deploy to
// cluster would send and lists what it refuses and warns about. Nothing
// is written. It builds from the same snapshot bytes and global env the
// deploy uses. Env values are masked, but interpolated ones can show
// elsewhere in the specs, so the caller needs deploy rights on the stack on
// that cluster and the right to read its env where it is now.
//
//	GET /api/v1/stacks/{name}/swarm-preview?cluster=<id>[&environment=<env>]
func (h *Handlers) SwarmPreview(w http.ResponseWriter, r *http.Request) {
	if h.Clusters == nil {
		writeError(w, http.StatusServiceUnavailable, "clusters are not available")
		return
	}
	name := chi.URLParam(r, "name")
	id := r.URL.Query().Get("cluster")
	if id == "" {
		writeError(w, http.StatusBadRequest, "cluster is required")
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
		slog.Error("swarm preview: load cluster", "cluster", id, "err", err)
		writeError(w, http.StatusInternalServerError, "load cluster failed")
		return
	}
	if !h.Stacks.Has(name) {
		writeStackError(w, stacks.ErrNotFound)
		return
	}
	snap, err := h.swarmSnapshot(r.Context(), name)
	if err != nil {
		writeStackError(w, err)
		return
	}
	b, err := h.buildSwarm(r.Context(), name, snap, r.URL.Query().Get("environment"), id)
	if err != nil {
		writeSwarmBuildError(w, err)
		return
	}
	plan := b.plan
	out := swarmPreviewResponse{
		Stack:            name,
		ClusterID:        id,
		Environment:      b.env,
		Deployable:       len(plan.Refusals) == 0,
		Refusals:         nonNil(plan.Refusals),
		Warnings:         nonNil(plan.Warnings),
		Services:         []swarm.ServiceSpec{},
		Networks:         []network.CreateRequest{},
		ExternalNetworks: []string{},
		Objects:          []swarmObjectPlan{},
		ModifiedOutside:  nonNil(snap.Changed),
		ModifiedLinks:    nonNil(snap.ChangedLinks()),
		ConfirmToken:     snap.ChangeToken(),
		ChangedOutside:   []swarmChangedService{},
	}
	if f := unseenFindings(unseenObjects(r, id, b.req)); out.Deployable && len(f) > 0 {
		out.Deployable = false
		out.Refusals = append(out.Refusals, f...)
	}
	if out.Deployable && (len(b.req.ContainerOptions()) > 0 || len(b.req.Objects) > 0) && (h.Hosts != nil || h.SwarmOps != nil) {
		if managers, err := h.Clusters.WriteHosts(r.Context(), id); err == nil {
			if ok, tooOld := h.managersFor(b.req, managers); len(ok) == 0 {
				out.Deployable = false
				out.Refusals = append(out.Refusals, swarmconvert.Finding{Key: "manager agent", Message: h.tooOldMessage(r.Context(), b.req, tooOld)})
			}
		}
	}
	var (
		outside *swarmChanges
		oerr    error
	)
	if out.Deployable {
		outside, oerr = h.readSwarmChanges(r.Context(), id, name, specsOf(b.req))
		var old *managersTooOldError
		if errors.As(oerr, &old) {
			out.Deployable = false
			out.Refusals = append(out.Refusals, swarmconvert.Finding{Key: "manager agent", Message: old.Error()})
		}
	}
	if out.Deployable {
		if oerr != nil {
			slog.Info("swarm preview: changes outside", "stack", name, "err", oerr)
			out.ChangedOutsideUnknown = errChangesUnknown.Error()
		} else {
			resetReplicas(&b.req, outside)
			out.ChangedOutside, out.ChangedOutsideFile = outside.Services, outside.FileChanged
		}
		marks := outsideMarks(outside, oerr)
		if prune, err := h.pruneCandidates(r.Context(), id, b.req); err != nil {
			slog.Info("swarm preview: prune candidates", "stack", name, "err", err)
			out.PruneUnknown, out.PlanHash = errPruneUnknown.Error(), planHash(b.req, unknownPrune, marks)
		} else {
			out.Prune, out.PlanHash = &prune, planHash(b.req, prune, marks)
		}
		for _, s := range b.req.Services {
			out.Services = append(out.Services, s.Spec)
		}
		out.Networks = nonNil(b.req.Networks)
		out.ExternalNetworks = nonNil(b.req.ExternalNetworks)
		out.Objects = h.objectPlans(r.Context(), id, b.req)
	} else if plan.Result != nil {
		out.Services = nonNil(plan.Result.Services)
		out.Networks = nonNil(plan.Result.Networks)
		out.ExternalNetworks = nonNil(plan.Result.ExternalNetworks)
	}
	out.Services = withoutEnvValues(out.Services)
	writeJSON(w, http.StatusOK, out)
}

// withoutEnvValues replaces the env values of specs; the variable names
// stay.
func withoutEnvValues(specs []swarm.ServiceSpec) []swarm.ServiceSpec {
	out := slices.Clone(specs)
	for i, s := range out {
		c := s.TaskTemplate.ContainerSpec
		if c == nil || len(c.Env) == 0 {
			continue
		}
		masked := *c
		masked.Env = make([]string, len(c.Env))
		for j, kv := range c.Env {
			k, _, set := strings.Cut(kv, "=")
			if set {
				k += "=***"
			}
			masked.Env[j] = k
		}
		out[i].TaskTemplate.ContainerSpec = &masked
	}
	return out
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
