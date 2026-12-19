package tunnel

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeResolver map[string]ContainerInfo

func (f fakeResolver) Inspect(_ context.Context, ref string) (ContainerInfo, error) {
	c, ok := f[ref]
	if !ok {
		return ContainerInfo{}, errors.New("no such container")
	}
	return c, nil
}

func signAt(t *testing.T, key ed25519.PrivateKey, r Route, at time.Time) string {
	t.Helper()
	tok, err := r.Sign(key, at)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestAuthorize(t *testing.T) {
	key, _ := NewRouteKey()
	other, _ := NewRouteKey()
	now := time.Unix(1_800_000_000, 0)
	ip := netip.MustParseAddr("172.17.0.5")
	res := fakeResolver{
		"web":       {OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}, IPs: []netip.Addr{ip}},
		"stopped":   {OptIn: true, ExposedTCP: map[int]bool{80: true}, IPs: []netip.Addr{ip}},
		"hostnet":   {OptIn: true, Running: true, NetworkMode: "host", ExposedTCP: map[int]bool{80: true}},
		"no-label":  {Running: true, ExposedTCP: map[int]bool{80: true}, IPs: []netip.Addr{ip}},
		"no-ip":     {OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}},
		"loopback":  {OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}, IPs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		"linklocal": {OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}, IPs: []netip.Addr{netip.MustParseAddr("169.254.1.2")}},
	}
	web := Route{Agent: "a1", Container: "web", Port: 80}
	tests := []struct {
		name    string
		token   func() string
		at      time.Time
		want    string
		wantErr error
	}{
		{name: "allowed", token: func() string { return signAt(t, key, web, now) }, at: now, want: "172.17.0.5:80"},
		{name: "other key", token: func() string { return signAt(t, other, web, now) }, at: now, wantErr: ErrRouteSignature},
		{name: "other agent", token: func() string {
			r := web
			r.Agent = "a2"
			return signAt(t, key, r, now)
		}, at: now, wantErr: ErrRouteAgent},
		{name: "expired", token: func() string { return signAt(t, key, web, now) }, at: now.Add(RouteTTL + ClockSkew + time.Second), wantErr: ErrRouteExpired},
		{name: "agent clock behind within skew", token: func() string { return signAt(t, key, web, now) }, at: now.Add(-ClockSkew + time.Second), want: "172.17.0.5:80"},
		{name: "too far in the future", token: func() string { return signAt(t, key, web, now) }, at: now.Add(-ClockSkew - time.Second), wantErr: ErrRouteExpired},
		{name: "tampered payload", token: func() string {
			tok := signAt(t, key, web, now)
			p, s, _ := strings.Cut(tok, ".")
			raw, _ := base64.RawURLEncoding.DecodeString(p)
			raw = []byte(strings.Replace(string(raw), `"port":80`, `"port":22`, 1))
			return base64.RawURLEncoding.EncodeToString(raw) + "." + s
		}, at: now, wantErr: ErrRouteSignature},
		{name: "port not exposed", token: func() string {
			r := web
			r.Port = 22
			return signAt(t, key, r, now)
		}, at: now, wantErr: ErrPortNotExposed},
		{name: "not running", token: func() string {
			r := web
			r.Container = "stopped"
			return signAt(t, key, r, now)
		}, at: now, wantErr: ErrNotRunning},
		{name: "host network", token: func() string {
			r := web
			r.Container = "hostnet"
			return signAt(t, key, r, now)
		}, at: now, wantErr: ErrHostNetwork},
		{name: "no opt-in label", token: func() string {
			r := web
			r.Container = "no-label"
			return signAt(t, key, r, now)
		}, at: now, wantErr: ErrNotOptedIn},
		{name: "no bridge address", token: func() string {
			r := web
			r.Container = "no-ip"
			return signAt(t, key, r, now)
		}, at: now, wantErr: ErrNoContainerIP},
		{name: "loopback address", token: func() string {
			r := web
			r.Container = "loopback"
			return signAt(t, key, r, now)
		}, at: now, wantErr: ErrNoContainerIP},
		{name: "link-local address", token: func() string {
			r := web
			r.Container = "linklocal"
			return signAt(t, key, r, now)
		}, at: now, wantErr: ErrNoContainerIP},
		{name: "bad reference", token: func() string {
			r := web
			r.Container = "../etc"
			return signAt(t, key, r, now)
		}, at: now, wantErr: ErrBadContainerRef},
		{name: "not a token", token: func() string { return "garbage" }, at: now, wantErr: ErrRouteSignature},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &Authorizer{ServerKey: key.Public().(ed25519.PublicKey), Self: "a1", Resolver: res, Now: func() time.Time { return tt.at }}
			got, err := a.Authorize(context.Background(), tt.token())
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestAuthorizeRefusesReplay(t *testing.T) {
	key, _ := NewRouteKey()
	now := time.Unix(1_800_000_000, 0)
	a := &Authorizer{
		ServerKey: key.Public().(ed25519.PublicKey), Self: "a1", Now: func() time.Time { return now },
		Resolver: fakeResolver{"web": {OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}, IPs: []netip.Addr{netip.MustParseAddr("172.17.0.5")}}},
	}
	tok := signAt(t, key, Route{Agent: "a1", Container: "web", Port: 80}, now)
	if _, err := a.Authorize(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authorize(context.Background(), tok); !errors.Is(err, ErrRouteReplayed) {
		t.Fatalf("second use: err = %v, want %v", err, ErrRouteReplayed)
	}
}

func TestReplayCacheFullFailsClosed(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	exp := now.Add(RouteTTL).Unix()
	c := replayCache{seen: map[string]time.Time{}}
	for i := range maxReplayEntries {
		c.seen[strconv.Itoa(i)] = time.Unix(exp, 0).Add(ClockSkew)
	}
	if err := c.use(Route{JTI: strings.Repeat("a", 32), Exp: exp}, now); !errors.Is(err, ErrReplayFull) {
		t.Fatalf("err = %v, want %v", err, ErrReplayFull)
	}
	if err := c.use(Route{JTI: strings.Repeat("b", 32), Exp: exp}, time.Unix(exp, 0).Add(ClockSkew+time.Second)); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
}

// echoTarget accepts connections and echoes each line back.
func echoTarget(t *testing.T) *net.TCPAddr {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr)
}

type harness struct {
	srv    *Server
	done   chan struct{}
	cancel context.CancelFunc
}

func startHarness(t *testing.T, res ContainerResolver) *harness {
	t.Helper()
	srv, err := NewServer()
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{srv: srv, done: make(chan struct{})}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.Serve(w, r, "a1", h.done)
	}))
	t.Cleanup(hs.Close)
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	ag := &Agent{
		URL:  "ws" + strings.TrimPrefix(hs.URL, "http"),
		Auth: &Authorizer{ServerKey: srv.PublicKey(), Self: "a1", Resolver: res, allowLoopback: true},
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ag.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	waitFor(t, func() bool { return srv.Status("a1").Connections == PoolSize })
	return h
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDialThroughTunnel(t *testing.T) {
	target := echoTarget(t)
	res := fakeResolver{"web": {OptIn: true, Running: true, ExposedTCP: map[int]bool{target.Port: true}, IPs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}
	h := startHarness(t, res)

	c, err := h.srv.Dial(context.Background(), "a1", "web", target.Port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, "hello\n"); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || line != "hello\n" {
		t.Fatalf("echo = %q, %v", line, err)
	}

	_, err = h.srv.Dial(context.Background(), "a1", "web", target.Port+1)
	var refused DialRefused
	if !errors.As(err, &refused) || refused.Reason != ErrPortNotExposed.Error() {
		t.Fatalf("unexposed port: err = %v", err)
	}
	if _, err := h.srv.Dial(context.Background(), "a2", "web", target.Port); !errors.Is(err, ErrNoSession) {
		t.Fatalf("unknown agent: err = %v", err)
	}
}

func TestPoolSpreadsStreams(t *testing.T) {
	target := echoTarget(t)
	res := fakeResolver{"web": {OptIn: true, Running: true, ExposedTCP: map[int]bool{target.Port: true}, IPs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}
	h := startHarness(t, res)
	var conns []net.Conn
	for range PoolSize {
		c, err := h.srv.Dial(context.Background(), "a1", "web", target.Port)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	h.srv.mu.Lock()
	for i, s := range h.srv.pools["a1"].sessions {
		if s.NumStreams() != 1 {
			t.Errorf("session %d carries %d streams, want 1", i, s.NumStreams())
		}
	}
	h.srv.mu.Unlock()
}

func TestPoolIsCapped(t *testing.T) {
	h := startHarness(t, fakeResolver{})
	if h.srv.reserve("a1") {
		t.Fatal("a fifth connection was accepted")
	}
}

func TestControlSessionEndClosesTunnel(t *testing.T) {
	h := startHarness(t, fakeResolver{})
	close(h.done)
	waitFor(t, func() bool { return h.srv.Status("a1").Connections < PoolSize })
}

func TestSpliceIdleTimeout(t *testing.T) {
	a1, a2 := net.Pipe()
	b1, b2 := net.Pipe()
	defer a1.Close()
	defer b2.Close()
	done := make(chan struct{})
	go func() {
		Splice(a2, b1, 40*time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("idle splice was not closed")
	}
}
