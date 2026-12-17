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
	tests := []struct {
		name    string
		query   string
		applied []compose.KeyWarning
		want    bool
	}{
		{"nothing applies", "", nil, true},
		{"not confirmed", "", applied, false},
		{"confirmed", "?settings_confirmed=1", applied, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			if got := nowAppliedConfirmed(rr, httptest.NewRequest(http.MethodPost, "/stacks/app/deploy"+tt.query, nil), tt.applied); got != tt.want {
				t.Fatalf("confirmed = %v, want %v", got, tt.want)
			}
			if tt.want {
				return
			}
			var body struct {
				Code     string               `json:"code"`
				Settings []compose.KeyWarning `json:"settings"`
			}
			if rr.Code != http.StatusConflict || json.Unmarshal(rr.Body.Bytes(), &body) != nil || body.Code != "settings_now_apply" ||
				len(body.Settings) != 1 || body.Settings[0].Key != "mem_limit" {
				t.Errorf("answer %d %s", rr.Code, rr.Body)
			}
		})
	}
}
