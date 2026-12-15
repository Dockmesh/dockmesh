package handlers

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/stacks"
)

func TestGetStackComposeWarnings(t *testing.T) {
	e := newScopeEnv(t)
	root := t.TempDir()
	mgr, err := stacks.NewManager(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.h.Stacks = mgr
	e.router.Group(func(r chi.Router) { r.Get("/detail/{name}", e.h.GetStack) })
	write := func(stack, file, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, stack, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, compose := range map[string]string{
		"plain":    "services:\n  web:\n    image: a\n    init: true\n    environment: {P: \"${SECRET}\"}\n",
		"override": "services:\n  web:\n    image: a\n",
		"broken":   "services:\n  web:\n    image: a\n    init: true\n    depends_on: [gone]\n",
	} {
		if _, err := mgr.Create(name, compose, "SECRET=hunter2\n"); err != nil {
			t.Fatal(err)
		}
	}
	write("override", "compose.prod.yaml", "services:\n  web:\n    shm_size: 1g\n")
	write("override", ".dockmesh.meta.json", `{"active_environment":"prod"}`)

	for name, want := range map[string][]string{"plain": {"web:init"}, "override": {"web:shm_size"}, "broken": nil} {
		t.Run(name, func(t *testing.T) {
			rr := e.do(http.MethodGet, "/detail/"+name, "", nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("%d: %s", rr.Code, rr.Body)
			}
			if strings.Contains(rr.Body.String(), "hunter2") {
				t.Error("the response shows an env value")
			}
			var d stacks.Detail
			if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, w := range d.ComposeWarnings {
				got = append(got, w.Service+":"+w.Key)
			}
			if !slices.Equal(got, want) {
				t.Errorf("warnings = %v, want %v", got, want)
			}
		})
	}
}
