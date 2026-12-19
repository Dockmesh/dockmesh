package proxy

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	channelOld = "docker.io/library/caddy:2.11.8@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	channelNew = "docker.io/library/caddy:2.11.9@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

func TestValidChannelImage(t *testing.T) {
	for _, tc := range []struct {
		img string
		ok  bool
	}{
		{channelNew, true},
		{"ghcr.io/dockmesh/caddy:2.11.9@sha256:" + strings.Repeat("a", 64), true},
		{"127.0.0.1:5000/caddy:2.11.9@sha256:" + strings.Repeat("a", 64), true},
		{DefaultProxyImage, false},
		{"docker.io/library/caddy:2.11.9", false},
		{"docker.io/library/caddy@sha256:" + strings.Repeat("a", 64), false},
		{"docker.io/library/caddy:latest@sha256:" + strings.Repeat("a", 64), false},
		{"docker.io/library/caddy:2.11.9@sha256:" + strings.Repeat("a", 63), false},
		{"docker.io/library/caddy:2.11.9@sha256:" + strings.Repeat("a", 64) + "\n", false},
	} {
		if got := ValidChannelImage(tc.img); got != tc.ok {
			t.Errorf("ValidChannelImage(%q) = %v, want %v", tc.img, got, tc.ok)
		}
	}
}

// channelService is a running proxy with one TLS site whose health the
// test controls per image.
func channelService(t *testing.T, healthy func(img string) bool) (*Service, memSettings, *[]string) {
	t.Helper()
	s, st, started := versionService(t, "")
	ctx := context.Background()
	if _, err := s.CreateRoute(ctx, RouteSpec{Host: "app.example.com", Upstream: "10.0.0.5:8080", TLSMode: "auto"}); err != nil {
		t.Fatal(err)
	}
	s.enabled.Store(true)
	s.probeRoute = func(_ context.Context, host string, useTLS bool) routeHealth {
		if host != "app.example.com" || !useTLS {
			t.Errorf("probed %s tls=%v", host, useTLS)
		}
		if healthy(s.currentImage()) {
			return routeHealth{ok: true}
		}
		return routeHealth{detail: "answered 502"}
	}
	old := healthWait
	healthWait = 0
	t.Cleanup(func() { healthWait = old })
	return s, st, started
}

func TestSwitchChannelImage(t *testing.T) {
	ctx := context.Background()
	s, st, started := channelService(t, func(string) bool { return true })
	ch, err := s.SwitchChannelImage(ctx, s.currentImage(), channelNew)
	if err != nil {
		t.Fatal(err)
	}
	if ch.From != "2.11.7" || ch.To != "2.11.9" || ch.Info.Current != "2.11.9" {
		t.Fatalf("change = %+v / %+v", ch, ch.Info)
	}
	if st[KeyCaddyImage] != channelNew || st[KeyCaddyImagePrevious] != DefaultProxyImage || st[KeyCaddyVersion] != "" {
		t.Fatalf("settings = %v", st)
	}
	if len(*started) != 1 || (*started)[0] != channelNew {
		t.Fatalf("started = %v", *started)
	}

	// The next boot runs the channel image.
	boot := newServiceDB(t)
	boot.SetSettings(st)
	if boot.currentImage() != channelNew {
		t.Fatalf("boot image = %s", boot.currentImage())
	}

	// A manual rollback goes back to the tested default.
	ch, err = s.RollbackVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.currentImage() != DefaultProxyImage || st[KeyCaddyImage] != "" || st[KeyCaddyImagePrevious] != channelNew {
		t.Fatalf("after rollback: image %s, settings %v", s.currentImage(), st)
	}
	// And a second one returns to the channel image.
	if _, err := s.RollbackVersion(ctx); err != nil || s.currentImage() != channelNew || st[KeyCaddyImage] != channelNew {
		t.Fatalf("second rollback: err %v, image %s, settings %v", err, s.currentImage(), st)
	}
	if ch.To != "2.11.7" {
		t.Fatalf("rollback change = %+v", ch)
	}
}

func TestSwitchChannelImageRollsBackWhenRoutesBreak(t *testing.T) {
	ctx := context.Background()
	s, st, started := channelService(t, func(img string) bool { return img != channelNew })
	st[KeyCaddyImage] = channelOld
	st[KeyCaddyImagePrevious] = DefaultProxyImage
	s.setImage(channelOld)

	_, err := s.SwitchChannelImage(ctx, s.currentImage(), channelNew)
	if !errors.Is(err, ErrVersionSwitchFailed) || !errors.Is(err, ErrRoutesUnhealthy) || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "app.example.com: answered 502") {
		t.Fatalf("err doesn't name the route: %v", err)
	}
	if s.currentImage() != channelOld || st[KeyCaddyImage] != channelOld || st[KeyCaddyImagePrevious] != DefaultProxyImage {
		t.Fatalf("not rolled back: image %s, settings %v", s.currentImage(), st)
	}
	if len(*started) != 2 || (*started)[0] != channelNew || (*started)[1] != channelOld {
		t.Fatalf("started = %v", *started)
	}
}

// A route that was already broken before the switch doesn't fail it.
func TestSwitchChannelImageIgnoresRoutesBrokenBefore(t *testing.T) {
	s, st, _ := channelService(t, func(string) bool { return false })
	if _, err := s.SwitchChannelImage(context.Background(), s.currentImage(), channelNew); err != nil {
		t.Fatal(err)
	}
	if st[KeyCaddyImage] != channelNew {
		t.Fatalf("settings = %v", st)
	}
}

func TestSwitchChannelImageRollsBackWhenCaddyFails(t *testing.T) {
	s, st, _ := versionService(t, channelNew)
	s.enabled.Store(true)
	_, err := s.SwitchChannelImage(context.Background(), s.currentImage(), channelNew)
	if !errors.Is(err, ErrVersionSwitchFailed) || s.currentImage() != DefaultProxyImage || st[KeyCaddyImage] != "" {
		t.Fatalf("err %v, image %s, settings %v", err, s.currentImage(), st)
	}
}

func TestSwitchChannelImageRefused(t *testing.T) {
	s, _, _ := versionService(t, "")
	if _, err := s.SwitchChannelImage(context.Background(), s.currentImage(), "caddy:latest"); !errors.Is(err, ErrUnknownVersion) {
		t.Fatalf("tag reference: err = %v", err)
	}
	custom, _, _ := versionService(t, "")
	custom.SetImage("registry.example/caddy-custom:1")
	if _, err := custom.SwitchChannelImage(context.Background(), custom.currentImage(), channelNew); !errors.Is(err, ErrVersionReadOnly) {
		t.Fatalf("custom image: err = %v", err)
	}
}

func TestStoredChannelImageMustBeDigestRef(t *testing.T) {
	s := newServiceDB(t)
	s.SetSettings(memSettings{KeyCaddyImage: "evil.example/caddy:latest", KeyCaddyVersion: TestedVersions[0].Version})
	if s.currentImage() != TestedVersions[0].Image {
		t.Fatalf("image = %s", s.currentImage())
	}
}

func TestProbeRoute(t *testing.T) {
	ok := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "example.com" {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer ok.Close()
	roots := x509.NewCertPool()
	roots.AddCert(ok.Certificate())
	oldHTTPS := probeHTTPSAddr
	probeHTTPSAddr = ok.Listener.Addr().String()
	defer func() { probeHTTPSAddr = oldHTTPS }()
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		host  string
		roots *x509.CertPool
		ok    bool
	}{
		{"valid certificate", "example.com", roots, true},
		{"unknown issuer", "example.com", x509.NewCertPool(), false},
		{"certificate for another host", "other.test", roots, false},
	} {
		if h := probeRoute(ctx, tc.host, true, tc.roots); h.ok != tc.ok {
			t.Errorf("%s: %+v", tc.name, h)
		}
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer bad.Close()
	oldHTTP := probeHTTPAddr
	probeHTTPAddr = bad.Listener.Addr().String()
	defer func() { probeHTTPAddr = oldHTTP }()
	if h := probeRoute(ctx, "plain.example.com", false, nil); h.ok || h.detail != "answered 502" {
		t.Errorf("server error: %+v", h)
	}
}

// A request cancelled while the container is replaced, as when the
// browser's connection runs through this proxy, must not look like broken
// sites.
func TestSwitchChannelImageIgnoresCancelledRequest(t *testing.T) {
	s, st, _ := channelService(t, func(string) bool { return true })
	ctx, cancel := context.WithCancel(context.Background())
	probe := s.probeRoute
	s.probeRoute = func(pctx context.Context, host string, useTLS bool) routeHealth {
		if s.currentImage() == channelNew {
			cancel()
		}
		if pctx.Err() != nil {
			return routeHealth{detail: pctx.Err().Error()}
		}
		return probe(pctx, host, useTLS)
	}
	if _, err := s.SwitchChannelImage(ctx, s.currentImage(), channelNew); err != nil {
		t.Fatal(err)
	}
	if st[KeyCaddyImage] != channelNew {
		t.Fatalf("settings = %v", st)
	}
}

func TestSwitchChannelImagePullFailsBeforeSwitch(t *testing.T) {
	s, st, started := channelService(t, func(string) bool { return true })
	s.pullImage = func(context.Context, string) error { return errors.New("toomanyrequests") }
	_, err := s.SwitchChannelImage(context.Background(), s.currentImage(), channelNew)
	if !errors.Is(err, ErrImagePull) || errors.Is(err, ErrVersionSwitchFailed) {
		t.Fatalf("err = %v", err)
	}
	if len(*started) != 0 || st[KeyCaddyImage] != "" || s.currentImage() != DefaultProxyImage {
		t.Fatalf("switched anyway: started %v, settings %v", *started, st)
	}
}

// A version chosen by hand while an update was being prepared wins.
func TestSwitchChannelImageRefusedAfterManualSwitch(t *testing.T) {
	s, st, started := channelService(t, func(string) bool { return true })
	planned := s.currentImage()
	if _, err := s.SwitchVersion(context.Background(), TestedVersions[0].Version); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SwitchChannelImage(context.Background(), planned, channelNew); !errors.Is(err, ErrImageMoved) {
		t.Fatalf("err = %v", err)
	}
	if s.currentImage() != TestedVersions[0].Image || st[KeyCaddyImage] != "" || len(*started) != 1 {
		t.Fatalf("image %s, settings %v, started %v", s.currentImage(), st, *started)
	}
}

// A stopped proxy stores the selection; the image is pulled when it starts.
func TestSwitchChannelImageWhileOffDoesntPull(t *testing.T) {
	s, st, started := versionService(t, "")
	s.pullImage = func(context.Context, string) error { t.Error("pulled while the proxy is off"); return nil }
	if _, err := s.SwitchChannelImage(context.Background(), s.currentImage(), channelNew); err != nil {
		t.Fatal(err)
	}
	if st[KeyCaddyImage] != channelNew || len(*started) != 0 {
		t.Fatalf("settings %v, started %v", st, *started)
	}
}
