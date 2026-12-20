package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseSwarmUpstream(t *testing.T) {
	tests := []struct {
		in      string
		want    SwarmTarget
		wantErr bool
	}{
		{in: "swarm:5ykb2x7rq4ylzts0yfd1bmcop/app_web:8080", want: SwarmTarget{Cluster: "5ykb2x7rq4ylzts0yfd1bmcop", Service: "app_web", Port: 8080}},
		{in: "swarm:c1/web.v2:80", want: SwarmTarget{Cluster: "c1", Service: "web.v2", Port: 80}},
		{in: "swarm:C1/web:80", wantErr: true},
		{in: "swarm:local-1/web:80", wantErr: true},
		{in: "swarm:c1/web", wantErr: true},
		{in: "swarm:c1/web:0", wantErr: true},
		{in: "swarm:c1/web:080", wantErr: true},
		{in: "swarm:c1/../x:80", wantErr: true},
		{in: "swarm:/web:80", wantErr: true},
		{in: "swarm:c1/we b:80", wantErr: true},
		{in: "container:h1/web:80", wantErr: true},
	}
	for _, tt := range tests {
		got, err := ParseSwarmUpstream(tt.in)
		if (err != nil) != tt.wantErr || (!tt.wantErr && got != tt.want) {
			t.Errorf("ParseSwarmUpstream(%q) = %+v, %v", tt.in, got, err)
		}
		if !tt.wantErr && got.Upstream() != tt.in {
			t.Errorf("Upstream() = %q, want %q", got.Upstream(), tt.in)
		}
	}
	if err := checkSiteUpstream("swarm:c1/web:80"); err != nil {
		t.Errorf("site upstream: %v", err)
	}
	if err := checkUpstream("swarm:c1/web:80"); err == nil {
		t.Error("a Swarm target passed as a plain dial address")
	}
}

// A Swarm target is one upstream whose node the server picks, so Caddy's
// balancing options are refused next to it, on create, update and enable.
func TestSwarmTargetRefusesBalancing(t *testing.T) {
	s := newServiceDB(t)
	ctx := context.Background()
	up := "swarm:c1/app_web:80"
	for _, o := range []SiteOptions{
		{Routing: RoutingOptions{ExtraUpstreams: []string{"10.0.0.5:80"}}},
		{Routing: RoutingOptions{LBPolicy: "client_ip_hash"}},
	} {
		_, err := s.CreateRoute(ctx, RouteSpec{Host: "app.example.com", Upstream: up, TLSMode: "none", Options: &o})
		if !errors.Is(err, ErrInvalidOptions) || !strings.Contains(err.Error(), "Swarm") {
			t.Fatalf("create with %+v: %v", o.Routing, err)
		}
	}
	r, err := s.CreateRoute(ctx, RouteSpec{Host: "app.example.com", Upstream: up, TLSMode: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Swarm == nil || *r.Swarm != (SwarmTarget{Cluster: "c1", Service: "app_web", Port: 80}) {
		t.Fatalf("stored route target = %+v", r.Swarm)
	}
	lb := SiteOptions{Routing: RoutingOptions{LBPolicy: "least_conn"}}
	if _, err := s.UpdateRoute(ctx, r.ID, up, "none", nil, &lb, nil); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("update with lb_policy: %v", err)
	}
	if _, err := s.UpdateRoute(ctx, r.ID, "10.0.0.5:80", "none", nil, &lb, nil); err != nil {
		t.Fatalf("lb_policy with a plain upstream: %v", err)
	}
	// A row that holds both, written before this check existed or by hand,
	// can't be switched back on.
	if _, err := s.db.ExecContext(ctx, `UPDATE proxy_routes SET upstream = ?, enabled = 0 WHERE id = ?`, up, r.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRouteEnabled(ctx, r.ID, true); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("enable with lb_policy: %v", err)
	}
}

type fakeSwarmDialer struct {
	mu    sync.Mutex
	used  [][]SwarmTarget
	dials []SwarmTarget
	conn  func() net.Conn
	err   error
}

func (f *fakeSwarmDialer) DialSwarm(_ context.Context, t SwarmTarget) (net.Conn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dials = append(f.dials, t)
	if f.err != nil {
		return nil, f.err
	}
	return f.conn(), nil
}

func (f *fakeSwarmDialer) Use(t []SwarmTarget) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.used = append(f.used, t)
}

func (f *fakeSwarmDialer) Status(SwarmTarget) *SwarmStatus {
	return &SwarmStatus{Nodes: []SwarmRouteNode{{NodeID: "n1", HostID: "a1", Tasks: 2}}, Skipped: []SwarmSkippedNode{}}
}

func TestSwarmTargetConfig(t *testing.T) {
	s := newServiceDB(t)
	tgt := SwarmTarget{Cluster: "c1", Service: "app_web", Port: 80}
	routes := []Route{{ID: 1, Host: "app.example.com", Upstream: tgt.Upstream(), TLSMode: "auto", Enabled: true, Swarm: &tgt}}

	s.adminSocketDir = t.TempDir()
	s.SetContainerDialer(func(context.Context, string, string, int) (net.Conn, error) { return nil, errors.New("offline") })
	if _, blocked := buildConfig(s.dialable(routes), Settings{}); len(blocked) != 1 {
		t.Fatalf("without a Swarm dialer the site must be left out, blocked = %v", blocked)
	}

	backend, front := net.Pipe()
	go func() {
		defer backend.Close()
		_, _ = io.Copy(backend, backend)
	}()
	sw := &fakeSwarmDialer{conn: func() net.Conn { return front }}
	s.SetSwarmDialer(sw)
	cfg, blocked := buildConfig(s.dialable(routes), Settings{})
	if len(blocked) != 0 {
		t.Fatalf("blocked = %v", blocked)
	}
	sock := socketName(tgt.Upstream())
	if j := mustJSON(t, cfg); !strings.Contains(j, `"dial":"unix/`+adminMountDir+"/"+sock+`"`) || strings.Contains(j, "swarm:") {
		t.Fatalf("site does not dial its forwarder socket: %s", j)
	}
	s.retainTargets(routes)
	if len(sw.used) != 1 || len(sw.used[0]) != 1 || sw.used[0][0] != tgt {
		t.Fatalf("Use got %+v", sw.used)
	}
	if hosts := s.TunnelHosts(); len(hosts) != 0 {
		t.Fatalf("a Swarm target counted as a container host: %v", hosts)
	}

	c, err := net.Dial("unix", filepath.Join(s.adminSocketDir, sock))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, "ping\n"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping\n" {
		t.Fatalf("echo = %q, %v", buf, err)
	}
	_ = c.Close()

	r := routes[0]
	s.addTunnelStats(&r)
	if r.Tunnel == nil || r.Tunnel.Total != 1 || r.Tunnel.Swarm == nil || len(r.Tunnel.Swarm.Nodes) != 1 {
		t.Fatalf("stats = %+v", r.Tunnel)
	}

	sw.mu.Lock()
	sw.err = TargetError{Reason: "cluster unreachable: no manager answers"}
	sw.mu.Unlock()
	c2, err := net.Dial("unix", filepath.Join(s.adminSocketDir, sock))
	if err != nil {
		t.Fatal(err)
	}
	_ = c2.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c2.Read(make([]byte, 1)); err == nil {
		t.Fatal("a failed dial left the connection open")
	}
	_ = c2.Close()
	waitProxy(t, func() bool { return s.fwd.stats(tgt.Upstream()).Failed == 1 })
	if st := s.fwd.stats(tgt.Upstream()); st.LastError != "cluster unreachable: no manager answers" {
		t.Fatalf("last error = %q", st.LastError)
	}

	routes[0].Enabled = false
	s.retainTargets(routes)
	if len(sw.used) != 2 || len(sw.used[1]) != 0 {
		t.Fatalf("Use after disable got %+v", sw.used)
	}
	if _, err := os.Stat(filepath.Join(s.adminSocketDir, sock)); !os.IsNotExist(err) {
		t.Fatalf("socket of a disabled Swarm site still there: %v", err)
	}
}
