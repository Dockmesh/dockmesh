package updater

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	godigest "github.com/opencontainers/go-digest"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/imagecheck"
	"github.com/dockmesh/dockmesh/internal/notifications"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/swarmtask"
)

// hostTimeout bounds reading one host's containers and images.
const hostTimeout = 30 * time.Second

// maxImagesPerTarget bounds the images checked on one host or cluster.
const maxImagesPerTarget = agents.MaxSwarmImageChecks

// checkTimeout bounds one whole check, so slow registries can't hold off
// the next one for long.
const checkTimeout = 15 * time.Minute

// lookupWorkers bounds the registry lookups of one check; each registry
// is further limited by the client.
const lookupWorkers = 8

// maxTagLookups bounds the repositories whose tags one check lists; the
// rest keep their last answer until a later check.
const maxTagLookups = 50

// scan is what one host or cluster runs: image reference → the digest it
// runs, read before any registry is asked.
type scan struct {
	kind, id string
	// authHost is the host whose registry scope tags pick credentials.
	authHost string
	platform string
	images   map[string]*scanImage
	status   TargetStatus
}

type scanImage struct {
	local    string
	err      string
	services []string
	policy   policy
}

// pinned reports whether ref names its image by digest. Such an image
// never changes, so no registry is asked for it.
func pinned(ref string) bool { return strings.Contains(ref, "@") }

// knownReason passes on a host's reason for a failed lookup only when it
// is one of the short reasons hosts send.
func knownReason(reason string) string {
	for _, e := range []error{imagecheck.ErrUnreachable, imagecheck.ErrRateLimited, imagecheck.ErrDenied, imagecheck.ErrNotFound, imagecheck.ErrTimeout} {
		if reason == e.Error() {
			return reason
		}
	}
	return "the registry lookup failed"
}

func (s *scan) result(ref string, img *scanImage) UpdateInfo {
	info := UpdateInfo{Kind: s.kind, Image: ref, LocalDigest: img.local, CheckedAt: s.status.CheckedAt, Services: img.services,
		minAge: img.policy.minAge, IgnoredLabels: img.policy.invalid}
	if s.kind == KindCluster {
		info.ClusterID = s.id
	} else {
		info.HostID = s.id
	}
	return info
}

// poll checks every host and cluster, or only those in only.
func (w *Watcher) poll(ctx context.Context, only *Targets) {
	if w.hosts == nil {
		return
	}
	w.running.Lock()
	defer w.running.Unlock()
	w.pollLocked(ctx, only)
}

// pollLocked is poll for callers that hold w.running.
func (w *Watcher) pollLocked(ctx context.Context, only *Targets) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	w.mu.Lock()
	clear(w.gone)
	w.mu.Unlock()
	w.forgetDeleted(ctx)
	scans := w.scanHosts(ctx, only)
	scans = append(scans, w.scanClusters(ctx, only)...)
	w.check(ctx, scans)
	// Again, for a delete that a store of this check overlapped.
	w.forgetDeleted(ctx)
	w.expire(ctx)
}

func (w *Watcher) scanHosts(ctx context.Context, only *Targets) []*scan {
	list, err := w.hosts.List(ctx)
	if err != nil {
		slog.Warn("image-update watcher: list hosts failed", "err", err)
	}
	var out []*scan
	for _, info := range list {
		if !only.has(KindHost, info.ID) {
			continue
		}
		s := &scan{kind: KindHost, id: info.ID, authHost: info.ID, images: map[string]*scanImage{}}
		s.status = TargetStatus{Kind: KindHost, ID: info.ID, CheckedAt: time.Now()}
		// The live connection decides whether the host is offline: the
		// stored agent status can lag behind it.
		hctx, cancel := context.WithTimeout(ctx, hostTimeout)
		if err := w.readHost(hctx, s); err != nil {
			slog.Warn("image-update watcher: read host failed", "host", info.ID, "err", err)
			if _, perr := w.hosts.Pick(s.id); errors.Is(perr, host.ErrAgentOffline) {
				s.status.Offline = true
			} else {
				s.status.Error = "the host's containers and images could not be read"
			}
		}
		cancel()
		out = append(out, s)
	}
	return out
}

// readHost fills s with the images the host's running containers use and
// the digest each runs. Swarm tasks are checked through their cluster.
func (w *Watcher) readHost(ctx context.Context, s *scan) error {
	h, err := w.hosts.Pick(s.id)
	if err != nil {
		if errors.Is(err, host.ErrAgentOffline) {
			s.status.Offline = true
			return nil
		}
		return err
	}
	containers, err := h.ListContainers(ctx, false)
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	images, err := h.ListImages(ctx, false)
	if err != nil {
		return fmt.Errorf("list images: %w", err)
	}
	digests := make(map[string][]string, len(images))
	for _, img := range images {
		// The containerd image store lists one entry per image name.
		digests[img.ID] = append(digests[img.ID], img.RepoDigests...)
	}
	if di, err := w.hosts.DaemonInfo(ctx, s.id); err == nil && di != nil && di.OS != "" && di.Arch != "" {
		arch, variant, _ := strings.Cut(di.Arch, "/")
		s.platform = imagecheck.PlatformKey(di.OS, arch, variant)
	}
	for _, c := range containers {
		if c.Image == "" || strings.HasPrefix(c.Image, "sha256:") || swarmtask.Service(c.Labels) != "" {
			continue
		}
		ref := normalizeImageRef(baseRef(c.Image))
		if img, dup := s.images[ref]; dup {
			img.policy.merge(policyFromLabels(c.Labels))
			continue
		}
		if len(s.images) >= maxImagesPerTarget {
			continue
		}
		img := &scanImage{local: repoDigestFor(ref, digests[c.ImageID]), policy: policyFromLabels(c.Labels)}
		if img.local == "" && !pinned(ref) {
			img.err = "no registry digest (image built or loaded locally)"
		}
		s.images[ref] = img
	}
	global := w.globalMinAge()
	for _, img := range s.images {
		img.policy.resolve(global)
	}
	return nil
}

// scanClusters reads the services of each Swarm cluster through its read
// host. A service runs the digest its spec is pinned to, the digest of
// the whole image index, so clusters compare without a platform.
func (w *Watcher) scanClusters(ctx context.Context, only *Targets) []*scan {
	if w.clusters == nil {
		return nil
	}
	ids, err := w.clusters.ClusterIDs(ctx)
	if err != nil {
		slog.Warn("image-update watcher: list clusters failed", "err", err)
		return nil
	}
	var out []*scan
	for _, id := range ids {
		if !only.has(KindCluster, id) {
			continue
		}
		s := &scan{kind: KindCluster, id: id, images: map[string]*scanImage{}}
		s.status = TargetStatus{Kind: KindCluster, ID: id, CheckedAt: time.Now()}
		hctx, cancel := context.WithTimeout(ctx, hostTimeout)
		if err := w.readCluster(hctx, s); err != nil {
			slog.Warn("image-update watcher: read cluster failed", "cluster", id, "err", err)
			s.status.Error = "the cluster's services could not be read through a manager"
		}
		cancel()
		out = append(out, s)
	}
	return out
}

func (w *Watcher) readCluster(ctx context.Context, s *scan) error {
	reader, err := w.clusters.ReadHost(ctx, s.id)
	if err != nil {
		s.status.noReader = true
		return err
	}
	s.authHost = reader
	list, err := w.hosts.SwarmServices(ctx, reader)
	if err != nil {
		return fmt.Errorf("list services: %w", err)
	}
	for _, svc := range list.Services {
		ref, digest, _ := strings.Cut(svc.Image, "@")
		if ref == "" || strings.HasPrefix(ref, "sha256:") {
			continue
		}
		if _, err := godigest.Parse(digest); err != nil {
			digest = ""
		}
		if svc.ImagePinned && digest != "" {
			ref += "@" + digest
		}
		ref = normalizeImageRef(ref)
		img, ok := s.images[ref]
		if !ok && len(s.images) >= maxImagesPerTarget {
			continue
		}
		if !ok {
			img = &scanImage{local: digest, policy: policy{minAge: -1}}
			if digest == "" {
				img.err = "the service is not pinned to a registry digest"
			}
			s.images[ref] = img
		}
		img.services = append(img.services, svc.Name)
	}
	return nil
}

// lookupKey is one registry question: an image with one credential.
type lookupKey struct {
	ref  string
	auth [32]byte
}

type lookup struct {
	ref, auth string
	manifest  imagecheck.Manifest
	err       error
}

// tagLookup lists the tags of one repository with one credential.
type tagLookup struct {
	ref, auth string
	tags      []string
	err       error
}

// tagKey is the repository of ref with the credential, so images of one
// repository at different tags share one tag list.
func tagKey(ref, auth string) lookupKey {
	repo, _ := splitTag(ref)
	return lookupKey{repo, sha256.Sum256([]byte(auth))}
}

// wantsTags reports whether img opts into newer-version watching of a
// version tag.
func wantsTags(ref string, img *scanImage) bool {
	if img.err != "" || img.policy.semver == nil {
		return false
	}
	_, tag := splitTag(ref)
	_, ok := parseTagVersion(tag)
	return ok
}

// check asks each registry once per image and credential, compares the
// answer with what each host runs, and stores and announces the results.
func (w *Watcher) check(ctx context.Context, scans []*scan) {
	auths := make([]map[string]string, len(scans))
	lookups := map[lookupKey]*lookup{}
	tagLookups := map[lookupKey]*tagLookup{}
	for i, s := range scans {
		if s.status.stale() {
			continue
		}
		var refs []string
		for ref, img := range s.images {
			if img.err == "" && !pinned(ref) {
				refs = append(refs, ref)
			}
		}
		auths[i] = w.authFor(ctx, s.authHost, refs)
		for _, ref := range refs {
			k := lookupKey{ref, sha256.Sum256([]byte(auths[i][ref]))}
			if _, ok := lookups[k]; !ok {
				lookups[k] = &lookup{ref: ref, auth: auths[i][ref]}
			}
			if tk := tagKey(ref, auths[i][ref]); wantsTags(ref, s.images[ref]) && tagLookups[tk] == nil && len(tagLookups) < maxTagLookups {
				tagLookups[tk] = &tagLookup{ref: ref, auth: auths[i][ref]}
			}
		}
	}
	w.runLookups(ctx, lookups, tagLookups)

	var fresh []UpdateInfo
	for i, s := range scans {
		target := checkKey{kind: s.kind, id: s.id}
		w.mu.Lock()
		_, gone := w.gone[target]
		if !gone {
			w.targets[target] = s.status
		}
		w.mu.Unlock()
		if gone || s.status.stale() {
			continue
		}
		var unreachable []string
		for ref, img := range s.images {
			info := s.result(ref, img)
			if img.err != "" || pinned(ref) {
				info.Error = img.err
				fresh = append(fresh, info)
				continue
			}
			l := lookups[lookupKey{ref, sha256.Sum256([]byte(auths[i][ref]))}]
			if errors.Is(l.err, imagecheck.ErrUnreachable) {
				unreachable = append(unreachable, ref)
				continue
			}
			info = w.compare(ctx, info, l, s.platform)
			if wantsTags(ref, img) {
				_, tag := splitTag(ref)
				if tl := tagLookups[tagKey(ref, auths[i][ref])]; tl != nil && tl.err == nil {
					info.NewerTag = newerTag(tag, tl.tags, img.policy.semver)
				} else {
					info.tagFailed = true
				}
			}
			fresh = append(fresh, info)
		}
		fresh = append(fresh, w.viaHost(ctx, s, unreachable, auths[i])...)
	}
	w.markGone(ctx, scans)
	w.record(ctx, fresh)
}

// markGone marks the results of images that a successful read of their
// host or cluster no longer found. A read cut off at maxImagesPerTarget
// says nothing about the rest.
func (w *Watcher) markGone(ctx context.Context, scans []*scan) {
	type stored struct {
		info                  UpdateInfo
		notified, notifiedTag string
	}
	var writes []stored
	w.mu.Lock()
	for _, s := range scans {
		if s.status.stale() || len(s.images) >= maxImagesPerTarget {
			continue
		}
		for k, info := range w.cache {
			if k.kind != s.kind || k.id != s.id || info.gone || s.images[k.image] != nil {
				continue
			}
			info.gone = true
			w.cache[k] = info
			writes = append(writes, stored{info, w.notified[k], w.notifiedTag[k]})
		}
	}
	w.mu.Unlock()
	for _, x := range writes {
		w.store(ctx, x.info, x.notified, x.notifiedTag)
	}
}

func (w *Watcher) authFor(ctx context.Context, hostID string, refs []string) map[string]string {
	if w.auth == nil || len(refs) == 0 {
		return map[string]string{}
	}
	m, err := w.auth.AuthForImages(ctx, hostID, refs)
	if err != nil {
		slog.Warn("image-update watcher: resolve registry credentials failed", "host", hostID, "err", err)
		return map[string]string{}
	}
	return m
}

func (w *Watcher) runLookups(ctx context.Context, lookups map[lookupKey]*lookup, tagLookups map[lookupKey]*tagLookup) {
	work := make(chan func())
	var wg sync.WaitGroup
	for range min(lookupWorkers, len(lookups)+len(tagLookups)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range work {
				f()
			}
		}()
	}
	for _, l := range lookups {
		work <- func() { l.manifest, l.err = w.registry.Head(ctx, l.ref, l.auth) }
	}
	for _, l := range tagLookups {
		work <- func() {
			l.tags, l.err = w.registry.Tags(ctx, l.ref, l.auth)
			if l.err != nil {
				slog.Debug("image-update watcher: list tags failed", "image", l.ref, "err", l.err)
			}
		}
	}
	close(work)
	wg.Wait()
}

// compare decides whether the host runs an older image than the registry
// publishes. A multi-arch image only counts as updated when the manifest
// of the host's platform changed, so a rebuild for another architecture
// is no update.
func (w *Watcher) compare(ctx context.Context, info UpdateInfo, l *lookup, platform string) UpdateInfo {
	if l.err != nil {
		info.Error = imagecheck.Reason(l.err)
		return info
	}
	info.RemoteDigest = l.manifest.Digest
	if info.RemoteDigest == info.LocalDigest {
		return info
	}
	info.UpdateAvailable = true
	if !l.manifest.IsIndex() || platform == "" {
		return info
	}
	remote, err := w.registry.Platforms(ctx, l.ref, l.manifest.Digest, l.auth)
	if err != nil || remote[platform] == "" {
		return info
	}
	info.Platform = platform
	if remote[platform] == info.LocalDigest {
		info.UpdateAvailable = false
		return info
	}
	// The host runs an index digest; compare its entry for the platform.
	local, err := w.registry.Platforms(ctx, l.ref, info.LocalDigest, l.auth)
	if err == nil && local[platform] == remote[platform] {
		info.UpdateAvailable = false
	}
	return info
}

// viaHost asks the host's own daemon for the digests of refs, whose
// registry the server can't reach.
func (w *Watcher) viaHost(ctx context.Context, s *scan, refs []string, auth map[string]string) []UpdateInfo {
	if len(refs) == 0 {
		return nil
	}
	slices.Sort(refs)
	if len(refs) > agents.MaxSwarmImageChecks {
		refs = refs[:agents.MaxSwarmImageChecks]
	}
	req := agents.SwarmImageCheckReq{}
	for _, ref := range refs {
		req.Images = append(req.Images, agents.SwarmImageRef{Image: ref, RegistryAuth: auth[ref]})
	}
	found := map[string]agents.SwarmImageDigest{}
	resp, err := w.hosts.ImageDigests(ctx, s.authHost, req)
	for _, d := range resp.Results {
		found[d.Image] = d
	}
	out := make([]UpdateInfo, 0, len(refs))
	for _, ref := range refs {
		info := s.result(ref, s.images[ref])
		info.ViaHost = true
		d, ok := found[ref]
		switch {
		case errors.Is(err, host.ErrAgentNoImageDigests):
			info.ViaHost = false
			info.Error = "the server can't reach the registry and the agent is too old to look it up"
		case err != nil || !ok:
			info.ViaHost = false
			info.Error = imagecheck.ErrUnreachable.Error()
		case d.Error != "":
			info.Error = knownReason(d.Error)
		default:
			remote := trimDigest(d.Digest)
			if _, perr := godigest.Parse(remote); perr != nil {
				info.Error = "the host sent an invalid digest"
				break
			}
			info.RemoteDigest = remote
			info.UpdateAvailable = remote != info.LocalDigest
		}
		out = append(out, info)
	}
	return out
}

// record stores the results of one check and announces the updates that
// are old enough. A failed lookup keeps the last known answer for the
// same local image. An image's first-seen time is the earliest any host
// saw the same remote digest or newer tag, so a host that joins later
// doesn't restart the wait.
func (w *Watcher) record(ctx context.Context, fresh []UpdateInfo) {
	now := time.Now()
	type stored struct {
		info                  UpdateInfo
		notified, notifiedTag string
	}
	var writes []stored
	w.mu.Lock()
	seen := map[[2]string]time.Time{}
	tagSeen := map[[2]string]time.Time{}
	earliest := func(m map[[2]string]time.Time, k [2]string, t time.Time) {
		if cur, ok := m[k]; !ok || t.Before(cur) {
			m[k] = t
		}
	}
	// A digest a host's daemon reported counts only for that host, so one
	// host can't shorten the wait of the others.
	for _, v := range w.cache {
		if v.ViaHost {
			continue
		}
		if v.RemoteDigest != "" {
			earliest(seen, [2]string{v.Image, v.RemoteDigest}, v.seen)
		}
		if v.NewerTag != "" {
			earliest(tagSeen, [2]string{v.Image, v.NewerTag}, v.tagSeen)
		}
	}
	firstSeen := func(m map[[2]string]time.Time, k [2]string, viaHost bool) time.Time {
		if t, ok := m[k]; ok {
			return t
		}
		if !viaHost {
			m[k] = now
		}
		return now
	}
	for _, info := range fresh {
		k := keyOf(info)
		if _, gone := w.gone[checkKey{kind: k.kind, id: k.id}]; gone {
			continue
		}
		prev, had := w.cache[k]
		if had && info.Error != "" && info.RemoteDigest == "" && prev.LocalDigest == info.LocalDigest {
			info.RemoteDigest, info.UpdateAvailable, info.Platform = prev.RemoteDigest, prev.UpdateAvailable, prev.Platform
		}
		if had && info.tagFailed {
			info.NewerTag = prev.NewerTag
		}
		info.tagFailed = false
		switch {
		case info.RemoteDigest == "":
		case had && prev.RemoteDigest == info.RemoteDigest && prev.ViaHost == info.ViaHost:
			info.seen = prev.seen
		default:
			info.seen = firstSeen(seen, [2]string{info.Image, info.RemoteDigest}, info.ViaHost)
		}
		switch {
		case info.NewerTag == "":
		case had && prev.NewerTag == info.NewerTag:
			info.tagSeen = prev.tagSeen
		default:
			info.tagSeen = firstSeen(tagSeen, [2]string{info.Image, info.NewerTag}, info.ViaHost)
		}
		w.cache[k] = info
		writes = append(writes, stored{info, w.notified[k], w.notifiedTag[k]})
	}
	w.mu.Unlock()
	for _, s := range writes {
		w.store(ctx, s.info, s.notified, s.notifiedTag)
	}
	w.announceDue(ctx, now)
}

// announce raises one notification for an image however many hosts run
// it. It reaches the users who may see at least one of those hosts or
// clusters, so it names neither them nor their number.
func (w *Watcher) announce(ctx context.Context, in notifications.EmitInput, infos []UpdateInfo) {
	in.Kind = notifications.KindImageUpdate
	in.Severity = notifications.SevInfo
	in.Link = "/updates"
	in.Perm = rbac.PermImagesView
	for _, info := range infos {
		if info.Kind == KindCluster {
			in.AnyOf = append(in.AnyOf, rbac.Resource{ClusterID: info.ClusterID})
		} else {
			in.AnyOf = append(in.AnyOf, rbac.Resource{HostID: info.HostID})
		}
	}
	if _, err := w.notifs.Emit(ctx, in); err != nil {
		slog.Warn("image-update watcher: notification failed", "title", in.Title, "err", err)
	}
}
