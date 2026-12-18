package stacks

import (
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
	failedOn := func(host string) func(*testing.T, *sql.DB) {
		return func(t *testing.T, db *sql.DB) {
			if _, err := NewHistoryStore(db).RecordWithStatus(t.Context(), "app", host, "x", "", "", nil, false, 0, "", "boom"); err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name       string
		history    []string // hosts of successful deploys, oldest first
		extra      func(t *testing.T, db *sql.DB)
		containers []ContainerInfo
		incomplete bool
		before     func(t *testing.T, ds *DeploymentStore, mgr *Manager)
		wantHost   string // recorded host, "" for none
		wantStatus string
		wantWait   bool   // still listed afterwards
		wantReason string // why it was left without a host, "" when it has one or isn't listed
		wantHosts  []string
	}{
		{name: "exactly one host", history: []string{"agent-1"}, containers: []ContainerInfo{ownContainer("app", "agent-1", true), ownContainer("app", "agent-1", false)},
			wantHost: "agent-1", wantStatus: "deployed"},
		{name: "on the server", history: []string{"local"}, containers: []ContainerInfo{ownContainer("app", "local", true)}, wantHost: "local", wantStatus: "deployed"},
		{name: "stopped containers", history: []string{"agent-1"}, containers: []ContainerInfo{ownContainer("app", "agent-1", false)}, wantHost: "agent-1", wantStatus: "stopped"},
		{name: "a failed deploy elsewhere doesn't count", history: []string{"agent-1"}, extra: failedOn("local"),
			containers: []ContainerInfo{ownContainer("app", "agent-1", true)}, wantHost: "agent-1", wantStatus: "deployed"},
		// Whoever controls an agent's Docker daemon can label containers as
		// they like; only the server's own history says where it deployed.
		{name: "last deployed on another host", history: []string{"agent-1", "local"}, containers: []ContainerInfo{ownContainer("app", "agent-1", true)},
			wantReason: HostlessDeployedElsewhere, wantHosts: []string{"agent-1"}},
		{name: "never deployed by Dockmesh", containers: []ContainerInfo{ownContainer("app", "agent-1", true)},
			wantReason: HostlessDeployedElsewhere, wantHosts: []string{"agent-1"}},
		{name: "several hosts", history: []string{"agent-1"}, containers: []ContainerInfo{ownContainer("app", "local", true), ownContainer("app", "agent-1", true)},
			wantReason: HostlessSeveralHosts, wantHosts: []string{"agent-1", "local"}},
		{name: "several hosts, one not listed", incomplete: true,
			containers: []ContainerInfo{ownContainer("app", "local", true), ownContainer("app", "agent-1", true)},
			wantReason: HostlessSeveralHosts, wantHosts: []string{"agent-1", "local"}},
		{name: "no host", history: []string{"agent-1"}, wantReason: HostlessNoHost},
		{name: "no host, one not listed", incomplete: true, wantWait: true, wantReason: HostlessListingFailed, wantHosts: []string{"agent-2"}},
		{name: "one host, another not listed", history: []string{"agent-1"}, incomplete: true, containers: []ContainerInfo{ownContainer("app", "agent-1", true)},
			wantWait: true, wantReason: HostlessListingFailed, wantHosts: []string{"agent-2"}},
		{name: "same name started outside Dockmesh", history: []string{"agent-1"}, containers: []ContainerInfo{foreignContainer("app", "agent-1")},
			wantReason: HostlessNoHost},
		{name: "same name outside Dockmesh next to the stack's own", history: []string{"local"},
			containers: []ContainerInfo{foreignContainer("app", "agent-1"), ownContainer("app", "local", true)}, wantHost: "local", wantStatus: "deployed"},
		{name: "Dockmesh helper with the project label", history: []string{"agent-1"}, containers: []ContainerInfo{{HostID: "agent-1", Labels: map[string]string{
			labelComposeProject: "app", labelManaged: "true", labelComponent: "backup-helper"}}}, wantReason: HostlessNoHost},
		{name: "other stack's containers", history: []string{"agent-1"}, containers: []ContainerInfo{ownContainer("app2", "agent-1", true)},
			wantReason: HostlessNoHost},
		{name: "host chosen in the meantime", history: []string{"agent-1"}, containers: []ContainerInfo{ownContainer("app", "agent-1", true)},
			before: func(t *testing.T, ds *DeploymentStore, _ *Manager) {
				if err := ds.SetTarget(t.Context(), "app", "agent-2", "u1"); err != nil {
					t.Fatal(err)
				}
			}, wantHost: "agent-2"},
		{name: "deployed in the meantime", history: []string{"agent-1"}, containers: []ContainerInfo{ownContainer("app", "agent-1", true)},
			before: func(t *testing.T, ds *DeploymentStore, _ *Manager) {
				if err := ds.Set(t.Context(), "app", "local", "deployed"); err != nil {
					t.Fatal(err)
				}
			}, wantHost: "local", wantStatus: "deployed"},
		{name: "stack deleted in the meantime", history: []string{"agent-1"}, containers: []ContainerInfo{ownContainer("app", "agent-1", true)},
			before: func(t *testing.T, _ *DeploymentStore, mgr *Manager) {
				if err := mgr.Delete(t.Context(), "app"); err != nil {
					t.Fatal(err)
				}
			}},
		// A new stack of the old name isn't the old one, whatever its old
		// containers say.
		{name: "deleted and created again without a host", history: []string{"agent-1"}, containers: []ContainerInfo{ownContainer("app", "agent-1", true)},
			before: func(t *testing.T, ds *DeploymentStore, mgr *Manager) {
				if err := mgr.Delete(t.Context(), "app"); err != nil {
					t.Fatal(err)
				}
				if err := ds.DeleteTarget(t.Context(), "app"); err != nil {
					t.Fatal(err)
				}
				if _, err := mgr.Create("app", "services:\n  web:\n    image: nginx\n", ""); err != nil {
					t.Fatal(err)
				}
				if err := ds.DeleteTarget(t.Context(), "app"); err != nil {
					t.Fatal(err)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			database, ds, mgr := hostRecordEnv(t, "app")
			for _, h := range tt.history {
				if _, err := NewHistoryStore(database).Record(ctx, "app", h, "x", "", "", nil); err != nil {
					t.Fatal(err)
				}
			}
			if tt.extra != nil {
				tt.extra(t, database)
			}
			if err := ds.MarkUnrecordedHosts(ctx, mgr); err != nil {
				t.Fatal(err)
			}
			if tt.before != nil {
				tt.before(t, ds, mgr)
			}
			l := HostListing{Containers: tt.containers, Complete: !tt.incomplete}
			if tt.incomplete {
				l.Unlisted = []string{"agent-2"}
			}
			recorded, err := ds.RecordUnrecordedHosts(ctx, mgr, l)
			if err != nil {
				t.Fatal(err)
			}
			hostless, err := ds.HostlessStacks(ctx, mgr)
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantReason == "" && len(hostless) != 0 ||
				tt.wantReason != "" && (len(hostless) != 1 || hostless[0].Stack != "app" || hostless[0].Reason != tt.wantReason || !slices.Equal(hostless[0].Hosts, tt.wantHosts)) {
				t.Errorf("left without a host %+v, want %q on %v", hostless, tt.wantReason, tt.wantHosts)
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
	ctx := t.Context()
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
	for _, name := range []string{"hostless", "later"} {
		if _, err := NewHistoryStore(database).Record(ctx, name, "agent-1", "x", "", "", nil); err != nil {
			t.Fatal(err)
		}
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
	if !slices.Contains(before, "unrecorded no-compose-yet no_host ") {
		t.Errorf("no-compose-yet is not kept as left without a host: %v", before)
	}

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

// A stack leaves the list for good once it has a host, however it got one:
// a later stop or removal of its deployment row doesn't bring back the
// old reason.
func TestHostlessStacksLeaveOnceTheyHaveAHost(t *testing.T) {
	ctx := t.Context()
	_, ds, mgr := hostRecordEnv(t, "deployed", "on-cluster", "chosen", "deleted", "left")
	if err := ds.MarkUnrecordedHosts(ctx, mgr); err != nil {
		t.Fatal(err)
	}
	if _, err := ds.RecordUnrecordedHosts(ctx, mgr, HostListing{Complete: true}); err != nil {
		t.Fatal(err)
	}
	names := func() []string {
		t.Helper()
		list, err := ds.HostlessStacks(ctx, mgr)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, h := range list {
			out = append(out, h.Stack)
		}
		return out
	}
	if got := names(); !slices.Equal(got, []string{"chosen", "deleted", "deployed", "left", "on-cluster"}) {
		t.Fatalf("left without a host: %v", got)
	}
	if err := ds.Set(ctx, "deployed", "agent-1", "deployed"); err != nil {
		t.Fatal(err)
	}
	if err := ds.SetCluster(ctx, "on-cluster", "c1", "deployed"); err != nil {
		t.Fatal(err)
	}
	if err := ds.SetTarget(ctx, "chosen", "agent-2", "u1"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Delete(ctx, "deleted"); err != nil {
		t.Fatal(err)
	}
	if got := names(); !slices.Equal(got, []string{"left"}) {
		t.Fatalf("after deploy, host choice and delete: %v", got)
	}
	for _, s := range []string{"deployed", "on-cluster"} {
		if err := ds.Delete(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := ds.DeleteTarget(ctx, "chosen"); err != nil {
		t.Fatal(err)
	}
	if got := names(); !slices.Equal(got, []string{"left"}) {
		t.Errorf("stacks came back after losing their host again: %v", got)
	}
}

// A first start that can't list the stacks gives up for good: a later one
// could not tell the stacks created in between from the old ones.
func TestMarkUnrecordedHostsFailureGivesUp(t *testing.T) {
	ctx := t.Context()
	database, ds, mgr := hostRecordEnv(t, "app")
	if err := os.RemoveAll(mgr.rootAbs); err != nil {
		t.Fatal(err)
	}
	if err := ds.MarkUnrecordedHosts(ctx, mgr); err == nil {
		t.Fatal("listing a missing stacks directory worked")
	}
	if err := os.Mkdir(mgr.rootAbs, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Create("app", "services:\n  web:\n    image: nginx\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := ds.MarkUnrecordedHosts(ctx, mgr); err != nil {
		t.Fatal(err)
	}
	if got := dumpHostTables(t, database); len(got) != 0 {
		t.Errorf("rows after a failed first start: %v", got)
	}
}

func dumpHostTables(t *testing.T, database *sql.DB) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT 'target ' || stack_name || ' ' || host_id FROM stack_targets ORDER BY stack_name`,
		`SELECT 'deployment ' || stack_name || ' ' || target_id || ' ' || status || ' ' || deployed_at FROM stack_deployments ORDER BY stack_name`,
		`SELECT 'unrecorded ' || stack || ' ' || outcome || ' ' || hosts FROM stack_host_unrecorded ORDER BY stack`,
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
