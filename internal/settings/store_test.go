package settings

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
)

// DOCKMESH_PROXY_ENABLED only sets the first-start default: once the
// proxy is disabled in the UI, the next start keeps it disabled.
func TestLoadEnvOnlyFillsUnsavedValues(t *testing.T) {
	t.Setenv("DOCKMESH_PROXY_ENABLED", "true")
	ctx := context.Background()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	st := NewStore(database)
	if err := st.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if got := st.Get(KeyProxyEnabled, ""); got != "true" {
		t.Fatalf("first start: proxy_enabled = %q, want the env default true", got)
	}
	if err := st.Set(ctx, KeyProxyEnabled, "false"); err != nil {
		t.Fatal(err)
	}

	restarted := NewStore(database)
	if err := restarted.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if got := restarted.Get(KeyProxyEnabled, ""); got != "false" {
		t.Fatalf("after disable + restart: proxy_enabled = %q, want false", got)
	}
}

func TestSetAllStoresAllOrNothing(t *testing.T) {
	ctx := context.Background()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	st := NewStore(database)
	if err := st.SetAll(ctx, map[string]string{"a": "1", "b": "1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`CREATE TRIGGER fail_b BEFORE INSERT ON settings WHEN NEW.key = 'b'
		BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if err := st.SetAll(ctx, map[string]string{"a": "2", "b": "2", "c": "2"}); err == nil {
		t.Fatal("a failed write was not reported")
	}
	reloaded := NewStore(database)
	if err := reloaded.Load(ctx); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]*Store{"cache": st, "database": reloaded} {
		if a, b, c := s.Get("a", ""), s.Get("b", ""), s.Get("c", ""); a != "1" || b != "1" || c != "" {
			t.Errorf("%s after a failed write: a=%q b=%q c=%q, want 1, 1 and nothing", name, a, b, c)
		}
	}
}
