package proxyimage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/proxy"
)

// CaddyTrack is the Caddy minor version this release follows; moving to the
// next one takes a Dockmesh release.
const CaddyTrack = "2.11.x"

// MinSerial is the serial of the newest manifest known when this release
// was built. A fresh install refuses anything older, so an old genuine
// manifest can't be replayed to it.
const MinSerial int64 = 1797638400

// ManifestURL is where the release workflow of Dockmesh/caddy publishes
// the manifest; the bundle sits next to it. The location is not trusted,
// only the signature.
const ManifestURL = "https://github.com/Dockmesh/caddy/releases/download/channel/channel.json"

const bundleSuffix = ".sigstore.json"

const (
	// clockSkew is tolerated between this server and the signer.
	clockSkew = 24 * time.Hour
	// staleAfter without a usable manifest raises a notice.
	staleAfter = 7 * 24 * time.Hour
	// CheckEvery is how often the manifest is fetched.
	CheckEvery = 6 * time.Hour
	// firstCheck delays the first check after a start, so the upgrade
	// that brings this release doesn't also switch the proxy right away.
	firstCheck = 10 * time.Minute
	maxBody    = 1 << 20
	maxSkipped = 50
)

// repositories are the only places a release build pulls from, by image.
var repositories = map[string]string{
	ImageOfficial: "docker.io/library/caddy",
	ImageDockmesh: "ghcr.io/dockmesh/caddy",
}

type Mode string

const (
	ModeAutomatic Mode = "automatic"
	ModeNotify    Mode = "notify"
	ModePinned    Mode = "pinned"
)

func ParseMode(s string) (Mode, bool) {
	switch m := Mode(s); m {
	case ModeAutomatic, ModeNotify, ModePinned:
		return m, true
	}
	return "", false
}

// Audit actions of switches made by the updater.
const (
	ActionUpdate   = "proxy.image_update"
	ActionRollback = "proxy.image_rollback"
)

// Notice keys.
const (
	NoticeUnverified = "proxy.image-unverified"
	NoticeStale      = "proxy.image-stale"
	NoticeAvailable  = "proxy.image-available"
	NoticeUpdated    = "proxy.image-updated"
	NoticeRolledBack = "proxy.image-rolled-back"
)

var (
	ErrCustomImage   = errors.New("the proxy runs a custom image (DOCKMESH_PROXY_IMAGE), which is never updated")
	ErrPinned        = errors.New("image updates are pinned")
	ErrNoManifest    = errors.New("no verified, unexpired channel manifest")
	ErrNotOffered    = errors.New("that digest is not the update offered for this proxy")
	ErrOlderManifest = errors.New("channel manifest is older than one already seen")
	ErrFutureSerial  = errors.New("channel manifest was issued in the future")
)

type Proxy interface {
	CurrentImage() (img string, custom bool)
	SwitchChannelImage(ctx context.Context, img string) (proxy.VersionChange, error)
}

type Notices interface {
	Set(ctx context.Context, active bool, in notices.RaiseInput) error
	ResolveOlderThan(ctx context.Context, key string, age time.Duration) error
}

type Auditor interface {
	Write(ctx context.Context, userID, action, target string, details any)
}

// state is what the updater keeps between checks, in KeyImageState.
type state struct {
	// Serial is the highest serial verified so far.
	Serial     int64           `json:"serial"`
	Manifest   json.RawMessage `json:"manifest,omitempty"`
	Bundle     json.RawMessage `json:"bundle,omitempty"`
	VerifiedAt time.Time       `json:"verified_at"`
	FirstCheck time.Time       `json:"first_check"`
	LastCheck  time.Time       `json:"last_check"`
	LastError  string          `json:"last_error,omitempty"`
	RolloutID  string          `json:"rollout_id"`
	Skipped    []Skipped       `json:"skipped,omitempty"`
}

type Skipped struct {
	Version string    `json:"version"`
	Digest  string    `json:"digest"`
	Reason  string    `json:"reason"`
	At      time.Time `json:"at"`
}

type Updater struct {
	// mu serialises checks, mode changes and manual updates.
	mu       sync.Mutex
	proxy    Proxy
	settings proxy.SettingsStore
	verifier *Verifier
	notices  Notices
	audit    Auditor
	image    string
	url      string
	channel  string
	now      func() time.Time
	fetch    func(ctx context.Context, url string) ([]byte, error)
	// retryWait is the pause before fetching again when a manifest and
	// its bundle didn't match, which happens while both are replaced.
	retryWait time.Duration
}

func New(p Proxy, st proxy.SettingsStore, v *Verifier) *Updater {
	u := &Updater{
		proxy: p, settings: st, verifier: v,
		image: ImageOfficial, url: ManifestURL, channel: ChannelStable,
		now: time.Now, fetch: fetchURL, retryWait: 2 * time.Minute,
	}
	if labChannelURL != nil {
		if s := labChannelURL(); s != "" {
			u.url = s
		}
	}
	if labChannel != nil && labChannel() == ChannelCanary {
		u.channel = ChannelCanary
	}
	return u
}

func (u *Updater) SetNotices(n Notices) { u.notices = n }
func (u *Updater) SetAudit(a Auditor)   { u.audit = a }

// Run checks once after firstCheck and then every CheckEvery.
func (u *Updater) Run(ctx context.Context) {
	t := time.NewTimer(firstCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := u.Check(ctx); err != nil {
			slog.Info("proxy image check", "err", err)
		}
		t.Reset(CheckEvery)
	}
}

func (u *Updater) Mode() Mode {
	if m, ok := ParseMode(u.settings.Get(proxy.KeyImageUpdates, "")); ok {
		return m
	}
	return ModeAutomatic
}

// SetMode stores the mode; the next check acts on it.
func (u *Updater) SetMode(ctx context.Context, m Mode) error {
	if _, ok := ParseMode(string(m)); !ok {
		return fmt.Errorf("unknown image update mode %q", m)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.settings.Set(ctx, proxy.KeyImageUpdates, string(m)); err != nil {
		return err
	}
	if m != ModeNotify {
		u.setNotice(ctx, false, NoticeAvailable, notices.SevInfo, i18n.Text{}, i18n.Text{})
	}
	return nil
}

// Check fetches and verifies the manifest and, in automatic mode, moves
// the proxy to its release once the rollout reaches this install. The
// error is the reason the check could not complete; the status is
// returned either way.
func (u *Updater) Check(ctx context.Context) (*Status, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	st := u.loadState()
	now := u.now()
	st.LastCheck = now
	if st.FirstCheck.IsZero() {
		st.FirstCheck = now
	}
	err := u.check(ctx, st, now)
	st.LastError = ""
	if err != nil {
		st.LastError = err.Error()
	}
	u.saveState(ctx, st)
	return u.status(st), err
}

func (u *Updater) check(ctx context.Context, st *state, now time.Time) error {
	if _, custom := u.proxy.CurrentImage(); custom {
		return nil
	}
	fetchErr := u.refresh(ctx, st, now)
	m, err := u.usable(st, now)
	if err != nil {
		stale := now.Sub(st.FirstCheck) >= staleAfter || !st.VerifiedAt.IsZero()
		u.setNotice(ctx, stale, NoticeStale, notices.SevWarning,
			i18n.Msg("notice.proxy_image_stale.title"), i18n.Msg("notice.proxy_image_stale.body"))
		return errors.Join(fetchErr, err)
	}
	u.setNotice(ctx, false, NoticeStale, notices.SevWarning, i18n.Text{}, i18n.Text{})
	if u.notices != nil {
		if err := u.notices.ResolveOlderThan(ctx, NoticeUpdated, staleAfter); err != nil {
			slog.Warn("proxy image: resolving the update notice failed", "err", err)
		}
	}
	p, rel := u.plan(m, st)
	mode := u.Mode()
	u.setNotice(ctx, mode == ModeNotify && p.offered != nil, NoticeAvailable, notices.SevInfo,
		i18n.Msg("notice.proxy_image_available.title", versionOf(p.offered)), i18n.Msg("notice.proxy_image_available.body", versionOf(p.offered)))
	if mode != ModeAutomatic || p.offered == nil || !p.reached {
		return fetchErr
	}
	reason := "rollout"
	if p.withdrawn {
		reason = "withdrawn"
	}
	return errors.Join(fetchErr, u.switchTo(ctx, st, rel, p.offered, reason, ""))
}

// refresh fetches the manifest and keeps it when it verifies and is not
// older than what was seen. A pair that doesn't verify is fetched once
// more after retryWait.
func (u *Updater) refresh(ctx context.Context, st *state, now time.Time) error {
	err := u.fetchVerified(ctx, st, now)
	if errors.Is(err, ErrSignature) && u.retryWait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(u.retryWait):
		}
		err = u.fetchVerified(ctx, st, now)
	}
	u.setNotice(ctx, errors.Is(err, ErrSignature) || errors.Is(err, ErrInvalidManifest), NoticeUnverified, notices.SevWarning,
		i18n.Msg("notice.proxy_image_unverified.title"), i18n.Msg("notice.proxy_image_unverified.body"))
	return err
}

func (u *Updater) fetchVerified(ctx context.Context, st *state, now time.Time) error {
	raw, err := u.fetch(ctx, u.url)
	if err != nil {
		return err
	}
	bundle, err := u.fetch(ctx, u.url+bundleSuffix)
	if err != nil {
		return err
	}
	if err := u.verifier.Verify(raw, bundle); err != nil {
		return err
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return err
	}
	if m.Serial < max(st.Serial, MinSerial) {
		return fmt.Errorf("%w: serial %d, seen %d", ErrOlderManifest, m.Serial, max(st.Serial, MinSerial))
	}
	if m.IssuedAt.After(now.Add(clockSkew)) {
		return fmt.Errorf("%w: issued %s", ErrFutureSerial, m.IssuedAt.Format(time.RFC3339))
	}
	st.Serial, st.Manifest, st.Bundle, st.VerifiedAt = m.Serial, raw, bundle, now
	return nil
}

// usable returns the stored manifest if it still verifies and hasn't
// expired. It is verified again because the settings table is outside
// the signature.
func (u *Updater) usable(st *state, now time.Time) (*Manifest, error) {
	if len(st.Manifest) == 0 {
		return nil, ErrNoManifest
	}
	if err := u.verifier.Verify(st.Manifest, st.Bundle); err != nil {
		return nil, err
	}
	m, err := ParseManifest(st.Manifest)
	if err != nil {
		return nil, err
	}
	if m.Serial != st.Serial || now.After(m.ExpiresAt.Add(clockSkew)) {
		return nil, fmt.Errorf("%w: the last one expired %s", ErrNoManifest, m.ExpiresAt.Format(time.RFC3339))
	}
	return m, nil
}

// plan returns the decision for this install and the repository of its
// image; an image whose repository a release build doesn't pull from is
// treated as having no release.
func (u *Updater) plan(m *Manifest, st *state) (plan, string) {
	img, ok := m.Images[u.image]
	if !ok || (!labAnyRepo && img.Repository != repositories[u.image]) {
		return plan{}, ""
	}
	tr, ok := img.Tracks[CaddyTrack]
	if !ok {
		return plan{}, ""
	}
	cur, _ := u.proxy.CurrentImage()
	curDigest, curVersion := splitImage(cur)
	skipped := map[string]bool{}
	for _, s := range st.Skipped {
		skipped[s.Digest] = true
	}
	id := u.rolloutID(st)
	p := decide(tr, u.channel, curDigest, curVersion, skipped, func(d string) int { return Bucket(id, d) })
	return p, img.Repository
}

func (u *Updater) switchTo(ctx context.Context, st *state, repo string, rel *Release, reason, actor string) error {
	ref := repo + ":" + rel.Version + "@" + rel.Digest
	ch, err := u.proxy.SwitchChannelImage(ctx, ref)
	details := map[string]any{"from": ch.From, "to": rel.Version, "digest": rel.Digest, "reason": reason}
	switch {
	case errors.Is(err, proxy.ErrVersionSwitchFailed):
		skip(st, Skipped{Version: rel.Version, Digest: rel.Digest, Reason: err.Error(), At: u.now()})
		details["error"] = err.Error()
		u.write(ctx, actor, ActionRollback, rel.Version, details)
		u.setNotice(ctx, false, NoticeRolledBack, notices.SevWarning, i18n.Text{}, i18n.Text{})
		u.setNotice(ctx, true, NoticeRolledBack, notices.SevWarning,
			i18n.Msg("notice.proxy_image_rolled_back.title", rel.Version), i18n.Msg("notice.proxy_image_rolled_back.body", rel.Version, err.Error()))
		return err
	case err != nil:
		return err
	}
	u.write(ctx, actor, ActionUpdate, rel.Version, details)
	u.setNotice(ctx, false, NoticeAvailable, notices.SevInfo, i18n.Text{}, i18n.Text{})
	u.setNotice(ctx, false, NoticeUpdated, notices.SevInfo, i18n.Text{}, i18n.Text{})
	u.setNotice(ctx, true, NoticeUpdated, notices.SevInfo,
		i18n.Msg("notice.proxy_image_updated.title", rel.Version), i18n.Msg("notice.proxy_image_updated.body", ch.From, rel.Version))
	return nil
}

// Apply moves the proxy to digest now, whatever the rollout says, when
// digest is the release the manifest offers this install. A digest the
// install skipped after a failed switch may be applied this way and is
// no longer skipped.
func (u *Updater) Apply(ctx context.Context, digest, actor string) (*Status, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	st := u.loadState()
	if _, custom := u.proxy.CurrentImage(); custom {
		return u.status(st), ErrCustomImage
	}
	if u.Mode() == ModePinned {
		return u.status(st), ErrPinned
	}
	m, err := u.usable(st, u.now())
	if err != nil {
		return u.status(st), err
	}
	unskipped := *st
	unskipped.Skipped = nil
	for _, s := range st.Skipped {
		if s.Digest != digest {
			unskipped.Skipped = append(unskipped.Skipped, s)
		}
	}
	p, repo := u.plan(m, &unskipped)
	if p.offered == nil || p.offered.Digest != digest {
		return u.status(st), ErrNotOffered
	}
	st.Skipped = unskipped.Skipped
	err = u.switchTo(ctx, st, repo, p.offered, "manual", actor)
	u.saveState(ctx, st)
	return u.status(st), err
}

// Skip keeps digest from being installed again, after a manual rollback
// away from it.
func (u *Updater) Skip(ctx context.Context, version, digest, reason string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	st := u.loadState()
	skip(st, Skipped{Version: version, Digest: digest, Reason: reason, At: u.now()})
	u.saveState(ctx, st)
}

func skip(st *state, s Skipped) {
	for _, x := range st.Skipped {
		if x.Digest == s.Digest {
			return
		}
	}
	st.Skipped = append(st.Skipped, s)
	if len(st.Skipped) > maxSkipped {
		st.Skipped = st.Skipped[len(st.Skipped)-maxSkipped:]
	}
}

func (u *Updater) rolloutID(st *state) string {
	if st.RolloutID == "" {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		st.RolloutID = hex.EncodeToString(b)
	}
	return st.RolloutID
}

func (u *Updater) loadState() *state {
	st := &state{}
	if raw := u.settings.Get(proxy.KeyImageState, ""); raw != "" {
		if err := json.Unmarshal([]byte(raw), st); err != nil {
			slog.Warn("proxy image: stored state unreadable, starting over", "err", err)
			st = &state{}
		}
	}
	return st
}

func (u *Updater) saveState(ctx context.Context, st *state) {
	b, err := json.Marshal(st)
	if err == nil {
		err = u.settings.Set(context.WithoutCancel(ctx), proxy.KeyImageState, string(b))
	}
	if err != nil {
		slog.Warn("proxy image: saving state failed", "err", err)
	}
}

func (u *Updater) write(ctx context.Context, actor, action, target string, details any) {
	if u.audit != nil {
		u.audit.Write(context.WithoutCancel(ctx), actor, action, target, details)
	}
}

func (u *Updater) setNotice(ctx context.Context, active bool, key string, sev notices.Severity, title, body i18n.Text) {
	if u.notices == nil {
		return
	}
	in := notices.RaiseInput{Key: key, Audience: notices.Admins(), Severity: sev, Title: title, Body: body, Link: "/proxy?tab=caddy"}
	if err := u.notices.Set(context.WithoutCancel(ctx), active, in); err != nil {
		slog.Warn("proxy image: notice", "key", key, "err", err)
	}
}

func versionOf(r *Release) string {
	if r == nil {
		return ""
	}
	return r.Version
}

// splitImage returns the digest and version tag of a digest reference.
func splitImage(img string) (digest, version string) {
	name, d, ok := strings.Cut(img, "@")
	if !ok {
		return "", ""
	}
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		version = name[i+1:]
	}
	return d, version
}

func fetchURL(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBody {
		return nil, fmt.Errorf("fetch %s: larger than %d bytes", url, maxBody)
	}
	return b, nil
}
