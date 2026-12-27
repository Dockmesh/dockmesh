package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// KeyCustomImage is a Caddy image the admin built, for example with xcaddy
// and the DNS module of a provider without a guided form. Like
// DOCKMESH_PROXY_IMAGE it is never updated by Dockmesh.
const KeyCustomImage = "proxy_custom_image"

// KeyCustomImagePin is what the proxy container is created from while
// KeyCustomImage is set: the image by registry digest, or by its ID when it
// was built on the server. A tag alone could name another image later, and
// the image gets every DNS credential and private key.
const KeyCustomImagePin = "proxy_custom_image_pin"

var (
	// ErrCustomImageEnv means DOCKMESH_PROXY_IMAGE sets the image, so the
	// custom image setting can't change it.
	ErrCustomImageEnv = errors.New("the Caddy image is set with DOCKMESH_PROXY_IMAGE; change it there")
	// ErrCustomImageRef means the image reference is not one Dockmesh
	// accepts.
	ErrCustomImageRef = errors.New("the image must be a reference like registry.example.com/caddy:2.11 or …@sha256:<digest>")
	// ErrCustomImageGone means the pinned image was deleted from the
	// server and can't be pulled.
	ErrCustomImageGone = errors.New("the custom Caddy image is no longer on this server; build or pull it again and set it again under Caddy")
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

var imageIDRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func validCustomPin(pin string) bool {
	return imageIDRe.MatchString(pin) || ValidCustomImage(pin) && strings.Contains(pin, "@")
}

// customPin names what img is right now by digest. from is the image to
// look at, img itself or the ID a container runs.
func (s *Service) customPin(ctx context.Context, img, from string) (string, error) {
	if strings.Contains(img, "@") {
		return img, nil
	}
	id, digests, err := s.lookUpImage(ctx, from)
	if err != nil {
		return "", err
	}
	repo := img
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	for _, d := range digests {
		if strings.HasPrefix(d, repo+"@") && validCustomPin(d) {
			return d, nil
		}
	}
	if !validCustomPin(id) {
		return "", fmt.Errorf("image %s has no digest", img)
	}
	return id, nil
}

func (s *Service) lookUpImage(ctx context.Context, ref string) (id string, digests []string, err error) {
	if s.inspectImage != nil {
		return s.inspectImage(ctx, ref)
	}
	res, err := s.docker.Raw().ImageInspect(ctx, ref)
	if err != nil {
		return "", nil, fmt.Errorf("image inspect: %w", err)
	}
	return res.ID, res.RepoDigests, nil
}

// keptImageRepo names the tag Dockmesh puts on the pinned image. Docker's
// containerd image store deletes an image once its last tag moves on, even
// under a running container, and a failed switch needs the old one back.
const keptImageRepo = "dockmesh-proxy-custom"

func keptImageTag(pin string) string {
	hex := strings.TrimPrefix(pinDigest(pin), "sha256:")
	return keptImageRepo + ":" + hex[:min(12, len(hex))]
}

// pinDigest is the sha256:… part of a pin.
func pinDigest(pin string) string {
	if i := strings.LastIndex(pin, "sha256:"); i >= 0 {
		return pin[i:]
	}
	return ""
}

// localRef is the name Docker has the image pinned as img under: img, or
// its digest alone once only the tag of keepCustomImage is left.
func (s *Service) localRef(ctx context.Context, img string) string {
	digest := pinDigest(img)
	if digest == "" || s.customTag() == "" || s.docker == nil && s.inspectImage == nil {
		return img
	}
	if _, _, err := s.lookUpImage(ctx, img); !cerrdefs.IsNotFound(err) {
		return img
	}
	if _, _, err := s.lookUpImage(ctx, digest); err != nil {
		return img
	}
	return digest
}

// keepCustomImage tags the pinned custom image, so that it stays on the
// server until another one runs.
func (s *Service) keepCustomImage(ctx context.Context, pin string) {
	if s.docker == nil {
		return
	}
	if _, err := s.docker.Raw().ImageTag(ctx, client.ImageTagOptions{Source: s.localRef(ctx, pin), Target: keptImageTag(pin)}); err != nil {
		slog.Warn("proxy: tagging the custom Caddy image failed", "pin", pin, "err", err)
	}
}

// dropKeptImages removes the tags of keepCustomImage the proxy no longer
// needs.
func (s *Service) dropKeptImages(ctx context.Context) {
	if s.docker == nil {
		return
	}
	current := ""
	if s.customTag() != "" {
		current = keptImageTag(s.currentImage())
	}
	cli := s.docker.Raw()
	list, err := cli.ImageList(ctx, client.ImageListOptions{Filters: make(client.Filters).Add("reference", keptImageRepo)})
	if err != nil {
		slog.Warn("proxy: listing earlier custom Caddy images failed", "err", err)
		return
	}
	for _, img := range list.Items {
		for _, tag := range img.RepoTags {
			if !strings.HasPrefix(tag, keptImageRepo+":") || tag == current {
				continue
			}
			if _, err := cli.ImageRemove(ctx, tag, client.ImageRemoveOptions{}); err != nil {
				slog.Warn("proxy: removing an earlier custom Caddy image failed", "image", tag, "err", err)
			}
		}
	}
}

// customTag is the custom image as the admin entered it, "" without one or
// when DOCKMESH_PROXY_IMAGE sets the image.
func (s *Service) customTag() string {
	if s.envImage || s.settings == nil || !s.imageOverride.Load() {
		return ""
	}
	return s.settings.Get(KeyCustomImage, "")
}

// pinCustomImage pins a custom image stored by tag only: to the image of
// old, the proxy container created from that tag, or to the one the tag
// names now.
func (s *Service) pinCustomImage(ctx context.Context, old *container.InspectResponse) error {
	tag := s.customTag()
	if tag == "" || s.currentImage() != tag {
		return nil
	}
	from := tag
	if old != nil && old.Image != "" && s.matchesSpec(old, tag, old.Image) {
		if _, _, err := s.lookUpImage(ctx, old.Image); !cerrdefs.IsNotFound(err) {
			from = old.Image
		}
	}
	if from == tag {
		if err := s.ensureImage(ctx, tag); err != nil {
			return err
		}
	}
	pin, err := s.customPin(ctx, tag, from)
	if err != nil {
		return err
	}
	if pin == tag {
		return nil
	}
	if err := s.settings.Set(ctx, KeyCustomImagePin, pin); err != nil {
		return err
	}
	s.setImage(pin)
	slog.Info("proxy: pinned the custom Caddy image", "image", tag, "pin", pin)
	return nil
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
	if pin := s.settings.Get(KeyCustomImagePin, ""); validCustomPin(pin) {
		img = pin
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

// customSetting is the stored custom image and its pin.
type customSetting struct{ image, pin string }

func (s *Service) storeCustomImage(ctx context.Context, v customSetting) error {
	return s.settings.SetAll(ctx, map[string]string{KeyCustomImage: v.image, KeyCustomImagePin: v.pin})
}

// customImageGone reports whether the pinned image was deleted from the
// server.
func (s *Service) customImageGone(ctx context.Context) bool {
	img := s.currentImage()
	if s.customTag() == "" || s.docker == nil && s.inspectImage == nil {
		return false
	}
	_, _, err := s.lookUpImage(ctx, s.localRef(ctx, img))
	return cerrdefs.IsNotFound(err)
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
	if img != "" && s.docker == nil && s.pullImage == nil {
		return VersionChange{}, fmt.Errorf("%w: docker unavailable", ErrImagePull)
	}
	parent := context.WithoutCancel(ctx)
	pin := img
	if img != "" {
		pullCtx, cancel := context.WithTimeout(parent, switchTimeout)
		err := s.ensureImage(pullCtx, img)
		if err == nil {
			pin, err = s.customPin(pullCtx, img, img)
		}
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
	old := customSetting{s.settings.Get(KeyCustomImage, ""), s.settings.Get(KeyCustomImagePin, "")}
	stored := customSetting{img, pin}
	if pin == img {
		stored.pin = ""
	}
	target := pin
	if target == "" {
		target = s.channelImageAfterCustom()
	}
	ch := VersionChange{From: versionOfImage(oldImage), To: versionOfImage(target)}
	if target == oldImage && oldCustom == (img != "") {
		if stored != old {
			if err := s.storeCustomImage(ctx, stored); err != nil {
				return ch, err
			}
		}
		ch.Info = s.VersionInfo()
		return ch, nil
	}
	if s.legacyAdmin.Load() {
		return ch, ErrAdminSwitchPending
	}
	if !s.Enabled() && s.shouldRun != nil && s.shouldRun() && !s.customImageGone(ctx) {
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
		if err := s.storeCustomImage(parent, old); err != nil {
			slog.Warn("proxy: restoring the custom image setting failed", "err", err)
		}
		if !s.Enabled() {
			return nil
		}
		rbCtx, rbCancel := context.WithTimeout(parent, switchTimeout)
		defer rbCancel()
		return s.startAndVerify(rbCtx)
	}
	if err := s.storeCustomImage(ctx, stored); err != nil {
		return ch, err
	}
	s.setImage(target)
	s.imageOverride.Store(img != "")
	if img != "" {
		s.keepCustomImage(ctx, target)
	}
	defer func() { s.dropKeptImages(context.WithoutCancel(ctx)) }()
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
