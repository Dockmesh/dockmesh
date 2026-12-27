package proxyimage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
)

type memSettings map[string]string

func (m memSettings) Get(k, def string) string {
	if v, ok := m[k]; ok && v != "" {
		return v
	}
	return def
}

func (m memSettings) Set(_ context.Context, k, v string) error { m[k] = v; return nil }

func (m memSettings) SetAll(_ context.Context, values map[string]string) error {
	maps.Copy(m, values)
	return nil
}

type fakeProxy struct {
	image     string
	custom    bool
	switched  []string
	fail      map[string]bool
	pullFails bool
}

func (p *fakeProxy) CurrentImage() (string, bool) { return p.image, p.custom }

func (p *fakeProxy) SwitchChannelImage(_ context.Context, planned, img string) (proxy.VersionChange, error) {
	if planned != p.image {
		return proxy.VersionChange{}, proxy.ErrImageMoved
	}
	if p.pullFails {
		return proxy.VersionChange{}, proxy.ErrImagePull
	}
	_, from := splitImage(p.image)
	_, to := splitImage(img)
	ch := proxy.VersionChange{From: from, To: to}
	p.switched = append(p.switched, img)
	if p.fail[img] {
		return ch, fmt.Errorf("%w: %w; rolled back", proxy.ErrVersionSwitchFailed, proxy.ErrRoutesUnhealthy)
	}
	p.image = img
	return ch, nil
}

type fakeNotices map[string]notices.RaiseInput

func (n fakeNotices) Set(_ context.Context, active bool, in notices.RaiseInput) error {
	if active {
		n[in.Key] = in
	} else {
		delete(n, in.Key)
	}
	return nil
}

func (n fakeNotices) ResolveOlderThan(context.Context, string, time.Duration) error { return nil }

type auditEntry struct{ actor, action, target string }

type fakeAudit []auditEntry

func (a *fakeAudit) Write(_ context.Context, actor, action, target string, _ any) {
	*a = append(*a, auditEntry{actor, action, target})
}

const official = "docker.io/library/caddy"

var t0 = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

// manifestSpec builds the official stable release of the track.
type manifestSpec struct {
	serial    int64
	issued    time.Time
	version   string
	digest    string
	percent   int
	repo      string
	withdrawn []string
}

func (s manifestSpec) json(t *testing.T) []byte {
	t.Helper()
	if s.repo == "" {
		s.repo = official
	}
	var wd []Withdrawn
	for _, d := range s.withdrawn {
		wd = append(wd, Withdrawn{Version: "2.11.9", Digest: d, At: s.issued, Reason: "kill"})
	}
	m := Manifest{
		SchemaVersion: 1, Serial: s.serial, IssuedAt: s.issued, ExpiresAt: s.issued.Add(7 * 24 * time.Hour),
		Images: map[string]Image{ImageOfficial: {Repository: s.repo, Tracks: map[string]Track{CaddyTrack: {
			Stable:    &Release{Version: s.version, Digest: s.digest, Since: s.issued, Rollout: Rollout{Percent: s.percent, Started: s.issued}},
			Withdrawn: wd,
		}}}},
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type env struct {
	u       *Updater
	vs      *ca.VirtualSigstore
	st      memSettings
	px      *fakeProxy
	notices fakeNotices
	audit   *fakeAudit
	files   map[string][]byte
	fetches int
	now     time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	vs := newVirtualSigstore(t)
	v, err := NewVerifier(vs, false)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{vs: vs, st: memSettings{}, px: &fakeProxy{image: proxy.DefaultProxyImage, fail: map[string]bool{}},
		notices: fakeNotices{}, audit: &fakeAudit{}, files: map[string][]byte{}, now: t0}
	e.u = New(e.px, e.st, v)
	e.u.SetNotices(e.notices)
	e.u.SetAudit(e.audit)
	e.u.retryWait = time.Millisecond
	e.u.now = func() time.Time { return e.now }
	e.u.fetch = func(_ context.Context, url string) ([]byte, error) {
		e.fetches++
		b, ok := e.files[url]
		if !ok {
			return nil, errors.New("404")
		}
		return b, nil
	}
	return e
}

// publish puts a manifest signed by identity at the manifest URL.
func (e *env) publish(t *testing.T, m []byte, identity string) {
	t.Helper()
	e.files[ManifestURL] = m
	e.files[ManifestURL+bundleSuffix] = sign(t, e.vs, identity, SignerIssuer, m)
}

func (e *env) state(t *testing.T) *state {
	t.Helper()
	return e.u.loadState()
}

var (
	d119 = digest("9")
	d118 = digest("8")
)

func ref(version, d string) string { return official + ":" + version + "@" + d }

func TestCheckUpdatesWhenRolloutReached(t *testing.T) {
	e := newEnv(t)
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t), SignerIdentity)
	st, err := e.u.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(e.px.switched) != 1 || e.px.switched[0] != ref("2.11.9", d119) {
		t.Fatalf("switched = %v", e.px.switched)
	}
	if len(*e.audit) != 1 || (*e.audit)[0] != (auditEntry{"", audit.ActionProxyImageUpdate, "2.11.9"}) {
		t.Fatalf("audit = %v", *e.audit)
	}
	if _, ok := e.notices[NoticeUpdated]; !ok {
		t.Fatalf("notices = %v", e.notices)
	}
	if st.Current.Version != "2.11.9" || st.Available != nil || st.Manifest == nil || st.Manifest.Serial != MinSerial+10 {
		t.Fatalf("status = %+v", st)
	}

	// A second check with the same manifest changes nothing, and neither
	// does a restart that reads the stored state.
	if _, err := e.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	restarted := New(e.px, e.st, e.u.verifier)
	restarted.fetch, restarted.now, restarted.retryWait = e.u.fetch, e.u.now, 0
	if _, err := restarted.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.px.switched) != 1 || len(*e.audit) != 1 {
		t.Fatalf("repeated checks switched again: %v, audit %v", e.px.switched, *e.audit)
	}
}

func TestCheckWaitsForRollout(t *testing.T) {
	e := newEnv(t)
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 0}.json(t), SignerIdentity)
	st, err := e.u.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(e.px.switched) != 0 || st.Available == nil || st.Available.RolloutReached {
		t.Fatalf("switched %v, status %+v", e.px.switched, st.Available)
	}
	bucket := Bucket(e.state(t).RolloutID, d119)
	e.publish(t, manifestSpec{serial: MinSerial + 11, issued: t0, version: "2.11.9", digest: d119, percent: bucket + 1}.json(t), SignerIdentity)
	if _, err := e.u.Check(context.Background()); err != nil || len(e.px.switched) != 1 {
		t.Fatalf("err %v, switched %v", err, e.px.switched)
	}
}

func TestCheckRefusesOtherIdentity(t *testing.T) {
	e := newEnv(t)
	m := manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t)
	e.publish(t, m, "https://github.com/Dockmesh/caddy/.github/workflows/ci.yml@refs/heads/main")
	_, err := e.u.Check(context.Background())
	if !errors.Is(err, ErrSignature) {
		t.Fatalf("err = %v", err)
	}
	if len(e.px.switched) != 0 || e.state(t).Serial != 0 {
		t.Fatalf("acted on an unverified manifest: %v", e.px.switched)
	}
	if _, ok := e.notices[NoticeUnverified]; !ok {
		t.Fatalf("no unverified notice: %v", e.notices)
	}
	if e.fetches != 4 {
		t.Fatalf("fetches = %d, want a retry of both files", e.fetches)
	}
	// A good manifest later resolves the notice.
	e.publish(t, m, SignerIdentity)
	if _, err := e.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.notices[NoticeUnverified]; ok || len(e.px.switched) != 1 {
		t.Fatalf("notices %v, switched %v", e.notices, e.px.switched)
	}
}

func TestCheckRefusesReplayedManifest(t *testing.T) {
	e := newEnv(t)
	newer := manifestSpec{serial: MinSerial + 20, issued: t0, version: "2.11.8", digest: d118, percent: 0}.json(t)
	e.publish(t, newer, SignerIdentity)
	if _, err := e.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	// An older genuine manifest that still offers an image at 100 %.
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t), SignerIdentity)
	if _, err := e.u.Check(context.Background()); !errors.Is(err, ErrOlderManifest) {
		t.Fatalf("err = %v", err)
	}
	if len(e.px.switched) != 0 || e.state(t).Serial != MinSerial+20 {
		t.Fatalf("switched %v, serial %d", e.px.switched, e.state(t).Serial)
	}
}

func TestCheckRefusesSerialBelowReleaseMinimum(t *testing.T) {
	e := newEnv(t)
	e.publish(t, manifestSpec{serial: MinSerial - 1, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t), SignerIdentity)
	if _, err := e.u.Check(context.Background()); !errors.Is(err, ErrOlderManifest) || len(e.px.switched) != 0 {
		t.Fatalf("err %v, switched %v", err, e.px.switched)
	}
}

func TestCheckExpiry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after time.Duration
		acts  bool
	}{
		{"valid", 6 * 24 * time.Hour, true},
		{"expired within the clock skew", 7*24*time.Hour + 23*time.Hour, true},
		{"expired", 8*24*time.Hour + time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t), SignerIdentity)
			e.now = t0.Add(tc.after)
			_, err := e.u.Check(context.Background())
			if acted := len(e.px.switched) == 1; acted != tc.acts {
				t.Fatalf("acted = %v, err %v", acted, err)
			}
			if _, stale := e.notices[NoticeStale]; stale == tc.acts {
				t.Fatalf("stale notice = %v", stale)
			}
		})
	}
}

// A stored manifest that expires while the pipeline is down stops updates
// and raises the notice.
func TestStoredManifestExpires(t *testing.T) {
	e := newEnv(t)
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.8", digest: d118, percent: 0}.json(t), SignerIdentity)
	if _, err := e.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	delete(e.files, ManifestURL)
	e.now = t0.Add(9 * 24 * time.Hour)
	if _, err := e.u.Check(context.Background()); !errors.Is(err, ErrNoManifest) {
		t.Fatalf("err = %v", err)
	}
	if _, ok := e.notices[NoticeStale]; !ok {
		t.Fatalf("no stale notice: %v", e.notices)
	}
}

func TestNoManifestForSevenDaysRaisesNotice(t *testing.T) {
	e := newEnv(t)
	if _, err := e.u.Check(context.Background()); err == nil {
		t.Fatal("no error without a manifest")
	}
	if _, ok := e.notices[NoticeStale]; ok {
		t.Fatal("stale notice on the first failed check")
	}
	e.now = t0.Add(7 * 24 * time.Hour)
	_, _ = e.u.Check(context.Background())
	if _, ok := e.notices[NoticeStale]; !ok {
		t.Fatal("no stale notice after 7 days")
	}
}

func TestCheckRefusesFutureManifest(t *testing.T) {
	e := newEnv(t)
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0.Add(25 * time.Hour), version: "2.11.9", digest: d119, percent: 100}.json(t), SignerIdentity)
	if _, err := e.u.Check(context.Background()); !errors.Is(err, ErrFutureManifest) || len(e.px.switched) != 0 {
		t.Fatalf("err %v, switched %v", err, e.px.switched)
	}
}

func TestFailedSwitchSkipsDigest(t *testing.T) {
	e := newEnv(t)
	e.px.fail[ref("2.11.9", d119)] = true
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t), SignerIdentity)
	st, err := e.u.Check(context.Background())
	if !errors.Is(err, proxy.ErrVersionSwitchFailed) {
		t.Fatalf("err = %v", err)
	}
	if len(st.Skipped) != 1 || st.Skipped[0].Digest != d119 || st.Available != nil {
		t.Fatalf("status = %+v", st)
	}
	if len(*e.audit) != 1 || (*e.audit)[0].action != audit.ActionProxyImageRollback {
		t.Fatalf("audit = %v", *e.audit)
	}
	if _, ok := e.notices[NoticeRolledBack]; !ok {
		t.Fatalf("notices = %v", e.notices)
	}
	if _, err := e.u.Check(context.Background()); err != nil || len(e.px.switched) != 1 {
		t.Fatalf("skipped digest tried again: err %v, switched %v", err, e.px.switched)
	}
	// Update now installs it anyway and takes it off the list.
	e.px.fail = map[string]bool{}
	st, err = e.u.Apply(context.Background(), d119, "admin-1")
	if err != nil || len(st.Skipped) != 0 || e.px.image != ref("2.11.9", d119) {
		t.Fatalf("apply: err %v, status %+v", err, st)
	}
	if last := (*e.audit)[len(*e.audit)-1]; last != (auditEntry{"admin-1", audit.ActionProxyImageUpdate, "2.11.9"}) {
		t.Fatalf("audit = %v", *e.audit)
	}
}

func TestKillSwitchMovesOffWithdrawnDigest(t *testing.T) {
	e := newEnv(t)
	e.px.image = ref("2.11.9", d119)
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.8", digest: d118, percent: 0, withdrawn: []string{d119}}.json(t), SignerIdentity)
	if _, err := e.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.px.switched) != 1 || e.px.image != ref("2.11.8", d118) {
		t.Fatalf("switched = %v", e.px.switched)
	}
}

// The kill switch reaches an install that skipped the release it goes
// back to, and every mode hears about a withdrawn digest.
func TestWithdrawnDigestBeatsSkipAndWarns(t *testing.T) {
	e := newEnv(t)
	e.px.image = ref("2.11.9", d119)
	st := e.state(t)
	skip(st, Skipped{Version: "2.11.8", Digest: d118, Reason: "failed earlier"})
	if err := e.u.saveState(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.8", digest: d118, percent: 0, withdrawn: []string{d119}}.json(t), SignerIdentity)
	if err := e.u.SetMode(context.Background(), ModePinned); err != nil {
		t.Fatal(err)
	}
	if _, err := e.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.px.switched) != 0 {
		t.Fatalf("pinned switched: %v", e.px.switched)
	}
	if n, ok := e.notices[NoticeWithdrawn]; !ok || n.Severity != notices.SevWarning || !strings.Contains(fmt.Sprint(n.Body.Args), "kill") {
		t.Fatalf("withdrawn notice = %+v", n)
	}
	if err := e.u.SetMode(context.Background(), ModeAutomatic); err != nil {
		t.Fatal(err)
	}
	if _, err := e.u.Check(context.Background()); err != nil || e.px.image != ref("2.11.8", d118) {
		t.Fatalf("err %v, image %s", err, e.px.image)
	}
	if _, ok := e.notices[NoticeWithdrawn]; ok {
		t.Fatal("withdrawn notice stays after moving off")
	}
}

// A pull that fails, or a manual switch in between, is no reason to skip
// the release.
func TestTransientSwitchErrorsDontSkip(t *testing.T) {
	e := newEnv(t)
	e.px.pullFails = true
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t), SignerIdentity)
	st, err := e.u.Check(context.Background())
	if !errors.Is(err, proxy.ErrImagePull) || len(st.Skipped) != 0 || len(*e.audit) != 0 {
		t.Fatalf("err %v, skipped %v, audit %v", err, st.Skipped, *e.audit)
	}
	if _, ok := e.notices[NoticeRolledBack]; ok {
		t.Fatal("rollback notice for a failed pull")
	}
	e.px.pullFails = false
	if _, err := e.u.Check(context.Background()); err != nil || e.px.image != ref("2.11.9", d119) {
		t.Fatalf("retry: err %v, image %s", err, e.px.image)
	}
}

type failingSettings struct{ memSettings }

func (failingSettings) Set(context.Context, string, string) error { return errors.New("disk full") }

// Without the serial on disk nothing acts on the manifest.
func TestNoSwitchWhenStateCantBeSaved(t *testing.T) {
	e := newEnv(t)
	e.u.settings = failingSettings{e.st}
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t), SignerIdentity)
	if _, err := e.u.Check(context.Background()); err == nil || len(e.px.switched) != 0 {
		t.Fatalf("err %v, switched %v", err, e.px.switched)
	}
}

func TestNotifyAndPinnedModes(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t), SignerIdentity)
	if err := e.u.SetMode(ctx, ModeNotify); err != nil {
		t.Fatal(err)
	}
	if _, err := e.u.Check(ctx); err != nil || len(e.px.switched) != 0 {
		t.Fatalf("notify switched: err %v, %v", err, e.px.switched)
	}
	n, ok := e.notices[NoticeAvailable]
	if !ok || n.Severity != notices.SevInfo || !strings.Contains(fmt.Sprint(n.Title.Args), "2.11.9") {
		t.Fatalf("notice = %+v", n)
	}
	if _, err := e.u.Apply(ctx, d118, "admin-1"); !errors.Is(err, ErrNotOffered) {
		t.Fatalf("wrong digest: err = %v", err)
	}
	if err := e.u.SetMode(ctx, ModePinned); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.notices[NoticeAvailable]; ok {
		t.Fatal("available notice stays in pinned mode")
	}
	if _, err := e.u.Check(ctx); err != nil || len(e.px.switched) != 0 {
		t.Fatalf("pinned switched: err %v, %v", err, e.px.switched)
	}
	if _, err := e.u.Apply(ctx, d119, "admin-1"); !errors.Is(err, ErrPinned) {
		t.Fatalf("pinned apply: err = %v", err)
	}
	if err := e.u.SetMode(ctx, "sometimes"); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

// The signature covers the manifest's exact bytes, so a manifest that isn't
// compact JSON must still verify after the state is stored and read back.
func TestApplyAfterRestartVerifiesStoredManifest(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t), "", "  "); err != nil {
		t.Fatal(err)
	}
	e.publish(t, pretty.Bytes(), SignerIdentity)
	if err := e.u.SetMode(ctx, ModeNotify); err != nil {
		t.Fatal(err)
	}
	if _, err := e.u.Check(ctx); err != nil {
		t.Fatal(err)
	}
	restarted := New(e.px, e.st, e.u.verifier)
	restarted.now = e.u.now
	if _, err := restarted.Apply(ctx, d119, "admin-1"); err != nil {
		t.Fatalf("apply after restart: %v", err)
	}
	if len(e.px.switched) != 1 || e.px.switched[0] != ref("2.11.9", d119) {
		t.Fatalf("switched = %v", e.px.switched)
	}
}

func TestCustomImageIsNeverUpdated(t *testing.T) {
	e := newEnv(t)
	e.px.custom = true
	e.px.image = "registry.example/caddy-dns:1"
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t), SignerIdentity)
	st, err := e.u.Check(context.Background())
	if err != nil || e.fetches != 0 || len(e.px.switched) != 0 || st.Managed {
		t.Fatalf("err %v, fetches %d, switched %v, status %+v", err, e.fetches, e.px.switched, st)
	}
	if _, err := e.u.Apply(context.Background(), d119, "admin-1"); !errors.Is(err, ErrCustomImage) {
		t.Fatalf("apply: err = %v", err)
	}
}

func TestReleaseBuildPullsOnlyFromKnownRepository(t *testing.T) {
	if labAnyRepo {
		t.Skip("lab builds accept any repository")
	}
	e := newEnv(t)
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100, repo: "evil.example/caddy"}.json(t), SignerIdentity)
	if _, err := e.u.Check(context.Background()); err != nil || len(e.px.switched) != 0 {
		t.Fatalf("err %v, switched %v", err, e.px.switched)
	}
}

// The stored manifest is verified again before it is used, so an edited
// settings row can't offer another digest.
func TestEditedStoredManifestIsIgnored(t *testing.T) {
	e := newEnv(t)
	e.publish(t, manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.8", digest: d118, percent: 0}.json(t), SignerIdentity)
	if _, err := e.u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := e.state(t)
	st.Manifest = manifestSpec{serial: MinSerial + 10, issued: t0, version: "2.11.9", digest: d119, percent: 100}.json(t)
	if err := e.u.saveState(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	delete(e.files, ManifestURL)
	if _, err := e.u.Check(context.Background()); !errors.Is(err, ErrSignature) || len(e.px.switched) != 0 {
		t.Fatalf("err %v, switched %v", err, e.px.switched)
	}
}

func TestParseManifestRefusesInvalid(t *testing.T) {
	good := manifestSpec{serial: MinSerial, issued: t0, version: "2.11.9", digest: d119, percent: 100}
	if _, err := ParseManifest(good.json(t)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(m map[string]any)
	}{
		{"schema 2", func(m map[string]any) { m["schema_version"] = 2 }},
		{"no serial", func(m map[string]any) { delete(m, "serial") }},
		{"valid for a year", func(m map[string]any) { m["expires_at"] = t0.Add(365 * 24 * time.Hour) }},
		{"expires before issue", func(m map[string]any) { m["expires_at"] = t0.Add(-time.Hour) }},
		{"bad digest", func(m map[string]any) { stable(m)["digest"] = "sha256:abc" }},
		{"bad version", func(m map[string]any) { stable(m)["version"] = "latest" }},
		{"percent over 100", func(m map[string]any) { stable(m)["rollout"] = map[string]any{"percent": 101} }},
		{"repository with tag", func(m map[string]any) {
			m["images"].(map[string]any)[ImageOfficial].(map[string]any)["repository"] = "caddy:latest"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m map[string]any
			if err := json.Unmarshal(good.json(t), &m); err != nil {
				t.Fatal(err)
			}
			tc.edit(m)
			b, _ := json.Marshal(m)
			if _, err := ParseManifest(b); !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func stable(m map[string]any) map[string]any {
	img := m["images"].(map[string]any)[ImageOfficial].(map[string]any)
	return img["tracks"].(map[string]any)[CaddyTrack].(map[string]any)["stable"].(map[string]any)
}
