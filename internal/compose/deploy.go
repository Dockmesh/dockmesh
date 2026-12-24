package compose

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/stackfiles"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	dnetwork "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// composeTracer is the tracer for every compose-phase span. Global
// no-op provider when tracing is disabled, so calling Start is cheap.
var composeTracer = otel.Tracer("dockmesh.compose")

// Project labels applied to every resource we create so Stop/Status
// can find them back without a DB entry.
const (
	LabelProject = "com.docker.compose.project"
	LabelService = "com.docker.compose.service"
	LabelManaged = docker.LabelManaged
)

// authResolver is what compose calls before every image pull so the
// daemon API gets a proper X-Registry-Auth blob instead of an anonymous
// request; registries.Service.ForHost returns one bound to a host.
type authResolver interface {
	ResolveAuthForImage(ctx context.Context, image string) (string, error)
}

// progressTracker is what compose updates as it walks through a
// deploy. Kept as an interface so the deploy package doesn't pull
// every consumer (api/handlers, gitsource) into compose's import
// graph. Nil = no live progress (legacy behaviour). Phase is a plain
// string so the deploy package can define its own typed constants
// without imposing them on compose.
type progressTracker interface {
	Begin(stack string, totalServices int)
	SetPhase(stack string, phase string, service, image string, step int)
	Finish(stack string, err error)
}

const (
	progressPulling    = "pulling"
	progressCreating   = "creating"
	progressStarting   = "starting_container"
	progressHealthwait = "healthcheck"
)

// Service wires a Docker client and stack manager into compose operations.
//
// hostServiceKeys lists the service keys a deploy applies; IgnoredKeys
// the ones it leaves out and reports in DeployResult.ComposeWarnings.
//
// waitReady runs after ContainerStart so a failing probe surfaces at
// deploy time rather than silently in docker ps.
type Service struct {
	docker  *docker.Client
	stacks  *stacks.Manager
	auth    authResolver
	tracker progressTracker
}

func NewService(d *docker.Client, s *stacks.Manager) *Service {
	return &Service{docker: d, stacks: s}
}

// SetAuthResolver wires the registries service in post-construction so
// main.go's ordering stays simple. Nil disables auth → pulls fall back
// to anonymous, same as before.
func (s *Service) SetAuthResolver(r authResolver) { s.auth = r }

// SetProgressTracker wires the deploy.Tracker so the UI gets live
// phase + service + elapsed updates during a deploy. Nil is safe — all
// tracker calls are guarded by the package-level helper.
func (s *Service) SetProgressTracker(t progressTracker) { s.tracker = t }

// forcePullCtxKey is a private type so callers can only set it via
// WithForcePull. The value indicates "ignore the local-cache check on
// every image in this deploy and pull from the registry instead".
type forcePullCtxKey struct{}

// WithForcePull marks the context so the deploy executor pulls every
// image regardless of whether it's already cached locally. Used by
// the git-source auto-deploy path so a fresh push to GHCR is actually
// picked up even when compose.yaml didn't move.
func WithForcePull(ctx context.Context) context.Context {
	return context.WithValue(ctx, forcePullCtxKey{}, true)
}

// ForcePullRequested reports whether ctx came from WithForcePull.
func ForcePullRequested(ctx context.Context) bool {
	v, _ := ctx.Value(forcePullCtxKey{}).(bool)
	return v
}

type registryAuthCtxKey struct{}

// WithRegistryAuth attaches X-Registry-Auth blobs keyed by image
// reference. They win over the service's resolver; agents get them with
// each request because they can't read the server's registry list.
func WithRegistryAuth(ctx context.Context, auth map[string]string) context.Context {
	if len(auth) == 0 {
		return ctx
	}
	return context.WithValue(ctx, registryAuthCtxKey{}, auth)
}

// resolveImageAuth returns the base64 X-Registry-Auth blob for an image,
// or empty string when no matching registry credential exists (anonymous
// pull). Logs the resolution
// outcome so a 401 on the actual pull can be triaged against whether
// we even sent credentials.
func (s *Service) resolveImageAuth(ctx context.Context, image string) string {
	if auth, ok := ctx.Value(registryAuthCtxKey{}).(map[string]string); ok && auth[image] != "" {
		slog.Info("image pull: using registry credential", "image", image, "source", "request", "auth_bytes", len(auth[image]))
		return auth[image]
	}
	if s.auth == nil {
		slog.Debug("image pull: no auth resolver wired", "image", image)
		return ""
	}
	auth, err := s.auth.ResolveAuthForImage(ctx, image)
	if err != nil {
		slog.Warn("image pull: auth resolve error", "image", image, "err", err)
		return ""
	}
	if auth == "" {
		slog.Info("image pull: no matching registry credential, falling back to anonymous",
			"image", image)
	} else {
		slog.Info("image pull: using registry credential",
			"image", image, "auth_bytes", len(auth))
	}
	return auth
}

type DeployResult struct {
	Stack    string           `json:"stack"`
	Services []ServiceResult  `json:"services"`
	Networks []ResourceResult `json:"networks,omitempty"`
	Volumes  []ResourceResult `json:"volumes,omitempty"`
	// BindCopies lists data moved out of old staging bind mounts.
	BindCopies []BindCopy `json:"bind_copies,omitempty"`
	// ReplicasIgnored lists services whose replica count in the file was not
	// applied, because the stack keeps the count it runs.
	ReplicasIgnored []string `json:"replicas_ignored,omitempty"`
	// AdoptedFromClassic is set when the deploy took over containers of
	// the classic engine; the stack then keeps its counts.
	AdoptedFromClassic bool `json:"adopted_from_classic,omitempty"`
	// StackFiles is what an agent deploy did with the files next to
	// compose.yaml.
	StackFiles *stackfiles.Report `json:"stack_files,omitempty"`
	// Warnings are notes about the project the deploy went ahead with,
	// such as relative paths that leave the stack directory.
	Warnings []string `json:"warnings,omitempty"`
	// ComposeWarnings lists the compose keys the deploy did not apply.
	ComposeWarnings []KeyWarning `json:"compose_warnings,omitempty"`
}

type ServiceResult struct {
	Name        string `json:"name"`
	ContainerID string `json:"container_id"`
	Image       string `json:"image"`
}

type ResourceResult struct {
	Name    string `json:"name"`
	Created bool   `json:"created"`
}

type StatusEntry struct {
	Service     string `json:"service"`
	ContainerID string `json:"container_id"`
	State       string `json:"state"`
	Status      string `json:"status"`
	Image       string `json:"image"`
	// Completed: the container finished with exit code 0 and other
	// services only wait for that (service_completed_successfully).
	Completed bool `json:"completed,omitempty"`
	// Adopted: the compose engine created the container. Any other one is
	// replaced on the first deploy with the compose engine.
	Adopted bool `json:"adopted,omitempty"`
}

// Deploy is the filesystem entry point: looks the stack up via the stacks
// manager, loads compose.yaml + .env, then hands the parsed project to
// DeployProject which is the actual executor.
func (s *Service) Deploy(ctx context.Context, stackName string) (*DeployResult, error) {
	if s.docker == nil {
		return nil, errors.New("docker unavailable")
	}
	if s.stacks == nil {
		return nil, errors.New("stacks manager not configured")
	}
	dir, err := s.stacks.Dir(stackName)
	if err != nil {
		return nil, err
	}
	detail, err := s.stacks.Get(stackName)
	if err != nil {
		return nil, err
	}
	proj, err := LoadProject(ctx, dir, stackName, detail.Env)
	if err != nil {
		return nil, err
	}
	return s.DeployProject(ctx, proj)
}

// DeployProject runs the executor against an already-parsed compose project.
// This is the seam that lets the agent reuse the exact same deploy code:
// the agent receives compose+env over the WS, parses it from a tmpdir, and
// calls DeployProject directly. No stacks.Manager dependency needed.
func (s *Service) DeployProject(ctx context.Context, proj *composetypes.Project) (res *DeployResult, deployErr error) {
	if s.docker == nil {
		return nil, errors.New("docker unavailable")
	}
	ctx, span := composeTracer.Start(ctx, "compose.deploy",
		trace.WithAttributes(
			attribute.String("stack", proj.Name),
			attribute.Int("service.count", len(proj.Services)),
			attribute.Int("network.count", len(proj.Networks)),
			attribute.Int("volume.count", len(proj.Volumes)),
		))
	defer span.End()

	if err := CheckReservedLabels(proj); err != nil {
		return nil, err
	}
	engine := EngineOf(ctx)
	names, err := checkProject(proj, engine)
	if err != nil {
		return nil, err
	}
	cli := s.docker.Raw()
	links, err := mountLinks(ctx, cli, proj)
	if err != nil {
		return nil, err
	}
	result := &DeployResult{
		Stack:           proj.Name,
		Warnings:        append(missingOptional(proj), links...),
		ComposeWarnings: ComposeWarnings(proj, engine),
	}
	if engine == EngineClassic {
		result.ReplicasIgnored = ignoredReplicas(proj)
	}

	// Live progress for the UI — Begin once, Finish after the loop or
	// on early-exit error. The tracker is nil-safe.
	totalServices := len(proj.Services)
	if s.tracker != nil {
		s.tracker.Begin(proj.Name, totalServices)
		defer func() {
			// Finish records the terminal state. The deferred close
			// catches early returns from the network/volume reconcile
			// paths too; the actual err is shadowed via deployErr.
			s.tracker.Finish(proj.Name, deployErr)
		}()
	}

	// Phase 1 — pull every image BEFORE we touch any existing container.
	// If a required image is missing locally AND the pull fails (GHCR
	// down, bad credentials, image not found, …), abort here so the
	// previous deployment keeps running. Without this guard the loop
	// below would stop the old container, then fail to pull, leaving a
	// phantom stack with 502s in the proxy.
	if err := s.prePullImages(ctx, cli, proj, names); err != nil {
		span.SetStatus(codes.Error, "pre-pull")
		span.RecordError(err)
		deployErr = err
		return nil, deployErr
	}
	// Needs the images, whose healthchecks count too.
	if err := checkHealthchecks(ctx, cli, proj, names); err != nil {
		span.SetStatus(codes.Error, "dependencies")
		span.RecordError(err)
		return nil, err
	}

	if engine == EngineCompose {
		if err := s.deployWithLibrary(ctx, cli, proj, names, result); err != nil {
			span.SetStatus(codes.Error, "compose library")
			span.RecordError(err)
			return nil, err
		}
		return result, nil
	}

	netNames, err := s.reconcileNetworks(ctx, cli, proj, result)
	if err != nil {
		span.SetStatus(codes.Error, "reconcile networks")
		span.RecordError(err)
		return nil, err
	}
	if err := s.reconcileVolumes(ctx, cli, proj, result); err != nil {
		span.SetStatus(codes.Error, "reconcile volumes")
		span.RecordError(err)
		return nil, err
	}

	// Only after the pull: a failed pull must leave the old containers
	// and their data untouched.
	copies, err := s.adoptStagedBindData(ctx, cli, proj)
	result.BindCopies = copies
	if err != nil {
		deployErr = err
		return result, deployErr
	}

	// Phase 2 — tear down + recreate per service. Pulls already happened
	// in phase 1, so deployService never touches the registry.
	for i, name := range names {
		warnings, err := WaitDependencies(ctx, cli, proj, name)
		result.Warnings = append(result.Warnings, warnings...)
		var sr *ServiceResult
		if err == nil {
			if sr, err = s.deployService(ctx, cli, proj, proj.Services[name], netNames, i+1); err != nil {
				err = fmt.Errorf("service %s: %w", name, err)
			}
		}
		if err != nil && ctx.Err() == nil && onlyOptional(proj, name) {
			slog.Warn("optional dependency failed, deploying on", "stack", proj.Name, "service", name, "err", err)
			result.Warnings = append(result.Warnings, err.Error())
			continue
		}
		if err != nil {
			span.SetStatus(codes.Error, "service "+name)
			span.RecordError(err)
			deployErr = err
			return nil, deployErr
		}
		result.Services = append(result.Services, *sr)
	}
	res = result
	return result, nil
}

func (s *Service) deployWithLibrary(ctx context.Context, cli *client.Client, proj *composetypes.Project, order []string, res *DeployResult) error {
	release, err := lockStack(ctx, proj.Name)
	if err != nil {
		return err
	}
	defer release()
	if res.BindCopies, err = s.adoptStagedBindData(ctx, cli, proj); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, deployLimit)
	defer cancel()
	return s.libraryDeploy(ctx, cli, proj, order, res)
}

func ignoredReplicas(proj *composetypes.Project) []string {
	var out []string
	for name, svc := range proj.Services {
		if svc.Deploy != nil && svc.Deploy.Replicas != nil && *svc.Deploy.Replicas != 1 {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// neededImage is an image a deploy needs on the host, with the step of the
// service it is for.
type neededImage struct {
	service  string
	ref      string
	platform string
	always   bool
	step     int
}

// neededImages lists the images of the services in deploy order. Only the
// compose engine runs hooks, mounts images and honours platform:.
func neededImages(proj *composetypes.Project, names []string, engine Engine) []neededImage {
	var out []neededImage
	add := func(img neededImage) {
		if img.ref == "" {
			return
		}
		if i := slices.IndexFunc(out, func(o neededImage) bool { return o.ref == img.ref && o.platform == img.platform }); i >= 0 {
			out[i].always = out[i].always || img.always
			return
		}
		out = append(out, img)
	}
	for i, name := range names {
		svc := proj.Services[name]
		always := strings.EqualFold(svc.PullPolicy, "always")
		if engine == EngineClassic {
			out = append(out, neededImage{service: name, ref: svc.Image, always: always, step: i + 1})
			continue
		}
		spec := func(spec *composetypes.ContainerSpec) {
			add(neededImage{service: name, ref: spec.Image, platform: spec.Platform, always: always, step: i + 1})
			for _, v := range spec.Volumes {
				if v.Type == composetypes.VolumeTypeImage {
					add(neededImage{service: name, ref: v.Source, always: always, step: i + 1})
				}
			}
		}
		spec(&svc.ContainerSpec)
		for k := range svc.PreStart {
			spec(&svc.PreStart[k].ContainerSpec)
		}
	}
	return out
}

// isPlatform reports whether a local image is for the platform.
func isPlatform(img client.ImageInspectResult, p ocispec.Platform) bool {
	return img.Os == p.OS && img.Architecture == p.Architecture && (p.Variant == "" || img.Variant == p.Variant)
}

// prePullImages pulls every image that is missing, or that pull_policy:
// always or WithForcePull(ctx) asks for. A pull failure is fatal ONLY when the
// image isn't cached locally — otherwise we log and keep the cached copy.
// Runs before any container is stopped, so an abort here leaves the existing
// deployment intact.
func (s *Service) prePullImages(ctx context.Context, cli *client.Client, proj *composetypes.Project, names []string) error {
	return s.pullNeeded(ctx, cli, proj, names, false)
}

// pullNeeded is prePullImages; with missingOnly it pulls only images that
// are not on the host, so a scale gives new replicas the image the running
// ones have.
func (s *Service) pullNeeded(ctx context.Context, cli *client.Client, proj *composetypes.Project, names []string, missingOnly bool) error {
	for _, img := range neededImages(proj, names, EngineOf(ctx)) {
		opts := client.ImagePullOptions{}
		local, localErr := cli.ImageInspect(ctx, img.ref)
		localMissing := cerrdefs.IsNotFound(localErr)
		if localErr != nil && !localMissing {
			return fmt.Errorf("image inspect %s: %w", img.ref, localErr)
		}
		otherPlatform := false
		if img.platform != "" {
			p, err := platforms.Parse(img.platform)
			if err != nil {
				return fmt.Errorf("%w: service %s: platform: %w", ErrNotDeployable, img.service, err)
			}
			opts.Platforms = []ocispec.Platform{p}
			otherPlatform = !localMissing && !isPlatform(local, p)
		}
		if !localMissing && (missingOnly || !otherPlatform && !ForcePullRequested(ctx) && !img.always) {
			continue
		}
		if s.tracker != nil {
			s.tracker.SetPhase(proj.Name, progressPulling, img.service, img.ref, img.step)
		}
		if err := s.pullImage(ctx, cli, proj.Name, img, opts, !localMissing); err != nil {
			if !localMissing {
				slog.Warn("image pull failed, using cached copy", "image", img.ref, "err", err)
				continue
			}
			return fmt.Errorf("image pull %s: %w", img.ref, err)
		}
	}
	return nil
}

func (s *Service) pullImage(ctx context.Context, cli *client.Client, stack string, img neededImage, opts client.ImagePullOptions, forced bool) error {
	ctx, span := composeTracer.Start(ctx, "compose.pull_image",
		trace.WithAttributes(
			attribute.String("stack", stack),
			attribute.String("service", img.service),
			attribute.String("image", img.ref),
			attribute.Bool("forced", forced),
		))
	defer span.End()
	opts.RegistryAuth = s.resolveImageAuth(ctx, img.ref)
	rc, err := cli.ImagePull(ctx, img.ref, opts)
	if err == nil {
		err = docker.ReadPullStream(rc, operations.RegistryAuthSecrets(opts.RegistryAuth))
		_ = rc.Close()
	}
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

func (s *Service) Stop(ctx context.Context, stackName string) error {
	if s.docker == nil {
		return errors.New("docker unavailable")
	}
	cli := s.docker.Raw()
	if EngineOf(ctx) == EngineCompose {
		return libraryDown(ctx, cli, stackName)
	}
	list, err := listProjectContainers(ctx, cli, stackName)
	if err != nil {
		return err
	}
	sortForStop(list)
	for _, c := range list {
		_, _ = cli.ContainerStop(ctx, c.ID, client.ContainerStopOptions{})
		if _, err := cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("remove %s: %w", c.ID[:12], err)
		}
	}
	return nil
}

func (s *Service) Status(ctx context.Context, stackName string) ([]StatusEntry, error) {
	if s.docker == nil {
		return nil, errors.New("docker unavailable")
	}
	list, err := listProjectContainers(ctx, s.docker.Raw(), stackName)
	if err != nil {
		return nil, err
	}
	list = replicasOf(slices.DeleteFunc(list, isHook))
	completed := completedServices(list)
	out := make([]StatusEntry, 0, len(list))
	for _, c := range list {
		out = append(out, StatusEntry{
			Service:     c.Labels[LabelService],
			ContainerID: c.ID,
			State:       string(c.State),
			Status:      c.Status,
			Image:       c.Image,
			Completed:   completed[c.Labels[LabelService]],
			Adopted:     c.Labels[composeapi.ConfigHashLabel] != "" && c.Labels[LabelManaged] != "",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out, nil
}

// -----------------------------------------------------------------------------
// reconcile helpers
// -----------------------------------------------------------------------------

// reconcileNetworks creates project-scoped networks that don't exist yet and
// returns a map of compose-network-key → actual docker network name.
func (s *Service) reconcileNetworks(ctx context.Context, cli *client.Client, proj *composetypes.Project, res *DeployResult) (map[string]string, error) {
	out := make(map[string]string, len(proj.Networks))
	for key, net := range proj.Networks {
		actualName := net.Name
		if actualName == "" {
			actualName = proj.Name + "_" + key
		}
		out[key] = actualName

		if bool(net.External) {
			continue
		}
		if _, err := cli.NetworkInspect(ctx, actualName, client.NetworkInspectOptions{}); err == nil {
			res.Networks = append(res.Networks, ResourceResult{Name: actualName, Created: false})
			continue
		} else if !cerrdefs.IsNotFound(err) {
			return nil, fmt.Errorf("network inspect %s: %w", actualName, err)
		}

		labels, err := withTrackingLabels("network", key, trackingLabels(proj), net.Labels)
		if err != nil {
			return nil, err
		}
		driver := net.Driver
		if driver == "" {
			driver = "bridge"
		}
		if _, err := cli.NetworkCreate(ctx, actualName, client.NetworkCreateOptions{
			Driver:     driver,
			Internal:   net.Internal,
			Attachable: net.Attachable,
			Labels:     labels,
			Options:    net.DriverOpts,
		}); err != nil {
			return nil, fmt.Errorf("network create %s: %w", actualName, err)
		}
		res.Networks = append(res.Networks, ResourceResult{Name: actualName, Created: true})
	}
	return out, nil
}

func (s *Service) reconcileVolumes(ctx context.Context, cli *client.Client, proj *composetypes.Project, res *DeployResult) error {
	for key, vol := range proj.Volumes {
		actualName := vol.Name
		if actualName == "" {
			actualName = proj.Name + "_" + key
		}
		if bool(vol.External) {
			continue
		}
		if _, err := cli.VolumeInspect(ctx, actualName, client.VolumeInspectOptions{}); err == nil {
			res.Volumes = append(res.Volumes, ResourceResult{Name: actualName, Created: false})
			continue
		} else if !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("volume inspect %s: %w", actualName, err)
		}

		labels, err := withTrackingLabels("volume", key, trackingLabels(proj), vol.Labels)
		if err != nil {
			return err
		}
		driver := vol.Driver
		if driver == "" {
			driver = "local"
		}
		if _, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{
			Name:       actualName,
			Driver:     driver,
			DriverOpts: vol.DriverOpts,
			Labels:     labels,
		}); err != nil {
			return fmt.Errorf("volume create %s: %w", actualName, err)
		}
		res.Volumes = append(res.Volumes, ResourceResult{Name: actualName, Created: true})
	}
	return nil
}

// -----------------------------------------------------------------------------
// per-service deployment
// -----------------------------------------------------------------------------

func (s *Service) deployService(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig, netNames map[string]string, step int) (*ServiceResult, error) {
	track := func(phase string) {
		if s.tracker != nil {
			s.tracker.SetPhase(proj.Name, phase, svc.Name, svc.Image, step)
		}
	}

	replicas, err := replicaPlan(ctx, cli, proj, svc)
	if err != nil {
		return nil, err
	}
	var firstID string
	for i, rp := range replicas {
		id, err := s.replaceReplica(ctx, cli, proj, svc, netNames, rp, i+1, track)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			firstID = id
		}
	}
	return &ServiceResult{Name: svc.Name, ContainerID: firstID, Image: svc.Image}, nil
}

// plannedReplica is one container a deploy creates, with the containers
// it replaces.
type plannedReplica struct {
	name string
	old  []container.Summary
}

// replicaPlan keeps the number of replicas a service has, so a deploy
// renews every replica with the new config. A service with
// container_name or without containers gets one.
func replicaPlan(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig) ([]plannedReplica, error) {
	existing, err := listServiceContainers(ctx, cli, proj.Name, svc.Name)
	if err != nil {
		return nil, err
	}
	existing = replicasOf(existing)
	if svc.ContainerName != "" {
		old := slices.DeleteFunc(existing, func(c container.Summary) bool { return !slices.Contains(c.Names, "/"+svc.ContainerName) })
		return []plannedReplica{{name: svc.ContainerName, old: old}}, nil
	}
	sortByReplicaIndex(existing, proj.Name, svc.Name)
	n := min(max(len(existing), 1), maxReplicas)
	plan := make([]plannedReplica, n)
	for i := range plan {
		plan[i].name = replicaName(proj.Name, svc.Name, i+1)
		if i < len(existing) {
			plan[i].old = []container.Summary{existing[i]}
		}
	}
	return plan, nil
}

// maxReplicas is the most replicas a service runs on a host.
const maxReplicas = 100

// ownedBy refuses a container that compose labels as part of another
// stack or service: replica names of different stacks can collide
// ("a" + "b-c" and "a-b" + "c" both give "a-b-c-1").
func ownedBy(cfg *container.Config, stack, service string) error {
	if cfg == nil {
		return nil
	}
	p, ok := cfg.Labels[LabelProject]
	if !ok {
		return nil
	}
	if p != stack || cfg.Labels[LabelService] != service {
		return fmt.Errorf("name is taken by service %s of stack %s", cfg.Labels[LabelService], p)
	}
	return nil
}

// removeContainer stops and removes a container; one already gone is fine.
func removeContainer(ctx context.Context, cli *client.Client, id string) error {
	_, _ = cli.ContainerStop(ctx, id, client.ContainerStopOptions{})
	if _, err := cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return err
	}
	return nil
}

func replicaName(stack, service string, index int) string {
	return fmt.Sprintf("%s-%s-%d", stack, service, index)
}

// replaceReplica creates the replica in place of the containers rp replaces
// and any container holding its name, then starts it and waits until
// it is healthy, so the other replicas keep serving meanwhile.
func (s *Service) replaceReplica(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig, netNames map[string]string, rp plannedReplica, index int, track func(string)) (string, error) {
	existing, err := cli.ContainerInspect(ctx, rp.name, client.ContainerInspectOptions{})
	nameTaken := err == nil
	if nameTaken {
		if err := ownedBy(existing.Container.Config, proj.Name, svc.Name); err != nil {
			return "", fmt.Errorf("%s: %w", rp.name, err)
		}
	}

	cfg, hostCfg, netCfg, err := replicaContainerConfig(ctx, cli, proj, svc, netNames, index)
	if err != nil {
		return "", err
	}
	var volumes []container.MountPoint
	var old []string
	for _, c := range rp.old {
		volumes = append(volumes, c.Mounts...)
		old = append(old, c.ID)
	}
	if nameTaken && !slices.Contains(old, existing.Container.ID) {
		// A container without compose labels gives way, but its data is
		// not this service's.
		if len(old) == 0 && existing.Container.Config != nil && existing.Container.Config.Labels[LabelProject] == proj.Name {
			volumes = existing.Container.Mounts
		}
		old = append(old, existing.Container.ID)
	}
	if err := keepAnonymousVolumes(ctx, cli, volumes, svc.Image, hostCfg); err != nil {
		return "", fmt.Errorf("%s: %w", rp.name, err)
	}

	startCtx, startSpan := composeTracer.Start(ctx, "compose.start_container",
		trace.WithAttributes(
			attribute.String("stack", proj.Name),
			attribute.String("service", svc.Name),
			attribute.String("image", svc.Image),
			attribute.String("container.name", rp.name),
		))
	defer startSpan.End()

	track(progressCreating)
	id, err := createInPlace(startCtx, cli, client.ContainerCreateOptions{Config: cfg, HostConfig: hostCfg, NetworkingConfig: netCfg, Name: rp.name}, old)
	if err != nil {
		startSpan.SetStatus(codes.Error, "create")
		startSpan.RecordError(err)
		return "", err
	}
	track(progressStarting)
	startSpan.SetAttributes(attribute.String("container.id", id))
	if _, err := cli.ContainerStart(context.WithoutCancel(startCtx), id, client.ContainerStartOptions{}); err != nil {
		startSpan.SetStatus(codes.Error, "start")
		startSpan.RecordError(err)
		return "", fmt.Errorf("container start %s: %w", rp.name, err)
	}
	track(progressHealthwait)
	if err := waitReady(startCtx, cli, proj, svc, id); err != nil {
		startSpan.SetStatus(codes.Error, "not ready")
		startSpan.RecordError(err)
		return "", fmt.Errorf("%s did not become ready: %w", rp.name, err)
	}
	return id, nil
}

// Replicas after the first get unless-stopped when the service sets no
// restart policy: without it a crashed extra replica stays down until
// the next scale.
func replicaContainerConfig(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig, netNames map[string]string, index int) (*container.Config, *container.HostConfig, *dnetwork.NetworkingConfig, error) {
	cfg, hostCfg, netCfg, err := joinedContainerConfig(ctx, cli, proj, svc, netNames)
	if err != nil {
		return nil, nil, nil, err
	}
	if index > 1 && (hostCfg.RestartPolicy.Name == "" || hostCfg.RestartPolicy.Name == "no") {
		hostCfg.RestartPolicy.Name = "unless-stopped"
	}
	return cfg, hostCfg, netCfg, nil
}

// joinedContainerConfig is serviceToContainerConfig with a
// `network_mode: service:` resolved to the container that runs now.
func joinedContainerConfig(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig, netNames map[string]string) (*container.Config, *container.HostConfig, *dnetwork.NetworkingConfig, error) {
	if EngineOf(ctx) == EngineCompose {
		o, err := libraryContainerConfig(ctx, cli, proj, svc)
		if err != nil {
			return nil, nil, nil, err
		}
		return o.Config, o.HostConfig, o.NetworkingConfig, nil
	}
	svc, err := joinNetworkOwner(ctx, cli, proj.Name, svc)
	if err != nil {
		return nil, nil, nil, err
	}
	return serviceToContainerConfig(proj, svc, netNames)
}

func serviceToContainerConfig(proj *composetypes.Project, svc composetypes.ServiceConfig, netNames map[string]string) (*container.Config, *container.HostConfig, *dnetwork.NetworkingConfig, error) {
	// Environment: compose uses MappingWithEquals (map[string]*string); nil means "inherit".
	env := make([]string, 0, len(svc.Environment))
	for k, v := range svc.Environment {
		if v == nil {
			continue
		}
		env = append(env, k+"="+*v)
	}
	sort.Strings(env)

	// Ports.
	exposed := dnetwork.PortSet{}
	bindings := dnetwork.PortMap{}
	for _, p := range svc.Ports {
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		port, err := dnetwork.ParsePort(fmt.Sprintf("%d/%s", p.Target, proto))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("port %d/%s: %w", p.Target, proto, err)
		}
		var hostIP netip.Addr
		if p.HostIP != "" {
			if hostIP, err = netip.ParseAddr(p.HostIP); err != nil {
				return nil, nil, nil, fmt.Errorf("port %d/%s: host ip: %w", p.Target, proto, err)
			}
		}
		exposed[port] = struct{}{}
		bindings[port] = append(bindings[port], dnetwork.PortBinding{
			HostIP:   hostIP,
			HostPort: p.Published,
		})
	}

	// Volumes → split into bind strings and named-volume mounts.
	var binds []string
	var mounts []mount.Mount
	for _, v := range svc.Volumes {
		switch v.Type {
		case composetypes.VolumeTypeBind, "":
			// Default short form is already bind. compose-go sets Type="".
			if v.Source == "" {
				continue
			}
			bind := fmt.Sprintf("%s:%s", v.Source, v.Target)
			if v.ReadOnly {
				bind += ":ro"
			}
			binds = append(binds, bind)
		case composetypes.VolumeTypeVolume:
			source := v.Source
			if vol, ok := proj.Volumes[v.Source]; ok {
				if vol.Name != "" {
					source = vol.Name
				} else {
					source = proj.Name + "_" + v.Source
				}
			}
			mounts = append(mounts, mount.Mount{
				Type:     mount.TypeVolume,
				Source:   source,
				Target:   v.Target,
				ReadOnly: v.ReadOnly,
			})
		case composetypes.VolumeTypeTmpfs:
			mounts = append(mounts, mount.Mount{Type: mount.TypeTmpfs, Target: v.Target})
		default:
			return nil, nil, nil, fmt.Errorf("unsupported volume type %q", v.Type)
		}
	}

	labels, err := withTrackingLabels(kindService, svc.Name, serviceTrackingLabels(proj, svc.Name), svc.Labels)
	if err != nil {
		return nil, nil, nil, err
	}

	delete(labels, LabelDependsOn)
	if deps := dependsOnLabel(proj, svc); deps != "" {
		labels[LabelDependsOn] = deps
	}

	cfg := &container.Config{
		Image:        svc.Image,
		Env:          env,
		Cmd:          []string(svc.Command),
		Entrypoint:   []string(svc.Entrypoint),
		Labels:       labels,
		ExposedPorts: exposed,
		User:         svc.User,
		WorkingDir:   svc.WorkingDir,
		Hostname:     svc.Hostname,
		Tty:          svc.Tty,
		OpenStdin:    svc.StdinOpen,
		Healthcheck:  composeHealthToDocker(svc.HealthCheck),
	}

	hostCfg := &container.HostConfig{
		PortBindings:   bindings,
		Binds:          binds,
		Mounts:         mounts,
		Privileged:     svc.Privileged,
		ReadonlyRootfs: svc.ReadOnly,
		CapAdd:         svc.CapAdd,
		CapDrop:        svc.CapDrop,
	}
	if hostCfg.RestartPolicy, err = restartPolicy(svc.Restart); err != nil {
		return nil, nil, nil, err
	}
	if svc.NetworkMode != "" {
		hostCfg.NetworkMode = container.NetworkMode(svc.NetworkMode)
	}

	netCfg := &dnetwork.NetworkingConfig{}
	if len(svc.Networks) > 0 {
		netCfg.EndpointsConfig = make(map[string]*dnetwork.EndpointSettings, len(svc.Networks))
		// Deterministic — pick lowest-priority-sort network for the initial
		// attach; additional networks would need a post-create connect which
		// we'll add later.
		keys := svc.NetworksByPriority()
		for _, k := range keys {
			actual, ok := netNames[k]
			if !ok {
				actual = proj.Name + "_" + k
			}
			endpoint := &dnetwork.EndpointSettings{}
			// Mirror Docker Compose CLI default: every replica of a service
			// shares the service name as a network alias so Docker's embedded
			// DNS round-robins across them. Without this, scaling `app` to 3
			// replicas gives three containers that are only reachable by
			// their full `<stack>-<service>-<N>` name, defeating load
			// distribution for in-network callers.
			aliases := []string{svc.Name}
			if nc := svc.Networks[k]; nc != nil {
				for _, a := range nc.Aliases {
					if a != svc.Name {
						aliases = append(aliases, a)
					}
				}
			}
			endpoint.Aliases = aliases
			netCfg.EndpointsConfig[actual] = endpoint
		}
	}

	return cfg, hostCfg, netCfg, nil
}

// restartPolicy parses `restart:`, including the retry limit of
// `on-failure:<n>`.
func restartPolicy(restart string) (container.RestartPolicy, error) {
	name, count, limited := strings.Cut(restart, ":")
	p := container.RestartPolicy{Name: container.RestartPolicyMode(name)}
	if limited {
		n, err := strconv.Atoi(count)
		if err != nil || n < 0 || p.Name != container.RestartPolicyOnFailure {
			return p, fmt.Errorf("restart: %q is not a restart policy", restart)
		}
		p.MaximumRetryCount = n
	}
	return p, nil
}

// isHook reports whether c runs a pre_start hook. It has the labels of the
// service but is none of its replicas. The hook label alone doesn't tell:
// an image can bring one along.
func isHook(c container.Summary) bool { return c.Labels[composeapi.HookIndexLabel] != "" }

// IsReplica reports whether c is a replica of a service of stack, not a
// hook or a one-off container.
func IsReplica(c container.Summary, stack string) bool {
	return c.Labels[LabelProject] == stack && c.Labels[LabelService] != "" && !isHook(c) && c.Labels[composeapi.OneoffLabel] != "True"
}

func listProjectContainers(ctx context.Context, cli *client.Client, stackName string) ([]container.Summary, error) {
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", LabelProject+"="+stackName)})
	if err != nil {
		return nil, err
	}
	// Sanity: filter again locally in case the daemon returns something unexpected.
	out := list.Items[:0]
	for _, c := range list.Items {
		if strings.EqualFold(c.Labels[LabelProject], stackName) {
			out = append(out, c)
		}
	}
	return out, nil
}
