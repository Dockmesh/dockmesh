package proxy

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/moby/moby/api/types/container"
	dnetwork "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// bootstrapConfig is the minimal Caddy config we seed into the config
// volume before first start. It only enables the admin API, tagged with
// the container's admin ID; the real config is pushed via /load once the
// API answers to that ID.
func bootstrapConfig(adminID string) ([]byte, error) {
	return json.Marshal(caddyConfig{Admin: &caddyAdmin{ID: adminID, Listen: adminListen, Origins: adminOrigins, EnforceOrigin: true}})
}

// adminIDLabel carries a random ID per container that Caddy's admin
// config is tagged with, so config (with DNS or basic-auth credentials)
// is only pushed to that container, also while a container from an older
// version still has its admin API on a TCP port.
const adminIDLabel = "dockmesh.proxy.admin_id"

func newAdminID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "dockmesh-admin-" + hex.EncodeToString(b), nil
}

func validAdminID(id string) bool {
	rest, ok := strings.CutPrefix(id, "dockmesh-admin-")
	if !ok || len(rest) != 32 {
		return false
	}
	_, err := hex.DecodeString(rest)
	return err == nil
}

// ProxyContainerName is the fixed name we use for the managed Caddy
// container so repeated enable/disable cycles don't leave orphans.
const ProxyContainerName = "dockmesh-proxy"

// DefaultProxyImage pins the Caddy release Dockmesh is tested with, by
// digest so a re-pushed or locally retagged image isn't picked up.
const DefaultProxyImage = "caddy:2.11.7@sha256:5e5286cb37d44086d651a5363f05f43a692ce4d649d88fb1bd844579f45fa9e8"

// specLabel carries a hash of the container spec, so reconcile can tell
// a container it can keep from one created with an older spec.
const specLabel = "dockmesh.proxy.spec"

// proxyCmd starts Caddy from its autosaved last config when there is
// one (every /load is saved), so a restarted container keeps serving
// the routes without waiting for Dockmesh.
var proxyCmd = []string{"caddy", "run", "--config", "/config/caddy.json", "--resume"}

const (
	proxyNetworkMode   = "host"
	proxyRestartPolicy = "unless-stopped"
)

var proxyVolumes = []string{
	"dockmesh-caddy-data:/data",
	"dockmesh-caddy-config:/config",
}

// proxyBinds adds the admin socket directory to the volumes. :Z labels
// it for this container on SELinux hosts and is ignored elsewhere.
func (s *Service) proxyBinds() []string {
	return s.proxyBindsFor(s.currentImage())
}

// proxyBindsFor adds the DNS secret files, read-only, for a container
// running img that reads them (see mountsSecrets).
func (s *Service) proxyBindsFor(img string) []string {
	binds := append(append([]string(nil), proxyVolumes...), s.adminSocketDir+":"+adminMountDir+":Z")
	if s.mountsSecrets(img) {
		binds = append(binds, s.secretsDir()+":"+SecretsMountDir+":ro,Z")
	}
	if ca := labValue(labCAFile); ca != "" {
		binds = append(binds, ca+":"+labCAMount+":ro,z")
	}
	return binds
}

func (s *Service) specHash() string {
	return s.specHashFor(s.currentImage())
}

func (s *Service) specHashFor(img string) string {
	h := sha256.New()
	parts := [][]string{{img}, proxyCmd, s.proxyBindsFor(img), {proxyNetworkMode, proxyRestartPolicy}}
	// Only lab builds add parts, so the hash of every other build stays
	// the same and its container is kept.
	if env, hosts := labContainerEnv(), labExtraHosts(); len(env)+len(hosts) > 0 {
		parts = append(parts, env, hosts)
	}
	for _, part := range parts {
		for _, p := range part {
			h.Write([]byte(p))
			h.Write([]byte{0})
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// EnableProxy makes sure the managed Caddy container runs with the
// current spec and serves the current routes. A container that already
// matches the spec is kept (and started if stopped); an outdated or
// foreign one is replaced. Called at boot, by the enable toggle and by
// the watchdog while the proxy should run but doesn't.
func (s *Service) EnableProxy(ctx context.Context) error {
	if s.docker == nil {
		return errors.New("docker unavailable")
	}
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	return s.enableLocked(ctx)
}

// enableLocked is EnableProxy for callers holding s.lifecycle.
func (s *Service) enableLocked(ctx context.Context) error {
	cli := s.docker.Raw()
	if err := s.pinRunningCustomImage(ctx, cli); err != nil {
		return err
	}
	img := s.currentImage()

	imageID, _, err := s.lookUpImage(ctx, s.localRef(ctx, img))
	custom := s.customTag() != ""
	switch {
	case cerrdefs.IsNotFound(err) && custom:
		// A container still running the deleted image is kept.
		imageID = pinDigest(img)
	case err != nil && !cerrdefs.IsNotFound(err):
		return err
	case err == nil && custom:
		s.keepCustomImage(ctx, img)
	}

	if err := s.adoptNextContainer(ctx, cli); err != nil {
		return err
	}
	res, err := cli.ContainerInspect(ctx, ProxyContainerName, client.ContainerInspectOptions{})
	existing := res.Container
	if err == nil && s.isOldManagedContainer(ctx, &existing) {
		return s.moveAdminToSocket(ctx, cli, img, &existing)
	}
	if err := s.ensureSocketDir(); err != nil {
		return err
	}
	s.useSocketAdmin()

	var adminID string
	kept := false
	switch {
	case err == nil && imageID != "" && s.matchesCurrentSpec(&existing, img, imageID):
		kept = true
		adminID = existing.Config.Labels[adminIDLabel]
		if existing.State == nil || !existing.State.Running {
			if _, err := cli.ContainerStart(ctx, existing.ID, client.ContainerStartOptions{}); err != nil {
				return fmt.Errorf("container start: %w", err)
			}
		}
	case err == nil:
		slog.Info("proxy: replacing container that doesn't match the managed spec", "container", existing.ID[:12])
		if adminID, err = s.createProxy(ctx, img, &existing); err != nil {
			return err
		}
	case cerrdefs.IsNotFound(err):
		if adminID, err = s.createProxy(ctx, img, nil); err != nil {
			return err
		}
	default:
		return fmt.Errorf("inspect proxy container: %w", err)
	}

	err = ensureAdmin(ctx, adminID)
	if err != nil && kept && s.socketMissing() {
		// The directory was replaced under the running container, as a
		// system restore does, so only a new mount brings the socket back.
		slog.Info("proxy: admin socket is gone, recreating the container", "container", existing.ID[:12])
		if adminID, err = s.createProxy(ctx, img, &existing); err != nil {
			return err
		}
		err = ensureAdmin(ctx, adminID)
	}
	if err != nil {
		return err
	}
	s.adminID.Store(&adminID)
	s.enabled.Store(true)
	return s.SyncFromDB(ctx)
}

// matchesSpec checks the fields of an existing container that decide
// what runs and with which privileges. The spec label alone is not
// enough: anyone who can create a container can copy it.
func (s *Service) matchesSpec(c *container.InspectResponse, img, imageID string) bool {
	if c.Config == nil || c.HostConfig == nil {
		return false
	}
	return c.Config.Labels[specLabel] == s.specHashFor(img) &&
		c.Config.Labels["dockmesh.component"] == "proxy" &&
		validAdminID(c.Config.Labels[adminIDLabel]) &&
		c.Image == imageID &&
		hasProxyShape(c, s.proxyBindsFor(img))
}

// hasProxyShape checks what the container runs and with which privileges.
func hasProxyShape(c *container.InspectResponse, binds []string) bool {
	h := c.HostConfig
	return reflect.DeepEqual([]string(c.Config.Cmd), proxyCmd) &&
		len(c.Config.Entrypoint) == 0 &&
		string(h.NetworkMode) == proxyNetworkMode &&
		reflect.DeepEqual(h.Binds, binds) &&
		len(h.Mounts) == 0 &&
		!h.Privileged &&
		len(h.CapAdd) == 0 &&
		len(h.Devices) == 0 &&
		len(h.SecurityOpt) == 0 &&
		h.PidMode == "" &&
		len(h.VolumesFrom) == 0 &&
		len(h.DNS) == 0 &&
		slices.Equal(h.ExtraHosts, labExtraHosts()) &&
		!slices.ContainsFunc(c.Config.Env, redirectsTraffic)
}

// redirectsTraffic reports env entries that would let a copied container
// trust other CAs, proxy its outbound requests or preload code. The image's
// own environment has none of them.
func redirectsTraffic(env string) bool {
	if slices.Contains(labContainerEnv(), env) {
		return false
	}
	key, _, _ := strings.Cut(env, "=")
	switch strings.ToUpper(key) {
	case "SSL_CERT_FILE", "SSL_CERT_DIR", "LD_PRELOAD", "LD_LIBRARY_PATH":
		return true
	}
	return strings.HasSuffix(strings.ToUpper(key), "_PROXY")
}

// pinRunningCustomImage is pinCustomImage with the proxy container Docker
// has, if any.
func (s *Service) pinRunningCustomImage(ctx context.Context, cli containerAPI) error {
	if tag := s.customTag(); tag == "" || tag != s.currentImage() {
		return nil
	}
	res, err := cli.ContainerInspect(ctx, ProxyContainerName, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return s.pinCustomImage(ctx, nil)
	}
	if err != nil {
		return fmt.Errorf("inspect proxy container: %w", err)
	}
	return s.pinCustomImage(ctx, &res.Container)
}

// matchesCurrentSpec is matchesSpec that also keeps a container created
// from the tag of the custom image before it was pinned.
func (s *Service) matchesCurrentSpec(c *container.InspectResponse, img, imageID string) bool {
	if s.matchesSpec(c, img, imageID) {
		return true
	}
	tag := s.customTag()
	return tag != "" && s.matchesSpec(c, tag, imageID)
}

// ensureImage pulls img if Docker doesn't have it.
func (s *Service) ensureImage(ctx context.Context, img string) error {
	if s.pullImage != nil {
		return s.pullImage(ctx, img)
	}
	cli := s.docker.Raw()
	_, _, err := s.lookUpImage(ctx, s.localRef(ctx, img))
	if err == nil {
		return nil
	}
	if !cerrdefs.IsNotFound(err) {
		return err
	}
	if imageIDRe.MatchString(img) {
		return ErrCustomImageGone
	}
	if err := docker.PullAnonymous(ctx, cli, img); err != nil {
		if s.customTag() != "" && img == s.currentImage() {
			return fmt.Errorf("%w (image pull %s: %w)", ErrCustomImageGone, img, err)
		}
		return fmt.Errorf("image pull %s: %w", img, err)
	}
	return nil
}

// createProxy pulls img if needed, removes old (when set) and
// creates + starts a fresh container. It returns the container's admin ID.
func (s *Service) createProxy(ctx context.Context, img string, old *container.InspectResponse) (string, error) {
	if err := s.ensureImage(ctx, img); err != nil {
		return "", err
	}
	cli := s.docker.Raw()
	if old != nil {
		_, _ = cli.ContainerStop(ctx, old.ID, client.ContainerStopOptions{})
		if _, err := cli.ContainerRemove(ctx, old.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return "", fmt.Errorf("remove outdated proxy container: %w", err)
		}
	}
	id, adminID, err := s.createContainer(ctx, cli, img, ProxyContainerName)
	if err != nil {
		return "", err
	}
	if err := seedAndStart(ctx, cli, id, adminID); err != nil {
		return "", err
	}
	return adminID, nil
}

// labelVolumes creates the proxy's volumes with the label that keeps them
// out of a volume prune. Docker leaves a volume that already exists as it
// is, so one from an older install stays unlabelled.
func labelVolumes(ctx context.Context, cli containerAPI) {
	for _, bind := range proxyVolumes {
		name, _, _ := strings.Cut(bind, ":")
		_, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{
			Name:   name,
			Labels: map[string]string{docker.LabelManaged: "true", "dockmesh.component": "proxy"},
		})
		if err != nil {
			slog.Warn("proxy: creating a labelled volume failed", "volume", name, "err", err)
		}
	}
}

// createContainer creates, without starting it, a managed Caddy container
// and returns its ID and admin ID.
func (s *Service) createContainer(ctx context.Context, cli containerAPI, img, name string) (id, adminID string, err error) {
	adminID, err = newAdminID()
	if err != nil {
		return "", "", err
	}
	// Docker would create a missing bind source owned by root.
	if s.mountsSecrets(img) {
		if _, err := s.ensureSecretsDir(); err != nil {
			return "", "", err
		}
	}
	labelVolumes(ctx, cli)
	cfg := &container.Config{
		Image: s.localRef(ctx, img),
		Cmd:   proxyCmd,
		Env:   labContainerEnv(),
		Labels: map[string]string{
			"dockmesh.managed":   "true",
			"dockmesh.component": "proxy",
			specLabel:            s.specHashFor(img),
			adminIDLabel:         adminID,
		},
	}
	hostCfg := &container.HostConfig{
		NetworkMode:   proxyNetworkMode,
		RestartPolicy: container.RestartPolicy{Name: proxyRestartPolicy},
		Binds:         s.proxyBindsFor(img),
		ExtraHosts:    labExtraHosts(),
	}
	resp, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: hostCfg, NetworkingConfig: &dnetwork.NetworkingConfig{}, Name: name})
	if err != nil {
		return "", "", fmt.Errorf("container create: %w", err)
	}
	return resp.ID, adminID, nil
}

// seedAndStart writes the bootstrap config and starts the container. It
// also overwrites any autosave a replaced container left in the volume,
// so Caddy doesn't resume an older config before the first push. Copied
// after Create and before Start so there's no race with the Caddy
// process reading them.
func seedAndStart(ctx context.Context, cli containerAPI, id, adminID string) error {
	bootstrap, err := bootstrapConfig(adminID)
	if err != nil {
		return err
	}
	tarStream, err := tarFiles(map[string][]byte{
		"caddy.json":          bootstrap,
		"caddy/autosave.json": bootstrap,
	})
	if err != nil {
		return fmt.Errorf("build bootstrap tar: %w", err)
	}
	if _, err := cli.CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: "/config", Content: tarStream}); err != nil {
		return fmt.Errorf("seed bootstrap config: %w", err)
	}
	if _, err := cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("container start: %w", err)
	}
	return nil
}

// StartWatchdog re-pushes the routes whenever Caddy runs a different
// config than the stored routes produce, e.g. after the container was
// recreated outside Dockmesh or its autosave was lost. wanted reports
// the persisted proxy_enabled setting; while it is on but EnableProxy
// hasn't succeeded (Docker or Caddy slow at boot), it is retried, so
// route changes don't silently stop reaching a running Caddy.
func (s *Service) StartWatchdog(ctx context.Context, interval time.Duration, wanted func() bool) {
	s.shouldRun = wanted
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			s.checkPorts(ctx, wanted())
			if !s.Enabled() && wanted() {
				if err := s.EnableProxy(ctx); err != nil {
					slog.Warn("proxy: enable retry failed", "err", err)
				}
				continue
			}
			if err := s.reconcileConfig(ctx); err != nil {
				slog.Debug("proxy: config check failed", "err", err)
			}
		}
	}()
}

// reconcileConfig pushes the stored routes when Caddy runs something
// else, unless Caddy already refused exactly that config. A container
// resumed from its autosave keeps serving what it has when Caddy refuses
// the stored routes; one running the bootstrap config gets the sites it
// has loaded before.
func (s *Service) reconcileConfig(ctx context.Context) error {
	if !s.Enabled() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	running, err := runningConfig(ctx)
	if err != nil {
		return err
	}
	if err := s.resolveBackfill(ctx); err != nil {
		return err
	}
	routes, err := s.listRoutes(ctx)
	if err != nil {
		return err
	}
	want, blocked := s.configFor(routes)
	if sameConfig(running, want) {
		s.lastLoaded = want
		if err := markApplied(ctx, s.db, routes); err != nil {
			return err
		}
		s.updateNotices(ctx, &loadResult{cfg: want, included: routes, blocked: blocked})
		return nil
	}
	if configKey(want) == s.lastRejected {
		return nil
	}
	slog.Info("proxy: caddy config differs from stored routes, pushing")
	return s.syncLocked(ctx, func() bool { return !servesRoutes(running) })
}

// DisableProxy stops and removes the managed Caddy container. The Docker
// volumes (dockmesh-caddy-data, dockmesh-caddy-config) are left intact so
// reissued certificates survive the disable/enable cycle.
func (s *Service) DisableProxy(ctx context.Context) error {
	if s.docker == nil {
		return errors.New("docker unavailable")
	}
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	cli := s.docker.Raw()
	res, err := cli.ContainerInspect(ctx, ProxyContainerName, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			s.enabled.Store(false)
			return nil
		}
		return err
	}
	info := res.Container
	_, _ = cli.ContainerStop(ctx, info.ID, client.ContainerStopOptions{})
	if _, err := cli.ContainerRemove(ctx, info.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
		return err
	}
	s.enabled.Store(false)
	s.adminID.Store(nil)
	if s.fwd != nil {
		s.mu.Lock()
		s.fwd.retain(nil)
		s.mu.Unlock()
	}
	return nil
}

// tarFiles wraps in-memory files as a tar stream suitable for Docker's
// CopyToContainer, creating parent directories.
func tarFiles(files map[string][]byte) (io.Reader, error) {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	for _, name := range names {
		if dir := path.Dir(name); dir != "." && !dirs[dir] {
			if err := tw.WriteHeader(&tar.Header{Name: dir + "/", Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
				return nil, err
			}
			dirs[dir] = true
		}
		content := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

// GetStatus inspects the container and pings the admin API.
func (s *Service) GetStatus(ctx context.Context) *Status {
	st := &Status{Enabled: s.Enabled()}
	if p := s.foreignPorts.Load(); p != nil {
		st.ForeignPorts = *p
	}
	if s.docker == nil {
		return st
	}
	cli := s.docker.Raw()
	res, err := cli.ContainerInspect(ctx, ProxyContainerName, client.ContainerInspectOptions{})
	if err != nil {
		return st
	}
	info := res.Container
	st.Container = info.ID[:12]
	st.Running = info.State != nil && info.State.Running
	if st.Running {
		ok, server := adminStatus(ctx)
		st.AdminOK = ok && info.Config != nil && verifyAdmin(ctx, info.Config.Labels[adminIDLabel]) == nil
		if server != "" {
			st.Version = server
		}
	}
	return st
}
