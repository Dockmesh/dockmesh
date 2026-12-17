package handlers

import (
	"context"
	"net/http"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// dockmeshShopHost runs containers Dockmesh deployed for project shop.
type dockmeshShopHost struct{ writeOpsHost }

func (f *dockmeshShopHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return []container.Summary{{ID: "c", Image: "x", State: container.StateRunning, Names: []string{"/shop-db-1"},
		Labels: map[string]string{compose.LabelProject: "shop", compose.LabelService: "db", compose.LabelManaged: "true"}}}, nil
}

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
		var l stacks.HostListing
		l.Complete = true
		cs, _ := (&dockmeshShopHost{}).ListContainers(ctx, true)
		for _, c := range cs {
			l.Containers = append(l.Containers, stacks.ContainerInfo{Labels: c.Labels, HostID: "agent1", Running: true})
		}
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
