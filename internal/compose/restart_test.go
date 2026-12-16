package compose

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRestartPolicyPerEngine(t *testing.T) {
	tests := []struct{ name, restart, policy, classic, compose string }{
		{"policy only", "", "condition: on-failure, max_attempts: 3", "", "on-failure:3"},
		{"any", "", "condition: any", "", "always"},
		{"both", "unless-stopped", "condition: any", "unless-stopped", "always"},
		{"delay only", "always", "delay: 5s", "always", "always"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			yaml := "services:\n  web:\n    image: x\n    deploy: {restart_policy: {" + tt.policy + "}}\n"
			if tt.restart != "" {
				yaml += "    restart: " + tt.restart + "\n"
			}
			if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			for engine, want := range map[Engine]string{EngineClassic: tt.classic, EngineCompose: tt.compose} {
				proj, err := LoadProject(WithEngine(t.Context(), engine), dir, "s", "")
				if err != nil {
					t.Fatal(err)
				}
				if got := proj.Services["web"].Restart; got != want {
					t.Errorf("%s: restart is %q, want %q", engine, got, want)
				}
			}
		})
	}
}
