package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/tunnel"
)

func TestParseContainerUpstream(t *testing.T) {
	tests := []struct {
		in      string
		want    ContainerTarget
		wantErr bool
	}{
		{in: "container:3f2a-b1/web:8080", want: ContainerTarget{HostID: "3f2a-b1", Container: "web", Port: 8080}},
		{in: "container:h1/app_web_1:80", want: ContainerTarget{HostID: "h1", Container: "app_web_1", Port: 80}},
		{in: "container:local/web:80", wantErr: true},
		{in: "container:h1/web", wantErr: true},
		{in: "container:h1/web:0", wantErr: true},
		{in: "container:h1/web:080", wantErr: true},
		{in: "container:h1/../x:80", wantErr: true},
		{in: "container:/web:80", wantErr: true},
		{in: "container:h1/we b:80", wantErr: true},
		{in: "10.0.0.1:80", wantErr: true},
	}
	for _, tt := range tests {
		got, err := ParseContainerUpstream(tt.in)
		if (err != nil) != tt.wantErr || (!tt.wantErr && got != tt.want) {
			t.Errorf("ParseContainerUpstream(%q) = %+v, %v", tt.in, got, err)
		}
		if !tt.wantErr && got.Upstream() != tt.in {
			t.Errorf("Upstream() = %q, want %q", got.Upstream(), tt.in)
		}
	}
	if err := checkSiteUpstream("container:h1/web:80"); err != nil {
		t.Errorf("site upstream: %v", err)
	}
	if err := checkUpstream("container:h1/web:80"); err == nil {
		t.Error("a container target passed as a plain dial address")
	}
}

func TestContainerTargetConfig(t *testing.T) {
	s := newServiceDB(t)
	tgt := ContainerTarget{HostID: "h1", Container: "web", Port: 80}
	routes := []Route{
		{ID: 1, Host: "app.example.com", Upstream: tgt.Upstream(), TLSMode: "auto", Enabled: true, Target: &tgt},
		{ID: 2, Host: "plain.example.com", Upstream: "10.0.0.5:80", TLSMode: "auto", Enabled: true},
	}

	cfg, blocked := buildConfig(s.dialable(routes), Settings{})
	if len(blocked) != 1 || blocked[0] != "app.example.com" {
		t.Fatalf("without the tunnel the container site must be left out, blocked = %v", blocked)
	}
	if strings.Contains(mustJSON(t, cfg), "container:") {
		t.Fatal("container form reached the Caddy config")
	}

	s.adminSocketDir = t.TempDir()
	s.SetContainerDialer(func(context.Context, string, string, int) (net.Conn, error) { return nil, errors.New("offline") })
	dial := s.dialable(routes)
	cfg, blocked = buildConfig(dial, Settings{})
	if len(blocked) != 0 {
		t.Fatalf("blocked = %v", blocked)
	}
	want := "unix/" + adminMountDir + "/" + socketName(tgt.Upstream())
	if !strings.Contains(mustJSON(t, cfg), `"dial":"`+want+`"`) || !strings.Contains(mustJSON(t, cfg), `"dial":"10.0.0.5:80"`) {
		t.Fatalf("site does not dial its forwarder socket %s: %s", want, mustJSON(t, cfg))
	}
	if _, err := os.Stat(filepath.Join(s.adminSocketDir, socketName(tgt.Upstream()))); err != nil {
		t.Fatalf("forwarder socket: %v", err)
	}
	if routes[0].dial != "" {
		t.Fatal("dialable changed the caller's routes")
	}
	if err := checkUpstream(want); err == nil {
		t.Fatal("a route could name the forwarder socket as its upstream")
	}

	routes[0].Enabled = false
	s.retainTargets(routes)
	if hosts := s.TunnelHosts(); hosts["h1"] {
		t.Fatal("a disabled route kept its forwarder")
	}
	if _, err := os.Stat(filepath.Join(s.adminSocketDir, socketName(tgt.Upstream()))); !os.IsNotExist(err) {
		t.Fatalf("socket of a removed forwarder still there: %v", err)
	}
}

func TestForwarderCarriesTraffic(t *testing.T) {
	backend, front := net.Pipe()
	go func() {
		defer backend.Close()
		_, _ = io.Copy(backend, backend)
	}()
	var mu sync.Mutex
	var gotHost, gotName string
	var gotPort, calls int
	f := newForwarder(t.TempDir(), func(_ context.Context, host, name string, port int) (net.Conn, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		gotHost, gotName, gotPort = host, name, port
		if calls > 1 {
			return nil, tunnel.DialRefused{Reason: "container not running"}
		}
		return front, nil
	})
	tgt := ContainerTarget{HostID: "h1", Container: "web", Port: 8080}
	if err := f.open(f.containerTarget(tgt)); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(f.dir, socketName(tgt.Upstream()))
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, "ping\n"); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || line != "ping\n" {
		t.Fatalf("echo = %q, %v", line, err)
	}
	mu.Lock()
	h, n, p := gotHost, gotName, gotPort
	mu.Unlock()
	if h != "h1" || n != "web" || p != 8080 {
		t.Fatalf("dialed %s/%s:%d", h, n, p)
	}

	c2, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	_ = c2.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c2.Read(make([]byte, 1)); err == nil {
		t.Fatal("a failed dial left the connection open")
	}
	_ = c2.Close()
	waitProxy(t, func() bool { return f.stats(tgt.Upstream()).Failed == 1 })
	st := f.stats(tgt.Upstream())
	if st.Total != 2 || st.Active != 1 || st.LastError != "agent refused the dial: container not running" || st.LastErrorAt == nil {
		t.Fatalf("stats = %+v", st)
	}

	// Removing the target ends the connection it still carries.
	f.retain(nil)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("open connection survived its target: %v", err)
	}
	if _, err := net.Dial("unix", sock); err == nil {
		t.Fatal("socket of a removed target still accepts")
	}
}

func TestDialFailureHidesDetails(t *testing.T) {
	if got := dialFailure(errors.New("inspect web: Error response from daemon: secret detail")); strings.Contains(got, "secret") {
		t.Fatalf("dialFailure leaked %q", got)
	}
	if got := dialFailure(tunnel.ErrNoSession); got != tunnel.ErrNoSession.Error() {
		t.Fatalf("dialFailure(ErrNoSession) = %q", got)
	}
}

func waitProxy(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSocketNameIsFixedLength(t *testing.T) {
	for _, tgt := range []ContainerTarget{{HostID: "h", Container: "a", Port: 1}, {HostID: strings.Repeat("h", 64), Container: strings.Repeat("c", 128), Port: 65535}} {
		if n := socketName(tgt.Upstream()); len(n) != socketNameLen {
			t.Errorf("socketName(%v) = %q, want length %d", tgt, n, socketNameLen)
		}
	}
}
