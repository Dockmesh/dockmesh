package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

func TestSetStackEnvReading(t *testing.T) {
	authSvc, roles, h := newMatrixEnv(t)
	for name, env := range map[string]string{"alpha": "PW=\"x\"\n", "beta": "PW=\"x\"\n", "broken": "A=x${y\n"} {
		if _, err := h.Stacks.Create(name, "services:\n  app:\n    image: nginx\n", env); err != nil {
			t.Fatal(err)
		}
		if err := h.Stacks.SetEnvReading(t.Context(), name, envfile.Legacy); err != nil {
			t.Fatal(err)
		}
		if err := h.Deployments.Set(t.Context(), name, "local", "running"); err != nil {
			t.Fatal(err)
		}
	}
	router := NewRouter(h, authSvc, nil, true, nil)
	onAlpha := rbac.Scope{Type: rbac.ScopeStack, Host: "local", Value: "alpha"}
	deployerOnAlpha := signIn(t, authSvc, roles, "deployer-alpha", rbac.RoleDeployer, onAlpha)
	viewer := signIn(t, authSvc, roles, "viewer-global", rbac.RoleViewer, rbac.Global)
	admin := signIn(t, authSvc, roles, "admin-global", rbac.RoleAdmin, rbac.Global)

	tests := []struct {
		name, token, stack, body string
		want                     int
		reading                  envfile.Reading
	}{
		{"viewer", viewer, "alpha", `{"reading":"compose"}`, http.StatusForbidden, envfile.Legacy},
		{"deployer on another stack", deployerOnAlpha, "beta", `{"reading":"compose"}`, http.StatusForbidden, envfile.Legacy},
		{"unknown reading", deployerOnAlpha, "alpha", `{"reading":"shell"}`, http.StatusBadRequest, envfile.Legacy},
		{"unreadable under compose", admin, "broken", `{"reading":"compose"}`, http.StatusUnprocessableEntity, envfile.Legacy},
		{"deployer on the stack", deployerOnAlpha, "alpha", `{"reading":"compose"}`, http.StatusOK, envfile.Compose},
		{"back to legacy", admin, "beta", `{"reading":"legacy"}`, http.StatusOK, envfile.Legacy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/stacks/"+tt.stack+"/env-reading", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tt.token)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			if rr.Code != tt.want {
				t.Fatalf("status %d %s, want %d", rr.Code, rr.Body, tt.want)
			}
			if got := h.Stacks.EnvReading(t.Context(), tt.stack); got != tt.reading {
				t.Errorf("reading = %s, want %s", got, tt.reading)
			}
		})
	}
}

func TestGetStackShowsLegacyKeysNotValues(t *testing.T) {
	authSvc, roles, h := newMatrixEnv(t)
	if _, err := h.Stacks.Create("alpha", "services:\n  app:\n    image: nginx\n", "PW=\"hunter2\"\nOK=1\n"); err != nil {
		t.Fatal(err)
	}
	if err := h.Stacks.SetEnvReading(t.Context(), "alpha", envfile.Legacy); err != nil {
		t.Fatal(err)
	}
	router := NewRouter(h, authSvc, nil, true, nil)
	for _, tt := range []struct {
		role     string
		wantKeys bool
	}{{rbac.RoleAdmin, true}, {rbac.RoleViewer, false}} {
		t.Run(tt.role, func(t *testing.T) {
			token := signIn(t, authSvc, roles, "u-"+tt.role, tt.role, rbac.Global)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks/alpha", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			body := rr.Body.String()
			if rr.Code != http.StatusOK || !strings.Contains(body, `"env_reading":"legacy"`) {
				t.Fatalf("status %d %s", rr.Code, body)
			}
			if got := strings.Contains(body, `"env_reading_keys":["PW"]`); got != tt.wantKeys {
				t.Errorf("keys shown = %v, want %v: %s", got, tt.wantKeys, body)
			}
			if !tt.wantKeys && strings.Contains(body, "hunter2") {
				t.Error("a caller who may not read .env gets a value")
			}
		})
	}
}
