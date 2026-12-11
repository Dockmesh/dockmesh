package updater

import (
	"context"
	"path/filepath"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// An image update keeps the stack on the override it was deployed with,
// so later readers of the history (stack backups) still find it.
func TestImageUpdateKeepsDeployedOverride(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	h := stacks.NewHistoryStore(database)
	if _, err := h.RecordEnvironment(ctx, "web", "local", "services: {}\n", "prod", "", "", nil); err != nil {
		t.Fatal(err)
	}
	s := &Service{history: h}
	s.recordStack(ctx, &stackTarget{stack: "web", composeYAML: "services: {}\n", svc: &composetypes.ServiceConfig{Name: "app"}}, "", "image update", "nginx:2")
	list, err := h.List(ctx, "web", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Environment != "prod" {
		t.Fatalf("history = %+v", list)
	}
}
