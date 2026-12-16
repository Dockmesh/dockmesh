package handlers

import (
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/updater"
)

func TestUpdateInfoNeedsTheContainersHost(t *testing.T) {
	e := newScopeEnv(t)
	e.h.Hosts = host.NewFixedRegistry(&writeOpsHost{deployHost{recordingHost{id: "local"}}})
	e.h.Updater = updater.NewService(nil, e.db)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermContainersUpgrade)).Get("/containers/{id}/update-info", e.h.PreviewUpdate)
	})
	e.role("on-agent", []rbac.Perm{rbac.PermContainersUpgrade}, rbac.Scope{Type: rbac.ScopeHost, Host: "agent1"})
	e.role("on-local", []rbac.Perm{rbac.PermContainersUpgrade}, rbac.Scope{Type: rbac.ScopeHost, Host: "local"})
	for user, denied := range map[string]bool{"on-agent": true, "on-local": false} {
		e.user(user, user)
		rr := e.do(http.MethodGet, "/containers/app-web/update-info", e.login(user).AccessToken, nil)
		if (rr.Code == http.StatusForbidden) != denied {
			t.Errorf("%s: %d %s, want denied = %v", user, rr.Code, rr.Body, denied)
		}
	}
}
