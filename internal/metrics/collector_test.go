package metrics

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/system"
)

func newTestCollector(t *testing.T) *Collector {
	t.Helper()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return NewCollector(database, nil, time.Second, DefaultRetention)
}

func TestContainerSeriesPerHost(t *testing.T) {
	c := newTestCollector(t)
	ctx := context.Background()
	now := time.Now().Unix()
	if err := c.InsertContainer(ctx, LocalHostID, "web", now, docker.NormalizedStats{CPUPercentCore: 200, OnlineCPUs: 4, MemUsed: 10}); err != nil {
		t.Fatal(err)
	}
	if err := c.InsertContainer(ctx, "agent-1", "web", now, docker.NormalizedStats{CPUPercentCore: 50, OnlineCPUs: 2, MemUsed: 99}); err != nil {
		t.Fatal(err)
	}
	// A row from before the core count was stored.
	if _, err := c.db.Exec(`INSERT INTO metrics_raw
		(host_id, container_name, ts, cpu_percent, mem_used, mem_limit, net_rx, net_tx, blk_read, blk_write)
		VALUES ('local', 'web', ?, 80, 10, 0, 0, 0, 0, 0)`, now-30); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		host     string
		wantCPU  []float64
		wantCore []float64
		wantMem  uint64
	}{
		{LocalHostID, []float64{10, 50}, []float64{80, 200}, 10},
		{"agent-1", []float64{25}, []float64{50}, 99},
	}
	for _, tt := range tests {
		got, err := c.Query(ctx, Query{HostID: tt.host, Name: "web", Cores: 8})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(tt.wantCPU) {
			t.Fatalf("%s: %d samples, want %d", tt.host, len(got), len(tt.wantCPU))
		}
		for i, s := range got {
			if s.CPUPercent != tt.wantCPU[i] || s.CPUPercentCore != tt.wantCore[i] || s.MemUsed != tt.wantMem {
				t.Errorf("%s[%d] = %+v, want cpu %v core %v mem %d", tt.host, i, s, tt.wantCPU[i], tt.wantCore[i], tt.wantMem)
			}
		}
	}

	latest, err := c.LatestPerContainer(ctx, "agent-1", 60, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(latest) != 1 || latest[0].MemUsed != 99 || latest[0].CPUPercent != 25 {
		t.Errorf("latest on agent-1 = %+v, want one row with mem 99 and cpu 25", latest)
	}
}

func TestHostSeriesAndDownsample(t *testing.T) {
	c := newTestCollector(t)
	ctx := context.Background()
	old := time.Now().Add(-2 * time.Hour).Truncate(time.Minute).Unix()
	for i, cpu := range []float64{10, 30} {
		m := system.Metrics{CPUPercent: cpu, CPUCores: 4, MemUsed: 100, MemTotal: 400, DiskUsed: 5, DiskTotal: 10}
		if err := c.InsertHost(ctx, LocalHostID, old+int64(i)*30, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.InsertContainer(ctx, LocalHostID, "web", old, docker.NormalizedStats{CPUPercentCore: 40, OnlineCPUs: 4, NetRx: 7}); err != nil {
		t.Fatal(err)
	}
	c.downsample(ctx)

	got, err := c.QueryHost(ctx, Query{HostID: LocalHostID, Resolution: "1m", From: time.Unix(old-60, 0), To: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].CPUPercent != 20 || got[0].CPUCores != 4 || got[0].MemTotal != 400 {
		t.Errorf("host 1m = %+v, want one bucket with cpu 20 of 4 cores", got)
	}
	cs, err := c.Query(ctx, Query{HostID: LocalHostID, Name: "web", Resolution: "1m", From: time.Unix(old-60, 0), To: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].CPUPercent != 10 || cs[0].NetRx != 7 {
		t.Errorf("container 1m = %+v, want one bucket with cpu 10 and net_rx 7", cs)
	}
	// A 1m row rolled up by an older version holds a fractional average.
	if _, err := c.db.Exec(`INSERT INTO metrics_1m
		(host_id, container_name, ts, cpu_percent, mem_used, mem_limit, net_rx, net_tx, blk_read, blk_write)
		VALUES ('local', 'db', ?, 1, 22297258.67, 0, 0, 0, 0, 0)`, old); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Query(ctx, Query{Name: "db", Resolution: "1m", From: time.Unix(old-60, 0), To: time.Now()}); err != nil || len(got) != 1 || got[0].MemUsed != 22297258 {
		t.Errorf("fractional mem_used: %+v, %v", got, err)
	}
	for _, i := range []int64{0, 1} {
		if err := c.InsertContainer(ctx, LocalHostID, "odd", old+i*30, docker.NormalizedStats{MemUsed: uint64(10 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	c.downsample(ctx)
	if got, err := c.Query(ctx, Query{Name: "odd", Resolution: "1m", From: time.Unix(old-60, 0), To: time.Now()}); err != nil || len(got) != 1 {
		t.Errorf("odd average: %+v, %v", got, err)
	}
	if _, err := c.QueryHost(ctx, Query{Resolution: "5m"}); !errors.Is(err, ErrResolution) {
		t.Errorf("bad resolution: err = %v, want ErrResolution", err)
	}

	for host, want := range map[string]bool{LocalHostID: true, "agent-1": false} {
		has, err := c.HasHistory(ctx, host)
		if err != nil {
			t.Fatal(err)
		}
		if has != want {
			t.Errorf("HasHistory(%s) = %v, want %v", host, has, want)
		}
	}
}

func TestStoreAgentBatch(t *testing.T) {
	c := newTestCollector(t)
	ctx := context.Background()
	now := time.Now().Unix()
	if _, err := c.db.Exec(`INSERT INTO agents (id, name, status) VALUES ('agent-1', 'a1', 'online')`); err != nil {
		t.Fatal(err)
	}
	if err := c.StoreAgentBatch(ctx, "gone", agents.MetricsBatch{Host: []agents.MetricsHostSample{{TS: now}}}); err != nil {
		t.Fatal(err)
	}
	if has, _ := c.HasHistory(ctx, "gone"); has {
		t.Error("stored samples of an agent that does not exist")
	}
	err := c.StoreAgentBatch(ctx, "agent-1", agents.MetricsBatch{
		Host:       []agents.MetricsHostSample{{TS: now, CPUPercent: 40, CPUCores: 2, MemTotal: 8}},
		Containers: []agents.MetricsContainerSample{{TS: now, Name: "web", CPUPercentCore: 100, OnlineCPUs: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	hs, err := c.QueryHost(ctx, Query{HostID: "agent-1"})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := c.Query(ctx, Query{HostID: "agent-1", Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 1 || hs[0].CPUPercent != 40 || len(cs) != 1 || cs[0].CPUPercent != 50 {
		t.Errorf("agent-1 host %+v containers %+v, want cpu 40 and 50", hs, cs)
	}
	local, err := c.Query(ctx, Query{Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if len(local) != 0 {
		t.Errorf("agent samples leaked into local: %+v", local)
	}
}

// The rollup works in spans; a bucket must never be split between two.
func TestRollupAcrossSpans(t *testing.T) {
	c := newTestCollector(t)
	ctx := context.Background()
	start := time.Now().Add(-5*time.Hour).Unix() / 3600 * 3600
	for i := range int64(240) {
		if err := c.InsertHost(ctx, LocalHostID, start+i*30, system.Metrics{CPUPercent: float64(i % 2 * 10)}); err != nil {
			t.Fatal(err)
		}
	}
	c.downsample(ctx)
	got, err := c.QueryHost(ctx, Query{Resolution: "1m", From: time.Unix(start, 0), To: time.Unix(start+7200, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 120 {
		t.Fatalf("%d buckets, want 120", len(got))
	}
	for _, s := range got {
		if s.CPUPercent != 5 {
			t.Fatalf("bucket %d: cpu %v, want 5", s.TS, s.CPUPercent)
		}
	}
}

// A rollup over a long history must not hold up the shutdown.
func TestStopEndsRollup(t *testing.T) {
	c := newTestCollector(t)
	ctx := context.Background()
	if _, err := c.db.Exec(`INSERT INTO host_metrics_1m
		(host_id, ts, cpu_percent, cpu_cores, mem_used, mem_total, disk_used, disk_total)
		VALUES ('local', ?, 1, 1, 1, 1, 1, 1)`, time.Now().Add(-29*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	c.Start(ctx)
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	c.Stop()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Stop took %s", d)
	}
}

func TestRollupSkipsEmptySpans(t *testing.T) {
	c := newTestCollector(t)
	ctx := context.Background()
	for _, ts := range []int64{60, time.Now().Add(-2 * time.Hour).Unix()} {
		if err := c.InsertHost(ctx, LocalHostID, ts, system.Metrics{CPUPercent: 1}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c.rollup(ctx, seriesTables[1], "_raw", "_1m", 60, 900, time.Now().Unix()-3600)
	var n int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM host_metrics_1m`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("%d buckets, %v, want 2", n, err)
	}
}
