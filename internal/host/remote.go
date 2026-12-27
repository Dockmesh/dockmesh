package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/stackfiles"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/system"
	"github.com/dockmesh/dockmesh/internal/topology"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	dockersystem "github.com/moby/moby/api/types/system"
	"github.com/moby/moby/api/types/volume"
)

// LiveAgents resolves an agent id to its current session, or nil.
type LiveAgents interface {
	GetConnected(id string) *agents.ConnectedAgent
}

// RemoteHost proxies operations to a connected agent over its WebSocket
// using the request/response protocol in internal/agents. The session is
// looked up on every call, so a RemoteHost held across a reconnect talks
// to the new session instead of a dead one.
type RemoteHost struct {
	id     string
	name   string
	agents LiveAgents

	afterDeploy DeployHook
	auth        RegistryAuth
	stackFiles  StackFilesFunc

	onInterrupted InterruptedHook
	ops           OpRecorder
	engines       *EngineStore
}

// StackFilesFunc reads the files next to a stack's compose.yaml on the
// server, with the entries it left out.
type StackFilesFunc func(name string) (*stackfiles.Set, []stackfiles.Note, error)

// fileSet is the set to send with a deploy of name. An agent that predates
// stack files gets none; the report then counts what it misses.
func (h *RemoteHost) fileSet(name string) (*stackfiles.Set, *stackfiles.Report, error) {
	if h.stackFiles == nil {
		return nil, nil, nil
	}
	ag, err := h.live()
	if err != nil {
		return nil, nil, err
	}
	set, skipped, err := h.stackFiles(name)
	if !ag.Hello.Has(agents.CapStackFiles) {
		var tl *stackfiles.TooLargeError
		switch {
		case errors.As(err, &tl):
			return nil, &stackfiles.Report{NotSent: tl.Entries}, nil
		case err != nil:
			slog.Warn("read stack files", "stack", name, "err", err)
			return nil, nil, nil
		case set.Count() == 0:
			return nil, nil, nil
		}
		return nil, &stackfiles.Report{NotSent: set.Count()}, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("stack files: %w", err)
	}
	return set, &stackfiles.Report{Skipped: skipped}, nil
}

// registryAuth is the credentials for the images of a compose payload,
// nil when there are none.
func (h *RemoteHost) registryAuth(ctx context.Context, name, composeYAML, envContent string) map[string]string {
	if h.auth == nil {
		return nil
	}
	images := compose.ImagesOf(composeYAML, envContent, compose.EnvReadingFor(ctx, name))
	if len(images) == 0 {
		return nil
	}
	auth, err := h.auth.AuthForImages(ctx, h.id, images)
	if err != nil {
		slog.Warn("registry auth for agent", "stack", name, "host", h.id, "err", err)
		return nil
	}
	return auth
}

func NewRemote(id, name string, live LiveAgents) *RemoteHost {
	return &RemoteHost{id: id, name: name, agents: live}
}

func (h *RemoteHost) live() (*agents.ConnectedAgent, error) {
	if h.agents == nil {
		return nil, ErrAgentOffline
	}
	if ag := h.agents.GetConnected(h.id); ag != nil {
		return ag, nil
	}
	return nil, ErrAgentOffline
}

// setupChecker is implemented by the agents service.
type setupChecker interface {
	SetupError(ctx context.Context, id string) error
}

// SetupChecker is a host that can refuse work while it waits for setup.
type SetupChecker interface {
	SetupError(ctx context.Context) error
}

// SetupError refuses work for a host that waits for setup; see
// agents.WaitingForSetupError.
func (h *RemoteHost) SetupError(ctx context.Context) error {
	sc, ok := h.agents.(setupChecker)
	if !ok {
		return nil
	}
	if err := sc.SetupError(ctx, h.id); err != nil && !errors.Is(err, agents.ErrNotFound) {
		return err
	}
	return nil
}

func (h *RemoteHost) ID() string   { return h.id }
func (h *RemoteHost) Name() string { return h.name }

func (h *RemoteHost) request(ctx context.Context, frameType string, payload any) (json.RawMessage, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	env, err := ag.Request(ctx, agents.Frame{Type: frameType, Payload: raw})
	if err != nil {
		return nil, err
	}
	return env.Data, nil
}

func (h *RemoteHost) ListContainers(ctx context.Context, all bool) ([]container.Summary, error) {
	data, err := h.request(ctx, agents.FrameReqContainerList, agents.ContainerListReq{All: all})
	if err != nil {
		return nil, err
	}
	var out []container.Summary
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode containers: %w", err)
	}
	if out == nil {
		out = []container.Summary{}
	}
	return out, nil
}

func (h *RemoteHost) InspectContainer(ctx context.Context, id string) (container.InspectResponse, error) {
	data, err := h.request(ctx, agents.FrameReqContainerInspect, agents.ContainerIDReq{ID: id})
	if err != nil {
		return container.InspectResponse{}, err
	}
	var out container.InspectResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return container.InspectResponse{}, fmt.Errorf("decode inspect: %w", err)
	}
	return out, nil
}

func (h *RemoteHost) StartContainer(ctx context.Context, id string) error {
	_, err := h.request(ctx, agents.FrameReqContainerStart, agents.ContainerIDReq{ID: id})
	return err
}

func (h *RemoteHost) StopContainer(ctx context.Context, id string) error {
	_, err := h.request(ctx, agents.FrameReqContainerStop, agents.ContainerIDReq{ID: id})
	return err
}

func (h *RemoteHost) RestartContainer(ctx context.Context, id string) error {
	if err := refuseTaskRestart(ctx, h, id); err != nil {
		return err
	}
	_, err := h.request(ctx, agents.FrameReqContainerRestart, agents.ContainerIDReq{ID: id})
	return err
}

func (h *RemoteHost) RemoveContainer(ctx context.Context, id string, force bool) error {
	_, err := h.request(ctx, agents.FrameReqContainerRemove, agents.ContainerIDReq{ID: id, Force: force})
	return err
}

func (h *RemoteHost) PauseContainer(ctx context.Context, id string) error {
	_, err := h.request(ctx, agents.FrameReqContainerPause, agents.ContainerIDReq{ID: id})
	return err
}

func (h *RemoteHost) UnpauseContainer(ctx context.Context, id string) error {
	_, err := h.request(ctx, agents.FrameReqContainerUnpause, agents.ContainerIDReq{ID: id})
	return err
}

func (h *RemoteHost) KillContainer(ctx context.Context, id, signal string) error {
	_, err := h.request(ctx, agents.FrameReqContainerKill, agents.ContainerKillReq{ID: id, Signal: signal})
	return err
}

func (h *RemoteHost) ContainerLogs(ctx context.Context, id, tail string, follow bool) (io.ReadCloser, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	stream, err := ag.OpenStream(ctx, "logs", id, map[string]any{
		"tail":   tail,
		"follow": follow,
	})
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (h *RemoteHost) ContainerStats(ctx context.Context, id string) (io.ReadCloser, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	return ag.OpenStream(ctx, "stats", id, nil)
}

func (h *RemoteHost) StartExec(ctx context.Context, id string, cmd []string) (ExecSession, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	stream, err := ag.OpenStream(ctx, "exec", id, map[string]any{
		"cmd": cmd,
		// Sensible TTY defaults; the browser sends a resize as soon as it
		// has measured xterm.fit so this rarely shows.
		"cols": 80,
		"rows": 24,
	})
	if err != nil {
		return nil, err
	}
	// A stdin write waiting for credit only ends when the stream does, so
	// the caller's cancel has to close it.
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() }) //nolint:contextcheck // runs after ctx is done
	return &remoteExecSession{stream: stream, stop: stop}, nil
}

// remoteExecSession adapts an agent stream to the ExecSession interface.
// Reads pull from the stream's incoming buffer (stdout). Writes push
// stream.data frames in the server → agent direction (stdin). Resize
// uses an out-of-band stream.control frame.
type remoteExecSession struct {
	stream *agents.Stream
	stop   func() bool
}

func (s *remoteExecSession) Read(p []byte) (int, error) { return s.stream.Read(p) }
func (s *remoteExecSession) Write(p []byte) (int, error) {
	if err := s.stream.WriteFrame(p); err != nil {
		return 0, err
	}
	return len(p), nil
}
func (s *remoteExecSession) Resize(rows, cols uint) error {
	return s.stream.WriteControl("resize", map[string]any{"cols": cols, "rows": rows})
}
func (s *remoteExecSession) Close() error {
	s.stop()
	return s.stream.Close()
}

// -----------------------------------------------------------------------------
// Stack operations
// -----------------------------------------------------------------------------

func (h *RemoteHost) DeployStack(ctx context.Context, name, composeYAML, envContent string) (*compose.DeployResult, error) {
	if err := h.SetupError(ctx); err != nil {
		return nil, err
	}
	referenced, err := h.referencedFiles(ctx, name, composeYAML, envContent)
	if err != nil {
		return nil, err
	}
	if err := h.checkReservedLabels(composeYAML); err != nil {
		return nil, err
	}
	files, fileReport, err := h.fileSet(name)
	if err != nil {
		return nil, err
	}
	req := agents.StackDeployReq{
		Name:         name,
		Compose:      composeYAML,
		Env:          envContent,
		Auth:         h.registryAuth(ctx, name, composeYAML, envContent),
		ForcePull:    compose.ForcePullRequested(ctx),
		Engine:       h.engine(),
		Recreate:     compose.RecreateRequested(ctx),
		Files:        files,
		EnvReading:   string(compose.EnvReadingFor(ctx, name)),
		KeepReplicas: compose.KeepsReplicas(ctx, name),
		Referenced:   referenced,
	}
	if err := fitsFrame(req); err != nil {
		return nil, err
	}
	h.resolveInterrupted(ctx, name)
	if err := h.noteAdoption(ctx, name); err != nil {
		return nil, err
	}
	end := beginOp(ctx, h.ops, h.ID(), name, stacks.OpDeploy)
	defer EndOnPanic(end)
	data, err := h.request(ctx, agents.FrameReqStackDeploy, req)
	end(err)
	if err != nil {
		return nil, err
	}
	var out compose.DeployResult
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode deploy result: %w", err)
	}
	out.StackFiles = mergeFileReports(out.StackFiles, fileReport)
	if ag, err := h.live(); err == nil && !ag.Hello.Has(agents.CapComposeDependsOn) {
		out.ComposeWarnings = outdatedAgentWarnings(ctx, name, composeYAML, envContent)
	}
	out.ComposeWarnings = append(out.ComposeWarnings, h.outdatedEnvWarnings(ctx, name, composeYAML, envContent)...)
	if h.afterDeploy != nil {
		h.afterDeploy(ctx, h.id, name, &out)
	}
	return &out, nil
}

// fitsFrame refuses a deploy request larger than one agent frame: the agent
// would drop the whole connection on it, failing every request in flight.
func fitsFrame(req agents.StackDeployReq) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if len(b) > agents.MaxFrameBytes-64<<10 {
		return fmt.Errorf("%w: compose.yaml, the environment and the stack folder's files are about %d MiB together, more than one deploy carries to an agent (%d MiB)",
			compose.ErrComposeFileRef, len(b)>>20, agents.MaxFrameBytes>>20)
	}
	return nil
}

// maxReferencedBytes bounds the referenced files sent with one request;
// they share the frame with the stack folder's file set.
const maxReferencedBytes = 2 << 20

// referencedFiles are the files besides compose.yaml and .env that the
// server read and checked for this request (ctx), to send to the agent. An
// agent that can't stage them refuses the stack, since its copy holds only
// compose.yaml and .env.
func (h *RemoteHost) referencedFiles(ctx context.Context, name, composeYAML, envContent string) (map[string][]byte, error) {
	// The agent would only say that its copy lacks a file.
	if compose.HasMissingFile(ctx) {
		if _, err := LoadComposeText(WithEngine(ctx, h), name, composeYAML, envContent); compose.IsMissingFile(err) {
			return nil, err
		}
	}
	files := compose.StackFilesOf(ctx)
	if len(files) == 0 {
		return nil, nil
	}
	names := strings.Join(slices.Sorted(maps.Keys(files)), ", ")
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	if !ag.Hello.Has(agents.CapReferencedFiles) {
		return nil, fmt.Errorf("%w: %s: this agent is too old for env_file, include, extends and label_file of other files than .env; "+
			"update the agent, or move the content into compose.yaml and the stack's environment", compose.ErrComposeFileRef, names)
	}
	total := 0
	for _, b := range files {
		total += len(b)
	}
	if total > maxReferencedBytes {
		return nil, fmt.Errorf("%w: %s: the files compose.yaml reads are larger than %d MiB together, too large for an agent host",
			compose.ErrComposeFileRef, names, maxReferencedBytes>>20)
	}
	return files, nil
}

// noteAdoption records a stack whose deploy will take over classic
// containers, before the agent starts: a deploy that fails halfway would
// otherwise leave no trace of it, and the next one would scale the stack
// to the file's numbers.
func (h *RemoteHost) noteAdoption(ctx context.Context, name string) error {
	if h.engine() == "" {
		return nil
	}
	cs, err := h.ListContainers(ctx, true)
	if err != nil {
		return err
	}
	if !compose.HasClassicContainers(cs, name) {
		return nil
	}
	if err := compose.NoteAdopted(name); err != nil {
		return fmt.Errorf("record the adoption of %s: %w", name, err)
	}
	return nil
}

// mergeFileReports adds what the server left out to the agent's report.
func mergeFileReports(agent, server *stackfiles.Report) *stackfiles.Report {
	if server == nil {
		return agent
	}
	if agent == nil {
		if server.NotSent == 0 && len(server.Skipped) == 0 {
			return nil
		}
		return server
	}
	agent.Skipped = append(agent.Skipped, server.Skipped...)
	return agent
}

// outdatedAgentWarnings are the compose warnings of a deploy by an agent
// that doesn't report them itself and has no depends_on.
func outdatedAgentWarnings(ctx context.Context, name, composeYAML, envContent string) []compose.KeyWarning {
	proj, err := LoadComposeText(ctx, name, composeYAML, envContent)
	if err != nil {
		slog.Warn("compose warnings for outdated agent", "stack", name, "err", err)
		return nil
	}
	return append(compose.OutdatedAgentWarnings(proj), compose.ComposeWarnings(proj, compose.EngineClassic)...)
}

// outdatedEnvWarnings are the warnings about the environment an agent older
// than CapReferencedFiles gave the stack: it reads .env the legacy way and
// hands the global variables to env_file: .env too.
func (h *RemoteHost) outdatedEnvWarnings(ctx context.Context, name, composeYAML, envContent string) []compose.KeyWarning {
	ag, err := h.live()
	if err != nil || ag.Hello.Has(agents.CapReferencedFiles) {
		return nil
	}
	return compose.OutdatedAgentEnvWarnings(composeYAML, envContent, compose.EnvReadingFor(ctx, name))
}

func (h *RemoteHost) StopStack(ctx context.Context, name string) error {
	if _, err := h.request(ctx, agents.FrameReqStackStop, agents.StackStopReq{Name: name, Engine: h.engine()}); err != nil {
		return err
	}
	clearOps(ctx, h.ops, h.ID(), name)
	return nil
}

func (h *RemoteHost) StackStatus(ctx context.Context, name string) ([]compose.StatusEntry, error) {
	data, err := h.request(ctx, agents.FrameReqStackStatus, agents.StackNameReq{Name: name})
	if err != nil {
		return nil, err
	}
	var out []compose.StatusEntry
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode status: %w", err)
	}
	if out == nil {
		out = []compose.StatusEntry{}
	}
	return out, nil
}

func (h *RemoteHost) ListImages(ctx context.Context, all bool) ([]image.Summary, error) {
	data, err := h.request(ctx, agents.FrameReqImageList, map[string]bool{"all": all})
	if err != nil {
		return nil, err
	}
	var out []image.Summary
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode images: %w", err)
	}
	if out == nil {
		out = []image.Summary{}
	}
	return out, nil
}

// InspectImage asks the agent for one image's full ImageInspect record.
// Same shape as Docker SDK's ImageInspect on the local daemon,
// just round-tripped over the agent WebSocket. Returns the docker
// "no such image" error verbatim when missing so the handler can map
// to 404.
func (h *RemoteHost) InspectImage(ctx context.Context, id string) (image.InspectResponse, error) {
	data, err := h.request(ctx, agents.FrameReqImageInspect, agents.ResourceIDReq{ID: id})
	if err != nil {
		return image.InspectResponse{}, err
	}
	var out image.InspectResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return image.InspectResponse{}, fmt.Errorf("decode image inspect: %w", err)
	}
	return out, nil
}

// ErrAgentNoImageHistory is returned for an agent older than the
// req.images.history frame.
var ErrAgentNoImageHistory = errors.New("the agent on this host is too old to show image history; update it from the Hosts page")

// ImageHistory asks the agent for an image's layer history.
func (h *RemoteHost) ImageHistory(ctx context.Context, id string) ([]image.HistoryResponseItem, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	if !ag.Hello.Has(agents.CapImageHistory) {
		return nil, ErrAgentNoImageHistory
	}
	data, err := h.request(ctx, agents.FrameReqImageHistory, agents.ResourceIDReq{ID: id})
	if err != nil {
		return nil, err
	}
	var out []image.HistoryResponseItem
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode image history: %w", err)
	}
	return out, nil
}

// ErrAgentNoTopology is returned for an agent older than the
// req.networks.topology frame.
var ErrAgentNoTopology = errors.New("the agent on this host is too old to show the topology; update it from the Hosts page")

// Topology asks the agent for its host's network graph.
func (h *RemoteHost) Topology(ctx context.Context) (topology.Graph, error) {
	ag, err := h.live()
	if err != nil {
		return topology.Graph{}, err
	}
	if !ag.Hello.Has(agents.CapNetworkTopology) {
		return topology.Graph{}, ErrAgentNoTopology
	}
	data, err := h.request(ctx, agents.FrameReqNetworkTopology, nil)
	if err != nil {
		return topology.Graph{}, err
	}
	var out topology.Graph
	if err := json.Unmarshal(data, &out); err != nil {
		return topology.Graph{}, fmt.Errorf("decode topology: %w", err)
	}
	return out.Normalize(), nil
}

func (h *RemoteHost) ListNetworks(ctx context.Context) ([]network.Inspect, error) {
	data, err := h.request(ctx, agents.FrameReqNetworkList, nil)
	if err != nil {
		return nil, err
	}
	var out []network.Inspect
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode networks: %w", err)
	}
	if out == nil {
		out = []network.Inspect{}
	}
	return out, nil
}

func (h *RemoteHost) ListVolumes(ctx context.Context) ([]any, error) {
	data, err := h.request(ctx, agents.FrameReqVolumeList, nil)
	if err != nil {
		return nil, err
	}
	var out []any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode volumes: %w", err)
	}
	if out == nil {
		out = []any{}
	}
	return out, nil
}

// SystemMetrics asks the agent to read its own /proc + statfs and return
// a Metrics snapshot. Empty payload. The agent handler mirrors the local
// path — it calls system.Collect() on its own host and ships the result.
// Used by the dashboard's all-mode System Health panel.
func (h *RemoteHost) SystemMetrics(ctx context.Context) (system.Metrics, error) {
	data, err := h.request(ctx, agents.FrameReqSystemMetrics, nil)
	if err != nil {
		return system.Metrics{}, err
	}
	var out system.Metrics
	if err := json.Unmarshal(data, &out); err != nil {
		return system.Metrics{}, fmt.Errorf("decode system metrics: %w", err)
	}
	mounts, err := h.DiskMounts(ctx)
	if errors.Is(err, ErrMountsUnsupported) {
		out.MountsUnsupported = true
		return out, nil
	}
	if err != nil {
		slog.Warn("agent disk mounts", "host", h.name, "err", err)
		return out, nil
	}
	return system.ApplyMounts(out, mounts), nil
}

// DiskMounts returns the agent's per-mount disk usage.
func (h *RemoteHost) DiskMounts(ctx context.Context) ([]system.Mount, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	if !ag.Hello.Has(agents.CapDiskMounts) {
		return nil, ErrMountsUnsupported
	}
	data, err := h.request(ctx, agents.FrameReqSystemDisks, nil)
	if err != nil {
		return nil, err
	}
	var out []system.Mount
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode disk mounts: %w", err)
	}
	return out, nil
}

func (h *RemoteHost) InspectNetwork(ctx context.Context, id string) (network.Inspect, error) {
	data, err := h.request(ctx, agents.FrameReqNetworkInspect, agents.ResourceIDReq{ID: id})
	if err != nil {
		return network.Inspect{}, err
	}
	var out network.Inspect
	if err := json.Unmarshal(data, &out); err != nil {
		return network.Inspect{}, fmt.Errorf("decode network inspect: %w", err)
	}
	return out, nil
}

func (h *RemoteHost) InspectVolume(ctx context.Context, name string) (volume.Volume, error) {
	data, err := h.request(ctx, agents.FrameReqVolumeInspect, agents.ResourceIDReq{ID: name})
	if err != nil {
		return volume.Volume{}, err
	}
	var out volume.Volume
	if err := json.Unmarshal(data, &out); err != nil {
		return volume.Volume{}, fmt.Errorf("decode volume inspect: %w", err)
	}
	return out, nil
}

// ErrAgentNoVolumeManage is returned for volume create and remove on an
// agent that predates those frames.
var ErrAgentNoVolumeManage = errors.New("the agent on this host is too old to create or remove volumes; update it from the Hosts page")

func (h *RemoteHost) volumeManage(ctx context.Context, frameType string, req any) ([]byte, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	if !ag.Hello.Has(agents.CapVolumeManage) {
		return nil, ErrAgentNoVolumeManage
	}
	return h.request(ctx, frameType, req)
}

func (h *RemoteHost) CreateVolume(ctx context.Context, name, driver string, labels map[string]string) (volume.Volume, error) {
	data, err := h.volumeManage(ctx, agents.FrameReqVolumeCreate, agents.VolumeCreateReq{Name: name, Driver: driver, Labels: labels})
	if err != nil {
		return volume.Volume{}, err
	}
	var out volume.Volume
	if err := json.Unmarshal(data, &out); err != nil {
		return volume.Volume{}, fmt.Errorf("decode volume create: %w", err)
	}
	return out, nil
}

func (h *RemoteHost) RemoveVolume(ctx context.Context, name string, force bool) error {
	_, err := h.volumeManage(ctx, agents.FrameReqVolumeRemove, agents.VolumeRemoveReq{Name: name, Force: force})
	return err
}

// ErrAgentNoResourceManage is returned for volume prune and network
// create, remove and prune on an agent that predates those frames.
var ErrAgentNoResourceManage = errors.New("the agent on this host is too old to prune volumes or manage networks; update it from the Hosts page")

func (h *RemoteHost) resourceManage(ctx context.Context, frameType string, req any) ([]byte, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	if !ag.Hello.Has(agents.CapResourceManage) {
		return nil, ErrAgentNoResourceManage
	}
	return h.request(ctx, frameType, req)
}

func (h *RemoteHost) PruneVolumes(ctx context.Context) (volume.PruneReport, error) {
	data, err := h.resourceManage(ctx, agents.FrameReqVolumePrune, nil)
	if err != nil {
		return volume.PruneReport{}, err
	}
	var out volume.PruneReport
	if err := json.Unmarshal(data, &out); err != nil {
		return volume.PruneReport{}, fmt.Errorf("decode volume prune: %w", err)
	}
	return out, nil
}

func (h *RemoteHost) CreateNetwork(ctx context.Context, name, driver string, labels map[string]string) (network.CreateResponse, error) {
	data, err := h.resourceManage(ctx, agents.FrameReqNetworkCreate, agents.NetworkCreateReq{Name: name, Driver: driver, Labels: labels})
	if err != nil {
		return network.CreateResponse{}, err
	}
	var out network.CreateResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return network.CreateResponse{}, fmt.Errorf("decode network create: %w", err)
	}
	return out, nil
}

func (h *RemoteHost) RemoveNetwork(ctx context.Context, id string) error {
	_, err := h.resourceManage(ctx, agents.FrameReqNetworkRemove, agents.ResourceIDReq{ID: id})
	return err
}

func (h *RemoteHost) PruneNetworks(ctx context.Context) (network.PruneReport, error) {
	data, err := h.resourceManage(ctx, agents.FrameReqNetworkPrune, nil)
	if err != nil {
		return network.PruneReport{}, err
	}
	var out network.PruneReport
	if err := json.Unmarshal(data, &out); err != nil {
		return network.PruneReport{}, fmt.Errorf("decode network prune: %w", err)
	}
	return out, nil
}

// VolumeBrowseEntries / VolumeReadFile proxy to the agent via the
// browse frames. The agent runs the same BrowseVolumeOnHost /
// ReadVolumeFileOnHost helpers against its own docker daemon.
func (h *RemoteHost) VolumeBrowseEntries(ctx context.Context, name, subpath string) ([]VolumeEntry, error) {
	data, err := h.request(ctx, agents.FrameReqVolumeBrowse, agents.VolumeBrowseReq{Volume: name, SubPath: subpath})
	if err != nil {
		return nil, agentBrowseError(err)
	}
	var out []VolumeEntry
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode volume browse: %w", err)
	}
	return out, nil
}

// VolumeTar opens a volume_export stream on the remote agent and
// returns an io.ReadCloser of the tar.gz bytes.
// The agent ships raw docker hijack bytes (with 8-byte mux headers)
// so we wrap the stream in a demuxer to recover stdout-only content.
func (h *RemoteHost) VolumeTar(ctx context.Context, name string) (io.ReadCloser, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	if err := docker.CheckVolumeName(name); err != nil {
		return nil, err
	}
	if err := requireRemoteVolume(ctx, h, name); err != nil {
		return nil, err
	}
	s, err := ag.OpenStream(ctx, "volume_export", "", map[string]any{"volume": name})
	if err != nil {
		return nil, fmt.Errorf("open volume_export stream: %w", err)
	}
	return &dockerMuxStripper{src: s}, nil
}

// ErrAgentTooOld matches the error VolumeImport returns when the agent
// can't take a volume restore; both modes need flow control, which agents
// have since 0.5.0.
var ErrAgentTooOld = errors.New("the agent on this host is too old to restore volumes")

type agentTooOldError struct{ mode string }

func (e agentTooOldError) Error() string {
	return "a " + e.mode + " restore needs agent 0.5.0 or newer on this host; update the agent from the Hosts page"
}

func (agentTooOldError) Is(target error) bool { return target == ErrAgentTooOld }

// VolumeImport streams a tar.gz archive into the named volume on the
// agent's host. replace swaps the volume's contents for the archive's
// once it extracted completely, needing needBytes of free space; only
// agents that extract into a staging directory take it. Returns tar's
// result.
//
//nolint:contextcheck // stream writes have no ctx; the AfterFunc below closes the stream when ctx ends
func (h *RemoteHost) VolumeImport(ctx context.Context, name string, src io.Reader, replace bool, needBytes int64) error {
	ag, err := h.live()
	if err != nil {
		return err
	}
	// Without flow control the agent drops input that arrives faster than
	// tar reads it; an older agent's replace empties the volume before
	// any data arrives.
	if !ag.Hello.Has(agents.CapStreamCredit) || (replace && !ag.Hello.Has(agents.CapVolumeStaged)) {
		mode := "merge"
		if replace {
			mode = "replace"
		}
		return agentTooOldError{mode: mode}
	}
	if err := docker.CheckVolumeName(name); err != nil {
		return err
	}
	s, err := ag.OpenStream(ctx, "volume_import", "", map[string]any{"volume": name, "replace": replace, "need_bytes": needBytes})
	if err != nil {
		return fmt.Errorf("open volume_import stream: %w", err)
	}
	defer s.Close()
	// A write waiting for credit only ends when the stream does.
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	stall := time.AfterFunc(importStall, func() { _ = s.Close() })
	defer stall.Stop()

	buf := make([]byte, 32*1024)
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if err := s.WriteFrame(append([]byte(nil), buf[:n]...)); err != nil {
				return fmt.Errorf("send archive: %w", err)
			}
			// An agent that stops taking data fails the restore instead
			// of holding it open forever.
			stall.Reset(importStall)
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return fmt.Errorf("read archive: %w", rerr)
		}
	}
	stall.Stop()
	if err := s.CloseWrite(); err != nil {
		return fmt.Errorf("finish upload: %w", err)
	}
	// The agent closes the stream once tar has exited; its error, if
	// any, is what Read returns.
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, s)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("volume import on agent: %w", err)
		}
		return nil
	case <-time.After(importStall):
		return errors.New("volume import on agent: no result from tar")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// importStall bounds how long a volume import may make no progress.
const importStall = 5 * time.Minute

// dockerMuxStripper demuxes docker's attach-stream format: repeating
//
//	[stream_id(1), 0, 0, 0, size(4 BE)] + <size bytes>
//
// across arbitrary chunk boundaries. Only stream_id=1 (stdout) is
// forwarded; stderr (stream_id=2) is discarded. Used by RemoteHost
// backup path.
type dockerMuxStripper struct {
	src       io.ReadCloser
	remaining int  // bytes remaining in the current frame payload
	skipping  bool // true when the current frame is stderr — drop
	hdrBuf    [8]byte
	hdrFill   int
	leftover  []byte
}

func (d *dockerMuxStripper) Read(p []byte) (int, error) {
	if len(d.leftover) > 0 {
		n := copy(p, d.leftover)
		d.leftover = d.leftover[n:]
		return n, nil
	}
	// Need to read next header
	if d.remaining == 0 {
		for d.hdrFill < 8 {
			n, err := d.src.Read(d.hdrBuf[d.hdrFill:])
			d.hdrFill += n
			if err != nil {
				if d.hdrFill == 0 {
					return 0, err
				}
				return 0, io.ErrUnexpectedEOF
			}
		}
		streamID := d.hdrBuf[0]
		size := int(d.hdrBuf[4])<<24 | int(d.hdrBuf[5])<<16 | int(d.hdrBuf[6])<<8 | int(d.hdrBuf[7])
		d.remaining = size
		d.skipping = streamID != 1
		d.hdrFill = 0
		if size == 0 {
			return d.Read(p)
		}
	}
	// Read up to min(remaining, len(p))
	toRead := d.remaining
	if toRead > len(p) {
		toRead = len(p)
	}
	n, err := d.src.Read(p[:toRead])
	d.remaining -= n
	if d.skipping {
		// discard; recurse for stdout bytes
		if err != nil {
			return 0, err
		}
		return d.Read(p)
	}
	return n, err
}

func (d *dockerMuxStripper) Close() error {
	return d.src.Close()
}

// ContainerExec runs a command in the remote container and blocks until
// it exits. Used by backup pre-hooks.
func (h *RemoteHost) ContainerExec(ctx context.Context, containerID string, cmd []string) ([]byte, int, error) {
	data, err := h.request(ctx, agents.FrameReqContainerExecRun,
		agents.ContainerExecRunReq{Container: containerID, Cmd: cmd, MaxOutputBytes: 1 << 20})
	if err != nil {
		return nil, -1, err
	}
	var res agents.ContainerExecRunRes
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, -1, err
	}
	return res.Stdout, res.ExitCode, nil
}

func (h *RemoteHost) VolumeReadFile(ctx context.Context, name, subpath string, maxBytes int64) (*VolumeFileResult, error) {
	data, err := h.request(ctx, agents.FrameReqVolumeBrowseFile,
		agents.VolumeBrowseReq{Volume: name, SubPath: subpath, MaxBytes: maxBytes})
	if err != nil {
		return nil, agentBrowseError(err)
	}
	var out VolumeFileResult
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode volume browse file: %w", err)
	}
	return &out, nil
}

// ErrAgentNoVolumeDownload is returned for a volume file download on an
// agent that predates the "volume_file" stream kind.
var ErrAgentNoVolumeDownload = errors.New("the agent on this host is too old to download volume files; update it from the Hosts page")

func (h *RemoteHost) VolumeDownloadFile(ctx context.Context, name, subpath string) (io.ReadCloser, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	if !ag.Hello.Has(agents.CapVolumeFileDownload) {
		return nil, ErrAgentNoVolumeDownload
	}
	s, err := ag.OpenStream(ctx, "volume_file", "", map[string]any{"volume": name, "path": subpath})
	if err != nil {
		return nil, fmt.Errorf("open volume_file stream: %w", err)
	}
	return &browseErrReader{ReadCloser: s}, nil
}

// browseErrReader maps the agent's stream error back to the browse
// sentinels, so a refused path answers the same status as on the server.
type browseErrReader struct{ io.ReadCloser }

func (r *browseErrReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = agentBrowseError(err)
	}
	return n, err
}

// agentError keeps the agent's message but matches the sentinel it
// carried, so errors.Is works across the wire.
type agentError struct {
	err  error
	kind error
}

func (e *agentError) Error() string   { return e.err.Error() }
func (e *agentError) Unwrap() []error { return []error{e.kind, e.err} }

// agentBrowseError recovers the browse sentinels from the plain-text
// error an agent returns. Matching on the message works with every agent
// version, since all of them send err.Error() of the same sentinels.
func agentBrowseError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, kind := range []error{
		ErrVolumePathEscape,
		ErrVolumePathTooLong,
		ErrVolumeNotDir,
		ErrVolumeNotFile,
		ErrVolumeMountpointMissing,
		ErrContainerPathInvalid,
		ErrContainerNotDir,
		ErrContainerNotFile,
		ErrContainerPathDenied,
		ErrContainerSymlink,
		ErrContainerFileTooLarge,
		ErrContainerDirTooLarge,
		ErrContainerNoRm,
		ErrContainerModeInvalid,
		ErrContainerFilesRefused,
		ErrContainerMountBelow,
	} {
		if strings.Contains(msg, kind.Error()) {
			return &agentError{err: err, kind: kind}
		}
	}
	if strings.Contains(msg, fs.ErrNotExist.Error()) || strings.Contains(msg, "no such file or directory") {
		return &agentError{err: err, kind: fs.ErrNotExist}
	}
	return err
}

func (h *RemoteHost) RemoveImage(ctx context.Context, id string, force bool) ([]image.DeleteResponse, error) {
	data, err := h.request(ctx, agents.FrameReqImageRemove, agents.ImageRemoveReq{ID: id, Force: force})
	if err != nil {
		return nil, err
	}
	var out []image.DeleteResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode image remove: %w", err)
	}
	return out, nil
}

func (h *RemoteHost) PruneImages(ctx context.Context) (image.PruneReport, error) {
	data, err := h.request(ctx, agents.FrameReqImagePrune, nil)
	if err != nil {
		return image.PruneReport{}, err
	}
	var out image.PruneReport
	if err := json.Unmarshal(data, &out); err != nil {
		return image.PruneReport{}, fmt.Errorf("decode image prune: %w", err)
	}
	return out, nil
}

// ErrAgentNoImageTransfer is returned for an image pull or scan on an
// agent that predates the image stream kinds.
var ErrAgentNoImageTransfer = errors.New("the agent on this host is too old to pull or scan images; update it from the Hosts page")

// imageStream opens one of the image stream kinds. The stream ends with
// ctx, as a blocked Read doesn't notice a cancelled request by itself.
func (h *RemoteHost) imageStream(ctx context.Context, kind string, params map[string]any) (io.ReadCloser, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	if !ag.Hello.Has(agents.CapImageTransfer) {
		return nil, ErrAgentNoImageTransfer
	}
	s, err := ag.OpenStream(ctx, kind, "", params)
	if err != nil {
		return nil, fmt.Errorf("open %s stream: %w", kind, err)
	}
	context.AfterFunc(ctx, func() { _ = s.Close() }) //nolint:contextcheck // ctx is already over when this runs
	return s, nil
}

// PullImage pulls on the agent's daemon. The credential travels with this
// one request and the agent doesn't keep it.
func (h *RemoteHost) PullImage(ctx context.Context, ref, registryAuth string) (io.ReadCloser, error) {
	return h.imageStream(ctx, "image_pull", map[string]any{"image": ref, "registry_auth": registryAuth})
}

// ExportImage streams the image as a `docker save` archive from the agent.
func (h *RemoteHost) ExportImage(ctx context.Context, ref string) (io.ReadCloser, error) {
	return h.imageStream(ctx, "image_export", map[string]any{"image": ref})
}

func (h *RemoteHost) ScaleService(ctx context.Context, name, composeYAML, envContent, service string, replicas int) (*compose.ScaleResult, error) {
	if err := h.SetupError(ctx); err != nil {
		return nil, err
	}
	referenced, err := h.referencedFiles(ctx, name, composeYAML, envContent)
	if err != nil {
		return nil, err
	}
	if err := h.checkReservedLabels(composeYAML); err != nil {
		return nil, err
	}
	if err := stacks.AcceptConfirmed(ctx, name); err != nil {
		return nil, err
	}
	h.resolveInterrupted(ctx, name)
	end := beginOp(ctx, h.ops, h.ID(), name, stacks.OpScale)
	defer EndOnPanic(end)
	data, err := h.request(ctx, agents.FrameReqStackScale, agents.StackScaleReq{
		Name: name, Compose: composeYAML, Env: envContent,
		Service: service, Replicas: replicas, Engine: h.engine(),
		Auth:       h.registryAuth(ctx, name, composeYAML, envContent),
		EnvReading: string(compose.EnvReadingFor(ctx, name)),
		Referenced: referenced,
	})
	end(err)
	if err != nil {
		return nil, err
	}
	var out compose.ScaleResult
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode scale result: %w", err)
	}
	return &out, nil
}

func (h *RemoteHost) CheckScale(ctx context.Context, name, composeYAML, envContent, service string) (*compose.ScaleCheck, error) {
	if err := h.SetupError(ctx); err != nil {
		return nil, err
	}
	referenced, err := h.referencedFiles(ctx, name, composeYAML, envContent)
	if err != nil {
		return nil, err
	}
	if err := h.checkReservedLabels(composeYAML); err != nil {
		return nil, err
	}
	data, err := h.request(ctx, agents.FrameReqStackCheckScale, agents.StackCheckScaleReq{
		Name: name, Compose: composeYAML, Env: envContent, Service: service, Engine: h.engine(),
		Auth:       h.registryAuth(ctx, name, composeYAML, envContent),
		EnvReading: string(compose.EnvReadingFor(ctx, name)),
		Referenced: referenced,
	})
	if err != nil {
		return nil, err
	}
	var out compose.ScaleCheck
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode check scale: %w", err)
	}
	return &out, nil
}

// RollingReplace is not yet implemented on remote hosts — the agent
// protocol does not carry a rolling-update frame type. Callers get a
// clear error so the HTTP handler can surface a 501 rather than a
// generic "frame not handled" from the agent. P.12.5b scope-cut.
func (h *RemoteHost) RollingReplace(ctx context.Context, name, composeYAML, envContent, service string, opts compose.RollingOptions) (*compose.RollingResult, error) {
	return nil, fmt.Errorf("rolling updates on remote hosts are not yet implemented — the agent needs a matching frame type (follow-up slice). Run the stack on the dockmesh server host for now")
}

// CleanupStack / CleanupPreview are not yet wired through the agent
// protocol. Return a clear error so the HTTP handler can 501 instead of
// silently no-op'ing. The UI disables the matching checkboxes when the
// stack is on a remote host.
func (h *RemoteHost) CleanupStack(ctx context.Context, name string, opts compose.CleanupOpts) (*compose.CleanupResult, error) {
	return nil, fmt.Errorf("resource cleanup on remote hosts is not yet implemented — the agent needs matching frame types (follow-up slice)")
}

func (h *RemoteHost) CleanupPreview(ctx context.Context, name string) (*compose.CleanupPlan, error) {
	return nil, fmt.Errorf("resource cleanup on remote hosts is not yet implemented — the agent needs matching frame types (follow-up slice)")
}

// ErrAgentNoContainerFiles is returned for container file access on an
// agent that predates the container file frames.
var ErrAgentNoContainerFiles = errors.New("the agent on this host is too old to access container files; update it from the Hosts page")

// fileRequest sends a container file frame to an agent that serves them.
func (h *RemoteHost) fileRequest(ctx context.Context, frameType string, req agents.ContainerFileReq, out any) error {
	ag, err := h.live()
	if err != nil {
		return err
	}
	if !ag.Hello.Has(agents.CapContainerFiles) {
		return ErrAgentNoContainerFiles
	}
	data, err := h.request(ctx, frameType, req)
	if err != nil {
		return agentBrowseError(err)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode %s: %w", frameType, err)
	}
	return nil
}

func (h *RemoteHost) ContainerBrowseEntries(ctx context.Context, id, p string) ([]VolumeEntry, error) {
	var out []VolumeEntry
	err := h.fileRequest(ctx, agents.FrameReqContainerFilesList, agents.ContainerFileReq{Container: id, Path: p}, &out)
	return out, err
}

func (h *RemoteHost) ContainerReadFile(ctx context.Context, id, p string, maxBytes int64) (*VolumeFileResult, error) {
	var out VolumeFileResult
	if err := h.fileRequest(ctx, agents.FrameReqContainerFilesRead,
		agents.ContainerFileReq{Container: id, Path: p, MaxBytes: maxBytes}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ContainerDownloadFile checks the file with a stat frame, so a bad path
// fails before any bytes are sent, then streams its content.
func (h *RemoteHost) ContainerDownloadFile(ctx context.Context, id, p string) (io.ReadCloser, string, int64, error) {
	var st ContainerFileStat
	if err := h.fileRequest(ctx, agents.FrameReqContainerFilesStat, agents.ContainerFileReq{Container: id, Path: p}, &st); err != nil {
		return nil, "", 0, err
	}
	ag, err := h.live()
	if err != nil {
		return nil, "", 0, err
	}
	s, err := ag.OpenStream(ctx, "container_file", id, map[string]any{"path": p})
	if err != nil {
		return nil, "", 0, fmt.Errorf("open container_file stream: %w", err)
	}
	return s, st.Name, st.Size, nil
}

func (h *RemoteHost) ContainerWriteFile(ctx context.Context, id, p string, data []byte, mode int64) error {
	if len(data) > MaxContainerUploadBytes {
		return ErrContainerFileTooLarge
	}
	return h.fileRequest(ctx, agents.FrameReqContainerFilesWrite,
		agents.ContainerFileReq{Container: id, Path: p, Data: data, Mode: mode}, nil)
}

func (h *RemoteHost) ContainerDeleteFile(ctx context.Context, id, p string) error {
	return h.fileRequest(ctx, agents.FrameReqContainerFilesDelete, agents.ContainerFileReq{Container: id, Path: p}, nil)
}

// Errors
var (
	ErrAgentOffline = errors.New("agent offline")
	ErrNoDocker     = errors.New("docker daemon unavailable")
	ErrUnknownHost  = errors.New("unknown host")
)

// checkReservedLabels refuses tracking labels and env_file paths outside
// the stack folder on the server for agents that don't check them. Agents
// with CapReservedLabels also check every referenced file themselves.
func (h *RemoteHost) checkReservedLabels(composeYAML string) error {
	if ag, err := h.live(); err == nil && ag.Hello.Has(agents.CapReservedLabels) {
		return nil
	}
	return compose.CheckReservedLabelsText(composeYAML)
}

type volumeInspector interface {
	InspectVolume(ctx context.Context, name string) (volume.Volume, error)
}

// requireRemoteVolume checks the volume through the agent before the
// export starts, so an agent without its own check doesn't create an
// empty volume either. The agent relays Docker's error only as text.
func requireRemoteVolume(ctx context.Context, h volumeInspector, name string) error {
	_, err := h.InspectVolume(ctx, name)
	if err == nil {
		return nil
	}
	if VolumeMissing(err) {
		return &docker.VolumeNotFoundError{Name: name}
	}
	return fmt.Errorf("inspect volume %s: %w", name, err)
}

// DaemonInfo asks the agent's daemon now, so a host that joined or left
// a Swarm after the agent connected is seen without a reconnect.
func (h *RemoteHost) DaemonInfo(ctx context.Context) (*agents.DaemonInfo, error) {
	data, err := h.request(ctx, agents.FrameReqDaemonInfo, nil)
	if err != nil {
		return nil, err
	}
	var info dockersystem.Info
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("decode daemon info: %w", err)
	}
	return agents.DaemonInfoFrom(info), nil
}
