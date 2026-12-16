package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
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

// A failure stays open through a successful deploy, with its current
// reason, until a later look finds the stack clean.
func TestFailedSwapNoticeLifecycle(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	n := notices.NewService(database)
	hook := reportInterrupted(n, audit.NewService(database, filepath.Join(t.TempDir(), "genesis")))
	open := func() string {
		t.Helper()
		list, err := n.Open(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, o := range list {
			out = append(out, o.Body)
		}
		return strings.Join(out, "\n")
	}
	for _, reason := range []string{"first reason", "second reason", "second reason"} {
		hook(t.Context(), "local", "Local", "demo", []compose.InterruptedSwap{{Container: "demo-web-1", Error: reason}})
		if err := n.Resolve(t.Context(), interruptedNoticeKey("local", "demo")); err != nil {
			t.Fatal(err)
		}
		if got := open(); !strings.Contains(got, reason) || strings.Count(got, "demo-web-1") != 1 {
			t.Errorf("after %q: %s", reason, got)
		}
	}
	hook(t.Context(), "local", "Local", "demo", []compose.InterruptedSwap{{Container: "demo-web-1", Outcome: compose.SwapSkipped}})
	if got := open(); !strings.Contains(got, "second reason") {
		t.Errorf("a skipped look closed the notice: %q", got)
	}
	hook(t.Context(), "local", "Local", "demo", nil)
	if got := open(); got != "" {
		t.Errorf("still open: %s", got)
	}
}

func TestSweepOnlyItsOwnStacks(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	store := stacks.NewDeploymentStore(database)
	for stack, d := range map[string][2]string{
		"mine": {"local", "deployed"}, "stopped": {"local", "stopped"}, "elsewhere": {"agent1", "deployed"},
		"deleted": {"local", stacks.DeploymentDeletePending}, "busy": {"local", "deployed"},
	} {
		if err := store.Set(t.Context(), stack, d[0], d[1]); err != nil {
			t.Fatal(err)
		}
	}
	locks := stacklock.New()
	n := notices.NewService(database)
	sweep := &interruptedSweep{hosts: host.NewFixedRegistry(), locks: locks, deployments: store, notices: n}
	if _, err := locks.TryLock(stacklock.HostKey("local", "busy"), stacklock.OpDeploy); err != nil {
		t.Fatal(err)
	}
	for stack, ok := range map[string]bool{"mine": true, "stopped": true, "elsewhere": false, "deleted": false, "unknown": false, "busy": false} {
		release, err := sweep.lock(t.Context(), "local")(stack)
		if (err == nil) != ok {
			t.Errorf("%s: %v, want allowed = %v", stack, err, ok)
		}
		if err == nil {
			release()
		}
		if stack == "busy" {
			continue
		}
		again, err := locks.TryLock(stacklock.HostKey("local", stack), stacklock.OpDeploy)
		if err != nil {
			t.Fatalf("%s: lock kept: %v", stack, err)
		}
		again()
	}

	hook := reportInterrupted(n, audit.NewService(database, filepath.Join(t.TempDir(), "genesis")))
	for _, stack := range []string{"mine", "elsewhere", "unknown"} {
		hook(t.Context(), "local", "Local", stack, []compose.InterruptedSwap{{Container: "c", Error: "x"}, {Container: "d", Outcome: compose.SwapUndone}})
	}
	again, err := sweep.openNotices(t.Context(), "local")
	if err != nil || !slices.Equal(again, []string{"mine"}) {
		t.Errorf("stacks to look at again = %v, %v", again, err)
	}
	if open, err := n.Open(t.Context()); err != nil || len(open) != 2 {
		t.Errorf("open notices = %+v, %v, want the two of stack mine", open, err)
	}
}

func TestWatchInterruptedRepeats(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runs := make(chan string)
	go watchInterrupted(ctx, time.Millisecond, func() []string { return []string{"local", "a1"} }, func(ctx context.Context, id string) {
		select {
		case runs <- id:
		case <-ctx.Done():
		}
	})
	seen := map[string]int{}
	for seen["local"] < 2 || seen["a1"] < 2 {
		select {
		case id := <-runs:
			seen[id]++
		case <-time.After(5 * time.Second):
			t.Fatalf("stopped looking after %v", seen)
		}
	}
}
