package proxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"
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

func TestCheckLeaf(t *testing.T) {
	now := time.Now()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := func(names []string, from, to time.Time) *tls.ConnectionState {
		tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "x"}, DNSNames: names, NotBefore: from, NotAfter: to}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return &tls.ConnectionState{PeerCertificates: []*x509.Certificate{c}}
	}
	day := 24 * time.Hour
	for _, tc := range []struct {
		name string
		cs   *tls.ConnectionState
		ok   bool
	}{
		{"valid", cert([]string{"app.example.com"}, now.Add(-day), now.Add(day)), true},
		{"wildcard", cert([]string{"*.example.com"}, now.Add(-day), now.Add(day)), true},
		{"other host", cert([]string{"other.example.com"}, now.Add(-day), now.Add(day)), false},
		{"expired", cert([]string{"app.example.com"}, now.Add(-2*day), now.Add(-day)), false},
		{"not yet valid", cert([]string{"app.example.com"}, now.Add(day), now.Add(2*day)), false},
		{"no certificate", &tls.ConnectionState{}, false},
	} {
		if err := checkLeaf(tc.cs, "app.example.com", now); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", tc.name, err)
		}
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
