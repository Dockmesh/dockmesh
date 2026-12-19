// Package proxyimage keeps the managed Caddy image up to date by following
// the signed channel manifest published by Dockmesh/caddy: it fetches the
// manifest, verifies its Sigstore bundle offline, refuses replays and
// expired manifests, and switches the proxy to the digest of its track
// once the staged rollout reaches this install.
package proxyimage

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// SchemaVersion is the only manifest schema this release understands.
const SchemaVersion = 1

// maxValidity bounds expires_at - issued_at. The pipeline signs for 7
// days; a longer window would let a captured manifest freeze an install
// for longer than the documented limit.
const maxValidity = 8 * 24 * time.Hour

// Image keys in Manifest.Images.
const (
	ImageOfficial = "official"
	ImageDockmesh = "dockmesh"
)

// Channels of a track.
const (
	ChannelStable = "stable"
	ChannelCanary = "canary"
)

type Manifest struct {
	SchemaVersion int              `json:"schema_version"`
	Serial        int64            `json:"serial"`
	IssuedAt      time.Time        `json:"issued_at"`
	ExpiresAt     time.Time        `json:"expires_at"`
	Images        map[string]Image `json:"images"`
}

type Image struct {
	Repository string           `json:"repository"`
	Tracks     map[string]Track `json:"tracks"`
}

type Track struct {
	Canary    *Release    `json:"canary,omitempty"`
	Stable    *Release    `json:"stable,omitempty"`
	Withdrawn []Withdrawn `json:"withdrawn,omitempty"`
}

type Release struct {
	Version  string    `json:"version"`
	Digest   string    `json:"digest"`
	Previous *Ref      `json:"previous,omitempty"`
	Security bool      `json:"security"`
	Since    time.Time `json:"since"`
	Rollout  Rollout   `json:"rollout"`
}

type Ref struct {
	Version string `json:"version"`
	Digest  string `json:"digest"`
}

type Rollout struct {
	Percent int       `json:"percent"`
	Started time.Time `json:"started"`
	Halted  bool      `json:"halted,omitempty"`
}

type Withdrawn struct {
	Version string    `json:"version"`
	Digest  string    `json:"digest"`
	At      time.Time `json:"at"`
	Reason  string    `json:"reason"`
}

var (
	digestRe  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	versionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	// repoRe is a registry/path reference without tag or digest.
	repoRe = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+$`)
)

// ValidDigest reports whether d is sha256:<64 hex>.
func ValidDigest(d string) bool { return digestRe.MatchString(d) }

var ErrInvalidManifest = errors.New("invalid channel manifest")

// ParseManifest decodes and checks a manifest. It does not check the
// signature, the serial against earlier ones or the expiry.
func ParseManifest(b []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
	}
	if err := m.validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
	}
	return &m, nil
}

func (m *Manifest) validate() error {
	if m.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schema_version %d, want %d", m.SchemaVersion, SchemaVersion)
	}
	if m.Serial <= 0 {
		return errors.New("serial missing")
	}
	if m.IssuedAt.IsZero() || !m.ExpiresAt.After(m.IssuedAt) {
		return errors.New("issued_at and expires_at missing or out of order")
	}
	if m.ExpiresAt.Sub(m.IssuedAt) > maxValidity {
		return errors.New("validity longer than 8 days")
	}
	for key, img := range m.Images {
		if !repoRe.MatchString(img.Repository) {
			return fmt.Errorf("image %s: repository %q", key, img.Repository)
		}
		for name, tr := range img.Tracks {
			for _, r := range []*Release{tr.Canary, tr.Stable} {
				if r == nil {
					continue
				}
				if err := r.validate(); err != nil {
					return fmt.Errorf("image %s track %s: %w", key, name, err)
				}
			}
			for _, w := range tr.Withdrawn {
				if !digestRe.MatchString(w.Digest) {
					return fmt.Errorf("image %s track %s: withdrawn digest %q", key, name, w.Digest)
				}
			}
		}
	}
	return nil
}

func (r *Release) validate() error {
	if !versionRe.MatchString(r.Version) || !digestRe.MatchString(r.Digest) {
		return fmt.Errorf("release %q %q", r.Version, r.Digest)
	}
	if r.Previous != nil && !digestRe.MatchString(r.Previous.Digest) {
		return fmt.Errorf("previous digest %q", r.Previous.Digest)
	}
	if r.Rollout.Percent < 0 || r.Rollout.Percent > 100 {
		return fmt.Errorf("rollout percent %d", r.Rollout.Percent)
	}
	return nil
}

// withdrawn reports whether digest is listed as withdrawn in the track.
func (t Track) withdrawn(digest string) bool {
	for _, w := range t.Withdrawn {
		if w.Digest == digest {
			return true
		}
	}
	return false
}

// release returns the release of channel, nil when there is none.
func (t Track) release(channel string) *Release {
	if channel == ChannelCanary {
		return t.Canary
	}
	return t.Stable
}
