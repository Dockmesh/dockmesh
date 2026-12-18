package tunnel

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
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

func testKeys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func TestAuthorize(t *testing.T) {
	pub, priv := testKeys(t)
	_, otherKey := testKeys(t)
	now := time.Unix(1_800_000_000, 0)
	exp := now.Add(time.Minute).Unix()
	ip := netip.MustParseAddr("172.17.0.5")
	res := fakeResolver{
		"web":      {OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}, IPs: []netip.Addr{ip}},
		"stopped":  {OptIn: true, Running: false, ExposedTCP: map[int]bool{80: true}, IPs: []netip.Addr{ip}},
		"hostnet":  {OptIn: true, Running: true, NetworkMode: "host", ExposedTCP: map[int]bool{80: true}},
		"no-label": {Running: true, ExposedTCP: map[int]bool{80: true}, IPs: []netip.Addr{ip}},
		"no-ip":    {OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}},
		"loopback": {OptIn: true, Running: true, ExposedTCP: map[int]bool{80: true}, IPs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
	}
	tests := []struct {
		name     string
		route    Route
		key      ed25519.PrivateKey
		docker   string
		tamper   func(string) string
		wantAddr string
		wantErr  error
	}{
		{name: "exposed port", route: Route{Agent: "a1", Kind: KindContainer, Container: "web", Port: 80, Exp: exp}, wantAddr: "172.17.0.5:80"},
		{name: "port not exposed", route: Route{Agent: "a1", Kind: KindContainer, Container: "web", Port: 22, Exp: exp}, wantErr: ErrPortNotExposed},
		{name: "port zero", route: Route{Agent: "a1", Kind: KindContainer, Container: "web", Port: 0, Exp: exp}, wantErr: ErrPortNotExposed},
		{name: "stopped", route: Route{Agent: "a1", Kind: KindContainer, Container: "stopped", Port: 80, Exp: exp}, wantErr: ErrNotRunning},
		{name: "host network", route: Route{Agent: "a1", Kind: KindContainer, Container: "hostnet", Port: 80, Exp: exp}, wantErr: ErrHostNetwork},
		{name: "loopback only", route: Route{Agent: "a1", Kind: KindContainer, Container: "loopback", Port: 80, Exp: exp}, wantErr: ErrNoContainerIP},
		{name: "no usable network", route: Route{Agent: "a1", Kind: KindContainer, Container: "no-ip", Port: 80, Exp: exp}, wantErr: ErrNoContainerIP},
		{name: "not opted in", route: Route{Agent: "a1", Kind: KindContainer, Container: "no-label", Port: 80, Exp: exp}, wantErr: ErrNotOptedIn},
		{name: "ref with slash", route: Route{Agent: "a1", Kind: KindContainer, Container: "../web", Port: 80, Exp: exp}, wantErr: ErrBadContainerRef},
		{name: "other agent", route: Route{Agent: "a2", Kind: KindContainer, Container: "web", Port: 80, Exp: exp}, wantErr: ErrRouteAgent},
		{name: "expired", route: Route{Agent: "a1", Kind: KindContainer, Container: "web", Port: 80, Exp: now.Unix()}, wantErr: ErrRouteExpired},
		{name: "too far ahead", route: Route{Agent: "a1", Kind: KindContainer, Container: "web", Port: 80, Exp: now.Add(time.Hour).Unix()}, wantErr: ErrRouteExpired},
		{name: "wrong key", route: Route{Agent: "a1", Kind: KindContainer, Container: "web", Port: 80, Exp: exp}, key: otherKey, wantErr: ErrRouteSignature},
		{name: "tampered payload", route: Route{Agent: "a1", Kind: KindContainer, Container: "web", Port: 80, Exp: exp},
			tamper: func(s string) string { return "x" + s }, wantErr: ErrRouteSignature},
		{name: "free address kind", route: Route{Agent: "a1", Kind: "tcp", Container: "192.168.1.1", Port: 22, Exp: exp}, wantErr: ErrKindNotAllowed},
		{name: "docker disabled", route: Route{Agent: "a1", Kind: KindDocker, Exp: exp}, wantErr: ErrKindNotAllowed},
		{name: "docker enabled", route: Route{Agent: "a1", Kind: KindDocker, Exp: exp}, docker: "/run/docker.sock", wantAddr: "/run/docker.sock"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			key := priv
			if tc.key != nil {
				key = tc.key
			}
			tok, err := tc.route.Sign(key)
			if err != nil {
				t.Fatal(err)
			}
			if tc.tamper != nil {
				tok = tc.tamper(tok)
			}
			a := &Authorizer{ServerKey: pub, Self: "a1", Resolver: res, DockerSocket: tc.docker, Now: func() time.Time { return now }}
			_, addr, err := a.Authorize(context.Background(), tok)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || addr != tc.wantAddr {
				t.Fatalf("addr = %q, err = %v, want %q", addr, err, tc.wantAddr)
			}
		})
	}
}

// echoTarget accepts connections and echoes one line per connection.
func echoTarget(t *testing.T) int {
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
				line, err := bufio.NewReader(c).ReadString('\n')
				if err == nil {
					_, _ = io.WriteString(c, "echo "+line)
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

type dialer interface {
	Dial(context.Context, Route) (net.Conn, error)
}

func TestTunnelEndToEnd(t *testing.T) {
	for _, lib := range []string{LibYamux, LibSmux, LibRD} {
		t.Run(lib, func(t *testing.T) {
			pub, priv := testKeys(t)
			port := echoTarget(t)
			auth := &Authorizer{
				ServerKey: pub, Self: "a1", allowLoopback: true,
				Resolver: fakeResolver{"web": {OptIn: true, Running: true, ExposedTCP: map[int]bool{port: true}, IPs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}},
			}
			authn := AuthenticateBearer("secret")
			var d dialer
			var h http.Handler
			if lib == LibRD {
				rs := &RDServer{Key: priv, Authenticate: authn, Slots: 2}
				h, d = rs.Handler(), rs
			} else {
				s := &Server{Mux: MuxConfig{Lib: lib}, Key: priv, Authenticate: authn}
				h, d = s, s
			}
			srv := httptest.NewServer(h)
			t.Cleanup(srv.Close)

			hdr := http.Header{"Authorization": {"Bearer secret"}, "X-Agent-ID": {"a1"}}
			url := "ws" + strings.TrimPrefix(srv.URL, "http")
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			if lib == LibRD {
				go (&RDAgent{URL: url, Header: hdr, Conns: 2, Auth: auth}).Run(ctx)
			} else {
				go (&Agent{URL: url, Header: hdr, Mux: MuxConfig{Lib: lib}, Conns: 2, Auth: auth}).Run(ctx)
			}

			var conn net.Conn
			var err error
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				conn, err = d.Dial(ctx, Route{Agent: "a1", Kind: KindContainer, Container: "web", Port: port})
				if !errors.Is(err, ErrNoSession) {
					break
				}
			}
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(conn, "hi\n"); err != nil {
				t.Fatal(err)
			}
			got, err := bufio.NewReader(conn).ReadString('\n')
			if err != nil || got != "echo hi\n" {
				t.Fatalf("got %q, err %v", got, err)
			}

			if !refused(d.Dial(ctx, Route{Agent: "a1", Kind: KindContainer, Container: "web", Port: port + 1})) {
				t.Fatal("dial to a port the container does not expose succeeded")
			}
			if !refused(d.Dial(ctx, Route{Agent: "a1", Kind: KindDocker})) {
				t.Fatal("docker dial succeeded although the agent did not enable it")
			}
			_, err = d.Dial(ctx, Route{Agent: "a9", Kind: KindContainer, Container: "web", Port: port})
			if !errors.Is(err, ErrNoSession) {
				t.Fatalf("dial to unknown agent: %v", err)
			}
		})
	}
}

// refused reports whether a dial failed. remotedialer returns the conn before
// the agent has answered and reports a refusal on the first read instead.
func refused(c net.Conn, err error) bool {
	if err != nil {
		return true
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = c.Read(make([]byte, 1))
	return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
}

func TestAuthenticateBearer(t *testing.T) {
	auth := AuthenticateBearer("s3cret")
	tests := []struct {
		authz, id string
		ok        bool
	}{
		{"Bearer s3cret", "a1", true},
		{"Bearer s3cret", "", false},
		{"Bearer wrong", "a1", false},
		{"", "a1", false},
	}
	for i, tc := range tests {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set("Authorization", tc.authz)
			r.Header.Set("X-Agent-ID", tc.id)
			if _, ok := auth(r); ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
		})
	}
}
