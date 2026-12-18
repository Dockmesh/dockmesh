package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
)

func TestNowAppliedConfirmed(t *testing.T) {
	applied := []compose.KeyWarning{{Service: "db", Key: "mem_limit", Message: "The container runs without this limit."}}
	more := append([]compose.KeyWarning{{Service: "db", Key: "privileged", Message: "The container runs unprivileged."}}, applied...)
	scope := []string{"local", "app", "compose-sum", "env-sum"}
	tests := []struct {
		name    string
		query   string
		applied []compose.KeyWarning
		want    bool
	}{
		{"nothing applies", "", nil, true},
		{"not confirmed", "", applied, false},
		{"confirmed", "?settings_confirmed=" + settingsToken(scope, applied), applied, true},
		{"same list in another order", "?settings_confirmed=" + settingsToken(scope, []compose.KeyWarning{more[1], more[0]}), more, true},
		{"confirmed without the token", "?settings_confirmed=1", applied, false},
		{"a setting added after the 409", "?settings_confirmed=" + settingsToken(scope, applied), more, false},
		{"same list for another stack", "?settings_confirmed=" + settingsToken([]string{"local", "other", "compose-sum", "env-sum"}, applied), applied, false},
		{"same list for another host", "?settings_confirmed=" + settingsToken([]string{"agent-1", "app", "compose-sum", "env-sum"}, applied), applied, false},
		{"same list, compose.yaml changed since", "?settings_confirmed=" + settingsToken([]string{"local", "app", "older-sum", "env-sum"}, applied), applied, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			if got := nowAppliedConfirmed(rr, httptest.NewRequest(http.MethodPost, "/stacks/app/deploy"+tt.query, nil), scope, tt.applied); got != tt.want {
				t.Fatalf("confirmed = %v, want %v", got, tt.want)
			}
			if tt.want {
				return
			}
			var body struct {
				Code     string               `json:"code"`
				Settings []compose.KeyWarning `json:"settings"`
				Token    string               `json:"settings_token"`
			}
			if rr.Code != http.StatusConflict || json.Unmarshal(rr.Body.Bytes(), &body) != nil || body.Code != "settings_now_apply" ||
				len(body.Settings) != len(tt.applied) || body.Token != settingsToken(scope, tt.applied) {
				t.Errorf("answer %d %s", rr.Code, rr.Body)
			}
		})
	}
}

type listErrHost struct {
	recordingHost
	err error
}

func (f *listErrHost) ListContainers(context.Context, bool) ([]container.Summary, error) {
	return nil, f.err
}

// A deploy right after a Docker restart must answer like the deploy itself
// (503 "docker daemon unavailable"), not 502 from the settings check.
func TestConfirmNowAppliedDaemonUnavailable(t *testing.T) {
	cli, err := client.New(client.WithHost("unix://" + filepath.Join(t.TempDir(), "no-docker.sock")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	_, connErr := cli.Ping(context.Background(), client.PingOptions{})
	if !client.IsErrConnectionFailed(connErr) {
		t.Fatalf("ping of a missing socket: %v is not a connection failure", connErr)
	}
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantError  string
	}{
		{"daemon marked down", host.ErrNoDocker, http.StatusServiceUnavailable, "docker daemon unavailable"},
		{"daemon not answering yet", connErr, http.StatusServiceUnavailable, "docker daemon unavailable"},
		{"agent offline", host.ErrAgentOffline, http.StatusServiceUnavailable, "agent offline"},
		{"anything else", errors.New("permission denied"), http.StatusBadGateway, "could not check which settings the deploy starts to apply"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &Handlers{}
			target := &listErrHost{recordingHost: recordingHost{id: "local"}, err: tt.err}
			ctx := compose.WithEngine(context.Background(), compose.EngineCompose)
			req := httptest.NewRequest(http.MethodPost, "/stacks/app/deploy", nil).WithContext(ctx)
			for _, call := range []struct {
				name string
				run  func(http.ResponseWriter) bool
			}{
				{"single", func(w http.ResponseWriter) bool {
					_, ok := h.confirmNowApplied(w, req, target, "app", "services: {web: {image: busybox}}\n", "")
					return ok
				}},
				{"with dependencies", func(w http.ResponseWriter) bool {
					_, ok := h.confirmNowAppliedWithDeps(w, req, target, "app", "services: {web: {image: busybox}}\n", "", nil)
					return ok
				}},
			} {
				rr := httptest.NewRecorder()
				if call.run(rr) {
					t.Fatalf("%s: deploy allowed although the check failed", call.name)
				}
				var body struct {
					Error string `json:"error"`
				}
				_ = json.Unmarshal(rr.Body.Bytes(), &body)
				if rr.Code != tt.wantStatus || body.Error != tt.wantError {
					t.Errorf("%s: %d %q, want %d %q", call.name, rr.Code, body.Error, tt.wantStatus, tt.wantError)
				}
			}
		})
	}
}
