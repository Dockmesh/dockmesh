package stacks

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
)

func ownContainer(stack, hostID string, running bool) ContainerInfo {
	return ContainerInfo{HostID: hostID, Running: running, Labels: map[string]string{
		labelComposeProject: stack, "com.docker.compose.service": "web", labelManaged: "true"}}
}

// foreignContainer is a compose project of the same name started without
// Dockmesh, e.g. with the docker CLI by someone with access to that host.
func foreignContainer(stack, hostID string) ContainerInfo {
	return ContainerInfo{HostID: hostID, Running: true, Labels: map[string]string{
		labelComposeProject: stack, "com.docker.compose.service": "web"}}
}

func hostRecordEnv(t *testing.T, names ...string) (*sql.DB, *DeploymentStore, *Manager) {
	t.Helper()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	mgr, err := NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	for _, n := range names {
		if _, err := mgr.Create(n, "services:\n  web:\n    image: nginx\n", ""); err != nil {
			t.Fatal(err)
		}
	}
	return database, NewDeploymentStore(database), mgr
}

func TestRecordUnrecordedHosts(t *testing.T) {
	tests := []struct {
		name       string
		containers []ContainerInfo
		incomplete bool
		before     func(t *testing.T, ds *DeploymentStore, mgr *Manager)
		wantHost   string // recorded host, "" for none
		wantStatus string
		wantWait   bool // still listed afterwards
	}{
		{name: "exactly one host", containers: []ContainerInfo{ownContainer("app", "agent-1", true), ownContainer("app", "agent-1", false)},
			wantHost: "agent-1", wantStatus: "deployed"},
		{name: "on the server", containers: []ContainerInfo{ownContainer("app", "local", true)}, wantHost: "local", wantStatus: "deployed"},
		{name: "stopped containers", containers: []ContainerInfo{ownContainer("app", "agent-1", false)}, wantHost: "agent-1", wantStatus: "stopped"},
		{name: "several hosts", containers: []ContainerInfo{ownContainer("app", "local", true), ownContainer("app", "agent-1", true)}},
		{name: "several hosts, one not listed", incomplete: true,
			containers: []ContainerInfo{ownContainer("app", "local", true), ownContainer("app", "agent-1", true)}},
		{name: "no host"},
		{name: "no host, one not listed", incomplete: true, wantWait: true},
		{name: "one host, another not listed", incomplete: true, containers: []ContainerInfo{ownContainer("app", "agent-1", true)}, wantWait: true},
		{name: "same name started outside Dockmesh", containers: []ContainerInfo{foreignContainer("app", "agent-1")}},
		{name: "same name outside Dockmesh next to the stack's own",
			containers: []ContainerInfo{foreignContainer("app", "agent-1"), ownContainer("app", "local", true)}, wantHost: "local", wantStatus: "deployed"},
		{name: "Dockmesh helper with the project label", containers: []ContainerInfo{{HostID: "agent-1", Labels: map[string]string{
			labelComposeProject: "app", labelManaged: "true", labelComponent: "backup-helper"}}}},
		{name: "other stack's containers", containers: []ContainerInfo{ownContainer("app2", "agent-1", true)}},
		{name: "host chosen in the meantime", containers: []ContainerInfo{ownContainer("app", "agent-1", true)},
			before: func(t *testing.T, ds *DeploymentStore, _ *Manager) {
				if err := ds.SetTarget(t.Context(), "app", "agent-2", "u1"); err != nil {
					t.Fatal(err)
				}
			}, wantHost: "agent-2"},
		{name: "deployed in the meantime", containers: []ContainerInfo{ownContainer("app", "agent-1", true)},
			before: func(t *testing.T, ds *DeploymentStore, _ *Manager) {
				if err := ds.Set(t.Context(), "app", "local", "deployed"); err != nil {
					t.Fatal(err)
				}
			}, wantHost: "local", wantStatus: "deployed"},
		{name: "stack deleted in the meantime", containers: []ContainerInfo{ownContainer("app", "agent-1", true)},
			before: func(t *testing.T, _ *DeploymentStore, mgr *Manager) {
				if err := mgr.Delete(t.Context(), "app"); err != nil {
					t.Fatal(err)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			_, ds, mgr := hostRecordEnv(t, "app")
			if err := ds.MarkUnrecordedHosts(ctx, mgr); err != nil {
				t.Fatal(err)
			}
			if tt.before != nil {
				tt.before(t, ds, mgr)
			}
			recorded, err := ds.RecordUnrecordedHosts(ctx, mgr, HostListing{Containers: tt.containers, Complete: !tt.incomplete})
			if err != nil {
				t.Fatal(err)
			}
			got, err := ds.HostOf(ctx, "app")
			if err != nil || got != tt.wantHost {
				t.Errorf("host %q (%v), want %q", got, err, tt.wantHost)
			}
			if d, err := ds.Get(ctx, "app"); err != nil || (d == nil) != (tt.wantStatus == "") || (d != nil && d.Status != tt.wantStatus) {
				t.Errorf("deployment %+v (%v), want status %q", d, err, tt.wantStatus)
			}
			recordedHere := tt.wantHost != "" && tt.before == nil
			if (len(recorded) == 1) != recordedHere || (recordedHere && (recorded[0].Stack != "app" || recorded[0].HostID != tt.wantHost)) {
				t.Errorf("recorded %+v", recorded)
			}
			waiting, err := ds.UnrecordedHosts(ctx)
			if err != nil || slices.Contains(waiting, "app") != tt.wantWait {
				t.Errorf("waiting %v (%v), want waiting %v", waiting, err, tt.wantWait)
			}
		})
	}
}

// Only the stacks without a host at the first start are listed, and a
// second start changes nothing: a stack created without a host after the
// upgrade is not given one.
func TestMarkUnrecordedHostsOnce(t *testing.T) {
	ctx := context.Background()
	database, ds, mgr := hostRecordEnv(t, "hostless", "created-for", "deployed")
	if err := ds.SetTarget(ctx, "created-for", "agent-1", "u1"); err != nil {
		t.Fatal(err)
	}
	if err := ds.Set(ctx, "deployed", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(mgr.rootAbs, "no-compose-yet"), 0o750); err != nil {
		t.Fatal(err)
	}
	containers := []ContainerInfo{ownContainer("hostless", "agent-1", true), ownContainer("later", "agent-1", true)}

	start := func() []RecordedHost {
		t.Helper()
		if err := ds.MarkUnrecordedHosts(ctx, mgr); err != nil {
			t.Fatal(err)
		}
		rec, err := ds.RecordUnrecordedHosts(ctx, mgr, HostListing{Containers: containers, Complete: true})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	if err := ds.MarkUnrecordedHosts(ctx, mgr); err != nil {
		t.Fatal(err)
	}
	if got, err := ds.UnrecordedHosts(ctx); err != nil || !slices.Equal(got, []string{"hostless", "no-compose-yet"}) {
		t.Fatalf("listed %v (%v)", got, err)
	}
	if rec := start(); len(rec) != 1 || rec[0].Stack != "hostless" || rec[0].HostID != "agent-1" {
		t.Fatalf("first start recorded %+v", rec)
	}
	before := dumpHostTables(t, database)

	if _, err := mgr.Create("later", "services:\n  web:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	if rec := start(); len(rec) != 0 {
		t.Fatalf("second start recorded %+v", rec)
	}
	if after := dumpHostTables(t, database); !slices.Equal(before, after) {
		t.Errorf("second start changed the hosts:\n%v\n%v", before, after)
	}
	if got, err := ds.HostOf(ctx, "later"); err != nil || got != "" {
		t.Errorf("stack created after the upgrade got host %q (%v)", got, err)
	}
}

func dumpHostTables(t *testing.T, database *sql.DB) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT 'target ' || stack_name || ' ' || host_id FROM stack_targets ORDER BY stack_name`,
		`SELECT 'deployment ' || stack_name || ' ' || target_id || ' ' || status || ' ' || deployed_at FROM stack_deployments ORDER BY stack_name`,
		`SELECT 'unrecorded ' || stack FROM stack_host_unrecorded ORDER BY stack`,
	} {
		rows, err := database.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		rows.Close()
	}
	return out
}
