package compose

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// LabelSwap marks a container createInPlace made to replace others: its
// parked name and the containers it replaces. See Interrupted.
const LabelSwap = "dockmesh.swap"

// swapMark is the content of LabelSwap: "<parked name> <old id>[+] ...",
// with + for a container that ran when the swap started.
type swapMark struct {
	parked string
	old    []swapOld
	// final is set for a replacement of the compose engine, which carries no
	// LabelSwap.
	final string
}

type swapOld struct {
	id string
	up bool
}

func (m swapMark) name() string {
	if m.final != "" {
		return m.final
	}
	return m.parked[:strings.LastIndex(m.parked, parkedInfix)]
}

func (m swapMark) String() string {
	parts := []string{m.parked}
	for _, o := range m.old {
		if o.up {
			parts = append(parts, o.id+"+")
		} else {
			parts = append(parts, o.id)
		}
	}
	return strings.Join(parts, " ")
}

func parseSwapMark(labels map[string]string) (swapMark, bool) {
	parts := strings.Fields(labels[LabelSwap])
	if len(parts) < 2 || !strings.Contains(parts[0], parkedInfix) {
		return swapMark{}, false
	}
	m := swapMark{parked: parts[0]}
	for _, p := range parts[1:] {
		id, up := strings.CutSuffix(p, "+")
		m.old = append(m.old, swapOld{id: id, up: up})
	}
	return m, true
}

// swapOf returns the swap that created a container: from its LabelSwap, or
// from the name and labels the compose engine gives a replacement.
func swapOf(name string, labels map[string]string) (swapMark, bool) {
	if m, ok := parseSwapMark(labels); ok {
		return m, true
	}
	name = strings.TrimPrefix(name, "/")
	if final, old, ok := libraryReplacement(name, labels); ok {
		// The library stops the old container only once this one exists.
		return swapMark{parked: name, final: final, old: []swapOld{{id: old, up: true}}}, true
	}
	if labels[composeapi.ContainerReplaceLabel] != "" && labels[LabelManaged] != "" {
		return swapMark{final: name}, true
	}
	return swapMark{}, false
}

// withSwapMark returns a copy of cfg that carries m.
func withSwapMark(cfg *container.Config, m swapMark) *container.Config {
	out := *cfg
	out.Labels = maps.Clone(cfg.Labels)
	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	out.Labels[LabelSwap] = m.String()
	return &out
}

// swapLocks has a mutex per container name. Whoever swaps or resolves the
// container of that name holds it: on an agent a deploy goes on after its
// connection broke, while the server already lets the next one in.
var swapLocks sync.Map

func swapLock(name string) *sync.Mutex {
	mu, _ := swapLocks.LoadOrStore(name, new(sync.Mutex))
	return mu.(*sync.Mutex)
}

// Interrupted reports whether c looks like the new container of a swap
// that never finished: it has its parked name, or its final name without
// ever being started.
func Interrupted(c container.Summary) bool {
	m, ok := swapOf(containerName(c), c.Labels)
	if !ok {
		return false
	}
	return (m.parked != "" && slices.Contains(c.Names, "/"+m.parked)) ||
		(c.State == container.StateCreated && slices.Contains(c.Names, "/"+m.name()))
}

// Outcomes of an interrupted swap.
const (
	SwapFinished = "finished" // the new container took over
	SwapUndone   = "undone"   // the new container was removed
	// SwapSkipped: someone else works on it, or its start failed before.
	// Whatever was reported about it still holds.
	SwapSkipped = "skipped"
)

// InterruptedSwap is what became of one interrupted swap.
type InterruptedSwap struct {
	Service   string `json:"service"`
	Container string `json:"container"`
	// Outcome is empty when the swap is still unresolved; Error says why.
	Outcome string `json:"outcome,omitempty"`
	Error   string `json:"error,omitempty"`
}

// ResolveInterrupted finishes or undoes the swaps of a stack that a crash
// interrupted. Callers hold the stack's lock.
func (s *Service) ResolveInterrupted(ctx context.Context, stack string) ([]InterruptedSwap, error) {
	if s.docker == nil {
		return nil, errors.New("docker unavailable")
	}
	return resolveStack(ctx, s.docker.Raw(), stack, false)
}

// resolveStack is ResolveInterrupted. locked says that the caller holds the
// stack's lock of the compose engine; without it, containers of a deploy
// that is still running are left alone.
func resolveStack(ctx context.Context, cli *client.Client, stack string, locked bool) ([]InterruptedSwap, error) {
	if !locked {
		mu := stackLock(stack)
		if !mu.TryLock() {
			return nil, nil
		}
		defer mu.Unlock()
	}
	list, err := listProjectContainers(ctx, cli, stack)
	if err != nil {
		return nil, err
	}
	list = slices.DeleteFunc(list, func(c container.Summary) bool { return !Interrupted(c) })
	// Oldest first: a later swap may replace the container of an earlier one.
	slices.SortFunc(list, func(a, b container.Summary) int { return cmp.Compare(a.Created, b.Created) })
	var out []InterruptedSwap
	for _, c := range list {
		m, _ := swapOf(containerName(c), c.Labels)
		outcome, err := resolveSwap(ctx, cli, c.ID, m)
		if outcome == "" && err == nil {
			continue
		}
		r := InterruptedSwap{Service: c.Labels[LabelService], Container: m.name(), Outcome: outcome}
		if err != nil {
			r.Error = err.Error()
		}
		out = append(out, r)
	}
	return out, nil
}

// presentOld is a replaced container that still exists.
type presentOld struct {
	*container.InspectResponse
	up bool
}

// resolveSwap undoes the swap that created container id while all old
// containers are intact or another one has taken over the name and the
// volumes. Otherwise it finishes the swap, since only the new container
// still holds the anonymous volumes. An empty outcome without an error
// means there is nothing left to resolve.
func resolveSwap(ctx context.Context, cli *client.Client, id string, m swapMark) (outcome string, err error) {
	mu := swapLock(m.name())
	if !mu.TryLock() {
		return SwapSkipped, nil
	}
	defer mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), swapWait)
	defer cancel()

	// Only now: the swap may have finished since the container was listed.
	c, err := inspectIfThere(ctx, cli, id)
	if c == nil {
		return "", err
	}
	neverStarted := c.State != nil && c.State.Status == container.StateCreated
	switch strings.TrimPrefix(c.Name, "/") {
	case m.name():
		if !neverStarted {
			return "", nil
		}
		// Docker keeps the error of a failed start: that one was tried.
		if c.State.Error != "" {
			return SwapSkipped, nil
		}
		return startSwapped(ctx, cli, c, m.name())
	case m.parked:
	default:
		return "", nil
	}

	var present []presentOld
	lost := false
	for _, o := range m.old {
		old, err := inspectIfThere(ctx, cli, o.id)
		if err != nil {
			return "", err
		}
		if old == nil {
			lost = true
			continue
		}
		present = append(present, presentOld{old, o.up})
		// Docker died while it removed this one; it can't be started again.
		if old.State != nil && (old.State.Dead || old.State.Status == container.StateRemoving) {
			lost = true
		}
	}
	if !lost {
		if !neverStarted {
			return "", fmt.Errorf("%s was started by hand; stop the one you don't need and remove it", m.parked)
		}
		return undoSwap(ctx, cli, c, m, present)
	}

	holder, err := inspectIfThere(ctx, cli, m.name())
	if err != nil {
		return "", err
	}
	if holder != nil && !slices.ContainsFunc(present, func(p presentOld) bool { return p.ID == holder.ID }) {
		if holder.ID == c.ID || !neverStarted || !sameService(holder, c) || !holdsVolumes(holder, c) {
			return "", fmt.Errorf("%s is kept: another container is called %s and can't be confirmed as its replacement", m.parked, m.name())
		}
		if err := removeContainer(ctx, cli, id); err != nil {
			return "", fmt.Errorf("remove %s: %w", m.parked, err)
		}
		return SwapUndone, nil
	}
	return finishSwap(ctx, cli, c, m, present)
}

// undoSettle is how long an old container must stay up before the new one,
// whose mark is the only trace of the swap, is removed.
var undoSettle = 2 * time.Second

// undoSwap brings the old containers back up and removes the new one. One
// that is running may still be about to exit from the stop that came
// before the crash; a restart waits for that. When Docker goes away or
// stops a container again meanwhile, the swap stays open for the next look;
// one that was started before and stopped again is reported instead.
func undoSwap(ctx context.Context, cli *client.Client, c *container.InspectResponse, m swapMark, old []presentOld) (string, error) {
	var errs []error
	open := false
	for _, o := range old {
		tried := startedSince(o.InspectResponse, c)
		if !o.up || tried && o.State.Running {
			continue
		}
		if !sameService(o.InspectResponse, c) {
			errs = append(errs, errors.New("a container it was to replace doesn't belong to this service and may be stopped"))
			continue
		}
		if _, err := cli.ContainerRestart(ctx, o.ID, client.ContainerRestartOptions{}); err != nil {
			errs = append(errs, fmt.Errorf("start %s: %w", strings.TrimPrefix(o.Name, "/"), err))
			open = open || !tried || client.IsErrConnectionFailed(err)
			continue
		}
		up, err := staysUp(ctx, cli, o.ID)
		if err != nil {
			errs = append(errs, err)
			open = true
		} else if !up {
			errs = append(errs, fmt.Errorf("%s stopped right after it was started", strings.TrimPrefix(o.Name, "/")))
			open = open || !tried
		}
	}
	if open {
		return "", errors.Join(errs...)
	}
	// The restart may have used up the time.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), swapWait)
	defer cancel()
	if err := removeContainer(ctx, cli, c.ID); err != nil {
		return "", errors.Join(append(errs, fmt.Errorf("remove %s: %w", m.parked, err))...)
	}
	return SwapUndone, errors.Join(errs...)
}

// staysUp reports whether container id keeps running for undoSettle. One
// that Docker restarts by its policy counts as running.
func staysUp(ctx context.Context, cli *client.Client, id string) (bool, error) {
	deadline := time.Now().Add(undoSettle)
	for {
		c, err := inspectIfThere(ctx, cli, id)
		if err != nil {
			return false, err
		}
		if c == nil || c.State == nil || !c.State.Running && !c.State.Restarting {
			return false, nil
		}
		if time.Now().After(deadline) {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(undoSettle / 8):
		}
	}
}

// startedSince reports whether old was started after c was created: by an
// undo that didn't get to its end.
func startedSince(old, c *container.InspectResponse) bool {
	if old.State == nil {
		return false
	}
	started, err := time.Parse(time.RFC3339Nano, old.State.StartedAt)
	if err != nil {
		return false
	}
	created, err := time.Parse(time.RFC3339Nano, c.Created)
	return err == nil && started.After(created)
}

// finishSwap removes what is left of the old containers and puts the new
// one in their place.
func finishSwap(ctx context.Context, cli *client.Client, c *container.InspectResponse, m swapMark, old []presentOld) (string, error) {
	for _, o := range old {
		// The label is not proof enough to remove what another stack owns.
		if !sameService(o.InspectResponse, c) {
			return "", fmt.Errorf("%s is kept: a container it was to replace doesn't belong to this service", m.parked)
		}
	}
	for _, o := range old {
		if err := removeContainer(ctx, cli, o.ID); err != nil {
			return "", fmt.Errorf("remove %s: %w", strings.TrimPrefix(o.Name, "/"), err)
		}
	}
	if _, err := cli.ContainerRename(ctx, c.ID, client.ContainerRenameOptions{NewName: m.name()}); err != nil {
		return "", fmt.Errorf("rename %s to %s: %w", m.parked, m.name(), err)
	}
	return startSwapped(ctx, cli, c, m.name())
}

func startSwapped(ctx context.Context, cli *client.Client, c *container.InspectResponse, name string) (string, error) {
	if c.Config.Labels[LabelDeployStarts] != "" {
		return SwapFinished, fmt.Errorf("%s is not started: deploy the stack again, which also runs its hooks and copies in its secrets and configs", name)
	}
	if _, err := cli.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
		return SwapFinished, fmt.Errorf("start %s: %w", name, err)
	}
	return SwapFinished, nil
}

// inspectIfThere returns nil without an error for a container that is gone.
func inspectIfThere(ctx context.Context, cli *client.Client, ref string) (*container.InspectResponse, error) {
	res, err := cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", ref, err)
	}
	if res.Container.Config == nil {
		return nil, fmt.Errorf("inspect %s returned no configuration", ref)
	}
	return &res.Container, nil
}

func sameService(a, b *container.InspectResponse) bool {
	return a.Config.Labels[LabelProject] != "" &&
		a.Config.Labels[LabelProject] == b.Config.Labels[LabelProject] &&
		a.Config.Labels[LabelService] == b.Config.Labels[LabelService]
}

// holdsVolumes reports whether holder mounts every anonymous volume c took
// over from the containers it replaces.
func holdsVolumes(holder, c *container.InspectResponse) bool {
	if c.HostConfig == nil {
		return false
	}
	for _, m := range c.HostConfig.Mounts {
		if m.Type != mount.TypeVolume || !docker.IsAnonymousVolume(m.Source) {
			continue
		}
		if !slices.ContainsFunc(holder.Mounts, func(h container.MountPoint) bool { return h.Name == m.Source }) {
			return false
		}
	}
	return true
}
