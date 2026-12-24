package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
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
// own container. A host that can't be resolved or has no Docker is not an
// error here: the action itself can't reach it either and reports why.
func (h *Handlers) inspectOwn(ctx context.Context, hostID, containerID string) (bool, error) {
	target, err := h.hostByID(hostID)
	if err != nil {
		return false, nil //nolint:nilerr // see above
	}
	info, err := target.InspectContainer(ctx, containerID)
	if errors.Is(err, host.ErrNoDocker) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return isOwnContainer(hostID, &info), nil
}

// requireNotOwnContainer writes 403 and returns false when perm acts on
// one of Dockmesh's own containers and the caller may not. A container
// that can't be inspected is refused to non-admins, so a timeout doesn't
// let a retry through.
func (h *Handlers) requireNotOwnContainer(w http.ResponseWriter, r *http.Request, perm rbac.Perm, hostID, containerID string) bool {
	if !ownContainerGuarded(perm) {
		return true
	}
	own, err := h.inspectOwn(r.Context(), hostID, containerID)
	if err != nil {
		if perm != rbac.PermContainersFiles && h.callerIsAdmin(r) {
			return true
		}
		writeError(w, http.StatusNotFound, "container not found or not reachable")
		return false
	}
	if !own {
		return true
	}
	if perm == rbac.PermContainersFiles {
		writeError(w, http.StatusForbidden, "the file browser is not available for Dockmesh's own containers")
		return false
	}
	if h.callerIsAdmin(r) {
		return true
	}
	h.denyPerm(w, r, rbac.PermSystemUpdate, "only an admin can change or open a shell in Dockmesh's own containers")
	return false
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

// allowOwnVolume writes the answer and returns false when own data is asked for by
// a non-admin or it can't be told whether it is.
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

// errMigrateOwnVolume refuses a non-admin migration that would copy one of
// Dockmesh's own volumes.
var errMigrateOwnVolume = errors.New("only an admin can migrate a stack that uses Dockmesh's own volumes")

// checkMigration refuses moving a stack off hostID that would take one of
// Dockmesh's own volumes along.
func (c *ownVolumeCheck) checkMigration(ctx context.Context, hostID, stack string) error {
	names, err := c.h.Migrations.StackVolumes(ctx, stack)
	if err != nil {
		return err
	}
	for _, name := range names {
		if own, err := c.holds(ctx, hostID, name); err != nil {
			return fmt.Errorf("check volume %s: %w", name, err)
		} else if own {
			return errMigrateOwnVolume
		}
	}
	return nil
}
