package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// channelImageRe matches the references image updates install:
// repository:version@sha256:digest.
var channelImageRe = regexp.MustCompile(`^[a-z0-9.-]+(?::[0-9]+)?(?:/[a-z0-9._-]+)+:([0-9]+\.[0-9]+\.[0-9]+)@sha256:[0-9a-f]{64}$`)

// ValidChannelImage reports whether img names one image by digest.
func ValidChannelImage(img string) bool { return channelImageRe.MatchString(img) }

var (
	// ErrRoutesUnhealthy means the routes stopped answering after a switch.
	ErrRoutesUnhealthy = errors.New("routes stopped answering after the switch")
	// ErrImageMoved means the proxy no longer runs the image a switch was
	// planned from, because someone switched it meanwhile.
	ErrImageMoved = errors.New("the proxy image changed while the update was prepared")
	// ErrImagePull means the new image could not be pulled; nothing was
	// switched and a later attempt may succeed.
	ErrImagePull = errors.New("pulling the new proxy image failed")
)

// CurrentImage returns the image the proxy runs and whether it is a
// custom image set with DOCKMESH_PROXY_IMAGE.
func (s *Service) CurrentImage() (img string, custom bool) {
	return s.currentImage(), s.imageOverride
}

// SwitchChannelImage moves the proxy from the image from to img, an image
// from the channel manifest. The image is pulled first. Like a version
// switch, the new container must load the config; then every route that
// answered before must still complete a TLS handshake with a valid
// certificate and not answer with a server error. Otherwise the old image
// comes back and the error wraps ErrVersionSwitchFailed. The switch runs
// detached from ctx, so a client that disconnects while the container is
// replaced doesn't turn it into a rollback.
func (s *Service) SwitchChannelImage(ctx context.Context, from, img string) (VersionChange, error) {
	if s.imageOverride {
		return VersionChange{}, ErrVersionReadOnly
	}
	if !ValidChannelImage(img) {
		return VersionChange{}, fmt.Errorf("%w: %q is not a digest reference", ErrUnknownVersion, img)
	}
	if s.settings == nil {
		return VersionChange{}, errSettingsUnavailable
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*switchTimeout)
	defer cancel()
	if from != img && (s.docker != nil || s.pullImage != nil) {
		if err := s.ensureImage(ctx, img); err != nil {
			return VersionChange{}, fmt.Errorf("%w: %w", ErrImagePull, err)
		}
	}
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	oldImage := s.currentImage()
	if oldImage != from {
		return VersionChange{}, ErrImageMoved
	}
	old := s.storedVersion()
	var before map[string]routeHealth
	if s.Enabled() && oldImage != img {
		before = s.probeRoutes(ctx)
		if !anyHealthy(before) && len(before) > 0 {
			slog.Warn("proxy: no site answered before the image switch, so the switch is checked only by the config load", "sites", len(before))
		}
	}
	target := CaddyVersion{Version: versionOfImage(img), Image: img, channel: true}
	ch, err := s.switchLocked(ctx, target)
	if err != nil || len(before) == 0 {
		return ch, err
	}
	broken := s.waitRoutes(ctx, before)
	if len(broken) == 0 {
		return ch, nil
	}
	healthErr := fmt.Errorf("%w: %s", ErrRoutesUnhealthy, strings.Join(broken, "; "))
	s.setImage(oldImage)
	s.restoreVersion(ctx, old)
	rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), switchTimeout)
	defer rbCancel()
	if rbErr := s.startAndVerify(rbCtx); rbErr != nil {
		s.enabled.Store(false)
		return ch, fmt.Errorf("%w: %w, and %w: %w", ErrVersionSwitchFailed, healthErr, ErrVersionRollbackFailed, rbErr)
	}
	ch.Info = s.VersionInfo()
	return ch, fmt.Errorf("%w: %w; rolled back", ErrVersionSwitchFailed, healthErr)
}

// routeHealth is what one route answered: ok means the TLS handshake (for
// TLS sites) gave a certificate valid for the host now, and the response
// was not a server error.
type routeHealth struct {
	ok     bool
	detail string
}

func anyHealthy(m map[string]routeHealth) bool {
	for _, h := range m {
		if h.ok {
			return true
		}
	}
	return false
}

// maxProbedRoutes bounds the health check of an install with many sites.
const maxProbedRoutes = 25

// healthWait is how long routes may take to answer again after a switch.
var healthWait = 60 * time.Second

func (s *Service) probeRoutes(ctx context.Context) map[string]routeHealth {
	routes, err := s.listRoutes(ctx)
	if err != nil {
		slog.Warn("proxy: listing routes for the health check failed", "err", err)
		return nil
	}
	var hosts []Route
	for _, r := range routes {
		if r.Enabled && r.optionsErr == nil && r.pathsErr == nil && !strings.HasPrefix(r.Host, "*") {
			hosts = append(hosts, r)
		}
	}
	sort.Slice(hosts, func(i, j int) bool { return hosts[i].ID < hosts[j].ID })
	if len(hosts) > maxProbedRoutes {
		hosts = hosts[:maxProbedRoutes]
	}
	probe := s.probeRoute
	if probe == nil {
		probe = probeRoute
	}
	out := make(map[string]routeHealth, len(hosts))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)
	for _, r := range hosts {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			h := probe(ctx, r.Host, r.TLSMode != "none")
			mu.Lock()
			out[r.Host] = h
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

// waitRoutes probes until every route that was healthy before is healthy
// again or healthWait ends, and returns the ones that are not.
func (s *Service) waitRoutes(ctx context.Context, before map[string]routeHealth) []string {
	deadline := time.Now().Add(healthWait)
	for {
		after := s.probeRoutes(ctx)
		var broken []string
		for host, b := range before {
			if !b.ok {
				continue
			}
			if a, ok := after[host]; ok && !a.ok {
				broken = append(broken, host+": "+a.detail)
			}
		}
		sort.Strings(broken)
		if len(broken) == 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return broken
		}
		select {
		case <-ctx.Done():
			return broken
		case <-time.After(3 * time.Second):
		}
	}
}

// probeRoute asks the local proxy for host, as a visitor would: Caddy runs
// on the host network, so 127.0.0.1 reaches it.
func probeRoute(ctx context.Context, host string, useTLS bool) routeHealth {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addr, scheme := "127.0.0.1:80", "http"
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	if useTLS {
		addr, scheme = "127.0.0.1:443", "https"
		// The certificate is checked below against the host name and the
		// current time; its issuer may be Caddy's internal CA.
		tr.TLSClientConfig = &tls.Config{ServerName: host, InsecureSkipVerify: true} //nolint:gosec // checked in checkLeaf
	}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+host+"/", nil)
	if err != nil {
		return routeHealth{detail: err.Error()}
	}
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return routeHealth{detail: err.Error()}
	}
	defer resp.Body.Close()
	if useTLS {
		if err := checkLeaf(resp.TLS, host, time.Now()); err != nil {
			return routeHealth{detail: err.Error()}
		}
	}
	if resp.StatusCode >= 500 {
		return routeHealth{detail: fmt.Sprintf("answered %d", resp.StatusCode)}
	}
	return routeHealth{ok: true}
}

func checkLeaf(cs *tls.ConnectionState, host string, now time.Time) error {
	if cs == nil || len(cs.PeerCertificates) == 0 {
		return errors.New("no certificate")
	}
	leaf := cs.PeerCertificates[0]
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return errors.New("certificate is not valid now")
	}
	if err := leaf.VerifyHostname(host); err != nil {
		var he x509.HostnameError
		if errors.As(err, &he) {
			return fmt.Errorf("certificate is not for %s", host)
		}
		return err
	}
	return nil
}
