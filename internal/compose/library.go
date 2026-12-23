package compose

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/config/configfile"
	"github.com/docker/cli/cli/streams"
	composeapi "github.com/docker/compose/v5/pkg/api"
	composelib "github.com/docker/compose/v5/pkg/compose"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
)

// LabelDeployStarts marks a container that a plain start would leave
// incomplete: only a deploy runs its hooks and copies in its secrets and
// configs without a file.
const LabelDeployStarts = "dockmesh.deploy-starts"

// libraryCLI is the part of the Docker CLI the library needs. The embedded
// interface is nil: anything else would read the Docker config of the
// account Dockmesh runs as.
type libraryCLI struct {
	command.Cli
	api client.APIClient
	cfg *configfile.ConfigFile
}

func (c *libraryCLI) Client() client.APIClient           { return c.api }
func (c *libraryCLI) ConfigFile() *configfile.ConfigFile { return c.cfg }
func (c *libraryCLI) CurrentContext() string             { return "default" }
func (c *libraryCLI) ServerInfo() command.ServerInfo     { return command.ServerInfo{OSType: "linux"} }
func (c *libraryCLI) In() *streams.In                    { return streams.NewIn(io.NopCloser(strings.NewReader(""))) }
func (c *libraryCLI) Out() *streams.Out                  { return streams.NewOut(io.Discard) }
func (c *libraryCLI) Err() *streams.Out                  { return streams.NewOut(io.Discard) }

// BuildKitEnabled is false because BuildKit runs the buildx plugin of the host.
func (c *libraryCLI) BuildKitEnabled() (bool, error) { return false, nil }

// newLibrary returns the library on top of api. ev may be nil.
func newLibrary(api client.APIClient, ev *libraryEvents) (composeapi.Compose, error) {
	opts := []composelib.Option{
		// Asked before a volume whose definition changed is deleted and
		// created again.
		composelib.WithPrompt(func(question string, _ bool) (bool, error) {
			if ev != nil {
				ev.warn("kept as it is, with its data: " + question)
			}
			return false, nil
		}),
	}
	if ev != nil {
		opts = append(opts, composelib.WithEventProcessor(ev))
	}
	return composelib.NewComposeService(&libraryCLI{api: api, cfg: configfile.New("")}, opts...)
}

// stackLocks has a mutex per stack the library works on: on an agent a
// deploy goes on after its connection broke, while the server already lets
// the next one in.
var stackLocks sync.Map

// deployLimit bounds one deploy or stop, so a hook that hangs doesn't hold
// the lock forever.
const deployLimit = time.Hour

func stackLock(stack string) *sync.Mutex {
	mu, _ := stackLocks.LoadOrStore(stack, new(sync.Mutex))
	return mu.(*sync.Mutex)
}

// lockStack waits for the stack's lock until ctx ends.
func lockStack(ctx context.Context, stack string) (release func(), err error) {
	mu := stackLock(stack)
	for !mu.TryLock() {
		if err := sleepCtx(ctx, pollInterval); err != nil {
			return nil, fmt.Errorf("another operation on stack %s is still running: %w", stack, err)
		}
	}
	return mu.Unlock, nil
}

// deployStarts reports whether svc needs more than a container start.
func deployStarts(proj *composetypes.Project, svc composetypes.ServiceConfig) bool {
	for _, s := range svc.Secrets {
		if proj.Secrets[s.Source].File == "" {
			return true
		}
	}
	for _, c := range svc.Configs {
		if proj.Configs[c.Source].File == "" {
			return true
		}
	}
	return len(svc.PreStart) > 0 || len(svc.PostStart) > 0
}

// libraryProject is a copy of proj with what the library expects from the
// Docker CLI: the labels it finds its resources by and the number of
// replicas. Jobs are left out, see IgnoredKeys, and so are models, which
// RefusedKeys keeps services from using.
func libraryProject(proj *composetypes.Project, replicas map[string]int) (*composetypes.Project, error) {
	p, err := proj.WithServicesTransform(func(name string, svc composetypes.ServiceConfig) (composetypes.ServiceConfig, error) {
		svc.CustomLabels = composetypes.Labels{
			composeapi.ProjectLabel:     proj.Name,
			composeapi.ServiceLabel:     name,
			composeapi.VersionLabel:     composeapi.ComposeVersion,
			composeapi.WorkingDirLabel:  proj.WorkingDir,
			composeapi.ConfigFilesLabel: strings.Join(proj.ComposeFiles, ","),
			composeapi.OneoffLabel:      "False",
			LabelManaged:                "true",
		}
		if deployStarts(proj, svc) {
			svc.CustomLabels[LabelDeployStarts] = "true"
		}
		// Images were pulled before, with Dockmesh's registry credentials.
		svc.PullPolicy = composetypes.PullPolicyMissing
		if n, ok := replicas[name]; ok {
			svc.SetScale(n)
		}
		return svc, nil
	})
	if err != nil {
		return nil, err
	}
	p.Jobs, p.Models = nil, nil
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

// libraryRun is one deploy or scale of a stack with the library.
type libraryRun struct {
	s      *Service
	cli    *client.Client
	proj   *composetypes.Project // as loaded
	view   *stackView
	events *libraryEvents
	want   map[string]int               // replicas per service
	before map[string]container.Summary // the stack's containers at the start
	policy string                       // which existing containers are replaced
	// keep makes services that run keep their number of containers.
	keep bool
}

func (s *Service) newLibraryRun(ctx context.Context, cli *client.Client, proj *composetypes.Project, order []string) (*libraryRun, error) {
	r := &libraryRun{
		s: s, cli: cli, proj: proj,
		view:   &stackView{APIClient: cli, stack: proj.Name, renew: map[string]bool{}, shown: map[string]int{}, dependsOn: map[string]string{}},
		events: &libraryEvents{stack: proj.Name, tracker: s.tracker, order: order},
		want:   map[string]int{},
		policy: composeapi.RecreateDiverged,
	}
	for name, svc := range proj.Services {
		r.view.dependsOn[name] = dependsOnLabel(proj, svc)
	}
	list, err := listProjectContainers(ctx, cli, proj.Name)
	if err != nil {
		return nil, err
	}
	r.view.adopt = slices.ContainsFunc(list, notAdopted)
	if r.view.adopt {
		if err := NoteAdopted(proj.Name); err != nil {
			return nil, fmt.Errorf("record the adoption of %s: %w", proj.Name, err)
		}
	}
	r.keep = r.view.adopt || KeepsReplicas(ctx, proj.Name)
	r.before = make(map[string]container.Summary, len(list))
	for _, c := range list {
		r.before[c.ID] = c
	}
	return r, nil
}

// existing returns the replicas a service had when the run started.
func (r *libraryRun) existing(service string) []container.Summary {
	var out []container.Summary
	for _, c := range r.before {
		if c.Labels[LabelService] == service && !isHook(c) {
			out = append(out, c)
		}
	}
	return replicasOf(out)
}

// replicas decides how many containers a service gets: the file's number,
// or for a stack that keeps its counts the number that runs, which Scale
// and auto-scaling set.
func (r *libraryRun) replicas(svc composetypes.ServiceConfig) int {
	n := svc.GetScale()
	if have := len(r.existing(svc.Name)); r.keep && have > 0 {
		n = have
	}
	if svc.ContainerName != "" {
		n = min(n, 1)
	}
	return min(n, maxReplicas)
}

// up runs the library once. only limits it to one service, whose
// dependencies are then left alone. A run that fails halfway is repaired.
func (r *libraryRun) up(ctx context.Context, replicas map[string]int, only string) error {
	p, err := libraryProject(r.proj, replicas)
	if err != nil {
		return err
	}
	if only != "" {
		if p, err = p.WithSelectedServices([]string{only}, composetypes.IgnoreDependencies); err != nil {
			return err
		}
	}
	lib, err := newLibrary(r.view, r.events)
	if err != nil {
		return err
	}
	release := libraryLog.attach(r.events)
	err = lib.Up(ctx, p, composeapi.UpOptions{
		Create: composeapi.CreateOptions{
			Recreate:             r.policy,
			RecreateDependencies: r.policy,
			Inherit:              true,
			IgnoreOrphans:        true,
			QuietPull:            true,
		},
		Start: composeapi.StartOptions{Project: p, WaitTimeout: finishWait},
	})
	release()
	if err == nil {
		return nil
	}
	err = MaskValues(r.proj, err, r.oldEnv(ctx)...)
	if rerr := r.repair(ctx); rerr != nil {
		err = fmt.Errorf("%w; bringing the previous containers back: %w", err, rerr)
	}
	return err
}

// repair brings back what a failed run left down: it undoes or finishes
// half-made replacements and starts containers that were only stopped.
func (r *libraryRun) repair(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), swapWait)
	defer cancel()
	swaps, err := resolveStack(ctx, r.cli, r.proj.Name, true)
	errs := []error{err}
	for _, s := range swaps {
		if s.Error != "" {
			errs = append(errs, errors.New(s.Error))
		}
	}
	list, err := listProjectContainers(ctx, r.cli, r.proj.Name)
	errs = append(errs, err)
	for _, c := range list {
		if old, ok := r.before[c.ID]; ok && old.State == container.StateRunning && c.State == container.StateExited {
			if _, err := r.cli.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
				errs = append(errs, fmt.Errorf("start %s: %w", containerName(c), err))
			}
		}
	}
	return errors.Join(errs...)
}

// gate waits until the containers of the services are ready. It skips those
// that ran before the deploy; with all, only if they have no healthcheck.
func (r *libraryRun) gate(ctx context.Context, services []string, all bool, res *DeployResult) error {
	var mu sync.Mutex
	eg, ctx := errgroup.WithContext(ctx)
	for _, name := range services {
		cs, err := ServiceContainers(ctx, r.cli, r.proj.Name, name)
		if err != nil {
			return errors.Join(err, eg.Wait())
		}
		svc := r.proj.Services[name]
		if hc := svc.HealthCheck; hc != nil && len(hc.Test) > 0 && hc.Test[0] == "NONE" {
			svc.HealthCheck = nil
		}
		cs = replicasOf(cs)
		if n, ok := r.view.shown[name]; ok {
			cs = numberReplicas(cs, r.proj.Name, name)
			cs = cs[:min(n, len(cs))]
		}
		for _, c := range cs {
			if old, ok := r.before[c.ID]; ok && isUp(old) && (!all || composeHealthToDocker(svc.HealthCheck) == nil) {
				continue
			}
			eg.Go(func() error {
				err := waitReady(ctx, r.cli, r.proj, svc, c.ID)
				if err == nil {
					return nil
				}
				err = fmt.Errorf("service %s: %s did not become ready: %w", name, containerName(c), err)
				if ctx.Err() == nil && onlyOptional(r.proj, name) {
					mu.Lock()
					defer mu.Unlock()
					res.Warnings = append(res.Warnings, err.Error())
					return nil
				}
				return err
			})
		}
	}
	return eg.Wait()
}

// libraryDeploy converges the stack. A service with several replicas is
// replaced one by one, each after the previous one is ready: the library
// first sees only the first of them, then one more per run. The rest keep
// running what they ran when one fails.
func (s *Service) libraryDeploy(ctx context.Context, cli *client.Client, proj *composetypes.Project, order []string, res *DeployResult) error {
	r, err := s.newLibraryRun(ctx, cli, proj, order)
	if err != nil {
		return err
	}
	defer func() { res.Warnings = append(res.Warnings, r.events.warnings()...) }()
	res.AdoptedFromClassic = r.view.adopt
	if RecreateRequested(ctx) {
		for id := range r.before {
			r.view.renew[id] = true
		}
	}
	changed, err := r.checkNetworks(ctx, res)
	if err != nil {
		return err
	}
	scale := map[string]int{}
	var stepwise []string
	for _, name := range order {
		svc := proj.Services[name]
		have := len(r.existing(name))
		r.want[name] = r.replicas(svc)
		scale[name] = r.want[name]
		if file := svc.GetScale(); (svc.Scale != nil || svc.Deploy != nil && svc.Deploy.Replicas != nil) && file != r.want[name] {
			res.ReplicasIgnored = append(res.ReplicasIgnored, name)
		}
		// A network can only be created again once no container is left on
		// it, so those services are replaced at once.
		onChanged := slices.ContainsFunc(slices.Collect(maps.Keys(svc.Networks)), func(k string) bool { return changed[k] })
		if have > 1 && r.want[name] > 1 && !onChanged {
			stepwise = append(stepwise, name)
			r.view.shown[name], scale[name] = 1, 1
		}
	}
	slices.Sort(res.ReplicasIgnored)

	if err := r.up(ctx, scale, ""); err != nil {
		return err
	}
	res.Networks, res.Volumes = r.events.resources(proj)
	if err := r.gate(ctx, order, false, res); err != nil {
		return err
	}
	r.view.keepNetworks = true
	for _, name := range stepwise {
		for n := 2; n <= r.want[name]; n++ {
			r.view.shown[name] = n
			if err := r.up(ctx, map[string]int{name: n}, name); err != nil {
				return fmt.Errorf("service %s: replica %d of %d: %w", name, n, r.want[name], err)
			}
			if err := r.gate(ctx, []string{name}, false, res); err != nil {
				return err
			}
		}
		// The replicas above the wanted number were hidden so far; shown
		// all, the library removes them.
		if len(r.existing(name)) > r.want[name] {
			delete(r.view.shown, name)
			if err := r.up(ctx, map[string]int{name: r.want[name]}, name); err != nil {
				return fmt.Errorf("service %s: remove replicas above %d: %w", name, r.want[name], err)
			}
		}
	}
	if err := r.gate(ctx, order, true, res); err != nil {
		return err
	}
	for _, name := range order {
		cs, err := ServiceContainers(ctx, cli, proj.Name, name)
		if err != nil {
			return err
		}
		sr := ServiceResult{Name: name, Image: proj.Services[name].Image}
		if cs = replicasOf(cs); len(cs) > 0 {
			sr.ContainerID = cs[0].ID
		}
		res.Services = append(res.Services, sr)
	}
	return nil
}

// libraryScale changes the number of replicas of one service. Containers
// that stay are not replaced, whatever the compose file says by now.
func (s *Service) libraryScale(ctx context.Context, cli *client.Client, proj *composetypes.Project, service string, current, replicas int) error {
	r, err := s.newLibraryRun(ctx, cli, proj, []string{service})
	if err != nil {
		return err
	}
	r.policy = composeapi.RecreateNever
	r.view.keepNetworks = true
	// One at a time, so a replica that crashes stops the scale.
	for n := min(current+1, replicas); ; n++ {
		if err := r.up(ctx, map[string]int{service: n}, service); err != nil {
			return err
		}
		if err := r.gate(ctx, []string{service}, false, &DeployResult{}); err != nil {
			return err
		}
		if n >= replicas {
			return nil
		}
	}
}

// libraryDown removes the containers and networks of a stack.
func libraryDown(ctx context.Context, cli *client.Client, stack string) error {
	release, err := lockStack(ctx, stack)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, deployLimit)
	defer cancel()
	ev := &libraryEvents{stack: stack}
	lib, err := newLibrary(&stackView{APIClient: cli, stack: stack, adopt: true}, ev)
	if err != nil {
		return err
	}
	defer libraryLog.attach(ev)()
	if err := lib.Down(ctx, stack, composeapi.DownOptions{RemoveOrphans: true}); err != nil {
		return err
	}
	// Networks of the classic engine lack the label the library finds them by.
	nets, err := cli.NetworkList(ctx, client.NetworkListOptions{
		Filters: client.Filters{}.Add("label", LabelProject+"="+stack).Add("label", LabelManaged+"=true"),
	})
	if err != nil {
		return fmt.Errorf("list networks: %w", err)
	}
	for _, n := range nets.Items {
		// One that another container still uses stays.
		if _, err := cli.NetworkRemove(ctx, n.ID, client.NetworkRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
			slog.Info("stack network kept", "stack", stack, "network", n.Name, "err", err)
		}
	}
	return nil
}

// checkNetworks returns the networks whose definition changed since the
// library created them. The hash that tells is only known to the library,
// which is asked to create the networks on a client that just notes it.
func (r *libraryRun) checkNetworks(ctx context.Context, res *DeployResult) (map[string]bool, error) {
	p, err := libraryProject(r.proj, nil)
	if err != nil {
		return nil, err
	}
	probe := &networkProbe{APIClient: r.cli, hashes: map[string]string{}}
	lib, err := newLibrary(probe, nil)
	if err != nil {
		return nil, err
	}
	nets := composetypes.Networks{}
	for k, n := range p.Networks {
		if !bool(n.External) {
			nets[k] = n
		}
	}
	if len(nets) == 0 {
		return nil, nil
	}
	release := libraryLog.attach(&libraryEvents{stack: p.Name})
	err = lib.Create(ctx, &composetypes.Project{Name: p.Name, Networks: nets}, composeapi.CreateOptions{IgnoreOrphans: true})
	release()
	if err != nil {
		return nil, fmt.Errorf("check networks: %w", err)
	}
	live, err := r.cli.NetworkList(ctx, client.NetworkListOptions{Filters: client.Filters{}.Add("label", LabelProject+"="+p.Name)})
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	changed := map[string]bool{}
	for _, k := range slices.Sorted(maps.Keys(nets)) {
		want, ok := probe.hashes[nets[k].Name]
		if !ok {
			return nil, fmt.Errorf("check network %s: its definition could not be read", k)
		}
		for _, n := range live.Items {
			if key := n.Labels[composeapi.NetworkLabel]; key != k && (key != "" || n.Name != nets[k].Name) {
				continue
			}
			switch hash := n.Labels[composeapi.ConfigHashLabel]; hash {
			case want:
			case "":
				if keys := unmapped(hostNetworkKeys, nets[k]); len(keys) > 0 {
					res.Warnings = append(res.Warnings, fmt.Sprintf("network %s was created by the classic engine and stays as it is; stop and deploy the stack to apply %s", k, strings.Join(keys, ", ")))
				}
			default:
				changed[k] = true
			}
		}
	}
	return changed, nil
}

// networkProbe is a Docker client without any resources of the stack. It
// notes the networks it is asked to create.
type networkProbe struct {
	client.APIClient
	mu     sync.Mutex
	hashes map[string]string
}

func (p *networkProbe) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	return client.ContainerListResult{}, nil
}

func (p *networkProbe) NetworkList(context.Context, client.NetworkListOptions) (client.NetworkListResult, error) {
	return client.NetworkListResult{}, nil
}

func (p *networkProbe) VolumeList(context.Context, client.VolumeListOptions) (client.VolumeListResult, error) {
	return client.VolumeListResult{}, nil
}

func (p *networkProbe) NetworkInspect(_ context.Context, id string, _ client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	return client.NetworkInspectResult{}, notFoundError("network " + id)
}

func (p *networkProbe) NetworkCreate(_ context.Context, name string, o client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hashes[name] = o.Labels[composeapi.ConfigHashLabel]
	return client.NetworkCreateResult{ID: name}, nil
}

type notFoundError string

func (e notFoundError) Error() string { return string(e) + " not found" }
func (notFoundError) NotFound()       {}

func containerName(c container.Summary) string {
	if len(c.Names) == 0 {
		return c.ID
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

// libraryEvents turns what the library reports into deploy progress and
// warnings.
type libraryEvents struct {
	stack   string
	tracker progressTracker
	order   []string

	mu      sync.Mutex
	created map[string]bool
	notes   []string
}

func (e *libraryEvents) Start(context.Context, string) {}
func (e *libraryEvents) Done(string, bool)             {}

var libraryPhases = map[string]string{
	composeapi.StatusCreating: progressCreating,
	composeapi.StatusStarting: progressStarting,
	composeapi.StatusWaiting:  progressHealthwait,
}

func (e *libraryEvents) On(events ...composeapi.Resource) {
	for _, ev := range events {
		if ev.Status == composeapi.Warning {
			e.warn(cmp.Or(ev.Text, ev.Details))
			continue
		}
		kind, name, _ := strings.Cut(ev.ID, " ")
		if kind != "Container" {
			if ev.Text == composeapi.StatusCreated {
				e.mu.Lock()
				if e.created == nil {
					e.created = map[string]bool{}
				}
				e.created[kind+" "+name] = true
				e.mu.Unlock()
			}
			continue
		}
		phase := libraryPhases[ev.Text]
		if e.tracker == nil || phase == "" {
			continue
		}
		for i, svc := range e.order {
			if rest, ok := strings.CutPrefix(name, e.stack+"-"+svc+"-"); ok {
				if _, err := strconv.Atoi(rest); err == nil {
					e.tracker.SetPhase(e.stack, phase, svc, "", i+1)
				}
			}
		}
	}
}

func (e *libraryEvents) resources(p *composetypes.Project) (nets, vols []ResourceResult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p = p.WithoutUnnecessaryResources()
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

// maxNotes limits the warnings of one run.
const maxNotes = 50

func (e *libraryEvents) warn(text string) {
	text = strings.Join(strings.Fields(text), " ")
	e.mu.Lock()
	defer e.mu.Unlock()
	if text != "" && len(e.notes) < maxNotes && !slices.Contains(e.notes, text) {
		e.notes = append(e.notes, text)
	}
}

func (e *libraryEvents) warnings() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.notes)
}

// libraryLog receives what the library logs, which goes to one logger for
// the whole process and doesn't say which stack it is about. With a single
// run at a time a warning belongs to that one; with several it only goes to
// Dockmesh's log, because each deploy result has its own readers. compose-go
// shares the logger and uses it whenever any stack is loaded, naming unset
// variables that can be parts of a password, so only the library counts.
var libraryLog = &logRouter{runs: map[*libraryEvents]bool{}}

func init() {
	logrus.SetOutput(io.Discard)
	logrus.SetReportCaller(true)
	logrus.AddHook(libraryLog)
}

const libraryModule = "github.com/docker/compose/v5/"

type logRouter struct {
	mu   sync.Mutex
	runs map[*libraryEvents]bool
}

func (l *logRouter) attach(e *libraryEvents) (release func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.runs[e] = true
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.runs, e)
	}
}

func (l *logRouter) Levels() []logrus.Level {
	return []logrus.Level{logrus.ErrorLevel, logrus.WarnLevel}
}

func (l *logRouter) Fire(entry *logrus.Entry) error {
	if entry.Caller == nil || !strings.HasPrefix(entry.Caller.Function, libraryModule) {
		return nil
	}
	slog.Warn("compose", "detail", entry.Message)
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.runs) == 1 {
		for e := range l.runs {
			e.warn(entry.Message)
		}
	}
	return nil
}

// errRecorded ends a recording run in place of creating a container.
var errRecorded = errors.New("container config recorded")

// createRecorder is a Docker client that keeps the request to create a
// container instead of sending it.
type createRecorder struct {
	client.APIClient
	got *client.ContainerCreateOptions
}

func (r *createRecorder) ContainerCreate(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	r.got = &o
	return client.ContainerCreateResult{}, errRecorded
}

func (r *createRecorder) NetworkCreate(context.Context, string, client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	return client.NetworkCreateResult{}, errors.New("a network of the stack is missing; redeploy the stack")
}

func (r *createRecorder) VolumeCreate(context.Context, client.VolumeCreateOptions) (client.VolumeCreateResult, error) {
	return client.VolumeCreateResult{}, errors.New("a volume of the stack is missing; redeploy the stack")
}

// libraryContainerConfig is the request the library would send for one more
// container of svc. Rolling updates and image updates create containers one
// by one with it.
func libraryContainerConfig(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig) (*client.ContainerCreateOptions, error) {
	if err := checkRefused(proj); err != nil {
		return nil, err
	}
	if deployStarts(proj, svc) {
		return nil, fmt.Errorf("%w: service %s has hooks, or secrets or configs without a file, which only the compose engine itself sets up: a rolling update needs order stop-first and failure action pause or rollback, else redeploy the stack", ErrNotDeployable, svc.Name)
	}
	one, err := proj.WithServicesTransform(func(name string, s composetypes.ServiceConfig) (composetypes.ServiceConfig, error) {
		if name == svc.Name {
			return svc, nil
		}
		return s, nil
	})
	if err != nil {
		return nil, err
	}
	p, err := libraryProject(one, map[string]int{svc.Name: 1})
	if err != nil {
		return nil, err
	}
	if p, err = p.WithSelectedServices([]string{svc.Name}, composetypes.IgnoreDependencies); err != nil {
		return nil, err
	}
	rec := &createRecorder{APIClient: cli}
	lib, err := newLibrary(&stackView{
		APIClient: rec, stack: proj.Name, adopt: true, keepNetworks: true,
		shown:     map[string]int{svc.Name: 0},
		dependsOn: map[string]string{svc.Name: dependsOnLabel(proj, svc)},
	}, nil)
	if err != nil {
		return nil, err
	}
	defer libraryLog.attach(&libraryEvents{stack: proj.Name})()
	err = lib.Create(ctx, p, composeapi.CreateOptions{Recreate: composeapi.RecreateDiverged, RecreateDependencies: composeapi.RecreateDiverged, IgnoreOrphans: true, Inherit: true, QuietPull: true})
	if rec.got == nil {
		return nil, fmt.Errorf("container config of %s: %w", svc.Name, cmp.Or(err, errors.New("nothing to create")))
	}
	return rec.got, nil
}

// NumberReplica gives a container config of the compose engine the number
// of the replica called name, by which the library counts them.
func NumberReplica(cfg *container.Config, name string) {
	if cfg.Labels[composeapi.ConfigHashLabel] == "" {
		return
	}
	n, err := strconv.Atoi(name[strings.LastIndex(name, "-")+1:])
	if err != nil || n < 1 {
		n = 1
	}
	cfg.Labels[composeapi.ContainerNumberLabel] = strconv.Itoa(n)
}

// MarkOutdated makes the next deploy with the compose engine replace a
// container that runs another image than its compose file names.
func MarkOutdated(cfg *container.Config) {
	if cfg.Labels[composeapi.ConfigHashLabel] != "" {
		cfg.Labels[composeapi.ConfigHashLabel] = outdatedHash
	}
}
