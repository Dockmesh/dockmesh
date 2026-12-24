package compose

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// LabelDependsOn holds a container's dependencies in docker compose's
// format (`db:service_healthy:false,cache:service_started:true`), so a
// stop knows the order without the compose file.
const LabelDependsOn = "com.docker.compose.depends_on"

// finishWait bounds one wait for a service others need finished. A single
// wait fits into the 15 minutes the server gives an agent's deploy.
const finishWait = 10 * time.Minute

// dependencies returns what svc depends on, including the service whose
// network it shares. Optional dependencies that are not part of the
// project are left out.
func dependencies(proj *composetypes.Project, svc composetypes.ServiceConfig) map[string]composetypes.ServiceDependency {
	out := make(map[string]composetypes.ServiceDependency, len(svc.DependsOn)+1)
	for name, d := range svc.DependsOn {
		if _, ok := proj.Services[name]; !ok && !d.Required {
			continue
		}
		out[name] = d
	}
	if owner, ok := networkOwner(svc); ok {
		d, declared := out[owner]
		if !declared {
			d.Condition = composetypes.ServiceConditionStarted
		}
		d.Required, d.Restart = true, true
		out[owner] = d
	}
	return out
}

// deployOrder returns the services with every dependency before its
// dependents; services that don't depend on each other are in
// alphabetical order.
func deployOrder(proj *composetypes.Project) ([]string, error) {
	waiting := make(map[string]map[string]bool, len(proj.Services))
	for name, svc := range proj.Services {
		waiting[name] = map[string]bool{}
		for dep := range dependencies(proj, svc) {
			if _, ok := proj.Services[dep]; !ok {
				return nil, fmt.Errorf("service %s depends on %s, which is not a service of this stack", name, dep)
			}
			waiting[name][dep] = true
		}
	}
	order := make([]string, 0, len(waiting))
	for len(waiting) > 0 {
		next := ""
		for _, name := range slices.Sorted(maps.Keys(waiting)) {
			if len(waiting[name]) == 0 {
				next = name
				break
			}
		}
		if next == "" {
			return nil, fmt.Errorf("services depend on each other in a circle: %s", strings.Join(slices.Sorted(maps.Keys(waiting)), ", "))
		}
		order = append(order, next)
		delete(waiting, next)
		for _, deps := range waiting {
			delete(deps, next)
		}
	}
	return order, nil
}

// ErrNotDeployable marks a compose file a deploy refuses before it
// changes anything. An agent returns errors as text, so the API layer
// matches on the wording.
var ErrNotDeployable = errors.New("compose file can't be deployed")

// checkProject refuses what can't be deployed as written, before any
// container is touched, and returns the start order.
func checkProject(proj *composetypes.Project, engine Engine) ([]string, error) {
	if engine == EngineCompose {
		if err := checkRefused(proj); err != nil {
			return nil, err
		}
	}
	order, err := deployOrder(proj)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotDeployable, err)
	}
	for _, name := range order {
		svc := proj.Services[name]
		if svc.Image == "" {
			return nil, fmt.Errorf("%w: service %s: image is required; Dockmesh doesn't build images", ErrNotDeployable, name)
		}
		if err := checkNetworkMode(svc); err != nil {
			return nil, fmt.Errorf("%w: service %s: %w", ErrNotDeployable, name, err)
		}
		deps := dependencies(proj, svc)
		for _, dep := range slices.Sorted(maps.Keys(deps)) {
			switch deps[dep].Condition {
			case "", composetypes.ServiceConditionStarted, composetypes.ServiceConditionHealthy:
			case composetypes.ServiceConditionCompletedSuccessfully:
				if r := proj.Services[dep].Restart; r == "always" || r == "unless-stopped" {
					return nil, fmt.Errorf("%w: service %s waits until %s has finished, but %s has restart: %s and never finishes", ErrNotDeployable, name, dep, dep, r)
				}
			default:
				return nil, fmt.Errorf("%w: service %s: unknown depends_on condition %q", ErrNotDeployable, name, deps[dep].Condition)
			}
		}
	}
	return order, nil
}

// checkHealthchecks refuses service_healthy on a service that has no
// healthcheck, neither in the compose file nor in its image.
// WaitDependencies warns about an optional one.
func checkHealthchecks(ctx context.Context, cli *client.Client, proj *composetypes.Project, order []string) error {
	for _, name := range order {
		deps := dependencies(proj, proj.Services[name])
		for _, dep := range slices.Sorted(maps.Keys(deps)) {
			d := deps[dep]
			if d.Condition != composetypes.ServiceConditionHealthy || !d.Required {
				continue
			}
			ok, err := hasHealthcheck(ctx, cli, proj.Services[dep])
			if err != nil {
				return fmt.Errorf("service %s: %w", dep, err)
			}
			if !ok {
				return fmt.Errorf("%w: service %s waits until %s is healthy, but %s has no healthcheck", ErrNotDeployable, name, dep, dep)
			}
		}
	}
	return nil
}

// missingOptional names the optional dependencies that are not part of
// the project, for example because of a profile.
func missingOptional(proj *composetypes.Project) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		deps := proj.Services[name].DependsOn
		for _, dep := range slices.Sorted(maps.Keys(deps)) {
			if _, ok := proj.Services[dep]; !ok && !deps[dep].Required {
				out = append(out, fmt.Sprintf("service %s depends on %s, which is not deployed", name, dep))
			}
		}
	}
	return out
}

func hasHealthcheck(ctx context.Context, cli *client.Client, svc composetypes.ServiceConfig) (bool, error) {
	if hc := composeHealthToDocker(svc.HealthCheck); hc != nil {
		return hc.Test[0] != "NONE", nil
	}
	img, err := cli.ImageInspect(ctx, svc.Image)
	if err != nil {
		return false, fmt.Errorf("image inspect %s: %w", svc.Image, err)
	}
	return img.Config != nil && HealthFromConfig(img.Config.Healthcheck) != nil, nil
}

// neededAs reports whether a service of the project waits for name with
// the given condition.
func neededAs(proj *composetypes.Project, name, condition string) bool {
	for _, svc := range proj.Services {
		if d, ok := dependencies(proj, svc)[name]; ok && d.Condition == condition {
			return true
		}
	}
	return false
}

// onlyOptional reports whether services depend on name and all of them
// can do without it.
func onlyOptional(proj *composetypes.Project, name string) bool {
	found := false
	for _, svc := range proj.Services {
		d, ok := dependencies(proj, svc)[name]
		if !ok {
			continue
		}
		if d.Required {
			return false
		}
		found = true
	}
	return found
}

// waitReady waits until a new container of svc is what the rest of the
// project needs: finished when a service waits for that, else healthy.
func waitReady(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig, id string) error {
	err := waitReadyRaw(ctx, cli, proj, svc, id)
	if err == nil {
		return nil
	}
	// A restarted container can still run with values the stack no longer has.
	return MaskValues(proj, err, containerValues(ctx, cli, []string{id})...)
}

func waitReadyRaw(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig, id string) error {
	if neededAs(proj, svc.Name, composetypes.ServiceConditionCompletedSuccessfully) {
		return waitFinished(ctx, cli, id, finishWait)
	}
	if composeHealthToDocker(svc.HealthCheck) == nil && neededAs(proj, svc.Name, composetypes.ServiceConditionHealthy) {
		if err := waitHealthyContainer(ctx, cli, id); !errors.Is(err, errNoHealthcheck) {
			return err
		}
	}
	return WaitHealthy(ctx, cli, id, &svc)
}

var errNoHealthcheck = errors.New("it has no healthcheck")

// waitHealthyContainer waits for the healthcheck the container runs,
// which may come from its image.
func waitHealthyContainer(ctx context.Context, cli *client.Client, id string) error {
	res, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect: %w", err)
	}
	if res.Container.Config == nil {
		return errNoHealthcheck
	}
	svc := HealthFromConfig(res.Container.Config.Healthcheck)
	if svc == nil {
		return errNoHealthcheck
	}
	return WaitHealthy(ctx, cli, id, svc)
}

func waitFinished(ctx context.Context, cli *client.Client, id string, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		res, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return fmt.Errorf("inspect: %w", err)
		}
		if st := res.Container.State; st != nil && (st.Status == container.StateExited || st.Status == container.StateDead) {
			if st.ExitCode != 0 {
				return fmt.Errorf("it exited with code %d", st.ExitCode)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("it did not finish within %s", limit)
		}
		if err := sleepCtx(ctx, pollInterval); err != nil {
			return err
		}
	}
}

// ErrDependencyNotReady marks a scale or an update that a dependency
// blocks. Like ErrNotDeployable it crosses the agent as text.
var ErrDependencyNotReady = errors.New("dependency not ready")

// errGone only warns: one-off containers are commonly pruned once they
// have finished, which must not block a scale or an update.
var errGone = errors.New("its container is gone, so whether it succeeded is unknown")

// WaitDependencies waits until what serviceName depends on is in the
// state its conditions ask for. The warnings name optional dependencies
// that are not.
func WaitDependencies(ctx context.Context, cli *client.Client, proj *composetypes.Project, serviceName string) ([]string, error) {
	svc := proj.Services[serviceName]
	deps := dependencies(proj, svc)
	var warnings []string
	for _, dep := range slices.Sorted(maps.Keys(deps)) {
		err := MaskValues(proj, waitDependency(ctx, cli, proj, dep, deps[dep].Condition))
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return warnings, ctx.Err()
		}
		gone := errors.Is(err, errGone)
		err = fmt.Errorf("service %s depends on %s: %w", serviceName, dep, err)
		if deps[dep].Required && !gone {
			return warnings, fmt.Errorf("%w: %w", ErrDependencyNotReady, err)
		}
		warnings = append(warnings, err.Error())
	}
	return warnings, nil
}

// checkBeforeReplace is what a scale, an image update or a rolling update
// of one service needs before it touches a container.
func checkBeforeReplace(ctx context.Context, cli *client.Client, proj *composetypes.Project, svc composetypes.ServiceConfig) error {
	if err := checkNetworkMode(svc); err != nil {
		return fmt.Errorf("service %s: %w", svc.Name, err)
	}
	if err := checkMountLinks(ctx, cli, proj); err != nil {
		return err
	}
	warnings, err := WaitDependencies(ctx, cli, proj, svc.Name)
	for _, w := range warnings {
		slog.Warn("compose dependency", "stack", proj.Name, "detail", w)
	}
	return err
}

func waitDependency(ctx context.Context, cli *client.Client, proj *composetypes.Project, dep, condition string) error {
	all, err := ServiceContainers(ctx, cli, proj.Name, dep)
	if err != nil {
		return err
	}
	cs := slices.DeleteFunc(all, IsParked)
	if condition == composetypes.ServiceConditionCompletedSuccessfully {
		if len(cs) == 0 {
			return errGone
		}
		for _, c := range cs {
			if err := waitFinished(ctx, cli, c.ID, finishWait); err != nil {
				return err
			}
		}
		return nil
	}
	up := slices.DeleteFunc(slices.Clone(cs), func(c container.Summary) bool { return !isUp(c) })
	if condition == composetypes.ServiceConditionHealthy {
		if len(up) == 0 {
			return errors.New("it is not running")
		}
		for _, c := range up {
			if err := waitHealthyContainer(ctx, cli, c.ID); err != nil {
				// It can run with older values than the project has now.
				return MaskValues(proj, err, containerValues(ctx, cli, []string{c.ID})...)
			}
		}
		return nil
	}
	if len(up) == 0 && !slices.ContainsFunc(cs, finished) {
		return errors.New("it is not running")
	}
	return nil
}

func isUp(c container.Summary) bool {
	return c.State == container.StateRunning || c.State == container.StateRestarting || c.State == container.StatePaused
}

// finished reports whether the container exited with code 0. The list
// call has the code only in the status text, `Exited (0) 2 hours ago`.
func finished(c container.Summary) bool {
	return c.State == container.StateExited && strings.HasPrefix(c.Status, "Exited (0)")
}

// dependsOnLabel is the LabelDependsOn value of svc, empty without
// dependencies.
func dependsOnLabel(proj *composetypes.Project, svc composetypes.ServiceConfig) string {
	deps := dependencies(proj, svc)
	parts := make([]string, 0, len(deps))
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		cond := deps[name].Condition
		if cond == "" {
			cond = composetypes.ServiceConditionStarted
		}
		parts = append(parts, fmt.Sprintf("%s:%s:%t", name, cond, deps[name].Restart))
	}
	return strings.Join(parts, ",")
}

// dependsOnOf parses LabelDependsOn into service → condition.
func dependsOnOf(c container.Summary) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(c.Labels[LabelDependsOn], ",") {
		name, rest, _ := strings.Cut(part, ":")
		if name == "" {
			continue
		}
		out[name], _, _ = strings.Cut(rest, ":")
	}
	return out
}

// sortForStop puts every container before the ones it depends on.
// Containers without the label, from before Dockmesh set it, count as
// having no dependencies.
func sortForStop(cs []container.Summary) {
	deps := map[string]map[string]bool{}
	for _, c := range cs {
		name := c.Labels[LabelService]
		if deps[name] == nil {
			deps[name] = map[string]bool{}
		}
		for dep := range dependsOnOf(c) {
			deps[name][dep] = true
		}
	}
	// The label may come from another tool, so a circle must not hang.
	depth := map[string]int{}
	var visit func(name string, path []string) int
	visit = func(name string, path []string) int {
		if d, ok := depth[name]; ok {
			return d
		}
		if slices.Contains(path, name) {
			return 0
		}
		d := 0
		for _, dep := range slices.Sorted(maps.Keys(deps[name])) {
			if _, ok := deps[dep]; ok {
				d = max(d, 1+visit(dep, append(path, name)))
			}
		}
		depth[name] = d
		return d
	}
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		visit(name, nil)
	}
	slices.SortStableFunc(cs, func(a, b container.Summary) int {
		return depth[b.Labels[LabelService]] - depth[a.Labels[LabelService]]
	})
}

// completedServices are the services that other containers of the list
// need finished and whose containers all exited with code 0.
func completedServices(cs []container.Summary) map[string]bool {
	out := map[string]bool{}
	for _, c := range cs {
		for dep, cond := range dependsOnOf(c) {
			if cond == composetypes.ServiceConditionCompletedSuccessfully {
				out[dep] = true
			}
		}
	}
	for _, c := range cs {
		if !finished(c) {
			delete(out, c.Labels[LabelService])
		}
	}
	return out
}

// Settled reports whether every container of a stack is where a deploy
// leaves it: running, or finished when others only wait for it to finish.
func Settled(status []StatusEntry) bool {
	for _, e := range status {
		if e.State != string(container.StateRunning) && !e.Completed {
			return false
		}
	}
	return len(status) > 0
}
