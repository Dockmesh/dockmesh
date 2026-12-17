package handlers

import (
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// shopOnAgent1 is a complete listing with containers Dockmesh deployed for
// project shop on agent1 only.
var shopOnAgent1 = stacks.HostListing{Complete: true, Containers: []stacks.ContainerInfo{{HostID: "agent1", Running: true,
	Labels: map[string]string{compose.LabelProject: "shop", compose.LabelService: "db", compose.LabelManaged: "true"}}}}

// hostRecordStart is the part of a server start that records hosts. Shop
// was last deployed on agent1, so only the list of old stacks keeps it from
// being recorded there.
func hostRecordStart(t *testing.T, e *authzEnv) []stacks.RecordedHost {
	t.Helper()
	ctx := t.Context()
	if _, err := stacks.NewHistoryStore(e.db).Record(ctx, "shop", "agent1", "x", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.MarkUnrecordedHosts(ctx, e.h.Stacks); err != nil {
		t.Fatal(err)
	}
	rec, err := e.h.Deployments.RecordUnrecordedHosts(ctx, e.h.Stacks, shopOnAgent1)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// A stack created through the API without a host after the upgrade keeps
// having none across starts, although containers Dockmesh deployed for a
// project of its name run on exactly one host.
func TestStackCreatedWithoutHostAfterUpgradeKeepsNone(t *testing.T) {
	e, _ := keepsHostEnv(t)
	if rec := hostRecordStart(t, e); len(rec) != 0 {
		t.Fatalf("recorded %+v", rec)
	}

	e.user("admin", "admin")
	body := map[string]any{"name": "shop", "compose": "services: {db: {image: y}}\n"}
	if rr := e.do(http.MethodPost, "/api/v1/stacks", e.login("admin").AccessToken, body); rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}
	e.wantShopHost(t, "")

	for range 2 {
		if rec := hostRecordStart(t, e); len(rec) != 0 {
			t.Fatalf("recorded %+v", rec)
		}
	}
	e.wantShopHost(t, "")
	if d, err := e.h.Deployments.Get(t.Context(), "shop"); err != nil || d != nil {
		t.Errorf("deployment %+v (%v), want none", d, err)
	}
}

// A stack from before the upgrade that waits for an offline agent, then is
// deleted and created again without a host through the API, is a new stack:
// the old one's containers don't give it a host.
func TestStackDeletedAndCreatedAgainWhileWaitingKeepsNone(t *testing.T) {
	e, _ := keepsHostEnv(t)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.StackScope)
		r.With(middleware.RequirePerm(rbac.PermStacksDelete)).Delete("/api/v1/stacks/{name}", e.h.DeleteStack)
	})
	if _, err := e.h.Stacks.Create("shop", "services: {db: {image: y}}\n", ""); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := stacks.NewHistoryStore(e.db).Record(ctx, "shop", "agent1", "x", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.MarkUnrecordedHosts(ctx, e.h.Stacks); err != nil {
		t.Fatal(err)
	}
	if waiting, err := e.h.Deployments.UnrecordedHosts(ctx); err != nil || len(waiting) != 1 {
		t.Fatalf("waiting %v (%v)", waiting, err)
	}

	e.user("admin", "admin")
	tok := e.login("admin").AccessToken
	if rr := e.do(http.MethodDelete, "/api/v1/stacks/shop", tok, nil); rr.Code/100 != 2 {
		t.Fatalf("delete: %d %s", rr.Code, rr.Body)
	}
	body := map[string]any{"name": "shop", "compose": "services: {db: {image: y}}\n"}
	if rr := e.do(http.MethodPost, "/api/v1/stacks", tok, body); rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}
	rec, err := e.h.Deployments.RecordUnrecordedHosts(ctx, e.h.Stacks, shopOnAgent1)
	if err != nil || len(rec) != 0 {
		t.Fatalf("recorded %+v (%v)", rec, err)
	}
	e.wantShopHost(t, "")
}
