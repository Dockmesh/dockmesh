package main

import (
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/linkguard"
)

// The agent holds back links into its own data and into that of a server
// on the same machine.
func TestGuardOwnPaths(t *testing.T) {
	base := t.TempDir()
	t.Cleanup(func() { linkguard.Set(linkguard.Paths{}) })
	data, dirs := filepath.Join(base, "data"), stackDirs{current: filepath.Join(base, "stacks"), earlier: []string{filepath.Join(base, "old")}}
	guardOwnPaths(data, dirs)
	for path, want := range map[string]linkguard.Place{
		filepath.Join(data, "agent.db"):                 {Own: true},
		filepath.Join(defaultDataDir, "agent.db"):       {Own: true},
		"/etc/dockmesh/secrets.env":                     {Own: true},
		agentEnvFile:                                    {Own: true},
		filepath.Join(base, "stacks", "web", ".env"):    {Stack: "web", Rel: ".env"},
		filepath.Join(base, "old", "web", ".env"):       {Stack: "web", Rel: ".env"},
		filepath.Join(legacyDataDir, "stacks/web/.env"): {Stack: "web", Rel: ".env"},
		filepath.Join(base, "shared", "app.env"):        {},
	} {
		if got := linkguard.Locate(path); got != want {
			t.Errorf("%s: %+v, want %+v", path, got, want)
		}
	}
}
