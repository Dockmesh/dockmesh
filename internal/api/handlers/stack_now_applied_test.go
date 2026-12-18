package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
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
