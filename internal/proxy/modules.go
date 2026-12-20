package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/docker"
)

// errModulesUnknown means the proxy isn't running, so its modules can't be
// listed.
var errModulesUnknown = errors.New("the proxy is not running")

// proxyModules returns the Caddy modules of the running proxy, each with
// the Go package it comes from. Caddy prints no package for modules of
// the main module of its build, which is how Dockmesh's own modules show.
func (s *Service) proxyModules(ctx context.Context) (map[string]string, error) {
	if s.listModules != nil {
		return s.listModules(ctx)
	}
	if s.docker == nil {
		return nil, errModulesUnknown
	}
	if _, running := s.state(ctx); !running {
		return nil, errModulesUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, code, err := docker.RunExec(ctx, s.docker.Raw(), ProxyContainerName, []string{"caddy", "list-modules", "--packages"}, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("listing the proxy's Caddy modules: %w", err)
	}
	if code != 0 {
		return nil, fmt.Errorf("listing the proxy's Caddy modules: caddy exited with %d", code)
	}
	return parseModules(out), nil
}

func (s *Service) proxyRunning(ctx context.Context) bool {
	_, err := s.proxyModules(ctx)
	return !errors.Is(err, errModulesUnknown)
}

func parseModules(out []byte) map[string]string {
	mods := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || len(f) > 2 || !strings.Contains(f[0], ".") || strings.HasSuffix(f[0], ":") {
			continue
		}
		pkg := ""
		if len(f) == 2 {
			pkg = f[1]
		}
		mods[f[0]] = pkg
	}
	return mods
}

// ErrDNSModuleMissing means the proxy image lacks a module the DNS
// provider needs.
var ErrDNSModuleMissing = errors.New("the proxy image lacks a module this DNS provider needs")

// ErrDNSNeedsCustomImage means a provider without a guided form needs a
// custom Caddy image that carries its module.
var ErrDNSNeedsCustomImage = errors.New("set a custom Caddy image with the provider's module under Caddy first")

// communityOVH is the OVHcloud module that only knows application keys.
const communityOVH = "github.com/caddy-dns/ovh"

// checkDNSModules refuses a provider the running proxy can't load. A
// stopped proxy is not checked.
func (s *Service) checkDNSModules(ctx context.Context, kind DNSProviderKind, cfg map[string]string) error {
	custom := kind.Key == customDNS
	if !custom && (kind.Key != "ovh" || kind.method(cfg) != ovhOAuth2) {
		return nil
	}
	if custom && !s.imageOverride.Load() {
		return ErrDNSNeedsCustomImage
	}
	mods, err := s.proxyModules(ctx)
	if errors.Is(err, errModulesUnknown) {
		return nil
	}
	if err != nil {
		return err
	}
	if custom {
		if _, ok := mods["dns.providers."+cfg["module"]]; !ok {
			return fmt.Errorf("%w: the proxy image has no module dns.providers.%s; build the image with it", ErrDNSModuleMissing, cfg["module"])
		}
		return nil
	}
	pkg, ok := mods["dns.providers.ovh"]
	if !ok || pkg == communityOVH {
		return fmt.Errorf("%w: OVHcloud service accounts need a newer Dockmesh Caddy image; update the proxy image or sign in with an application key", ErrDNSModuleMissing)
	}
	return nil
}
