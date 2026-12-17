package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

func dockmeshContainer(stack string) container.Summary {
	return container.Summary{State: container.StateRunning, Labels: map[string]string{
		compose.LabelProject: stack, compose.LabelService: "web", compose.LabelManaged: "true"}}
}

type recorderEnv struct {
	ds      *stacks.DeploymentStore
	rec     *stackHostRecorder
	audit   *audit.Service
	notices *notices.Service
	hosts   []host.Info
	running map[string][]container.Summary // by host; a host missing here can't be listed
}

func newRecorderEnv(t *testing.T, names ...string) *recorderEnv {
	t.Helper()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	for _, n := range names {
		if _, err := mgr.Create(n, "services:\n  web:\n    image: nginx\n", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := stacks.NewHistoryStore(database).Record(t.Context(), n, "agent-1", "x", "", "", nil); err != nil {
			t.Fatal(err)
		}
	}
	e := &recorderEnv{
		ds:      stacks.NewDeploymentStore(database),
		audit:   audit.NewService(database, filepath.Join(t.TempDir(), "genesis")),
		notices: notices.NewService(database),
		running: map[string][]container.Summary{},
	}
	if err := e.ds.MarkUnrecordedHosts(t.Context(), mgr); err != nil {
		t.Fatal(err)
	}
	e.rec = &stackHostRecorder{
		deployments: e.ds,
		stacks:      mgr,
		hosts:       func(context.Context) ([]host.Info, error) { return e.hosts, nil },
		containers: func(_ context.Context, id string) ([]container.Summary, error) {
			cs, ok := e.running[id]
			if !ok {
				return nil, errors.New("agent offline")
			}
			return cs, nil
		},
		audit:   e.audit,
		notices: e.notices,
	}
	return e
}

func (e *recorderEnv) auditEntries(t *testing.T) []audit.Entry {
	t.Helper()
	entries, err := e.audit.ListFiltered(t.Context(), audit.ListFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var out []audit.Entry
	for _, en := range entries {
		if en.Action == audit.ActionStackHostRecorded {
			out = append(out, en)
		}
	}
	return out
}

// An agent that is offline at the start keeps the stacks waiting; once it
// connects, the stack running only there gets it as its host, with an
// audit entry and a notice, and the one running on two hosts stays without.
func TestStackHostRecorderWaitsForOfflineAgent(t *testing.T) {
	e := newRecorderEnv(t, "shop", "wiki", "blog")
	e.hosts = []host.Info{
		{ID: "local", Name: "Local", Kind: "local", Status: "online"},
		{ID: "agent-1", Name: "edge-1", Kind: "agent", Status: "offline"},
		{ID: "agent-2", Name: "edge-2", Kind: "agent", Status: "revoked"},
		{ID: "agent-3", Name: "edge-3", Kind: "agent", Status: "pending"},
	}
	e.running["local"] = []container.Summary{dockmeshContainer("wiki")}

	if !e.rec.run(t.Context()) {
		t.Fatal("nothing waits while agent-1 is offline")
	}
	if host, _ := e.ds.HostOf(t.Context(), "wiki"); host != "" {
		t.Fatalf("wiki got %q before agent-1 was listed", host)
	}

	e.hosts[1].Status = "online"
	e.running["agent-1"] = []container.Summary{dockmeshContainer("shop"), dockmeshContainer("wiki")}
	if e.rec.run(t.Context()) {
		t.Fatal("stacks still wait with every host listed")
	}
	for stack, want := range map[string]string{"shop": "agent-1", "wiki": "", "blog": ""} {
		if got, err := e.ds.HostOf(t.Context(), stack); err != nil || got != want {
			t.Errorf("%s: host %q (%v), want %q", stack, got, err, want)
		}
	}
	entries := e.auditEntries(t)
	if len(entries) != 1 || entries[0].Target != "shop" || !strings.Contains(entries[0].Details, "agent-1") {
		t.Errorf("audit entries %+v", entries)
	}
	open, err := e.notices.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Key != hostRecordedNoticePrefix+"shop" || open[0].Severity != notices.SevInfo ||
		!strings.Contains(open[0].Title, "edge-1") || open[0].Link != "/stacks/shop" {
		t.Errorf("notices %+v", open)
	}

	if e.rec.run(t.Context()) || len(e.auditEntries(t)) != 1 {
		t.Error("a later run did something")
	}
}

// Agents connecting while a run lists the hosts add one more pass, not one
// each.
func TestStackHostRecorderFoldsCalls(t *testing.T) {
	e := newRecorderEnv(t, "shop")
	e.hosts = []host.Info{{ID: "local", Kind: "local", Status: "online"}, {ID: "agent-1", Kind: "agent", Status: "offline"}}
	entered, release := make(chan struct{}), make(chan struct{})
	var listings atomic.Int32
	list := e.rec.containers
	e.rec.containers = func(ctx context.Context, id string) ([]container.Summary, error) {
		if id == "local" && listings.Add(1) == 1 {
			close(entered)
			<-release
		}
		return list(ctx, id)
	}
	done := make(chan bool)
	go func() { done <- e.rec.run(t.Context()) }()
	<-entered
	for range 5 {
		if !e.rec.run(t.Context()) {
			t.Error("a call during a run reported nothing waiting")
		}
	}
	close(release)
	if !<-done {
		t.Error("the run reported nothing waiting with agent-1 offline")
	}
	if n := listings.Load(); n != 2 {
		t.Errorf("%d passes, want 2", n)
	}
}
