package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/clientip"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/go-chi/chi/v5"
	"github.com/moby/moby/api/types/container"
)

// Scope checks test the permissions the route requires (recorded by
// middleware.RequirePerm), plus any the handler adds, on the resource the
// request acts on. A caller may hold a permission on one host and not on
// another, so a route-level permission check alone is never enough for
// a handler that touches a concrete host or stack.

// scopePerms are the permissions a scope check in this request tests.
// Base rights hold everywhere, so they say nothing about a resource and
// are left out: a route gated only by one needs an assignment that
// reaches the resource.
func scopePerms(r *http.Request, extra ...rbac.Perm) []rbac.Perm {
	var out []rbac.Perm
	for _, p := range append(append([]rbac.Perm(nil), middleware.RoutePerms(r.Context())...), extra...) {
		if p != "" && !rbac.IsBase(p) && !containsPerm(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func containsPerm(ps []rbac.Perm, p rbac.Perm) bool {
	for _, q := range ps {
		if q == p {
			return true
		}
	}
	return false
}

// allowedOn reports whether the caller holds every scope permission of
// the request on res. Routes without a permission (self-service, live
// feeds) need some assignment that reaches res.
func (h *Handlers) allowedOn(r *http.Request, res rbac.Resource, extra ...rbac.Perm) bool {
	acc := middleware.AccessOf(r.Context())
	perms := scopePerms(r, extra...)
	if len(perms) == 0 {
		return acc.Covers(res)
	}
	for _, p := range perms {
		if !acc.AllowsOn(p, res) {
			return false
		}
	}
	return true
}

func (h *Handlers) hostTags(hostID string) []string {
	if h.HostTags == nil || hostID == "" {
		return nil
	}
	return h.HostTags.Tags(hostID)
}

// canAccessHost reports whether the caller holds the request's
// permissions on hostID itself or on a stack that may run there. It only
// pre-filters: handlers that act on a container or stack still check that
// exact resource, and host-level resources use inReadScope / hostVisible.
func (h *Handlers) canAccessHost(r *http.Request, hostID string) bool {
	acc := middleware.AccessOf(r.Context())
	tags := h.hostTags(hostID)
	perms := scopePerms(r)
	if len(perms) == 0 {
		return acc.CoversNear(hostID, tags)
	}
	for _, p := range perms {
		if !acc.AllowsNear(p, hostID, tags) {
			return false
		}
	}
	return true
}

// requireHostAccess writes 403 and returns false unless canAccessHost.
func (h *Handlers) requireHostAccess(w http.ResponseWriter, r *http.Request, hostID string) bool {
	if h.canAccessHost(r, hostID) {
		return true
	}
	h.denyPerm(w, r, routePerm(r), "out of scope: none of your assignments covers this host")
	return false
}

// hostIDFromRequest pulls the target host id from the ?host= query
// parameter, treating empty/missing as "local". Matches pickHost's
// resolution rules so callers can use either helper interchangeably.
func hostIDFromRequest(r *http.Request) string {
	id := r.URL.Query().Get("host")
	if id == "" || id == "all" {
		return "local"
	}
	return id
}

// filterHostsByScope keeps the hosts canAccessHost lets through, for
// fan-out list handlers that filter each item afterwards.
func (h *Handlers) filterHostsByScope(r *http.Request, hosts []host.Host) []host.Host {
	if h.callerUnscoped(r) {
		return hosts
	}
	out := make([]host.Host, 0, len(hosts))
	for _, hh := range hosts {
		if h.canAccessHost(r, hh.ID()) {
			out = append(out, hh)
		}
	}
	return out
}

// writeScopeDenied audits an auth.scope_denied entry and writes 403.
func (h *Handlers) writeScopeDenied(w http.ResponseWriter, r *http.Request, perm rbac.Perm, req rbac.Resource, resourceLabel string) {
	target := resourceLabel
	if target == "" {
		switch {
		case req.StackName != "" && req.HostID != "":
			target = fmt.Sprintf("stack %s on host %s", req.StackName, req.HostID)
		case req.StackName != "":
			target = "stack " + req.StackName
		case req.HostID != "":
			target = "host " + req.HostID
		default:
			target = "<unknown>"
		}
	}
	details := map[string]any{
		"permission": string(perm),
		"host_id":    req.HostID,
		"stack_name": req.StackName,
	}
	if req.ClusterID != "" {
		details["cluster_id"] = req.ClusterID
	}
	h.auditDenied(r, perm, target, details)
	writeError(w, http.StatusForbidden, "out of scope: none of your assignments allows this here")
}

// AuditPermDenied writes the auth.scope_denied entry for a request
// refused because the caller lacks perm.
func (h *Handlers) AuditPermDenied(r *http.Request, perm rbac.Perm) {
	// The escaped form is plain ASCII: no line breaks or control
	// characters from the caller end up in the audit log. Redaction goes
	// by the decoded path, so an escaped "invite" segment is caught too.
	path := r.URL.EscapedPath()
	if hidden := middleware.RedactPath(r.URL.Path); hidden != r.URL.Path {
		path = (&url.URL{Path: hidden}).EscapedPath()
	}
	if len(path) > maxDeniedPathLen {
		path = path[:maxDeniedPathLen] + "..."
	}
	details := map[string]any{
		"permission": string(perm),
		"method":     r.Method,
		"path":       path,
	}
	if res, ok := middleware.ResourceOf(r.Context()); ok {
		details["host_id"] = res.HostID
		details["stack_name"] = res.StackName
	}
	h.auditDenied(r, perm, r.Method+" "+path, details)
}

// denyPerm refuses a request a handler-level check doesn't allow: it
// audits the refusal of perm like a route permission and writes 403.
func (h *Handlers) denyPerm(w http.ResponseWriter, r *http.Request, perm rbac.Perm, msg string) {
	h.AuditPermDenied(r, perm)
	writeError(w, http.StatusForbidden, msg)
}

// routePerm is the last permission the route required, for refusals that
// have no permission of their own.
func routePerm(r *http.Request) rbac.Perm {
	perms := middleware.RoutePerms(r.Context())
	if len(perms) == 0 {
		return ""
	}
	return perms[len(perms)-1]
}

// auditDenied writes an auth.scope_denied entry through the per-actor
// limit of the audit service. A user's sessions and API tokens share one
// budget; a legacy token without an owner counts by its id.
func (h *Handlers) auditDenied(r *http.Request, perm rbac.Perm, target string, details map[string]any) {
	if h.Audit == nil {
		return
	}
	ctx := r.Context()
	actor := audit.DenialActor{UserID: actorID(r), TokenID: middleware.APITokenID(ctx)}
	switch {
	case actor.UserID != "":
		actor.Key = "user:" + actor.UserID
	case actor.TokenID != 0:
		actor.Key = fmt.Sprintf("token:%d", actor.TokenID)
	default:
		actor.Key = "ip:" + clientip.LimitKey(clientIP(r))
	}
	h.Audit.WriteDenied(ctx, actor, string(perm), target, withTokenID(ctx, details))
}

// maxDeniedPathLen caps the request path kept in a denial entry; any
// caller can send a path as long as the header limit allows.
const maxDeniedPathLen = 512

// containerScopeReq builds the resource of a container: its host and, from
// the compose project label, its stack. If the container can't be
// inspected the request stays host-only, which a stack scope does not match.
func (h *Handlers) containerScopeReq(ctx context.Context, hostID, containerID string) rbac.Resource {
	req := rbac.Resource{HostID: hostID, HostTags: h.hostTags(hostID)}
	if target, err := h.hostByID(hostID); err == nil {
		if info, err := target.InspectContainer(ctx, containerID); err == nil && info.Config != nil {
			req.StackName = info.Config.Labels["com.docker.compose.project"]
		}
	}
	return req
}

// hostByID resolves a host id like pickHost does for ?host=.
func (h *Handlers) hostByID(hostID string) (host.Host, error) {
	if h.Hosts == nil {
		if h.Docker == nil {
			return nil, host.ErrNoDocker
		}
		return host.NewLocal(h.Docker), nil
	}
	return h.Hosts.Pick(hostID)
}

// requireContainerScope checks perm and the request's permissions on the
// container. Writes 403 and returns false when out of scope.
func (h *Handlers) requireContainerScope(w http.ResponseWriter, r *http.Request, perm rbac.Perm, hostID, containerID string) bool {
	scopeReq := h.containerScopeReq(r.Context(), hostID, containerID)
	if !h.allowedOn(r, scopeReq, perm) {
		h.writeScopeDenied(w, r, perm, scopeReq, "container "+containerID)
		return false
	}
	return h.requireNotOwnContainer(w, r, perm, hostID, containerID)
}

// requireContainerWrite is requireContainerScope for a call that changes
// the container. A container of a managed stack also takes the stack lock
// and is refused while the stack's migration has not finished; release
// the lock once the call is done.
func (h *Handlers) requireContainerWrite(w http.ResponseWriter, r *http.Request, perm rbac.Perm, hostID, containerID string) (release func(), ok bool) {
	scopeReq := h.containerScopeReq(r.Context(), hostID, containerID)
	if !h.allowedOn(r, scopeReq, perm) {
		h.writeScopeDenied(w, r, perm, scopeReq, "container "+containerID)
		return nil, false
	}
	if !h.requireNotOwnContainer(w, r, perm, hostID, containerID) {
		return nil, false
	}
	if scopeReq.StackName == "" || h.Stacks == nil || !h.Stacks.Has(scopeReq.StackName) {
		return func() {}, true
	}
	involved, err := h.stackInvolvesHost(r.Context(), scopeReq.StackName, hostID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	if !involved {
		return func() {}, true
	}
	return h.guardStackOn(w, r, hostID, scopeReq.StackName, stacklock.OpContainer)
}

// stackInvolvesHost reports whether stack lives on hostID or migrates
// from or to it. A container elsewhere that merely carries the stack's
// project name is not guarded: its 409 would tell a caller scoped to
// that host about a stack it can't see.
func (h *Handlers) stackInvolvesHost(ctx context.Context, stack, hostID string) (bool, error) {
	if h.Deployments != nil {
		on, err := h.Deployments.TargetOf(ctx, stack)
		if err != nil {
			return false, err
		}
		if on.Kind != stacks.TargetCluster && stacklock.Host(on.ID) == stacklock.Host(hostID) {
			return true, nil
		}
	}
	if h.Migrations == nil {
		return false, nil
	}
	return h.Migrations.Store().HasActiveOn(ctx, stack, stacklock.Host(hostID).ID)
}

// requireStackScope is requireContainerScope for a stack on hostID.
func (h *Handlers) requireStackScope(w http.ResponseWriter, r *http.Request, perm rbac.Perm, hostID, stackName string) bool {
	scopeReq := h.stackScopeReq(hostID, stackName)
	if !h.allowedOn(r, scopeReq, perm) {
		h.writeScopeDenied(w, r, perm, scopeReq, "")
		return false
	}
	return true
}

// inReadScope reports whether a resource on hostID, optionally owned by
// stack, is visible under the request's permissions. Host-level resources
// pass stack == "", so a stack scope sees none of them.
func (h *Handlers) inReadScope(r *http.Request, hostID, stack string) bool {
	return h.allowedOn(r, h.stackScopeReq(hostID, stack))
}

// hostsInReadScope keeps the hosts whose host-level data the caller sees.
func (h *Handlers) hostsInReadScope(r *http.Request, hosts []host.Host) []host.Host {
	out := make([]host.Host, 0, len(hosts))
	for _, hh := range hosts {
		if h.inReadScope(r, hh.ID(), "") {
			out = append(out, hh)
		}
	}
	return out
}

// callerUnscoped reports whether every permission the caller holds is
// held on everything, so lists need no per-item filtering.
func (h *Handlers) callerUnscoped(r *http.Request) bool {
	return middleware.AccessOf(r.Context()).Unscoped()
}

// stackScopeReq builds the resource of a stack on hostID ("" when it is not
// deployed).
func (h *Handlers) stackScopeReq(hostID, stackName string) rbac.Resource {
	return rbac.Resource{HostID: hostID, StackName: stackName, HostTags: h.hostTags(hostID)}
}

// stackTargetReq builds the resource of a stack on target t: on its host,
// or on its Swarm cluster, which no host scope covers.
func (h *Handlers) stackTargetReq(t stacks.Target, stackName string) rbac.Resource {
	if t.Kind == stacks.TargetCluster {
		return rbac.Resource{ClusterID: t.ID, StackName: stackName}
	}
	return h.stackScopeReq(t.ID, stackName)
}

// stackTargetRes is the resource of stack name on the target TargetOf
// resolves; a failed lookup leaves the stack without a target.
func (h *Handlers) stackTargetRes(ctx context.Context, name string) rbac.Resource {
	var t stacks.Target
	if h.Deployments != nil {
		if got, err := h.Deployments.TargetOf(ctx, name); err == nil {
			t = got
		}
	}
	return h.stackTargetReq(t, name)
}

// hostScopeReq builds the resource of a host.
func (h *Handlers) hostScopeReq(hostID string) rbac.Resource {
	return rbac.Resource{HostID: hostID, HostTags: h.hostTags(hostID)}
}

// StackScope resolves the stack of /stacks/{name}/... requests: deployed
// stacks are checked on their deployment target (a host or a Swarm
// cluster), stacks that are not deployed on the host they were created
// for. A stack with neither has no target, which only assignments on
// everything or on that stack without a target reach, for reads and
// writes alike: a host scope must not let anyone rewrite or deploy a stack
// staged for another host. RequirePerm then tests the route's permission
// on the resolved resource.
func (h *Handlers) StackScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		rctx := chi.RouteContext(r.Context())
		if name == "" || rctx == nil || !strings.HasPrefix(rctx.RoutePattern(), "/api/v1/stacks/{name}") || h.Deployments == nil {
			next.ServeHTTP(w, r)
			return
		}
		target, err := h.Deployments.TargetOf(r.Context(), name)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		res := h.stackTargetReq(target, name)
		if !middleware.AccessOf(r.Context()).Covers(res) {
			h.writeScopeDenied(w, r, rbac.PermStacksView, res, "")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && target.Kind != stacks.TargetCluster && h.refuseOwnProject(w, r, target.ID, name) {
			return
		}
		next.ServeHTTP(w, r.WithContext(middleware.WithResource(r.Context(), res)))
	})
}

// stackHost is the host of stack name: its deployment host, or the host it
// was created for. "" when it has neither or targets a Swarm cluster.
func (h *Handlers) stackHost(ctx context.Context, name string) string {
	if h.Deployments == nil {
		return ""
	}
	hostID, err := h.Deployments.HostOf(ctx, name)
	if err != nil {
		return ""
	}
	return hostID
}

// filterStackListByScope keeps the stacks the caller may view: deployed
// stacks on their host, others on the host they were created for or,
// without one, only through an assignment on everything or on that stack.
func (h *Handlers) filterStackListByScope(r *http.Request, in []stackListEntry) []stackListEntry {
	if h.callerUnscoped(r) {
		return in
	}
	out := make([]stackListEntry, 0, len(in))
	for _, e := range in {
		target := stacks.HostTarget(e.TargetHost)
		if e.Deployment != nil && e.Deployment.TargetID != "" {
			target = e.Deployment.Target()
		}
		if h.allowedOn(r, h.stackTargetReq(target, e.Name)) {
			out = append(out, e)
		}
	}
	return out
}

// filterContainersByRoleScope filters the containers of one host by their
// compose project. Containers outside a stack are host-level.
func (h *Handlers) filterContainersByRoleScope(r *http.Request, hostID string, in []container.Summary) []container.Summary {
	if h.callerUnscoped(r) {
		return in
	}
	out := make([]container.Summary, 0, len(in))
	tags := h.hostTags(hostID)
	for _, c := range in {
		req := rbac.Resource{HostID: hostID, HostTags: tags}
		if c.Labels != nil {
			req.StackName = c.Labels["com.docker.compose.project"]
		}
		if h.allowedOn(r, req) {
			out = append(out, c)
		}
	}
	return out
}

// filterHostsByRoleScope keeps the hosts the caller sees as hosts.
func (h *Handlers) filterHostsByRoleScope(r *http.Request, in []host.Info) []host.Info {
	if h.callerUnscoped(r) {
		return in
	}
	out := make([]host.Info, 0, len(in))
	for _, hh := range in {
		if h.allowedOn(r, rbac.Resource{HostID: hh.ID, HostTags: hh.Tags}) {
			out = append(out, hh)
		}
	}
	return out
}

// filterContainerRowsByRoleScope is the fan-out variant — each row
// already carries its own HostID so we look up tags per row.
func (h *Handlers) filterContainerRowsByRoleScope(r *http.Request, in []containerRow) []containerRow {
	if h.callerUnscoped(r) {
		return in
	}
	out := make([]containerRow, 0, len(in))
	tagCache := map[string][]string{}
	for _, row := range in {
		tags, ok := tagCache[row.HostID]
		if !ok {
			tags = h.hostTags(row.HostID)
			tagCache[row.HostID] = tags
		}
		req := rbac.Resource{HostID: row.HostID, HostTags: tags}
		if row.Labels != nil {
			req.StackName = row.Labels["com.docker.compose.project"]
		}
		if h.allowedOn(r, req) {
			out = append(out, row)
		}
	}
	return out
}

// hostVisible reports whether the request's permissions hold on the host
// itself, the rule /hosts filters by.
func (h *Handlers) hostVisible(r *http.Request, id string) bool {
	return h.allowedOn(r, h.hostScopeReq(id))
}

// stillInScope checks the caller's scope again before a write that can
// create a stack's files. The body of a request can arrive long after the
// route's check; a stack deleted since has lost the host that check used.
// Callers hold a lock that a delete needs.
func (h *Handlers) stillInScope(w http.ResponseWriter, r *http.Request, perm rbac.Perm, name string) bool {
	res := h.stackTargetRes(r.Context(), name)
	if !h.allowedOn(r, res, perm) {
		h.writeScopeDenied(w, r, perm, res, "stack "+name)
		return false
	}
	return true
}

// stackRes is the resource of stack name: the one StackScope resolved for
// this request, or the stack on the target TargetOf names.
func (h *Handlers) stackRes(r *http.Request, name string) rbac.Resource {
	if res, ok := middleware.ResourceOf(r.Context()); ok && res.StackName == name {
		return res
	}
	return h.stackTargetRes(r.Context(), name)
}
