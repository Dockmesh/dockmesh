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

	cerrdefs "github.com/containerd/errdefs"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// LabelSwap is on every container that was created to replace another
// one: its parked name and the containers it replaces. A container still
// called by that parked name belongs to a swap that never finished.
const LabelSwap = "dockmesh.swap"

// swapMark is the content of LabelSwap.
type swapMark struct {
	parked string
	old    []swapOld
}

type swapOld struct {
	id string
	// up: the container ran when the swap started.
	up bool
}

func (m swapMark) name() string {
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

// withSwapMark returns cfg with its LabelSwap set to m.
func withSwapMark(cfg *container.Config, m swapMark) *container.Config {
	out := *cfg
	out.Labels = maps.Clone(cfg.Labels)
	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	out.Labels[LabelSwap] = m.String()
	return &out
}

// runningSwaps holds the parked names of the swaps this process is
// working on, which are not interrupted.
var runningSwaps sync.Map

// Interrupted reports whether c looks like the new container of a swap
// that never finished: it has its parked name, or its final name without
// ever being started.
func Interrupted(c container.Summary) bool {
	m, ok := parseSwapMark(c.Labels)
	if !ok {
		return false
	}
	return slices.Contains(c.Names, "/"+m.parked) ||
		(c.State == container.StateCreated && slices.Contains(c.Names, "/"+m.name()))
}

// Outcomes of an interrupted swap.
const (
	SwapFinished = "finished" // the new container took over
	SwapUndone   = "undone"   // the old container stays
)

// InterruptedSwap is what became of one interrupted swap.
type InterruptedSwap struct {
	Service   string `json:"service"`
	Container string `json:"container"`
	// Outcome is empty when nothing could be changed; Error says why.
	Outcome string `json:"outcome,omitempty"`
	Error   string `json:"error,omitempty"`
}

// ResolveInterrupted finishes or undoes the swaps of a stack that a crash
// interrupted. Callers hold the stack's lock.
func (s *Service) ResolveInterrupted(ctx context.Context, stack string) ([]InterruptedSwap, error) {
	if s.docker == nil {
		return nil, errors.New("docker unavailable")
	}
	cli := s.docker.Raw()
	list, err := listProjectContainers(ctx, cli, stack)
	if err != nil {
		return nil, err
	}
	list = slices.DeleteFunc(list, func(c container.Summary) bool { return !Interrupted(c) })
	// The next swap after an interrupted one may replace its container.
	slices.SortFunc(list, func(a, b container.Summary) int { return cmp.Compare(a.Created, b.Created) })
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), swapWait)
	defer cancel()
	var out []InterruptedSwap
	for _, c := range list {
		outcome, err := resolveSwap(ctx, cli, c.ID)
		if outcome == "" && err == nil {
			continue
		}
		m, _ := parseSwapMark(c.Labels)
		r := InterruptedSwap{Service: c.Labels[LabelService], Container: m.name(), Outcome: outcome}
		if err != nil {
			r.Error = err.Error()
		}
		out = append(out, r)
	}
	return out, nil
}

// resolveSwap undoes the swap that created container id while all old
// containers are still there, and finishes it once one is gone: then the
// new container is the one that holds their anonymous volumes.
func resolveSwap(ctx context.Context, cli *client.Client, id string) (outcome string, err error) {
	c, err := inspectIfThere(ctx, cli, id)
	if c == nil {
		return "", err
	}
	m, ok := parseSwapMark(c.Config.Labels)
	if !ok {
		return "", nil
	}
	neverStarted := c.State != nil && c.State.Status == container.StateCreated
	switch strings.TrimPrefix(c.Name, "/") {
	case m.name():
		// Docker keeps the error of a failed start: that one was tried.
		if !neverStarted || c.State.Error != "" {
			return "", nil
		}
		return startSwapped(ctx, cli, id, m.name())
	case m.parked:
		if _, running := runningSwaps.Load(m.parked); running {
			return "", nil
		}
	default:
		return "", nil
	}

	var present []*container.InspectResponse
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
		present = append(present, old)
		// Docker died while it removed this one; it can't be started again.
		if old.State != nil && (old.State.Dead || old.State.Status == container.StateRemoving) {
			lost = true
		}
	}

	if !lost {
		if !neverStarted {
			return "", fmt.Errorf("%s was started by hand; stop the one you don't need and remove it", m.parked)
		}
		var errs []error
		for i, old := range present {
			if !m.old[i].up || !sameService(old, c) || (old.State != nil && old.State.Running) {
				continue
			}
			if _, err := cli.ContainerStart(ctx, old.ID, client.ContainerStartOptions{}); err != nil {
				errs = append(errs, fmt.Errorf("start %s: %w", strings.TrimPrefix(old.Name, "/"), err))
			}
		}
		if err := removeContainer(ctx, cli, id); err != nil {
			return "", errors.Join(append(errs, fmt.Errorf("remove %s: %w", m.parked, err))...)
		}
		return SwapUndone, errors.Join(errs...)
	}

	holder, err := inspectIfThere(ctx, cli, m.name())
	if err != nil {
		return "", err
	}
	if holder != nil && !slices.ContainsFunc(present, func(p *container.InspectResponse) bool { return p.ID == holder.ID }) {
		if !neverStarted || !sameService(holder, c) || !holdsVolumes(holder, c) {
			return "", fmt.Errorf("%s is kept: another container is called %s and doesn't have its volumes", m.parked, m.name())
		}
		if err := removeContainer(ctx, cli, id); err != nil {
			return "", fmt.Errorf("remove %s: %w", m.parked, err)
		}
		return SwapUndone, nil
	}
	for _, old := range present {
		// The label is not proof enough to remove what another stack owns.
		if !sameService(old, c) {
			return "", fmt.Errorf("%s is kept: %s doesn't belong to this service", m.parked, strings.TrimPrefix(old.Name, "/"))
		}
	}
	for _, old := range present {
		if err := removeContainer(ctx, cli, old.ID); err != nil {
			return "", fmt.Errorf("remove %s: %w", strings.TrimPrefix(old.Name, "/"), err)
		}
	}
	if _, err := cli.ContainerRename(ctx, id, client.ContainerRenameOptions{NewName: m.name()}); err != nil {
		return "", fmt.Errorf("rename %s to %s: %w", m.parked, m.name(), err)
	}
	return startSwapped(ctx, cli, id, m.name())
}

func startSwapped(ctx context.Context, cli *client.Client, id, name string) (string, error) {
	if _, err := cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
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
