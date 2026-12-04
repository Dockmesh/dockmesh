package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// errGrantExceedsCaller is returned when an assignment would reach beyond
// what the caller holds; handlers turn it into 403.
var errGrantExceedsCaller = errors.New("grant exceeds caller")

var errLastAdmin = errors.New("this would remove the last admin assignment; give another account the Admin role first")

// checkGrant reports whether the caller may hand out role on scope: the
// caller must hold every permission of the role everywhere the scope
// reaches. The same check guards changing or removing an assignment, so
// nobody manages access above their own.
func (h *Handlers) checkGrant(r *http.Request, role string, scope rbac.Scope) error {
	if h.Roles == nil {
		return errors.New("roles store unavailable")
	}
	perms, ok := h.Roles.RolePerms(role)
	if !ok {
		return fmt.Errorf("unknown role %q", role)
	}
	return h.checkPermsGrant(r, perms, scope)
}

func (h *Handlers) checkPermsGrant(r *http.Request, perms map[rbac.Perm]bool, scope rbac.Scope) error {
	acc := middleware.AccessOf(r.Context())
	for _, p := range rbac.SortedPerms(perms) {
		if rbac.IsBase(p) || (!scope.IsGlobal() && rbac.IsGlobalOnly(p)) {
			continue
		}
		if !acc.HoldsOn(p, scope, h.hostTags) {
			return fmt.Errorf("%w: you don't hold %s on %s", errGrantExceedsCaller, p, scope)
		}
	}
	return nil
}

// checkRoleInput validates a role definition against the caller's rights:
// a role can be assigned anywhere, so the caller needs its permissions on
// everything.
func (h *Handlers) checkRoleInput(r *http.Request, in rbac.RoleInput) error {
	if err := rbac.ValidateLevels(in.Levels, in.Extras); err != nil {
		return err
	}
	return h.checkPermsGrant(r, rbac.PermsFor(in.Levels, in.Extras), rbac.Global)
}

// requireManageRole checks that the caller holds everything the existing
// role grants, on everything, before it is changed or deleted.
func (h *Handlers) requireManageRole(w http.ResponseWriter, r *http.Request, name string) (rbac.Role, bool) {
	rd, ok := h.Roles.Role(name)
	if !ok {
		writeError(w, http.StatusNotFound, "role not found")
		return rbac.Role{}, false
	}
	if rd.Builtin {
		writeError(w, http.StatusConflict, rbac.ErrRoleBuiltin.Error())
		return rbac.Role{}, false
	}
	perms, _ := h.Roles.RolePerms(name)
	if err := h.checkPermsGrant(r, perms, rbac.Global); err != nil {
		h.denyPerm(w, r, routePerm(r), "you can't manage this role: "+err.Error())
		return rbac.Role{}, false
	}
	return rd, true
}

// requireManageUser checks that the caller may manage every current
// assignment of the target user. Writes the error and returns false
// otherwise.
func (h *Handlers) requireManageUser(w http.ResponseWriter, r *http.Request, id string) bool {
	if _, err := h.Auth.GetUser(r.Context(), id); err != nil {
		writeError(w, http.StatusNotFound, "user not found")
		return false
	}
	if h.Roles == nil {
		writeError(w, http.StatusServiceUnavailable, "roles store unavailable")
		return false
	}
	if err := h.checkManageUser(r, id); err != nil {
		h.denyPerm(w, r, routePerm(r), "you can't manage this user: "+err.Error())
		return false
	}
	return true
}

func (h *Handlers) checkManageUser(r *http.Request, id string) error {
	for _, a := range h.Roles.UserAssignments(id) {
		if _, known := h.Roles.Role(a.Role); !known {
			continue
		}
		if err := h.checkGrant(r, a.Role, a.Scope); err != nil {
			return err
		}
	}
	return nil
}

// countAdmins counts the assignments of an admin role on everything and on
// any scope that reaches hosts; a cluster scope reaches none of them.
func (h *Handlers) countAdmins(as []rbac.Assignment) (global, anyScope int) {
	for _, a := range as {
		if !h.Roles.IsAdminRole(a.Role) || a.Scope.Type == rbac.ScopeCluster {
			continue
		}
		anyScope++
		if a.Scope.IsGlobal() {
			global++
		}
	}
	return global, anyScope
}

// checkKeepsAdmin fails with errLastAdmin when removing the assignments
// skip matches and adding add would leave no admin role on everything, or
// no admin role on any scope. The second case protects installs whose
// admins all hold narrower scopes.
func (h *Handlers) checkKeepsAdmin(skip func(a rbac.Assignment) bool, add ...rbac.Assignment) error {
	if h.Roles == nil {
		return nil
	}
	before := h.Roles.AllAssignments()
	after := slices.DeleteFunc(slices.Clone(before), func(a rbac.Assignment) bool { return skip != nil && skip(a) })
	after = append(after, add...)
	globalBefore, anyBefore := h.countAdmins(before)
	globalAfter, anyAfter := h.countAdmins(after)
	if (globalBefore > 0 && globalAfter == 0) || (anyBefore > 0 && anyAfter == 0) {
		return errLastAdmin
	}
	return nil
}

// checkRoleKeepsAdmin is checkKeepsAdmin for redefining or deleting a
// role: if it is an admin role today and won't be, some admin assignment
// of another role must remain.
func (h *Handlers) checkRoleKeepsAdmin(role string, stillAdmin bool) error {
	if stillAdmin || !h.Roles.IsAdminRole(role) {
		return nil
	}
	return h.checkKeepsAdmin(func(a rbac.Assignment) bool { return a.Role == role })
}

// SyncIdPAssignments replaces a user's identity provider assignments at
// sign-in. If that would remove the last admin assignment (see
// checkKeepsAdmin), the old admin assignments stay and admins are told to
// fix the group mapping.
func (h *Handlers) SyncIdPAssignments(ctx context.Context, userID string, want []rbac.Assignment) error {
	if h.Roles == nil {
		return errors.New("roles store unavailable")
	}
	var known []rbac.Assignment
	for _, a := range want {
		if _, ok := h.Roles.Role(a.Role); ok && a.Scope.Validate() == nil {
			known = append(known, a)
		}
	}
	err := h.checkKeepsAdmin(func(a rbac.Assignment) bool { return a.UserID == userID && a.Source == rbac.SourceIdP }, known...)
	if errors.Is(err, errLastAdmin) {
		for _, a := range h.Roles.UserAssignments(userID) {
			if a.Source == rbac.SourceIdP && h.Roles.IsAdminRole(a.Role) {
				known = append(known, a)
			}
		}
		h.raiseLastAdminNotice(ctx, userID)
	}
	return h.Roles.ReplaceIdPAssignments(ctx, userID, known)
}

const lastAdminNoticeKey = "rbac-idp-last-admin"

func (h *Handlers) raiseLastAdminNotice(ctx context.Context, userID string) {
	if h.Notices == nil {
		return
	}
	name := userID
	if u, err := h.Auth.GetUser(ctx, userID); err == nil {
		name = u.Username
	}
	if err := h.Notices.Raise(ctx, notices.RaiseInput{
		Key: lastAdminNoticeKey, Audience: notices.Admins(), Severity: notices.SevWarning,
		Title: i18n.Msg("notice.idp_last_admin.title"),
		Body:  i18n.Msg("notice.idp_last_admin.body", name),
		Link:  "/users",
	}); err != nil {
		slog.Warn("raise last-admin notice", "err", err)
	}
}

// writeLastAdminError maps a checkKeepsAdmin error to a response.
func writeLastAdminError(w http.ResponseWriter, err error) {
	if errors.Is(err, errLastAdmin) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

// writeGrantError maps a checkGrant error to a response.
func (h *Handlers) writeGrantError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errGrantExceedsCaller) {
		h.denyPerm(w, r, routePerm(r), err.Error())
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

// idpGrants is what a saved identity provider gives to the people it signs
// in: roles, and the accounts they can enter.
type idpGrants struct {
	kind, slug  string
	emailLink   bool
	defaultRole string
	rules       []rbac.GroupRule
}

// requireIdPGrants checks an identity provider's default role and group
// mappings like assignments, and the accounts it signs in to: whoever configures the provider decides who signs in
// through it.
func (h *Handlers) requireIdPGrants(w http.ResponseWriter, r *http.Request, g idpGrants) bool {
	if g.defaultRole != "" {
		if err := h.checkGrant(r, g.defaultRole, rbac.Global); err != nil {
			h.writeGrantError(w, r, fmt.Errorf("default role: %w", err))
			return false
		}
	}
	for _, rule := range g.rules {
		scope := rule.Scope
		if scope.Type == "" {
			scope = rbac.Global
		}
		if err := scope.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("group %s: %v", rule.Group, err))
			return false
		}
		if err := h.checkGrant(r, rule.Role, scope); err != nil {
			h.writeGrantError(w, r, fmt.Errorf("group %s: %w", rule.Group, err))
			return false
		}
	}
	return h.requireManageSSOUsers(w, r, g.kind, g.slug, g.emailLink)
}

// requireManageSSOUsers checks that the caller may manage every account the
// provider can sign in to.
func (h *Handlers) requireManageSSOUsers(w http.ResponseWriter, r *http.Request, kind, slug string, emailLink bool) bool {
	ids, err := h.Auth.SSOReachableUsers(r.Context(), kind, slug, emailLink)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	for _, id := range ids {
		if err := h.checkManageUser(r, id); err != nil {
			h.denyPerm(w, r, routePerm(r), "this provider can sign in to accounts with more access than you can grant")
			return false
		}
	}
	return true
}

// writeProviderLoadError maps an identity provider's load error; notFound is
// the not-found error of its kind.
func writeProviderLoadError(w http.ResponseWriter, err, notFound error) {
	status := http.StatusInternalServerError
	if errors.Is(err, notFound) {
		status = http.StatusNotFound
	}
	writeError(w, status, err.Error())
}
