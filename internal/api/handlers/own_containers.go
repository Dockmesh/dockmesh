package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// Dockmesh's own containers are the server (when it runs in a
// container), the reverse proxy, agents and short-lived helpers. They
// hold the secret key, the database, the proxy's TLS keys and agent
// certificates, and stopping one takes Dockmesh down, so only admins act
// on them and nobody reads their files through the file browser.

// ownImagePrefix is the registry path of the server and agent images.
const ownImagePrefix = "ghcr.io/dockmesh/"

// ownVolumes hold the proxy's config and ACME/TLS private keys and an
// agent's client certificate.
var ownVolumes = map[string]bool{
	"dockmesh-caddy-data":   true,
	"dockmesh-caddy-config": true,
	"dockmesh-agent":        true,
}

// isOwnContainer reports whether info is one of Dockmesh's own containers
// on hostID.
func isOwnContainer(hostID string, info *container.InspectResponse) bool {
	if info == nil {
		return false
	}
	if hostID == "local" || hostID == "" {
		if self := host.SelfContainerID(); self != "" && info.ID == self {
			return true
		}
	}
	if info.Config == nil {
		return false
	}
	return info.Config.Labels["dockmesh.component"] != "" || strings.HasPrefix(info.Config.Image, ownImagePrefix)
}

// isOwnSummary is isOwnContainer for a container list entry.
func isOwnSummary(hostID string, c container.Summary) bool {
	if hostID == "local" || hostID == "" {
		if self := host.SelfContainerID(); self != "" && c.ID == self {
			return true
		}
	}
	return c.Labels["dockmesh.component"] != "" || strings.HasPrefix(c.Image, ownImagePrefix)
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
		if c.Labels["com.docker.compose.project"] == project && isOwnSummary(hostID, c) {
			return true
		}
	}
	return false
}

// refuseOwnContainers answers 403 when ?host= sends a non-admin's action to
// a host where project name runs Dockmesh's own containers. StackScope
// checks only the host the stack is recorded on.
func (h *Handlers) refuseOwnContainers(w http.ResponseWriter, r *http.Request, name string, target host.Host) bool {
	if r.URL.Query().Get("host") == "" || h.callerIsAdmin(r) || !h.projectHasOwnContainer(r.Context(), target.ID(), name) {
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

// requireVolumeNotOwn keeps Dockmesh's own volumes (browse, removal,
// backup source and restore target) to admins.
func (h *Handlers) requireVolumeNotOwn(w http.ResponseWriter, r *http.Request, name string) bool {
	if !ownVolumes[name] || h.callerIsAdmin(r) {
		return true
	}
	h.denyPerm(w, r, rbac.PermSystemUpdate, "only an admin can access Dockmesh's own volumes")
	return false
}

// errOwnVolume refuses a non-admin restore into one of Dockmesh's own
// volumes.
var errOwnVolume = errors.New("only an admin can restore into Dockmesh's own volumes")

// checkRestoreVolume refuses the known own volumes and any volume that a
// Dockmesh container on hostID mounts, such as the server's data volume,
// whatever it is named. A host whose containers can't be listed refuses,
// so an unreachable agent doesn't let the restore through unchecked.
func (h *Handlers) checkRestoreVolume(ctx context.Context, hostID, name string) error {
	if ownVolumes[name] {
		return errOwnVolume
	}
	target, err := h.hostByID(hostID)
	if err != nil {
		return err
	}
	cs, err := target.ListContainers(ctx, true)
	if errors.Is(err, host.ErrNoDocker) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check volume %s: %w", name, err)
	}
	if ownContainerMounts(hostID, cs, name) {
		return errOwnVolume
	}
	return nil
}

// ownContainerMounts reports whether one of Dockmesh's own containers in
// cs mounts the volume name.
func ownContainerMounts(hostID string, cs []container.Summary, name string) bool {
	for _, c := range cs {
		if !isOwnSummary(hostID, c) {
			continue
		}
		for _, m := range c.Mounts {
			if m.Type == mount.TypeVolume && m.Name == name {
				return true
			}
		}
	}
	return false
}
