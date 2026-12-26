package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/safepath"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// Dockmesh's own containers are the server (when it runs in a
// container), the reverse proxy, agents and short-lived helpers. They
// hold the secret key, the database, the proxy's TLS keys and agent
// certificates, and stopping one takes Dockmesh down, so only admins act
// on them and nobody reads their files through the file browser.

// isOwnContainer reports whether info is one of Dockmesh's own containers
// on hostID.
func isOwnContainer(hostID string, info *container.InspectResponse) bool {
	if info == nil {
		return false
	}
	c := container.Summary{ID: info.ID}
	if info.Config != nil {
		c.Image, c.Labels = info.Config.Image, info.Config.Labels
	}
	return host.IsOwnContainer(hostID, c)
}

// projectHasOwnContainer reports whether the compose project on hostID
// runs one of Dockmesh's own containers, as the shipped compose file does
// for the server. Stopping, scaling or redeploying such a project stops
// Dockmesh itself. A host whose containers can't be listed counts as one,
// except a host that can't be resolved or has no Docker, which the action
// can't reach either.
func (h *Handlers) projectHasOwnContainer(ctx context.Context, hostID, project string) bool {
	if hostID == "" {
		hostID = "local"
	}
	target, err := h.hostByID(hostID)
	if err != nil {
		return false
	}
	cs, err := target.ListContainers(ctx, true)
	if errors.Is(err, host.ErrNoDocker) {
		return false
	}
	if err != nil {
		return true
	}
	for _, c := range cs {
		if c.Labels["com.docker.compose.project"] == project && host.IsOwnContainer(hostID, c) {
			return true
		}
	}
	return false
}

// refuseOwnProject answers 403 when a non-admin's action on hostID reaches
// a compose project that runs Dockmesh's own containers. StackScope checks
// only the host a stack is recorded on, not one the request names.
func (h *Handlers) refuseOwnProject(w http.ResponseWriter, r *http.Request, hostID, name string) bool {
	if h.callerIsAdmin(r) || !h.projectHasOwnContainer(r.Context(), hostID, name) {
		return false
	}
	h.denyPerm(w, r, rbac.PermSystemUpdate, "only an admin can change a stack that runs Dockmesh's own containers")
	return true
}

// ownContainerGuarded lists what non-admins may not do to an own
// container. Files are refused for everyone.
func ownContainerGuarded(perm rbac.Perm) bool {
	switch perm {
	case rbac.PermContainersUpdate, rbac.PermContainersDelete, rbac.PermContainersExec,
		rbac.PermContainersUpgrade, rbac.PermContainersFiles:
		return true
	}
	return false
}

// inspectOwn inspects containerID on hostID and reports whether it is an
// own container, with its mounts. A host that can't be resolved or has no
// Docker is not an error here: the action itself can't reach it either and
// reports why.
func (h *Handlers) inspectOwn(ctx context.Context, hostID, containerID string) (bool, []container.MountPoint, error) {
	target, err := h.hostByID(hostID)
	if err != nil {
		return false, nil, nil //nolint:nilerr // see above
	}
	info, err := target.InspectContainer(ctx, containerID)
	if errors.Is(err, host.ErrNoDocker) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	return isOwnContainer(hostID, &info), info.Mounts, nil
}

// requireNotOwnContainer writes 403 and returns false when perm acts on
// one of Dockmesh's own containers and the caller may not. Files and
// commands of a container that mounts one of Dockmesh's own volumes are
// for admins too. A container that can't be inspected is refused to
// non-admins, so a timeout doesn't let a retry through.
func (h *Handlers) requireNotOwnContainer(w http.ResponseWriter, r *http.Request, perm rbac.Perm, hostID, containerID string) bool {
	if !ownContainerGuarded(perm) {
		return true
	}
	own, mounts, err := h.inspectOwn(r.Context(), hostID, containerID)
	if err != nil {
		if perm != rbac.PermContainersFiles && h.callerIsAdmin(r) {
			return true
		}
		writeError(w, http.StatusNotFound, "container not found or not reachable")
		return false
	}
	if own && perm == rbac.PermContainersFiles {
		writeError(w, http.StatusForbidden, "the file browser is not available for Dockmesh's own containers")
		return false
	}
	if h.callerIsAdmin(r) {
		return true
	}
	if own {
		h.denyPerm(w, r, rbac.PermSystemUpdate, "only an admin can change or open a shell in Dockmesh's own containers")
		return false
	}
	if len(mounts) == 0 || perm != rbac.PermContainersFiles && perm != rbac.PermContainersExec {
		return true
	}
	set, err := h.newOwnVolumeCheck().on(r.Context(), hostID)
	if names := set.OfMounts(mounts); len(names) > 0 {
		h.denyPerm(w, r, rbac.PermSystemUpdate, "this container mounts "+volumeList(names)+", which Dockmesh itself uses; only an admin can access its files or run commands in it")
		return false
	}
	return h.allowOwnVolume(w, r, false, err)
}

// ownVolumeCheck answers for one request which volumes are Dockmesh's own.
// It lists the containers of each host once.
type ownVolumeCheck struct {
	h    *Handlers
	sets map[string]host.OwnVolumes
}

func (h *Handlers) newOwnVolumeCheck() *ownVolumeCheck {
	return &ownVolumeCheck{h: h, sets: map[string]host.OwnVolumes{}}
}

func (c *ownVolumeCheck) on(ctx context.Context, hostID string) (host.OwnVolumes, error) {
	hostID = jobHostID(hostID)
	if set, ok := c.sets[hostID]; ok {
		return set, nil
	}
	list := c.h.listOwnVolumes
	if c.h.ownVolumeSets != nil {
		list = c.h.ownVolumeSets
	}
	set, err := list(ctx, hostID)
	if err == nil {
		c.sets[hostID] = set
	}
	return set, err
}

func (h *Handlers) listOwnVolumes(ctx context.Context, hostID string) (host.OwnVolumes, error) {
	target, err := h.hostByID(hostID)
	if err != nil {
		return host.OwnVolumes{}, err
	}
	return host.ListOwnVolumes(ctx, target)
}

// holds reports whether the volume name on hostID is one of Dockmesh's own.
func (c *ownVolumeCheck) holds(ctx context.Context, hostID, name string) (bool, error) {
	if (host.OwnVolumes{}).Has(name) {
		return true, nil
	}
	set, err := c.on(ctx, hostID)
	return set.Has(name), err
}

// anyOwn reports whether one of the sources a job on hostID or clusterID
// backs up holds Dockmesh's own data.
func (c *ownVolumeCheck) anyOwn(ctx context.Context, hostID, clusterID string, sources []backup.Source) (bool, error) {
	for _, src := range sources {
		if src.Type == "volume" && (host.OwnVolumes{}).Has(src.Name) {
			return true, nil
		}
	}
	if clusterID != "" {
		plan, err := c.h.planCluster(ctx, backup.JobInput{ClusterID: clusterID, Sources: sources})
		if err != nil {
			return false, err
		}
		for _, v := range plan.Volumes {
			for _, cp := range v.Copies {
				if own, err := c.holds(ctx, cp.HostID, v.Name); own || err != nil {
					return own, err
				}
			}
		}
		return false, nil
	}
	for _, src := range sources {
		names := []string{src.Name}
		if src.Type == "stack" {
			set, err := c.on(ctx, hostID)
			if err != nil || set.Project(src.Name) {
				return err == nil, err
			}
			if names, err = c.h.Backups.StackVolumes(ctx, src.Name); errors.Is(err, stacks.ErrNotFound) {
				continue
			} else if err != nil {
				return false, err
			}
		}
		for _, name := range names {
			if own, err := c.holds(ctx, hostID, name); own || err != nil {
				return own, err
			}
		}
	}
	return false, nil
}

// allowOwnVolume writes the answer and returns false when own data is asked
// for by a non-admin or it can't be told whether it is.
func (h *Handlers) allowOwnVolume(w http.ResponseWriter, r *http.Request, own bool, err error) bool {
	switch {
	case own:
		h.denyPerm(w, r, rbac.PermSystemUpdate, "only an admin can access Dockmesh's own volumes")
		return false
	case err != nil:
		slog.Warn("check for Dockmesh's own volumes", "err", err)
		writeError(w, http.StatusServiceUnavailable, "can't check right now whether one of Dockmesh's own volumes is involved; try again later or ask an admin")
		return false
	}
	return true
}

// requireVolumeNotOwn keeps browsing and removing Dockmesh's own volumes to
// admins.
func (h *Handlers) requireVolumeNotOwn(w http.ResponseWriter, r *http.Request, hostID, name string) bool {
	// The Docker client trims the name, so it would be another one than
	// the one checked here.
	if strings.TrimSpace(name) != name {
		writeError(w, http.StatusBadRequest, "invalid volume name")
		return false
	}
	if h.callerIsAdmin(r) {
		return true
	}
	c := h.newOwnVolumeCheck()
	own, err := c.holds(r.Context(), hostID, name)
	return h.allowOwnVolume(w, r, own, err)
}

// errOwnVolume refuses a non-admin restore into one of Dockmesh's own
// volumes.
var errOwnVolume = errors.New("only an admin can restore into Dockmesh's own volumes")

// checkRestore refuses restoring into one of Dockmesh's own volumes, and
// into any volume of a host whose containers can't be listed.
func (c *ownVolumeCheck) checkRestore(ctx context.Context, hostID, name string) error {
	own, err := c.holds(ctx, hostID, name)
	if own {
		return errOwnVolume
	}
	if err != nil {
		return fmt.Errorf("check volume %s: %w", name, err)
	}
	return nil
}

// checkMigration refuses moving a stack from sourceID to targetID that
// mounts one of Dockmesh's own volumes on either host. A target that can't
// be reached is left to the migration, which reports why and asks again.
func (c *ownVolumeCheck) checkMigration(ctx context.Context, sourceID, targetID, stack string) error {
	d, err := c.h.Stacks.Get(stack)
	if err != nil {
		return err
	}
	m, err := c.h.mountsOfFiles(ctx, stack, d.Compose, d.Env)
	if err != nil || m.Empty() {
		return err
	}
	for _, id := range []string{sourceID, targetID} {
		set, err := c.on(ctx, id)
		own, unknown := set.Check(m)
		if len(own) > 0 {
			return migration.ErrOwnVolume
		}
		_, unreachable := c.h.hostByID(id)
		if unreachable != nil && id != sourceID {
			continue
		}
		if err != nil {
			return fmt.Errorf("check the volumes of %s: %w", stack, err)
		}
		if unknown != nil {
			return unknown
		}
	}
	return nil
}

func volumeList(names []string) string {
	if len(names) == 1 {
		return "the volume " + names[0]
	}
	return "the volumes " + strings.Join(names, ", ")
}

func (h *Handlers) denyOwnMounts(w http.ResponseWriter, r *http.Request, stack string, names []string) {
	h.denyPerm(w, r, rbac.PermSystemUpdate, "stack "+stack+" mounts "+volumeList(names)+
		", which Dockmesh itself uses; only an admin can save or deploy it like that. Remove the mount from the stack, or ask an admin")
}

// refuseOwnMounts answers a non-admin whose stack would mount m on one of
// hostIDs, when m has one of Dockmesh's own volumes or that can't be told.
func (h *Handlers) refuseOwnMounts(w http.ResponseWriter, r *http.Request, stack string, m compose.Mounts, hostIDs ...string) bool {
	if h.callerIsAdmin(r) {
		return false
	}
	return h.refuseOwnMountsOn(w, r, stack, m, false, hostIDs)
}

// refuseOwnMountsOn checks m on each host. With passUnknown a host that
// can't be asked is skipped.
func (h *Handlers) refuseOwnMountsOn(w http.ResponseWriter, r *http.Request, stack string, m compose.Mounts, passUnknown bool, hostIDs []string) bool {
	if m.Empty() {
		return false
	}
	c := h.newOwnVolumeCheck()
	for _, id := range hostIDs {
		set, err := c.on(r.Context(), id)
		names, unknown := set.Check(m)
		if len(names) > 0 {
			h.denyOwnMounts(w, r, stack, names)
			return true
		}
		if err != nil && passUnknown {
			continue
		}
		if !h.allowOwnVolume(w, r, false, err) {
			return true
		}
		if unknown != nil {
			writeError(w, http.StatusConflict, unknown.Error())
			return true
		}
	}
	return false
}

// refuseOwnMountsDeploy is refuseOwnMounts for a deploy of the stack on
// target. A file that doesn't load is refused as well: the server can't
// tell what it mounts, and the deploy would fail on it. The context
// carries the referenced files, as for the deploy.
func (h *Handlers) refuseOwnMountsDeploy(w http.ResponseWriter, r *http.Request, target host.Host, stack, composeYAML, env string) bool {
	if h.callerIsAdmin(r) {
		return false
	}
	proj, err := host.LoadComposeText(host.WithEngine(r.Context(), target), stack, composeYAML, env)
	if err != nil {
		writeError(w, deployErrorStatus(err), friendlyDeployError(err))
		return true
	}
	return h.refuseOwnMounts(w, r, stack, compose.MountsOf(proj), target.ID())
}

// refuseOwnMountsSave is refuseOwnMounts for storing stack files. The
// deploy checks again, so a file that doesn't load passes here, and so does
// one that mounts only the stack's own volumes while a host can't be asked.
// A stack without a host has none to ask.
func (h *Handlers) refuseOwnMountsSave(w http.ResponseWriter, r *http.Request, stack, composeYAML, stackEnv string, hostIDs ...string) bool {
	if h.callerIsAdmin(r) {
		return false
	}
	m, err := h.mountsOfFiles(r.Context(), stack, composeYAML, stackEnv)
	if err != nil {
		return false
	}
	if names := (host.OwnVolumes{}).In(m); len(names) > 0 {
		h.denyOwnMounts(w, r, stack, names)
		return true
	}
	hostIDs = slices.DeleteFunc(slices.Clone(hostIDs), func(id string) bool { return id == "" })
	return h.refuseOwnMountsOn(w, r, stack, m, onlyOf(stack, m), hostIDs)
}

// refuseOwnMountsRestart is refuseOwnMountsSave for the rollback of a
// migration, which waits for an offline host and then checks by itself.
func (h *Handlers) refuseOwnMountsRestart(w http.ResponseWriter, r *http.Request, stack, composeYAML, stackEnv, hostID string) bool {
	if h.callerIsAdmin(r) {
		return false
	}
	m, err := h.mountsOfFiles(r.Context(), stack, composeYAML, stackEnv)
	return err == nil && h.refuseOwnMountsOn(w, r, stack, m, true, []string{hostID})
}

// onlyOf reports whether m is nothing but volumes named after the stack.
func onlyOf(stack string, m compose.Mounts) bool {
	return len(m.Paths) == 0 && len(m.Containers) == 0 &&
		!slices.ContainsFunc(m.Volumes, func(v string) bool { return !strings.HasPrefix(v, stack+"_") })
}

// refuseOwnMountsUpdate is refuseOwnMountsSave for a stack that exists, on
// the hosts it runs on.
func (h *Handlers) refuseOwnMountsUpdate(w http.ResponseWriter, r *http.Request, stack, composeYAML, stackEnv string) bool {
	if h.callerIsAdmin(r) {
		return false
	}
	ids, err := h.hostsOfStack(r.Context(), stack)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return true
	}
	return h.refuseOwnMountsSave(w, r, stack, composeYAML, stackEnv, ids...)
}

// refuseOwnMountsOfProject is refuseOwnMounts for what the containers of the
// compose project on hostID mount now. A host that can't be asked is let
// pass when nobody deployed the stack there: no admin approved anything.
func (h *Handlers) refuseOwnMountsOfProject(w http.ResponseWriter, r *http.Request, hostID, project string) bool {
	if h.callerIsAdmin(r) {
		return false
	}
	set, err := h.newOwnVolumeCheck().on(r.Context(), hostID)
	if names := set.OfProject(project); len(names) > 0 {
		h.denyOwnMounts(w, r, project, names)
		return true
	}
	if err != nil && h.DeployHistory != nil {
		if by, herr := h.DeployHistory.LastDeployer(r.Context(), project, hostID); herr == nil && by == "" {
			return false
		}
	}
	return !h.allowOwnVolume(w, r, false, err)
}

// mountsOfFiles is what a deploy of composeYAML would mount, with the
// stack's active override and the files it refers to.
func (h *Handlers) mountsOfFiles(ctx context.Context, stack, composeYAML, stackEnv string) (compose.Mounts, error) {
	env, err := h.mergeGlobalEnv(ctx, stackEnv)
	if err != nil {
		return compose.Mounts{}, err
	}
	if dir, err := h.Stacks.Dir(stack); err == nil && h.Stacks.DirExists(stack) {
		spec, err := deploy.Resolve(ctx, nil, dir, stack, composeYAML, env, true)
		if err != nil {
			return compose.Mounts{}, err
		}
		composeYAML = spec.Compose
		refs, _, err := compose.ReferencedFiles(ctx, dir, stack, env, "", []byte(composeYAML), nil)
		if err != nil {
			return compose.Mounts{}, err
		}
		ctx = compose.WithStackFiles(ctx, stacks.ReadableFiles(refs))
	}
	proj, err := host.LoadComposeText(ctx, stack, composeYAML, env)
	if err != nil {
		return compose.Mounts{}, err
	}
	return compose.MountsOf(proj), nil
}

// hostsOfStack are the hosts a stack's containers run on: its host, or the
// members of its cluster.
func (h *Handlers) hostsOfStack(ctx context.Context, stack string) ([]string, error) {
	res := h.stackTargetRes(ctx, stack)
	if res.ClusterID != "" {
		return h.clusterHosts(ctx, res.ClusterID)
	}
	if res.HostID == "" {
		return nil, nil
	}
	return []string{res.HostID}, nil
}

func (h *Handlers) clusterHosts(ctx context.Context, clusterID string) ([]string, error) {
	c, err := h.Clusters.Get(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(c.Members))
	for _, m := range c.Members {
		ids = append(ids, m.HostID)
	}
	return ids, nil
}

// refuseOwnMountsSwarm is refuseOwnMounts for what a cluster would run: a
// task can land on any member, so all of them are asked. An offline member
// doesn't stop a stack that mounts only its own volumes.
func (h *Handlers) refuseOwnMountsSwarm(w http.ResponseWriter, r *http.Request, clusterID, stack string, m compose.Mounts) bool {
	if h.callerIsAdmin(r) || m.Empty() {
		return false
	}
	ids, err := h.clusterHosts(r.Context(), clusterID)
	if err != nil {
		return !h.allowOwnVolume(w, r, false, err)
	}
	return h.refuseOwnMountsOn(w, r, stack, m, onlyOf(stack, m), ids)
}

// swarmMounts is what the services of req mount.
func swarmMounts(req agents.SwarmDeployReq) compose.Mounts {
	var m compose.Mounts
	for _, s := range req.Services {
		m.Add(specMounts(s.Spec))
	}
	return m
}

func specMounts(spec swarm.ServiceSpec) compose.Mounts {
	var m compose.Mounts
	if spec.TaskTemplate.ContainerSpec == nil {
		return m
	}
	for _, mp := range spec.TaskTemplate.ContainerSpec.Mounts {
		switch mp.Type {
		case mount.TypeVolume:
			if mp.Source != "" {
				m.Volumes = append(m.Volumes, mp.Source)
			}
			if o := mp.VolumeOptions; o != nil && o.DriverConfig != nil {
				m.Paths = append(m.Paths, safepath.VolumePaths(o.DriverConfig.Options)...)
			}
		case mount.TypeBind:
			m.Paths = append(m.Paths, mp.Source)
		}
	}
	return m
}
