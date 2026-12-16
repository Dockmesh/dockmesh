package compose

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/compose-spec/compose-go/v2/dotenv"
	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/config/configfile"
	"github.com/docker/cli/cli/streams"
	composeapi "github.com/docker/compose/v5/pkg/api"
	composelib "github.com/docker/compose/v5/pkg/compose"
	"github.com/moby/moby/api/types/container"
	dnetwork "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"golang.org/x/sync/errgroup"
)

// EngineEnv selects the engine for host stacks; "library" deploys with
// docker/compose itself.
const EngineEnv = "DOCKMESH_COMPOSE_ENGINE"

// The library registers env_file's raw format only in its command line.
func init() {
	dotenv.RegisterFormat("raw", func(r io.Reader, _ string, vars map[string]string, lookup func(string) (string, bool)) error {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			k, v, set := strings.Cut(sc.Text(), "=")
			if k == "" || strings.HasPrefix(k, "#") {
				continue
			}
			if !set {
				if v, set = lookup(k); !set {
					continue
				}
			}
			vars[k] = v
		}
		return sc.Err()
	})
}

func libraryEngine() bool { return os.Getenv(EngineEnv) == "library" }

// unlabelledHash is the config hash shown to the library for containers
// Dockmesh's own engine created. It never matches, so the next deploy
// replaces them once.
const unlabelledHash = "dockmesh"

// libraryCLI is the part of the Docker CLI the library needs. The embedded
// interface is nil: anything else would read the server's own Docker config.
type libraryCLI struct {
	command.Cli
	api client.APIClient
	cfg *configfile.ConfigFile
}

func newLibraryCLI(api client.APIClient) *libraryCLI {
	return &libraryCLI{api: api, cfg: configfile.New("")}
}

func (c *libraryCLI) Client() client.APIClient           { return c.api }
func (c *libraryCLI) ConfigFile() *configfile.ConfigFile { return c.cfg }
func (c *libraryCLI) CurrentContext() string             { return "default" }
func (c *libraryCLI) ServerInfo() command.ServerInfo     { return command.ServerInfo{OSType: "linux"} }
func (c *libraryCLI) In() *streams.In                    { return streams.NewIn(io.NopCloser(strings.NewReader(""))) }
func (c *libraryCLI) Out() *streams.Out                  { return streams.NewOut(io.Discard) }
func (c *libraryCLI) Err() *streams.Out                  { return streams.NewOut(io.Discard) }

// BuildKitEnabled is false so a build goes through the Docker API; BuildKit
// would need the buildx plugin on the host.
func (c *libraryCLI) BuildKitEnabled() (bool, error) { return false, nil }

func newLibrary(api client.APIClient, events composeapi.EventProcessor) (composeapi.Compose, error) {
	opts := []composelib.Option{
		// Declines to recreate a volume whose definition changed: that
		// would delete its data.
		composelib.WithPrompt(func(string, bool) (bool, error) { return false, nil }),
	}
	if events != nil {
		opts = append(opts, composelib.WithEventProcessor(events))
	}
	return composelib.NewComposeService(newLibraryCLI(api), opts...)
}

// adoptingClient shows the library the containers of Dockmesh's own engine.
// The library only lists containers with its config-hash label, so without
// this it would not see them and fail on their names.
type adoptingClient struct {
	client.APIClient
}

func (a adoptingClient) ContainerList(ctx context.Context, o client.ContainerListOptions) (client.ContainerListResult, error) {
	labels := o.Filters["label"]
	if !labels[composeapi.ConfigHashLabel] {
		return a.APIClient.ContainerList(ctx, o)
	}
	var local []string
	kept := map[string]bool{}
	for l := range labels {
		k, _, _ := strings.Cut(l, "=")
		switch k {
		case composeapi.ConfigHashLabel:
		case composeapi.OneoffLabel, composeapi.ContainerNumberLabel:
			local = append(local, l)
		default:
			kept[l] = true
		}
	}
	o.Filters = maps.Clone(o.Filters)
	o.Filters["label"] = kept
	res, err := a.APIClient.ContainerList(ctx, o)
	if err != nil {
		return res, err
	}
	out := res.Items[:0]
	for _, c := range res.Items {
		// Hook runners and the like have no hash on purpose.
		if c.Labels[composeapi.ConfigHashLabel] == "" && (c.Labels[LabelManaged] == "" || c.Labels[composeapi.HookLabel] != "") {
			continue
		}
		c.Labels = adoptedLabels(c)
		if slices.ContainsFunc(local, func(l string) bool {
			k, v, _ := strings.Cut(l, "=")
			return c.Labels[k] != v
		}) {
			continue
		}
		out = append(out, c)
	}
	res.Items = out
	return res, nil
}

func adoptedLabels(c container.Summary) map[string]string {
	if c.Labels[composeapi.ConfigHashLabel] != "" {
		return c.Labels
	}
	l := maps.Clone(c.Labels)
	l[composeapi.ConfigHashLabel] = unlabelledHash
	l[composeapi.OneoffLabel] = "False"
	n := replicaIndex(c, l[LabelProject]+"-"+l[LabelService]+"-")
	if n < 1 || n > maxReplicas {
		n = 1
	}
	l[composeapi.ContainerNumberLabel] = strconv.Itoa(n)
	return l
}

// libraryProject prepares a copy of proj for the library: the labels it
// finds its containers by, and how many replicas each service keeps.
func libraryProject(ctx context.Context, cli *client.Client, proj *composetypes.Project) (*composetypes.Project, error) {
	p, err := proj.WithServicesTransform(func(name string, svc composetypes.ServiceConfig) (composetypes.ServiceConfig, error) {
		if svc.Provider != nil {
			return svc, fmt.Errorf("%w: service %s: provider runs a program on the host", ErrNotDeployable, name)
		}
		if len(svc.Models) > 0 {
			return svc, fmt.Errorf("%w: service %s: models are not supported", ErrNotDeployable, name)
		}
		svc.CustomLabels = composetypes.Labels{
			composeapi.ProjectLabel:     proj.Name,
			composeapi.ServiceLabel:     name,
			composeapi.VersionLabel:     composeapi.ComposeVersion,
			composeapi.WorkingDirLabel:  proj.WorkingDir,
			composeapi.ConfigFilesLabel: strings.Join(proj.ComposeFiles, ","),
			composeapi.OneoffLabel:      "False",
			LabelManaged:                "true",
		}
		// Images are pulled before, with Dockmesh's registry credentials.
		if strings.EqualFold(svc.PullPolicy, "always") || svc.PullPolicy == "" {
			svc.PullPolicy = composetypes.PullPolicyMissing
		}
		if svc.Scale == nil && (svc.Deploy == nil || svc.Deploy.Replicas == nil) && svc.ContainerName == "" {
			cs, err := listServiceContainers(ctx, cli, proj.Name, name)
			if err != nil {
				return svc, err
			}
			svc.SetScale(min(max(len(cs), 1), maxReplicas))
		}
		return svc, nil
	})
	if err != nil {
		return nil, err
	}
	for k, n := range p.Networks {
		n.CustomLabels = n.CustomLabels.Add(LabelManaged, "true")
		p.Networks[k] = n
	}
	for k, v := range p.Volumes {
		v.CustomLabels = v.CustomLabels.Add(LabelManaged, "true")
		p.Volumes[k] = v
	}
	return p.WithoutUnnecessaryResources(), nil
}

// libraryUp converges the project with the library, then applies
// Dockmesh's health gate.
func (s *Service) libraryUp(ctx context.Context, cli *client.Client, proj *composetypes.Project, names []string, res *DeployResult) error {
	p, err := libraryProject(ctx, cli, proj)
	if err != nil {
		return err
	}
	ev := &libraryEvents{stack: proj.Name, tracker: s.tracker, order: names}
	lib, err := newLibrary(adoptingClient{cli}, ev)
	if err != nil {
		return err
	}
	err = lib.Up(ctx, p, composeapi.UpOptions{
		Create: composeapi.CreateOptions{
			Build:                &composeapi.BuildOptions{Quiet: true, Out: io.Discard, Progress: "quiet"},
			Recreate:             composeapi.RecreateDiverged,
			RecreateDependencies: composeapi.RecreateDiverged,
			Inherit:              true,
			IgnoreOrphans:        true,
			QuietPull:            true,
		},
		Start: composeapi.StartOptions{Project: p, WaitTimeout: finishWait},
	})
	res.Networks, res.Volumes = ev.resources(p)
	if err != nil {
		return err
	}

	first := make([]ServiceResult, len(names))
	eg, egCtx := errgroup.WithContext(ctx)
	for i, name := range names {
		cs, err := ServiceContainers(ctx, cli, proj.Name, name)
		if err != nil {
			return err
		}
		svc := p.Services[name]
		first[i] = ServiceResult{Name: name, Image: svc.Image}
		for j, c := range cs {
			if j == 0 {
				first[i].ContainerID = c.ID
			}
			gated := proj.Services[name]
			if gated.HealthCheck != nil && len(gated.HealthCheck.Test) > 0 && gated.HealthCheck.Test[0] == "NONE" {
				gated.HealthCheck = nil
			}
			eg.Go(func() error {
				if err := waitReady(egCtx, cli, proj, gated, c.ID); err != nil {
					if onlyOptional(proj, name) {
						return nil
					}
					return fmt.Errorf("service %s: %s did not become ready: %w", name, containerName(c), err)
				}
				return nil
			})
		}
	}
	res.Services = first
	return eg.Wait()
}

func containerName(c container.Summary) string {
	if len(c.Names) == 0 {
		return c.ID
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

// libraryDown removes the containers and networks of a stack.
func libraryDown(ctx context.Context, cli *client.Client, stack string) error {
	lib, err := newLibrary(adoptingClient{cli}, nil)
	if err != nil {
		return err
	}
	return lib.Down(ctx, stack, composeapi.DownOptions{RemoveOrphans: true})
}

// libraryEvents turns the library's events into deploy progress.
type libraryEvents struct {
	stack   string
	tracker progressTracker
	order   []string

	mu      sync.Mutex
	created map[string]bool
}

func (e *libraryEvents) Start(context.Context, string) {}
func (e *libraryEvents) Done(string, bool)             {}

func (e *libraryEvents) On(events ...composeapi.Resource) {
	for _, ev := range events {
		kind, name, _ := strings.Cut(ev.ID, " ")
		if ev.Text == composeapi.StatusCreated && kind != "Container" {
			e.mu.Lock()
			if e.created == nil {
				e.created = map[string]bool{}
			}
			e.created[kind+" "+name] = true
			e.mu.Unlock()
		}
		if e.tracker == nil || kind != "Container" {
			continue
		}
		phase := map[string]string{
			composeapi.StatusCreating: progressCreating,
			composeapi.StatusStarting: progressStarting,
			composeapi.StatusWaiting:  progressHealthwait,
		}[ev.Text]
		if phase == "" {
			continue
		}
		for i, svc := range e.order {
			if strings.HasPrefix(name, e.stack+"-"+svc+"-") {
				e.tracker.SetPhase(e.stack, phase, svc, "", i+1)
			}
		}
	}
}

func (e *libraryEvents) resources(p *composetypes.Project) (nets, vols []ResourceResult) {
	for _, k := range slices.Sorted(maps.Keys(p.Networks)) {
		if n := p.Networks[k]; !bool(n.External) {
			nets = append(nets, ResourceResult{Name: n.Name, Created: e.created["Network "+n.Name]})
		}
	}
	for _, k := range slices.Sorted(maps.Keys(p.Volumes)) {
		if v := p.Volumes[k]; !bool(v.External) {
			vols = append(vols, ResourceResult{Name: v.Name, Created: e.created["Volume "+v.Name]})
		}
	}
	return nets, vols
}

// errRecorded ends a recording run in place of creating a container.
var errRecorded = errors.New("container config recorded")

// recordingClient lets the library plan a new container of one service and
// keeps the create request instead of sending it.
type recordingClient struct {
	adoptingClient
	service string
	got     *client.ContainerCreateOptions
}

func (r *recordingClient) ContainerList(ctx context.Context, o client.ContainerListOptions) (client.ContainerListResult, error) {
	res, err := r.adoptingClient.ContainerList(ctx, o)
	res.Items = slices.DeleteFunc(res.Items, func(c container.Summary) bool { return c.Labels[LabelService] == r.service })
	return res, err
}

func (r *recordingClient) ContainerCreate(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	r.got = &o
	return client.ContainerCreateResult{}, errRecorded
}

func (r *recordingClient) NetworkCreate(context.Context, string, client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	return client.NetworkCreateResult{}, errors.New("the network of the stack is gone; redeploy the stack")
}

func (r *recordingClient) VolumeCreate(context.Context, client.VolumeCreateOptions) (client.VolumeCreateResult, error) {
	return client.VolumeCreateResult{}, errors.New("a volume of the stack is gone; redeploy the stack")
}

// libraryContainerConfig is the create request the library would send for
// one more container of svc. Rolling updates, image updates and scaling
// create containers one by one with it.
func libraryContainerConfig(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig) (*container.Config, *container.HostConfig, *dnetwork.NetworkingConfig, error) {
	proj, err := proj.WithServicesTransform(func(name string, s composetypes.ServiceConfig) (composetypes.ServiceConfig, error) {
		if name == svc.Name {
			s = svc
			s.SetScale(1)
		}
		return s, nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	p, err := libraryProject(ctx, cli, proj)
	if err != nil {
		return nil, nil, nil, err
	}
	if p, err = p.WithSelectedServices([]string{svc.Name}, composetypes.IgnoreDependencies); err != nil {
		return nil, nil, nil, err
	}
	rec := &recordingClient{adoptingClient: adoptingClient{cli}, service: svc.Name}
	lib, err := newLibrary(rec, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	err = lib.Create(ctx, p, composeapi.CreateOptions{IgnoreOrphans: true, Inherit: true, QuietPull: true})
	if rec.got == nil {
		return nil, nil, nil, fmt.Errorf("container config of %s: %w", svc.Name, err)
	}
	return rec.got.Config, rec.got.HostConfig, rec.got.NetworkingConfig, nil
}

// numberReplica gives a container the library's replica number: it names and
// counts replicas by that label.
func numberReplica(cfg *container.Config, name string) {
	if !libraryEngine() {
		return
	}
	if n, err := strconv.Atoi(name[strings.LastIndex(name, "-")+1:]); err == nil {
		cfg.Labels[composeapi.ContainerNumberLabel] = strconv.Itoa(n)
	}
}
