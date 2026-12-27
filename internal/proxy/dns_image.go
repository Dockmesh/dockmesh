package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
)

// DefaultDNSImage is Dockmesh's Caddy build with the DNS provider modules
// this release was tested with. DNS-01 moves the proxy to it when the
// channel manifest offers no stable release of that image.
const DefaultDNSImage = "ghcr.io/dockmesh/caddy:2.11.9@sha256:3db3632286487e674c8c245ea4e83c145468dd386ce6543eb2fdd8f35e4fb257"

// dnsImageRepo is the repository path of the images with the DNS modules;
// a mirror may serve them under another registry host.
const dnsImageRepo = "/dockmesh/caddy"

// IsDNSImage reports whether img is Dockmesh's Caddy build with the DNS
// modules.
func IsDNSImage(img string) bool {
	name, _, _ := strings.Cut(img, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return strings.HasSuffix(name, dnsImageRepo) && strings.Count(name, "/") == 2
}

// SecretsDirName is the directory below the data directory holding the
// files the proxy container reads DNS credentials and uploaded
// certificates from.
const SecretsDirName = "proxy-secrets"

func (s *Service) secretsDir() string {
	if s.adminSocketDir == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(s.adminSocketDir), SecretsDirName)
}

// mountsSecrets reports whether a container running img gets the secret
// files: every image while certificates are uploaded, else the DNS image
// always and a custom image while DNS-01 is on. Other containers keep the
// spec they had before either existed.
func (s *Service) mountsSecrets(img string) bool {
	if s.secretsDir() == "" {
		return false
	}
	if s.certsOn.Load() {
		return true
	}
	if s.imageOverride.Load() {
		return s.dnsOn.Load()
	}
	return IsDNSImage(img)
}

func (s *Service) secretsDirExists() bool {
	dir := s.secretsDir()
	if dir == "" {
		return false
	}
	_, err := os.Lstat(dir)
	return err == nil
}

// ensureSecretsDir creates the secret file directory, private to
// Dockmesh's user like the admin socket's.
func (s *Service) ensureSecretsDir() (string, error) {
	dir := s.secretsDir()
	if dir == "" {
		return "", errors.New("the proxy secrets directory is not set")
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("create proxy secrets directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("check proxy secrets directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	if !ownedByMe(info) {
		return "", fmt.Errorf("%s is not owned by the user Dockmesh runs as; remove it and restart Dockmesh", dir)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", fmt.Errorf("restrict proxy secrets directory: %w", err)
		}
	}
	return dir, nil
}

// writeSecretFiles writes files into the directory. Each file is written
// to a temporary name and renamed, so Caddy never reads half a credential.
func (s *Service) writeSecretFiles(files map[string][]byte) error {
	dir, err := s.ensureSecretsDir()
	if err != nil {
		return err
	}
	for name, content := range files {
		if strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
			return fmt.Errorf("invalid secret file name %q", name)
		}
		if cur, err := os.ReadFile(filepath.Join(dir, name)); err == nil && string(cur) == string(content) {
			continue
		}
		tmp, err := os.CreateTemp(dir, ".tmp-")
		if err != nil {
			return err
		}
		_, werr := tmp.Write(content)
		cerr := tmp.Close()
		if err := errors.Join(werr, cerr); err != nil {
			_ = os.Remove(tmp.Name())
			return err
		}
		if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
			_ = os.Remove(tmp.Name())
			return err
		}
	}
	return nil
}

// pruneSecretFiles removes every file of the directory not in keep.
func (s *Service) pruneSecretFiles(keep map[string][]byte) error {
	dir := s.secretsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, ok := keep[e.Name()]; !ok {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// LoadSecrets reads the stored DNS providers and certificates and writes
// their secret files; call after SetSecrets and before the proxy is
// enabled.
func (s *Service) LoadSecrets(ctx context.Context) error {
	if s.secrets == nil {
		return nil
	}
	return s.refreshSecrets(ctx)
}

// wantDNSImage is the image DNS-01 moves the proxy to.
func (s *Service) wantDNSImage() string {
	if s.dnsImage != nil {
		if img := s.dnsImage(); img != "" && ValidChannelImage(img) && IsDNSImage(img) {
			return img
		}
	}
	return DefaultDNSImage
}

// ensureDNSImage moves the proxy to the Caddy image with the DNS modules
// unless it runs one, through the same checked switch as an image update.
// A custom image (DOCKMESH_PROXY_IMAGE) is left alone; it must bring the
// modules itself.
func (s *Service) ensureDNSImage(ctx context.Context) (*VersionChange, error) {
	if s.imageOverride.Load() {
		return nil, nil
	}
	cur := s.currentImage()
	if IsDNSImage(cur) {
		return nil, nil
	}
	img := s.wantDNSImage()
	slog.Info("proxy: DNS-01 switched on, moving to the Caddy image with the DNS modules", "from", cur, "to", img)
	ch, err := s.SwitchChannelImage(ctx, cur, img)
	if err != nil {
		return nil, fmt.Errorf("moving the proxy to the Caddy image with the DNS modules: %w", err)
	}
	return &ch, nil
}

// checkKeepsDNS refuses a version switch to an image without the DNS
// modules while DNS-01 is on.
func (s *Service) checkKeepsDNS(img string) error {
	if s.dnsOn.Load() && !s.imageOverride.Load() && !IsDNSImage(img) {
		return ErrDNSNeedsImage
	}
	return nil
}

// dnsExpiryWarn is how long before a token's expiry date admins are told.
const dnsExpiryWarn = 14 * 24 * time.Hour

func dnsExpiryKey(id int64) string { return "proxy.dns-token-expiry." + strconv.FormatInt(id, 10) }

// checkDNSExpiry raises a notice for every DNS token that expires within
// dnsExpiryWarn and resolves it for the others.
func (s *Service) checkDNSExpiry(ctx context.Context) {
	if s.notices == nil {
		return
	}
	rows, err := s.dnsRows(ctx)
	if err != nil {
		slog.Warn("proxy: reading DNS providers for the expiry check failed", "err", err)
		return
	}
	for _, r := range rows {
		s.setDNSExpiryNotice(ctx, r.ID, r.Name, r.ExpiresAt)
	}
}

func (s *Service) setDNSExpiryNotice(ctx context.Context, id int64, name string, expires *time.Time) {
	if s.notices == nil {
		return
	}
	active := expires != nil && time.Until(*expires) < dnsExpiryWarn
	in := notices.RaiseInput{Key: dnsExpiryKey(id), Audience: notices.WithPermission("proxy.dns.manage"), Severity: notices.SevWarning,
		Link: "/proxy?tab=dns"}
	if active {
		date := expires.Format("2006-01-02")
		in.Title = i18n.Msg("notice.proxy_dns_expiry.title", name)
		in.Body = i18n.Msg("notice.proxy_dns_expiry.body", name, date)
	}
	if err := s.notices.Set(context.WithoutCancel(ctx), active, in); err != nil {
		slog.Warn("proxy: DNS token expiry notice", "provider", name, "err", err)
	}
}

// StartExpiryChecks checks the expiry dates of DNS tokens and uploaded
// certificates once a day.
func (s *Service) StartExpiryChecks(ctx context.Context) {
	go func() {
		t := time.NewTicker(24 * time.Hour)
		defer t.Stop()
		s.checkDNSExpiry(ctx)
		s.checkCertExpiry(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.checkDNSExpiry(ctx)
				s.checkCertExpiry(ctx)
			}
		}
	}()
}
