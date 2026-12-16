package main

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/notices"
)

func TestReportInterrupted(t *testing.T) {
	const failure = "start demo-web-1: port is in use"
	tests := []struct {
		name      string
		swap      compose.InterruptedSwap
		severity  notices.Severity
		wantBody  string
		wantAudit int
	}{
		{"finished", compose.InterruptedSwap{Service: "web", Container: "demo-web-1", Outcome: compose.SwapFinished}, notices.SevInfo, "kept their volumes", 1},
		{"undone", compose.InterruptedSwap{Service: "web", Container: "demo-web-1", Outcome: compose.SwapUndone}, notices.SevInfo, "kept their volumes", 1},
		{"finished but not started", compose.InterruptedSwap{Service: "web", Container: "demo-web-1", Outcome: compose.SwapFinished, Error: failure}, notices.SevWarning, failure, 1},
		{"left alone", compose.InterruptedSwap{Service: "web", Container: "demo-web-1", Error: failure}, notices.SevWarning, failure, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database, err := dbtest.Open(filepath.Join(t.TempDir(), "dockmesh.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			a := audit.NewService(database, filepath.Join(t.TempDir(), "genesis"))
			n := notices.NewService(database)
			reportInterrupted(n, a)(t.Context(), "local", "Local", "demo", []compose.InterruptedSwap{tt.swap})

			open, err := n.Open(t.Context())
			if err != nil || len(open) != 1 {
				t.Fatalf("notices = %+v, %v", open, err)
			}
			if body := open[0].Body; open[0].Severity != tt.severity || !strings.Contains(body, "demo-web-1") || !strings.Contains(body, tt.wantBody) {
				t.Errorf("notice %s: %s", open[0].Severity, body)
			}
			entries, err := a.ListFiltered(t.Context(), audit.ListFilter{Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			got := 0
			for _, e := range entries {
				if e.Action == audit.ActionRedeployResolved && e.Target == "demo" {
					got++
				}
			}
			if got != tt.wantAudit {
				t.Errorf("%d audit entries, want %d: %+v", got, tt.wantAudit, entries)
			}
		})
	}
}

func TestWatchInterruptedAfterDockerIsBack(t *testing.T) {
	var up atomic.Bool
	runs := make(chan struct{}, 10)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go watchInterrupted(ctx, up.Load, time.Millisecond, func() { runs <- struct{}{} })
	for range 2 {
		select {
		case <-runs:
			t.Fatal("ran while Docker was down")
		case <-time.After(20 * time.Millisecond):
		}
		up.Store(true)
		select {
		case <-runs:
		case <-time.After(5 * time.Second):
			t.Fatal("did not run after Docker came back")
		}
		up.Store(false)
		// The watcher has to see it down before it counts as back.
		time.Sleep(20 * time.Millisecond)
	}
}
