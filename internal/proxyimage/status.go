package proxyimage

import (
	"context"
	"time"
)

// Status is what the proxy page shows about image updates.
type Status struct {
	Mode      Mode          `json:"mode"`
	Managed   bool          `json:"managed"`
	Image     string        `json:"image"`
	Track     string        `json:"track"`
	Channel   string        `json:"channel"`
	Current   ImageRef      `json:"current"`
	Available *Available    `json:"available,omitempty"`
	Manifest  *ManifestInfo `json:"manifest,omitempty"`
	LastCheck *time.Time    `json:"last_check,omitempty"`
	LastError string        `json:"last_error,omitempty"`
	Skipped   []Skipped     `json:"skipped"`
}

type ImageRef struct {
	Version string `json:"version"`
	Digest  string `json:"digest"`
}

type Available struct {
	Version        string `json:"version"`
	Digest         string `json:"digest"`
	Security       bool   `json:"security"`
	RolloutPercent int    `json:"rollout_percent"`
	// RolloutReached means the staged rollout has come to this install.
	RolloutReached bool `json:"rollout_reached"`
}

type ManifestInfo struct {
	Serial     int64     `json:"serial"`
	IssuedAt   time.Time `json:"issued_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	VerifiedAt time.Time `json:"verified_at"`
}

// Status reports the stored state without fetching anything.
func (u *Updater) Status(_ context.Context) *Status {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.status(u.loadState())
}

func (u *Updater) status(st *state) *Status {
	cur, custom := u.proxy.CurrentImage()
	s := &Status{
		Mode: u.Mode(), Managed: !custom, Image: u.image, Track: CaddyTrack, Channel: u.channel,
		LastError: st.LastError, Skipped: st.Skipped,
	}
	if s.Skipped == nil {
		s.Skipped = []Skipped{}
	}
	if !custom {
		s.Current.Digest, s.Current.Version = splitImage(cur)
	}
	if !st.LastCheck.IsZero() {
		t := st.LastCheck
		s.LastCheck = &t
	}
	if custom {
		return s
	}
	m, err := u.usable(st, u.now())
	if err != nil {
		return s
	}
	s.Manifest = &ManifestInfo{Serial: m.Serial, IssuedAt: m.IssuedAt, ExpiresAt: m.ExpiresAt, VerifiedAt: st.VerifiedAt}
	if st.RolloutID == "" {
		return s
	}
	if p, _ := u.plan(m, st); p.offered != nil {
		s.Available = &Available{
			Version: p.offered.Version, Digest: p.offered.Digest, Security: p.offered.Security,
			RolloutPercent: p.offered.Rollout.Percent, RolloutReached: p.reached,
		}
	}
	return s
}
