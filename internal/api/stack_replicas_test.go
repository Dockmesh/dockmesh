package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dockmesh/dockmesh/internal/rbac"
)

func TestFollowFileReplicas(t *testing.T) {
	authSvc, roles, h := newMatrixEnv(t)
	for _, name := range []string{"alpha", "beta"} {
		if _, err := h.Stacks.Create(name, "services:\n  app:\n    image: nginx\n", ""); err != nil {
			t.Fatal(err)
		}
		if err := h.Deployments.Set(t.Context(), name, "local", "running"); err != nil {
			t.Fatal(err)
		}
		if err := h.Stacks.MarkAdopted(name); err != nil {
			t.Fatal(err)
		}
	}
	router := NewRouter(h, authSvc, nil, true, nil)
	onAlpha := rbac.Scope{Type: rbac.ScopeStack, Host: "local", Value: "alpha"}
	deployerOnAlpha := signIn(t, authSvc, roles, "deployer-alpha", rbac.RoleDeployer, onAlpha)
	viewer := signIn(t, authSvc, roles, "viewer-global", rbac.RoleViewer, rbac.Global)

	tests := []struct {
		name, token, stack string
		want               int
		kept               bool
	}{
		{"viewer", viewer, "alpha", http.StatusForbidden, true},
		{"deployer on another stack", deployerOnAlpha, "beta", http.StatusForbidden, true},
		{"deployer on the stack", deployerOnAlpha, "alpha", http.StatusOK, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/stacks/"+tt.stack+"/replicas-from-file", nil)
			req.Header.Set("Authorization", "Bearer "+tt.token)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			if rr.Code != tt.want {
				t.Fatalf("status %d %s, want %d", rr.Code, rr.Body, tt.want)
			}
			if got := h.Stacks.ReplicasKept(tt.stack); got != tt.kept {
				t.Errorf("kept = %v, want %v", got, tt.kept)
			}
		})
	}
}
