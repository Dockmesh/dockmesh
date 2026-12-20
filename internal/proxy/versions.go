package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// CaddyVersion is a Caddy release tested with this Dockmesh version,
// pinned by digest.
type CaddyVersion struct {
	Version string `json:"version"`
	Image   string `json:"image"`
	// channel marks an image from the channel manifest rather than one of
	// TestedVersions.
	channel bool
}

// TestedVersions is oldest first; the last entry is the default.
var TestedVersions = []CaddyVersion{
	{Version: "2.11.6", Image: "caddy:2.11.6@sha256:3422ce6de165df66534f9b9ba50efaf457114ec961763cc52f5dbdaac2972d73"},
	{Version: "2.11.7", Image: DefaultProxyImage},
}

var (
	ErrVersionReadOnly       = errors.New("the proxy runs a custom Caddy image, so Dockmesh doesn't manage its version")
	ErrUnknownVersion        = errors.New("not a Caddy version tested with this Dockmesh release")
	ErrNoPreviousVersion     = errors.New("no previous Caddy version to roll back to")
	ErrVersionSwitchFailed   = errors.New("caddy version switch failed")
	ErrVersionRollbackFailed = errors.New("going back to the previous version failed")
	ErrProxyNotRunning       = errors.New("the proxy should run but isn't running yet; switch the version once it runs again")
	ErrAdminSwitchPending    = errors.New("the proxy still runs on its old admin port; restart Dockmesh to finish moving it to the socket, then switch the version")

	errSettingsUnavailable = errors.New("settings store unavailable")
)

// VersionInfo describes which Caddy runs and which it can switch to.
type VersionInfo struct {
	// Current is empty when a custom image runs.
	Current   string         `json:"current"`
	Image     string         `json:"image"`
	Default   string         `json:"default"`
	Previous  string         `json:"previous,omitempty"`
	Available []CaddyVersion `json:"available"`
	// Managed is false while a custom image runs; ReadOnlyReason says
	// why.
	Managed        bool   `json:"managed"`
	ReadOnlyReason string `json:"read_only_reason,omitempty"`
	// CustomImage is the custom image set in the UI; CustomFromEnv is set
	// when DOCKMESH_PROXY_IMAGE sets the image instead.
	CustomImage   string `json:"custom_image"`
	CustomFromEnv bool   `json:"custom_from_env"`
}

func findVersion(v string) (CaddyVersion, bool) {
	for _, tv := range TestedVersions {
		if tv.Version == v {
			return tv, true
		}
	}
	return CaddyVersion{}, false
}

func versionOfImage(img string) string {
	for _, tv := range TestedVersions {
		if tv.Image == img {
			return tv.Version
		}
	}
	if m := channelImageRe.FindStringSubmatch(img); m != nil {
		return m[1]
	}
	return ""
}

func (s *Service) currentImage() string {
	s.imageMu.RLock()
	defer s.imageMu.RUnlock()
	return s.image
}

func (s *Service) setImage(img string) {
	s.imageMu.Lock()
	s.image = img
	s.imageMu.Unlock()
}

// applyStoredVersion selects the version saved by the last switch. A
// version this release no longer ships falls back to the default.
func (s *Service) applyStoredVersion() {
	if s.imageOverride.Load() || s.settings == nil {
		return
	}
	if img := s.settings.Get(KeyCaddyImage, ""); img != "" {
		if ValidChannelImage(img) {
			s.setImage(img)
			return
		}
		slog.Warn("proxy: stored Caddy image is not a digest reference, using the stored version", "stored", img)
	}
	v := s.settings.Get(KeyCaddyVersion, "")
	if v == "" {
		return
	}
	tv, ok := findVersion(v)
	if !ok {
		slog.Info("proxy: stored Caddy version is not shipped by this release, using the default", "stored", v, "default", versionOfImage(DefaultProxyImage))
		return
	}
	s.setImage(tv.Image)
}

// VersionInfo reports the running and available Caddy versions.
func (s *Service) VersionInfo() *VersionInfo {
	img := s.currentImage()
	info := &VersionInfo{
		Current:   versionOfImage(img),
		Image:     img,
		Default:   versionOfImage(DefaultProxyImage),
		Available: TestedVersions,
		Managed:   !s.imageOverride.Load(),
	}
	if s.imageOverride.Load() {
		info.ReadOnlyReason = ErrVersionReadOnly.Error()
	}
	info.CustomImage, info.CustomFromEnv = s.CustomImage()
	if s.settings != nil {
		info.Previous = s.settings.Get(KeyCaddyPrevious, "")
	}
	return info
}

// VersionChange is the outcome of a switch: From and To are the versions
// before and after it, read while holding the switch lock.
type VersionChange struct {
	From, To string
	Info     *VersionInfo
}

// switchTimeout bounds a switch, which may pull an image and recreates
// the container twice when it has to go back.
const switchTimeout = 5 * time.Minute

// SwitchVersion moves the proxy to another tested Caddy version. When
// the proxy runs, the container is recreated with the new image and
// must load the current config; otherwise the old version is restored
// and ErrVersionSwitchFailed returned. The image of the version left
// behind is kept for a rollback; older tested images are removed.
func (s *Service) SwitchVersion(ctx context.Context, version string) (VersionChange, error) {
	if s.imageOverride.Load() {
		return VersionChange{}, ErrVersionReadOnly
	}
	target, ok := findVersion(version)
	if !ok {
		return VersionChange{}, ErrUnknownVersion
	}
	if err := s.checkKeepsDNS(target.Image); err != nil {
		return VersionChange{}, err
	}
	if s.settings == nil {
		return VersionChange{}, errSettingsUnavailable
	}
	// Held across the enabled check and the restart, so a disable in
	// between isn't undone.
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	return s.switchLocked(ctx, target)
}

// RollbackVersion switches back to the version before the last switch.
func (s *Service) RollbackVersion(ctx context.Context) (VersionChange, error) {
	if s.imageOverride.Load() {
		return VersionChange{}, ErrVersionReadOnly
	}
	if s.settings == nil {
		return VersionChange{}, ErrNoPreviousVersion
	}
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	// Tested images have no registry path, so only a channel image matches.
	if prev := s.settings.Get(KeyCaddyImagePrevious, ""); ValidChannelImage(prev) {
		if err := s.checkKeepsDNS(prev); err != nil {
			return VersionChange{}, err
		}
		return s.switchLocked(ctx, CaddyVersion{Version: versionOfImage(prev), Image: prev, channel: true})
	}
	target, ok := findVersion(s.settings.Get(KeyCaddyPrevious, ""))
	if !ok {
		return VersionChange{}, ErrNoPreviousVersion
	}
	if err := s.checkKeepsDNS(target.Image); err != nil {
		return VersionChange{}, err
	}
	return s.switchLocked(ctx, target)
}

// switchLocked runs detached from the request: once the old container
// is removed, a cancelled request must not stop the new one or the way
// back from being created.
func (s *Service) switchLocked(ctx context.Context, target CaddyVersion) (VersionChange, error) {
	oldImage := s.currentImage()
	ch := VersionChange{From: versionOfImage(oldImage), To: target.Version}
	if oldImage == target.Image {
		ch.Info = s.VersionInfo()
		return ch, nil
	}
	if s.legacyAdmin.Load() {
		return ch, ErrAdminSwitchPending
	}
	// Without a running container the switch couldn't be checked, and the
	// watchdog would start the new version unchecked.
	if !s.Enabled() && s.shouldRun != nil && s.shouldRun() {
		return ch, ErrProxyNotRunning
	}
	// Stored first, so the next boot runs what the container runs.
	old := s.storedVersion()
	if err := s.storeVersion(ctx, versionKeys(target, ch.From, oldImage, old)); err != nil {
		s.restoreVersion(ctx, old)
		return ch, err
	}
	s.setImage(target.Image)
	if s.Enabled() {
		swCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), switchTimeout)
		err := s.startAndVerify(swCtx)
		cancel()
		if err != nil {
			s.setImage(oldImage)
			s.restoreVersion(ctx, old)
			rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), switchTimeout)
			defer rbCancel()
			if rbErr := s.startAndVerify(rbCtx); rbErr != nil {
				// Lets the watchdog keep retrying the old version.
				s.enabled.Store(false)
				return ch, fmt.Errorf("%w: Caddy %s did not come up with the config (%w), and %w: %w",
					ErrVersionSwitchFailed, target.Version, err, ErrVersionRollbackFailed, rbErr)
			}
			return ch, fmt.Errorf("%w: Caddy %s did not come up with the config (%w); rolled back", ErrVersionSwitchFailed, target.Version, err)
		}
	}
	pruneCtx, pruneCancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer pruneCancel()
	s.pruneImages(pruneCtx, target.Image, oldImage)
	ch.Info = s.VersionInfo()
	return ch, nil
}

// selectionKeys are the settings that select the image at boot.
var selectionKeys = []string{KeyCaddyVersion, KeyCaddyPrevious, KeyCaddyImage, KeyCaddyImagePrevious}

func (s *Service) storedVersion() map[string]string {
	m := map[string]string{}
	for _, k := range selectionKeys {
		m[k] = s.settings.Get(k, "")
	}
	return m
}

// versionKeys returns the stored selection after switching from oldImage
// to target. A tested version clears the channel image, so the version
// applies at boot; a channel image keeps the tested version as it was.
func versionKeys(target CaddyVersion, from, oldImage string, old map[string]string) map[string]string {
	m := map[string]string{
		KeyCaddyVersion:       target.Version,
		KeyCaddyPrevious:      from,
		KeyCaddyImage:         "",
		KeyCaddyImagePrevious: oldImage,
	}
	if target.channel {
		m[KeyCaddyVersion] = old[KeyCaddyVersion]
		m[KeyCaddyImage] = target.Image
	}
	return m
}

func (s *Service) storeVersion(ctx context.Context, m map[string]string) error {
	for _, k := range selectionKeys {
		if err := s.settings.Set(ctx, k, m[k]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) restoreVersion(ctx context.Context, m map[string]string) {
	if err := s.storeVersion(context.WithoutCancel(ctx), m); err != nil {
		slog.Warn("proxy: restoring the stored Caddy version failed", "err", err)
	}
}

// startAndVerify recreates the container with the current image and
// checks that Caddy runs the config Dockmesh loaded into it. Callers hold
// s.lifecycle.
func (s *Service) startAndVerify(ctx context.Context) error {
	if s.startProxy != nil {
		return s.startProxy(ctx)
	}
	if s.docker == nil {
		return errors.New("docker unavailable")
	}
	if err := s.enableLocked(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	running, err := runningConfig(ctx)
	if err != nil {
		return err
	}
	if s.lastLoaded == nil || !sameConfig(running, s.lastLoaded) {
		return errors.New("the running config differs from the config Dockmesh loaded")
	}
	return nil
}

// pruneImages removes tested Caddy images other than keep. Images still
// used by a container are left alone by Docker.
func (s *Service) pruneImages(ctx context.Context, keep ...string) {
	if s.docker == nil {
		return
	}
	kept := map[string]bool{}
	for _, k := range keep {
		kept[k] = true
	}
	for _, tv := range TestedVersions {
		if kept[tv.Image] {
			continue
		}
		ref := digestRef(tv.Image)
		if _, err := s.docker.Raw().ImageRemove(ctx, ref, client.ImageRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
			slog.Debug("proxy: removing old Caddy image failed", "image", ref, "err", err)
		}
	}
}

// digestRef turns name:tag@sha256:… into name@sha256:…, the form Docker
// accepts for removal.
func digestRef(img string) string {
	name, digest, ok := strings.Cut(img, "@")
	if !ok {
		return img
	}
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return name + "@" + digest
}
