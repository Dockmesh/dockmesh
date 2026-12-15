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

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/rbac"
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
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermStacksView)).Get("/detail/{name}", e.h.GetStack)
	})
	e.user("root", "admin")
	e.user("eve", "viewer")
	admin, viewer := e.login("root").AccessToken, e.login("eve").AccessToken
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
		"large":    "services:\n  web:\n    image: a\n    init: true\n#" + strings.Repeat("x", maxWarningsYAML),
	} {
		if _, err := mgr.Create(name, compose, "SECRET=hunter2\n"); err != nil {
			t.Fatal(err)
		}
	}
	write("override", "compose.prod.yaml", "services:\n  web:\n    shm_size: 1g\n")
	write("override", ".dockmesh.meta.json", `{"active_environment":"prod"}`)

	tests := []struct {
		name, stack, bearer string
		want                []string
	}{
		{"base file", "plain", admin, []string{"web:init"}},
		{"default override", "override", admin, []string{"web:shm_size"}},
		{"file that doesn't load", "broken", admin, nil},
		{"large file", "large", admin, nil},
		// The keys can depend on env values the caller may not read.
		{"caller without env rights", "plain", viewer, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := e.do(http.MethodGet, "/detail/"+tt.stack, tt.bearer, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("%d: %s", rr.Code, rr.Body)
			}
			var d stacks.Detail
			if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, w := range d.ComposeWarnings {
				got = append(got, w.Service+":"+w.Key)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("warnings = %v, want %v", got, tt.want)
			}
		})
	}
}
