package host

import (
	"context"
	"io"
	"os"
	"path/filepath"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/system"
	"github.com/dockmesh/dockmesh/internal/topology"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/volume"
)

// authResolver matches the interface compose.Service expects so the
// host's registry resolver can be passed through to every fresh
// compose.Service this host constructs.
type authResolver interface {
	ResolveAuthForImage(ctx context.Context, image string) (string, error)
}

// progressTracker matches what compose.Service expects via its
// SetProgressTracker setter. Plain string for phase so we don't have
// to import the deploy package here.
type progressTracker interface {
	Begin(stack string, totalServices int)
	SetPhase(stack string, phase string, service, image string, step int)
	Finish(stack string, err error)
}

// LocalHost wraps the embedded docker.Client. It's identified by the
// fixed id "local".
type LocalHost struct {
	cli      *docker.Client
	auth     authResolver
	tracker  progressTracker
	stackDir func(name string) (string, error)

	afterDeploy   DeployHook
	onInterrupted InterruptedHook
	ops           OpRecorder
	engines       *EngineStore
}

func NewLocal(cli *docker.Client) *LocalHost { return &LocalHost{cli: cli} }

// SetAuthResolver wires the registries service into every compose
// operation this host triggers (deploy, stop, status, cleanup). Lets
// the central registries store back authenticated pulls without
// touching every compose.NewService call site.
func (h *LocalHost) SetAuthResolver(r authResolver) { h.auth = r }

// SetStackDirResolver tells the host where a stack's persistent directory
// is, so relative bind mounts resolve there and not in the staging copy.
func (h *LocalHost) SetStackDirResolver(f func(name string) (string, error)) { h.stackDir = f }

// loadStaged parses a compose file staged in dir, with the referenced
// files ctx carries, and points relative paths at the persistent stack
// directory; the warnings name those that leave it.
func (h *LocalHost) loadStaged(ctx context.Context, dir, name, envContent string) (*composetypes.Project, []string, error) {
	if err := compose.StageStackFiles(ctx, dir); err != nil {
		return nil, nil, err
	}
	proj, err := compose.LoadProject(ctx, dir, name, envContent)
	if err != nil {
		return nil, nil, err
	}
	var warnings []string
	if h.stackDir != nil {
		stackDir, err := h.stackDir(name)
		if err != nil {
			return nil, nil, err
		}
		warnings = compose.RebaseStagedPaths(proj, dir, stackDir)
	}
	return proj, warnings, nil
}

// SetProgressTracker propagates deploy-progress reporting into every
// fresh compose.Service this host constructs, so the UI's live
// indicator works for both manual deploys and git auto-deploys.
func (h *LocalHost) SetProgressTracker(t progressTracker) { h.tracker = t }

func (h *LocalHost) newComposeSvc() *compose.Service {
	svc := compose.NewService(h.cli, nil)
	if h.auth != nil {
		svc.SetAuthResolver(h.auth)
	}
	if h.tracker != nil {
		svc.SetProgressTracker(h.tracker)
	}
	return svc
}

func (h *LocalHost) ID() string   { return "local" }
func (h *LocalHost) Name() string { return "Local" }

func (h *LocalHost) ListContainers(ctx context.Context, all bool) ([]container.Summary, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return h.cli.ListContainers(ctx, all)
}

func (h *LocalHost) InspectContainer(ctx context.Context, id string) (container.InspectResponse, error) {
	if h.cli == nil || !h.cli.Connected() {
		return container.InspectResponse{}, ErrNoDocker
	}
	return h.cli.InspectContainer(ctx, id)
}

func (h *LocalHost) StartContainer(ctx context.Context, id string) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return h.cli.StartContainer(ctx, id)
}

func (h *LocalHost) StopContainer(ctx context.Context, id string) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return h.cli.StopContainer(ctx, id)
}

func (h *LocalHost) RestartContainer(ctx context.Context, id string) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	if err := refuseTaskRestart(ctx, h, id); err != nil {
		return err
	}
	return h.cli.RestartContainer(ctx, id)
}

func (h *LocalHost) RemoveContainer(ctx context.Context, id string, force bool) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return h.cli.RemoveContainer(ctx, id, force)
}

func (h *LocalHost) PauseContainer(ctx context.Context, id string) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return h.cli.PauseContainer(ctx, id)
}

func (h *LocalHost) UnpauseContainer(ctx context.Context, id string) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return h.cli.UnpauseContainer(ctx, id)
}

func (h *LocalHost) KillContainer(ctx context.Context, id, signal string) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return h.cli.KillContainer(ctx, id, signal)
}

func (h *LocalHost) ContainerLogs(ctx context.Context, id, tail string, follow bool) (io.ReadCloser, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return h.cli.ContainerLogs(ctx, id, tail, follow)
}

func (h *LocalHost) ContainerStats(ctx context.Context, id string) (io.ReadCloser, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return h.cli.ContainerStats(ctx, id)
}

func (h *LocalHost) StartExec(ctx context.Context, id string, cmd []string) (ExecSession, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	sess, err := h.cli.StartExec(ctx, id, cmd)
	if err != nil {
		return nil, err
	}
	return &localExecSession{cli: h.cli, sess: sess, ctx: ctx}, nil
}

// DeployStack writes compose+env to a temp dir, parses, and runs the
// shared compose executor against the local docker daemon. Relative bind
// mounts are rebased onto the persistent stack directory.
func (h *LocalHost) DeployStack(ctx context.Context, name, composeYAML, envContent string) (*compose.DeployResult, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	ctx = h.EngineContext(ctx)
	dir, cleanup, err := writeStagingDir(name, composeYAML, envContent)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	proj, warnings, err := h.loadStaged(ctx, dir, name, envContent)
	if err != nil {
		return nil, err
	}
	h.resolveInterrupted(ctx, name)
	end := beginOp(ctx, h.ops, h.ID(), name, stacks.OpDeploy)
	defer EndOnPanic(end)
	res, err := h.newComposeSvc().DeployProject(ctx, proj)
	end(err)
	if res != nil {
		res.Warnings = append(res.Warnings, warnings...)
	}
	if err == nil && h.afterDeploy != nil {
		h.afterDeploy(ctx, h.ID(), name, res)
	}
	return res, err
}

func (h *LocalHost) StopStack(ctx context.Context, name string) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	if err := h.newComposeSvc().Stop(h.EngineContext(ctx), name); err != nil {
		return err
	}
	clearOps(ctx, h.ops, h.ID(), name)
	return nil
}

func (h *LocalHost) StackStatus(ctx context.Context, name string) ([]compose.StatusEntry, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return h.newComposeSvc().Status(ctx, name)
}

func (h *LocalHost) CleanupStack(ctx context.Context, name string, opts compose.CleanupOpts) (*compose.CleanupResult, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return h.newComposeSvc().Cleanup(ctx, name, opts)
}

func (h *LocalHost) CleanupPreview(ctx context.Context, name string) (*compose.CleanupPlan, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return h.newComposeSvc().CleanupPreview(ctx, name)
}

// writeStagingDir creates a staging directory holding compose.yaml and an
// optional .env, without the global variables of envContent.
func writeStagingDir(name, composeYAML, envContent string) (string, func(), error) {
	envContent = envfile.StackOnly(envContent)
	dir, cleanup, err := compose.NewStagingDir("", "dockmesh-deploy-"+name+"-")
	if err != nil {
		return "", func() {}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(composeYAML), 0o600); err != nil {
		cleanup()
		return "", func() {}, err
	}
	if envContent != "" {
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600); err != nil {
			cleanup()
			return "", func() {}, err
		}
	}
	return dir, cleanup, nil
}

// WriteStagingDir is exported for the agent's scale and scale-check
// handlers.
func WriteStagingDir(name, composeYAML, envContent string) (string, func(), error) {
	return writeStagingDir(name, composeYAML, envContent)
}

// LoadComposeText parses compose text from a staging copy, as a deploy
// does, with the referenced files ctx carries staged next to it. Relative
// paths point into the deleted copy. The environment is passed to the
// parser without a .env file in the copy.
func LoadComposeText(ctx context.Context, name, composeYAML, envContent string) (*composetypes.Project, error) {
	dir, cleanup, err := writeStagingDir(name, composeYAML, "")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if err := compose.StageStackFiles(ctx, dir); err != nil {
		return nil, err
	}
	return compose.LoadProject(ctx, dir, name, envContent)
}

// localExecSession wraps the docker hijacked response in the ExecSession
// interface. The Conn carries stdin (Write); the Reader carries the
// merged tty stdout.
type localExecSession struct {
	cli  *docker.Client
	sess *docker.ExecSession
	ctx  context.Context
}

func (s *localExecSession) Read(p []byte) (int, error)  { return s.sess.Hijack.Reader.Read(p) }
func (s *localExecSession) Write(p []byte) (int, error) { return s.sess.Hijack.Conn.Write(p) }
func (s *localExecSession) Resize(rows, cols uint) error {
	return s.cli.ResizeExec(s.ctx, s.sess.ID, rows, cols)
}
func (s *localExecSession) Close() error {
	s.sess.Hijack.Close()
	return nil
}

func (h *LocalHost) ListImages(ctx context.Context, all bool) ([]image.Summary, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return h.cli.ListImages(ctx, all)
}

func (h *LocalHost) InspectImage(ctx context.Context, id string) (image.InspectResponse, error) {
	if h.cli == nil || !h.cli.Connected() {
		return image.InspectResponse{}, ErrNoDocker
	}
	return h.cli.InspectImage(ctx, id)
}

func (h *LocalHost) ImageHistory(ctx context.Context, id string) ([]image.HistoryResponseItem, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	res, err := h.cli.Raw().ImageHistory(ctx, id)
	return res.Items, err
}

func (h *LocalHost) RemoveImage(ctx context.Context, id string, force bool) ([]image.DeleteResponse, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return h.cli.RemoveImage(ctx, id, force)
}

func (h *LocalHost) PullImage(ctx context.Context, ref, registryAuth string) (io.ReadCloser, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return h.cli.PullImageWithAuth(ctx, ref, registryAuth)
}

func (h *LocalHost) PruneImages(ctx context.Context) (image.PruneReport, error) {
	if h.cli == nil || !h.cli.Connected() {
		return image.PruneReport{}, ErrNoDocker
	}
	return h.cli.PruneImages(ctx)
}

func (h *LocalHost) ListNetworks(ctx context.Context) ([]network.Inspect, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return h.cli.ListNetworks(ctx)
}

func (h *LocalHost) Topology(ctx context.Context) (topology.Graph, error) {
	if h.cli == nil || !h.cli.Connected() {
		return topology.Graph{}, ErrNoDocker
	}
	nets, err := h.cli.ListNetworks(ctx)
	if err != nil {
		return topology.Graph{}, err
	}
	containers, err := h.cli.ListContainers(ctx, true)
	if err != nil {
		return topology.Graph{}, err
	}
	return topology.Build(nets, containers), nil
}

func (h *LocalHost) InspectNetwork(ctx context.Context, id string) (network.Inspect, error) {
	if h.cli == nil || !h.cli.Connected() {
		return network.Inspect{}, ErrNoDocker
	}
	return h.cli.InspectNetwork(ctx, id)
}

func (h *LocalHost) InspectVolume(ctx context.Context, name string) (volume.Volume, error) {
	if h.cli == nil || !h.cli.Connected() {
		return volume.Volume{}, ErrNoDocker
	}
	return h.cli.InspectVolume(ctx, name)
}

func (h *LocalHost) CreateVolume(ctx context.Context, name, driver string, labels map[string]string) (volume.Volume, error) {
	if h.cli == nil || !h.cli.Connected() {
		return volume.Volume{}, ErrNoDocker
	}
	return h.cli.CreateVolume(ctx, name, driver, labels)
}

func (h *LocalHost) RemoveVolume(ctx context.Context, name string, force bool) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return h.cli.RemoveVolume(ctx, name, force)
}

func (h *LocalHost) PruneVolumes(ctx context.Context) (volume.PruneReport, error) {
	if h.cli == nil || !h.cli.Connected() {
		return volume.PruneReport{}, ErrNoDocker
	}
	return h.cli.PruneVolumes(ctx)
}

func (h *LocalHost) CreateNetwork(ctx context.Context, name, driver string, labels map[string]string) (network.CreateResponse, error) {
	if h.cli == nil || !h.cli.Connected() {
		return network.CreateResponse{}, ErrNoDocker
	}
	return h.cli.CreateNetwork(ctx, name, driver, labels)
}

func (h *LocalHost) RemoveNetwork(ctx context.Context, id string) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return h.cli.RemoveNetwork(ctx, id)
}

func (h *LocalHost) PruneNetworks(ctx context.Context) (network.PruneReport, error) {
	if h.cli == nil || !h.cli.Connected() {
		return network.PruneReport{}, ErrNoDocker
	}
	return h.cli.PruneNetworks(ctx)
}

// VolumeBrowseEntries lists a directory inside a local volume.
func (h *LocalHost) VolumeBrowseEntries(ctx context.Context, name, subpath string) ([]VolumeEntry, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	vol, err := h.cli.InspectVolume(ctx, name)
	if err != nil {
		return nil, err
	}
	mp, err := ExtractMountpoint(vol.Mountpoint)
	if err != nil {
		return nil, err
	}
	return BrowseVolumeOnHost(ctx, h.cli.Raw(), name, mp, subpath)
}

func (h *LocalHost) VolumeDownloadFile(ctx context.Context, name, subpath string) (io.ReadCloser, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	vol, err := h.cli.InspectVolume(ctx, name)
	if err != nil {
		return nil, err
	}
	mp, err := ExtractMountpoint(vol.Mountpoint)
	if err != nil {
		return nil, err
	}
	return OpenVolumeFileOnHost(ctx, h.cli.Raw(), name, mp, subpath)
}

func (h *LocalHost) VolumeReadFile(ctx context.Context, name, subpath string, maxBytes int64) (*VolumeFileResult, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	vol, err := h.cli.InspectVolume(ctx, name)
	if err != nil {
		return nil, err
	}
	mp, err := ExtractMountpoint(vol.Mountpoint)
	if err != nil {
		return nil, err
	}
	return ReadVolumeFileOnHost(ctx, h.cli.Raw(), name, mp, subpath, maxBytes)
}

// VolumeTar spawns a busybox helper against the docker socket and
// returns a tar.gz stream of the volume. FINDING-33 multi-host backup.
func (h *LocalHost) VolumeTar(ctx context.Context, name string) (io.ReadCloser, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return tarVolumeHelper(ctx, h.cli, name)
}

// ContainerExec runs cmd inside the container, collects stdout+stderr.
// Used by backup pre-hooks.
func (h *LocalHost) ContainerExec(ctx context.Context, containerID string, cmd []string) ([]byte, int, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, -1, ErrNoDocker
	}
	return execHelper(ctx, h.cli, containerID, cmd)
}

func (h *LocalHost) ContainerBrowseEntries(ctx context.Context, id, p string) ([]VolumeEntry, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return BrowseContainerDir(ctx, h.cli.Raw(), id, p)
}

func (h *LocalHost) ContainerReadFile(ctx context.Context, id, p string, maxBytes int64) (*VolumeFileResult, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	return ReadContainerFile(ctx, h.cli.Raw(), id, p, maxBytes)
}

func (h *LocalHost) ContainerDownloadFile(ctx context.Context, id, p string) (io.ReadCloser, string, int64, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, "", 0, ErrNoDocker
	}
	rdr, hdr, err := DownloadContainerFile(ctx, h.cli.Raw(), id, p)
	if err != nil {
		return nil, "", 0, err
	}
	return rdr, filepath.Base(p), hdr.Size, nil
}

func (h *LocalHost) ContainerWriteFile(ctx context.Context, id, p string, data []byte, mode int64) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return WriteContainerFile(ctx, h.cli.Raw(), id, p, data, mode)
}

func (h *LocalHost) ContainerDeleteFile(ctx context.Context, id, p string) error {
	if h.cli == nil || !h.cli.Connected() {
		return ErrNoDocker
	}
	return DeleteContainerFile(ctx, h.cli.Raw(), id, p)
}

func (h *LocalHost) ListVolumes(ctx context.Context) ([]any, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	vols, err := h.cli.ListVolumes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(vols))
	for _, v := range vols {
		out = append(out, v)
	}
	return out, nil
}

func (h *LocalHost) ScaleService(ctx context.Context, name, composeYAML, envContent, service string, replicas int) (*compose.ScaleResult, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	ctx = h.EngineContext(ctx)
	dir, cleanup, err := writeStagingDir(name, composeYAML, envContent)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	proj, _, err := h.loadStaged(ctx, dir, name, envContent)
	if err != nil {
		return nil, err
	}
	h.resolveInterrupted(ctx, name)
	end := beginOp(ctx, h.ops, h.ID(), name, stacks.OpScale)
	defer EndOnPanic(end)
	res, err := h.newComposeSvc().ScaleService(ctx, proj, service, replicas)
	end(err)
	return res, err
}

func (h *LocalHost) CheckScale(ctx context.Context, name, composeYAML, envContent, service string) (*compose.ScaleCheck, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	ctx = h.EngineContext(ctx)
	dir, cleanup, err := writeStagingDir(name, composeYAML, envContent)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	proj, _, err := h.loadStaged(ctx, dir, name, envContent)
	if err != nil {
		return nil, err
	}
	return h.newComposeSvc().CheckScale(ctx, proj, service)
}

// RollingReplace runs a rolling replacement of a service's replicas
// against this local host. Remote hosts don't implement this yet —
// the agent protocol gains a matching frame type in a follow-up slice.
// P.12.5b.
func (h *LocalHost) RollingReplace(ctx context.Context, name, composeYAML, envContent, service string, opts compose.RollingOptions) (*compose.RollingResult, error) {
	if h.cli == nil || !h.cli.Connected() {
		return nil, ErrNoDocker
	}
	ctx = h.EngineContext(ctx)
	dir, cleanup, err := writeStagingDir(name, composeYAML, envContent)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	proj, _, err := h.loadStaged(ctx, dir, name, envContent)
	if err != nil {
		return nil, err
	}
	h.resolveInterrupted(ctx, name)
	end := beginOp(ctx, h.ops, h.ID(), name, stacks.OpRollingUpdate)
	defer EndOnPanic(end)
	res, err := h.newComposeSvc().RollingReplace(ctx, proj, service, opts)
	end(err)
	return res, err
}

// SystemMetrics reads host-level CPU / memory / disk / uptime via the
// system package. On Linux it reads /proc and statfs; on other platforms
// (dev builds) the system package stub returns zero values so the
// dashboard still renders without crashing.
func (h *LocalHost) SystemMetrics(ctx context.Context) (system.Metrics, error) {
	return system.CollectWithMounts(ctx), nil
}

// DiskMounts returns this host's per-mount disk usage.
func (h *LocalHost) DiskMounts(ctx context.Context) ([]system.Mount, error) {
	return system.LocalMounts(ctx), nil
}

// silence unused import if volume isn't otherwise referenced
var _ = volume.Volume{}
