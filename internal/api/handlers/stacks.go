package handlers

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/convert"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/gitsource"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/projectfiles"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/safepath"
	"github.com/dockmesh/dockmesh/internal/scaling"
	"github.com/dockmesh/dockmesh/internal/stackfiles"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/stacks/adopt"
	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"golang.org/x/sync/semaphore"
)

// mergeGlobalEnv puts the global variables in front of the stack's .env.
func (h *Handlers) mergeGlobalEnv(ctx context.Context, stackEnv string) (string, error) {
	return h.globalVars().Merge(ctx, stackEnv)
}

type stackRequest struct {
	Name    string `json:"name"`
	Compose string `json:"compose"`
	Env     string `json:"env,omitempty"`
	// HostID is the host a new stack is for; scope checks use it until
	// the stack is deployed. Ignored on update.
	HostID string `json:"host_id,omitempty"`
	// ComposeVersion and EnvVersion are the versions the editor loaded;
	// update only. Force saves over a file that changed on disk.
	ComposeVersion string `json:"compose_version,omitempty"`
	EnvVersion     string `json:"env_version,omitempty"`
	Force          bool   `json:"force,omitempty"`
}

// stackListEntry extends the filesystem Stack with the optional
// deployment state so the frontend can show a Host column.
//
// Status is "ok" for normal stacks and "needs_recovery" when the
// compose file is missing or empty but a deployment row still exists —
// the UI groups these in a "needs attention" section so they can't be
// silently lost.
type stackListEntry struct {
	*stacks.Stack
	Deployment *stacks.Deployment `json:"deployment,omitempty"`
	// TargetHost is the host the stack was created for; it applies until
	// the stack is deployed.
	TargetHost string `json:"target_host,omitempty"`
	Status     string `json:"status,omitempty"`
	// Containers counts running containers carrying the
	// `com.docker.compose.project=<name>` label on the LOCAL docker
	// daemon. Stacks deployed via a remote agent leave this at 0 until
	// a multi-host stats batch lands (deferred). UI shows "—" for 0.
	Containers int `json:"containers,omitempty"`
	// HasVolumes is true when the compose.yaml declares a top-level
	// `volumes:` key. Used by the host-detail editorial UI to mark
	// stacks with persistent state.
	HasVolumes bool `json:"has_volumes,omitempty"`
	// PendingDeploy is a git commit waiting for the stack to be free.
	PendingDeploy *gitsource.PendingDeploy `json:"pending_deploy,omitempty"`
	// Hostless is set for a stack from before the upgrade that was left
	// without a host.
	Hostless *stackHostless `json:"hostless,omitempty"`
}

// stackHostless says why a stack was left without a host. Hosts are where
// its containers run, or the hosts that could not be listed; only callers
// without a scope get them, since a stack scope doesn't cover hosts.
type stackHostless struct {
	Reason string     `json:"reason"`
	Hosts  []hostName `json:"hosts"`
}

type hostName struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (h *Handlers) ListStacks(w http.ResponseWriter, r *http.Request) {
	list := h.Stacks.List()
	// Enrich with deployment info when available.
	var deps map[string]*stacks.Deployment
	var targets map[string]string
	if h.Deployments != nil {
		var err error
		deps, err = h.Deployments.All(r.Context())
		if err != nil {
			slog.Warn("list stacks: deployment query", "err", err)
		}
		if targets, err = h.Deployments.Targets(r.Context()); err != nil {
			slog.Warn("list stacks: target hosts", "err", err)
		}
	}
	hostless := h.hostlessStacks(r.Context(), h.callerUnscoped(r))
	h.nameClusterTargets(r.Context(), deps)
	// One ContainerList → map of compose-project → running count. Cheap
	// vs N+1 inspect calls. Local-host only for now; stacks deployed
	// only on a remote agent stay at 0 until we batch across hosts.
	containerCounts := map[string]int{}
	if h.Docker != nil {
		if running, err := h.Docker.Raw().ContainerList(r.Context(), client.ContainerListOptions{All: false}); err == nil {
			for _, c := range h.filterContainersByRoleScope(r, "local", running.Items) {
				if c.Labels == nil {
					continue
				}
				if proj := c.Labels["com.docker.compose.project"]; proj != "" {
					containerCounts[proj]++
				}
			}
		}
	}
	// Resolve host names for each deployment.
	var hostNames map[string]string
	if h.Hosts != nil && len(deps) > 0 {
		if infos, err := h.Hosts.List(r.Context()); err == nil {
			hostNames = make(map[string]string, len(infos))
			for _, info := range infos {
				hostNames[info.ID] = info.Name
			}
		}
	}
	var pending map[string]*gitsource.PendingDeploy
	if h.GitSource != nil {
		var err error
		if pending, err = h.GitSource.PendingDeploys(r.Context()); err != nil {
			slog.Warn("list stacks: pending git deploys", "err", err)
		}
	}
	out := make([]stackListEntry, 0, len(list))
	seen := make(map[string]bool, len(list))
	for _, s := range list {
		seen[s.Name] = true
		entry := stackListEntry{Stack: s, TargetHost: targets[s.Name]}
		if d, ok := deps[s.Name]; ok {
			if hostNames != nil {
				d.HostName = hostNames[d.HostID]
			}
			entry.Deployment = d
		}
		// Mark filesystem-present-but-empty / vanished compose files so
		// the UI surfaces them under "needs attention" rather than
		// rendering an empty editor or leaving them un-flagged. Either
		// the file is empty (Get returns Detail with Status set) or the
		// file is gone but the manager cache still holds a pointer
		// (Get returns ErrNotFound while the entry sits in List).
		if detail, err := h.Stacks.Get(s.Name); err == nil {
			if detail.Status == "needs_recovery" {
				entry.Status = "needs_recovery"
			}
			entry.HasVolumes = composeDeclaresVolumes(detail.Compose)
		} else if errors.Is(err, stacks.ErrNotFound) {
			entry.Status = "needs_recovery"
		}
		entry.Containers = containerCounts[s.Name]
		entry.PendingDeploy = pending[s.Name]
		entry.Hostless = hostless[s.Name]
		out = append(out, entry)
	}
	// Surface ghost deployments — a deployment row whose compose file
	// is gone from disk. Without this, the user sees nothing in the
	// stacks list while their containers keep running. P.13.1.
	for name, d := range deps {
		if seen[name] {
			continue
		}
		if hostNames != nil {
			d.HostName = hostNames[d.HostID]
		}
		out = append(out, stackListEntry{
			Stack:      &stacks.Stack{Name: name},
			Deployment: d,
			Status:     "needs_recovery",
		})
	}
	out = h.filterStackListByScope(r, out)
	writeJSON(w, http.StatusOK, out)
}

// hostlessStacks returns the stacks left without a host at the upgrade, by
// name, with their hosts only when withHosts is set.
func (h *Handlers) hostlessStacks(ctx context.Context, withHosts bool) map[string]*stackHostless {
	if h.Deployments == nil {
		return nil
	}
	list, err := h.Deployments.HostlessStacks(ctx, h.Stacks)
	if err != nil {
		slog.Warn("list stacks: stacks without a host", "err", err)
		return nil
	}
	if len(list) == 0 {
		return nil
	}
	names := map[string]string{}
	if h.Hosts != nil && withHosts {
		if infos, err := h.Hosts.List(ctx); err == nil {
			for _, info := range infos {
				names[info.ID] = info.Name
			}
		}
	}
	out := make(map[string]*stackHostless, len(list))
	for _, s := range list {
		e := &stackHostless{Reason: s.Reason, Hosts: make([]hostName, 0, len(s.Hosts))}
		for _, id := range s.Hosts {
			e.Hosts = append(e.Hosts, hostName{ID: id, Name: cmp.Or(names[id], id)})
		}
		if !withHosts {
			e.Hosts = []hostName{}
		}
		out[s.Stack] = e
	}
	return out
}

// nameClusterTargets sets the cluster's name on the deployments that
// target one.
func (h *Handlers) nameClusterTargets(ctx context.Context, deps map[string]*stacks.Deployment) {
	if h.Clusters == nil {
		return
	}
	var names map[string]string
	for _, d := range deps {
		if d.TargetKind != stacks.TargetCluster {
			continue
		}
		if names == nil {
			names = map[string]string{}
			list, err := h.Clusters.List(ctx)
			if err != nil {
				slog.Warn("list stacks: cluster names", "err", err)
			}
			for _, c := range list {
				names[c.ID] = c.Name
			}
		}
		d.TargetName = names[d.TargetID]
	}
}

// RecoverStack reconstructs a stack's compose.yaml from running
// containers carrying its compose project label. Used when the on-disk
// compose file is missing/empty but the containers are still running
// (e.g. after a Docker Desktop reset wiped the stacks dir but kept the
// data volume; or when an operator deleted the file by hand).
//
// Non-destructive: only writes compose.yaml. Containers are not touched.
// The recovered file is returned in the response so the operator can
// review the result before deciding to redeploy.
func (h *Handlers) RecoverStack(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := stacks.ValidateName(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, scopeReq, "stack "+name)
		return
	}

	deployHostID, ok := h.deploymentHost(w, r, name)
	if !ok {
		return
	}
	hostID, err := h.recordedHost(r.Context(), name, deployHostID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// The file gets the environment of the containers on that host.
	if !h.requireStackScope(w, r, rbac.PermStacksUpdate, hostID, name) || h.refuseOwnProject(w, r, hostID, name) {
		return
	}
	target, err := h.hostByID(hostID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "no host available to inspect containers")
		return
	}

	cs, err := target.ListContainers(r.Context(), true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list containers: "+err.Error())
		return
	}
	var matching []string
	for _, c := range cs {
		if strings.EqualFold(c.Labels["com.docker.compose.project"], name) {
			matching = append(matching, c.ID)
		}
	}
	if len(matching) == 0 {
		writeError(w, http.StatusNotFound, "no running containers carry the compose project label "+name)
		return
	}
	insps := make([]container.InspectResponse, 0, len(matching))
	for _, id := range matching {
		insp, ierr := target.InspectContainer(r.Context(), id)
		if ierr != nil {
			slog.Warn("recover: inspect container", "stack", name, "container", id, "err", ierr)
			continue
		}
		insps = append(insps, insp)
	}
	if len(insps) == 0 {
		writeError(w, http.StatusInternalServerError, "could not inspect any of the project's containers")
		return
	}

	res, err := convert.FromContainers(name, insps, imageLabels(r.Context(), target))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "reconstruct compose: "+err.Error())
		return
	}

	release, ok := h.guardStack(w, r, name, stacklock.OpSave)
	if !ok {
		return
	}
	defer release()
	if !h.stillInScope(w, r, rbac.PermStacksUpdate, name) {
		return
	}
	if h.refuseOwnMountsOfProject(w, r, target.ID(), name) || h.refuseOwnMountsSave(w, r, name, res.YAML, "", target.ID()) {
		return
	}

	// Write the reconstructed compose to disk. Three on-disk shapes can
	// land here, all of which we want to recover into a clean state:
	//   1. dir + empty compose.yaml  → Update
	//   2. dir exists, file missing  → Update (also fine — Update only
	//      requires the dir to exist)
	//   3. dir + file both missing   → Create
	// We try Update first; if it returns ErrNotFound (dir missing), fall
	// back to Create. Anything else is a real error.
	var detail *stacks.Detail
	existingEnv := ""
	if existing, gerr := h.Stacks.Get(name); gerr == nil {
		existingEnv = existing.Env
	} else if errors.Is(gerr, stacks.ErrLinkHeld) {
		writeStackError(w, gerr)
		return
	}
	detail, err = h.Stacks.Update(name, res.YAML, existingEnv)
	if errors.Is(err, stacks.ErrNotFound) {
		detail, err = h.Stacks.Create(name, res.YAML, "")
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "write compose: "+err.Error())
		return
	}
	h.audit(r, audit.ActionStackUpdate, name, map[string]string{"recovered": "true", "containers": fmt.Sprintf("%d", len(insps))})
	writeJSON(w, http.StatusOK, map[string]any{
		"stack":    detail,
		"warnings": res.Warnings,
		"recovered_from": map[string]any{
			"host_id":          target.ID(),
			"container_count":  len(insps),
			"reconstructed_at": "now",
		},
	})
}

// imageLabels returns a lookup of the labels of an image on target, nil
// when the image can't be read.
func imageLabels(ctx context.Context, target host.Host) func(string) map[string]string {
	return func(id string) map[string]string {
		img, err := target.InspectImage(ctx, id)
		if err != nil {
			slog.Warn("recover: inspect image", "host", target.ID(), "image", id, "err", err)
			return nil
		}
		if img.Config == nil || img.Config.Labels == nil {
			return map[string]string{}
		}
		return img.Config.Labels
	}
}

// DiscardStack removes a ghost stack record without touching any
// running containers. Used when the operator wants to forget a stack
// whose compose file is gone but doesn't want to stop / remove the
// containers that came from it. Refused while the stack has a compose
// file. Its git source goes too. Inverse of RecoverStack.
func (h *Handlers) DiscardStack(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksDelete, scopeReq, "stack "+name)
		return
	}
	targetRelease, err := h.StackLocks.TryLock(stacklock.TargetKey(name), stacklock.OpDelete)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer targetRelease()
	release, ok := h.lockStack(w, r, h.stackHost(r.Context(), name), name, stacklock.OpDelete)
	if !ok {
		return
	}
	defer release()
	// The record decides who may reach the stack and where it deploys, so a
	// stack that still has its compose file must keep it.
	if d, err := h.Stacks.Get(name); err == nil && d.Status != "needs_recovery" {
		writeError(w, http.StatusConflict, "this stack still has its compose file; delete it instead")
		return
	} else if err != nil && !errors.Is(err, stacks.ErrNotFound) {
		writeStackError(w, err)
		return
	}
	// A git source left behind would create the stack again, without a host.
	if h.GitSource != nil {
		if err := h.GitSource.Delete(r.Context(), name); err != nil && !errors.Is(err, gitsource.ErrNotFound) {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if h.Deployments != nil {
		if err := h.Deployments.Delete(r.Context(), name); err != nil {
			slog.Warn("discard stack: drop deployment row", "stack", name, "err", err)
		}
	}
	h.forgetStackTarget(r, name)
	if h.Dependencies != nil {
		if err := h.Dependencies.DeleteAll(r.Context(), name); err != nil {
			slog.Warn("discard stack: drop dependency edges", "stack", name, "err", err)
		}
	}
	h.audit(r, audit.ActionStackDelete, name, map[string]string{"discarded": "true"})
	w.WriteHeader(http.StatusNoContent)
}

// stackDirsOnHosts is the stack's directory on the server and, for a stack
// deployed to an agent, in each of that agent's stacks directories. Only
// the server's own paths are resolved: the agent's live on another host.
func (h *Handlers) stackDirsOnHosts(ctx context.Context, name string) []compose.StackDirOnHost {
	var dirs []compose.StackDirOnHost
	if dir, err := h.Stacks.Dir(name); err == nil {
		dirs = append(dirs, compose.StackDirOnHost{Path: dir, Resolve: resolveRealPath})
	}
	if h.Deployments == nil || h.Agents == nil {
		return dirs
	}
	d, err := h.Deployments.Get(ctx, name)
	if err != nil || d == nil || d.HostID == "" || d.HostID == "local" {
		return dirs
	}
	if ag := h.Agents.GetConnected(d.HostID); ag != nil {
		for _, sd := range ag.Hello.ReportedStacksDirs() {
			dirs = append(dirs, compose.StackDirOnHost{Path: filepath.Join(sd.Path, name)})
		}
	}
	return dirs
}

// composeFilesOf is compose.yaml and every environment override of the
// stack, any of which a deploy may use.
func (h *Handlers) composeFilesOf(name, base string) []string {
	files := []string{base}
	dir, err := h.Stacks.Dir(name)
	if err != nil {
		return files
	}
	envs, err := compose.DiscoverEnvironments(dir)
	if err != nil {
		return files
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return files
	}
	defer root.Close()
	// A container that writes the stack dir could add any number of them.
	const maxOverrides = 32
	if len(envs) > maxOverrides {
		envs = envs[:maxOverrides]
	}
	for _, env := range envs {
		if b, err := readSmallFile(root, "compose."+env+".yaml"); err == nil {
			files = append(files, string(b))
		}
	}
	return files
}

// readSmallFile reads a regular file of at most 1 MiB below root. A
// container that writes the stack directory may have put a FIFO or a
// huge file there.
func readSmallFile(root *os.Root, name string) ([]byte, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 1<<20 {
		return nil, errors.New("not a small regular file")
	}
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

// resolveRealPath is filepath.EvalSymlinks, or p itself when it doesn't
// resolve on this host.
func resolveRealPath(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

// A large compose file takes seconds to load, so composeWarnings is
// bounded in size and number, and gives up instead of holding up the
// stack page.
const (
	maxWarningsYAML  = 64 << 10
	warningsSlotWait = 200 * time.Millisecond
)

var warningLoads = semaphore.NewWeighted(4)

// composeWarnings are the keys a deploy of the stack to a host would not
// apply, with the stack's default override. A file that can't be loaded
// has none: the deploy says what is wrong with it.
func (h *Handlers) composeWarnings(ctx context.Context, d *stacks.Detail) []compose.KeyWarning {
	if len(d.Compose) > maxWarningsYAML {
		return nil
	}
	env, err := h.mergeGlobalEnv(ctx, d.Env)
	if err != nil {
		return nil
	}
	dir, err := h.Stacks.Dir(d.Name)
	if err != nil {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, warningsSlotWait)
	defer cancel()
	if err := warningLoads.Acquire(waitCtx, 1); err != nil {
		return nil
	}
	defer warningLoads.Release(1)
	ctx = compose.WithEngine(ctx, h.stackEngine(ctx, d.Name))
	spec, err := deploy.Resolve(ctx, nil, dir, d.Name, d.Compose, env, true)
	if err != nil || len(spec.Compose) > maxWarningsYAML {
		return nil
	}
	proj, err := host.LoadComposeText(ctx, d.Name, spec.Compose, spec.Env)
	if err != nil {
		return nil
	}
	return compose.ComposeWarnings(proj, compose.EngineOf(ctx))
}

func (h *Handlers) GetStack(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	d, err := h.Stacks.Get(name)
	if err == nil {
		files := h.composeFilesOf(name, d.Compose)
		d.WritableStackDirMounts = compose.WritableStackDirMounts(files, h.stackDirsOnHosts(r.Context(), name))
		d.MountsStackDir = len(d.WritableStackDirMounts) > 0
		if h.stackTargetRes(r.Context(), name).ClusterID == "" {
			d.SwarmNameWarnings = compose.SwarmNameWarnings(name, files)
			d.ReplicasKept = h.Stacks.ReplicasKept(name)
			d.ReplicasFromFile = !d.ReplicasKept && h.stackEngine(r.Context(), name) == compose.EngineCompose
			// Which keys are set can depend on env values.
			if h.canReadStackEnv(r, name) {
				d.ComposeWarnings = h.composeWarnings(r.Context(), d)
			}
		}
		if d.ModifiedOutside, err = h.Stacks.ModifiedOutside(name); err != nil {
			slog.Warn("stack file checksums", "stack", name, "err", err)
		}
		if v, err := scaling.Check(compose.WithEngine(r.Context(), h.stackEngine(r.Context(), name)), h.Stacks, name); err != nil {
			slog.Warn("auto-scaling check", "stack", name, "err", err)
		} else {
			d.ScalerPaused = v.Pause
		}
		// Links in files the page doesn't show, such as an override.
		if held, err := h.Stacks.HeldLinks(name); err != nil {
			slog.Warn("held links", "stack", name, "err", err)
		} else if held != nil {
			d.HeldLinks, d.HeldLinksToken = held.Links, held.Token()
		}
		d.EnvReading = string(h.Stacks.EnvReading(r.Context(), name))
		d.EnvReadingsUnchecked = h.Stacks.EnvReadingsUnchecked()
		if !h.canReadStackEnv(r, name) {
			hideStackEnv(d)
		} else if d.EnvReading == string(envfile.Legacy) {
			d.EnvReadingKeys, d.EnvUnreadable = envfile.Diff(d.Env)
		}
		writeJSON(w, http.StatusOK, d)
		return
	}
	var held *stacks.LinkError
	if errors.As(err, &held) {
		h.writeHeldStack(w, r, name)
		return
	}
	if !errors.Is(err, stacks.ErrNotFound) {
		writeStackError(w, err)
		return
	}
	// Compose file missing on disk. Before 404'ing, check whether the
	// stack still exists somewhere — a leftover deployment row from a
	// previous deploy, or running containers that still carry the
	// project label. Either way we return a placeholder Detail with
	// status=needs_recovery so the UI can render the recovery panel
	// instead of a dead-end 404. Stale records get marked too — the
	// operator picks "Recover from running containers", "Restore from
	// last backup", or "Remove stack record" from the recovery panel.
	if h.stackHasGhostEvidence(r.Context(), name) {
		d := h.Stacks.GetOrPlaceholder(name)
		// The file can reappear between the two reads, for example during a restore.
		if d != nil && !h.canReadStackEnv(r, name) {
			hideStackEnv(d)
		}
		writeJSON(w, http.StatusOK, d)
		return
	}
	writeStackError(w, err)
}

// writeHeldStack answers with what can be shown of a stack whose links are
// held: the links and the files that are not affected.
func (h *Handlers) writeHeldStack(w http.ResponseWriter, r *http.Request, name string) {
	held, err := h.Stacks.HeldLinks(name)
	if err != nil {
		writeStackError(w, err)
		return
	}
	if held == nil {
		writeError(w, http.StatusConflict, "the stack files changed while they were read; load the stack again")
		return
	}
	d := h.Stacks.GetHeld(held)
	if d.ModifiedOutside, err = h.Stacks.ModifiedOutside(name); err != nil {
		slog.Warn("stack file checksums", "stack", name, "err", err)
	}
	if !h.canReadStackEnv(r, name) {
		hideStackEnv(d)
	}
	writeJSON(w, http.StatusOK, d)
}

// canReadStackEnv reports whether the caller may see .env, which usually
// holds secrets: callers who may deploy the stack edit it, others need the
// env extra.
func (h *Handlers) canReadStackEnv(r *http.Request, name string) bool {
	res := h.stackRes(r, name)
	return middleware.AllowedOn(r.Context(), rbac.PermStacksDeploy, res) || middleware.AllowedOn(r.Context(), rbac.PermContainersEnv, res)
}

// hideStackEnv removes .env and its version, a hash of the content, from d.
func hideStackEnv(d *stacks.Detail) {
	d.Env, d.EnvVersion = "", ""
	d.EnvHidden = true
}

// stackHasGhostEvidence returns true when the stack record is gone from
// the filesystem but something else (deployment row or live containers
// labelled with the project) suggests it used to be a real stack.
func (h *Handlers) stackHasGhostEvidence(ctx context.Context, name string) bool {
	if h.Deployments != nil {
		if d, err := h.Deployments.Get(ctx, name); err == nil && d != nil {
			return true
		}
	}
	// Cheap fallback: ask the local docker daemon for any container
	// with this project label. Skipped silently if Docker is offline —
	// the caller still gets a clean 404 in that case.
	if h.Docker != nil && h.Docker.Connected() {
		hostLocal := host.NewLocal(h.Docker)
		cs, err := hostLocal.ListContainers(ctx, true)
		if err == nil {
			for _, c := range cs {
				if strings.EqualFold(c.Labels["com.docker.compose.project"], name) {
					return true
				}
			}
		}
	}
	return false
}

func (h *Handlers) CreateStack(w http.ResponseWriter, r *http.Request) {
	var req stackRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if req.Compose == "" {
		writeError(w, http.StatusBadRequest, "compose required")
		return
	}
	if !h.requireStackCreate(w, r, rbac.PermStacksCreate, req.Name, req.HostID) {
		return
	}
	if h.refuseOwnMountsSave(w, r, req.Name, req.Compose, req.Env, req.HostID) {
		return
	}
	d, err := h.Stacks.Create(req.Name, req.Compose, req.Env)
	if err != nil {
		writeStackError(w, err)
		return
	}
	if !h.recordNewStackTarget(w, r, req.Name, req.HostID) {
		return
	}
	var details map[string]any
	if req.HostID != "" {
		details = map[string]any{"host_id": req.HostID}
	}
	h.audit(r, audit.ActionStackCreate, req.Name, details)
	writeJSON(w, http.StatusCreated, d)
}

// requireStackCreate checks that the caller may create stack name for
// hostID ("" = no host) with perm (stacks.create, or the permission of a
// route that creates a stack on the way, like template deploy or adopt).
// The name must be new: no stack files, deployment row or git source, so a
// create can't take over or retarget an existing stack. A caller whose
// perm is limited to hosts has to name one of them. A name someone holds a
// stack assignment for is reserved: only a caller whose own assignment
// names that stack, or who holds perm everywhere, can take it, so nobody
// stages a stack that another user's assignment then reaches. Only admins
// may take the name of a project that runs Dockmesh's own containers on
// hostID.
func (h *Handlers) requireStackCreate(w http.ResponseWriter, r *http.Request, perm rbac.Perm, name, hostID string) bool {
	if err := stacks.ValidateName(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	if hostID != "" && !h.hostKnown(r.Context(), hostID) {
		writeError(w, http.StatusBadRequest, "unknown host "+hostID)
		return false
	}
	if exists, err := h.stackNameTaken(r.Context(), name); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	} else if exists {
		writeError(w, http.StatusConflict, "a stack named "+name+" already exists")
		return false
	}
	res := h.stackScopeReq(hostID, name)
	acc := middleware.AccessOf(r.Context())
	if !acc.AllowsOn(perm, res) {
		if hostID == "" {
			h.auditDenied(r, perm, "stack "+name, map[string]any{"permission": string(perm), "stack_name": name})
			writeError(w, http.StatusForbidden, "choose the host this stack is for: you can only create stacks on some hosts")
			return false
		}
		h.writeScopeDenied(w, r, perm, res, "stack "+name)
		return false
	}
	if h.Roles != nil && !acc.AllowsByStack(perm, res) {
		for _, a := range h.Roles.AllAssignments() {
			if a.Scope.Type == rbac.ScopeStack && a.Scope.Value == name {
				writeError(w, http.StatusConflict, "the name "+name+" is reserved by a stack assignment; pick another name or ask an admin")
				return false
			}
		}
	}
	// AdoptStack refuses own projects itself, with its own message.
	return perm == rbac.PermStacksAdopt || !h.refuseOwnProject(w, r, hostID, name)
}

// stackNameTaken reports whether name belongs to an existing stack: files
// on disk, a deployment row (also of a stack whose files are gone) or a
// git source.
func (h *Handlers) stackNameTaken(ctx context.Context, name string) (bool, error) {
	if h.Stacks != nil && h.Stacks.Has(name) {
		return true, nil
	}
	if h.Deployments != nil {
		d, err := h.Deployments.Get(ctx, name)
		if err != nil {
			return false, err
		}
		if d != nil {
			return true, nil
		}
	}
	if h.GitSource != nil {
		if _, err := h.GitSource.Get(ctx, name); err == nil {
			return true, nil
		} else if !errors.Is(err, gitsource.ErrNotFound) {
			return false, err
		}
	}
	return false, nil
}

// hostKnown reports whether hostID is the server or an enrolled agent,
// online or not.
func (h *Handlers) hostKnown(ctx context.Context, hostID string) bool {
	if hostID == "local" {
		return true
	}
	if h.Agents == nil {
		return false
	}
	_, err := h.Agents.Get(ctx, hostID)
	return err == nil
}

// recordStackTarget stores the host a new stack is for and drops a row
// left from an earlier stack of that name, so the new one inherits nothing.
func (h *Handlers) recordStackTarget(w http.ResponseWriter, r *http.Request, name, hostID string) bool {
	if h.Deployments == nil {
		return true
	}
	if hostID == "" {
		if err := h.Deployments.DeleteTarget(r.Context(), name); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return false
		}
		return true
	}
	if err := h.Deployments.SetTarget(r.Context(), name, hostID, actorID(r)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	return true
}

// recordNewStackTarget is recordStackTarget for a stack whose files were
// just written; it removes them when the host can't be stored.
func (h *Handlers) recordNewStackTarget(w http.ResponseWriter, r *http.Request, name, hostID string) bool {
	if h.recordStackTarget(w, r, name, hostID) {
		return true
	}
	if err := h.Stacks.Delete(context.WithoutCancel(r.Context()), name); err != nil {
		slog.Warn("create stack: roll back", "stack", name, "err", err)
	}
	return false
}

// forgetStackTarget drops the target host of a removed stack.
func (h *Handlers) forgetStackTarget(r *http.Request, name string) {
	if h.Deployments == nil {
		return
	}
	if err := h.Deployments.DeleteTarget(r.Context(), name); err != nil {
		slog.Warn("drop stack target host", "stack", name, "err", err)
	}
}

// fromGitRequest is the payload for POST /stacks/from-git. Mirrors
// gitsource.Input plus the stack name; the same struct is reused on
// update via the existing Configure path, so this is just the
// constructor shortcut.
type fromGitRequest struct {
	Name   string          `json:"name"`
	HostID string          `json:"host_id,omitempty"`
	Git    gitsource.Input `json:"git"`
}

// CreateStackFromGit is the one-shot "new stack imported from a git
// repository" endpoint. It configures the git source, runs the initial
// sync (which creates the stack on disk from the repo contents), and
// returns the resulting stack detail + sync report.
//
// Same RBAC gate as CreateStack — wired under stacks.create.
func (h *Handlers) CreateStackFromGit(w http.ResponseWriter, r *http.Request) {
	if h.GitSource == nil {
		writeError(w, http.StatusServiceUnavailable, "git source service not configured")
		return
	}
	var req fromGitRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "name required")
		return
	}
	// The name check and the insert are one step: Configure is an upsert
	// and a second request must not take over this one's source row.
	h.gitCreateMu.Lock()
	if !h.requireStackCreate(w, r, rbac.PermStacksCreate, req.Name, req.HostID) {
		h.gitCreateMu.Unlock()
		return
	}
	// A failed sync removes the stack, so it has to be new: the registry
	// doesn't know directories without compose.yaml or added while running.
	if h.Stacks.DirExists(req.Name) {
		h.gitCreateMu.Unlock()
		writeError(w, http.StatusConflict, "a stack named "+req.Name+" already exists")
		return
	}
	hostID := req.HostID
	if hostID == "" && req.Git.AutoDeploy {
		hostID = "local" // auto-deploys need a recorded host
	}
	// Containers a deleted stack left behind belong to the new one.
	if hostID != "" && h.refuseOwnMountsOfProject(w, r, hostID, req.Name) {
		h.gitCreateMu.Unlock()
		return
	}
	src, err := h.GitSource.Configure(r.Context(), req.Name, req.Git)
	if err != nil {
		h.dropNewGitSource(r, req.Name)
		h.gitCreateMu.Unlock()
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.gitCreateMu.Unlock()
	if !h.recordStackTarget(w, r, req.Name, hostID) {
		h.dropNewGitSource(r, req.Name)
		return
	}
	syncRes, syncErr := h.GitSource.FirstSync(r.Context(), req.Name, func(created bool) { h.rollBackGitCreate(r, req.Name, created) })
	if syncErr != nil {
		h.auditDetached(r, audit.ActionStackCreate, req.Name, map[string]any{"git": req.Git.RepoURL, "from_git": true, "sync_failed": true})
		h.syncGitWebhookNotice(context.WithoutCancel(r.Context()))
		// Mirrors the message into `error` so the shared frontend
		// request() helper shows it in the toast.
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"sync_ok":    false,
			"sync_error": syncErr.Error(),
			"error":      "Initial sync failed: " + syncErr.Error(),
		})
		return
	}
	h.auditDetached(r, audit.ActionStackCreate, req.Name, map[string]any{"git": req.Git.RepoURL, "from_git": true})
	h.syncGitWebhookNotice(context.WithoutCancel(r.Context()))

	res := map[string]any{
		"source":  src,
		"sync_ok": true,
	}
	res["sync"] = syncRes
	if d, gerr := h.Stacks.Get(req.Name); gerr == nil {
		res["stack"] = d
	}
	writeJSON(w, http.StatusCreated, res)
}

// dropNewGitSource removes a source row whose create was abandoned; a row
// left behind would be synced and deployed by the poller.
func (h *Handlers) dropNewGitSource(r *http.Request, name string) {
	ctx := context.WithoutCancel(r.Context())
	if err := h.GitSource.Delete(ctx, name); err != nil && !errors.Is(err, gitsource.ErrNotFound) { //nolint:contextcheck // must outlive the request
		slog.Warn("create stack from git: roll back", "stack", name, "err", err)
	}
}

// rollBackGitCreate frees the name after a failed initial sync, so no later
// webhook creates and deploys the stack. Removing it may outlive the
// request: a client that gave up mid-clone is the common way to get here.
// The source row goes last, since it keeps the name taken until the rest
// is gone. Stack files are removed only if this sync created them.
func (h *Handlers) rollBackGitCreate(r *http.Request, name string, created bool) {
	cleanup := r.WithContext(context.WithoutCancel(r.Context()))
	h.forgetStackTarget(cleanup, name)
	if created {
		if err := h.Stacks.Delete(cleanup.Context(), name); err != nil && !errors.Is(err, stacks.ErrNotFound) { //nolint:contextcheck // must outlive the request
			slog.Warn("create stack from git: remove partial stack", "stack", name, "err", err)
		}
	}
	h.dropNewGitSource(cleanup, name)
}

// FollowFileReplicas lets a stack adopted from the classic engine set the
// number of containers from scale and deploy.replicas from the next deploy
// on, as docker compose does.
func (h *Handlers) FollowFileReplicas(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksUpdate, scopeReq, "stack "+name)
		return
	}
	release, ok := h.guardStack(w, r, name, stacklock.OpSave)
	if !ok {
		return
	}
	defer release()
	if !h.stillInScope(w, r, rbac.PermStacksUpdate, name) {
		return
	}
	if _, err := h.Stacks.Get(name); err != nil {
		writeStackError(w, err)
		return
	}
	if err := h.Stacks.FollowFileReplicas(r.Context(), name); err != nil {
		slog.Error("let stack follow the file's replicas", "stack", name, "err", err)
		writeError(w, http.StatusInternalServerError, "could not save the replica setting")
		return
	}
	h.audit(r, audit.ActionStackUpdate, name, map[string]any{"action": "replicas-from-file"})
	writeJSON(w, http.StatusOK, map[string]any{"stack_name": name, "replicas_kept": false})
}

type envReadingRequest struct {
	Reading string `json:"reading"`
}

// SetStackEnvReading switches how the stack's .env is read for ${VAR} from
// the next deploy on. Compose's reading is refused while it can't read
// the file.
func (h *Handlers) SetStackEnvReading(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksUpdate, scopeReq, "stack "+name)
		return
	}
	var req envReadingRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	reading, err := envfile.ParseReading(req.Reading)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	release, ok := h.guardStack(w, r, name, stacklock.OpSave)
	if !ok {
		return
	}
	defer release()
	if !h.stillInScope(w, r, rbac.PermStacksUpdate, name) {
		return
	}
	d, err := h.Stacks.Get(name)
	if err != nil {
		writeStackError(w, err)
		return
	}
	if reading == envfile.Compose {
		if _, unreadable := envfile.Diff(d.Env); unreadable {
			writeError(w, http.StatusUnprocessableEntity, "the stack's .env can't be read with docker compose's rules; check the quotes and ${...} on every line")
			return
		}
	}
	if err := h.Stacks.SetEnvReading(r.Context(), name, reading); errors.Is(err, stacks.ErrEnvReadingsUnchecked) {
		writeError(w, http.StatusConflict, "the .env readings could not be checked at start; every stack keeps the old reading until Dockmesh restarts without that error")
		return
	} else if err != nil {
		slog.Error("set .env reading", "stack", name, "err", err)
		writeError(w, http.StatusInternalServerError, "could not save the .env reading")
		return
	}
	h.audit(r, audit.ActionStackUpdate, name, map[string]any{
		"action":      "set-env-reading",
		"env_reading": string(reading),
	})
	writeJSON(w, http.StatusOK, map[string]any{"stack_name": name, "env_reading": string(reading)})
}

func (h *Handlers) UpdateStack(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksUpdate, scopeReq, "stack "+name)
		return
	}
	var req stackRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if req.Compose == "" {
		writeError(w, http.StatusBadRequest, "compose required")
		return
	}
	release, ok := h.guardStack(w, r, name, stacklock.OpSave)
	if !ok {
		return
	}
	defer release()
	if !h.stillInScope(w, r, rbac.PermStacksUpdate, name) {
		return
	}
	readEnv := h.canReadStackEnv(r, name)
	if !h.callerIsAdmin(r) {
		env := req.Env
		if !readEnv {
			if d, err := h.Stacks.Get(name); err == nil {
				env = d.Env
			}
		}
		if h.refuseOwnMountsUpdate(w, r, name, req.Compose, env) {
			return
		}
	}
	outside, err := h.Stacks.ModifiedOutside(name)
	if err != nil {
		slog.Warn("stack file checksums", "stack", name, "err", err)
	}
	d, overwritten, err := h.Stacks.Save(name, stacks.SaveInput{
		Compose:        req.Compose,
		Env:            req.Env,
		ComposeVersion: req.ComposeVersion,
		EnvVersion:     req.EnvVersion,
		KeepEnv:        !readEnv,
		Force:          req.Force,
	})
	var conflict *stacks.ConflictError
	if errors.As(err, &conflict) {
		if !readEnv {
			hideStackEnv(conflict.Current)
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   stacks.ErrModifiedOnDisk.Error(),
			"code":    "stack_modified_on_disk",
			"stack":   name,
			"files":   conflict.Files,
			"current": conflict.Current,
		})
		return
	}
	if err != nil {
		writeStackError(w, err)
		return
	}
	h.forgetSwarmChanges(name)
	switch {
	case req.Force:
		h.audit(r, audit.ActionStackForceSave, name, map[string]any{"overwritten": overwritten, "modified_outside": outside})
	case len(outside) > 0:
		h.audit(r, audit.ActionStackUpdate, name, map[string]any{"modified_outside": outside})
	default:
		h.audit(r, audit.ActionStackUpdate, name, nil)
	}
	if !readEnv {
		hideStackEnv(d)
	}
	if d.ModifiedOutside, err = h.Stacks.ModifiedOutside(name); err != nil {
		slog.Warn("stack file checksums", "stack", name, "err", err)
	}
	writeJSON(w, http.StatusOK, d)
}

func (h *Handlers) DeleteStack(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	scopeReq := h.stackRes(r, name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksDelete, scopeReq, "stack "+name)
		return
	}
	// Dependents check: if another stack declared this one as a dep,
	// refuse with 409 unless ?force=true. Prevents silently orphaning
	// a dep chain. P.12.7.
	if h.Dependencies != nil && r.URL.Query().Get("force") != "true" {
		if deps, err := h.Dependencies.Dependents(r.Context(), name); err == nil && len(deps) > 0 {
			h.dependentsConflict(w, r, "stack has dependents", deps, "Re-send with ?force=true to delete anyway; their depends_on edges will be purged.")
			return
		}
	}

	targetRelease, err := h.StackLocks.TryLock(stacklock.TargetKey(name), stacklock.OpDelete)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer targetRelease()
	if clusterID, ok := h.stackCluster(w, r, name); !ok {
		return
	} else if clusterID != "" {
		h.deleteFromCluster(w, r, name, clusterID)
		return
	}

	// External volumes and shared images are never removed. Agents can't
	// clean up networks, volumes and images: that ends up in cleanup_error
	// and the stack is deleted anyway.
	qs := r.URL.Query()
	wantStop := qs.Get("stop") == "true"
	wantNetworks := qs.Get("networks") == "true"
	wantVolumes := qs.Get("volumes") == "true"
	wantImages := qs.Get("images") == "true"

	// Read before the delete removes the record; the agent has to remove
	// its copy too.
	deployHostID, ok := h.deploymentHost(w, r, name)
	if !ok {
		return
	}
	hostID, err := h.recordedHost(r.Context(), name, deployHostID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !h.requireStackScope(w, r, rbac.PermStacksDelete, hostID, name) || h.refuseOwnProject(w, r, hostID, name) {
		return
	}
	release, ok := h.lockStack(w, r, hostID, name, stacklock.OpDelete)
	if !ok {
		return
	}
	defer release()
	if h.refuseMigrating(w, r, name) {
		return
	}

	var cleanupResult *compose.CleanupResult
	var cleanupErr string
	if wantStop || wantNetworks || wantVolumes || wantImages {
		target, err := h.hostByID(hostID)
		if err != nil {
			cleanupErr = err.Error()
		} else {
			if wantStop {
				if err := target.StopStack(r.Context(), name); err != nil {
					cleanupErr = "stop: " + err.Error()
				}
			}
			if cleanupErr == "" && (wantNetworks || wantVolumes || wantImages) {
				res, err := target.CleanupStack(r.Context(), name, compose.CleanupOpts{
					Networks: wantNetworks,
					Volumes:  wantVolumes,
					Images:   wantImages,
				})
				if err != nil {
					cleanupErr = "cleanup: " + err.Error()
				} else {
					cleanupResult = res
				}
			}
		}
	}

	if deployHostID != "" && deployHostID != "local" && !h.Stacks.DirExists(name) {
		writeStackError(w, stacks.ErrNotFound)
		return
	}
	// Agent first, so a failure there never shows the stack as deleted
	// while its data is still on the host.
	agentState, hostName, err := h.deleteStackOnAgent(r.Context(), deployHostID, name)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("deleting the stack on %s failed: %s", hostName, agentErrorText(err)))
		return
	}
	if agentState == agentDeletePending {
		marked, err := h.Deployments.MarkDeletePending(r.Context(), name, deployHostID, wantStop)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !marked {
			writeError(w, http.StatusConflict, "the stack was deployed elsewhere meanwhile; delete it again")
			return
		}
		pendingMeta := map[string]string{"pending_on": hostName}
		if cleanupErr != "" {
			pendingMeta["cleanup_error"] = cleanupErr
		}
		if cleanupResult != nil && len(cleanupResult.Volumes) > 0 {
			pendingMeta["volumes_removed"] = strings.Join(cleanupResult.Volumes, ",")
		}
		h.audit(r, audit.ActionStackDelete, name, pendingMeta)
		writeJSON(w, http.StatusAccepted, map[string]any{
			"pending_host_id":   deployHostID,
			"pending_host_name": hostName,
		})
		return
	}
	if err := h.finishStackDelete(r.Context(), name, false); err != nil {
		writeStackError(w, err)
		return
	}
	meta := map[string]string{}
	if wantStop {
		meta["stop"] = "true"
	}
	if cleanupResult != nil {
		if len(cleanupResult.Networks) > 0 {
			meta["networks_removed"] = strings.Join(cleanupResult.Networks, ",")
		}
		if len(cleanupResult.Volumes) > 0 {
			meta["volumes_removed"] = strings.Join(cleanupResult.Volumes, ",")
		}
		if len(cleanupResult.Images) > 0 {
			meta["images_removed"] = strings.Join(cleanupResult.Images, ",")
		}
	}
	if cleanupErr != "" {
		meta["cleanup_error"] = cleanupErr
	}
	if len(meta) == 0 {
		meta = nil
	}
	h.audit(r, audit.ActionStackDelete, name, meta)
	// If cleanup happened, surface the result so the UI can show a
	// richer toast ("removed 2 networks, 1 volume"). Otherwise keep the
	// legacy 204 contract.
	if cleanupResult != nil || cleanupErr != "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"cleanup":       cleanupResult,
			"cleanup_error": cleanupErr,
		})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// CleanupPreview lists project-scoped networks / volumes / images that
// would be removed if DeleteStack were called with the corresponding
// cleanup flags. Read-only; does not mutate.
func (h *Handlers) CleanupPreview(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if clusterID, ok := h.stackCluster(w, r, name); !ok {
		return
	} else if clusterID != "" {
		h.previewClusterDelete(w, r, name, clusterID)
		return
	}
	deployHostID, ok := h.deploymentHost(w, r, name)
	if !ok {
		return
	}
	hostID, err := h.recordedHost(r.Context(), name, deployHostID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	target, err := h.hostByID(hostID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "no host available")
		return
	}
	if !h.requireStackScope(w, r, rbac.PermStacksDelete, target.ID(), name) {
		return
	}
	plan, err := target.CleanupPreview(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusNotImplemented, err.Error())
		return
	}
	if plan == nil {
		plan = &compose.CleanupPlan{}
	}
	writeJSON(w, http.StatusOK, plan)
}

// DiscoverStacks lists compose projects running on the target host
// that don't have a corresponding stack directory on the server —
// candidates for adoption. See adopt.Service.Discover for the grouping
// logic.
func (h *Handlers) DiscoverStacks(w http.ResponseWriter, r *http.Request) {
	svc := h.adoptService()
	if svc == nil {
		writeError(w, http.StatusServiceUnavailable, "stacks or hosts not configured")
		return
	}
	hostID := r.URL.Query().Get("host")
	if host.IsAll(hostID) {
		// Hosts that don't answer contribute nothing, like the other
		// all-hosts lists; the reply stays a plain array.
		targets := h.filterHostsByScope(r, h.Hosts.PickAll(r.Context()))
		res := host.FanOut(r.Context(), targets, func(ctx context.Context, hh host.Host) ([]adopt.DiscoveredStack, error) {
			return svc.Discover(ctx, hh.ID())
		})
		list := res.Items
		slices.SortFunc(list, func(a, b adopt.DiscoveredStack) int {
			return cmp.Or(cmp.Compare(a.ProjectName, b.ProjectName), cmp.Compare(a.HostID, b.HostID))
		})
		writeJSON(w, http.StatusOK, h.filterDiscovered(r, list))
		return
	}
	if !h.requireHostAccess(w, r, hostID) {
		return
	}
	list, err := svc.Discover(r.Context(), hostID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, host.ErrAgentOffline) || errors.Is(err, host.ErrUnknownHost) {
			status = http.StatusServiceUnavailable
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, h.filterDiscovered(r, list))
}

// filterDiscovered keeps the projects the caller could adopt: the host
// check above is only a pre-filter, a stack scope reaches its own project,
// and a project running Dockmesh's own containers is for admins.
func (h *Handlers) filterDiscovered(r *http.Request, in []adopt.DiscoveredStack) []adopt.DiscoveredStack {
	if h.callerIsAdmin(r) {
		return in
	}
	unscoped := h.callerUnscoped(r)
	out := make([]adopt.DiscoveredStack, 0, len(in))
	for _, d := range in {
		if discoveredOwn(d) || (!unscoped && !h.allowedOn(r, h.stackScopeReq(d.HostID, d.ProjectName))) {
			continue
		}
		out = append(out, d)
	}
	return out
}

func discoveredOwn(d adopt.DiscoveredStack) bool {
	for _, s := range d.Services {
		if host.IsOwnContainer(d.HostID, container.Summary{ID: s.ContainerID, Image: s.Image}) {
			return true
		}
	}
	return false
}

// stackAdoptRequest mirrors the StackAdoptInput OpenAPI schema. Bundle
// arrives as a base64 string in JSON and is decoded before we hand it
// to the adopt service.
type stackAdoptRequest struct {
	Name             string   `json:"name"`
	HostID           string   `json:"host_id"`
	Compose          string   `json:"compose"`
	Env              string   `json:"env,omitempty"`
	Bundle           string   `json:"bundle,omitempty"` // base64-encoded tar.gz
	AcceptedWarnings []string `json:"accepted_warnings,omitempty"`
	// FromProject takes .env and the referenced files from the project
	// folder instead of the request.
	FromProject *adoptFromProject `json:"from_project,omitempty"`
}

// AdoptStack takes over management of a running compose project.
func (h *Handlers) AdoptStack(w http.ResponseWriter, r *http.Request) {
	svc := h.adoptService()
	if svc == nil {
		writeError(w, http.StatusServiceUnavailable, "stacks or hosts not configured")
		return
	}
	var req stackAdoptRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if req.Name == "" || req.Compose == "" {
		writeError(w, http.StatusBadRequest, "name and compose are required")
		return
	}
	fp := req.FromProject
	if fp != nil && (req.Env != "" || req.Bundle != "") {
		writeError(w, http.StatusBadRequest, "from_project can't be combined with env or bundle")
		return
	}
	if !h.stackAdoptAllowed(w, r, req.Name, req.HostID) {
		return
	}
	var fromProject *projectfiles.Project
	if fp != nil {
		p, err := svc.ReadProject(r.Context(), req.HostID, req.Name, fp.WithEnv, h.adoptRefusedDirs())
		if err == nil && p.Sum() != fp.Sum {
			err = adopt.ErrProjectChanged
		}
		if err != nil {
			writeAdoptProjectError(w, req.Name, err)
			return
		}
		fromProject = p
		if p.Env != nil {
			req.Env = string(p.Env.Content)
		}
	}
	adoptReq := adopt.AdoptRequest{
		Name:             req.Name,
		HostID:           req.HostID,
		Compose:          req.Compose,
		Env:              req.Env,
		AcceptedWarnings: req.AcceptedWarnings,
	}
	if req.Bundle != "" {
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.Bundle))
		if err != nil {
			writeError(w, http.StatusBadRequest, "bundle must be valid base64: "+err.Error())
			return
		}
		adoptReq.Bundle = data
	}
	details := map[string]string{}
	if fromProject != nil {
		adoptReq.Files = fromProject.Files
		names := make([]string, 0, len(fromProject.Files))
		for _, f := range fromProject.Files {
			names = append(names, f.Path)
		}
		details["project_dir"] = fromProject.Dir
		details["project_files"] = strings.Join(names, ",")
		details["project_env"] = strconv.FormatBool(fromProject.Env != nil)
	}
	if h.refuseOwnMountsAdopt(w, r, adoptReq) {
		return
	}
	result, err := svc.Adopt(r.Context(), adoptReq)
	if err != nil {
		writeAdoptError(w, err)
		return
	}
	// The user adopted the project with exactly these files, listed in the
	// preview and bound by its sum, so a first deploy doesn't ask again.
	// Files an agent sent were shown by name only and come from a host the
	// server doesn't trust as much as its own disk, so the first deploy
	// lists them for review.
	if fromProject != nil && result.HostID == "local" {
		for _, f := range fromProject.Files {
			if err := h.Stacks.RecordEnvFile(req.Name, f.Path, f.Content); err != nil {
				slog.Warn("record adopted project file", "stack", req.Name, "file", f.Path, "err", err)
			}
		}
	}
	if !h.recordNewStackTarget(w, r, req.Name, result.HostID) {
		return
	}
	details["host_id"] = result.HostID
	details["containers"] = fmt.Sprintf("%d", result.BoundContainers)
	h.audit(r, audit.ActionStackAdopt, req.Name, details)
	writeJSON(w, http.StatusCreated, result)
}

// refuseOwnMountsAdopt refuses a non-admin a project that mounts one of
// Dockmesh's own volumes, in the file or in its running containers.
func (h *Handlers) refuseOwnMountsAdopt(w http.ResponseWriter, r *http.Request, req adopt.AdoptRequest) bool {
	hostID := jobHostID(req.HostID)
	return h.refuseOwnMountsOfProject(w, r, hostID, req.Name) || h.refuseOwnMountsSave(w, r, req.Name, req.Compose, req.Env, hostID)
}

// adoptService wires an adopt.Service from the handler's existing
// stacks + hosts deps. Stateless, so building it per-request is cheap
// and avoids another field on the Handlers struct.
func (h *Handlers) adoptService() *adopt.Service {
	if h.Stacks == nil || h.Hosts == nil {
		return nil
	}
	return &adopt.Service{
		Hosts:  adopt.WrapRegistry(h.Hosts),
		Stacks: h.Stacks,
	}
}

// writeAdoptError maps adopt.Service errors to appropriate HTTP codes.
// Unrecognised errors fall through to 500 (via writeStackError which
// handles the common stack.Manager errors too).
func writeAdoptError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, adopt.ErrAlreadyManaged), errors.Is(err, agents.ErrWaitingForSetup):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, adopt.ErrNoRunning),
		errors.Is(err, adopt.ErrServicesMissing):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, adopt.ErrBundleTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, adopt.ErrBundleMalformed),
		errors.Is(err, adopt.ErrBundleUnsafe):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeStackError(w, err)
	}
}

func (h *Handlers) DeployStack(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	targetRelease, err := h.StackLocks.TryLock(stacklock.TargetKey(name), stacklock.OpDeploy)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer targetRelease()
	target, err := h.pickStackHost(r, name)
	if err != nil {
		writeStackTargetError(w, err)
		return
	}
	if h.refuseOtherHost(w, r, name, target) {
		return
	}
	if !h.requireHostAccess(w, r, target.ID()) {
		return
	}
	scopeReq := h.stackScopeReq(target.ID(), name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, scopeReq, "stack "+name)
		return
	}
	if h.refuseOwnProject(w, r, target.ID(), name) {
		return
	}
	release, ok := h.lockStack(w, r, target.ID(), name, stacklock.OpDeploy)
	if !ok {
		return
	}
	defer release()
	if h.refuseMigrating(w, r, name) {
		return
	}
	snap, ok := h.checkStackWith(w, r, target, name, r.URL.Query().Get("environment"))
	if !ok {
		return
	}

	// Dependency resolution. For any declared prerequisite
	// stack whose containers aren't already running, deploy it first
	// on the same target host. Walks the full transitive graph in
	// topo order so a deep chain (api -> postgres -> consul) deploys
	// bottom-up.
	//
	// Policy: all prerequisites land on the current target host. We
	// don't try to honour each dep's own preferred host. Operators with
	// specific placements can deploy deps manually first.
	var prereqs []*stacks.Snapshot
	if h.Dependencies != nil {
		order, terr := h.Dependencies.TopoOrder(r.Context(), name)
		if terr != nil {
			if errors.Is(terr, stacks.ErrDependencyCycle) {
				writeError(w, http.StatusUnprocessableEntity, terr.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "resolve dependencies: "+terr.Error())
			return
		}
		// Last element is name itself; everything before is a prerequisite.
		for _, depName := range order[:len(order)-1] {
			if cur := h.stackRes(r, depName); cur.ClusterID != "" {
				writeJSON(w, http.StatusConflict, map[string]string{
					"error": "Dependencies must deploy to the same target. " + depName + " runs on a Swarm cluster.",
					"code":  "dependency_other_target",
				})
				return
			}
			satisfied, sErr := h.stackRunning(r.Context(), target, depName)
			if sErr != nil {
				// Logging is enough — a status read failing on a dep
				// shouldn't abort a deploy the operator explicitly asked for.
				slog.Warn("dependency status check", "stack", depName, "err", sErr)
			}
			if satisfied {
				continue
			}
			// A dependency deployed on another host would move here with
			// its .env; only deploy it where it already runs or where it
			// isn't deployed yet, and only with deploy rights on it there.
			cur := h.stackRes(r, depName)
			if cur.HostID != "" && cur.HostID != target.ID() {
				writeError(w, http.StatusConflict, "dependency "+depName+" runs on another host; deploy it there first")
				return
			}
			depScope := h.stackScopeReq(target.ID(), depName)
			if !h.allowedOn(r, depScope) || !h.allowedOn(r, cur) {
				h.writeScopeDenied(w, r, rbac.PermStacksDeploy, depScope, "dependency stack "+depName)
				return
			}
			if h.refuseOwnProject(w, r, target.ID(), depName) {
				return
			}
			if !h.Stacks.Has(depName) {
				// Operator declared a dep on a stack that isn't on disk yet.
				// Don't block the main deploy for a mis-declared edge;
				// surface it clearly instead.
				writeError(w, http.StatusFailedDependency,
					"dependency "+depName+" is declared but missing on disk")
				return
			}
			depSnap, ok := h.checkStack(w, r, target, depName)
			if !ok {
				return
			}
			prereqs = append(prereqs, depSnap)
		}
	}

	detail := snap.Detail
	// Resolve environment override. Query param wins; falls
	// back to .dockmesh.meta.json's active_environment; falls back to
	// no override. The empty-string fallback makes this a no-op for
	// stacks that don't use the overlay pattern at all.
	composeYAML := detail.Compose
	mergedEnv, err := h.mergeGlobalEnv(r.Context(), detail.Env)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	envOverride, mergedYAML, envErr := h.resolveEnvOverride(r, target, snap, mergedEnv)
	if errors.Is(envErr, stacks.ErrModifiedOutside) {
		writeStackError(w, envErr)
		return
	}
	if envErr != nil {
		writeError(w, http.StatusUnprocessableEntity, envErr.Error())
		return
	}
	if !h.checkChanged(w, r, snap) {
		return
	}
	if mergedYAML != "" {
		composeYAML = mergedYAML
	}
	if h.refuseOwnMountsDeploy(w, r.WithContext(deploy.WithSnapshotFiles(r.Context(), snap)), target, name, composeYAML, mergedEnv) {
		return
	}
	for _, dep := range prereqs {
		depEnv, err := h.mergeGlobalEnv(r.Context(), dep.Detail.Env)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if h.refuseOwnMountsDeploy(w, r.WithContext(deploy.WithSnapshotFiles(r.Context(), dep)), target, dep.Name, dep.Detail.Compose, depEnv) {
			return
		}
	}
	nowApplied, ok := h.confirmNowAppliedWithDeps(w, r.WithContext(deploy.WithSnapshotFiles(r.Context(), snap)), target, name, composeYAML, mergedEnv, prereqs)
	if !ok {
		return
	}

	var depsDeployed []string
	for _, dep := range prereqs {
		if err := h.deployStackOnce(r, target, dep); err != nil {
			if writeMigrationConflict(w, err) {
				return
			}
			writeError(w, http.StatusFailedDependency,
				"deploy dependency "+dep.Name+": "+err.Error())
			return
		}
		depsDeployed = append(depsDeployed, dep.Name)
	}

	if !h.confirmStack(w, r, snap) {
		return
	}

	h.clearGitPending(r.Context(), name)
	ctx := r.Context()
	if recreate := r.URL.Query().Get("recreate"); recreate == "1" || recreate == "true" {
		ctx = compose.WithRecreate(ctx)
	}
	res, err := target.DeployStack(deploy.WithSnapshotFiles(ctx, snap), name, composeYAML, mergedEnv)
	if err != nil {
		writeError(w, deployErrorStatus(err), friendlyDeployError(err))
		return
	}
	if err := h.Stacks.RecordOverride(name, envOverride); err != nil {
		slog.Warn("record deployed environment override", "stack", name, "err", err)
	}
	// Record the deployment association (P.7).
	if h.Deployments != nil {
		if err := h.Deployments.Set(r.Context(), name, target.ID(), "deployed"); err != nil {
			slog.Warn("set stack deployment", "stack", name, "host", target.ID(), "err", err)
		}
	}
	// Deploy history (P.12.6) — snapshot compose + resolved images per
	// service so operators can roll back to this exact point. Env is
	// deliberately not captured so secrets stay under the at-rest age
	// encryption the stacks manager owns.
	if h.DeployHistory != nil {
		services := make([]stacks.DeployHistoryService, 0, len(res.Services))
		for _, s := range res.Services {
			services = append(services, stacks.DeployHistoryService{Service: s.Name, Image: s.Image})
		}
		// The merged compose has the .env values filled in, so history
		// keeps the base file and the override name.
		note := ""
		if envOverride != "" {
			note = "env: " + envOverride
		}
		if _, err := h.DeployHistory.RecordEnvironment(r.Context(), name, target.ID(), detail.Compose, envOverride, note, middleware.UserID(r.Context()), services); err != nil {
			slog.Warn("record deploy history", "stack", name, "err", err)
		}
	}
	// Compose-file mirroring (P.7): push canonical files to the agent
	// so it retains a local copy for disaster recovery. Fire-and-forget
	// — a sync failure must not block the deploy response.
	h.syncStackToAgent(r.Context(), target.ID(), name, detail.Compose, detail.Env)
	h.audit(r, audit.ActionStackDeploy, name, map[string]any{
		"services":      len(res.Services),
		"host":          target.ID(),
		"deps_deployed": depsDeployed,
		"now_applied":   nowAppliedKeys(nowApplied),
	})
	out := map[string]any{
		"stack":    res.Stack,
		"services": res.Services,
		"networks": res.Networks,
		"volumes":  res.Volumes,
	}
	if len(depsDeployed) > 0 {
		out["dependencies_deployed"] = depsDeployed
	}
	if len(res.ReplicasIgnored) > 0 {
		out["replicas_ignored"] = res.ReplicasIgnored
	}
	if res.StackFiles != nil {
		out["stack_files"] = res.StackFiles
	}
	if len(res.Warnings) > 0 {
		out["warnings"] = res.Warnings
	}
	if len(res.ComposeWarnings) > 0 {
		out["compose_warnings"] = res.ComposeWarnings
	}
	writeJSON(w, http.StatusOK, out)
}

// checkStack refuses stack files changed outside Dockmesh unless the
// request confirms them with the confirm_token of the 409; confirmStack records the
// confirmation. A caller that builds containers from the files must use
// the returned ones, not a later read of the directory.
func (h *Handlers) checkStack(w http.ResponseWriter, r *http.Request, target host.Host, name string) (*stacks.Snapshot, bool) {
	return h.checkStackWith(w, r, target, name, "")
}

// checkStackWith is checkStack for a deploy with the override env. Its
// files are read too and listed in the same answer, so a confirmation
// covers only what was shown.
func (h *Handlers) checkStackWith(w http.ResponseWriter, r *http.Request, target host.Host, name, env string) (*stacks.Snapshot, bool) {
	ctx := host.WithEngine(r.Context(), target)
	snap, err := h.hostSnapshot(ctx, name)
	if err != nil {
		writeStackError(w, err)
		return nil, false
	}
	if env != "" && env != snap.ActiveOverride {
		overlay, err := h.Stacks.OverrideContent(snap, env)
		if err == nil && overlay != nil {
			err = deploy.AddReferencedFiles(ctx, h.globalVars(), h.Stacks, snap, []byte(snap.Detail.Compose), env, overlay)
		}
		if err != nil && !errors.Is(err, stacks.ErrModifiedOutside) {
			writeStackError(w, err)
			return nil, false
		}
	}
	return snap, h.checkChanged(w, r, snap)
}

// hostSnapshot is the stack's snapshot with the other files of the stack
// folder a host deploy reads; deploy.WithSnapshotFiles hands them on. ctx
// carries the host's engine, which decides whether COMPOSE_PROFILES counts.
func (h *Handlers) hostSnapshot(ctx context.Context, name string) (*stacks.Snapshot, error) {
	snap, err := h.Stacks.Snapshot(name)
	if err != nil {
		return nil, err
	}
	return snap, deploy.AddReferencedFiles(ctx, h.globalVars(), h.Stacks, snap, []byte(snap.Detail.Compose), snap.ActiveOverride, snap.OverrideFile)
}

// globalVars lists the global variables, nil without a store.
func (h *Handlers) globalVars() deploy.GlobalVars {
	if h.GlobalEnv == nil {
		return nil
	}
	return h.GlobalEnv.List
}

// checkChanged answers 409 when snap has outside changes the request
// doesn't confirm. A confirmation is the confirm_token of the 409 that
// listed them; a request that touches several stacks repeats
// confirm_external once per stack.
func (h *Handlers) checkChanged(w http.ResponseWriter, r *http.Request, snap *stacks.Snapshot) bool {
	token := snap.ChangeToken()
	if token == "" || slices.Contains(r.URL.Query()["confirm_external"], token) {
		return true
	}
	writeJSON(w, http.StatusConflict, map[string]any{
		"error":         stacks.ErrModifiedOutside.Error(),
		"code":          "modified_outside",
		"stack":         snap.Name,
		"files":         snap.Changed,
		"links":         nonNil(snap.ChangedLinks()),
		"confirm_token": token,
	})
	return false
}

// confirmation is the outside changes of snap the request confirmed, nil
// when there are none.
func (h *Handlers) confirmation(r *http.Request, snap *stacks.Snapshot) *stacks.Confirmation {
	if len(snap.Changed) == 0 {
		return nil
	}
	return &stacks.Confirmation{Snap: snap, Accept: func(ctx context.Context) error {
		if err := h.Stacks.AcceptSnapshot(ctx, snap); err != nil {
			return err
		}
		h.audit(r.WithContext(ctx), "stack.accept_external_changes", snap.Name, map[string]any{"files": snap.Changed})
		return nil
	}}
}

// withConfirmation is ctx carrying the confirmation of snap's outside
// changes, for hosts that record it right before they write.
func (h *Handlers) withConfirmation(ctx context.Context, r *http.Request, snap *stacks.Snapshot) context.Context {
	if c := h.confirmation(r, snap); c != nil {
		return stacks.WithConfirmation(ctx, c)
	}
	return ctx
}

// confirmStack records the outside changes of snap the request confirmed
// as reviewed.
func (h *Handlers) confirmStack(w http.ResponseWriter, r *http.Request, snap *stacks.Snapshot) bool {
	c := h.confirmation(r, snap)
	if c == nil {
		return true
	}
	if err := c.Accept(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	return true
}

// confirmNowApplied refuses a deploy that takes over containers of the
// classic engine until the caller confirmed the settings the compose
// engine starts to apply (?settings_confirmed=<settings_token>). It returns them for the
// audit entry.
func (h *Handlers) confirmNowApplied(w http.ResponseWriter, r *http.Request, target host.Host, name, composeYAML, env string) ([]compose.KeyWarning, bool) {
	applied, err := host.NowApplied(r.Context(), target, name, composeYAML, env)
	if err != nil {
		writeNowAppliedError(w, name, err)
		return nil, false
	}
	return applied, nowAppliedConfirmed(w, r, deployScope(target, name, composeYAML, env), applied)
}

// writeNowAppliedError answers a failed settings check like the deploy
// would have failed: 503 while the host's Docker or agent can't be
// reached, so a client retrying "docker daemon unavailable" after a
// daemon restart retries here too.
func writeNowAppliedError(w http.ResponseWriter, name string, err error) {
	slog.Warn("settings a deploy starts to apply", "stack", name, "err", err)
	switch {
	case errors.Is(err, host.ErrNoDocker), client.IsErrConnectionFailed(err):
		writeError(w, http.StatusServiceUnavailable, host.ErrNoDocker.Error())
	case errors.Is(err, host.ErrAgentOffline):
		writeError(w, http.StatusServiceUnavailable, host.ErrAgentOffline.Error())
	default:
		writeError(w, http.StatusBadGateway, "could not check which settings the deploy starts to apply")
	}
}

// deployScope names what a deploy of name on target runs, for a settings
// token: the same list for another stack, host or content is another
// confirmation.
func deployScope(target host.Host, name, composeYAML, env string) []string {
	c := sha256.Sum256([]byte(composeYAML))
	e := sha256.Sum256([]byte(env))
	return []string{target.ID(), name, hex.EncodeToString(c[:]), hex.EncodeToString(e[:])}
}

// confirmNowAppliedWithDeps is confirmNowApplied for a deploy that also
// deploys prereqs first; their settings are named "<stack>/<service>".
func (h *Handlers) confirmNowAppliedWithDeps(w http.ResponseWriter, r *http.Request, target host.Host, name, composeYAML, env string, prereqs []*stacks.Snapshot) ([]compose.KeyWarning, bool) {
	applied, err := host.NowApplied(r.Context(), target, name, composeYAML, env)
	scope := deployScope(target, name, composeYAML, env)
	for _, dep := range prereqs {
		if err != nil {
			break
		}
		var depEnv string
		if depEnv, err = h.mergeGlobalEnv(r.Context(), dep.Detail.Env); err != nil {
			break
		}
		scope = append(scope, deployScope(target, dep.Name, dep.Detail.Compose, depEnv)...)
		var depApplied []compose.KeyWarning
		if depApplied, err = host.NowApplied(deploy.WithSnapshotFiles(r.Context(), dep), target, dep.Name, dep.Detail.Compose, depEnv); err != nil {
			break
		}
		for _, w := range depApplied {
			w.Service = strings.TrimSuffix(dep.Name+"/"+w.Service, "/")
			applied = append(applied, w)
		}
	}
	if err != nil {
		writeNowAppliedError(w, name, err)
		return nil, false
	}
	return applied, nowAppliedConfirmed(w, r, scope, applied)
}

// nowAppliedConfirmed answers 409 with the settings unless there are none
// or the request confirmed them with the settings_token of the 409 that
// listed exactly these for the same deploy (scope).
func nowAppliedConfirmed(w http.ResponseWriter, r *http.Request, scope []string, applied []compose.KeyWarning) bool {
	if len(applied) == 0 {
		return true
	}
	token := settingsToken(scope, applied)
	if r.URL.Query().Get("settings_confirmed") == token {
		return true
	}
	writeJSON(w, http.StatusConflict, map[string]any{
		"code":           "settings_now_apply",
		"error":          "the compose engine applies settings the classic engine ignored; review them and confirm the deploy",
		"settings":       applied,
		"settings_token": token,
	})
	return false
}

// settingsToken names a list of settings of a deploy, independent of the
// list's order.
func settingsToken(scope []string, applied []compose.KeyWarning) string {
	sorted := slices.SortedFunc(slices.Values(applied), func(a, b compose.KeyWarning) int {
		return cmp.Or(cmp.Compare(a.Service, b.Service), cmp.Compare(a.Key, b.Key), cmp.Compare(a.Message, b.Message))
	})
	parts := append([]string{"settings", strconv.Itoa(len(scope))}, scope...)
	for _, w := range sorted {
		parts = append(parts, w.Service, w.Key, w.Message)
	}
	return stacks.ConfirmToken(parts...)
}

func nowAppliedKeys(ws []compose.KeyWarning) []string {
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		out = append(out, strings.TrimPrefix(w.Service+" "+w.Key, " "))
	}
	return out
}

// deployErrorStatus classifies a deploy failure into the right HTTP
// status so operators don't see a blanket 500 for problems they can
// fix (port in use, image pull auth, compose syntax). "Unknown" errors
// stay 500 because that's where server-side stack traces belong.
func deployErrorStatus(err error) int {
	if err == nil {
		return http.StatusInternalServerError
	}
	if errors.Is(err, agents.ErrWaitingForSetup) {
		return http.StatusConflict
	}
	var tooLarge *stackfiles.TooLargeError
	if errors.As(err, &tooLarge) {
		return http.StatusUnprocessableEntity
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, compose.ErrDependencyNotReady.Error()):
		return http.StatusConflict
	case strings.Contains(msg, "port is already allocated"),
		strings.Contains(msg, "address already in use"),
		strings.Contains(msg, "bind: permission denied"),
		strings.Contains(msg, "no such image"),
		strings.Contains(msg, "manifest unknown"),
		strings.Contains(msg, "pull access denied"),
		strings.Contains(msg, "unauthorized"),
		strings.Contains(msg, "yaml:"),
		strings.Contains(msg, "invalid compose"),
		strings.Contains(msg, compose.ErrNotDeployable.Error()),
		strings.Contains(msg, "load project:"),
		strings.Contains(msg, "is reserved for dockmesh"),
		strings.Contains(msg, "compose file reference refused"),
		strings.Contains(msg, "upgrade the agent from the hosts page"):
		return http.StatusUnprocessableEntity
	}
	return http.StatusInternalServerError
}

// friendlyDeployError translates gnarly docker / compose error strings
// into something a UI can display without making operators grep through
// an opaque stack trace. Falls back to the raw error when we have no
// friendlier mapping, so nothing is hidden — it's still diagnosable.
func friendlyDeployError(err error) string {
	raw := err.Error()
	lc := strings.ToLower(raw)
	switch {
	case strings.Contains(lc, "port is already allocated") ||
		strings.Contains(lc, "address already in use"):
		return "port already in use on the target host — pick a different host port (see compose.yaml ports:) or stop whatever is bound to it"
	case strings.Contains(lc, "pull access denied") || strings.Contains(lc, "manifest unknown"):
		return "could not pull image — check the tag exists and, for private registries, that credentials are configured: " + raw
	case strings.Contains(lc, "unauthorized"):
		return "registry authentication failed — configure credentials under Settings → Registries: " + raw
	case strings.Contains(lc, "compose file reference refused"):
		return raw
	case strings.Contains(lc, "yaml:") || strings.Contains(lc, "invalid compose"):
		return "compose file could not be parsed: " + raw
	}
	return raw
}

// stackRunning reports whether every container of the stack on the host
// runs or finished as intended. A stack without containers is not running.
func (h *Handlers) stackRunning(ctx context.Context, target interface {
	StackStatus(context.Context, string) ([]compose.StatusEntry, error)
}, stackName string) (bool, error) {
	status, err := target.StackStatus(ctx, stackName)
	if err != nil {
		return false, err
	}
	return compose.Settled(status), nil
}

// deployStackOnce is the single-stack slice of DeployStack, factored
// out so the dependency-resolution path can reuse it without the
// audit / history / sync side-effects for every transitive dep (those
// still run via a direct DeployStack call later if the operator
// deploys the dep explicitly). Dependency-driven deploys get one
// audit entry at the end under the main stack, not one per dep.
var errDependencyMoved = errors.New("the dependency was deployed to another target meanwhile")

func (h *Handlers) deployStackOnce(r *http.Request, target host.Host, snap *stacks.Snapshot) error {
	name, detail := snap.Name, snap.Detail
	targetRelease, err := h.StackLocks.TryLock(stacklock.TargetKey(name), stacklock.OpDependency)
	if err != nil {
		return err
	}
	defer targetRelease()
	release, err := h.StackLocks.TryLockAfterCleanup(r.Context(), stacklock.HostKey(target.ID(), name), stacklock.OpDependency)
	if err != nil {
		return err
	}
	defer release()
	if h.Deployments != nil {
		d, err := h.Deployments.Get(r.Context(), name)
		if err != nil {
			return err
		}
		if d != nil && d.TargetID != "" && (d.TargetKind != stacks.TargetHost || d.TargetID != target.ID()) {
			return errDependencyMoved
		}
	}
	if h.Migrations != nil {
		if active, err := h.Migrations.Store().HasActive(r.Context(), name); err != nil {
			return err
		} else if active {
			return migration.ErrMigrationActive
		}
	}
	mergedEnv, err := h.mergeGlobalEnv(r.Context(), detail.Env)
	if err != nil {
		return err
	}
	if c := h.confirmation(r, snap); c != nil {
		if err := c.Accept(r.Context()); err != nil {
			return err
		}
	}
	h.clearGitPending(r.Context(), name)
	res, err := target.DeployStack(deploy.WithSnapshotFiles(r.Context(), snap), name, detail.Compose, mergedEnv)
	if err != nil {
		return err
	}
	if h.Deployments != nil {
		if err := h.Deployments.Set(r.Context(), name, target.ID(), "deployed"); err != nil {
			slog.Warn("set stack deployment", "stack", name, "host", target.ID(), "err", err)
		}
	}
	if h.DeployHistory != nil {
		services := make([]stacks.DeployHistoryService, 0, len(res.Services))
		for _, s := range res.Services {
			services = append(services, stacks.DeployHistoryService{Service: s.Name, Image: s.Image})
		}
		if _, err := h.DeployHistory.Record(r.Context(), name, target.ID(), detail.Compose,
			"auto-deployed as dependency", middleware.UserID(r.Context()), services); err != nil {
			slog.Warn("record deploy history", "stack", name, "err", err)
		}
	}
	h.syncStackToAgent(r.Context(), target.ID(), name, detail.Compose, detail.Env)
	return nil
}

func (h *Handlers) StopStack(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	targetRelease, err := h.StackLocks.TryLock(stacklock.TargetKey(name), stacklock.OpStop)
	if err != nil {
		writeStackBusy(w, err)
		return
	}
	defer targetRelease()
	target, err := h.pickStackHost(r, name)
	if err != nil {
		writeStackTargetError(w, err)
		return
	}
	if h.refuseOtherHost(w, r, name, target) {
		return
	}
	if !h.requireHostAccess(w, r, target.ID()) {
		return
	}
	scopeReq := h.stackScopeReq(target.ID(), name)
	if !h.allowedOn(r, scopeReq) {
		h.writeScopeDenied(w, r, rbac.PermStacksDeploy, scopeReq, "stack "+name)
		return
	}
	if h.refuseOwnProject(w, r, target.ID(), name) {
		return
	}
	release, ok := h.guardStackOn(w, r, target.ID(), name, stacklock.OpStop)
	if !ok {
		return
	}
	defer release()
	// Dependents check (same policy as DeleteStack). Stopping a base
	// stack that living dependents need is a foot-gun; 409 unless forced.
	if h.Dependencies != nil && r.URL.Query().Get("force") != "true" {
		if deps, err := h.Dependencies.Dependents(r.Context(), name); err == nil && len(deps) > 0 {
			h.dependentsConflict(w, r, "stack has live dependents", deps, "Stopping it will likely break them. Re-send with ?force=true to stop anyway.")
			return
		}
	}
	tracked, err := h.stackTracked(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !tracked {
		// A compose project Dockmesh doesn't manage has neither, but its
		// containers can still be stopped.
		status, err := target.StackStatus(r.Context(), name)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if len(status) == 0 {
			writeStackError(w, stacks.ErrNotFound)
			return
		}
	}
	if err := target.StopStack(r.Context(), name); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Mark as stopped but keep the row so we remember which host it was on.
	// The project may have been adopted while its containers stopped.
	if !tracked {
		if tracked, err = h.stackTracked(r.Context(), name); err != nil {
			slog.Warn("look for the stopped stack", "stack", name, "err", err)
		}
	}
	if tracked && h.Deployments != nil {
		if err := h.Deployments.Set(r.Context(), name, target.ID(), "stopped"); err != nil {
			slog.Warn("set stack deployment stopped", "stack", name, "err", err)
		}
	}
	h.audit(r, audit.ActionStackStop, name, map[string]string{"host": target.ID()})
	w.WriteHeader(http.StatusNoContent)
}

// stackTracked reports whether Dockmesh has files or a deployment record
// of the stack.
func (h *Handlers) stackTracked(ctx context.Context, name string) (bool, error) {
	if h.Stacks.DirExists(name) {
		return true, nil
	}
	if h.Deployments == nil {
		return false, nil
	}
	d, err := h.Deployments.Get(ctx, name)
	return d != nil, err
}

func (h *Handlers) StackStatus(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	target, err := h.pickStackHost(r, name)
	if err != nil {
		// A stack created for an offline host but never deployed runs
		// nowhere; that is an empty status, not an outage.
		if h.Deployments != nil {
			if d, gerr := h.Deployments.Get(r.Context(), name); gerr == nil && (d == nil || d.TargetID == "") {
				writeJSON(w, http.StatusOK, []any{})
				return
			}
		}
		writeStackTargetError(w, err)
		return
	}
	// A stack that was never deployed runs nowhere. StackScope lets this
	// probe through for it, so a caller limited to other hosts gets the
	// empty status instead of a 403 for the default host.
	if h.Deployments != nil && !h.hostVisible(r, target.ID()) {
		if d, err := h.Deployments.Get(r.Context(), name); err == nil && (d == nil || d.TargetID == "") {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
	}
	if !h.requireStackScope(w, r, rbac.PermStacksView, target.ID(), name) {
		return
	}
	status, err := target.StackStatus(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, status)
}

// syncStackToAgent pushes the compose+env to the agent for local
// caching. No-op for local or when agent is unavailable.
func (h *Handlers) syncStackToAgent(ctx context.Context, hostID, name, compose, env string) {
	if hostID == "" || hostID == "local" || h.Agents == nil {
		return
	}
	ag := h.Agents.GetConnected(hostID)
	if ag == nil {
		return
	}
	// Read optional .dockmesh.meta.json from the stack dir.
	var meta string
	if dir, err := h.Stacks.Dir(name); err == nil {
		if b, err := stacks.ReadStackFile(filepath.Join(dir, stacks.MetaFileName)); err == nil {
			meta = string(b)
		}
	}
	req := agents.StackSyncReq{Name: name, Compose: compose, Meta: meta}
	if !ag.Hello.Has(agents.CapNoEnvMirror) {
		req.Env = env
	}
	ctx, cancel := mirrorContext(ctx)
	go func() {
		defer cancel()
		res, err := ag.Request(ctx, agents.Frame{
			Type:    agents.FrameReqStackSync,
			Payload: mustJSON(req),
		})
		if err != nil {
			slog.Warn("stack sync to agent", "stack", name, "agent", hostID, "err", err)
			return
		}
		h.Stacks.ReportReplacedLinks(ctx, name, agentReplacedLinks(ag.Name, res.Data))
	}()
}

// maxAgentLinks is how many files a stack sync writes.
const maxAgentLinks = 2

// agentReplacedLinks reads the links an agent replaced in its copy of a
// stack, with the host's name in the file. What an agent sends is checked:
// only the names of the files a sync writes are taken over.
func agentReplacedLinks(agentName string, raw json.RawMessage) []safepath.Replaced {
	var res agents.StackSyncRes
	if json.Unmarshal(raw, &res) != nil || len(res.ReplacedLinks) > maxAgentLinks {
		return nil
	}
	var out []safepath.Replaced
	for _, l := range res.ReplacedLinks {
		if l.File != "compose.yaml" && l.File != stacks.MetaFileName {
			continue
		}
		out = append(out, safepath.Replaced{File: l.File + " (" + agentName + ")", Target: safepath.Printable(l.Target)})
	}
	return out
}

// agentMirrorTimeout bounds a background stack sync on an agent.
const agentMirrorTimeout = 2 * time.Minute

// agentDeleteTimeout bounds a background stack delete on an agent, which
// may have to empty a large data directory through a helper container.
const agentDeleteTimeout = 30 * time.Minute

// mirrorContext detaches a background agent call from the request that
// started it: the handler returns before the call ends, which would
// cancel the request context and abort the call.
func mirrorContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), agentMirrorTimeout)
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// composeDeclaresVolumes is a cheap pre-parse check for a top-level
// `volumes:` key in a compose YAML. We don't need the full parser for
// the list-page summary indicator — a line-scan that ignores indented
// children + comments catches the common case. Misses creative
// formatting (multi-doc YAML, etc.) but the worst that happens is the
// indicator doesn't render — never a wrong-positive.
func composeDeclaresVolumes(compose string) bool {
	for _, line := range strings.Split(compose, "\n") {
		// Skip comments + blanks.
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// Top-level keys have no leading whitespace.
		if line != trimmed {
			continue
		}
		if strings.HasPrefix(line, "volumes:") {
			return true
		}
	}
	return false
}

func writeStackError(w http.ResponseWriter, err error) {
	var held *stacks.LinkError
	switch {
	case errors.As(err, &held):
		writeLinksHeld(w, held)
	case errors.Is(err, stacks.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, stacks.ErrExists):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, stacks.ErrInvalidName),
		errors.Is(err, stacks.ErrReserved),
		errors.Is(err, stacks.ErrPathEscape),
		errors.Is(err, compose.ErrFileLimit):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}
