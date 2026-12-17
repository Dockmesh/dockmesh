package handlers

import (
	"net/http"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// A stack created through the API without a host after the upgrade keeps
// having none across starts, although containers Dockmesh deployed for a
// project of its name run on exactly one host.
func TestStackCreatedWithoutHostAfterUpgradeKeepsNone(t *testing.T) {
	e, _ := keepsHostEnv(t)
	ctx := t.Context()
	ds := e.h.Deployments
	start := func() {
		t.Helper()
		if err := ds.MarkUnrecordedHosts(ctx, e.h.Stacks); err != nil {
			t.Fatal(err)
		}
		l := stacks.HostListing{Complete: true, Containers: []stacks.ContainerInfo{{HostID: "agent1", Running: true,
			Labels: map[string]string{compose.LabelProject: "shop", compose.LabelService: "db", compose.LabelManaged: "true"}}}}
		rec, err := ds.RecordUnrecordedHosts(ctx, e.h.Stacks, l)
		if err != nil || len(rec) != 0 {
			t.Fatalf("recorded %+v (%v)", rec, err)
		}
	}
	start()

	e.user("admin", "admin")
	body := map[string]any{"name": "shop", "compose": "services: {db: {image: y}}\n"}
	if rr := e.do(http.MethodPost, "/api/v1/stacks", e.login("admin").AccessToken, body); rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}
	e.wantShopHost(t, "")

	start()
	start()
	e.wantShopHost(t, "")
	if d, err := ds.Get(ctx, "shop"); err != nil || d != nil {
		t.Errorf("deployment %+v (%v), want none", d, err)
	}
}
