package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/globalenv"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/notifications"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

type gitFakeHost struct {
	host.Host
	id      string
	deploys []string
}

func (f *gitFakeHost) ID() string { return f.id }
func (f *gitFakeHost) DeployStack(_ context.Context, _, composeYAML, env string) (*compose.DeployResult, error) {
	f.deploys = append(f.deploys, composeYAML+"\n"+env)
	return &compose.DeployResult{}, nil
}

// createdForServer is a deployment store with stack web created for the
// server.
func createdForServer(t *testing.T, database *sql.DB) *stacks.DeploymentStore {
	t.Helper()
	ds := stacks.NewDeploymentStore(database)
	if err := ds.SetTarget(t.Context(), "web", "local", ""); err != nil {
		t.Fatal(err)
	}
	return ds
}

type gitFakeHosts map[string]*gitFakeHost

func (h gitFakeHosts) Pick(id string) (host.Host, error) {
	if f, ok := h[id]; ok {
		return f, nil
	}
	return nil, host.ErrAgentOffline
}

func TestGitDeployTargetsStackHost(t *testing.T) {
	tests := []struct {
		name     string
		deployed string // deployment row host, "" = none
		target   string // creation target, "" = none
		wantHost string
		wantErr  bool
	}{
		{name: "deployed on agent", deployed: "agent1", wantHost: "agent1"},
		{name: "created for agent", target: "agent1", wantHost: "agent1"},
		{name: "created for the server", target: "local", wantHost: "local"},
		{name: "agent offline", deployed: "agent2", wantHost: "agent2", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			mgr, err := stacks.NewManager(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			if _, err := mgr.Create("web", "services:\n  web:\n    image: nginx\n", "A=1\n"); err != nil {
				t.Fatal(err)
			}
			deps := stacks.NewDeploymentStore(database)
			if tt.deployed != "" {
				if err := deps.Set(ctx, "web", tt.deployed, "deployed"); err != nil {
					t.Fatal(err)
				}
			}
			if tt.target != "" {
				if err := deps.SetTarget(ctx, "web", tt.target, ""); err != nil {
					t.Fatal(err)
				}
			}
			hosts := gitFakeHosts{"local": {id: "local"}, "agent1": {id: "agent1"}}
			history := stacks.NewHistoryStore(database)
			g := &gitDeployer{
				stacks: mgr, deployments: deps, history: history, hosts: hosts,
				globals: func(context.Context) ([]globalenv.Var, error) {
					return []globalenv.Var{{Key: "GLOBAL", Value: "g"}}, nil
				},
			}
			_, err = g.deploy(ctx, "web")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			for id, h := range hosts {
				want := 0
				if id == tt.wantHost && !tt.wantErr {
					want = 1
				}
				if len(h.deploys) != want {
					t.Errorf("deploys on %s = %d, want %d", id, len(h.deploys), want)
				}
				for _, d := range h.deploys {
					if !strings.Contains(d, "GLOBAL=g") {
						t.Errorf("deploy on %s without global env: %q", id, d)
					}
				}
			}
			dep, err := deps.Get(ctx, "web")
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tt.wantErr && tt.deployed == "" && dep != nil:
				t.Errorf("deployment row written for a failed deploy: %+v", dep)
			case !tt.wantErr && (dep == nil || dep.HostID != tt.wantHost):
				t.Errorf("deployment row = %+v, want host %s", dep, tt.wantHost)
			}
			entries, err := history.List(ctx, "web", 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].HostID != tt.wantHost {
				t.Fatalf("history = %+v, want one entry on %s", entries, tt.wantHost)
			}
		})
	}
}

type timedOutHost struct {
	host.Host
	expire context.CancelFunc
}

func (h *timedOutHost) ID() string { return "local" }
func (h *timedOutHost) DeployStack(ctx context.Context, _, _, _ string) (*compose.DeployResult, error) {
	h.expire()
	return nil, ctx.Err()
}

type oneHost struct{ host.Host }

func (o oneHost) Pick(string) (host.Host, error) { return o.Host, nil }

func TestGitDeployThatRanOutOfTimeIsRecorded(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err := mgr.Create("web", "services:\n  web:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	history := stacks.NewHistoryStore(database)
	g := &gitDeployer{
		stacks: mgr, deployments: createdForServer(t, database), history: history,
		hosts: oneHost{&timedOutHost{expire: cancel}},
	}
	if _, err := g.deploy(ctx, "web"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the deploy's", err)
	}
	entries, err := history.List(t.Context(), "web", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("history = %+v, want the failed deploy", entries)
	}
}

// A stack that lost its host, or never had one, must not land on the
// server by itself.
func TestGitDeployNeedsARecordedHost(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err := mgr.Create("web", "services:\n  web:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	hosts := gitFakeHosts{"local": {id: "local"}}
	if _, err := database.Exec(`INSERT INTO users (id, username, password) VALUES ('u1', 'u1', 'x')`); err != nil {
		t.Fatal(err)
	}
	notifs := notifications.NewService(database)
	notifs.SetUserDirectory(allUsers{})
	notifs.SetAccessChecker(allowAll{})
	g := &gitDeployer{stacks: mgr, deployments: stacks.NewDeploymentStore(database), hosts: hosts, notifs: notifs}
	if _, err := g.deploy(t.Context(), "web"); !errors.Is(err, errNoHost) {
		t.Errorf("deploy: %v", err)
	}
	if _, err := g.deployNow(t.Context(), "web"); !errors.Is(err, errNoHost) {
		t.Errorf("pending deploy: %v", err)
	}
	if n := len(hosts["local"].deploys); n != 0 {
		t.Errorf("%d deploys on the server", n)
	}
	var told int
	if err := database.QueryRow(`SELECT COUNT(*) FROM notifications WHERE body LIKE '%no host%'`).Scan(&told); err != nil || told != 2 {
		t.Errorf("%d notifications, %v, want one per refused deploy", told, err)
	}
}

func TestGitDeployOverrideFromCheckedFiles(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, mgr *stacks.Manager, dir string)
		wantErr error
	}{
		{"confirmed override", func(t *testing.T, mgr *stacks.Manager, _ string) {
			if err := mgr.RecordOverride("web", "prod"); err != nil {
				t.Fatal(err)
			}
		}, nil},
		{"override never deployed by hand", func(*testing.T, *stacks.Manager, string) {}, stacks.ErrOverrideUnconfirmed},
		{"override changed outside", func(t *testing.T, mgr *stacks.Manager, dir string) {
			if err := mgr.RecordOverride("web", "prod"); err != nil {
				t.Fatal(err)
			}
			writeGitTestFile(t, dir, "compose.prod.yaml", "services:\n  web:\n    privileged: true\n")
		}, stacks.ErrModifiedOutside},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			mgr, err := stacks.NewManager(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			mgr.SetSumStore(stacks.NewSumStore(database))
			if _, err := mgr.Create("web", "services:\n  web:\n    image: nginx\n    volumes: [\"./data:/data\"]\n", ""); err != nil {
				t.Fatal(err)
			}
			dir, _ := mgr.Dir("web")
			writeGitTestFile(t, dir, "compose.prod.yaml", "services:\n  web:\n    image: nginx:prod\n")
			writeGitTestFile(t, dir, stacks.MetaFileName, `{"active_environment":"prod"}`)
			if err := mgr.AcceptExternal(ctx, "web"); err != nil {
				t.Fatal(err)
			}
			tt.prepare(t, mgr, dir)
			local := &gitFakeHost{id: "local"}
			g := &gitDeployer{stacks: mgr, deployments: createdForServer(t, database), hosts: gitFakeHosts{"local": local}}
			_, err = g.deploy(ctx, "web")
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) || len(local.deploys) != 0 {
					t.Fatalf("err = %v, deploys %d; want %v and none", err, len(local.deploys), tt.wantErr)
				}
				return
			}
			if err != nil || len(local.deploys) != 1 {
				t.Fatalf("err = %v, deploys %d", err, len(local.deploys))
			}
			d := local.deploys[0]
			if !strings.Contains(d, "nginx:prod") || !strings.Contains(d, filepath.Join(dir, "data")) {
				t.Errorf("deployed compose lacks the override or the stack-dir bind:\n%s", d)
			}
		})
	}
}

func writeGitTestFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGitDeploySkipsMigratingStack(t *testing.T) {
	ctx := context.Background()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	mgr.SetSumStore(stacks.NewSumStore(database))
	if _, err := mgr.Create("web", "services:\n  web:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	for _, migrating := range []bool{true, false} {
		local := &gitFakeHost{id: "local"}
		g := &gitDeployer{
			stacks: mgr, deployments: createdForServer(t, database), hosts: gitFakeHosts{"local": local},
			migrating: func(context.Context, string) (bool, error) { return migrating, nil },
		}
		_, err := g.deploy(ctx, "web")
		if migrating != errors.Is(err, migration.ErrMigrationActive) {
			t.Fatalf("migrating %v: err = %v", migrating, err)
		}
		if want := map[bool]int{true: 0, false: 1}[migrating]; len(local.deploys) != want {
			t.Fatalf("migrating %v: deploys %d, want %d", migrating, len(local.deploys), want)
		}
	}
}
