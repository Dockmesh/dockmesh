package handlers

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

func TestRemovedAgentInstallScript(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	rec := httptest.NewRecorder()
	url := "/install/agent.sh?token=" + strings.Repeat("A", 43)
	(&Handlers{}).AgentInstallScript(rec, httptest.NewRequest(http.MethodGet, url, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d; curl -f would hide the message", rec.Code)
	}
	cmd := exec.Command(bash)
	cmd.Stdin = rec.Body
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err == nil {
		t.Error("the old install command would report success")
	}
	if !strings.Contains(stderr.String(), "Hosts > Add host") || stdout.Len() > 0 {
		t.Errorf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}
