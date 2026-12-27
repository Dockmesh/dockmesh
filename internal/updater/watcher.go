package updater

import (
	"context"
	"database/sql"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/imagecheck"
	"github.com/dockmesh/dockmesh/internal/labtime"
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
	Kind      string `json:"kind"`
	HostID    string `json:"host_id,omitempty"`
	ClusterID string `json:"cluster_id,omitempty"`
	Image     string `json:"image"`
	// Pinned: the image is named by digest, so there is no update check.
	Pinned bool `json:"pinned,omitempty"`
	// UpdateAvailable: the registry publishes another image than the
	// host runs and it is older than the minimum age, so it is announced.
	UpdateAvailable bool `json:"update_available"`
	// AnnounceAt is set while a found update waits for the minimum age.
	AnnounceAt   *time.Time `json:"announce_at,omitempty"`
	LocalDigest  string     `json:"local_digest,omitempty"`
	RemoteDigest string     `json:"remote_digest,omitempty"`
	// NewerTag is the highest newer version tag of a pinned tag, for
	// containers that opt in with LabelSemver; NewerTagAnnounceAt is set
	// while it waits for the minimum age.
	NewerTag           string     `json:"newer_tag,omitempty"`
	NewerTagAnnounceAt *time.Time `json:"newer_tag_announce_at,omitempty"`
	// MinAgeDays is the minimum age that applies to this result.
	MinAgeDays int `json:"min_age_days"`
	// IgnoredLabels are update labels whose value is invalid.
	IgnoredLabels []string `json:"ignored_labels,omitempty"`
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

	// The fields below are the watcher's own state. In the cache
	// UpdateAvailable means "found"; present turns it into "announced".
	// minAge is in days, -1 for the global setting. seen and tagSeen are
	// when RemoteDigest and NewerTag were first seen; zero for results
	// stored before first-seen times were kept.
	minAge        int
	seen, tagSeen time.Time
	tagFailed     bool
	// gone marks an image the target's last successful check did not see.
	gone bool
}

// TargetStatus is the outcome of the last check of a host or cluster.
type TargetStatus struct {
	Kind      string    `json:"kind"`
	ID        string    `json:"id"`
	CheckedAt time.Time `json:"checked_at"`
	// Offline: the host's agent was not connected.
	Offline bool   `json:"offline,omitempty"`
	Error   string `json:"error,omitempty"`

	// noReader: the cluster had no usable manager to read it through.
	noReader bool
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
	// ManagerOf returns the cluster hostID is a linked manager of, or "".
	ManagerOf(ctx context.Context, hostID string) (string, error)
}

// AuthSource maps images to the registry credentials of a host.
type AuthSource interface {
	AuthForImages(ctx context.Context, hostID string, images []string) (map[string]string, error)
}

// RegistryLookup reads what a registry publishes for an image tag.
type RegistryLookup interface {
	Head(ctx context.Context, ref, auth string) (imagecheck.Manifest, error)
	Tags(ctx context.Context, ref, auth string) ([]string, error)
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

	// minAgeDays is the global minimum age setting.
	minAgeDays func() int

	mu          sync.RWMutex
	cache       map[checkKey]UpdateInfo
	notified    map[checkKey]string
	notifiedTag map[checkKey]string
	targets     map[checkKey]TargetStatus
	manual      map[string]time.Time
	// gone are the hosts and clusters deleted since the running check
	// started; it may still hold their images and must not record them.
	gone map[checkKey]struct{}
	// connected are hosts whose agent connected since the last recheck;
	// wake tells the poll loop that there are some.
	connected map[string]struct{}
	wake      chan struct{}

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

// SetMinAgeDays sets how the global minimum age, in days, is read.
func (w *Watcher) SetMinAgeDays(f func() int) { w.minAgeDays = f }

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
		db:          db,
		interval:    interval,
		registry:    imagecheck.NewClient(),
		cache:       make(map[checkKey]UpdateInfo),
		notified:    make(map[checkKey]string),
		notifiedTag: make(map[checkKey]string),
		targets:     make(map[checkKey]TargetStatus),
		manual:      make(map[string]time.Time),
		gone:        make(map[checkKey]struct{}),
		connected:   make(map[string]struct{}),
		wake:        make(chan struct{}, 1),
		base:        context.Background(),
		stop:        make(chan struct{}),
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
		// Waiting updates are announced between checks, so the wait
		// doesn't stretch to the next check.
		due := time.NewTicker(labtime.Tick(announceEvery))
		defer due.Stop()
		next := time.NewTimer(w.nextWait())
		defer next.Stop()
		var recheck <-chan time.Time
		var notBefore time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-w.stop:
				return
			case <-due.C:
				w.announceDue(ctx, time.Now())
			case <-next.C:
				w.poll(ctx, nil)
				next.Reset(w.nextWait())
			case <-w.wake:
				if recheck == nil {
					recheck = time.After(max(connectDelay, time.Until(notBefore)))
				}
			case <-recheck:
				recheck = nil
				// After a slow recheck the next one waits as long as it took,
				// so agents that keep reconnecting can't occupy the watcher.
				took := w.recheckConnected(ctx)
				notBefore = time.Now().Add(took)
			}
		}
	}()
	slog.Info("image-update watcher started", "interval", w.interval)
}

// nextWait is the interval ±10%, so servers started together don't
// query registries in step.
func (w *Watcher) nextWait() time.Duration {
	return w.interval + time.Duration(rand.Int64N(int64(w.interval)/5+1)) - w.interval/10 //nolint:gosec // spreading checks, not a secret
}

// connectDelay collects the agents that reconnect together, for example
// after a server restart, so one check asks each registry once for all.
const connectDelay = 5 * time.Second

// HostConnected tells the watcher that the agent of host id connected. If
// it wasn't connected at the last check, the host is checked again shortly
// instead of showing as offline until the next scheduled check.
func (w *Watcher) HostConnected(id string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.connected[id] = struct{}{}
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// recheckConnected checks the hosts that connected since the last call if
// they were offline at the last check, and the clusters they manage if no
// manager could be used to read them. Other failures wait for the next
// scheduled check. took excludes the wait for a running check.
func (w *Watcher) recheckConnected(ctx context.Context) (took time.Duration) {
	w.running.Lock()
	defer w.running.Unlock()
	start := time.Now()
	w.mu.Lock()
	connected := w.connected
	w.connected = make(map[string]struct{})
	only := &Targets{}
	noReader := map[string]bool{}
	for id := range connected {
		if t, checked := w.targets[checkKey{kind: KindHost, id: id}]; !checked || t.Offline {
			only.Hosts = append(only.Hosts, id)
		}
	}
	for k, t := range w.targets {
		if k.kind == KindCluster && t.noReader {
			noReader[k.id] = true
		}
	}
	w.mu.Unlock()
	for id := range connected {
		if len(noReader) == 0 {
			break
		}
		cluster, err := w.clusters.ManagerOf(ctx, id)
		if err != nil {
			slog.Warn("image-update watcher: look up the cluster of a host failed", "host", id, "err", err)
			continue
		}
		if noReader[cluster] {
			delete(noReader, cluster)
			only.Clusters = append(only.Clusters, cluster)
		}
	}
	if len(only.Hosts)+len(only.Clusters) > 0 {
		w.pollLocked(ctx, only)
	}
	return time.Since(start)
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
		info = w.present(info, time.Now())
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
	now := time.Now()
	for k, v := range w.cache {
		if k.kind == KindHost && k.id == hostID {
			v = w.present(v, now)
			v.Stale = stale
			out[k.image] = v
		}
	}
	return out
}

// Results returns the results of the images still in use and the target
// statuses that visible accepts, sorted by image, then target.
func (w *Watcher) Results(visible func(kind, id string) bool) ([]UpdateInfo, []TargetStatus) {
	checks, targets := []UpdateInfo{}, []TargetStatus{}
	if w == nil {
		return checks, targets
	}
	now := time.Now()
	w.mu.RLock()
	for k, v := range w.cache {
		if v.gone || !visible(k.kind, k.id) {
			continue
		}
		v = w.present(v, now)
		v.Stale = w.targets[checkKey{kind: k.kind, id: k.id}].stale()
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
	notified, notifiedTag := w.notified[k], w.notifiedTag[k]
	w.mu.Unlock()
	w.store(ctx, info, notified, notifiedTag)
}

// announceEvery is how often waiting updates are checked for their
// minimum age between two checks.
const announceEvery = 10 * time.Minute

func (w *Watcher) globalMinAge() int {
	if w.minAgeDays == nil {
		return 0
	}
	return w.minAgeDays()
}

// minAge is how long a found update of info waits before it is announced.
func (w *Watcher) minAge(info UpdateInfo) (time.Duration, int) {
	days := info.minAge
	if days < 0 {
		days = w.globalMinAge()
	}
	return labtime.Scale(time.Duration(days) * 24 * time.Hour), days
}

// present turns a cached result into what users see at now: a found
// update younger than the minimum age is waiting, not available, unless
// it was announced already. Callers hold w.mu.
func (w *Watcher) present(info UpdateInfo, now time.Time) UpdateInfo {
	info.Pinned = pinned(info.Image)
	age, days := w.minAge(info)
	info.MinAgeDays = days
	k := keyOf(info)
	if info.UpdateAvailable && age > 0 && !info.seen.IsZero() && w.notified[k] != info.RemoteDigest {
		if at := info.seen.Add(age); now.Before(at) {
			info.UpdateAvailable = false
			info.AnnounceAt = &at
		}
	}
	if info.NewerTag != "" && age > 0 && !info.tagSeen.IsZero() && w.notifiedTag[k] != info.NewerTag {
		if at := info.tagSeen.Add(age); now.Before(at) {
			info.NewerTagAnnounceAt = &at
		}
	}
	return info
}

// storedResult is a cached result with what was announced for it.
type storedResult struct {
	info                  UpdateInfo
	notified, notifiedTag string
}

func (w *Watcher) storeAll(ctx context.Context, results []storedResult) {
	for _, r := range results {
		w.store(ctx, r.info, r.notified, r.notifiedTag)
	}
}

// announceDue raises the bell once per remote digest and once per newer
// tag, as soon as each is older than the minimum age: a pending update
// doesn't notify on every poll or restart, a newer release does. The hosts
// that reach the age together share one notification per image.
func (w *Watcher) announceDue(ctx context.Context, now time.Time) {
	digests := map[string][]UpdateInfo{}
	tags := map[[2]string][]UpdateInfo{}
	var writes []storedResult
	w.mu.Lock()
	for k, raw := range w.cache {
		if raw.gone {
			continue
		}
		p := w.present(raw, now)
		changed := false
		if p.UpdateAvailable && raw.RemoteDigest != "" && raw.RemoteDigest != w.notified[k] {
			w.notified[k] = raw.RemoteDigest
			digests[raw.Image] = append(digests[raw.Image], raw)
			changed = true
		}
		if raw.NewerTag != "" && p.NewerTagAnnounceAt == nil && raw.NewerTag != w.notifiedTag[k] {
			w.notifiedTag[k] = raw.NewerTag
			tk := [2]string{raw.Image, raw.NewerTag}
			tags[tk] = append(tags[tk], raw)
			changed = true
		}
		if changed {
			writes = append(writes, storedResult{raw, w.notified[k], w.notifiedTag[k]})
		}
	}
	w.mu.Unlock()
	w.storeAll(ctx, writes)
	if w.notifs == nil {
		return
	}
	for _, ref := range slices.Sorted(maps.Keys(digests)) {
		w.announce(ctx, notifications.EmitInput{
			Title: "Image update available: " + ref,
			Body:  "A newer image is published upstream",
		}, digests[ref])
	}
	for _, tk := range slices.SortedFunc(maps.Keys(tags), func(a, b [2]string) int {
		return strings.Compare(a[0]+" "+a[1], b[0]+" "+b[1])
	}) {
		repo, _ := splitTag(tk[0])
		w.announce(ctx, notifications.EmitInput{
			Title: "Newer version available: " + repo + ":" + tk[1],
			Body:  tk[0] + " is pinned; change the tag in the compose file to move to " + tk[1],
		}, tags[tk])
	}
}

// load restores the stored results so the first poll after a restart
// knows which updates were already announced.
func (w *Watcher) load(ctx context.Context) {
	if w.db == nil {
		return
	}
	rows, err := w.db.QueryContext(ctx, `
		SELECT target_kind, target_id, image, update_available, local_digest, remote_digest, platform,
		       via_host, error, notified_digest, checked_at, min_age_days, remote_seen_at,
		       newer_tag, newer_tag_seen_at, notified_tag, gone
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
		var id, notified, notifiedTag string
		var seen, tagSeen sql.NullTime
		if err := rows.Scan(&info.Kind, &id, &info.Image, &info.UpdateAvailable, &info.LocalDigest, &info.RemoteDigest,
			&info.Platform, &info.ViaHost, &info.Error, &notified, &info.CheckedAt, &info.minAge, &seen,
			&info.NewerTag, &tagSeen, &notifiedTag, &info.gone); err != nil {
			slog.Warn("image-update watcher: load stored check failed", "err", err)
			return
		}
		info.seen, info.tagSeen = seen.Time, tagSeen.Time
		if info.Kind == KindCluster {
			info.ClusterID = id
		} else {
			info.Kind, info.HostID = KindHost, id
		}
		k := keyOf(info)
		w.cache[k] = info
		w.notified[k] = notified
		w.notifiedTag[k] = notifiedTag
	}
	if err := rows.Err(); err != nil {
		slog.Warn("image-update watcher: load stored checks failed", "err", err)
	}
}

func (w *Watcher) store(ctx context.Context, info UpdateInfo, notified, notifiedTag string) {
	if w.db == nil {
		return
	}
	k := keyOf(info)
	_, err := w.db.ExecContext(ctx, `
		INSERT INTO image_update_results
			(target_kind, target_id, image, update_available, local_digest, remote_digest, platform,
			 via_host, error, notified_digest, checked_at, min_age_days, remote_seen_at,
			 newer_tag, newer_tag_seen_at, notified_tag, gone)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(target_kind, target_id, image) DO UPDATE SET
			update_available = excluded.update_available,
			local_digest     = excluded.local_digest,
			remote_digest    = excluded.remote_digest,
			platform         = excluded.platform,
			via_host         = excluded.via_host,
			error            = excluded.error,
			notified_digest  = excluded.notified_digest,
			checked_at       = excluded.checked_at,
			min_age_days     = excluded.min_age_days,
			remote_seen_at   = excluded.remote_seen_at,
			newer_tag        = excluded.newer_tag,
			newer_tag_seen_at = excluded.newer_tag_seen_at,
			notified_tag     = excluded.notified_tag,
			gone             = excluded.gone`,
		k.kind, k.id, k.image, info.UpdateAvailable, info.LocalDigest, info.RemoteDigest, info.Platform,
		info.ViaHost, info.Error, notified, info.CheckedAt.UTC(), info.minAge, nullTime(info.seen),
		info.NewerTag, nullTime(info.tagSeen), notifiedTag, info.gone)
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
			delete(w.notifiedTag, k)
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

// Forget drops the status and the stored results of a deleted host or
// cluster.
func (w *Watcher) Forget(ctx context.Context, kind, id string) {
	if w == nil {
		return
	}
	target := checkKey{kind: kind, id: id}
	w.mu.Lock()
	w.gone[target] = struct{}{}
	delete(w.targets, target)
	for k := range w.cache {
		if k.kind == kind && k.id == id {
			delete(w.cache, k)
			delete(w.notified, k)
			delete(w.notifiedTag, k)
		}
	}
	w.mu.Unlock()
	if w.db == nil {
		return
	}
	if _, err := w.db.ExecContext(ctx, `DELETE FROM image_update_results WHERE target_kind = ? AND target_id = ?`, kind, id); err != nil {
		slog.Warn("image-update watcher: delete the stored checks of a deleted target failed", "kind", kind, "target", id, "err", err)
	}
}

// forgetDeleted forgets the hosts and clusters that no longer exist, for
// example after a delete with the command line. A list that can't be read
// says nothing about its targets, so they are kept.
func (w *Watcher) forgetDeleted(ctx context.Context) {
	known := map[checkKey]bool{}
	read := map[string]bool{}
	if list, err := w.hosts.List(ctx); err != nil {
		slog.Warn("image-update watcher: list hosts to forget deleted ones failed", "err", err)
	} else {
		read[KindHost] = true
		for _, h := range list {
			known[checkKey{kind: KindHost, id: h.ID}] = true
		}
	}
	if w.clusters != nil {
		if ids, err := w.clusters.ClusterIDs(ctx); err != nil {
			slog.Warn("image-update watcher: list clusters to forget deleted ones failed", "err", err)
		} else {
			read[KindCluster] = true
			for _, id := range ids {
				known[checkKey{kind: KindCluster, id: id}] = true
			}
		}
	}
	deleted := map[checkKey]struct{}{}
	add := func(kind, id string) {
		if k := (checkKey{kind: kind, id: id}); read[kind] && !known[k] {
			deleted[k] = struct{}{}
		}
	}
	w.mu.RLock()
	for k := range w.targets {
		add(k.kind, k.id)
	}
	for k := range w.cache {
		add(k.kind, k.id)
	}
	w.mu.RUnlock()
	for _, k := range w.storedTargets(ctx) {
		add(k.kind, k.id)
	}
	for k := range deleted {
		w.Forget(ctx, k.kind, k.id)
	}
}

// storedTargets lists the hosts and clusters that have stored results.
func (w *Watcher) storedTargets(ctx context.Context) []checkKey {
	if w.db == nil {
		return nil
	}
	rows, err := w.db.QueryContext(ctx, `SELECT DISTINCT target_kind, target_id FROM image_update_results`)
	if err != nil {
		slog.Warn("image-update watcher: list stored checks failed", "err", err)
		return nil
	}
	defer rows.Close()
	var out []checkKey
	for rows.Next() {
		var k checkKey
		if err := rows.Scan(&k.kind, &k.id); err != nil {
			slog.Warn("image-update watcher: list stored checks failed", "err", err)
			return nil
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		slog.Warn("image-update watcher: list stored checks failed", "err", err)
		return nil
	}
	return out
}

func nullTime(t time.Time) sql.NullTime {
	return sql.NullTime{Time: t.UTC(), Valid: !t.IsZero()}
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
