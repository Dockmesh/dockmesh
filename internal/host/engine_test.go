package host

import (
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/db"
)

func newEngines(t *testing.T) (*EngineStore, func() *EngineStore) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := db.Migrate(database); err != nil {
		t.Fatal(err)
	}
	load := func() *EngineStore {
		s, err := LoadEngines(t.Context(), database)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	return load(), load
}

func TestEngineStore(t *testing.T) {
	s, reload := newEngines(t)
	if got := s.Get("a1"); got != compose.EngineCompose {
		t.Fatalf("a host of a new install uses %s", got)
	}
	if err := s.Set(t.Context(), "a1", compose.EngineClassic); err != nil {
		t.Fatal(err)
	}
	for name, st := range map[string]*EngineStore{"cached": s, "reloaded": reload()} {
		if a, local := st.Get("a1"), st.Get("local"); a != compose.EngineClassic || local != compose.EngineCompose {
			t.Errorf("%s: a1 %s, local %s", name, a, local)
		}
	}
	if err := s.Forget(t.Context(), "a1"); err != nil {
		t.Fatal(err)
	}
	if got := reload().Get("a1"); got != compose.EngineCompose {
		t.Errorf("a1 uses %s after it was forgotten", got)
	}
}

// An agent that doesn't know the engine must never be asked for it.
func TestRemoteEngineNeedsCapability(t *testing.T) {
	s, _ := newEngines(t)
	agent := func(caps ...string) *agents.ConnectedAgent {
		return &agents.ConnectedAgent{ID: "a1", Hello: agents.HelloPayload{Capabilities: caps}}
	}
	for _, tt := range []struct {
		name string
		ag   *agents.ConnectedAgent
		set  compose.Engine
		want compose.Engine
	}{
		{"current agent", agent(agents.CapComposeEngine), compose.EngineCompose, compose.EngineCompose},
		{"outdated agent", agent(agents.CapComposeDependsOn), compose.EngineCompose, compose.EngineClassic},
		{"offline agent", nil, compose.EngineCompose, compose.EngineClassic},
		{"host on classic", agent(agents.CapComposeEngine), compose.EngineClassic, compose.EngineClassic},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := s.Set(t.Context(), "a1", tt.set); err != nil {
				t.Fatal(err)
			}
			h := NewRemote("a1", "edge-1", &fakeLive{ag: tt.ag})
			h.engines = s
			if got := compose.EngineOf(WithEngine(t.Context(), h)); got != tt.want {
				t.Errorf("deploys with %s, want %s", got, tt.want)
			}
		})
	}
}

func TestLocalEngine(t *testing.T) {
	s, _ := newEngines(t)
	h := NewLocal(nil)
	if got := compose.EngineOf(WithEngine(t.Context(), h)); got != compose.EngineClassic {
		t.Errorf("a host without settings uses %s", got)
	}
	h.engines = s
	if got := compose.EngineOf(WithEngine(t.Context(), h)); got != compose.EngineCompose {
		t.Errorf("the server's host uses %s", got)
	}
}
