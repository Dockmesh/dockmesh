package host

import (
	"context"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/docker"
)

// Registry exposes hosts to handlers. The local docker daemon is always
// reachable as id "local"; agents are looked up live via the agents
// service so that disconnect/reconnect is reflected immediately.
type Registry struct {
	local  *LocalHost
	agents *agents.Service

	afterDeploy DeployHook
	auth        RegistryAuth
	stackFiles  StackFilesFunc

	onInterrupted InterruptedHook
	engines       *EngineStore
	ops           OpRecorder

	fixed []Host
}

// RegistryAuth maps the images a request pulls on a host to their
// registry credentials.
type RegistryAuth interface {
	AuthForImages(ctx context.Context, hostID string, images []string) (map[string]string, error)
}

// SetRegistryAuth makes agent deploys, scales and scale checks carry the
// credentials for their images.
func (r *Registry) SetRegistryAuth(a RegistryAuth) { r.auth = a }

// SetStackFiles makes agent deploys carry the files next to compose.yaml.
func (r *Registry) SetStackFiles(f StackFilesFunc) { r.stackFiles = f }

func NewRegistry(dockerCli *docker.Client, agentSvc *agents.Service) *Registry {
	return &Registry{
		local:  NewLocal(dockerCli),
		agents: agentSvc,
	}
}

// NewFixedRegistry serves exactly the given hosts instead of the local
// daemon and the live agents, so tests can see which host a request
// reached. A host with ID "local" answers for an empty id.
func NewFixedRegistry(hosts ...Host) *Registry {
	return &Registry{fixed: hosts}
}

// Local returns the shared LocalHost so callers (e.g. main.go's
// git-source auto-deploy) can reuse the same instance that
// handlers.pickHost hands out, which keeps the auth resolver and any
// other wiring consistent across deploy paths.
func (r *Registry) Local() *LocalHost { return r.local }

// Pick resolves a host id to its Host implementation. Empty id or "local"
// returns the local docker. Anything else is looked up against the
// agents service.
func (r *Registry) Pick(id string) (Host, error) {
	if r.fixed != nil {
		if id == "" {
			id = "local"
		}
		for _, h := range r.fixed {
			if h.ID() == id {
				return h, nil
			}
		}
		return nil, ErrUnknownHost
	}
	if id == "" || id == "local" {
		return r.local, nil
	}
	if r.agents == nil {
		return nil, ErrUnknownHost
	}
	live := r.agents.GetConnected(id)
	if live == nil {
		return nil, ErrAgentOffline
	}
	rh := NewRemote(live.ID, live.Name, r.agents)
	rh.afterDeploy = r.afterDeploy
	rh.auth = r.auth
	rh.stackFiles = r.stackFiles
	rh.onInterrupted = r.onInterrupted
	rh.engines = r.engines
	rh.ops = r.ops
	return rh, nil
}

// List returns all known hosts (local + every registered agent, online or
// not) as compact metadata for the host switcher.
func (r *Registry) List(ctx context.Context) ([]Info, error) {
	list, err := r.list(ctx)
	if r.engines != nil {
		for i := range list {
			info := r.Engine(list[i].ID)
			list[i].ComposeEngine = &info
		}
	}
	return list, err
}

func (r *Registry) list(ctx context.Context) ([]Info, error) {
	out := []Info{
		{ID: "local", Name: "Local", Kind: "local", Status: "online"},
	}
	if r.agents == nil {
		return out, nil
	}
	list, err := r.agents.List(ctx)
	if err != nil {
		return out, err
	}
	for _, a := range list {
		out = append(out, Info{
			ID:         a.ID,
			Name:       a.Name,
			Kind:       "agent",
			Status:     a.Status,
			NeedsSetup: a.NeedsSetup,
		})
	}
	return out, nil
}

// DaemonInfo is what the Docker daemon of host id reports about itself:
// asked live for the local daemon, from the agent's hello otherwise. Nil
// with no error means unknown (an agent version that doesn't report it).
func (r *Registry) DaemonInfo(ctx context.Context, id string) (*agents.DaemonInfo, error) {
	if r.fixed != nil {
		return nil, nil
	}
	if id == "" || id == "local" {
		if r.local == nil || r.local.cli == nil || !r.local.cli.Connected() {
			return nil, ErrNoDocker
		}
		info, err := r.local.cli.Info(ctx)
		if err != nil {
			return nil, err
		}
		return agents.DaemonInfoFrom(info), nil
	}
	if r.agents == nil {
		return nil, ErrUnknownHost
	}
	return r.agents.DaemonInfo(ctx, id)
}

// CurrentDaemonInfo is DaemonInfo asked live from an online agent; an
// offline agent falls back to what its last hello reported.
func (r *Registry) CurrentDaemonInfo(ctx context.Context, id string) (*agents.DaemonInfo, error) {
	if id == "" || id == "local" || r.agents == nil || r.fixed != nil {
		return r.DaemonInfo(ctx, id)
	}
	if live := r.agents.GetConnected(id); live != nil {
		if info, err := NewRemote(live.ID, live.Name, r.agents).DaemonInfo(ctx); err == nil {
			return info, nil
		}
	}
	return r.DaemonInfo(ctx, id)
}
