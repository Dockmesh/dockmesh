package updater

import (
	"context"
	"database/sql"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/imagecheck"
	"github.com/dockmesh/dockmesh/internal/notifications"
)

// Kinds of target an image check runs on.
const (
	KindHost    = "host"
	KindCluster = "cluster"
)

// UpdateInfo is the last check of one image on one host or Swarm
// cluster. It's the value side of the watcher's cache and the wire format
// of GET /api/v1/images/updates and /images/update-checks.
type UpdateInfo struct {
	Kind            string `json:"kind"`
	HostID          string `json:"host_id,omitempty"`
	ClusterID       string `json:"cluster_id,omitempty"`
	Image           string `json:"image"`
	UpdateAvailable bool   `json:"update_available"`
	LocalDigest     string `json:"local_digest,omitempty"`
	RemoteDigest    string `json:"remote_digest,omitempty"`
	// Platform is the host's "os/arch[/variant]"; empty when the digest
	// of the whole image index was compared.
	Platform string `json:"platform,omitempty"`
	// ViaHost is set when the host's own daemon looked the digest up
	// because the server can't reach the registry.
	ViaHost   bool      `json:"via_host,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
	Error     string    `json:"error,omitempty"`
	// Stale: the host or cluster could not be read in the last check;
	// this is the result from before.
	Stale bool `json:"stale,omitempty"`
	// Services are the Swarm services that run the image.
	Services []string `json:"services,omitempty"`
}

// TargetStatus is the outcome of the last check of a host or cluster.
type TargetStatus struct {
	Kind      string    `json:"kind"`
	ID        string    `json:"id"`
	CheckedAt time.Time `json:"checked_at"`
	// Offline: the host's agent was not connected.
	Offline bool   `json:"offline,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (s TargetStatus) stale() bool { return s.Offline || s.Error != "" }

type checkKey struct {
	kind, id, image string
}

func keyOf(info UpdateInfo) checkKey {
	if info.Kind == KindCluster {
		return checkKey{KindCluster, info.ClusterID, info.Image}
	}
	return checkKey{KindHost, info.HostID, info.Image}
}

// checkRetention drops stored results for images no running container
// has used for this long.
const checkRetention = 30 * 24 * time.Hour

// ManualCheckEvery is how often "Check now" may start a check with the
// same rate-limit key.
const ManualCheckEvery = time.Minute

// HostSource is how the watcher reads hosts; *host.Registry implements it.
type HostSource interface {
	List(ctx context.Context) ([]host.Info, error)
	Pick(id string) (host.Host, error)
	DaemonInfo(ctx context.Context, id string) (*agents.DaemonInfo, error)
	ImageDigests(ctx context.Context, id string, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error)
	SwarmServices(ctx context.Context, id string) (agents.SwarmServicesResp, error)
}

// ClusterSource lists the Swarm clusters and the host each is read
// through.
type ClusterSource interface {
	ClusterIDs(ctx context.Context) ([]string, error)
	ReadHost(ctx context.Context, id string) (string, error)
}

// AuthSource maps images to the registry credentials of a host.
type AuthSource interface {
	AuthForImages(ctx context.Context, hostID string, images []string) (map[string]string, error)
}

// RegistryLookup reads what a registry publishes for an image tag.
type RegistryLookup interface {
	Head(ctx context.Context, ref, auth string) (imagecheck.Manifest, error)
	Platforms(ctx context.Context, ref, digest, auth string) (map[string]string, error)
}

// Watcher periodically checks every image running on every host and Swarm
// cluster for a newer registry digest. The server asks each registry once
// per image and credential, however many hosts run the image; only a
// registry the server can't reach is asked through the host's daemon.
// Results are cached and stored per host and image, so a restart neither
// forgets them nor notifies again, and list endpoints never wait for a
// registry.
type Watcher struct {
	db       *sql.DB
	interval time.Duration
	notifs   Notifier
	hosts    HostSource
	clusters ClusterSource
	auth     AuthSource
	registry RegistryLookup

	mu       sync.RWMutex
	cache    map[checkKey]UpdateInfo
	notified map[checkKey]string
	targets  map[checkKey]TargetStatus
	manual   map[string]time.Time

	// running is held by the check in progress.
	running sync.Mutex
	base    context.Context
	stop    chan struct{}
	wg      sync.WaitGroup
}

// Interval is the time between scheduled checks.
func (w *Watcher) Interval() time.Duration {
	if w == nil {
		return 0
	}
	return w.interval
}

// Notifier raises bell-icon notifications; *notifications.Service
// implements it.
type Notifier interface {
	Emit(ctx context.Context, in notifications.EmitInput) (int64, error)
}

// SetNotifier wires in the bell-icon notification center.
func (w *Watcher) SetNotifier(n Notifier) { w.notifs = n }

// SetHosts sets the hosts whose images are checked.
func (w *Watcher) SetHosts(h HostSource) { w.hosts = h }

// SetClusters adds the services of Swarm clusters to the checks.
func (w *Watcher) SetClusters(c ClusterSource) { w.clusters = c }

// SetAuth lets the watcher check private images with the credentials
// stored under /registries, matched per host.
func (w *Watcher) SetAuth(a AuthSource) { w.auth = a }

// SetRegistry replaces the registry client.
func (w *Watcher) SetRegistry(r RegistryLookup) { w.registry = r }

// NewWatcher returns an unstarted watcher with the given poll interval.
// Pass 0 to fall back to the default 30 minutes. db may be nil, then
// results only live in memory.
func NewWatcher(db *sql.DB, interval time.Duration) *Watcher {
	if interval <= 0 {
		interval = 30 * time.Minute
	}
	return &Watcher{
		db:       db,
		interval: interval,
		registry: imagecheck.NewClient(),
		cache:    make(map[checkKey]UpdateInfo),
		notified: make(map[checkKey]string),
		targets:  make(map[checkKey]TargetStatus),
		manual:   make(map[string]time.Time),
		base:     context.Background(),
		stop:     make(chan struct{}),
	}
}

// Start kicks off the poll loop in a goroutine. Wire the hosts, notifier
// and credentials before calling it.
func (w *Watcher) Start(ctx context.Context) {
	if w == nil || w.hosts == nil {
		return
	}
	w.base = ctx
	w.load(ctx)
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.poll(ctx, nil)
		for {
			// ±10% so servers started together don't query registries
			// in step.
			wait := w.interval + time.Duration(rand.Int64N(int64(w.interval)/5+1)) - w.interval/10 //nolint:gosec // spreading checks, not a secret
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-w.stop:
				t.Stop()
				return
			case <-t.C:
				w.poll(ctx, nil)
			}
		}
	}()
	slog.Info("image-update watcher started", "interval", w.interval)
}

// Stop blocks until the poll goroutine and any manual check have exited.
func (w *Watcher) Stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	select {
	case <-w.stop:
	default:
		close(w.stop)
	}
	w.mu.Unlock()
	w.wg.Wait()
}

// Targets limits a check to some hosts and clusters.
type Targets struct {
	Hosts, Clusters []string
}

func (t *Targets) has(kind, id string) bool {
	if t == nil {
		return true
	}
	list := t.Hosts
	if kind == KindCluster {
		list = t.Clusters
	}
	return slices.Contains(list, id)
}

// CheckNow starts a check of only (nil: every host and cluster) in the
// background. key names the rate limit, e.g. "host:<id>", "user:<id>" or
// "" for everything: when the last manual check of key started less than
// ManualCheckEvery ago, nothing starts and the wait is returned. Checks
// run one at a time; a second one waits for the first.
func (w *Watcher) CheckNow(key string, only *Targets) (retryAfter time.Duration, started bool) {
	if w == nil || w.hosts == nil {
		return 0, false
	}
	w.mu.Lock()
	if last, ok := w.manual[key]; ok && time.Since(last) < ManualCheckEvery {
		w.mu.Unlock()
		return ManualCheckEvery - time.Since(last), false
	}
	select {
	case <-w.stop:
		w.mu.Unlock()
		return 0, false
	default:
	}
	w.manual[key] = time.Now()
	w.wg.Add(1)
	w.mu.Unlock()
	go func() {
		defer w.wg.Done()
		w.poll(w.base, only)
	}()
	return 0, true
}

// Get returns the cached info for an image reference (e.g. "nginx:1.27")
// on host hostID, or false when the watcher hasn't checked it there.
func (w *Watcher) Get(hostID, image string) (UpdateInfo, bool) {
	if w == nil {
		return UpdateInfo{}, false
	}
	if hostID == "" {
		hostID = "local"
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	k := checkKey{KindHost, hostID, normalizeImageRef(baseRef(image))}
	info, ok := w.cache[k]
	if ok {
		info.Stale = w.targets[checkKey{kind: KindHost, id: hostID}].stale()
	}
	return info, ok
}

// Snapshot returns the results of host hostID keyed by image reference.
func (w *Watcher) Snapshot(hostID string) map[string]UpdateInfo {
	out := map[string]UpdateInfo{}
	if w == nil {
		return out
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	stale := w.targets[checkKey{kind: KindHost, id: hostID}].stale()
	for k, v := range w.cache {
		if k.kind == KindHost && k.id == hostID {
			v.Stale = stale
			out[k.image] = v
		}
	}
	return out
}

// Results returns the results of the images still in use and the target
// statuses that visible accepts, sorted by image, then target. An image
// left out of a target's last successful check no longer runs there.
func (w *Watcher) Results(visible func(kind, id string) bool) ([]UpdateInfo, []TargetStatus) {
	checks, targets := []UpdateInfo{}, []TargetStatus{}
	if w == nil {
		return checks, targets
	}
	w.mu.RLock()
	for k, v := range w.cache {
		if !visible(k.kind, k.id) {
			continue
		}
		t, ok := w.targets[checkKey{kind: k.kind, id: k.id}]
		if ok && !t.stale() && v.CheckedAt.Before(t.CheckedAt) {
			continue
		}
		v.Stale = t.stale()
		checks = append(checks, v)
	}
	for k, s := range w.targets {
		if visible(k.kind, k.id) {
			targets = append(targets, s)
		}
	}
	w.mu.RUnlock()
	sort.Slice(checks, func(i, j int) bool {
		a, b := keyOf(checks[i]), keyOf(checks[j])
		if a.image != b.image {
			return a.image < b.image
		}
		if a.kind != b.kind {
			return a.kind > b.kind
		}
		return a.id < b.id
	})
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].Kind != targets[j].Kind {
			return targets[i].Kind > targets[j].Kind
		}
		return targets[i].ID < targets[j].ID
	})
	return checks, targets
}

// MarkUpdated clears the "update available" flag of an image on a host
// right after it was pulled there, instead of showing it until the next
// poll.
func (w *Watcher) MarkUpdated(ctx context.Context, hostID, image string) {
	if w == nil {
		return
	}
	if hostID == "" {
		hostID = "local"
	}
	k := checkKey{KindHost, hostID, normalizeImageRef(baseRef(image))}
	w.mu.Lock()
	info, ok := w.cache[k]
	if !ok || !info.UpdateAvailable {
		w.mu.Unlock()
		return
	}
	info.UpdateAvailable = false
	info.LocalDigest = info.RemoteDigest
	w.cache[k] = info
	notified := w.notified[k]
	w.mu.Unlock()
	w.store(ctx, info, notified)
}

// shouldNotify raises the bell once per remote digest: a pending update
// doesn't notify on every poll or restart, a newer release does.
func shouldNotify(info UpdateInfo, notifiedDigest string) bool {
	return info.UpdateAvailable && info.RemoteDigest != "" && info.RemoteDigest != notifiedDigest
}

// load restores the stored results so the first poll after a restart
// knows which updates were already announced.
func (w *Watcher) load(ctx context.Context) {
	if w.db == nil {
		return
	}
	rows, err := w.db.QueryContext(ctx, `
		SELECT target_kind, target_id, image, update_available, local_digest, remote_digest, platform,
		       via_host, error, notified_digest, checked_at
		FROM image_update_results`)
	if err != nil {
		slog.Warn("image-update watcher: load stored checks failed", "err", err)
		return
	}
	defer rows.Close()
	w.mu.Lock()
	defer w.mu.Unlock()
	for rows.Next() {
		var info UpdateInfo
		var id, notified string
		if err := rows.Scan(&info.Kind, &id, &info.Image, &info.UpdateAvailable, &info.LocalDigest, &info.RemoteDigest,
			&info.Platform, &info.ViaHost, &info.Error, &notified, &info.CheckedAt); err != nil {
			slog.Warn("image-update watcher: load stored check failed", "err", err)
			return
		}
		if info.Kind == KindCluster {
			info.ClusterID = id
		} else {
			info.Kind, info.HostID = KindHost, id
		}
		k := keyOf(info)
		w.cache[k] = info
		w.notified[k] = notified
	}
	if err := rows.Err(); err != nil {
		slog.Warn("image-update watcher: load stored checks failed", "err", err)
	}
}

func (w *Watcher) store(ctx context.Context, info UpdateInfo, notified string) {
	if w.db == nil {
		return
	}
	k := keyOf(info)
	_, err := w.db.ExecContext(ctx, `
		INSERT INTO image_update_results
			(target_kind, target_id, image, update_available, local_digest, remote_digest, platform,
			 via_host, error, notified_digest, checked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(target_kind, target_id, image) DO UPDATE SET
			update_available = excluded.update_available,
			local_digest     = excluded.local_digest,
			remote_digest    = excluded.remote_digest,
			platform         = excluded.platform,
			via_host         = excluded.via_host,
			error            = excluded.error,
			notified_digest  = excluded.notified_digest,
			checked_at       = excluded.checked_at`,
		k.kind, k.id, k.image, info.UpdateAvailable, info.LocalDigest, info.RemoteDigest, info.Platform,
		info.ViaHost, info.Error, notified, info.CheckedAt.UTC())
	if err != nil {
		slog.Warn("image-update watcher: store check failed", "image", info.Image, "target", k.id, "err", err)
	}
}

func (w *Watcher) expire(ctx context.Context) {
	cutoff := time.Now().Add(-checkRetention)
	w.mu.Lock()
	for k, info := range w.cache {
		if info.CheckedAt.Before(cutoff) {
			delete(w.cache, k)
			delete(w.notified, k)
		}
	}
	for k, s := range w.targets {
		if s.CheckedAt.Before(cutoff) {
			delete(w.targets, k)
		}
	}
	w.mu.Unlock()
	if w.db == nil {
		return
	}
	if _, err := w.db.ExecContext(ctx, `DELETE FROM image_update_results WHERE checked_at < ?`, cutoff.UTC()); err != nil {
		slog.Warn("image-update watcher: expire stored checks failed", "err", err)
	}
}

// trimDigest strips an optional "<ref>@" prefix from a repo-digest like
// "nginx@sha256:...". We only care about the sha part.
func trimDigest(s string) string {
	if i := strings.IndexByte(s, '@'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// trimErr keeps audit-log + json output reasonably small.
func trimErr(s string) string {
	if len(s) > 160 {
		return s[:160] + "…"
	}
	return s
}
