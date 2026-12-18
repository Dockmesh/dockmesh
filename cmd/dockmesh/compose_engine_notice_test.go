package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/notices"
)

func TestClassicEngineNotice(t *testing.T) {
	ctx := t.Context()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	for _, a := range [][2]string{{"agent-1", "edge-1"}, {"agent-2", "edge-2"}} {
		if _, err := database.ExecContext(ctx, `INSERT INTO agents (id, name, status) VALUES (?, ?, 'offline')`, a[0], a[1]); err != nil {
			t.Fatal(err)
		}
	}
	engines, err := host.LoadEngines(ctx, database)
	if err != nil {
		t.Fatal(err)
	}
	reg := host.NewRegistry(nil, agents.NewService(database, nil, "http://dockmesh.test", ""))
	reg.SetEngines(engines)
	n := notices.NewService(database)
	watchClassicEngineNotice(n, reg, engines)
	notice := func() *notices.Notice {
		t.Helper()
		open, err := n.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := range open {
			if open[i].Key == classicEngineNoticeKey {
				return &open[i]
			}
		}
		return nil
	}

	n.RunChecks(ctx)
	if got := notice(); got != nil {
		t.Fatalf("notice on a new install, where every host uses compose: %+v", got)
	}
	for id, e := range map[string]compose.Engine{"local": compose.EngineClassic, "agent-2": compose.EngineClassic, "agent-1": compose.EngineCompose} {
		if err := engines.Set(ctx, id, e); err != nil {
			t.Fatal(err)
		}
	}
	got := notice()
	for range 2 {
		n.RunChecks(ctx)
		if again := notice(); again == nil || again.ID != got.ID || again.Body != got.Body {
			t.Fatalf("a start replaced the notice: %+v, was %+v", again, got)
		}
	}
	if got == nil || got.Severity != notices.SevInfo || got.Link != "/hosts" || !strings.Contains(got.Title, ": 2") {
		t.Fatalf("notice with two classic hosts: %+v", got)
	}
	if !strings.Contains(got.Body, "- Local\n") || !strings.Contains(got.Body, "- edge-2\n") || strings.Contains(got.Body, "edge-1") ||
		!strings.Contains(got.Body, "0.8.0") {
		t.Errorf("body:\n%s", got.Body)
	}

	if err := engines.Forget(ctx, "agent-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `DELETE FROM agents WHERE id = 'agent-2'`); err != nil {
		t.Fatal(err)
	}
	if err := engines.Set(ctx, "local", compose.EngineCompose); err != nil {
		t.Fatal(err)
	}
	if got := notice(); got != nil {
		t.Errorf("notice open with every host on compose: %+v", got)
	}

	if err := engines.Set(ctx, "local", compose.EngineClassic); err != nil {
		t.Fatal(err)
	}
	if got := notice(); got == nil || !strings.Contains(got.Body, "- Local\n") {
		t.Errorf("notice after switching back: %+v", got)
	}
}
