package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

func TestStagedMountBody(t *testing.T) {
	tests := []struct {
		name         string
		mount        host.StagedMount
		wantUpgrade  bool
		wantRedeploy string
	}{
		{name: "local host", mount: host.StagedMount{HostID: "local", HostName: "Local", Stack: "web"}, wantRedeploy: "Redeploy it:"},
		{name: "agent host", mount: host.StagedMount{HostID: "3f2a", HostName: "edge-1", Stack: "web"}, wantUpgrade: true, wantRedeploy: "redeploy the stack afterwards:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := stagedMountBody(tt.mount).In("en")
			if has := strings.Contains(got, "Upgrade the agent first (Hosts → edge-1 → Upgrade agent)"); has != tt.wantUpgrade {
				t.Errorf("upgrade hint = %v, want %v: %q", has, tt.wantUpgrade, got)
			}
			if !strings.Contains(got, tt.wantRedeploy) {
				t.Errorf("missing %q: %q", tt.wantRedeploy, got)
			}
		})
	}
}

// A failed start-up marking raises the notice for admins; the next start
// that succeeds resolves it.
func TestEnvUncheckedNotice(t *testing.T) {
	ctx := t.Context()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "web", ".env"), []byte("PW=\"secret\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n := notices.NewService(database)
	start := func() bool {
		t.Helper()
		m, err := stacks.NewManager(root, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		m.SetEnvReadingStore(stacks.NewEnvReadingStore(database))
		_ = m.MarkLegacyEnvs(ctx)
		if err := syncEnvUncheckedNotice(ctx, n, m.EnvReadingsUnchecked()); err != nil {
			t.Fatal(err)
		}
		list, err := n.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range list {
			if o.Key == envUncheckedNoticeKey {
				return true
			}
		}
		return false
	}

	if _, err := database.ExecContext(ctx, `CREATE TRIGGER fail_mark BEFORE INSERT ON stack_env_legacy
		BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if !start() {
		t.Error("no notice after the marking failed")
	}
	if _, err := database.ExecContext(ctx, `DROP TRIGGER fail_mark`); err != nil {
		t.Fatal(err)
	}
	if start() {
		t.Error("notice still open after a start that succeeded")
	}
}
