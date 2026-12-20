package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
)

// KeyCustomImage is a Caddy image the admin built, for example with xcaddy
// and the DNS module of a provider without a guided form. Like
// DOCKMESH_PROXY_IMAGE it is never updated by Dockmesh.
const KeyCustomImage = "proxy_custom_image"

var (
	// ErrCustomImageEnv means DOCKMESH_PROXY_IMAGE sets the image, so the
	// custom image setting can't change it.
	ErrCustomImageEnv = errors.New("the Caddy image is set with DOCKMESH_PROXY_IMAGE; change it there")
	// ErrCustomImageRef means the image reference is not one Dockmesh
	// accepts.
	ErrCustomImageRef = errors.New("the image must be a reference like registry.example.com/caddy:2.11 or …@sha256:<digest>")
	// ErrCustomImageInUse means DNS providers without a guided form need
	// the custom image.
	ErrCustomImageInUse = errors.New("DNS providers of type \"Other provider\" need the custom image; delete them first")
)

// customImageRe is a Docker image reference with a registry or namespace
// path, an optional tag and an optional digest.
var customImageRe = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*(?::[0-9]{1,5})?(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)+(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(?:@sha256:[a-f0-9]{64})?$`)

// ValidCustomImage reports whether img may be set as custom image.
func ValidCustomImage(img string) bool {
	return len(img) <= 255 && customImageRe.MatchString(img)
}

// applyStoredCustomImage selects the stored custom image at boot, unless
// DOCKMESH_PROXY_IMAGE sets one.
func (s *Service) applyStoredCustomImage() {
	if s.envImage || s.settings == nil {
		return
	}
	img := s.settings.Get(KeyCustomImage, "")
	if img == "" {
		return
	}
	if !ValidCustomImage(img) {
		slog.Warn("proxy: stored custom Caddy image is not a valid reference, ignoring it", "stored", img)
		return
	}
	s.setImage(img)
	s.imageOverride.Store(true)
}

// CustomImage returns the custom image, the setting or
// DOCKMESH_PROXY_IMAGE when that is set, and whether it comes from the
// environment.
func (s *Service) CustomImage() (img string, fromEnv bool) {
	if s.envImage {
		return s.currentImage(), true
	}
	if s.settings == nil {
		return "", false
	}
	return s.settings.Get(KeyCustomImage, ""), false
}

// channelImageAfterCustom is the image the proxy runs once the custom
// image is cleared: the stored channel or tested version, or the DNS image
// while DNS-01 is on.
func (s *Service) channelImageAfterCustom() string {
	img := DefaultProxyImage
	if stored := s.settings.Get(KeyCaddyImage, ""); ValidChannelImage(stored) {
		img = stored
	} else if tv, ok := findVersion(s.settings.Get(KeyCaddyVersion, "")); ok {
		img = tv.Image
	}
	if s.dnsOn.Load() && !IsDNSImage(img) {
		img = s.wantDNSImage()
	}
	return img
}

// SetCustomImage moves the proxy to img, or back to the channel image when
// img is empty. Like an image update the new container must load the
// config and every site that answered before must still answer;
// otherwise the old image comes back and the error wraps
// ErrVersionSwitchFailed. The modules the config needs must be in the
// image, so a custom image without the DNS modules in use fails here.
func (s *Service) SetCustomImage(ctx context.Context, img string) (VersionChange, error) {
	img = strings.TrimSpace(img)
	if s.envImage {
		return VersionChange{}, ErrCustomImageEnv
	}
	if img != "" && !ValidCustomImage(img) {
		return VersionChange{}, ErrCustomImageRef
	}
	if s.settings == nil {
		return VersionChange{}, errSettingsUnavailable
	}
	parent := context.WithoutCancel(ctx)
	if img != "" && s.Enabled() && (s.docker != nil || s.pullImage != nil) {
		pullCtx, cancel := context.WithTimeout(parent, switchTimeout)
		err := s.ensureImage(pullCtx, img)
		cancel()
		if err != nil {
			return VersionChange{}, fmt.Errorf("%w: %w", ErrImagePull, err)
		}
	}
	// Taken before lifecycle, in the order provider changes take them, so
	// no custom provider is created while the image is cleared.
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	if img == "" {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM proxy_dns_providers WHERE provider = ?`, customDNS).Scan(&n); err != nil {
			return VersionChange{}, err
		}
		if n > 0 {
			return VersionChange{}, ErrCustomImageInUse
		}
	}
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	ctx, cancel := context.WithTimeout(parent, 2*switchTimeout)
	defer cancel()

	oldImage, oldCustom := s.currentImage(), s.imageOverride.Load()
	oldSetting := s.settings.Get(KeyCustomImage, "")
	target := img
	if target == "" {
		target = s.channelImageAfterCustom()
	}
	ch := VersionChange{From: versionOfImage(oldImage), To: versionOfImage(target)}
	if target == oldImage && oldCustom == (img != "") {
		ch.Info = s.VersionInfo()
		return ch, nil
	}
	if s.legacyAdmin.Load() {
		return ch, ErrAdminSwitchPending
	}
	if !s.Enabled() && s.shouldRun != nil && s.shouldRun() {
		return ch, ErrProxyNotRunning
	}
	var before map[string]routeHealth
	if s.Enabled() {
		before = s.probeRoutes(ctx)
		if !anyHealthy(before) && len(before) > 0 {
			slog.Warn("proxy: no site answered before the image switch, so the switch is checked only by the config load", "sites", len(before))
		}
	}
	restore := func() error {
		s.setImage(oldImage)
		s.imageOverride.Store(oldCustom)
		if err := s.settings.Set(parent, KeyCustomImage, oldSetting); err != nil {
			slog.Warn("proxy: restoring the custom image setting failed", "err", err)
		}
		if !s.Enabled() {
			return nil
		}
		rbCtx, rbCancel := context.WithTimeout(parent, switchTimeout)
		defer rbCancel()
		return s.startAndVerify(rbCtx)
	}
	if err := s.settings.Set(ctx, KeyCustomImage, img); err != nil {
		return ch, err
	}
	s.setImage(target)
	s.imageOverride.Store(img != "")
	if !s.Enabled() {
		ch.Info = s.VersionInfo()
		return ch, nil
	}
	swCtx, swCancel := context.WithTimeout(parent, switchTimeout)
	err := s.startAndVerify(swCtx)
	swCancel()
	if err == nil {
		if broken := s.waitRoutes(ctx, before); len(broken) > 0 {
			err = fmt.Errorf("%w: %s", ErrRoutesUnhealthy, strings.Join(broken, "; "))
		}
	}
	if err != nil {
		if rbErr := restore(); rbErr != nil {
			s.enabled.Store(false)
			return ch, fmt.Errorf("%w: %w, and %w: %w", ErrVersionSwitchFailed, err, ErrVersionRollbackFailed, rbErr)
		}
		ch.Info = s.VersionInfo()
		if ctx.Err() != nil {
			return ch, fmt.Errorf("%w; rolled back", ErrHealthCheckTimedOut)
		}
		return ch, fmt.Errorf("%w: %w; rolled back", ErrVersionSwitchFailed, err)
	}
	ch.Info = s.VersionInfo()
	return ch, nil
}
