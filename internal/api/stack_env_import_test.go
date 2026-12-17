package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/rbac"
)

func TestImportStackEnv(t *testing.T) {
	authSvc, roles, h := newMatrixEnv(t)
	for _, name := range []string{"alpha", "beta"} {
		if _, err := h.Stacks.Create(name, "services:\n  app:\n    image: nginx\n", "# keep me\nDB_PASSWORD=old\nPORT=80\n"); err != nil {
			t.Fatal(err)
		}
		if err := h.Deployments.Set(t.Context(), name, "local", "running"); err != nil {
			t.Fatal(err)
		}
	}
	router := NewRouter(h, authSvc, nil, true, nil)
	onAlpha := rbac.Scope{Type: rbac.ScopeStack, Host: "local", Value: "alpha"}
	deployer := signIn(t, authSvc, roles, "deployer-alpha", rbac.RoleDeployer, onAlpha)
	viewer := signIn(t, authSvc, roles, "viewer-global", rbac.RoleViewer, rbac.Global)
	pasted := "# from the old host\nDB_PASSWORD=\"hunter2\"\nPORT=8080\nTZ=UTC\n"

	call := func(token, stack string, body map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/stacks/"+stack+"/env-import", strings.NewReader(string(b)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr
	}

	for _, tt := range []struct {
		name, token, stack string
		want               int
	}{
		{"viewer", viewer, "alpha", http.StatusForbidden},
		{"deployer on another stack", deployer, "beta", http.StatusForbidden},
		{"deployer on the stack", deployer, "alpha", http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if rr := call(tt.token, tt.stack, map[string]any{"content": pasted}); rr.Code != tt.want {
				t.Fatalf("preview %d %s, want %d", rr.Code, rr.Body, tt.want)
			}
		})
	}

	rr := call(deployer, "alpha", map[string]any{"content": pasted})
	if strings.Contains(rr.Body.String(), "hunter2") || strings.Contains(rr.Body.String(), "old") {
		t.Errorf("the preview returns a secret value: %s", rr.Body)
	}
	var preview struct {
		Rows []struct {
			Key, Status, Value, Current string
			Secret                      bool
		} `json:"rows"`
		EnvVersion string `json:"env_version"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	status := map[string]string{}
	for _, r := range preview.Rows {
		status[r.Key] = r.Status
	}
	if status["DB_PASSWORD"] != "changed" || status["PORT"] != "changed" || status["TZ"] != "new" || len(status) != 3 {
		t.Errorf("preview rows %+v", preview.Rows)
	}

	if rr := call(deployer, "alpha", map[string]any{"content": pasted, "apply": true, "replace": []string{"DB_PASSWORD"}, "env_version": "stale"}); rr.Code != http.StatusConflict {
		t.Errorf("apply with a stale version: %d", rr.Code)
	}
	if rr := call(deployer, "alpha", map[string]any{"content": pasted, "apply": true, "replace": []string{"DB_PASSWORD"}, "env_version": preview.EnvVersion}); rr.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", rr.Code, rr.Body)
	}
	d, err := h.Stacks.Get("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if d.Env != "# keep me\nDB_PASSWORD=hunter2\nPORT=80\nTZ=UTC\n" {
		t.Errorf("env after import %q", d.Env)
	}
	if rr := call(viewer, "alpha", map[string]any{"content": pasted, "apply": true, "replace": []string{"PORT"}}); rr.Code != http.StatusForbidden {
		t.Errorf("viewer apply: %d", rr.Code)
	}
	if rr := call(deployer, "alpha", map[string]any{"content": "A=\"open\n"}); rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("unreadable paste: %d", rr.Code)
	}
}
